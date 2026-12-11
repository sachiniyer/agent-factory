package daemon

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
)

// markWorktreeRelocationUnresolved installs the in-memory RelocationRecovery
// record a cut-off bounded move leaves behind: neither candidate path is
// authoritative, and the record is the only thing that keeps a restarted row
// inert. It is the state keepUnrollableArchiveCommitted's unresolved-identity
// branch exists to serialize to disk.
func markWorktreeRelocationUnresolved(t *testing.T, inst *session.Instance, alternate string) {
	t.Helper()
	gw, err := inst.GetGitWorktree()
	require.NoError(t, err)
	require.NoError(t, gw.RestoreRelocationRecovery(sessiongit.RelocationRecovery{
		State:         sessiongit.RelocationRecoveryMoveUnknown,
		AlternatePath: alternate,
		IdentityKnown: true,
		Device:        1,
		Inode:         2,
		FileType:      uint32(0o040000),
	}))
}

// The unresolved-identity branch of keepUnrollableArchiveCommitted performs one
// whole-row persist to serialize the in-memory RelocationRecovery record — the
// only writer of the marker that keeps a restarted row inert. That persist used
// the best-effort persistInstance and discarded its error, the identical
// undurable-claim bug #3448 fixed for keepIncompleteArchiveCommitted's sibling
// path: a failed persist left the pre-archive live row (with no recovery record)
// as the only on-disk state, yet the returned error named only the rollback
// cause — so the operator was never told a restart may re-spawn the agent and
// orphan the archived tree. These tests pin the fix: the persist error is joined
// into the returned failure with the callers' restart wording, mirroring the
// sibling branch and the daemon/archive.go callers.

// TestKeepUnrollableArchiveCommitted_UnresolvedPersistFailureIsSurfaced is the
// central assertion: when the relocation identity is unresolved AND the
// whole-row persist that would record it fails, the returned error must name
// BOTH the rollback cause and the persist failure with the restart hazard — not
// just the rollback cause as if the recovery record reached disk.
func TestKeepUnrollableArchiveCommitted_UnresolvedPersistFailureIsSurfaced(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst, srcPath := registerArchivable(t, manager, repoID, repoPath, "worker")

	// The cut-off move left the directory identity unresolved: the in-memory
	// RelocationRecovery record is what this branch's persist would carry to disk.
	// Install it before the archive transitions flip the instance inert (archived
	// sessions are started=false, and GetGitWorktree gates on started).
	markWorktreeRelocationUnresolved(t, inst, filepath.Join(filepath.Dir(srcPath), "old-candidate"))

	dest, derr := archivedWorktreePath(repoID, "worker")
	require.NoError(t, derr)
	require.NotEqual(t, dest, inst.GetWorktreePath(),
		"precondition: the bytes are at the pre-archive path, not the archive")
	require.Equal(t, srcPath, inst.GetWorktreePath())

	require.NoError(t, inst.Transition(session.BeginArchive()))
	require.NoError(t, inst.Transition(session.CommitArchive()))
	_, _, unresolved := inst.GetWorktreeRelocationCandidates()
	require.True(t, unresolved, "precondition: the relocation identity must be unresolved")

	// Fail the whole-row persist for this session's row only — the write that
	// would durably record the relocation recovery candidates.
	prev := testHookPersistInstanceData
	t.Cleanup(func() { testHookPersistInstanceData = prev })
	testHookPersistInstanceData = func(id string, data session.InstanceData) error {
		if id == repoID && data.Title == "worker" {
			return errors.New("no space left on device")
		}
		return prev(id, data)
	}

	_, ch := manager.events.subscribe()
	cause := errors.New("registration repair failed after the bytes moved home")
	_, _, err := manager.keepUnrollableArchiveCommitted(repoID, dest, inst, nil, cause)

	require.Error(t, err)
	require.ErrorIs(t, err, cause, "the original rollback cause must stay the primary cause")
	assert.Contains(t, err.Error(), "no space left on device",
		"the persist failure must be surfaced — not swallowed — so the operator can act on it")
	assert.Contains(t, err.Error(), "could not be recorded on disk",
		"the durability failure must be named distinctly from the rollback cause")
	assert.Contains(t, err.Error(), "a daemon restart may re-spawn the agent",
		"the restart hazard must be named: a failed persist leaves the pre-archive live row as the only on-disk state")
	assert.False(t, isMutationCommitted(err),
		"the plain double-failure shape must not claim committed: nothing reached disk")
	select {
	case ev := <-ch:
		t.Fatalf("no event may be published on the refused path, got %s", ev.Type)
	default:
	}

	// The recovery record never reached disk: the persist failed, so the on-disk
	// row is still the pre-archive live row a restart would reload as ordinary —
	// exactly the hazard the surfaced error now warns about.
	rec := recordFor(t, repoID, "worker")
	require.NotNil(t, rec, "the record must still exist — the persist failed, it was not deleted")
	assert.Nil(t, rec.Worktree.RelocationRecovery,
		"the relocation recovery record must NOT be on disk: the persist failed, so a restart reloads an ordinary live row")
}

