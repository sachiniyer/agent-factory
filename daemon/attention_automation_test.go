package daemon

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// automatedSends are the prompts that come from automation rather than the
// user (#8926): another session's send-prompt (it carries the sender's
// SessionID), a task delivery (TaskOrigin and TaskID), and a mail nudge the
// daemon types (TaskOrigin alone).
var automatedSends = []struct {
	name string
	req  SendPromptRequest
}{
	{"another session", SendPromptRequest{Prompt: "do X", SessionID: "sender-session-id"}},
	{"a task", SendPromptRequest{Prompt: "tick", TaskOrigin: true, TaskID: "task-1"}},
	{"a mail nudge", SendPromptRequest{Prompt: taskMailNudgeLine(1), TaskOrigin: true}},
}

// A prompt from automation is not the user's answer: it neither clears an open
// request to the user, nor does the work it starts count as the answer — on
// either work path (the liveness edge and the poll's work evidence). The
// request was raised while the agent waited at Ready, so it carries a
// satisfied idle spell: without the fix, the first sign of work answers it.
// An unconfirmed verdict is treated the same: the prompt may have arrived.
func TestAutomatedPromptDoesNotAnswerAttention(t *testing.T) {
	statuses := []session.PromptDeliveryStatus{session.PromptDelivered, session.PromptSentUnverified}
	for _, send := range automatedSends {
		for _, status := range statuses {
			t.Run(send.name+"/"+string(status), func(t *testing.T) {
				drain := queuedAttentionClears(t)
				manager, repoID, inst := promptTargetWithAttention(t, status)
				req := send.req
				req.Title, req.RepoID = "worker", repoID
				_, err := manager.SendPromptWithStatus(req)
				require.NoError(t, err)
				drain()
				require.True(t, inst.HasAttention(), "a prompt from automation does not clear a request to the user")

				_, epoch := inst.InFlightOpAndEpoch()
				_, answered := inst.AttentionAnsweredByWork(epoch)
				require.False(t, answered, "the work the automated prompt starts is not the user's answer")
				require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveRunning)))
				require.True(t, inst.HasAttention(), "nor is the Running edge it causes")
			})
		}
	}
}

// Control: the user's own prompt — no SessionID, no task — still answers.
func TestUserPromptStillAnswersAttentionAfterAutomatedOne(t *testing.T) {
	drain := queuedAttentionClears(t)
	manager, repoID, inst := promptTargetWithAttention(t, session.PromptDelivered)
	_, err := manager.SendPromptWithStatus(SendPromptRequest{Title: "worker", RepoID: repoID, Prompt: "do X", SessionID: "sender-session-id"})
	require.NoError(t, err)
	drain()
	require.True(t, inst.HasAttention())

	_, err = manager.SendPromptWithStatus(SendPromptRequest{Title: "worker", RepoID: repoID, Prompt: "B"})
	require.NoError(t, err)
	drain()
	require.False(t, inst.HasAttention(), "the user's prompt answers the request")
}
