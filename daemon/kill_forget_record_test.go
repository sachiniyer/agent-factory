package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/agentproto"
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
// a confirmed plan must not forget rows outside that plan — a skip that
// became forgettable after the confirmation keeps its record (#8286 Codex).
// The forget pass binds through ForgetOnly, never Only.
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

	// An Only-confirmed row is authorized for DELETION, not record removal:
	// the forget pass still does not touch it.
	applied, err = manager.PruneSessions(PruneSessionsRequest{
		RepoID: repoID, OlderThan: "1ms", Apply: true, ForgetRecord: true,
		Only: []string{rowID},
	})
	require.NoError(t, err)
	require.Empty(t, applied.Forgotten, "Only confirms deletion — it never authorizes a forget")
	assert.False(t, diskRowGone(t, repoID, "bound-forget"))
	assert.Equal(t, before, treeFingerprint(t, archivedPath))

	// Bound to the plan that DID confirm the row for record removal: it is
	// forgotten — through ForgetOnly.
	applied, err = manager.PruneSessions(PruneSessionsRequest{
		RepoID: repoID, OlderThan: "1ms", Apply: true, ForgetRecord: true,
		ForgetOnly: []string{rowID},
	})
	require.NoError(t, err)
	require.Len(t, applied.Forgotten, 1, "the confirmed row is forgotten")
	assert.Equal(t, "bound-forget", applied.Forgotten[0].Title)
	assert.True(t, diskRowGone(t, repoID, "bound-forget"))
	assert.Equal(t, before, treeFingerprint(t, archivedPath), "the directory is left in place")
}

// TestPruneForgetRecord_ForgetOnlyCandidateIsNeverDeleted pins the round-2
// P1 (#8286 Codex 4879858771): Only is the deletion authorization and
// ForgetOnly must never carry it. A row the plan confirmed for record
// removal only — then drifts into a cleanly prunable verdict before the
// apply lands — is demoted out of the candidate pass: its directory is left
// untouched and its record kept (the forget verdict re-judges it killable).
func TestPruneForgetRecord_ForgetOnlyCandidateIsNeverDeleted(t *testing.T) {
	manager, repoID, _, inst, archivedPath := seedPrunableArchive(t, "forgetonly-cand")
	rowID := inst.ToInstanceData().ID
	before := treeFingerprint(t, archivedPath)

	applied, err := manager.PruneSessions(PruneSessionsRequest{
		RepoID: repoID, OlderThan: "1ms", Apply: true, ForgetRecord: true,
		ForgetOnly: []string{rowID},
	})
	require.NoError(t, err)
	assert.Empty(t, applied.Pruned,
		"a forget-only confirmation must never authorize a worktree deletion")
	assert.Empty(t, applied.Forgotten,
		"a row that drifts killable is refused the forget")
	require.Len(t, applied.Skipped, 1)
	assert.Contains(t, applied.Skipped[0].Reason, "record removal only")
	assert.Equal(t, before, treeFingerprint(t, archivedPath), "the worktree is byte-identical")
	assert.False(t, diskRowGone(t, repoID, "forgetonly-cand"), "the record stays")
}