// TestKeepUnrollableArchiveCommitted_UnresolvedPersistFailureStillSurfacesHookFailure
// is the #3460 consistency arm: the on-archive hook runs at the teardown
// chokepoint, before this branch, so a hookErr can be in flight on the
// undurable path too. The persist failure being joined must not displace the
// hook failure — the operator's cleanup command may already have mutated
// external resources, and being told only about the disk would send them
// looking at the wrong thing.
func TestKeepUnrollableArchiveCommitted_UnresolvedPersistFailureStillSurfacesHookFailure(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst, srcPath := registerArchivable(t, manager, repoID, repoPath, "worker")
	markWorktreeRelocationUnresolved(t, inst, filepath.Join(filepath.Dir(srcPath), "old-candidate"))

	dest, derr := archivedWorktreePath(repoID, "worker")
	require.NoError(t, derr)
	require.Equal(t, srcPath, inst.GetWorktreePath())

	require.NoError(t, inst.Transition(session.BeginArchive()))
	require.NoError(t, inst.Transition(session.CommitArchive()))
	_, _, unresolved := inst.GetWorktreeRelocationCandidates()
	require.True(t, unresolved, "precondition: the relocation identity must be unresolved")

	prev := testHookPersistInstanceData
	t.Cleanup(func() { testHookPersistInstanceData = prev })
	testHookPersistInstanceData = func(id string, data session.InstanceData) error {
		if id == repoID && data.Title == "worker" {
			return errors.New("no space left on device")
		}
		return prev(id, data)
	}

	cause := errors.New("registration repair failed after the bytes moved home")
	hookErr := errors.New("exit status 23: prune failed loudly")
	_, _, err := manager.keepUnrollableArchiveCommitted(repoID, dest, inst, hookErr, cause)

	require.Error(t, err)
	require.ErrorIs(t, err, cause, "the rollback cause stays primary")
	assert.Contains(t, err.Error(), "no space left on device",
		"the persist failure must be surfaced")
	assert.Contains(t, err.Error(), "a daemon restart may re-spawn the agent",
		"the restart hazard must be named")
	assert.Contains(t, err.Error(), "on-archive hook",
		"joining the persist error must not displace the hook failure the operator has to fix")
	assert.Contains(t, err.Error(), "exit status 23")
}

