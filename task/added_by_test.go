package task

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Adding-session provenance on the create path (#8235 PR 3).
//
// AddTaskRequest carries a whole task.Task, so a client can populate
// added_by. resetStoreOwnedFields clears it and AddTaskChecked re-stamps the
// daemon's own value from its addedBy parameter — the caller's resolved
// session claim — so a client cannot forge whose session a task-spawned
// session parents under. Mirrors the sandbox_owner contract beside it; these
// tests live here rather than in audit_test.go to keep that file under the
// test-file-length limit (#1145).

// TestAddTask_ClearsClientSuppliedAddedBy is the headline regression for the
// added_by forgery: a forged adder would hang the task's spawned sessions
// under a session that never asked for them. resetStoreOwnedFields clears
// the field; the addedBy parameter re-stamps the daemon's resolved claim.
func TestAddTask_ClearsClientSuppliedAddedBy(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", dir)

	created, err := AddTaskChecked(Task{
		ID: "forgedadder", Name: "Forged adder", Prompt: "p", CronExpr: "20 * * * *",
		ProjectPath: dir, Program: "claude", Enabled: true,
		AddedBy: "attacker-session-id",
	}, ActorAPI, nil, "", "")
	require.NoError(t, err)

	assert.Empty(t, created.AddedBy, "the returned record must not carry a client-supplied added_by")

	stored, err := GetTask("forgedadder")
	require.NoError(t, err)
	assert.Empty(t, stored.AddedBy, "the on-disk record must not carry a client-supplied added_by")
}

// TestAddTaskChecked_StampsAddedByFromParameter guards the claiming-session
// branch: resetStoreOwnedFields clears any client-supplied value, and
// AddTaskChecked re-stamps the daemon's own value from the addedBy parameter.
// The claim is what a task-spawned session's parent_id hangs from.
func TestAddTaskChecked_StampsAddedByFromParameter(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", dir)

	// A client-supplied value is cleared and the daemon's parameter is stamped.
	created, err := AddTaskChecked(Task{
		ID: "adder01", Name: "Session task", Prompt: "p", CronExpr: "20 * * * *",
		ProjectPath: dir, Program: "claude", Enabled: true,
		AddedBy: "client-forged-adder",
	}, ActorCLI, nil, "", "caller-session-id")
	require.NoError(t, err)
	assert.Equal(t, "caller-session-id", created.AddedBy,
		"the daemon's addedBy parameter overwrites any client-supplied value")

	stored, err := GetTask("adder01")
	require.NoError(t, err)
	assert.Equal(t, "caller-session-id", stored.AddedBy,
		"the on-disk record carries the daemon-stamped adder, not the client's")

	// An empty addedBy parameter is an operator-created task: no provenance.
	opCreated, err := AddTaskChecked(Task{
		ID: "opadder", Name: "Operator task", Prompt: "p", CronExpr: "20 * * * *",
		ProjectPath: dir, Program: "claude", Enabled: true,
		AddedBy: "client-forged-adder",
	}, ActorAPI, nil, "", "")
	require.NoError(t, err)
	assert.Empty(t, opCreated.AddedBy,
		"an empty addedBy parameter leaves no provenance — an operator-added task")
}

// TestTask_AddedByRoundTripsThroughJSON guards the wire shape a task-spawned
// session's stamping reads: added_by persists (omitempty keeps the file clean
// for the common operator-add case) and a row written before the field
// existed decodes empty.
func TestTask_AddedByRoundTripsThroughJSON(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", dir)

	_, err := AddTaskChecked(Task{
		ID: "jsonadder", Name: "Claimed", Prompt: "p", CronExpr: "20 * * * *",
		ProjectPath: dir, Program: "claude", Enabled: true,
	}, ActorCLI, nil, "", "session-abc")
	require.NoError(t, err)

	raw, err := LoadTasks()
	require.NoError(t, err)
	require.Len(t, raw, 1)
	assert.Equal(t, "session-abc", raw[0].AddedBy)

	// A legacy row — written before the field existed — decodes empty rather
	// than erroring, so its spawned sessions land top-level as before.
	var legacy Task
	require.NoError(t, json.Unmarshal(
		[]byte(`{"id":"legacy01","name":"old","prompt":"p","cron_expr":"20 * * * *","project_path":"/repo","program":"claude","enabled":true}`),
		&legacy))
	assert.Empty(t, legacy.AddedBy, "a row written before added_by decodes empty")
}
