package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/move"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// moveSource builds a local repo on branch feat with committed, modified,
// untracked, mode-only and ignored work in a linked worktree, as a session's.
func moveSource(t *testing.T) (repo, wt string) {
	t.Helper()
	root := t.TempDir()
	repo = filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	gitIn(t, repo, "init", "-q", "-b", "main")
	writeFile(t, repo, ".gitignore", ".env\n")
	writeFile(t, repo, "a.txt", "one\n")
	writeFile(t, repo, "run.sh", "echo hi\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "base")
	wt = filepath.Join(root, "worktrees", "feat")
	gitIn(t, repo, "worktree", "add", "-q", "-b", "feat", wt)
	writeFile(t, wt, "a.txt", "two\n")
	writeFile(t, wt, "new.txt", "untracked\n")
	writeFile(t, wt, ".env", "SECRET=1\n")
	require.NoError(t, os.Chmod(filepath.Join(wt, "run.sh"), 0o755))
	return repo, wt
}

// #8656 PR 2: the sandbox side of a move, against real git through a local
// shell. The bundle seeds a clone, the overlay step creates the session's
// worktree on its branch with the uncommitted and untracked work laid over it,
// and the destination verifies to exactly the snapshot's tree — nothing staged,
// HEAD at the branch tip, the agent-server told to adopt it.
func TestMoveOverlayArrivesVerified(t *testing.T) {
	_, wt := moveSource(t)
	snap, err := move.TakeSnapshot(context.Background(), wt, "feat", "s1", t.TempDir())
	require.NoError(t, err)
	t.Cleanup(snap.Cleanup)

	sessionDir := t.TempDir()
	clone := filepath.Join(sessionDir, sshWorkspaceSubdir)
	gitIn(t, sessionDir, "init", "-q", "-b", "main", clone)
	gitIn(t, clone, "fetch", "-q", snap.BundlePath, "refs/heads/feat:refs/heads/feat", snap.Ref+":"+snap.Ref)

	w := &sandboxWorkspace{shell: localShell{}, SessionDir: sessionDir,
		spec: ProvisionSpec{Branch: "feat", MoveOverlay: snap.OverlayCommand()}}
	require.NoError(t, w.overlayMoveWorktree(time.Minute))
	dst := filepath.Join(sessionDir, moveWorktreeSubdir)
	require.Equal(t, dst, w.adoptedWorktree, "the agent-server must adopt the overlaid worktree")

	ms := &MoveSandbox{shell: localShell{}, worktree: dst}
	got, err := ms.RunInWorktree(snap.VerifyCommand())
	require.NoError(t, err)
	require.NoError(t, snap.CheckTree(got))
	require.Equal(t, snap.Head, gitIn(t, dst, "rev-parse", "HEAD"), "HEAD stays at the branch tip")
	require.Empty(t, gitIn(t, dst, "diff", "--cached", "--name-only"), "nothing arrives staged")
	body, err := os.ReadFile(filepath.Join(dst, "new.txt"))
	require.NoError(t, err)
	require.Equal(t, "untracked\n", string(body))

	// A destination that differs does not verify.
	writeFile(t, dst, "a.txt", "stale\n")
	got, err = ms.RunInWorktree(snap.VerifyCommand())
	require.NoError(t, err)
	require.Error(t, snap.CheckTree(got))
}

// #8656 (review fix 1): the local worktree a move leaves is moved aside, kept
// whole — ignored files included — and detached, so the branch is free for the
// way back. A retry finds it where the first release left it.
func TestReleaseMovedWorktreeKeepsItAndFreesTheBranch(t *testing.T) {
	repo, wt := moveSource(t)
	w := GitWorktreeData{RepoPath: repo, WorktreePath: wt, BranchName: "feat"}
	path, err := ReleaseMovedWorktree(w, "My Task", "id1")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(filepath.Dir(wt), ".af-moved", Slugify("My Task")+"-id1"), path)
	require.NoDirExists(t, wt)
	for name, want := range map[string]string{"a.txt": "two\n", "new.txt": "untracked\n", ".env": "SECRET=1\n"} {
		body, err := os.ReadFile(filepath.Join(path, name))
		require.NoError(t, err)
		require.Equal(t, want, string(body), name)
	}
	require.Equal(t, "HEAD", gitIn(t, path, "rev-parse", "--abbrev-ref", "HEAD"), "the moved-aside worktree is detached")
	gitIn(t, repo, "worktree", "add", "-q", filepath.Join(t.TempDir(), "back"), "feat")

	again, err := ReleaseMovedWorktree(w, "My Task", "id1")
	require.NoError(t, err)
	require.Equal(t, path, again)
}

