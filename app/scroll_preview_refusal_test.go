package app

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/keys"
)

// ----------------------------------------------------------------------------
// #7971 — when the selection's tab is on screen only as a transient preview
// (the `· preview` header inside a pane committed to something else), the
// scroll keys' refusal must say so and name the remedy: open the pane for
// real, with the key the user's [keys] config binds for it. Every other
// dead-scroll case keeps the #7700 message byte for byte.
// ----------------------------------------------------------------------------

// pressScrollKey drives a scroll key through the default dispatch and returns
// the command it scheduled.
func pressScrollKey(h *home, msg tea.KeyMsg, name keys.KeyName) tea.Cmd {
	_, cmd := h.handleDefaultKeyPress(msg, name)
	return cmd
}

// previewScene builds the issue's repro: alpha's pane is open and committed
// while beta's tab shows inside it as a transient preview — and the focus
// ring rests on the tree, so focusedContentPane resolves no pane for the
// scroll keys even though the screen is showing beta.
func previewScene(t *testing.T, h *home) {
	t.Helper()
	pressKey(t, h, "s")
	require.Equal(t, 1, h.store.NumOpenPanes(), "precondition: alpha's pane is open")
	h.sidebar.SetSelectedInstance(1)
	_ = h.selectionChanged()
	require.NotNil(t, h.panePreviewTxn, "precondition: beta is showing as a transient preview")
	require.Contains(t, h.View(), "· preview", "precondition: the preview is on screen")
	h.focusTreeForNav()
	require.Nil(t, h.focusedOpenPane(), "precondition: the tree cursor owns focus")
}

// TestScrollRefusalOnTransientPreviewNamesTheRemedy is the issue's repro end
// to end: with the tree cursor on a session shown only as a `· preview`,
// ctrl+u/ctrl+d refuse with a message that names the preview and the
// configured open-pane key — never "nothing to scroll", which read as
// contradicting the screen.
func TestScrollRefusalOnTransientPreviewNamesTheRemedy(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  tea.KeyMsg
		key  keys.KeyName
	}{
		{"ctrl+u", tea.KeyMsg{Type: tea.KeyCtrlU}, keys.KeyShiftUp},
		{"ctrl+d", tea.KeyMsg{Type: tea.KeyCtrlD}, keys.KeyShiftDown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := paneTestHome(t)
			previewScene(t, h)

			cmd := pressScrollKey(h, tc.msg, tc.key)

			assert.NotNil(t, cmd, "the notice schedules its auto-clear")
			full := h.errBox.FullError()
			assert.Contains(t, full, "preview only", "the refusal must say the view is a preview")
			assert.Contains(t, full, "`s` open pane", "the refusal must name the open-pane remedy with its key")
			assert.Contains(t, full, "to scroll", "the refusal must say what the pane is for")
			assert.NotContains(t, full, "nothing to scroll",
				"the old message reads as contradicting the preview on screen")
		})
	}
}

// TestScrollRefusalOnPreviewNamesTheConfiguredKey: the remedy names the key
// the user's [keys] config binds for opening a pane, resolved from the
// effective binding table — never a hard-coded letter.
func TestScrollRefusalOnPreviewNamesTheConfiguredKey(t *testing.T) {
	t.Cleanup(func() {
		if err := keys.ApplyOverrides(nil); err != nil {
			t.Fatalf("restoring default keymap: %v", err)
		}
	})
	require.NoError(t, keys.ApplyOverrides(map[string][]string{"open_pane": {"z"}}))

	h := paneTestHome(t)
	alpha := h.store.GetInstanceByTitle("alpha")
	// "s" is no longer the open-pane binding, so the pane opens through the
	// verb directly; the scene is identical to the default-key repro.
	_, _ = h.openOrFocusPane(alpha, 0)
	require.Equal(t, 1, h.store.NumOpenPanes())
	h.sidebar.SetSelectedInstance(1)
	_ = h.selectionChanged()
	require.NotNil(t, h.panePreviewTxn, "precondition: beta is showing as a transient preview")
	h.focusTreeForNav()

	pressScrollKey(h, tea.KeyMsg{Type: tea.KeyCtrlU}, keys.KeyShiftUp)

	full := h.errBox.FullError()
	assert.Contains(t, full, "preview only")
	assert.Contains(t, full, "`z` open pane", "the refusal must name the configured key, not the default")
	assert.NotContains(t, full, "`s` open pane", "the default key must not leak into the remedy")
}

// TestScrollRefusalWithoutPreviewKeepsTheOldNotice: with no pane bound to the
// selection's tab AND no preview showing it, the refusal keeps the #7700
// message byte for byte — the new wording is only for the preview case.
func TestScrollRefusalWithoutPreviewKeepsTheOldNotice(t *testing.T) {
	h := paneTestHome(t)
	previewScene(t, h)
	h.cancelPanePreview(false)
	require.Nil(t, h.panePreviewTxn, "precondition: nothing is previewed")

	pressScrollKey(h, tea.KeyMsg{Type: tea.KeyCtrlU}, keys.KeyShiftUp)

	assert.Equal(t, "nothing to scroll — no pane is showing the selected tab",
		h.errBox.FullError(), "every other dead case keeps the #7700 message byte for byte")
}
