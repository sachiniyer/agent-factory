package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/move"
	"github.com/sachiniyer/agent-factory/session"
)

// #8656 (review point 1): only BackendMoveHandoffMethod honours a backend. The
// other handoff methods — the legacy one, the account-aware one, and the scoped
// route sandboxes use — refuse it before anything runs, so an older daemon that
// drops the field can never be the path a move takes, and a sandbox can never
// ask for one.
func TestHandoffMethodsRefuseABackend(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	backend := &handoffBackend{FakeBackend: session.NewFakeBackend()}
	registerHandoffSubject(t, manager, repoID, repoPath, "mover", backend)
	cs := &controlServer{manager: manager}
	req := HandoffSessionRequest{Title: "mover", RepoID: repoID, Backend: "hook"}
	for name, call := range map[string]func(HandoffSessionRequest, *HandoffSessionResponse) error{
		"HandoffSession":   cs.HandoffSession,
		"HandoffSessionV2": cs.HandoffSessionV2,
	} {
		var resp HandoffSessionResponse
		require.ErrorIs(t, call(req, &resp), errBackendNeedsMoveMethod, name)
	}
	var resp HandoffSessionResponse
	require.ErrorIs(t, cs.handoffSessionScoped(t.Context(), req, &resp), errBackendNeedsMoveMethod)
	swaps, _ := backend.snapshot()
	require.Zero(t, swaps, "a refused backend move must not run as an ordinary handoff")

	for _, r := range internalHTTPRoutes {
		if r.Path == "/v1/"+BackendMoveHandoffMethod {
			require.False(t, r.sandboxAllowed, "a sandbox caller must not reach the backend move")
			return
		}
	}
	t.Fatal("the backend move has no HTTP route")
}

// Every refusal that applies is reported at once, and none of them changes the
// session.
func TestMoveSessionBackendReportsEveryRefusalTogether(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerHandoffSubject(t, manager, repoID, repoPath, "mover", &handoffBackend{FakeBackend: session.NewFakeBackend()})
	inst.SetLimitReached(time.Time{})

	// A local session asked back to local: refused, with every reason together.
	_, err := manager.MoveSessionBackend(HandoffSessionRequest{Title: "mover", RepoID: repoID, Backend: "local"})
	require.Error(t, err)
	for _, want := range []string{"it already runs on local", "usage limit"} {
		require.ErrorContains(t, err, want)
	}
	_, err = manager.MoveSessionBackend(HandoffSessionRequest{Title: "mover", RepoID: repoID, Backend: "hook", To: "codex"})
	require.ErrorContains(t, err, "cannot be combined")

	_, err = manager.MoveSessionBackend(HandoffSessionRequest{Title: "mover", RepoID: repoID, Backend: "hook"})
	require.Error(t, err)
	for _, want := range []string{"usage limit", "remote_hooks"} {
		require.ErrorContains(t, err, want)
	}
	require.Nil(t, inst.Move())
	require.Equal(t, session.OpNone, inst.GetInFlightOp())
}

// #8785: a mission still owed from the last handoff is one reason, the one
// that names the verbs resolving it, not that and a second line about it.
func TestMoveRefusesAnOwedMissionOnce(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerHandoffSubject(t, manager, repoID, repoPath, "owes", &handoffBackend{FakeBackend: session.NewFakeBackend()})
	inst.SetPendingHandoffMission("the brief")

	_, err := manager.MoveSessionBackend(HandoffSessionRequest{Title: "owes", RepoID: repoID, Backend: "hook"})
	require.Error(t, err)
	require.Equal(t, 1, strings.Count(err.Error(), "still owes the mission from its last handoff"), err.Error())
	require.NotContains(t, err.Error(), "still pending delivery")
}

// moveFixture is a local session's real worktree plus a delete_cmd that logs
// each reap and exits with exitCode.
type moveFixture struct {
	repo, wt, deleteCmd, deleteLog string
	// endpoint, when set, is recorded in the hook cleanup identity, so the row
	// has an agent-server to reconnect to (HookRuntimeUnbound needs one).
	endpoint *session.HookEndpointData
}