// #8656 (review point 2): git refuses to move a worktree holding a submodule.
// The release then detaches it where it is and reports that path — no error,
// so it never becomes a release retried forever.
func TestReleaseMovedWorktreeWithASubmoduleDetachesInPlace(t *testing.T) {
	repo, wt := moveSource(t)
	sub := filepath.Join(t.TempDir(), "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	gitIn(t, sub, "init", "-q", "-b", "main")
	writeFile(t, sub, "s.txt", "s\n")
	gitIn(t, sub, "add", "-A")
	gitIn(t, sub, "commit", "-q", "-m", "s")
	gitIn(t, wt, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "mysub")
	gitIn(t, wt, "commit", "-q", "-m", "add submodule")

	path, err := ReleaseMovedWorktree(GitWorktreeData{RepoPath: repo, WorktreePath: wt, BranchName: "feat"}, "t", "id2")
	require.NoError(t, err)
	require.Equal(t, wt, path, "a worktree git will not move stays where it is")
	require.Equal(t, "HEAD", gitIn(t, wt, "rev-parse", "--abbrev-ref", "HEAD"), "and is detached there")
}

// #8656: the two row shapes a move stores. From move.PhaseStarting the row is
// the hook session — no local worktree or tmux, a fresh conversation, the
// sandbox's cleanup identity — and it reloads fenced. Rebuilt from the record
// alone, the source comes back with its worktree, tmux, program and
// conversation.
func TestMoveRowShapesRoundTripThroughStorage(t *testing.T) {
	conv := &AgentConversationData{Agent: "claude", ID: "conv-1"}
	src := InstanceData{
		ID: "s1", Title: "t", Path: t.TempDir(), Status: Running, BackendType: "local", Program: "claude",
		Worktree:          GitWorktreeData{RepoPath: "/r", WorktreePath: "/r/wt", SessionName: "t", BranchName: "feat"},
		TmuxName:          "af_t",
		AgentConversation: conv,
		Tabs: []TabData{
			{ID: "a", Name: "agent", Kind: TabKindAgent, TmuxName: "af_t", Conversation: conv},
			{ID: "w", Name: "docs", Kind: TabKindWeb, URL: "https://example.com"},
		},
	}
	rec := NewMoveRecord(src, "remote", time.Now())
	rec.Phase = move.PhaseStarting
	cleanup := &RuntimeCleanupData{Hook: &HookRuntimeCleanupData{DeleteCmd: "./delete.sh", Slug: "t"}}
	rec.Destination.RuntimeCleanup = cleanup

	dst := MoveDestinationData(src, cleanup, rec)
	require.Equal(t, "remote", dst.BackendType)
	require.Empty(t, dst.Worktree.WorktreePath)
	require.Empty(t, dst.TmuxName)
	require.Nil(t, dst.AgentConversation, "the hook session starts a fresh conversation")
	require.Empty(t, dst.Tabs[0].TmuxName)
	require.Nil(t, dst.Tabs[0].Conversation)
	require.Equal(t, "https://example.com", dst.Tabs[1].URL, "an external web tab carries")

	raw, err := json.Marshal(dst.ForStorage())
	require.NoError(t, err)
	var stored InstanceData
	require.NoError(t, json.Unmarshal(raw, &stored))
	require.NotNil(t, stored.RuntimeCleanup, "the row in the destination's shape stores the sandbox's cleanup identity")
	require.NotNil(t, stored.Move)
	loaded, err := FromInstanceData(stored)
	require.NoError(t, err)
	require.Equal(t, OpMoving, loaded.GetInFlightOp(), "a reloaded mid-move row is fenced")
	require.True(t, loaded.CanKill(), "kill is the one verb the fence lets through")
	require.Equal(t, LifecycleActionNone, loaded.LifecycleAction())

	back := MoveSourceData(stored, stored.Move)
	require.Equal(t, "local", back.BackendType)
	require.Equal(t, "/r/wt", back.Worktree.WorktreePath)
	require.Equal(t, "af_t", back.TmuxName)
	require.Equal(t, "af_t", back.Tabs[0].TmuxName)
	require.Equal(t, conv, back.AgentConversation)
	require.Equal(t, conv, back.Tabs[0].Conversation)
	require.Nil(t, back.RuntimeCleanup)
}

// #8656: an account-scoped session moves only to a project that licenses
// carrying the account into a provision_cmd sandbox, and the refusal names the
// key that licenses it. A launch_cmd project refuses any move.
func TestMoveRefusalsNameTheirRemedy(t *testing.T) {
	listBox1(t)
	prov := hookRepo(t, map[string]any{"remote_hooks": map[string]any{
		"provision_cmd": "/bin/true", "delete_cmd": "/bin/true"}})
	launch := hookRepo(t, map[string]any{"remote_hooks": map[string]any{
		"launch_cmd": "/bin/true", "delete_cmd": "/bin/true"}})

	optInHookAgent(t, false)
	require.NoError(t, HookMoveRefusal(prov))
	require.ErrorContains(t, MoveAccountRefusal(prov, "work"), "hook_credentials.agent")
	require.ErrorContains(t, HookMoveRefusal(launch), "launch_cmd")

	optInHookAgent(t, true)
	require.NoError(t, MoveAccountRefusal(prov, "work"))
}

// #8656: a restart, or a kill, reaps a move's destination from the recorded
// cleanup identity alone — written before provision_cmd ran, so it names a
// sandbox that may be half-built. A delete_cmd that fails is not a confirmed
// reap; a record with no identity yet owes nothing.
func TestReapMoveDestinationByRecordedIdentity(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	for name, tc := range map[string]struct {
		body    string
		wantErr bool
	}{"confirmed": {"exit 0", false}, "unconfirmed": {"exit 7", true}} {
		t.Run(name, func(t *testing.T) {
			h := newHookState(t, "", tc.body)
			e := MoveEndpoint{BackendType: "remote", RuntimeCleanup: &RuntimeCleanupData{Hook: &HookRuntimeCleanupData{
				DeleteCmd: h.delete, Slug: "moved-task", AgentResolved: true, AuthSelectorsResolved: true, HasKnownHostsDir: true}}}
			err := ReapMoveDestination(context.Background(), "moved-task", e)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			ran, rerr := os.ReadFile(filepath.Join(h.dir, "delete-ran.log"))
			require.NoError(t, rerr, "delete_cmd never ran")
			require.Contains(t, string(ran), "moved-task")
		})
	}
	require.NoError(t, ReapMoveDestination(context.Background(), "t", MoveEndpoint{BackendType: "remote"}), "no identity recorded: nothing was created")
}

// #8656: a reap whose context ends stops its delete_cmd there, so a daemon
// stop never waits out delete_cmd's bound and leaves none running behind it.
// The cancelled reap is unconfirmed: the record must stay.
func TestReapMoveDestinationStopsWithItsContext(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	h := newHookState(t, "", "sleep 30")
	e := MoveEndpoint{BackendType: "remote", RuntimeCleanup: &RuntimeCleanupData{Hook: &HookRuntimeCleanupData{
		DeleteCmd: h.delete, Slug: "moved-task", AgentResolved: true, AuthSelectorsResolved: true, HasKnownHostsDir: true}}}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		require.Eventually(t, func() bool {
			_, err := os.Stat(filepath.Join(h.dir, "delete-ran.log"))
			return err == nil
		}, 10*time.Second, 10*time.Millisecond)
		cancel()
	}()
	start := time.Now()
	err := ReapMoveDestination(ctx, "moved-task", e)
	require.Error(t, err, "a cancelled delete_cmd is not a confirmed reap")
	require.Less(t, time.Since(start), 15*time.Second, "delete_cmd ran out its sleep instead of stopping with the context")
}

