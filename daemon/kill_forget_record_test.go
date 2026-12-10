package daemon

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// `af sessions kill --forget-record` (#8265) — the daemon half. The contract
// under test: the record is dropped (instance row, tombstone bookkeeping,
// in-memory tracking) and NOTHING on disk is touched — no delete, no move,
// no `git worktree remove`, no branch deletion, no registration change.

// diskRowGone reports the title is absent from the repo's instances.json.
func diskRowGone(t *testing.T, repoID, title string) bool {
	t.Helper()
	raw, err := config.LoadRepoInstances(repoID)
	require.NoError(t, err)
	var rows []session.InstanceData
	require.NoError(t, json.Unmarshal(raw, &rows))
	for _, d := range rows {
		if d.Title == title {
			return false
		}
	}
	return true
}

// TestForgetSessionRecord_NeedsOperatorRowForgotten is the flag's core case:
// a row carrying the durable needs-operator mark is eligible, its record is
// dropped, and its worktree — directory contents, .git registration leaf and
// branch — is left byte-identical.
func TestForgetSessionRecord_NeedsOperatorRowForgotten(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst, wtPath := registerArchivable(t, manager, repoID, repoPath, "needs-op")
	branch := "af/needs-op"
	inst.SetKillNeedsOperator(&session.KillNeedsOperatorData{
		Kind:     session.KillNeedsOperatorIdentity,
		Path:     wtPath,
		Occupant: "refs/heads/other",
		Refusal:  "refusing to remove " + wtPath + ": git registers it with branch \"refs/heads/other\"",
		At:       time.Now(),
	})

	before := map[string]map[string]string{
		"worktree": treeFingerprint(t, wtPath),
		"repo":     treeFingerprint(t, repoPath),
	}

	data, info, err := manager.ForgetSessionRecord(ForgetSessionRecordRequest{
		Title: "needs-op", RepoID: repoID,
	})
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.Equal(t, wtPath, info.WorkspacePath)
	assert.Equal(t, "refs/heads/other", info.Occupant, "the recorded occupant is reported")
	assert.Equal(t, "left in place — inspect and remove by hand", info.Note)
	assert.Equal(t, "needs-op", data.Title)

	// The record is gone — from disk and from the live map.
	assert.True(t, diskRowGone(t, repoID, "needs-op"), "the session row must be deleted")
	manager.mu.Lock()
	_, tracked := manager.instances[daemonInstanceKey(repoID, "needs-op")]
	manager.mu.Unlock()
	assert.False(t, tracked, "the in-memory entry is dropped with the record")

	// Nothing on disk changed: the directory, its registration and the branch.
	assert.Equal(t, before["worktree"], treeFingerprint(t, wtPath), "the worktree must be byte-identical")
	assert.Equal(t, before["repo"], treeFingerprint(t, repoPath), "the repo — registration leaves included — must be byte-identical")
	out, gerr := exec.Command("git", "-C", repoPath, "show-ref", "--verify", "--quiet", "refs/heads/"+branch).CombinedOutput()
	require.NoError(t, gerr, "the branch must still exist: %s", string(out))
	list, gerr := exec.Command("git", "-C", repoPath, "worktree", "list", "--porcelain").CombinedOutput()
	require.NoError(t, gerr)
	assert.Contains(t, string(list), wtPath, "the worktree stays registered")
}

// TestForgetSessionRecord_LiveRowRefused: a live, cleanly killable session is
// refused — the flag must never be a lazy kill — and nothing changes.
func TestForgetSessionRecord_LiveRowRefused(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	_, wtPath := registerArchivable(t, manager, repoID, repoPath, "live-row")

	_, info, err := manager.ForgetSessionRecord(ForgetSessionRecordRequest{
		Title: "live-row", RepoID: repoID,
	})
	require.Error(t, err)
	assert.Nil(t, info)
	assert.Contains(t, err.Error(), "refused")
	assert.Contains(t, err.Error(), "af sessions kill")
	assert.False(t, diskRowGone(t, repoID, "live-row"), "a refused forget must keep the record")
	assert.True(t, exists(wtPath), "a refused forget must not touch the worktree")
}

