package ui

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/layout"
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
	rows := warningBanner(inst, 60, 20, true)
	require.NotEmpty(t, rows)
	assert.Equal(t, "? Which DB? · i answer", strings.TrimSpace(paneANSI.ReplaceAllString(rows[0], "")))
	assert.Equal(t, "", rows[len(rows)-1], "a blank row sets the banner apart from the content")

	inst.ClearAttention(inst.Attention().SetAt)
	assert.Empty(t, warningBanner(inst, 60, 20, true), "the banner leaves with the mark")
	assert.Empty(t, warningBanner(attentionUIInstance(t, "plain"), 60, 20, true), "a plain request has no question row")
}

// TestPaneBannerGatesTheKeyOnItsTarget pins the answer-target gate: the
// advertised key leaves when the key no longer targets the pane's session, but
// the "? <question>" row stays — the key's target (the sidebar cursor) can be a
// different session than the one a committed pane shows, and the banner must
// never name a key whose target it does not perform (#8448 fix).
func TestPaneBannerGatesTheKeyOnItsTarget(t *testing.T) {
	inst := questionUIInstance(t, "asker")
	rows := warningBanner(inst, 60, 20, false)
	require.NotEmpty(t, rows)
	assert.Equal(t, "? Which DB?", strings.TrimSpace(paneANSI.ReplaceAllString(rows[0], "")),
		"the question row stays when the key does not target this pane's session")
	assert.NotContains(t, paneANSI.ReplaceAllString(rows[0], ""), "i answer",
		"only the key advertisement is gated on the target")

	// Gated across a narrow pane too: the banner never carries the key, even
	// when the wrap splits the question across rows.
	for _, row := range warningBanner(inst, 6, 20, false) {
		assert.NotContains(t, paneANSI.ReplaceAllString(row, ""), "i answer",
			"the gated banner never carries the key")
	}
}

// TestPaneWindowBannerAdvertisesTheKeyOnlyForItsTarget drives the gate through
// the TabbedWindow render path, the way the app paints panes: SetAnswerTarget
// is the cursor's row, and the window advertises the key only when its own
// effective instance is that row.
func TestPaneWindowBannerAdvertisesTheKeyOnlyForItsTarget(t *testing.T) {
	inst := questionUIInstance(t, "asker")
	other := questionUIInstance(t, "bystander")
	w := NewTabbedWindow(NewTabPane(staticPreview("body")), nil)
	setWindowInstance(w, inst)
	w.SetRect(layout.Rect{W: 60, H: 12})
	require.NoError(t, w.UpdateContent(inst))

	strip := func() string { return paneANSI.ReplaceAllString(w.String(), "") }

	w.SetAnswerTarget(inst)
	assert.Contains(t, strip(), "Which DB? · i answer",
		"the banner advertises the key when the cursor targets this pane's session")

	w.SetAnswerTarget(other)
	out := strip()
	assert.Contains(t, out, "Which DB?", "the question row stays for a different target")
	assert.NotContains(t, out, "i answer", "the key is not advertised for another session")

	w.SetAnswerTarget(nil)
	out = strip()
	assert.Contains(t, out, "Which DB?", "the question row stays with no cursor target")
	assert.NotContains(t, out, "i answer", "no target means no advertisement")
}