// #8656 (review point 9): the move's stop closes the source agent's tmux
// session and goes on only once nothing of it is left — so no source tmux
// session survives into the commit. A close that cannot confirm that refuses
// the move before anything is snapshotted.
func TestMoveStopLeavesNoSourceTmuxSession(t *testing.T) {
	inst := &Instance{Title: "t"}
	gone := &fakeStopper{state: tmux.PaneStateKnown}
	require.NoError(t, inst.stopAgentForMoveWith(gone, true))
	require.Equal(t, 1, gone.calls, "the stop must close the session, not merely read it")

	for name, st := range map[string]*fakeStopper{
		"unconfirmed": {state: tmux.PaneStateUnknown, err: errors.New("tmux did not answer")},
		"survivor":    {state: tmux.PaneStateKnown, err: errors.New("pane processes 4242 are still alive")},
		"unobserved":  {state: tmux.PaneStateKnown, blind: true},
	} {
		require.Error(t, inst.stopAgentForMoveWith(st, true), name)
	}
}

// #8656 (review point 4): a program that pins a conversation is launched
// without the pin in the sandbox, where that conversation does not exist; the
// record keeps it for a rollback. A pin af cannot strip is refused by name.
func TestMoveStripsAConversationPinForTheDestination(t *testing.T) {
	src := InstanceData{ID: "s1", Title: "t", BackendType: "local", Program: "claude --resume abc-123 --model opus"}
	rec := NewMoveRecord(src, "remote", time.Now())
	dst := MoveDestinationData(src, &RuntimeCleanupData{Hook: &HookRuntimeCleanupData{DeleteCmd: "d", Slug: "t"}}, rec)
	require.Equal(t, "claude --model opus", dst.Program)
	require.Equal(t, src.Program, dst.Move.Program, "the rollback relaunches the program as it was")
	require.Equal(t, src.Program, MoveSourceData(dst, dst.Move).Program)

	listBox1(t)
	repo := hookRepo(t, map[string]any{"remote_hooks": map[string]any{
		"provision_cmd": "/bin/true", "delete_cmd": "/bin/true"}})
	require.NoError(t, MoveProgramRefusal(repo, src.Program))
	require.ErrorContains(t, MoveProgramRefusal(repo, "codex resume 0199aaaa-bbbb"), "resume 0199aaaa-bbbb")
}

