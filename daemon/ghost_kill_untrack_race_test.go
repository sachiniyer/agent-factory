package daemon

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The kill tail's untrack guard must NOT treat an empty targetID as a wildcard
// that matches any tracked same-key occupant. A legacy ghost record persisted
// with no stable ID resolves to (instance==nil, targetID==""), and a live
// same-title successor that a racing title-reuse registered into m.instances
// mid-kill would be untracked by the old stableIDMatchesForDaemon wildcard —
// leaving a running session invisible and unmanaged. The narrowed guard mirrors
// the --forget-record path's P3-2 fix (#8286): only current==nil (the normal
// ghost kill, key unoccupied) and current==instance (the live kill) untrack
// unconditionally; a foreign same-key entry is untracked only when its stable ID
// equals the non-empty targetID.

// newLegacyEmptyIDGhostManager seeds a ghost row persisted with NO stable ID
// (the legacy shape: a Loading row older TUI binaries stranded on disk, which
// isLegacyTransientGhost excludes from the durable ID backfill). failLoadFor
// makes refresh refuse to materialize it, so KillSession reaches the untrack
// tail with instance==nil and targetID=="" — the exact shape the wildcard
// guard mishandled.
//
// The row is written via seedDiskInstanceData (raw, skipping ForStorage) so its
// transient Loading status survives on disk — appendInstanceData would recompute
// Status from Liveness and settle it to Lost, which the refresh would then
// backfill a stable ID onto.
func newLegacyEmptyIDGhostManager(t *testing.T, title string) (*Manager, string, string) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)
	seedDiskInstanceData(t, repo.ID, session.InstanceData{
		ID:          "", // legacy: no stable ID
		Title:       title,
		Path:        repoPath,
		TmuxName:    "af_" + title,
		Status:      session.Loading, // legacy transient ghost — excluded from ID backfill
		Liveness:    session.LiveLost,
		BackendType: "local",
		Worktree:    session.GitWorktreeData{RepoPath: repoPath, WorktreePath: repoPath + "/wt"},
	})
	failLoadFor(t, title)
	manager, err := NewManager(config.DefaultConfig())
	require.NoError(t, err)
	manager.mu.Lock()
	_, live := manager.instances[daemonInstanceKey(repo.ID, title)]
	manager.mu.Unlock()
	require.False(t, live, "precondition: the row must fail to materialize, or this exercises the live branch")
	return manager, repo.ID, repoPath
}

// registerSuccessorUnderKey is the racing create's commit, simulated inside the
// kill's mid-flight window: it registers a live successor instance under the same
// repo+title key and persists its record to disk — exactly what the create family
// does under m.mu with no op-lock and no killsInFlight check.
//
// The successor's record is written via seedDiskInstanceData (raw) so it lands
// regardless of the tombstoned ghost's settled status — appendInstanceData would
// refuse a non-Loading same-title row.
func registerSuccessorUnderKey(t *testing.T, m *Manager, repoID, repoPath, title, successorID string) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: repoPath, Program: "claude"})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)
	seedDiskInstanceData(t, repoID, session.InstanceData{
		ID:          successorID,
		Title:       title,
		Path:        repoPath,
		Status:      session.Running,
		Liveness:    session.LiveRunning,
		BackendType: "local",
	})
	key := daemonInstanceKey(repoID, title)
	m.mu.Lock()
	m.instances[key] = inst
	m.mu.Unlock()
	return inst
}

