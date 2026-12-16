package tree

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

func questionInstance(t *testing.T, reason string) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{
		Title: "feature", Path: t.TempDir(), Program: "test",
	})
	require.NoError(t, err)
	inst.Branch = "af-feature"
	inst.SetStatusForTest(session.Running)
	_, err = inst.SetOwnedAttention(reason, session.AttentionOriginAskPrefix+"q-1", time.Now())
	require.NoError(t, err)
	return inst
}

// TestInstanceRendererOpenQuestionDetail pins #8448 PR 3's row: a request an
// `af ask` question raised keeps the "!" every request wears in the status
// slot — so the needs-you count, the filter and the `!` key read one mark —
// and its detail line reads "? <header>" instead of "needs attention: …".
func TestInstanceRendererOpenQuestionDetail(t *testing.T) {
	inst := questionInstance(t, "Which DB?")
	require.True(t, QuestionShown(inst))

	r := NewInstanceRenderer()
	r.SetWidth(120)
	out := ansiEscape.ReplaceAllString(r.Render(inst, 1, true, false, false), "")
	assert.Contains(t, out, strings.TrimSpace(AttentionIcon), "the row keeps the attention mark")
	assert.Contains(t, out, "? Which DB? · af-feature", "the question leads the detail line")
	assert.NotContains(t, out, "needs attention", "a question does not read as a plain request")

	bare := questionInstance(t, "")
	out = ansiEscape.ReplaceAllString(r.Render(bare, 1, true, false, false), "")
	assert.Contains(t, out, "? question waiting")
}

// TestQuestionShownNeedsAnAskOrigin pins the predicate to the daemon-recorded
// origin: a request the agent raised for itself, whatever its reason says,
// is never a question, and a question row stops reading as one with its mark.
func TestQuestionShownNeedsAnAskOrigin(t *testing.T) {
	plain := attentionInstance(t, session.Ready, "? looks like a question")
	assert.False(t, QuestionShown(plain))
	assert.Empty(t, plain.Attention().QuestionID())

	asked := questionInstance(t, "Which DB?")
	assert.Equal(t, "q-1", asked.Attention().QuestionID())
	asked.ClearAttention(asked.Attention().SetAt)
	assert.False(t, QuestionShown(asked))
	assert.False(t, QuestionShown(nil))
}