// #8656 (review point 3): with an identity on record, only a reap that ran and
// succeeded is "confirmed gone" — an identity that cannot be turned into a
// teardown is an error, never nil.
func TestReapMoveDestinationRefusesAnUnusableIdentity(t *testing.T) {
	require.Error(t, ReapMoveDestination(context.Background(), "t", MoveEndpoint{BackendType: "remote", RuntimeCleanup: &RuntimeCleanupData{}}))
}

// #8656 with #8725: a moving row offers no lifecycle action whatever its
// liveness, reachable or not — #8725 lets an unreachable Lost or Dead row keep
// Restore, but the move fence outranks that — and Kill stays.
func TestMovingRowOffersNoLifecycleActionReachableOrNot(t *testing.T) {
	for _, lv := range []Liveness{LiveRunning, LiveReady, LiveLost, LiveDead} {
		for _, unreachable := range []bool{false, true} {
			got := lifecycleActionFor("id", lv, OpMoving, false, false, false, false, unreachable, false)
			require.Equal(t, LifecycleActionNone, got, "liveness %v, unreachable %v", lv, unreachable)
			if unreachable && (lv == LiveLost || lv == LiveDead) {
				require.Equal(t, LifecycleActionRestore,
					lifecycleActionFor("id", lv, OpNone, false, false, false, false, true, false),
					"premise: without the fence this row would offer Restore")
			}
		}
	}
	require.True(t, canKillFor("id", OpMoving))
}

