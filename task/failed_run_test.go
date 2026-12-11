package task

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedFailedRunTask(t *testing.T) string {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	const id = "fa11ed01"
	require.NoError(t, AddTask(Task{ID: id, Name: "t", CronExpr: "35 * * * *", Prompt: "p", ProjectPath: "/tmp", Enabled: true}))
	return id
}

// TestFailedRunSurvivesTheNextRun is #8342's visibility half: a fire that
// fails records "errored: …" as its last-run status, and the next tick's
// "started" overwrites that status — which is how a lost hourly fire used to
// vanish from `af tasks list`. The failure must stay readable in the
// last_failed_run pair after the later run, on disk and in the JSON a client
// gets.
func TestFailedRunSurvivesTheNextRun(t *testing.T) {
	id := seedFailedRunTask(t)
	missed := time.Date(2026, time.December, 11, 0, 35, 30, 0, time.UTC)
	const why = "errored: failed to start task session: prompt not delivered: cannot create session: timed out after 30s waiting for another worktree operation in this repository; retry after that operation finishes"

	_, err := UpdateTaskStatus(id, &missed, why)
	require.NoError(t, err)

	next := missed.Add(time.Hour)
	_, _, err = RecordRunStatus(id, RunKey{ID: "next-run", StartedAt: next}, &next, RunStartedStatus)
	require.NoError(t, err)

	got, err := GetTask(id)
	require.NoError(t, err)
	assert.Equal(t, RunStartedStatus, got.LastRunStatus, "the next run still owns last_run_status")
	require.NotNil(t, got.LastFailedRunAt, "the miss must stay visible after the next run")
	assert.True(t, got.LastFailedRunAt.Equal(missed), "last_failed_run_at = %v, want the failed run's own time %v", got.LastFailedRunAt, missed)
	assert.Equal(t, why, got.LastFailedRunStatus)

	raw, err := json.Marshal(got)
	require.NoError(t, err)
	var wire map[string]any
	require.NoError(t, json.Unmarshal(raw, &wire))
	assert.Equal(t, why, wire["last_failed_run_status"], "`af tasks get`/`list` print this record as JSON")
	assert.Contains(t, wire, "last_failed_run_at")
}

// TestFailedRunRecordsEveryFailedRunOutcome covers the writers: an unkeyed
// "errored: …" (RunTask's failure defer), a keyed "errored: prompt not
// delivered" (the run-status state machine), and a newer failure replacing an
// older one.
func TestFailedRunRecordsEveryFailedRunOutcome(t *testing.T) {
	id := seedFailedRunTask(t)
	base := time.Date(2026, time.December, 11, 1, 0, 0, 0, time.UTC)

	first := base
	_, err := UpdateTaskStatus(id, &first, "errored: first")
	require.NoError(t, err)

	second := base.Add(time.Hour)
	_, applied, err := RecordRunStatus(id, RunKey{ID: "run-2", StartedAt: second}, &second, RunFailedUndeliveredStatus)
	require.NoError(t, err)
	require.True(t, applied)

	got, err := GetTask(id)
	require.NoError(t, err)
	assert.Equal(t, RunFailedUndeliveredStatus, got.LastFailedRunStatus, "a newer failure replaces the older one")
	require.NotNil(t, got.LastFailedRunAt)
	assert.True(t, got.LastFailedRunAt.Equal(second))
}

// TestFailedRunIgnoresNonFailuresAndSupervisionNotes pins what does NOT move
// the pair: a successful outcome, a status-only supervision write (nil run
// time — an arming refusal or a watch give-up is not a run), and an older
// failure arriving after a newer one.
func TestFailedRunIgnoresNonFailuresAndSupervisionNotes(t *testing.T) {
	id := seedFailedRunTask(t)
	base := time.Date(2026, time.December, 11, 2, 0, 0, 0, time.UTC)

	for _, status := range []string{RunStartedStatus, "sent", "parked: usage limit", "aborted: daemon shutting down", "held: x"} {
		at := base
		_, err := UpdateTaskStatus(id, &at, status)
		require.NoError(t, err)
	}
	_, err := UpdateTaskStatus(id, nil, "errored: not armed — the target session is archived")
	require.NoError(t, err)

	got, err := GetTask(id)
	require.NoError(t, err)
	assert.Nil(t, got.LastFailedRunAt, "no run failed, so nothing is recorded")
	assert.Empty(t, got.LastFailedRunStatus)

	newer := base.Add(2 * time.Hour)
	_, err = UpdateTaskStatus(id, &newer, "errored: newer")
	require.NoError(t, err)
	older := base.Add(time.Hour)
	_, err = UpdateTaskStatus(id, &older, "errored: older, arriving late")
	require.NoError(t, err)

	got, err = GetTask(id)
	require.NoError(t, err)
	assert.Equal(t, "errored: newer", got.LastFailedRunStatus, "a late older failure does not replace a newer one")
	require.NotNil(t, got.LastFailedRunAt)
	assert.True(t, got.LastFailedRunAt.Equal(newer))
}

// TestFailedRunIsNotPatchable: the pair is daemon history, so a client update
// leaves it exactly as recorded.
func TestFailedRunIsNotPatchable(t *testing.T) {
	id := seedFailedRunTask(t)
	at := time.Date(2026, time.December, 11, 3, 0, 0, 0, time.UTC)
	_, err := UpdateTaskStatus(id, &at, "errored: kept")
	require.NoError(t, err)

	name := "renamed"
	_, err = UpdateTask(id, TaskUpdate{Name: &name}, ProjectExpectation{})
	require.NoError(t, err)

	got, err := GetTask(id)
	require.NoError(t, err)
	assert.Equal(t, "renamed", got.Name)
	assert.Equal(t, "errored: kept", got.LastFailedRunStatus)
}