func newMoveFixture(t *testing.T, repoPath string, exitCode int) moveFixture {
	t.Helper()
	git := func(dir string, args ...string) {
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	f := moveFixture{repo: repoPath, wt: filepath.Join(t.TempDir(), "wt")}
	git(repoPath, "worktree", "add", "-q", "-b", "moving", f.wt)
	require.NoError(t, os.WriteFile(filepath.Join(f.wt, "work.txt"), []byte("uncommitted\n"), 0o644))
	dir := t.TempDir()
	f.deleteLog = filepath.Join(dir, "delete.log")
	f.deleteCmd = filepath.Join(dir, "delete.sh")
	script := "#!/bin/sh\necho \"$*\" >> '" + f.deleteLog + "'\nexit " + strconv.Itoa(exitCode) + "\n"
	require.NoError(t, os.WriteFile(f.deleteCmd, []byte(script), 0o755))
	return f
}

func (f moveFixture) reaps(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(f.deleteLog)
	if os.IsNotExist(err) {
		return 0
	}
	require.NoError(t, err)
	return strings.Count(string(b), "\n")
}

// register puts a row mid-move at phase p in the manager and on disk: the
// source's shape before move.PhaseStarting, the destination's from it on.
func (f moveFixture) register(t *testing.T, m *Manager, repoID, title string, p move.Phase) *session.Instance {
	t.Helper()
	src := session.InstanceData{
		ID: title + "-id", Title: title, Path: f.repo, Status: session.Running, BackendType: "local", Program: "claude",
		Worktree: session.GitWorktreeData{RepoPath: f.repo, WorktreePath: f.wt, SessionName: title, BranchName: "moving"},
		TmuxName: "af_" + title,
		Tabs:     []session.TabData{{ID: "agent", Name: "agent", Kind: session.TabKindAgent, TmuxName: "af_" + title}},
	}
	rec := session.NewMoveRecord(src, "remote", time.Now())
	rec.Phase = p
	cleanup := &session.RuntimeCleanupData{Hook: &session.HookRuntimeCleanupData{
		DeleteCmd: f.deleteCmd, Slug: title, AgentResolved: true, AuthSelectorsResolved: true, HasKnownHostsDir: true,
		Endpoint: f.endpoint}}
	data := src
	switch p {
	case move.PhaseStopping:
	case move.PhaseProvisioning:
		rec.Destination.RuntimeCleanup = cleanup
	default:
		rec.Destination.RuntimeCleanup = cleanup
		data = session.MoveDestinationData(src, cleanup, rec)
	}
	data.Move = rec
	inst, err := session.FromInstanceData(data)
	require.NoError(t, err)
	require.Equal(t, session.OpMoving, inst.GetInFlightOp(), "premise: a mid-move row reloads fenced")
	seedDiskInstanceData(t, repoID, data)
	m.mu.Lock()
	m.instances[daemonInstanceKey(repoID, title)] = inst
	m.mu.Unlock()
	return inst
}

// idle reports whether no recovery goroutine is running.
func (t *moveTracker) idle() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.recovering) == 0
}

// recoverMovesNow runs one recovery pass and waits for its goroutines.
func recoverMovesNow(t *testing.T, m *Manager) {
	t.Helper()
	m.RecoverMoves()
	require.Eventually(t, m.moves.idle, 30*time.Second, 10*time.Millisecond)
}

// leaveLeftovers plants what a move that died mid-snapshot leaves: the bundle
// directory under the AF home and the snapshot ref in the user's repository.
func (f moveFixture) leaveLeftovers(t *testing.T, id string) (dir string) {
	t.Helper()
	dir, err := moveTempDirPath(id)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "af-move-1.bundle"), []byte("uncommitted work"), 0o600))
	out, err := exec.Command("git", "-C", f.repo, "update-ref", move.SnapshotRef(id), "HEAD").CombinedOutput()
	require.NoError(t, err, string(out))
	return dir
}

func (f moveFixture) refExists(id string) bool {
	return exec.Command("git", "-C", f.repo, "rev-parse", "--verify", "--quiet", move.SnapshotRef(id)).Run() == nil
}

func current(m *Manager, repoID, title string) *session.Instance {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.instances[daemonInstanceKey(repoID, title)]
}