// #8656 (independent review of 2743d419): after a restart, a hook row left in
// the destination's shape by an uncommitted move belongs to the move's
// recovery, which may already have decided to reap it. Neither the reattach
// (startup, sweep, manual restore) nor a host wake may revive it — resume_cmd
// never runs. A committed move's destination is the session's runtime and is
// woken and reattached like any other.
func TestUncommittedMoveDestinationIsNeitherWokenNorReattached(t *testing.T) {
	for _, phase := range []move.Phase{move.PhaseProvisioning, move.PhaseStarting, move.Phase("a-newer-phase"), move.PhaseCommitted} {
		t.Run(string(phase), func(t *testing.T) {
			fx := newPauseFixture(t, "exit 0", "exit 0")
			srv := sleepingServer(t, func() bool { return fx.ran(t, "resume-ran.log") })
			cleanup := &RuntimeCleanupData{Hook: &HookRuntimeCleanupData{
				DeleteCmd: fx.del, Slug: "mover",
				Endpoint: &HookEndpointData{URL: srv.URL, Token: "test-token"},
			}}
			rec := &MoveRecord{Phase: phase,
				Source:      MoveEndpoint{BackendType: "local", Worktree: &GitWorktreeData{RepoPath: fx.repo, WorktreePath: fx.repo + "/wt", BranchName: "b"}},
				Destination: MoveEndpoint{BackendType: "remote", RuntimeCleanup: cleanup}}
			inst, err := FromInstanceData(InstanceData{
				ID: "id-1", Title: "mover", Path: fx.repo, Program: "claude",
				Status: Ready, Liveness: LiveReady, BackendType: "remote",
				RuntimeCleanup: cleanup, Move: rec,
			})
			require.NoError(t, err)
			require.True(t, inst.HookRuntimeUnbound(), "premise: the restart shape of an unreachable host")

			if phase != move.PhaseCommitted {
				require.True(t, inst.MoveOwnsDestination())
				require.ErrorIs(t, inst.ReattachSandbox(), ErrReattachIneligible)
				require.ErrorIs(t, inst.WakeUnreachableHost(t.Context(), nil, nil), ErrHostWakeNotRun)
				require.ErrorIs(t, inst.ReconnectWokenRuntime(nil), errMoveOwnsDestination)
				_, rerr := inst.RestartDeadAgentServer(t.Context(), nil, OpNone)
				require.ErrorIs(t, rerr, errMoveOwnsDestination)
				require.False(t, fx.ran(t, "resume-ran.log"), "resume_cmd must not run for a sandbox recovery may reap")
				require.True(t, inst.HookRuntimeUnbound(), "nothing was bound")
				return
			}
			require.False(t, inst.MoveOwnsDestination())
			require.NoError(t, inst.WakeUnreachableHost(t.Context(), nil, nil))
			require.True(t, fx.ran(t, "resume-ran.log"))
			require.NoError(t, inst.ReattachSandbox(), "a committed move's destination is reattached once its host answers")
			require.False(t, inst.HookRuntimeUnbound())
			require.False(t, fx.ran(t, "delete-ran.log"))
		})
	}
}