// TestGhostKillLegacyEmptyID_MustNotUntrackRacingSuccessor is the deterministic
// reproduction. A legacy no-ID ghost is killed; while the kill is mid-flight
// (inside ghostCleanupWorktree, after the tombstone, before the record delete),
// a same-title create commits a live successor into m.instances and onto disk.
// With the wildcard guard the successor was untracked; with the narrowed guard
// it stays tracked.
func TestGhostKillLegacyEmptyID_MustNotUntrackRacingSuccessor(t *testing.T) {
	manager, repoID, repoPath := newLegacyEmptyIDGhostManager(t, "ghost")
	key := daemonInstanceKey(repoID, "ghost")

	// tmux confirms dead so ghostCleanup reaches the worktree arm.
	stubGhostTmux(t, tmux.PaneStateKnown, nil)

	// The racing create commits inside the kill's window: the hook fires after
	// the tombstone write and before the record delete, so the successor lands
	// in m.instances and on disk before the untrack tail runs.
	var successor *session.Instance
	prevWT := ghostCleanupWorktree
	ghostCleanupWorktree = func(data *session.InstanceData, title string, _ func(*session.InstanceData) error) (git.CleanupState, error, <-chan error) {
		successor = registerSuccessorUnderKey(t, manager, repoID, repoPath, "ghost", "successor-id")
		return git.CleanupSettled, nil, nil
	}
	t.Cleanup(func() { ghostCleanupWorktree = prevWT })

	_, err := manager.KillSession(KillSessionRequest{Title: "ghost", RepoID: repoID})
	require.NoError(t, err)
	require.NotNil(t, successor, "the hook ran and registered the successor")

	// THE FIX: the successor stays tracked. The empty targetID must NOT be a
	// wildcard that untracks a live same-key entry the kill did not resolve.
	manager.mu.Lock()
	tracked := manager.instances[key]
	manager.mu.Unlock()
	assert.Same(t, successor, tracked,
		"the racing successor must NOT be untracked by a legacy no-ID ghost kill — "+
			"a running session becoming invisible leaves it unmanaged (noteAliveObservationLocked / admitHostWake stop applying)")
}

// TestGhostKillLegacyEmptyID_NoSuccessorStillUntracks is the regression guard
// for the normal ghost kill: with no same-key successor registered mid-kill, the
// empty-ID ghost kill still untracks (current==nil arm). The narrow guard must
// not leave a stale entry behind when the key is genuinely unoccupied.
func TestGhostKillLegacyEmptyID_NoSuccessorStillUntracks(t *testing.T) {
	manager, repoID, _ := newLegacyEmptyIDGhostManager(t, "ghost")
	key := daemonInstanceKey(repoID, "ghost")

	stubGhostTmux(t, tmux.PaneStateKnown, nil)
	stubGhostWorktree(t, git.CleanupSettled, nil)

	_, err := manager.KillSession(KillSessionRequest{Title: "ghost", RepoID: repoID})
	require.NoError(t, err)

	manager.mu.Lock()
	_, tracked := manager.instances[key]
	manager.mu.Unlock()
	assert.False(t, tracked,
		"the empty-ID ghost kill must still untrack when the key is unoccupied (current==nil)")
	assert.True(t, diskRowGone(t, repoID, "ghost"), "the legacy ghost row's record is deleted")
}

// TestGhostKillNonEmptyID_LiveKillStillUntracks is the regression guard for the
// live-instance kill arm (current==instance): a non-empty targetID kill of a
// tracked live session must still untrack the entry it resolved.
func TestGhostKillNonEmptyID_LiveKillStillUntracks(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	key := daemonInstanceKey(repoID, "live")
	inst, err := session.NewInstance(session.InstanceOptions{Title: "live", Path: repoPath, Program: "claude"})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)
	require.NotEmpty(t, inst.ID)
	require.NoError(t, appendInstanceData(repoID, inst.ToInstanceData()))
	manager.mu.Lock()
	manager.instances[key] = inst
	manager.mu.Unlock()

	_, err = manager.KillSession(KillSessionRequest{Title: "live", RepoID: repoID})
	require.NoError(t, err)

	manager.mu.Lock()
	_, tracked := manager.instances[key]
	manager.mu.Unlock()
	assert.False(t, tracked, "the live kill (current==instance) must still untrack its resolved entry")
	assert.True(t, diskRowGone(t, repoID, "live"), "the live session's record is deleted")
}

