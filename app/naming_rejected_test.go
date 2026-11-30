package app

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// namingFormHome builds a home parked in the create form holding an instance
// titled title — enough for Enter to reach the title gates: a real projection
// for the collision checks, an errBox for the refusal notices.
func namingFormHome(t *testing.T, title string, backend session.BackendKind) *home {
	t.Helper()
	h := newTestHome(t)
	h.state = stateNew
	h.errBox.SetSize(120, 1)
	inst, err := session.NewInstance(session.InstanceOptions{
		Title:   title,
		Path:    t.TempDir(),
		Program: "claude",
		Backend: backend,
	})
	require.NoError(t, err)
	h.namingInstance = inst
	return h
}

// addStoredSession puts an existing session in the projection so the naming
// gates see it as the collision to refuse.
func addStoredSession(t *testing.T, h *home, title string) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{
		Title:   title,
		Path:    t.TempDir(),
		Program: "claude",
	})
	require.NoError(t, err)
	h.store.AddInstance(inst)
	return inst
}

// TestHandleStateNewRetypeReplacesRejectedTitle is the #8026 defect: after the
// form refuses the typed name, the next printable keystroke replaces the whole
// rejected text instead of appending to it, and typing appends normally again
// after that first keystroke.
func TestHandleStateNewRetypeReplacesRejectedTitle(t *testing.T) {
	h := namingFormHome(t, "alpha", session.BackendLocal)
	addStoredSession(t, h, "alpha")

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyEnter})
	require.Equal(t, stateNew, h.state, "the duplicate is refused and the form stays open")
	require.Equal(t, "alpha", h.namingInstance.Title, "the rejected text stays in the field")
	require.True(t, h.namingTitleRejected.Load(), "the refusal arms replace-on-type")

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("my session")})
	assert.Equal(t, "my session", h.namingInstance.Title,
		"the typed replacement must replace the rejected title, not append to it")
	assert.False(t, h.namingTitleRejected.Load(), "the first keystroke consumes the arming")

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(" v2")})
	assert.Equal(t, "my session v2", h.namingInstance.Title, "typing then appends normally")
}

// TestHandleStateNewEveryTitleRefusalArmsRetype pins #8026's "every refusal"
// property: each validation refusal of the name field arms replace-on-type —
// not only the duplicate the issue reported — so the next printable keystroke
// retypes the rejected text whichever gate refused it.
func TestHandleStateNewEveryTitleRefusalArmsRetype(t *testing.T) {
	for _, tc := range []struct {
		name    string
		title   string
		backend session.BackendKind
		setup   func(t *testing.T, h *home)
		notice  string
	}{
		{
			name:   "whitespace-only title",
			title:  "   ",
			notice: "title cannot be empty",
		},
		{
			name:   "title over the 32-cell cap",
			title:  strings.Repeat("a", 33),
			notice: "cannot be longer than 32 characters",
		},
		{
			name:   "reserved root title",
			title:  "root",
			notice: "is reserved for the daemon-managed root agent",
		},
		{
			name:  "exact duplicate",
			title: "alpha",
			setup: func(t *testing.T, h *home) {
				addStoredSession(t, h, "alpha")
			},
			notice: `session with title "alpha" already exists`,
		},
		{
			name:  "sanitize collision with an existing session",
			title: "myapp",
			setup: func(t *testing.T, h *home) {
				addStoredSession(t, h, "MyApp")
			},
			notice: "conflicts with existing session",
		},
		{
			name:    "remote-hook title without an ASCII alphanumeric",
			title:   "日本語",
			backend: session.BackendLocal,
			setup: func(t *testing.T, h *home) {
				h.pendingBackend = "hook"
			},
			notice: "ASCII letter or digit",
		},
		{
			name:    "remote-hook slug collision",
			title:   "my_app",
			backend: session.BackendLocal,
			setup: func(t *testing.T, h *home) {
				// The already-created session really is remote — it was
				// provisioned by the daemon — so it keeps its hook runtime;
				// that is what the collision is against.
				restore := session.SetBackendFactoryForTest(func(opts session.InstanceOptions, _ string) (session.Backend, error) {
					if opts.ForceRemote {
						return &session.HookBackend{}, nil
					}
					return &session.LocalBackend{}, nil
				})
				t.Cleanup(restore)
				existing, err := session.NewInstance(session.InstanceOptions{
					Title:       "myapp",
					Path:        t.TempDir(),
					Program:     "claude",
					ForceRemote: true,
				})
				require.NoError(t, err)
				h.store.AddInstance(existing)
				h.pendingBackend = "hook"
			},
			notice: "already maps to hook name",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := namingFormHome(t, tc.title, tc.backend)
			if tc.setup != nil {
				tc.setup(t, h)
			}

			_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyEnter})

			require.Equal(t, stateNew, h.state, "the refusal keeps the form open")
			require.NotNil(t, h.namingInstance, "the naming instance is not submitted")
			require.Equal(t, tc.title, h.namingInstance.Title, "the rejected text stays")
			require.True(t, h.namingTitleRejected.Load(),
				"every title refusal arms replace-on-type")
			assert.Contains(t, h.errBox.String(), tc.notice,
				"the expected gate refused this title")

			_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
			assert.Equal(t, "x", h.namingInstance.Title,
				"the retype replaced the rejected text")
			assert.False(t, h.namingTitleRejected.Load())
		})
	}
}

