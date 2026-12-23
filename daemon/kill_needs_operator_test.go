package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// seedUnbuildableHandleTombstone writes one tombstoned ssh row whose cleanup
// handle cannot be rebuilt (empty Host) — the same shape
// TestKillSession_UnrebuildableHandleRetiresAfterOneFollowUp relies on: the
// poll's finishUserKill attempt fails with the unusable class, which
// KillCleanupNeedsOperator admits, so the row is the needs-operator fleet a
// daemon restart lands on (#8265).
func seedUnbuildableHandleTombstone(t *testing.T, repoID, id, title, repoPath string) {
	t.Helper()
	row := session.InstanceData{
		ID:          id,
		Title:       title,
		Path:        repoPath,
		BackendType: "ssh",
		UserKilled:  true,
		Liveness:    session.LiveLost,
		RuntimeCleanup: &session.RuntimeCleanupData{SSH: &session.SSHRuntimeCleanupData{
			Config:     config.SSHConfig{User: "remote"},
			SessionDir: "/home/remote/.af-sessions/" + title,
		}},
	}
	// SaveInstances replaces the whole repo file: merge with what is there so
	// a fleet can be seeded one row at a time.
	var rows []session.InstanceData
	if raw, err := config.LoadRepoInstances(repoID); err == nil {
		_ = json.Unmarshal(raw, &rows)
	}
	rows = append(rows, row)
	all, err := json.Marshal(rows)
	require.NoError(t, err)
	require.NoError(t, config.LoadState().SaveInstances(repoID, all))
}

// #8265: a daemon restart lands on N tombstoned rows whose cleanup can never
// complete. The storm was every poll logging every row — 1,662 warnings for
// ~50 sessions in six minutes. Now each row is attempted once, reported once as
// needs-operator, and retired; further polls neither attempt nor log it.
func TestFinishUserKill_StuckFleetReportsOnceThenGoesQuiet(t *testing.T) {
	manager, logs, repoID, repoPath := newStatusTestManagerCapturingLogs(t)
	const fleet = 8
	for i := 0; i < fleet; i++ {
		title := fmt.Sprintf("stuck-%d", i)
		seedUnbuildableHandleTombstone(t, repoID, fmt.Sprintf("stuck-%d-id", i), title, repoPath)
	}
	require.NoError(t, manager.refreshLocked(),
		"the restart materializes the fleet")

	// Five polls — the storm shape — with the pacing clock far enough apart
	// that nothing is gated on backoff: any attempt that COULD run does.
	now := time.Unix(1_800_000_000, 0)
	oldNow := nowFunc
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = oldNow })
	for i := 0; i < 5; i++ {
		manager.RefreshStatuses()
		now = now.Add(time.Hour)
	}

	warnAndErr := logs.warnings.String() + logs.errors.String()
	// "finishing interrupted kill" fires once per attempt; "cannot be
	// completed" once per retirement. Exactly one of each per row — before the
	// fix these repeated on every poll the backoff allowed.
	attempts := strings.Count(warnAndErr, "finishing interrupted kill of session")
	assert.Equal(t, fleet, attempts,
		"each stuck kill is attempted exactly once, then retired — no storm")
	retirements := strings.Count(warnAndErr, "cannot be completed by retrying")
	assert.Equal(t, fleet, retirements,
		"each needs-operator row is reported once, not once per poll")

	// And the mark is durable: every row's record now carries it.
	for i := 0; i < fleet; i++ {
		rec := persistedInstanceByTitle(t, repoID, fmt.Sprintf("stuck-%d", i))
		require.NotNil(t, rec.KillNeedsOperator,
			"row %d must carry the durable needs-operator mark", i)
		assert.Equal(t, session.KillNeedsOperatorHandle, rec.KillNeedsOperator.Kind)
		assert.NotEmpty(t, rec.KillNeedsOperator.Refusal)
	}
}