// TestGhostKillLegacyEmptyID_MustNotDeleteRacingSuccessorRecord extends the
// untrack-race coverage (#8389/#8396) to the durable-row delete arm. The
// kill's tail operated purely on the stale ghost snapshot resolved before the
// tombstone: when the ghost's ID was empty, DeleteInstanceByStableID treated
// "" as a title wildcard and matched ANY same-titled row — including a
// successor a racing same-title create committed mid-kill. The successor's
// freshly persisted durable record vanished from disk while the kill returned
// success, leaving a running session with no row.
//
// The successor is injected inside ghostCleanupWorktree (after the tombstone,
// before the record delete) — the same injection point as the existing
// untrack-race test, the only such window a deterministic test can hit because
// the create admits while the ghost's Loading row is in flight. After the fix
// the kill tail's delete refuses a same-title row whose stored ID is the
// successor's, never the ghost's, and the successor's durable record survives.
func TestGhostKillLegacyEmptyID_MustNotDeleteRacingSuccessorRecord(t *testing.T) {
	manager, repoID, repoPath := newLegacyEmptyIDGhostManager(t, "ghost")

	// tmux confirms dead so ghostCleanup reaches the worktree arm — and hence
	// the record delete after it.
	stubGhostTmux(t, tmux.PaneStateKnown, nil)

	// The racing create commits inside the kill's window: the hook fires after
	// the tombstone write and persists the successor's Running row to disk
	// (overwriting the tombstoned ghost's Loading row).
	var successor *session.Instance
	prevWT := ghostCleanupWorktree
	ghostCleanupWorktree = func(data *session.InstanceData, title string, _ func(*session.InstanceData) error) (git.CleanupState, error, <-chan error) {
		successor = registerSuccessorUnderKey(t, manager, repoID, repoPath, "ghost", "successor-id")
		return git.CleanupSettled, nil, nil
	}
	t.Cleanup(func() { ghostCleanupWorktree = prevWT })

	_, err := manager.KillSession(KillSessionRequest{Title: "ghost", RepoID: repoID})
	require.NoError(t, err)
	require.NotNil(t, successor, "the hook ran and registered the successor")

	// THE FIX (durable arm): the successor's record survives on disk. With the
	// wildcard guard the empty targetID would have matched the successor's
	// fresh non-empty-id row and deleted it from under the running session.
	assert.False(t, diskRowGone(t, repoID, "ghost"),
		"the racing successor's durable record must NOT be deleted by deleting the legacy ghost row by title")
	if rec := recordFor(t, repoID, "ghost"); rec != nil {
		assert.Equal(t, "successor-id", rec.ID,
			"the surviving durable row belongs to the successor, not the legacy ghost")
	}

	// AND the successor stays tracked in memory (#8389/#8396, already covered).
	key := daemonInstanceKey(repoID, "ghost")
	manager.mu.Lock()
	tracked := manager.instances[key]
	manager.mu.Unlock()
	assert.Same(t, successor, tracked,
		"the racing successor must stay tracked, and its durable record must stay too — both ends of its lifecycle are owned by it now")
}