// #8656: a daemon restart at every phase ends as the restart table on
// move.Phase says. Before the destination can exist the local agent is resumed;
// once it may exist it is reaped first, and only a confirmed reap resumes the
// local agent — an unconfirmed one holds, with no agent and the row saying so;
// after the commit the source is released, kept and detached.
func TestRecoverMovesAtEveryPhase(t *testing.T) {
	for _, tc := range []struct {
		phase     move.Phase
		deleteRC  int
		reaps     int
		held      bool
		wantType  string
		wantLost  bool
		worktreed bool // the local worktree is still where it was
	}{
		{phase: move.PhaseStopping, reaps: 0, wantType: "local", wantLost: true, worktreed: true},
		{phase: move.PhaseProvisioning, reaps: 1, wantType: "local", wantLost: true, worktreed: true},
		{phase: move.PhaseProvisioning, deleteRC: 7, reaps: 1, held: true, wantType: "local", worktreed: true},
		{phase: move.PhaseStarting, reaps: 1, wantType: "local", wantLost: true, worktreed: true},
		{phase: move.PhaseStarting, deleteRC: 7, reaps: 1, held: true, wantType: "remote", worktreed: true},
		{phase: move.PhaseCommitted, reaps: 0, wantType: "remote", worktreed: false},
	} {
		name := string(tc.phase)
		if tc.held {
			name += "-unconfirmed-reap"
		}
		t.Run(name, func(t *testing.T) {
			manager, repoID, repoPath := newStatusTestManager(t)
			f := newMoveFixture(t, repoPath, tc.deleteRC)
			f.register(t, manager, repoID, "mover", tc.phase)
			leftovers := f.leaveLeftovers(t, "mover-id")

			recoverMovesNow(t, manager)

			got := current(manager, repoID, "mover")
			require.Equal(t, tc.reaps, f.reaps(t), "delete_cmd runs")
			require.Equal(t, tc.wantType, got.ToInstanceData().BackendType)
			if tc.held {
				require.NotNil(t, got.Move())
				require.True(t, got.Move().Held, "the row says the rollback is pending")
				require.Equal(t, session.OpMoving, got.GetInFlightOp(), "no agent may run while the sandbox may")
				require.Error(t, got.ValidateRuntimeAction(session.RuntimeActionRecoverLost), "the Lost restore cannot relaunch a held move")
			} else {
				require.Nil(t, got.Move())
				require.NotEqual(t, session.OpMoving, got.GetInFlightOp())
				require.NoDirExists(t, leftovers, "a settled move leaves no bundle behind")
				require.False(t, f.refExists("mover-id"), "nor a snapshot ref in the user's repository")
			}
			if tc.wantLost {
				// The rebuilt row started nothing on load; the Lost restore is the one
				// relaunch, and it is now admitted.
				require.Equal(t, session.LiveLost, got.GetLiveness(), "the Lost restore relaunches the local agent")
				require.True(t, got.Started())
				require.NoError(t, got.ValidateRuntimeAction(session.RuntimeActionRecoverLost))
			}
			if tc.worktreed {
				require.FileExists(t, filepath.Join(f.wt, "work.txt"), "the local work is untouched")
			} else {
				require.NoDirExists(t, f.wt)
				aside := filepath.Join(filepath.Dir(f.wt), ".af-moved", session.Slugify("mover")+"-mover-id")
				require.FileExists(t, filepath.Join(aside, "work.txt"), "the released worktree is kept")
			}
		})
	}
}

// #8656 (review point 4): kill is the one verb the move fence lets through.
// Before the commit it reaps the sandbox by its recorded identity and then
// removes the source exactly as an ordinary local kill would; after it, the row
// is the hook session, killed as usual, and the local worktree stays. A sandbox
// that cannot be confirmed gone refuses the kill with nothing changed.
func TestKillSettlesAMoveAtEveryPhase(t *testing.T) {
	for _, tc := range []struct {
		phase    move.Phase
		deleteRC int
		reaps    int
		wantType string
		refused  bool
	}{
		{phase: move.PhaseStopping, reaps: 0, wantType: "local"},
		{phase: move.PhaseProvisioning, reaps: 1, wantType: "local"},
		{phase: move.PhaseStarting, reaps: 1, wantType: "local"},
		{phase: move.PhaseStarting, deleteRC: 7, reaps: 1, refused: true},
		{phase: move.PhaseCommitted, reaps: 0, wantType: "remote"},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			manager, repoID, repoPath := newStatusTestManager(t)
			f := newMoveFixture(t, repoPath, tc.deleteRC)
			inst := f.register(t, manager, repoID, "mover", tc.phase)
			leftovers := f.leaveLeftovers(t, "mover-id")

			got, err := manager.settleMoveBeforeKill(repoID, daemonInstanceKey(repoID, "mover"), inst)
			require.Equal(t, tc.reaps, f.reaps(t), "delete_cmd runs")
			if tc.refused {
				require.Error(t, err)
				require.NotNil(t, inst.Move(), "a refused kill changes nothing")
				return
			}
			require.NoError(t, err)
			require.Nil(t, got.Move())
			require.Equal(t, tc.wantType, got.ToInstanceData().BackendType, "the kill goes on as an ordinary kill of this side")
			require.Same(t, got, current(manager, repoID, "mover"))
			require.FileExists(t, filepath.Join(f.wt, "work.txt"), "settling never removes the source itself")
			require.NoDirExists(t, leftovers)
			require.False(t, f.refExists("mover-id"))
		})
	}
}