// TestForgetSessionRecord_GhostRowByStableID: a disk-only row the refresh
// cannot materialize is --forget-record's main case, and it is reachable by
// stable id through the on-disk fallback — a lost/dead row is eligible.
func TestForgetSessionRecord_GhostRowByStableID(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	seedDiskInstanceData(t, repoID, session.InstanceData{
		ID:       "stable-ghost-1",
		Title:    "ghost-row",
		Path:     repoPath,
		Status:   session.Dead,
		Liveness: session.LiveDead,
	})

	data, info, err := manager.ForgetSessionRecord(ForgetSessionRecordRequest{
		ID: "stable-ghost-1", RepoID: repoID,
	})
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.Equal(t, "stable-ghost-1", data.ID)
	assert.Equal(t, repoPath, info.WorkspacePath, "a worktree-less row reports its recorded path")
	assert.True(t, diskRowGone(t, repoID, "ghost-row"), "the ghost row's record must be deleted")
}

// TestForgetSessionRecord_IdentityRefusedArchiveForgotten: an archived row
// whose recorded path is occupied by something that is not its worktree (the
// registration leaf remains but the occupant carries no .git pointer) is the
// identity refusal --forget-record serves.
func TestForgetSessionRecord_IdentityRefusedArchiveForgotten(t *testing.T) {
	manager, repoID, repoPath, _, archivedPath := seedPrunableArchive(t, "id-refused")

	// Replace the genuine archive with an unrelated directory: the listing's
	// stale leaf still reports the path, but the occupant no longer binds —
	// exactly what an ordinary kill refuses on identity grounds.
	require.NoError(t, os.RemoveAll(archivedPath))
	require.NoError(t, os.MkdirAll(archivedPath, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(archivedPath, "foreign.txt"), []byte("not af's"), 0644))
	before := treeFingerprint(t, archivedPath)

	_, info, err := manager.ForgetSessionRecord(ForgetSessionRecordRequest{
		Title: "id-refused", RepoID: repoID,
	})
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.Equal(t, archivedPath, info.WorkspacePath)
	assert.NotEmpty(t, info.Occupant)
	assert.Equal(t, "left in place — inspect and remove by hand", info.Note)

	assert.True(t, diskRowGone(t, repoID, "id-refused"))
	assert.Equal(t, before, treeFingerprint(t, archivedPath), "the occupying directory is left untouched")
	out, gerr := exec.Command("git", "-C", repoPath, "show-ref", "--verify", "--quiet", "refs/heads/af/id-refused").CombinedOutput()
	require.NoError(t, gerr, "the kept branch must still exist: %s", string(out))
}

// TestPruneForgetRecord_DryRunMarksAndApplyForgets: the prune counterpart.
// An identity-skipped row is marked forgettable on the dry run (which writes
// nothing), and --apply --forget-record drops its record while leaving the
// directory and branch in place.
func TestPruneForgetRecord_DryRunMarksAndApplyForgets(t *testing.T) {
	manager, repoID, repoPath, _, archivedPath := seedPrunableArchive(t, "prune-forget")

	require.NoError(t, os.RemoveAll(archivedPath))
	require.NoError(t, os.MkdirAll(archivedPath, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(archivedPath, "foreign.txt"), []byte("not af's"), 0644))
	before := treeFingerprint(t, archivedPath)

	// Dry run: listed as a forgettable skip, nothing changes.
	dry, err := manager.PruneSessions(PruneSessionsRequest{
		RepoID: repoID, OlderThan: "1ms",
	})
	require.NoError(t, err)
	require.Empty(t, dry.Candidates)
	require.Empty(t, dry.Forgotten, "a dry run forgets nothing")
	require.Len(t, dry.Skipped, 1)
	assert.True(t, dry.Skipped[0].Forgettable, "the identity skip must be marked forgettable")
	assert.Equal(t, "prune-forget", dry.Skipped[0].Title)
	assert.Equal(t, before, treeFingerprint(t, archivedPath), "a dry run writes nothing")
	assert.False(t, diskRowGone(t, repoID, "prune-forget"), "a dry run keeps the record")

	// Apply: the record is dropped, the directory and branch stay.
	applied, err := manager.PruneSessions(PruneSessionsRequest{
		RepoID: repoID, OlderThan: "1ms", Apply: true, ForgetRecord: true,
	})
	require.NoError(t, err)
	require.Empty(t, applied.Pruned)
	require.Len(t, applied.Forgotten, 1)
	forgotten := applied.Forgotten[0]
	assert.Equal(t, "prune-forget", forgotten.Title)
	assert.Equal(t, archivedPath, forgotten.WorkspacePath)
	assert.NotEmpty(t, forgotten.Occupant)
	assert.Equal(t, "left in place — inspect and remove by hand", forgotten.Note)

	assert.True(t, diskRowGone(t, repoID, "prune-forget"), "the apply drops the record")
	assert.Equal(t, before, treeFingerprint(t, archivedPath), "the directory is left in place")
	out, gerr := exec.Command("git", "-C", repoPath, "show-ref", "--verify", "--quiet", "refs/heads/af/prune-forget").CombinedOutput()
	require.NoError(t, gerr, "the branch must still exist: %s", string(out))
}