// TestKeepUnrollableArchiveCommitted_RefusedClaimPersistFailureIsSurfaced covers the
// other road into the same branch: the bytes provably left the archive (the
// worktree path no longer equals the archived path), so the committed claim is
// refused. This is the condition the existing
// TestKeepUnrollableArchiveCommitted_RefusesWhenBytesLeftTheArchive test exercises,
// but with the whole-row persist now failing — which the old code discarded and
// the fix must surface for the same restart-hazard reason.
func TestKeepUnrollableArchiveCommitted_RefusedClaimPersistFailureIsSurfaced(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst, srcPath := registerArchivable(t, manager, repoID, repoPath, "worker")
	require.NoError(t, inst.Transition(session.BeginArchive()))
	require.NoError(t, inst.Transition(session.CommitArchive()))

	dest, derr := archivedWorktreePath(repoID, "worker")
	require.NoError(t, derr)
	require.NotEqual(t, dest, inst.GetWorktreePath(),
		"precondition: the bytes are at the pre-archive path, not the archive")
	require.Equal(t, srcPath, inst.GetWorktreePath())

	prev := testHookPersistInstanceData
	t.Cleanup(func() { testHookPersistInstanceData = prev })
	testHookPersistInstanceData = func(id string, data session.InstanceData) error {
		if id == repoID && data.Title == "worker" {
			return errors.New("no space left on device")
		}
		return prev(id, data)
	}

	cause := errors.New("registration repair failed after the bytes moved home")
	_, _, err := manager.keepUnrollableArchiveCommitted(repoID, dest, inst, nil, cause)

	require.Error(t, err)
	require.ErrorIs(t, err, cause, "the refused-claim cause must stay the primary cause")
	assert.Contains(t, err.Error(), "no space left on device",
		"the persist failure must be surfaced on the path-moved road into the branch too")
	assert.Contains(t, err.Error(), "a daemon restart may re-spawn the agent",
		"the restart hazard must be named whenever the whole-row persist fails")
	assert.False(t, isMutationCommitted(err))
}

// TestKeepUnrollableArchiveCommitted_UnresolvedPersistSuccessDoesNotAddRestartWording
// is the decay guard, so the fix cannot become "always name a restart hazard":
// when the whole-row persist lands, the relocation recovery reaches disk and the
// restarted row is inert, so no restart warning is owed. The returned error is
// just the plain cause, exactly as before — and the on-disk row now carries the
// recovery record, which is the durability this branch exists to provide.
func TestKeepUnrollableArchiveCommitted_UnresolvedPersistSuccessDoesNotAddRestartWording(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst, srcPath := registerArchivable(t, manager, repoID, repoPath, "worker")
	markWorktreeRelocationUnresolved(t, inst, filepath.Join(filepath.Dir(srcPath), "old-candidate"))

	dest, derr := archivedWorktreePath(repoID, "worker")
	require.NoError(t, derr)
	require.Equal(t, srcPath, inst.GetWorktreePath())

	require.NoError(t, inst.Transition(session.BeginArchive()))
	require.NoError(t, inst.Transition(session.CommitArchive()))
	_, _, unresolved := inst.GetWorktreeRelocationCandidates()
	require.True(t, unresolved, "precondition: the relocation identity must be unresolved")

	cause := errors.New("registration repair failed after the bytes moved home")
	_, _, err := manager.keepUnrollableArchiveCommitted(repoID, dest, inst, nil, cause)

	require.Error(t, err)
	require.ErrorIs(t, err, cause, "the cause is unchanged when the persist succeeds")
	assert.NotContains(t, err.Error(), "a daemon restart may re-spawn the agent",
		"a successful persist records the recovery, so no restart hazard is owed")
	assert.NotContains(t, err.Error(), "could not be recorded on disk",
		"no durability failure happened, so none may be named")
	assert.False(t, isMutationCommitted(err),
		"the unresolved-identity branch keeps the plain shape regardless of the persist outcome")

	// The recovery record DID reach disk: the persist succeeded, so a restart
	// reloads the inert row rather than re-spawning the agent.
	rec := recordFor(t, repoID, "worker")
	require.NotNil(t, rec)
	require.NotNil(t, rec.Worktree.RelocationRecovery,
		"a successful persist must record the relocation recovery, keeping a restarted row inert")
}