// TestGhostKillLegacyEmptyID_SkipsDestructiveTeardownWhenSuccessorCommitsAtTombstone
// pins the post-tombstone pre-cleanup gate. The create family holds no
// per-session op-lock and no killsInFlight claim (manager_create.go commits
// under m.mu only), so a same-title create admitted between this kill's
// tombstone write and the destructive tail commits a live successor (instance +
// durable row) under the same key BEFORE ghostCleanup runs. The kill's recorded
// tmux name, worktree path and durable row are all now the successor's own,
// and the kill must short-circuit before doing anything destructive with its
// stale snapshot — neither ghostKillTmuxByName nor ghostCleanupWorktree nor
// deleteSessionRecord may fire. Without the pre-cleanup gate the kill would
// issue kill-session against the by-now-successor's tmux name (reaped as a
// process tree) and remove the worktree path before the delete's identity
// refusal could help.
func TestGhostKillLegacyEmptyID_SkipsDestructiveTeardownWhenSuccessorCommitsAtTombstone(t *testing.T) {
	manager, repoID, repoPath := newLegacyEmptyIDGhostManager(t, "ghost")
	key := daemonInstanceKey(repoID, "ghost")

	// ghostKillTmuxByName and ghostCleanupWorktree record every call: with the
	// pre-cleanup gate firing, both stay empty. Zero is a meaningful answer
	// here, not an absence of coverage — it is how "destructive cleanup was
	// skipped" is observed.
	tmuxCalls := stubGhostTmux(t, tmux.PaneStateKnown, nil)
	wtCalls := stubGhostWorktree(t, git.CleanupSettled, nil)

	// The racing create commits at the tombstone's write seam: the stub
	// forwards to the real persist and, once the tombstone is durable,
	// registers a successor under the kill's exact key and overwrites the
	// tombstoned ghost's Loading row wholesale. create itself takes no op-lock
	// and no killsInFlight claim, so this commit happens with the kill holding
	// both fences — exactly the timing the report describes.
	var successor *session.Instance
	prevTomb := killTombstonePersist
	killTombstonePersist = func(rid string, data session.InstanceData) error {
		if err := prevTomb(rid, data); err != nil {
			return err
		}
		if successor == nil {
			successor = registerSuccessorUnderKey(t, manager, repoID, repoPath, "ghost", "successor-id")
		}
		return nil
	}
	t.Cleanup(func() { killTombstonePersist = prevTomb })

	_, err := manager.KillSession(KillSessionRequest{Title: "ghost", RepoID: repoID})
	require.NoError(t, err)
	require.NotNil(t, successor, "the tombstone seam fired and registered the successor")

	// THE FIX: ghostCleanup was skipped because the post-tombstone re-check saw
	// the successor. With the gate absent the original repro test reached
	// kill-session-and-reap (one tmux call) before the worktree arm, and then
	// the record delete — every destructive arm a same-title successor now owns.
	assert.Empty(t, *tmuxCalls,
		"the ghost's recorded tmux name must NOT be killed once a same-title successor owns the key")
	assert.Equal(t, 0, *wtCalls,
		"the ghost's stale worktree snapshot must NOT be torn down once a same-title successor owns the key")

	// The successor's durable record and in-memory tracking survive unharmed.
	assert.False(t, diskRowGone(t, repoID, "ghost"),
		"the durable delete must not even be reached")
	manager.mu.Lock()
	tracked := manager.instances[key]
	manager.mu.Unlock()
	assert.Same(t, successor, tracked,
		"the successor stays tracked — the kill never untracks it, by name or by stable id")
}

// TestDeleteInstanceByStableID_EmptyIDRefusesNonEmptySuccessorRow is the focused
// storage-level regression for the durable-arm gate. An empty targetID (the
// legacy empty-ID ghost kill shape) must NOT match a same-titled record whose
// stored ID is the successor's: the row belongs to a running session the kill
// cannot prove it owns, and deleting it would leave that session with no durable
// record. A true legacy ghost's own empty-ID row still deletes (#8396 follow-up).
func TestDeleteInstanceByStableID_EmptyIDRefusesNonEmptySuccessorRow(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	const repoID = "ghost-successor-row"
	rows := []session.InstanceData{
		{ID: "successor-id", Title: "ghost"}, // successor a concurrent create committed
	}
	seedRows, err := json.Marshal(rows)
	require.NoError(t, err)
	require.NoError(t, config.LoadState().SaveInstances(repoID, seedRows))

	storage, err := session.NewStorage(config.LoadState(), repoID)
	require.NoError(t, err)

	// Empty caller ID must NOT wildcard-match the successor's non-empty row.
	deleted, err := storage.DeleteInstanceByStableID("ghost", "")
	require.NoError(t, err, "a refused delete is not an error — it is a stale-id no-op")
	assert.False(t, deleted, "an empty caller ID (legacy ghost kill) must not delete a non-empty successor row")

	// The successor's row is untouched.
	rec := recordFor(t, repoID, "ghost")
	require.NotNil(t, rec, "the successor's durable record must survive")
	assert.Equal(t, "successor-id", rec.ID, "the surviving row is the successor's, byte-for-byte")

	// The legacy ghost's OWN empty-ID row still deletes: this is the legitimate
	// empty/empty legacy-compat arm the gate retains.
	require.NoError(t, config.LoadState().SaveInstances(repoID, mustMarshalRows(t,
		[]session.InstanceData{{ID: "", Title: "ghost"}})))
	deleted, err = storage.DeleteInstanceByStableID("ghost", "")
	require.NoError(t, err)
	assert.True(t, deleted, "an empty caller ID still deletes the ghost's own empty-ID legacy row")
	assert.True(t, diskRowGone(t, repoID, "ghost"),
		"the legacy ghost's own empty-id row is gone after the legitimate delete")
}