// TestPruneForgetRecord_ApplyWithoutFlagKeepsSkips: the same identity-skipped
// row under a plain --apply stays skipped — --forget-record is opt-in.
func TestPruneForgetRecord_ApplyWithoutFlagKeepsSkips(t *testing.T) {
	manager, repoID, _, _, archivedPath := seedPrunableArchive(t, "prune-noforget")

	require.NoError(t, os.RemoveAll(archivedPath))
	require.NoError(t, os.MkdirAll(archivedPath, 0755))

	applied, err := manager.PruneSessions(PruneSessionsRequest{
		RepoID: repoID, OlderThan: "1ms", Apply: true,
	})
	require.NoError(t, err)
	require.Empty(t, applied.Forgotten)
	require.Len(t, applied.Skipped, 1)
	assert.False(t, diskRowGone(t, repoID, "prune-noforget"), "without the flag the record stays")
}

// TestPruneForgetRecord_ApplyBoundOnlyKeepsUnconfirmedRows: an apply bound to
// a confirmed plan (Only) must not forget rows outside that plan — a skip
// that became forgettable after the confirmation keeps its record (#8286
// Codex).
func TestPruneForgetRecord_ApplyBoundOnlyKeepsUnconfirmedRows(t *testing.T) {
	manager, repoID, _, inst, archivedPath := seedPrunableArchive(t, "bound-forget")
	rowID := inst.ToInstanceData().ID

	require.NoError(t, os.RemoveAll(archivedPath))
	require.NoError(t, os.MkdirAll(archivedPath, 0755))
	before := treeFingerprint(t, archivedPath)

	// Bound to a plan that names only an unrelated id: the identity-skipped
	// row is NOT confirmed, so the forget pass must leave it untouched.
	applied, err := manager.PruneSessions(PruneSessionsRequest{
		RepoID: repoID, OlderThan: "1ms", Apply: true, ForgetRecord: true,
		Only: []string{"some-other-session"},
	})
	require.NoError(t, err)
	require.Empty(t, applied.Forgotten, "an unconfirmed row must never be forgotten")
	assert.False(t, diskRowGone(t, repoID, "bound-forget"), "an unconfirmed row keeps its record")
	assert.Equal(t, before, treeFingerprint(t, archivedPath))

	// Bound to the plan that DID confirm the row: it is forgotten.
	applied, err = manager.PruneSessions(PruneSessionsRequest{
		RepoID: repoID, OlderThan: "1ms", Apply: true, ForgetRecord: true,
		Only: []string{rowID},
	})
	require.NoError(t, err)
	require.Len(t, applied.Forgotten, 1, "the confirmed row is forgotten")
	assert.Equal(t, "bound-forget", applied.Forgotten[0].Title)
	assert.True(t, diskRowGone(t, repoID, "bound-forget"))
	assert.Equal(t, before, treeFingerprint(t, archivedPath), "the directory is left in place")
}
