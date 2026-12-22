package ui

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/task"
)

// The task form's delivery-mode row (task mail delivery): it seeds from the
// stored mode, toggles, saves in the stored form ("" for prompt), and refuses
// mail without a target session rather than reverting it to typing.

func editTaskWithDeliver(t *testing.T, deliver, target string) *TaskPane {
	t.Helper()
	tp := NewTaskPane()
	tp.SetTasks([]task.Task{{
		ID: "abc", Name: "nightly", Prompt: "do it", CronExpr: "* * * * *",
		ProjectPath: newGitRepo(t), TargetSession: target, Deliver: deliver, Enabled: true,
	}})
	tp.SetFocus(true)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})
	require.True(t, tp.IsEditing())
	return tp
}

func TestTaskPaneDeliverSeedsAndToggles(t *testing.T) {
	tp := editTaskWithDeliver(t, "", "lane")
	assert.False(t, tp.editDeliverMail, "a legacy task opens on prompt")
	assert.Equal(t, "", tp.deliverValue(), "prompt saves as the empty stored form")
	tp.SetSize(80, 40)
	assert.Contains(t, tp.String(), "Deliver:")

	tabN(tp, taskFocusDeliver)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRight})
	assert.True(t, tp.editDeliverMail)
	assert.Equal(t, task.DeliverMail, tp.deliverValue())
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyLeft})
	assert.False(t, tp.editDeliverMail)

	assert.True(t, editTaskWithDeliver(t, "mail", "lane").editDeliverMail, "a mail task opens on mail")
}

func TestTaskPaneDeliverMailNeedsATarget(t *testing.T) {
	tp := editTaskWithDeliver(t, "mail", "lane")
	tp.editTarget.SetValue("")
	msg, focus := tp.validateForm()
	assert.Contains(t, msg, "mail delivery needs a target session")
	assert.Equal(t, taskFocusDeliver, focus)
}
