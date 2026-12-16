package ui

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/session"
)

// questionUIInstance is a live row whose attention request an open `af ask`
// question to the human raised (#8448).
func questionUIInstance(t *testing.T, title string) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: t.TempDir(), Program: "test"})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)
	_, err = inst.SetOwnedAttention("Which DB?", session.AttentionOriginAskPrefix+"q-1", time.Now())
	require.NoError(t, err)
	return inst
}

// TestMenuOffersAnswerOnlyOnQuestionRow pins the footer: the answer key rides
// beside `!` on a row whose mark stands for an open question, and a plain
// attention request or a quiet row does not advertise it.
func TestMenuOffersAnswerOnlyOnQuestionRow(t *testing.T) {
	m := NewMenu()
	m.SetInstance(questionUIInstance(t, "asker"))
	assert.True(t, menuHasOption(m, keys.KeyAnswerQuestion), "a question row advertises the answer key")
	assert.True(t, menuHasOption(m, keys.KeyDismissAttention), "and still the dismiss key")
	m.SetSize(200, 1)
	assert.Contains(t, stripANSI(m.String()), "i answer")

	m.SetInstance(attentionUIInstance(t, "plain"))
	assert.False(t, menuHasOption(m, keys.KeyAnswerQuestion), "a plain request has nothing to answer")
	m.SetInstance(readyUIInstance())
	assert.False(t, menuHasOption(m, keys.KeyAnswerQuestion))
}

// TestPaneBannerLeadsWithTheQuestion pins the pane half: the open question
// leads the banner in full with the key that answers it, above any standing
// warning, and leaves with the mark.
func TestPaneBannerLeadsWithTheQuestion(t *testing.T) {
	inst := questionUIInstance(t, "asker")
	rows := warningBanner(inst, 60, 20)
	require.NotEmpty(t, rows)
	assert.Equal(t, "? Which DB? · i answer", strings.TrimSpace(paneANSI.ReplaceAllString(rows[0], "")))
	assert.Equal(t, "", rows[len(rows)-1], "a blank row sets the banner apart from the content")

	inst.ClearAttention(inst.Attention().SetAt)
	assert.Empty(t, warningBanner(inst, 60, 20), "the banner leaves with the mark")
	assert.Empty(t, warningBanner(attentionUIInstance(t, "plain"), 60, 20), "a plain request has no question row")
}