// TestPruneForgetRecord_ConfirmedIDMismatchKeepsRecord pins the round-2
// identity check (#8286 Codex 4880224012): the plan binds a record ID, not
// a title — when resolution's title fallback lands on a different row (the
// confirmed record vanished and its title was reused) the forget must
// refuse rather than drop a record the plan never named.
func TestPruneForgetRecord_ConfirmedIDMismatchKeepsRecord(t *testing.T) {
	manager, repoID, _, inst, _ := seedPrunableArchive(t, "id-mismatch")
	rowID := inst.ToInstanceData().ID

	_, err := manager.pruneForgetRecord(PruneSkippedEntry{
		ID: "vanished-" + rowID, Title: "id-mismatch", RepoID: repoID,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no longer this row")
	assert.False(t, diskRowGone(t, repoID, "id-mismatch"),
		"the replacement row's record was never confirmed — it stays")

	// The row's own confirmed id proceeds past the check (the verdict then
	// refuses the forget — this archive is cleanly killable).
	_, err = manager.pruneForgetRecord(PruneSkippedEntry{
		ID: rowID, Title: "id-mismatch", RepoID: repoID,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no longer admits")
	assert.False(t, diskRowGone(t, repoID, "id-mismatch"))
}

// TestForgetSessionRecord_StableIDResolveRefusesTrackedReplacement pins the
// round-3 identity check (#8286 Codex 4880668473): when the disk fallback
// resolves the record an --id forget named but the title's tracked instance
// is a DIFFERENT record — the named row vanished and its title was reused —
// the resolve must refuse. Returning the successor would let the verdict and
// the record drop land on a session the operator never confirmed.
func TestForgetSessionRecord_StableIDResolveRefusesTrackedReplacement(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	tracked, _ := registerArchivable(t, manager, repoID, repoPath, "reused")
	require.NotEmpty(t, tracked.ID)

	seedDiskInstanceData(t, repoID, session.InstanceData{
		ID:       "vanished-A",
		Title:    "reused",
		Path:     repoPath,
		Status:   session.Dead,
		Liveness: session.LiveDead,
	})

	// The disk row materializes, so the dedupe branch runs.
	prev := fromInstanceDataForRefresh
	fromInstanceDataForRefresh = func(d session.InstanceData, rc *session.RestoreContext) (*session.Instance, error) {
		inst, err := session.NewInstance(session.InstanceOptions{Title: d.Title, Path: repoPath, Program: "claude"})
		if err != nil {
			return nil, err
		}
		inst.SetBackend(session.NewFakeBackend())
		return inst, nil
	}
	t.Cleanup(func() { fromInstanceDataForRefresh = prev })

	_, _, _, _, _, err := manager.resolveSessionDataByStableID("vanished-A", repoID)
	require.Error(t, err, "a title-reused tracked row must refuse, not impersonate the named record")
	assert.Contains(t, err.Error(), "vanished-A")
	assert.Contains(t, err.Error(), tracked.ID)

	// The same tracked row — whose id IS the named record's — resolves.
	seedDiskInstanceData(t, repoID, session.InstanceData{
		ID:       tracked.ID,
		Title:    "reused",
		Path:     repoPath,
		Status:   session.Dead,
		Liveness: session.LiveDead,
	})
	instance, _, _, resolvedID, _, err := manager.resolveSessionDataByStableID(tracked.ID, repoID)
	require.NoError(t, err)
	assert.Same(t, tracked, instance, "the tracked row itself is returned, not a duplicate")
	assert.Equal(t, tracked.ID, resolvedID)
}

// TestForgetSessionRecord_OffBoxRowReportsRemoteWorkspace pins the round-3
// workspace fix (#8286 Codex 4880668482): a lost ssh ghost row's workspace is
// on its host — resolved from the runtime cleanup handle — so the report
// names the remote dir and host, probes no local occupant, and never
// substitutes the daemon's local project checkout.
func TestForgetSessionRecord_OffBoxRowReportsRemoteWorkspace(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	seedDiskInstanceData(t, repoID, session.InstanceData{
		ID:          "ssh-ghost-1",
		Title:       "ssh-gone",
		Path:        repoPath,
		BackendType: "ssh",
		Host:        "build-box",
		Status:      session.Lost,
		Liveness:    session.LiveLost,
		RuntimeCleanup: &session.RuntimeCleanupData{
			SSH: &session.SSHRuntimeCleanupData{SessionDir: "/home/u/.af/sessions/s-1", HostName: "build-box"},
		},
	})

	_, info, err := manager.ForgetSessionRecord(ForgetSessionRecordRequest{
		ID: "ssh-ghost-1", RepoID: repoID,
	})
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.Equal(t, "/home/u/.af/sessions/s-1/workspace", info.WorkspacePath,
		"the workspace dir on the host — never the daemon's local checkout")
	assert.Equal(t, "build-box", info.Host)
	assert.Equal(t, "ssh", info.Backend)
	assert.Equal(t, "unknown", info.Occupant, "no local probe may stand in for the remote workspace")
	assert.True(t, diskRowGone(t, repoID, "ssh-gone"))
}

// TestPruneForgetRecord_ApplyPublishesKilledEvent pins the round-2
// events-plane fix (#8286 Codex 4879858756): a record the prune forget pass
// drops must publish session.killed like every other record deletion —
// without it web clients keep the row on their rails forever.
func TestPruneForgetRecord_ApplyPublishesKilledEvent(t *testing.T) {
	manager, repoID, _, inst, archivedPath := seedPrunableArchive(t, "prune-evt")
	rowID := inst.ToInstanceData().ID

	require.NoError(t, os.RemoveAll(archivedPath))
	require.NoError(t, os.MkdirAll(archivedPath, 0755))

	_, ch := manager.events.subscribe()
	applied, err := manager.PruneSessions(PruneSessionsRequest{
		RepoID: repoID, OlderThan: "1ms", Apply: true, ForgetRecord: true,
	})
	require.NoError(t, err)
	require.Len(t, applied.Forgotten, 1)

	got := drainNextSessionEvent(t, ch, agentproto.EventSessionKilled)
	assert.Equal(t, rowID, got.ID, "clients drop the row by stable id")
	assert.Equal(t, "prune-evt", got.Title)
}

// --- #8286 maintainer review round: the tmux probe, the ghost-cleanup-stall
// fence on the prune twin, the ghost pending-prune fence, honesty when the
// drop declines, and the durable log line. ---

// stubForgetRecordMaterialization forces every disk row to stay a ghost: the
// verdict and the probe then run over the seeded row's fields verbatim.
func stubForgetRecordMaterialization(t *testing.T) {
	t.Helper()
	prev := fromInstanceDataForRefresh
	fromInstanceDataForRefresh = func(session.InstanceData, *session.RestoreContext) (*session.Instance, error) {
		return nil, fmt.Errorf("cannot materialize")
	}
	t.Cleanup(func() { fromInstanceDataForRefresh = prev })
}

// stubForgetTmuxProbe answers the forget's recorded-tmux-name probe: a name
// in answers reports (exists, known); anything else reports dead.
func stubForgetTmuxProbe(t *testing.T, answers map[string][2]bool) {
	t.Helper()
	prev := forgetProbeTmuxByName
	forgetProbeTmuxByName = func(name string) (bool, bool) {
		if a, ok := answers[name]; ok {
			return a[0], a[1]
		}
		return false, true
	}
	t.Cleanup(func() { forgetProbeTmuxByName = prev })
}

// TestForgetSessionRecord_LiveRecordedTmuxRefuses pins the tmux-blindness fix
// (#8286 review P2-2): a ghost row whose recorded tab session still answers
// has-session may still be running its agent — the forget refuses, names the
// live handle, and keeps the record.
func TestForgetSessionRecord_LiveRecordedTmuxRefuses(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	stubForgetRecordMaterialization(t)
	seedDiskInstanceData(t, repoID, session.InstanceData{
		ID:       "tmux-ghost",
		Title:    "tmux-live",
		Path:     repoPath,
		Status:   session.Dead,
		Liveness: session.LiveDead,
		TmuxName: "af_tmux-live",
		Tabs:     []session.TabData{{ID: "tab-1", TmuxName: "af_tmux-live-tab"}},
	})
	stubForgetTmuxProbe(t, map[string][2]bool{"af_tmux-live-tab": {true, true}})

	_, info, err := manager.ForgetSessionRecord(ForgetSessionRecordRequest{
		ID: "tmux-ghost", RepoID: repoID,
	})
	require.Error(t, err)
	assert.Nil(t, info)
	assert.Contains(t, err.Error(), "af_tmux-live-tab", "the refusal names the live tmux session")
	assert.Contains(t, err.Error(), "kill-session", "the refusal names the by-hand remedy")
	assert.False(t, diskRowGone(t, repoID, "tmux-live"), "a refused forget keeps the record")
}

// TestForgetSessionRecord_UnprobeableTmuxRefuses: a has-session that cannot
// answer — a wedged server — is not proof of death. The forget refuses rather
// than strand a maybe-live agent, the same conservative read PaneState takes.
func TestForgetSessionRecord_UnprobeableTmuxRefuses(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	stubForgetRecordMaterialization(t)
	seedDiskInstanceData(t, repoID, session.InstanceData{
		ID:       "tmux-ghost-2",
		Title:    "tmux-wedged",
		Path:     repoPath,
		Status:   session.Dead,
		Liveness: session.LiveDead,
		TmuxName: "af_tmux-wedged",
	})
	stubForgetTmuxProbe(t, map[string][2]bool{"af_tmux-wedged": {false, false}})

	_, _, err := manager.ForgetSessionRecord(ForgetSessionRecordRequest{
		ID: "tmux-ghost-2", RepoID: repoID,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "af_tmux-wedged")
	assert.Contains(t, err.Error(), "could not be probed")
	assert.False(t, diskRowGone(t, repoID, "tmux-wedged"))
}

// TestForgetSessionRecord_DeadTmuxHandlesReported: every recorded handle that
// answered not-live is listed on the report — the operator sees exactly what
// the forget proved before it dropped the row's bookkeeping.
func TestForgetSessionRecord_DeadTmuxHandlesReported(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	stubForgetRecordMaterialization(t)
	seedDiskInstanceData(t, repoID, session.InstanceData{
		ID:       "tmux-ghost-3",
		Title:    "tmux-dead",
		Path:     repoPath,
		Status:   session.Dead,
		Liveness: session.LiveDead,
		TmuxName: "af_tmux-dead",
		Tabs:     []session.TabData{{ID: "tab-1", TmuxName: "af_tmux-dead-tab"}},
		PendingTabCleanup: []session.TabCleanupData{
			{TabID: "tab-2", TmuxName: "af_tmux-dead-pending"},
		},
	})
	stubForgetTmuxProbe(t, nil)

	_, info, err := manager.ForgetSessionRecord(ForgetSessionRecordRequest{
		ID: "tmux-ghost-3", RepoID: repoID,
	})
	require.NoError(t, err)
	require.NotNil(t, info)
	assert.ElementsMatch(t,
		[]string{"af_tmux-dead", "af_tmux-dead-tab", "af_tmux-dead-pending"},
		info.TmuxSessions, "every recorded handle is reported probed-not-live")
	assert.True(t, diskRowGone(t, repoID, "tmux-dead"))
}

// TestPruneForgetRecord_GhostCleanupStallRefuses pins the missing fence
// (#8286 review P2-1): a ghost row whose prior descriptor cleanup is still
// running must not be forgotten mid-flight — the worker's checkpoint would
// resurrect it. The prune twin takes the same stall fence the flag does.
func TestPruneForgetRecord_GhostCleanupStallRefuses(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	stubForgetRecordMaterialization(t)
	seedDiskInstanceData(t, repoID, session.InstanceData{
		ID:       "stall-ghost",
		Title:    "stalled",
		Path:     repoPath,
		Status:   session.Dead,
		Liveness: session.LiveDead,
	})
	manager.markGhostCleanupStalled(daemonInstanceKey(repoID, "stalled"), "stall-ghost")

	_, err := manager.pruneForgetRecord(PruneSkippedEntry{
		ID: "stall-ghost", Title: "stalled", RepoID: repoID,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "still running")
	assert.False(t, diskRowGone(t, repoID, "stalled"), "a fenced forget keeps the record")
}

// TestForgetSessionRecord_PruneIntentGhostRefused is the daemon half of the
// pending-prune fence (#8286 review P2-3): a ghost row carrying a durable
// prune intent refuses with the finish-the-prune remedy and keeps its record.
func TestForgetSessionRecord_PruneIntentGhostRefused(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	stubForgetRecordMaterialization(t)
	seedDiskInstanceData(t, repoID, session.InstanceData{
		ID:       "intent-ghost",
		Title:    "mid-prune",
		Path:     repoPath,
		Status:   session.Dead,
		Liveness: session.LiveDead,
		PruneIntent: &session.PruneIntentData{
			WorktreePath:  repoPath + "/.wt",
			TombstonePath: repoPath + "/.af-tombstone",
			Head:          "abc",
			Branch:        "af/mid-prune",
		},
	})

	_, _, err := manager.ForgetSessionRecord(ForgetSessionRecordRequest{
		ID: "intent-ghost", RepoID: repoID,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "prune of this archive is in flight")
	assert.False(t, diskRowGone(t, repoID, "mid-prune"))
}

// TestForgetSessionRecord_DeclinedDropReportsError pins the honesty fix
// (#8286 review P3-1): when the durable row's identity has changed under the
// fence and the delete is declined, the call must surface an error — ok:true
// plus a session.killed event for a drop that never ran is a lie clients act
// on.
func TestForgetSessionRecord_DeclinedDropReportsError(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst, _ := registerArchivable(t, manager, repoID, repoPath, "gone-mid")
	inst.SetKillNeedsOperator(&session.KillNeedsOperatorData{
		Kind:    session.KillNeedsOperatorIdentity,
		Refusal: "refused",
		At:      time.Now(),
	})
	// The durable row is a DIFFERENT record than the confirmed instance — the
	// non-empty replacement id declines the stable-id-guarded delete.
	seedDiskInstanceData(t, repoID, session.InstanceData{
		ID:       "replaced-record",
		Title:    "gone-mid",
		Path:     repoPath,
		Status:   session.Dead,
		Liveness: session.LiveDead,
	})

	_, info, err := manager.ForgetSessionRecord(ForgetSessionRecordRequest{
		Title: "gone-mid", RepoID: repoID,
	})
	require.Error(t, err, "a declined drop is an error, not ok:true")
	assert.Nil(t, info)
	assert.Contains(t, err.Error(), "already gone")
	assert.False(t, diskRowGone(t, repoID, "gone-mid"), "the replacement record stays")
}

// TestForgetSessionRecord_SuccessLogsDurableLine pins the durable-trace
// requirement (#8286 review P3-3): a completed forget leaves a daemon-log
// line naming the id, title, workspace and branch — after the record is gone
// that line is the only handle on the orphaned workspace.
func TestForgetSessionRecord_SuccessLogsDurableLine(t *testing.T) {
	manager, logs, repoID, repoPath := newStatusTestManagerCapturingLogs(t)
	inst, wtPath := registerArchivable(t, manager, repoID, repoPath, "logged")
	inst.SetKillNeedsOperator(&session.KillNeedsOperatorData{
		Kind:    session.KillNeedsOperatorIdentity,
		Refusal: "refused",
		At:      time.Now(),
	})

	_, _, err := manager.ForgetSessionRecord(ForgetSessionRecordRequest{
		Title: "logged", RepoID: repoID,
	})
	require.NoError(t, err)
	line := logs.info.String()
	assert.Contains(t, line, "forget-record")
	assert.Contains(t, line, "logged")
	assert.Contains(t, line, inst.ID, "the line names the stable id")
	assert.Contains(t, line, wtPath, "the line names the orphaned workspace")
	assert.Contains(t, line, "af/logged", "the line names the kept branch")
}
