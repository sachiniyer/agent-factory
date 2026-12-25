package task

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The explicit-prompt repair (#8685 review, P2): a v1.0.388–392 task a person
// switched from mail back to typing stored "" and would be mailed by the new
// default. Its audit trail proves the switch, so it is set to prompt, once.
func TestRepairExplicitPromptChoices(t *testing.T) {
	at := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	created := AuditEntry{At: at, Actor: ActorCLI, Action: AuditCreated}
	personDeliver := AuditEntry{At: at.Add(time.Hour), Actor: ActorTUI, Action: AuditUpdated, Fields: []string{"prompt", "deliver"}}
	daemonDeliver := AuditEntry{At: at.Add(time.Hour), Actor: ActorDaemonUpgrade, Action: AuditUpdated, Fields: []string{"deliver"}}
	base := func(id string) Task {
		return Task{ID: id, Name: id, Prompt: "p", CronExpr: "0 2 * * *", TargetSession: "lane", ProjectPath: "/tmp/p", Enabled: true}
	}
	switched := base("switched")
	switched.Audit = []AuditEntry{created, personDeliver}
	neverMoved := base("never-moved") // added with --deliver prompt, or never chose: unprovable
	neverMoved.Audit = []AuditEntry{created}
	daemonOnly := base("daemon-only")
	daemonOnly.Audit = []AuditEntry{created, daemonDeliver}
	stillMail := base("still-mail")
	stillMail.Deliver = DeliverMail
	stillMail.Audit = []AuditEntry{created, personDeliver}
	path := setupTestTasks(t, []Task{switched, neverMoved, daemonOnly, stillMail})

	tasks, _, err := LoadTasksWithStableRepoBindingUpdates()
	require.NoError(t, err)
	byID := map[string]Task{}
	for _, tk := range tasks {
		byID[tk.ID] = tk
	}
	assert.Equal(t, DeliverPrompt, byID["switched"].Deliver, "a person's switch back to typing is restored")
	last := byID["switched"].Audit[len(byID["switched"].Audit)-1]
	assert.Equal(t, ActorDaemonUpgrade, last.Actor, "the repair names itself in the trail")
	assert.Equal(t, []string{"deliver"}, last.Fields)
	assert.Empty(t, byID["never-moved"].Deliver, "no trace of a choice: left to the default")
	assert.Empty(t, byID["daemon-only"].Deliver, "a daemon canonicalization is not a person's choice")
	assert.Equal(t, DeliverMail, byID["still-mail"].Deliver)
	_, err = os.Stat(path + deliverRepairMarkerSuffix)
	require.NoError(t, err, "the repair is recorded as done")

	// After the repair, a person choosing the default on purpose keeps it,
	// in this process and in a fresh one (the marker, not the memory).
	_, err = UpdateTask("switched", TaskUpdate{Deliver: ptr("")}, ProjectExpectation{})
	require.NoError(t, err)
	deliverRepairDone.Delete(path)
	got, err := GetTask("switched")
	require.NoError(t, err)
	assert.Empty(t, got.Deliver, "the repair runs once: a later --deliver \"\" stays the default")
}