// mustMarshalRows is a small JSON helper local to the regression test, named
// to read in line with the surrounding assertion.
func mustMarshalRows(t *testing.T, rows []session.InstanceData) []byte {
	t.Helper()
	out, err := json.Marshal(rows)
	require.NoError(t, err)
	return out
}

// TestGhostCleanup_PreArmsBailWhenSuccessorPresent pins the in-arm
// successor gate at the unit level. When successorSuperseded returns true
// from the start (a successor was already committed before ghostCleanup
// runs, but after the kill's single pre-cleanup gate check), the gate must
// prevent EVERY destructive arm: no by-name tmux kill, no worktree remove,
// and the superseded bool must be true so the caller short-circuits.
//
// This is the case the one-shot pre-cleanup gate in killSessionRequestedBy
// cannot cover: a create that commits in the microsecond window between that
// check and ghostCleanup's first arm. Without the in-arm re-check, both arms
// would fire on the stale snapshot.
func TestGhostCleanup_PreArmsBailWhenSuccessorPresent(t *testing.T) {
	tmuxCalls := stubGhostTmux(t, tmux.PaneStateKnown, nil)
	wtCalls := stubGhostWorktree(t, git.CleanupSettled, nil)

	data := &session.InstanceData{
		Title:    "ghost",
		Program:  "claude",
		TmuxName: "af_ghost",
		Worktree: session.GitWorktreeData{
			RepoPath:     "/tmp/repo",
			WorktreePath: "/tmp/wt",
			SessionName:  "ghost",
			BranchName:   "af/ghost",
		},
	}

	_, _, superseded := ghostCleanup(data, "ghost", nil, func() bool { return true })

	assert.True(t, superseded, "ghostCleanup must report superseded when the gate fires before the first arm")
	assert.Empty(t, *tmuxCalls, "no by-name tmux kill may fire once a successor owns the key")
	assert.Equal(t, 0, *wtCalls, "no worktree remove may fire once a successor owns the key")
}

// TestGhostCleanup_WorktreeArmBailsWhenSuccessorCommitsMidTmux covers the
// successor that commits AFTER the first tmux kill has already fired but
// BEFORE the worktree arm. The in-arm gate re-checks before each arm, so the
// worktree remove and branch delete are prevented even though the first
// by-name tmux kill was not (the successor was not yet tracked when that
// arm's gate ran). The superseded bool must be true.
func TestGhostCleanup_WorktreeArmBailsWhenSuccessorCommitsMidTmux(t *testing.T) {
	var tmuxCount int
	prevTmux := ghostKillTmuxByName
	ghostKillTmuxByName = func(name string) (tmux.PaneState, bool, error) {
		tmuxCount++
		return tmux.PaneStateKnown, false, nil
	}
	t.Cleanup(func() { ghostKillTmuxByName = prevTmux })
	wtCalls := stubGhostWorktree(t, git.CleanupSettled, nil)

	data := &session.InstanceData{
		Title:    "ghost",
		Program:  "claude",
		TmuxName: "af_ghost",
		Worktree: session.GitWorktreeData{
			RepoPath:     "/tmp/repo",
			WorktreePath: "/tmp/wt",
			SessionName:  "ghost",
			BranchName:   "af/ghost",
		},
	}

	callCount := 0
	_, _, superseded := ghostCleanup(data, "ghost", nil, func() bool {
		callCount++
		return callCount > 1
	})

	assert.True(t, superseded, "ghostCleanup must report superseded when the gate fires before the worktree arm")
	assert.Equal(t, 1, tmuxCount, "the first tmux kill fires because the successor was not yet tracked")
	assert.Equal(t, 0, *wtCalls, "the worktree arm must be skipped once the successor is tracked")
}