// An explicit `af sessions kill` after retirement still retries the teardown
// once — KillSession clears the retry entry as it commits — and the poll then
// re-marks and re-retires exactly once more. The mark and the log both tell the
// same story throughout (#8265).
func TestKillNeedsOperator_ExplicitKillRetriesOnce(t *testing.T) {
	manager, logs, repoID, repoPath := newStatusTestManagerCapturingLogs(t)
	seedUnbuildableHandleTombstone(t, repoID, "retry-id", "retry-me", repoPath)
	require.NoError(t, manager.refreshLocked())

	manager.RefreshStatuses()
	manager.mu.Lock()
	retry := manager.killRetries[daemonInstanceKey(repoID, "retry-me")]
	manager.mu.Unlock()
	require.NotNil(t, retry)
	require.True(t, retry.Retired(), "the poll's attempt retired the retry")
	require.NotNil(t, persistedInstanceByTitle(t, repoID, "retry-me").KillNeedsOperator)

	// The operator's explicit kill: commits the tombstone, clears the retired
	// entry as it returns, and the teardown refusal is committed with the
	// one-more-attempt schedule.
	_, err := manager.KillSession(KillSessionRequest{Title: "retry-me", RepoID: repoID})
	require.Error(t, err)
	// The refusal carries the row's own way out, the same KillForgetRemedy
	// text the TUI, the web and `af doctor` show for this row (#8265).
	row := persistedInstanceByTitle(t, repoID, "retry-me")
	require.NotNil(t, row.KillPending)
	require.NotEmpty(t, row.KillPending.Remedy, "a needs-operator row is eligible to forget")
	assert.Equal(t, session.KillForgetRemedy(row), row.KillPending.Remedy)
	assert.Contains(t, err.Error(), ". To end it, "+row.KillPending.Remedy,
		"the refusal names the same way out as the row and `af doctor`")
	manager.mu.Lock()
	cleared := manager.killRetries[daemonInstanceKey(repoID, "retry-me")]
	manager.mu.Unlock()
	assert.Nil(t, cleared, "the explicit kill clears the retired entry so the poll retries once")

	manager.RefreshStatuses()
	manager.mu.Lock()
	retry = manager.killRetries[daemonInstanceKey(repoID, "retry-me")]
	manager.mu.Unlock()
	require.NotNil(t, retry, "the follow-up attempt books its failure")
	assert.True(t, retry.Retired(), "the same refusal retires again")
	assert.Equal(t, 1, retry.Failures(), "exactly one retry ran")
	require.NotNil(t, recordFor(t, repoID, "retry-me"), "the row is still kept")

	// And a further poll makes no further attempt.
	manager.RefreshStatuses()
	manager.mu.Lock()
	retry = manager.killRetries[daemonInstanceKey(repoID, "retry-me")]
	manager.mu.Unlock()
	assert.Equal(t, 1, retry.Failures(), "retired means retired — the count must not move")

	combined := logs.warnings.String() + logs.errors.String()
	assert.Equal(t, 2, strings.Count(combined, "cannot be completed by retrying"),
		"each retirement is reported once per retry cycle — the storm never returns")
}

// A same-titled durable row carrying a different stable id can never become
// this tombstoned instance's again — the condition cannot heal — so whatever
// the finish books for it must retire as needs-operator on the first attempt
// rather than pace identical retries forever (#8265 review P2-1). The poll's
// finish meets the refusal at its settled-teardown persist first; the
// !deleted booking right after it is the same class now too.
func TestFinishUserKill_DifferentInstanceIdentityRetires(t *testing.T) {
	manager, logs, repoID, repoPath := newStatusTestManagerCapturingLogs(t)
	inst, _ := registerArchivable(t, manager, repoID, repoPath, "id-mismatch")
	inst.SetBackend(&recoverFakeBackend{FakeBackend: session.NewFakeBackend()})
	_, _, err := manager.ArchiveSession(ArchiveSessionRequest{Title: "id-mismatch", RepoID: repoID})
	require.NoError(t, err)

	// A recreate wrote a same-title row with a different stable id while the
	// tombstone stood.
	inst.MarkUserKilled()
	data := inst.ToInstanceData().ForStorage()
	data.ID = "a-different-stable-id"
	data.UserKilled = true
	raw, err := json.Marshal([]session.InstanceData{data})
	require.NoError(t, err)
	require.NoError(t, config.LoadState().SaveInstances(repoID, raw))

	// The site's own refusal is the needs-operator class.
	assert.True(t, session.KillCleanupNeedsOperator(differentInstanceIdentityRefusal()),
		"the !deleted booking must be a needs-operator refusal")

	manager.RefreshStatuses()

	require.NotNil(t, inst.KillNeedsOperator(),
		"the permanent identity refusal must mark the instance needs-operator")
	assert.Equal(t, session.KillNeedsOperatorHandle, inst.KillNeedsOperator().Kind)
	assert.Contains(t, inst.KillNeedsOperator().Refusal, "identity changed in storage")
	// The row on disk is the REPLACEMENT's: the mark must never be written
	// onto a different instance's record.
	assert.Nil(t, persistedInstanceByTitle(t, repoID, "id-mismatch").KillNeedsOperator,
		"the mark must not clobber the replacement row")
	manager.mu.Lock()
	retry := manager.killRetries[daemonInstanceKey(repoID, "id-mismatch")]
	manager.mu.Unlock()
	require.NotNil(t, retry)
	assert.True(t, retry.Retired(), "a refusal that cannot heal retires on first booking")
	assert.Equal(t, 1, retry.Failures())
	// The retirement line itself — "cannot be completed by retrying" also
	// appears inside the wrapped refusal, so count the unique lead-in.
	assert.Equal(t, 1, strings.Count(logs.warnings.String()+logs.errors.String(),
		"af has stopped trying"), "the retirement is reported once")
}