// TestHandleStateNewEditingKeysAmendRejectedTitle pins the other half of
// #8026's safe-retype property: an editing key keeps the rejected text so the
// user can amend it, and typing after it appends normally to what is left.
func TestHandleStateNewEditingKeysAmendRejectedTitle(t *testing.T) {
	h := namingFormHome(t, "alpha", session.BackendLocal)
	addStoredSession(t, h, "alpha")

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyEnter})
	require.True(t, h.namingTitleRejected.Load())

	// Backspace trims the rejected text in place and ends the arming.
	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyBackspace})
	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyBackspace})
	require.False(t, h.namingTitleRejected.Load())
	require.Equal(t, "alp", h.namingInstance.Title)

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("ine")})
	assert.Equal(t, "alpine", h.namingInstance.Title,
		"typed input appends to the amended text, it does not replace it")
}

// TestHandleStateNewClearLineDisarmsRejectedTitle pins the line-clear key as
// the other editing key: it empties the rejected text and ends the arming, so
// what is typed next lands on an empty field.
func TestHandleStateNewClearLineDisarmsRejectedTitle(t *testing.T) {
	h := namingFormHome(t, "alpha", session.BackendLocal)
	addStoredSession(t, h, "alpha")

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyEnter})
	require.True(t, h.namingTitleRejected.Load())

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyCtrlU})
	require.False(t, h.namingTitleRejected.Load())
	require.Empty(t, h.namingInstance.Title)

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("fresh")})
	assert.Equal(t, "fresh", h.namingInstance.Title)
}

// TestHandleStateNewNonEditingKeysKeepArming pins the boundary the other way:
// the name field is a flat string with no caret, so delete/arrows/home/end are
// no-ops on it — a keypress that edited nothing must not silently end the
// replace-on-type arming and recreate the append defect it guards.
func TestHandleStateNewNonEditingKeysKeepArming(t *testing.T) {
	h := namingFormHome(t, "alpha", session.BackendLocal)
	addStoredSession(t, h, "alpha")

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyEnter})
	require.True(t, h.namingTitleRejected.Load())

	for _, key := range []tea.KeyMsg{
		{Type: tea.KeyLeft},
		{Type: tea.KeyRight},
		{Type: tea.KeyHome},
		{Type: tea.KeyEnd},
		{Type: tea.KeyDelete},
	} {
		_, _ = h.handleStateNew(key)
	}
	assert.True(t, h.namingTitleRejected.Load(),
		"keys the field does not support edit nothing, so the arming stands")
	assert.Equal(t, "alpha", h.namingInstance.Title)

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("beta")})
	assert.Equal(t, "beta", h.namingInstance.Title)
}

// TestHandleStateNewRefusalRearmsAfterAmendment pins that the arming is per
// refusal, not per form: amending the rejected text, then being refused again
// on the amended title, arms it again for the next keystroke.
func TestHandleStateNewRefusalRearmsAfterAmendment(t *testing.T) {
	h := namingFormHome(t, "alpha", session.BackendLocal)
	addStoredSession(t, h, "alpha")

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyEnter})
	require.True(t, h.namingTitleRejected.Load())

	// Amend back to the same colliding title through ordinary editing.
	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyBackspace})
	require.False(t, h.namingTitleRejected.Load())
	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("ha")})
	require.Equal(t, "alpha", h.namingInstance.Title)

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyEnter})
	require.True(t, h.namingTitleRejected.Load(), "the second refusal arms again")

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("beta")})
	assert.Equal(t, "beta", h.namingInstance.Title)
}

// TestHandleStateNewNonTitleRefusalDoesNotArm pins the boundary the other way:
// a submit refusal that is not about the name — here "still resolving the
// default program" — must not mark a perfectly good title for replacement.
func TestHandleStateNewNonTitleRefusalDoesNotArm(t *testing.T) {
	h := namingFormHome(t, "fine-title", session.BackendLocal)
	h.remoteDefaultPending = true

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyEnter})

	assert.Equal(t, stateNew, h.state, "a deferred submit keeps the form open")
	assert.False(t, h.namingTitleRejected.Load(),
		"a non-title refusal does not arm replace-on-type")

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	assert.Equal(t, "fine-titlex", h.namingInstance.Title,
		"typing appends to a title that was never refused")
}

// TestHandleStateNewCancelClearsRejectedArming pins that cancel drops the
// arming with the naming session itself, so nothing leaks into the next
// create form.
func TestHandleStateNewCancelClearsRejectedArming(t *testing.T) {
	h := namingFormHome(t, "alpha", session.BackendLocal)
	addStoredSession(t, h, "alpha")

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyEnter})
	require.True(t, h.namingTitleRejected.Load())

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyEsc})
	assert.False(t, h.namingTitleRejected.Load(), "cancel clears the arming")
	assert.Nil(t, h.namingInstance)
}

// TestHandleStateNewPasteReplacesRejectedTitle pins #8026's paste path: an
// armed rejected title is replaced by the next printable payload, paste
// included — while a payload with no printable runes is not a keystroke and
// neither replaces nor disarms.
func TestHandleStateNewPasteReplacesRejectedTitle(t *testing.T) {
	h := namingFormHome(t, "alpha", session.BackendLocal)
	addStoredSession(t, h, "alpha")

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyEnter})
	require.True(t, h.namingTitleRejected.Load())

	// A control-only paste payload carries no printable runes: not a keystroke.
	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyRunes, Paste: true, Runes: []rune("\n\t\r")})
	assert.True(t, h.namingTitleRejected.Load())
	assert.Equal(t, "alpha", h.namingInstance.Title)

	_, _ = h.handleStateNew(tea.KeyMsg{Type: tea.KeyRunes, Paste: true, Runes: []rune("my session")})
	assert.Equal(t, "my session", h.namingInstance.Title,
		"a pasted replacement replaces the rejected title too")
	assert.False(t, h.namingTitleRejected.Load())
}