// TestGhostCleanup_NilGateRunsArmsUnchanged is the regression guard: with no
// successor gate (nil), ghostCleanup must fire every destructive arm exactly
// as before the fix. The superseded bool must be false, and both arms must run.
func TestGhostCleanup_NilGateRunsArmsUnchanged(t *testing.T) {
	tmuxCalls := stubGhostTmux(t, tmux.PaneStateKnown, nil)
	wtCalls := stubGhostWorktree(t, git.CleanupSettled, nil)

	data := &session.InstanceData{
		Title:    "ghost",
		Program:  "claude",
		TmuxName: "af_ghost",
		Worktree: session.GitWorktreeData{
			RepoPath:     "/tmp/repo",
			WorktreePath: "/tmp/wt",
			SessionName:  "ghost",
			BranchName:   "af/ghost",
		},
	}

	_, _, superseded := ghostCleanup(data, "ghost", nil, nil)

	assert.False(t, superseded, "superseded must be false when no gate is supplied")
	assert.Equal(t, []string{"af_ghost"}, *tmuxCalls, "the tmux kill must fire unchanged with no gate")
	assert.Equal(t, 1, *wtCalls, "the worktree cleanup must fire unchanged with no gate")
}

// TestGhostKillLegacyEmptyID_PostGateSuccessorSkipsWorktreeArm is the
// end-to-end regression through KillSession. A legacy empty-ID ghost is
// killed; the pre-cleanup gate passes (no successor yet). Then, exactly
// when the FIRST destructive arm fires (inside ghostKillTmuxByName), a
// same-title create commits a live successor under the key — overwriting
// the tombstoned ghost's row on disk and registering the successor in
// m.instances. This is the window the one-shot gate cannot see.
//
// With the in-arm re-check, the worktree arm is skipped (the successor is
// now tracked), the kill reports success, and the successor stays tracked
// with its durable record intact. Without the fix, both arms fired on the
// stale snapshot: the by-name tmux kill destroyed the successor's pane and
// the worktree arm ran git worktree remove -f / git branch -D on the path
// the successor now occupies.
func TestGhostKillLegacyEmptyID_PostGateSuccessorSkipsWorktreeArm(t *testing.T) {
	manager, repoID, repoPath := newLegacyEmptyIDGhostManager(t, "ghost")
	key := daemonInstanceKey(repoID, "ghost")

	// The successor's commit is injected at the FIRST destructive arm:
	// the pre-cleanup gate has already passed, and ghostKillTmuxByName is
	// about to fire. This is strictly AFTER the one-shot gate check and
	// BEFORE the worktree arm — the exact window the bug report describes.
	var (
		successor          *session.Instance
		successorCommitted bool
		killed             []string
	)
	prevTmux := ghostKillTmuxByName
	ghostKillTmuxByName = func(name string) (tmux.PaneState, bool, error) {
		if !successorCommitted {
			successorCommitted = true
			successor = registerSuccessorUnderKey(t, manager, repoID, repoPath, "ghost", "successor-id")
		}
		killed = append(killed, name)
		return tmux.PaneStateKnown, false, nil
	}
	t.Cleanup(func() { ghostKillTmuxByName = prevTmux })

	wtCalls := stubGhostWorktree(t, git.CleanupSettled, nil)

	_, err := manager.KillSession(KillSessionRequest{Title: "ghost", RepoID: repoID})
	require.NoError(t, err, "the kill reports success — the successor now owns the lifecycle")
	require.NotNil(t, successor, "the successor was committed during the first destructive arm")
	require.True(t, successorCommitted, "the successor committed inside the tmux kill seam")

	// The first tmux kill is unavoidable: the successor was registered INSIDE
	// that call, so the in-arm gate before it saw no successor. But the in-arm
	// gate before the WORKTREE arm must catch it and prevent the destructive
	// git worktree remove -f / git branch -D.
	assert.Equal(t, []string{"af_ghost"}, killed,
		"only the first tmux kill fires — the successor was registered inside it")
	assert.Equal(t, 0, *wtCalls,
		"the worktree arm must NOT fire once a successor is tracked under the key — "+
			"git worktree remove -f / git branch -D would destroy the successor's workspace")

	// The successor's durable record survives: the caller short-circuited on
	// superseded=true before the record delete could run.
	assert.False(t, diskRowGone(t, repoID, "ghost"),
		"the successor's durable record must survive — the kill returned before the delete")
	if rec := recordFor(t, repoID, "ghost"); rec != nil {
		assert.Equal(t, "successor-id", rec.ID,
			"the surviving durable row belongs to the successor, not the legacy ghost")
	}

	// The successor stays tracked in memory.
	manager.mu.Lock()
	tracked := manager.instances[key]
	manager.mu.Unlock()
	assert.Same(t, successor, tracked,
		"the successor must stay tracked — the kill never untracks it")
}

