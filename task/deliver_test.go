package task

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/mail"
)

// The delivery mode (task/deliver.go): prompt stays the default for new and
// existing tasks, mail needs a deliverable target, and the field rides every
// write path canonically.

func TestCanonicalDeliver(t *testing.T) {
	for in, want := range map[string]string{
		"": DeliverPrompt, "  ": DeliverPrompt, "prompt": DeliverPrompt,
		"Mail": DeliverMail, " mail ": DeliverMail, "pigeon": "pigeon",
	} {
		assert.Equal(t, want, CanonicalDeliver(in), "CanonicalDeliver(%q)", in)
	}
	assert.Equal(t, DeliverPrompt, Task{}.DeliveryMode(), "a legacy row reads as prompt")
	assert.False(t, Task{}.DeliversMail())
}

func TestValidateTriggerDeliver(t *testing.T) {
	base := Task{ID: "t1", CronExpr: "0 3 * * *", Prompt: "p", Enabled: true}
	for _, tc := range []struct {
		name, deliver, target, prompt, wantErr string
	}{
		{name: "default", deliver: "", target: ""},
		{name: "explicit prompt without target", deliver: "prompt"},
		{name: "mail to a target", deliver: "mail", target: "lane"},
		{name: "mail without a target", deliver: "mail", wantErr: "without a target session"},
		{name: "mail to a whitespace target", deliver: "mail", target: "   ", wantErr: "without a target session"},
		{name: "mail to human", deliver: "mail", target: "human", wantErr: "operator's mail address"},
		{name: "mail to a group", deliver: "mail", target: "@idle", wantErr: "cannot receive af mail"},
		{name: "mail to a sender-only address", deliver: "mail", target: "task:x", wantErr: "cannot receive af mail"},
		{name: "unknown mode", deliver: "pigeon", target: "lane", wantErr: "unknown deliver mode"},
		{name: "mail prompt over the body cap", deliver: "mail", target: "lane", prompt: strings.Repeat("x", mail.MaxBodyBytes+1), wantErr: "af mail holds at most"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tk := base
			tk.Deliver, tk.TargetSession = tc.deliver, tc.target
			if tc.prompt != "" {
				tk.Prompt = tc.prompt
			}
			err := tk.ValidateTrigger()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestAddTaskStoresPromptAsAbsentAndMailCanonically(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", dir)

	created, err := AddTaskChecked(Task{
		ID: "p1", CronExpr: "0 3 * * *", Prompt: "p", ProjectPath: dir,
		Program: "claude", TargetSession: "lane", Deliver: "prompt",
	}, ActorCLI, nil, "", "")
	require.NoError(t, err)
	assert.Empty(t, created.Deliver)
	raw, err := os.ReadFile(filepath.Join(dir, "tasks.json"))
	require.NoError(t, err)
	assert.NotContains(t, string(raw), `"deliver"`, "a prompt task gains no new key on disk")

	created, err = AddTaskChecked(Task{
		ID: "m1", CronExpr: "0 3 * * *", Prompt: "p", ProjectPath: dir,
		Program: "claude", TargetSession: "lane", Deliver: " MAIL ",
	}, ActorCLI, nil, "", "")
	require.NoError(t, err)
	assert.Equal(t, DeliverMail, created.Deliver)

	_, err = AddTaskChecked(Task{
		ID: "m2", CronExpr: "0 3 * * *", Prompt: "p", ProjectPath: dir,
		Program: "claude", Deliver: "mail",
	}, ActorCLI, nil, "", "")
	require.Error(t, err, "mail without a target is refused at create")
}

func TestUpdateTaskPatchesDeliver(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", dir)
	require.NoError(t, AddTask(Task{
		ID: "abc", CronExpr: "0 3 * * *", Prompt: "p", ProjectPath: dir,
		Program: "claude", TargetSession: "lane",
	}))

	m := DeliverMail
	updated, err := UpdateTask("abc", TaskUpdate{Deliver: &m}, ProjectExpectation{})
	require.NoError(t, err)
	assert.Equal(t, DeliverMail, updated.Deliver)
	require.NotEmpty(t, updated.Audit)
	assert.Contains(t, updated.Audit[len(updated.Audit)-1].Fields, "deliver")

	// Clearing the target of a mail task is refused, not silently reverted
	// to typing.
	empty := ""
	_, err = UpdateTask("abc", TaskUpdate{TargetSession: &empty}, ProjectExpectation{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "without a target session")

	p := DeliverPrompt
	updated, err = UpdateTask("abc", TaskUpdate{Deliver: &p}, ProjectExpectation{})
	require.NoError(t, err)
	assert.Empty(t, updated.Deliver, "reverting returns the row to its default shape")

	assert.False(t, TaskUpdate{Deliver: &p}.IsEmpty())
	assert.Equal(t, &m, DiffTask(Task{}, Task{Deliver: m}).Deliver)
}

func TestMailSubject(t *testing.T) {
	assert.Equal(t, "nightly review", MailSubject(Task{ID: "a1", Name: " nightly\nreview "}))
	assert.Equal(t, "task a1", MailSubject(Task{ID: "a1"}))
}