// #8656 (review point 1): a held move is retried with the Lost restore's
// backoff — no daemon restart — and its retry state is dropped once it settles.
func TestRecoverMovesRetriesAHeldMove(t *testing.T) {
	zeroRestoreBackoff(t)
	manager, repoID, repoPath := newStatusTestManager(t)
	f := newMoveFixture(t, repoPath, 7)
	f.register(t, manager, repoID, "mover", move.PhaseStarting)
	key := daemonInstanceKey(repoID, "mover")

	recoverMovesNow(t, manager)
	require.True(t, current(manager, repoID, "mover").Move().Held)
	manager.moves.mu.Lock()
	require.Equal(t, 1, manager.moves.retries[key].attempts)
	manager.moves.mu.Unlock()

	// The provider is back.
	require.NoError(t, os.WriteFile(f.deleteCmd, []byte("#!/bin/sh\necho \"$*\" >> '"+f.deleteLog+"'\nexit 0\n"), 0o755))
	recoverMovesNow(t, manager)
	got := current(manager, repoID, "mover")
	require.Nil(t, got.Move(), "the retry settled the move")
	require.Equal(t, "local", got.ToInstanceData().BackendType)
	manager.moves.mu.Lock()
	require.Nil(t, manager.moves.retries[key], "a settled move keeps no retry state")
	manager.moves.mu.Unlock()
}

// #8656 (review point 8): a kill of a session whose move runs in this process
// is answered at once, not after the move's op lock times out.
func TestKillDuringARunningMoveAnswersPromptly(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerHandoffSubject(t, manager, repoID, repoPath, "mover", &handoffBackend{FakeBackend: session.NewFakeBackend()})
	key := daemonInstanceKey(repoID, "mover")
	require.True(t, manager.moves.begin(key))
	defer manager.moves.end(key)
	opLock := manager.opLockFor(key)
	opLock.Lock() // the running move holds it
	defer opLock.Unlock()

	start := time.Now()
	_, err := manager.KillSession(KillSessionRequest{Title: "mover", RepoID: repoID, ID: inst.ID})
	require.ErrorContains(t, err, "moving to another backend")
	require.Less(t, time.Since(start), 5*time.Second)
	require.False(t, inst.UserKilled(), "nothing was torn down")
}

// #8656: recovery is a background mutation, joined by a daemon stop. Once the
// stop has closed admission, RecoverMoves starts nothing — no reap, no write —
// and the attempt costs no backoff; the next daemon recovers the row.
func TestRecoverMovesStartsNothingAfterShutdown(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	f := newMoveFixture(t, repoPath, 0)
	f.register(t, manager, repoID, "mover", move.PhaseStarting)
	manager.stopAndWaitBackgroundMutationsForShutdown()

	recoverMovesNow(t, manager)

	require.Zero(t, f.reaps(t), "no reap may start after the stop")
	got := current(manager, repoID, "mover")
	require.NotNil(t, got.Move(), "the record stays for the next daemon")
	require.Equal(t, "remote", got.ToInstanceData().BackendType)
	manager.moves.mu.Lock()
	require.Nil(t, manager.moves.retries[daemonInstanceKey(repoID, "mover")], "an attempt that never ran is not a failed one")
	manager.moves.mu.Unlock()
}