// A repo-gone kill-admission refusal is permanent — a plain directory at the
// archived path can never grow the .git pointer retry needs — so once the
// tombstoned row's poll hits it, the refusal must book as needs-operator, not
// transient (#8265 review P2-2).
func TestFinishUserKill_RepoGoneAdmissionRefusalMarksNeedsOperator(t *testing.T) {
	manager, repoID, repoPath, inst, archivedPath := archivedRecordFreeInstance(t, "repo-gone-admission")
	restoreSeam := session.SetBeforeKillTeardownOriginRecheckForTest(func() {
		require.NoError(t, os.RemoveAll(repoPath),
			"the origin vanishes between admission and the teardown boundary")
		require.NoError(t, os.Rename(archivedPath, archivedPath+"-aside"))
		require.NoError(t, os.MkdirAll(archivedPath, 0o755),
			"a plain directory occupies the archived path — no .git pointer at all")
	})
	t.Cleanup(restoreSeam)

	inst.SetBackend(&session.LocalBackend{})
	_, err := manager.KillSession(KillSessionRequest{Title: "repo-gone-admission", RepoID: repoID})
	require.Error(t, err, "the vanished origin refuses the teardown boundary")
	require.True(t, inst.UserKilled(), "the tombstone is the poll's retry handle")

	// The poll's re-admission probes the now-gone origin, claims the archived
	// path, and the pointer check refuses conclusively — booked transient
	// before the refusal carried its sentinel through the wrap.
	manager.RefreshStatuses()

	require.NotNil(t, inst.KillNeedsOperator(),
		"the permanent admission refusal must mark the instance needs-operator")
	rec := persistedInstanceByTitle(t, repoID, "repo-gone-admission")
	require.NotNil(t, rec.KillNeedsOperator, "the mark must persist on the row")
	assert.Equal(t, session.KillNeedsOperatorIdentity, rec.KillNeedsOperator.Kind)
	assert.Contains(t, rec.KillNeedsOperator.Refusal, "refusing to authorize repo-gone cleanup")
	assert.True(t, exists(archivedPath), "the unprovable occupant is untouched")
	manager.mu.Lock()
	retry := manager.killRetries[daemonInstanceKey(repoID, "repo-gone-admission")]
	manager.mu.Unlock()
	require.NotNil(t, retry)
	assert.True(t, retry.Retired(), "the permanent refusal retires on first booking")
}

// A transient failure after a marked refusal clears the mark: the operator may
// have resolved the refusal, and the new transient cause owns the retry — the
// stale mark must not keep claiming needs-operator (#8265).
func TestKillNeedsOperator_TransientFailureClearsTheMark(t *testing.T) {
	manager, _, repoID, repoPath := newStatusTestManagerCapturingLogs(t)
	seedUnbuildableHandleTombstone(t, repoID, "clear-id", "clear-me", repoPath)
	require.NoError(t, manager.refreshLocked())

	manager.mu.Lock()
	inst := manager.instances[daemonInstanceKey(repoID, "clear-me")]
	manager.mu.Unlock()
	require.NotNil(t, inst)

	key := daemonInstanceKey(repoID, "clear-me")
	manager.noteKillRetryFailure(repoID, key, inst,
		session.ErrCleanupHandleUnusable)
	require.NotNil(t, inst.KillNeedsOperator(), "the unusable refusal marks the row")
	require.NotNil(t, persistedInstanceByTitle(t, repoID, "clear-me").KillNeedsOperator,
		"and persists it")

	manager.noteKillRetryFailure(repoID, key, inst, fmt.Errorf("host unreachable"))
	assert.Nil(t, inst.KillNeedsOperator(), "a transient failure supersedes the mark")
	assert.Nil(t, persistedInstanceByTitle(t, repoID, "clear-me").KillNeedsOperator,
		"and the persisted row follows")
}
