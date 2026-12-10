package task

import (
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The three #8150 properties, pinned at the store seam every delivery path
// routes through: refusals counted consecutively, "target-lost" stamped at the
// threshold, retries gated to the 30-minute floor, and a delivery that reaches
// the target resetting both halves.
func addTargetedTask(t *testing.T, target string) {
	t.Helper()
	require.NoError(t, AddTask(Task{
		ID: "f9a0b1c2", Name: "t", CronExpr: "0 * * * *", Prompt: "p",
		ProjectPath: "/tmp", TargetSession: target, Enabled: true,
	}))
}

// The marker lands exactly on the third consecutive refusal: the first two
// count without touching last_run_status, the third stamps "target-lost" with
// the refusal's own time and target, and later refusals keep re-stamping the
// window's start.
func TestRecordTargetLostRefusalMarksAtThreshold(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	addTargetedTask(t, "dead-one")
	base := time.Date(2026, time.October, 27, 12, 0, 0, 0, time.UTC)

	for i := 1; i < TargetLostRefusalThreshold; i++ {
		marked, err := RecordTargetLostRefusal("f9a0b1c2", base.Add(time.Duration(i)*time.Minute), "dead-one")
		require.NoError(t, err)
		assert.False(t, marked, "refusal %d must not mark yet", i)
	}
	got, err := GetTask("f9a0b1c2")
	require.NoError(t, err)
	assert.Equal(t, TargetLostRefusalThreshold-1, got.TargetLostRefusals)
	assert.NotEqual(t, TargetLostStatus, got.LastRunStatus)

	stamp := base.Add(TargetLostRefusalThreshold * time.Minute)
	marked, err := RecordTargetLostRefusal("f9a0b1c2", stamp, "dead-one")
	require.NoError(t, err)
	assert.True(t, marked)
	got, err = GetTask("f9a0b1c2")
	require.NoError(t, err)
	assert.Equal(t, TargetLostRefusalThreshold, got.TargetLostRefusals)
	assert.Equal(t, TargetLostStatus, got.LastRunStatus)
	assert.Equal(t, "dead-one", got.LastRunTarget)
	require.NotNil(t, got.LastRunAt)
	assert.True(t, got.LastRunAt.Equal(stamp))

	later := stamp.Add(31 * time.Minute)
	marked, err = RecordTargetLostRefusal("f9a0b1c2", later, "dead-one")
	require.NoError(t, err)
	assert.True(t, marked)
	got, err = GetTask("f9a0b1c2")
	require.NoError(t, err)
	assert.Equal(t, TargetLostRefusalThreshold+1, got.TargetLostRefusals)
	assert.Equal(t, TargetLostStatus, got.LastRunStatus)
	assert.True(t, got.LastRunAt.Equal(later), "each marked refusal moves the window's start")
}

// The gate: once marked, attempts are refused until LastRunAt+30m; below the
// threshold, or without a recorded refusal time, nothing is gated.
func TestBackedOffToLostTargetWindow(t *testing.T) {
	base := time.Date(2026, time.October, 27, 12, 0, 0, 0, time.UTC)
	lost := Task{TargetLostRefusals: TargetLostRefusalThreshold, LastRunAt: &base}

	next, gated := BackedOffToLostTarget(lost, base.Add(29*time.Minute))
	assert.True(t, gated)
	assert.True(t, next.Equal(base.Add(TargetLostBackoff)))

	_, gated = BackedOffToLostTarget(lost, base.Add(TargetLostBackoff))
	assert.False(t, gated, "the window opens exactly at the backoff floor")

	_, gated = BackedOffToLostTarget(Task{TargetLostRefusals: TargetLostRefusalThreshold - 1, LastRunAt: &base}, base.Add(time.Minute))
	assert.False(t, gated)
	_, gated = BackedOffToLostTarget(Task{TargetLostRefusals: 5}, base.Add(time.Minute))
	assert.False(t, gated)
}

// A delivery that reaches the target ends the refusal run: the count clears —
// the marker itself is replaced by the success's own status write — and a
// zero count skips the write entirely.
func TestClearTargetLostRefusalsResetsTheRun(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	addTargetedTask(t, "dead-one")
	at := time.Now()
	for i := 0; i < TargetLostRefusalThreshold; i++ {
		_, err := RecordTargetLostRefusal("f9a0b1c2", at, "dead-one")
		require.NoError(t, err)
	}
	require.NoError(t, ClearTargetLostRefusals("f9a0b1c2"))
	got, err := GetTask("f9a0b1c2")
	require.NoError(t, err)
	assert.Equal(t, 0, got.TargetLostRefusals)
	assert.Equal(t, TargetLostStatus, got.LastRunStatus,
		"the marker is the last run's verdict; the delivery's own status write replaces it")
	// Idempotent at zero.
	require.NoError(t, ClearTargetLostRefusals("f9a0b1c2"))
}

// A refusal stamped late against a newer unkeyed verdict still counts but does
// not clobber that verdict — the same ordering rule every run-status write
// obeys.
func TestTargetLostRefusalNeverClobbersNewerVerdict(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	addTargetedTask(t, "dead-one")
	base := time.Date(2026, time.October, 27, 12, 0, 0, 0, time.UTC)
	newer := base.Add(time.Hour)
	_, _, err := RecordRunStatus("f9a0b1c2", RunKey{}, &newer, "sent")
	require.NoError(t, err)

	for i := 0; i < TargetLostRefusalThreshold; i++ {
		marked, err := RecordTargetLostRefusal("f9a0b1c2", base, "dead-one")
		require.NoError(t, err)
		assert.False(t, marked)
	}
	got, err := GetTask("f9a0b1c2")
	require.NoError(t, err)
	assert.Equal(t, TargetLostRefusalThreshold, got.TargetLostRefusals)
	assert.Equal(t, "sent", got.LastRunStatus)
}

// A retarget starts a fresh count: the refusals belonged to the session that
// refused them, not the task. Same-target reassertions keep the run.
func TestRetargetClearsLostRefusals(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	addTargetedTask(t, "dead-one")
	at := time.Now()
	for i := 0; i < TargetLostRefusalThreshold; i++ {
		_, err := RecordTargetLostRefusal("f9a0b1c2", at, "dead-one")
		require.NoError(t, err)
	}
	reassert := "dead-one"
	merged, err := UpdateTask("f9a0b1c2", TaskUpdate{TargetSession: &reassert}, ProjectExpectation{})
	require.NoError(t, err)
	assert.Equal(t, TargetLostRefusalThreshold, merged.TargetLostRefusals)

	moved := "live-two"
	merged, err = UpdateTask("f9a0b1c2", TaskUpdate{TargetSession: &moved}, ProjectExpectation{})
	require.NoError(t, err)
	assert.Equal(t, "live-two", merged.TargetSession)
	assert.Equal(t, 0, merged.TargetLostRefusals)
}

// Delivery resolves a target by (host, repo, title), so a project_path or
// host rebind aims the task at a different session even when the title text
// survives — the run resets the same way (#8150, Codex P2). Spelling-only
// reassertions of the same directory keep it.
func TestRebindClearsLostRefusals(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	addTargetedTask(t, "dead-one")
	at := time.Now()
	for i := 0; i < TargetLostRefusalThreshold; i++ {
		_, err := RecordTargetLostRefusal("f9a0b1c2", at, "dead-one")
		require.NoError(t, err)
	}
	sameProject := "/tmp"
	merged, err := UpdateTask("f9a0b1c2", TaskUpdate{ProjectPath: &sameProject}, ProjectExpectation{})
	require.NoError(t, err)
	assert.Equal(t, TargetLostRefusalThreshold, merged.TargetLostRefusals)

	slashed := "/tmp/"
	merged, err = UpdateTask("f9a0b1c2", TaskUpdate{ProjectPath: &slashed}, ProjectExpectation{})
	require.NoError(t, err)
	assert.Equal(t, TargetLostRefusalThreshold, merged.TargetLostRefusals,
		"a spelling-only reassertion is not a rebind")

	newProject := "/var/tmp"
	merged, err = UpdateTask("f9a0b1c2", TaskUpdate{ProjectPath: &newProject}, ProjectExpectation{})
	require.NoError(t, err)
	assert.Equal(t, 0, merged.TargetLostRefusals)

	for i := 0; i < TargetLostRefusalThreshold; i++ {
		_, err := RecordTargetLostRefusal("f9a0b1c2", at, "dead-one")
		require.NoError(t, err)
	}
	// A host patch is validated against the config's host list at the
	// UpdateTask seam; the merge rule it feeds is what the count reset pins,
	// so exercise apply directly.
	newHost := "builder"
	merged = TaskUpdate{Host: &newHost}.ApplyTo(merged)
	assert.Equal(t, 0, merged.TargetLostRefusals)
}

// A create supplies the task's definition; the store owns the refusal count.
func TestCreateClearsClientSuppliedLostRefusals(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	require.NoError(t, AddTask(Task{
		ID: "f9a0b1c2", Name: "t", CronExpr: "0 * * * *", Prompt: "p",
		ProjectPath: "/tmp", TargetSession: "dead-one", Enabled: true,
		TargetLostRefusals: 9,
	}))
	got, err := GetTask("f9a0b1c2")
	require.NoError(t, err)
	assert.Equal(t, 0, got.TargetLostRefusals)
}