// #8656: a daemon stop cancels a recovery's running reap, so the stop's join
// does not wait out delete_cmd's bound and no delete_cmd outlives the daemon.
// The cancelled reap is unconfirmed: no write follows, and the record stays.
func TestRecoverMovesStopCancelsARunningReap(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	f := newMoveFixture(t, repoPath, 0)
	script := "#!/bin/sh\necho \"$*\" >> '" + f.deleteLog + "'\nsleep 50\n"
	require.NoError(t, os.WriteFile(f.deleteCmd, []byte(script), 0o755))
	f.register(t, manager, repoID, "mover", move.PhaseStarting)

	manager.RecoverMoves()
	require.Eventually(t, func() bool { return f.reaps(t) == 1 }, 30*time.Second, 10*time.Millisecond)
	start := time.Now()
	manager.stopAndWaitBackgroundMutationsForShutdown()
	require.Less(t, time.Since(start), 20*time.Second, "the stop waited out delete_cmd")

	got := current(manager, repoID, "mover")
	require.NotNil(t, got.Move(), "the record stays for the next daemon")
	require.Equal(t, "remote", got.ToInstanceData().BackendType)
}

// #8656: a kill while a recovery settles the move (holding the op lock through
// a reap) answers at once that the move is being settled.
func TestKillDuringAMoveRecoveryAnswersPromptly(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerHandoffSubject(t, manager, repoID, repoPath, "mover", &handoffBackend{FakeBackend: session.NewFakeBackend()})
	key := daemonInstanceKey(repoID, "mover")
	require.True(t, manager.moves.claim(key, time.Now()))
	defer manager.moves.release(key)
	opLock := manager.opLockFor(key)
	opLock.Lock() // the recovery holds it through its reap
	defer opLock.Unlock()

	start := time.Now()
	_, err := manager.KillSession(KillSessionRequest{Title: "mover", RepoID: repoID, ID: inst.ID})
	require.ErrorContains(t, err, "settling it now")
	require.Less(t, time.Since(start), 5*time.Second)
	require.False(t, inst.UserKilled(), "nothing was torn down")
}

// #8656 (independent review of 2743d419): the startup reattach could not bind a
// hook row left by an uncommitted move, and its host does not answer. The row
// is not owed a reconnect — no wake is armed, so no resume_cmd runs — because
// recovery owns it and may be about to reap it. A committed move's row is owed
// like any other.
func TestUncommittedMoveRowIsNotOwedAHostWake(t *testing.T) {
	for _, phase := range []move.Phase{move.PhaseStarting, move.PhaseCommitted} {
		// A repo per phase: the fixture's `git worktree add -b moving` runs once per repo.
		manager, repoID, repoPath := newStatusTestManager(t)
		f := newMoveFixture(t, repoPath, 0)
		f.endpoint = &session.HookEndpointData{URL: "http://127.0.0.1:9", Token: "test-token"}
		title := "mover-" + string(phase)
		inst := f.register(t, manager, repoID, title, phase)
		require.True(t, inst.HookRuntimeUnbound(), "premise: the restart shape of an unreachable host")

		manager.oweHostReconnect(repoID, inst, os.ErrDeadlineExceeded)

		// The wake state exists only once a reconnect was owed; the committed
		// row's wake then runs in the background, so its outcome is not asserted.
		manager.mu.Lock()
		st := manager.hostWakes[stableSessionKey(repoID, inst)]
		manager.mu.Unlock()
		require.Equal(t, phase == move.PhaseCommitted, st != nil, "phase %s", phase)
		require.Zero(t, f.reaps(t))
	}
}

// #8656 (independent review of 9e46ef14): a kill must not settle a move record
// this af cannot act on — a phase a newer af wrote, such as a move back to
// local — any more than recovery does. It refuses, naming the remedy, and
// touches nothing.
func TestKillRefusesAHeldMoveRecord(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	f := newMoveFixture(t, repoPath, 0)
	inst := f.register(t, manager, repoID, "mover", move.Phase("from-a-newer-af"))
	_, err := manager.settleMoveBeforeKill(repoID, daemonInstanceKey(repoID, "mover"), inst)
	require.ErrorContains(t, err, "upgrade af to the version that started the move, then kill it")
	require.Zero(t, f.reaps(t), "nothing is reaped")
	require.NotNil(t, inst.Move(), "and the record stays")
}

