package ui

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/task"
)

// The task form's delivery-mode row (task mail delivery): it seeds from the
// stored mode, cycles default → mail → prompt, saves in the stored form (""
// for the default), and refuses mail without a target session rather than
// reverting it to typing.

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

func TestTaskPaneDeliverSeedsAndCycles(t *testing.T) {
	tp := editTaskWithDeliver(t, "", "lane")
	assert.Equal(t, "", tp.deliverValue(), "a legacy task opens on the default, saved as the empty stored form")
	tp.SetSize(80, 40)
	assert.Contains(t, tp.String(), "default")

	tabN(tp, taskFocusDeliver)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRight})
	assert.Equal(t, task.DeliverMail, tp.deliverValue())
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRight})
	assert.Equal(t, task.DeliverPrompt, tp.deliverValue(), "prompt is a choice of its own, kept as prompt")
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRight})
	assert.Equal(t, "", tp.deliverValue())
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyLeft})
	assert.Equal(t, task.DeliverPrompt, tp.deliverValue())

	assert.Equal(t, task.DeliverMail, editTaskWithDeliver(t, "mail", "lane").deliverValue(), "a mail task opens on mail")
	assert.Equal(t, task.DeliverPrompt, editTaskWithDeliver(t, "prompt", "lane").deliverValue(), "a prompt task opens on prompt")
}

func TestTaskPaneDeliverMailNeedsATarget(t *testing.T) {
	tp := editTaskWithDeliver(t, "mail", "lane")
	tp.editTarget.SetValue("")
	msg, focus := tp.validateForm()
	assert.Contains(t, msg, "mail delivery needs a target session")
	assert.Equal(t, taskFocusDeliver, focus)
}
