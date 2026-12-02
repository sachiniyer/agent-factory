package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sessiongit "github.com/sachiniyer/agent-factory/session/git"
)

// TestSetBranchOwnershipNotify_DaemonPathPersistsFlippedFlagThroughInstanceData
// pins the daemon-relevant wiring the fix rides on: the recover/respawn entry
// point installs instance.SetBranchOwnershipNotify(m.rebuildTeardownNotify(repoID))
// — a func(*Instance) error — and the GitWorktree fires it inside
// RebuildFreshFromRecordedBase the instant af's `git branch` succeeds, before the
// unbounded `worktree add`. This test proves the wrapper's closure captures the
// instance and that firing it reads the FRESHLY-flipped branchCreatedByUs through
// i.ToInstanceData() (the exact read persistInstanceData performs), so the
// durable row the daemon writes lands `true` beside the durable ref git just made
// — closing the #8066 crash window that a SIGKILL/OOM during `worktree add`
// would otherwise strand as a durable ref beside a persisted `false`.
//
// The rebuild's `worktree add` is made to fail (an occupied destination, standing
// in for the crash mid-add: ref durable, worktree not) so the only successful
// step before the failure is the durable arm.
func TestSetBranchOwnershipNotify_DaemonPathPersistsFlippedFlagThroughInstanceData(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repoRoot := initTempGitRepo(t)
	gitOut(t, repoRoot, "config", "user.email", "test@test.com")
	gitOut(t, repoRoot, "config", "user.name", "test")
	gitOut(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	const branch = "af/branch-ownership-wrapper"
	worktreePath := filepath.Join(t.TempDir(), "wt")
	gw, err := sessiongit.NewGitWorktreeFromStorage(repoRoot, worktreePath, "wrapper", branch, "", false, false)
	require.NoError(t, err)

	// An Instance with the worktree attached, the way FromInstanceData hands the
	// daemon a gitWorktree before its recover entry point installs its callbacks.
	inst, err := NewInstance(InstanceOptions{Title: "wrapper", Path: repoRoot, Program: "claude"})
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)
	require.False(t, inst.BranchOwnershipNotifyInstalledForTest(),
		"no durable writer is installed before the entry point arms one")

	// The daemon's notify is a whole-row persist of i.ToInstanceData(); a real
	// rebuild flips branchCreatedByUs true on the gitWorktree right before firing
	// it, so the persisted record must carry true.
	var persistedBranchCreatedByUs *bool
	persistCalls := 0
	inst.SetBranchOwnershipNotify(func(i *Instance) error {
		persistCalls++
		// Planted here, after `git branch`, because Setup's gate now refuses an occupant that exists beforehand (#8082).
		require.NoError(t, os.MkdirAll(worktreePath, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(worktreePath, "occupant.txt"),
			[]byte("pre-existing"), 0o644))
		data := i.ToInstanceData()
		persistedBranchCreatedByUs = data.Worktree.BranchCreatedByUs
		return nil
	})
	require.True(t, inst.BranchOwnershipNotifyInstalledForTest(),
		"SetBranchOwnershipNotify must arm the durable writer on the worktree")

	// The notify above occupies the destination, so `worktree add` fails AFTER
	// `git branch` has made the ref durable and the durable arm has fired — the
	// create-then-fail shape that surfaces the crash window without an actual
	// SIGKILL.
	rebuildErr := boundedRebuild(t, gw)
	require.Error(t, rebuildErr, "the occupied destination must fail the add after the ref was created")

	require.Equal(t, 1, persistCalls,
		"the durable arm must fire exactly once, inside the crash window before the add")
	require.NotNil(t, persistedBranchCreatedByUs)
	assert.True(t, *persistedBranchCreatedByUs,
		"the instance-level notify must read the freshly-flipped branchCreatedByUs through ToInstanceData() — "+
			"the durable row a daemon writes lands true beside the durable ref, closing the #8066 crash window")
}

// TestSetBranchOwnershipNotify_NilWaiverIsStatedAndTolerated pins the explicit
// nil waiver the headless agent-server carries (installAgentServerRebuildCallbacks
// in the daemon): that process owns no session row a whole-row persist could
// write, so it calls SetBranchOwnershipNotify(nil) — which must (a) be recorded
// as a stated waiver rather than an undocumented gap, (b) install NO writer, and
// (c) let the pre-add arm fire nothing rather than refuse — a refusal would
// break agent-server relaunch.
func TestSetBranchOwnershipNotify_NilWaiverIsStatedAndTolerated(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repoRoot := initTempGitRepo(t)
	gitOut(t, repoRoot, "config", "user.email", "test@test.com")
	gitOut(t, repoRoot, "config", "user.name", "test")
	gitOut(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	const branch = "af/ownership-waiver"
	worktreePath := filepath.Join(t.TempDir(), "wt")
	// The shape the agent-server carries: an adopted worktree whose flag reads
	// af-owned, no durable writer installed.
	gitOut(t, repoRoot, "branch", "--", branch, "HEAD")
	gw, err := sessiongit.NewGitWorktreeFromStorage(repoRoot, worktreePath, "waiver", branch, "", false, true)
	require.NoError(t, err)

	inst, err := NewInstance(InstanceOptions{Title: "waiver", Path: repoRoot, Program: "claude"})
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)

	inst.SetBranchOwnershipNotify(nil)
	assert.True(t, inst.BranchOwnershipNotifyWaivedForTest(),
		"the explicit nil waiver must be recorded as a stated decision")
	assert.False(t, inst.BranchOwnershipNotifyInstalledForTest(),
		"the waiver installs no durable writer")

	// The rebuild the agent-server's relaunch runs must proceed with the arm
	// in-memory only: a nil callback fires nothing rather than refusing.
	require.NoError(t, gw.RebuildFromExistingBranch(),
		"a nil ownership callback must keep the rebuild's in-memory posture, not refuse it")
	assert.True(t, gw.BranchCreatedByUs(), "the af-owned flag is preserved in memory")
	_, statErr := os.Stat(worktreePath)
	assert.NoError(t, statErr, "the rebuild places the worktree under the waiver")

	// A later non-nil install clears the waiver again.
	inst.SetBranchOwnershipNotify(func(*Instance) error { return nil })
	assert.False(t, inst.BranchOwnershipNotifyWaivedForTest(),
		"installing a real writer clears the waiver")
	assert.True(t, inst.BranchOwnershipNotifyInstalledForTest())
}

// boundedRebuild runs RebuildFreshFromRecordedBase under a bound so a stalled git
// command cannot hang the test (#3424).
func boundedRebuild(t *testing.T, gw *sessiongit.GitWorktree) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- gw.RebuildFreshFromRecordedBase() }()
	select {
	case err := <-done:
		return err
	case <-time.After(60 * time.Second):
		t.Fatalf("RebuildFreshFromRecordedBase hung on a stalled git (#3424)")
		return nil
	}
}