// The guard is the phase alone: a record of this version that lacks an identity
// (recovery holds it) is still killed as before — "upgrade af" would be wrong
// advice, and the session could never be deleted.
func TestKillGuardIsThePhaseAlone(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	f := newMoveFixture(t, repoPath, 0)
	inst := f.register(t, manager, repoID, "mover", move.PhaseStopping)
	rec := inst.Move()
	rec.Source.Worktree = nil // recovery would hold: the source cannot be restored
	inst.SetMove(rec)
	action, _ := rec.Recovery()
	require.Equal(t, move.ActionHold, action, "premise")
	_, err := manager.settleMoveBeforeKill(repoID, daemonInstanceKey(repoID, "mover"), inst)
	require.NoError(t, err)
}

// #8656 PR 3: the commit records the move in the agent tab's handoff ledger,
// once, with what became of the conversation — the answer the response gives —
// so 'af sessions get' shows it afterwards: carried, or why it starts fresh.
func TestMoveCommitLedgersTheConversationOutcome(t *testing.T) {
	for name, carried := range map[string]bool{"carried": true, "fresh": false} {
		t.Run(name, func(t *testing.T) {
			manager, repoID, repoPath := newStatusTestManager(t)
			inst := registerHandoffSubject(t, manager, repoID, repoPath, "mover", &handoffBackend{FakeBackend: session.NewFakeBackend()})
			st := &hookMoveSteps{m: manager, repoID: repoID, key: daemonInstanceKey(repoID, "mover"), source: inst, headSHA: "abc123",
				carryReason: "the conversation could not be carried to the sandbox: a carried file differs on arrival"}
			if carried {
				st.carried = &session.AgentConversationData{Agent: "claude", ID: "conv-outgoing-42"}
			}
			st.rec = session.NewMoveRecord(inst.ToInstanceData(), "remote", time.Now())
			ms := move.Session{ID: inst.ID, Title: "mover"}
			require.NoError(t, st.Record(t.Context(), ms, move.PhaseCommitted))
			require.NoError(t, st.Record(t.Context(), ms, move.PhaseCommitted), "a retried commit write")

			want := session.HandoffConversation{Carried: true}
			if !carried {
				want = session.HandoffConversation{CarryFailure: st.carryReason}
			}
			require.Equal(t, want, st.conversation())
			last, ok := inst.LastHandoff()
			require.True(t, ok)
			require.Equal(t, session.HandoffReasonMove, last.Reason)
			require.Equal(t, "local", last.FromBackend)
			require.Equal(t, "hook", last.ToBackend)
			require.Equal(t, "abc123", last.HeadSHA)
			require.Equal(t, "conv-outgoing-42", last.From.ID)
			require.Equal(t, want, last.Conversation)
			require.Len(t, inst.ToInstanceData().Tabs[0].Handoffs, 1, "one entry, however often the commit is written")
		})
	}
}

// #8656 PR 3 review: a copied conversation counts as carried only when the
// launch states it resumed exactly that conversation; only then does the agent
// get the short notice. Silence — a codex launch that started fresh, an older
// agent-server — or another id starts fresh with the full brief, and the reason
// says the copy stays in the sandbox user's store.
func TestMoveCarryCountsOnlyWhatTheLaunchDid(t *testing.T) {
	for name, tc := range map[string]struct {
		resumed string
		want    bool
	}{
		"resumed it":         {"conv-outgoing-42", true},
		"said nothing":       {"", false},
		"other conversation": {"conv-new", false},
	} {
		t.Run(name, func(t *testing.T) {
			st := &hookMoveSteps{mission: "the full brief", workspace: "/sandbox/wt",
				carried: &session.AgentConversationData{Agent: "claude", ID: "conv-outgoing-42"}}
			st.settleCarry(tc.resumed)
			if tc.want {
				require.Equal(t, session.HandoffConversation{Carried: true}, st.conversation())
				require.Contains(t, st.mission, "your conversation came with it")
				return
			}
			require.Nil(t, st.carried)
			require.Equal(t, "the full brief", st.mission)
			require.False(t, st.conversation().Carried)
			require.Contains(t, st.conversation().CarryFailure, "stays in the sandbox user's store under conversation conv-outgoing-42")
		})
	}
}