// TestGhostKillLegacyEmptyID_PreArmSuccessorSkipsAllArms is the end-to-end
// regression for a successor committed between the pre-cleanup gate check and
// the FIRST in-arm gate. The successor's runtime (tmux pane, worktree, branch)
// must be untouched: neither destructive arm fires. This is the primary
// guarantee the bug report recommends — re-checking the gate immediately before
// each destructive arm.
//
// The successor is injected at the ghostTmuxNames boundary (called inside
// ghostCleanup, before the first in-arm gate), simulating a create that
// commits after the pre-cleanup gate but before any arm.
func TestGhostKillLegacyEmptyID_PreArmSuccessorSkipsAllArms(t *testing.T) {
	manager, repoID, repoPath := newLegacyEmptyIDGhostManager(t, "ghost")
	key := daemonInstanceKey(repoID, "ghost")

	// Both arms record calls; with the in-arm gate firing before the first
	// arm, both stay at zero.
	tmuxCalls := stubGhostTmux(t, tmux.PaneStateKnown, nil)
	wtCalls := stubGhostWorktree(t, git.CleanupSettled, nil)

	// The successor commits before ghostCleanup's first in-arm gate runs.
	// We hook a dedicated gate seam (beforeGhostCleanupArms) that fires
	// inside ghostCleanup, after the pre-cleanup gate but before the first
	// tmux kill — exactly the window the one-shot gate cannot cover.
	var successor *session.Instance
	prevHook := beforeGhostCleanupArms
	beforeGhostCleanupArms = func() {
		if successor == nil {
			successor = registerSuccessorUnderKey(t, manager, repoID, repoPath, "ghost", "successor-id")
		}
	}
	t.Cleanup(func() { beforeGhostCleanupArms = prevHook })

	_, err := manager.KillSession(KillSessionRequest{Title: "ghost", RepoID: repoID})
	require.NoError(t, err, "the kill reports success — the successor now owns the lifecycle")
	require.NotNil(t, successor, "the successor was committed before the first in-arm gate")

	// With a successor tracked before the first in-arm gate, NO destructive
	// arm may fire — the gate catches it before the tmux kill.
	assert.Empty(t, *tmuxCalls,
		"the by-name tmux kill must NOT fire once a successor owns the key — "+
			"it would destroy the successor's just-spawned agent pane")
	assert.Equal(t, 0, *wtCalls,
		"the worktree arm must NOT fire once a successor owns the key — "+
			"git worktree remove -f / git branch -D would destroy the successor's workspace")

	// The successor's durable record and in-memory tracking survive unharmed.
	assert.False(t, diskRowGone(t, repoID, "ghost"),
		"the successor's durable record must survive")
	if rec := recordFor(t, repoID, "ghost"); rec != nil {
		assert.Equal(t, "successor-id", rec.ID,
			"the surviving durable row belongs to the successor")
	}
	manager.mu.Lock()
	tracked := manager.instances[key]
	manager.mu.Unlock()
	assert.Same(t, successor, tracked,
		"the successor must stay tracked — the kill never untracks it")
}
