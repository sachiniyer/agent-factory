package ui

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/layout"
)

// fakeLiveView stands in for a termpane so the window's live render/resize
// plumbing (#1089 PR 1) is testable without a PTY.
type fakeLiveView struct {
	content string
	resizes [][2]int
	// cursorRenders records the showCursor flag of each Render call — the
	// window must ask for the cursor exactly while interactive (#1089 PR 2).
	cursorRenders []bool
	// unpainted models a stream whose first repaint has not landed (#8938).
	unpainted bool
}

func (f *fakeLiveView) Painted() bool { return !f.unpainted }

func (f *fakeLiveView) Render(width, height int, showCursor bool) string {
	f.cursorRenders = append(f.cursorRenders, showCursor)
	return f.content
}
func (f *fakeLiveView) Resize(width, height int) {
	f.resizes = append(f.resizes, [2]int{width, height})
}

func TestTabbedWindowRendersLiveViewWhenBound(t *testing.T) {
	w := NewTabbedWindow(NewTabPane(previewFromInstance), nil)
	w.SetRect(layout.Rect{W: 40, H: 12})

	fake := &fakeLiveView{content: "LIVE-EMBEDDED-TERMINAL"}
	w.SetLive(fake)
	require.True(t, w.HasLive())

	// Binding sizes the live view to the content area: rect minus the frame
	// (2) and the header row (1).
	require.Len(t, fake.resizes, 1)
	assert.Equal(t, [2]int{38, 9}, fake.resizes[0])

	assert.Contains(t, w.String(), "LIVE-EMBEDDED-TERMINAL", "bound window renders the live grid")

	w.SetLive(nil)
	require.False(t, w.HasLive())
	assert.NotContains(t, w.String(), "LIVE-EMBEDDED-TERMINAL", "unbound window falls back to the capture view")
}

func TestTabbedWindowResizesLiveViewWithRect(t *testing.T) {
	w := NewTabbedWindow(NewTabPane(previewFromInstance), nil)
	w.SetRect(layout.Rect{W: 40, H: 12})
	fake := &fakeLiveView{content: "LIVE"}
	w.SetLive(fake)
	require.Len(t, fake.resizes, 1)

	w.SetRect(layout.Rect{W: 60, H: 20})
	require.Len(t, fake.resizes, 2)
	assert.Equal(t, [2]int{58, 17}, fake.resizes[1])

	// A zero rect (auto-hidden pane, §2.6) must NOT push a degenerate
	// winsize at the live attachment — the root model closes it instead.
	w.SetRect(layout.Rect{})
	assert.Len(t, fake.resizes, 2, "zero rect must not resize the live view")
}

func TestTabbedWindowInteractiveCue(t *testing.T) {
	w := NewTabbedWindow(NewTabPane(previewFromInstance), nil)
	w.SetRect(layout.Rect{W: 40, H: 12})
	fake := &fakeLiveView{content: "LIVE"}
	w.SetLive(fake)
	w.Focus()

	// Nav mode: focused teal frame, no cursor requested.
	navFrame := w.String()
	require.NotEmpty(t, fake.cursorRenders)
	assert.False(t, fake.cursorRenders[len(fake.cursorRenders)-1],
		"nav-mode render must not request the cursor")

	// Interactive: the frame changes (the green keyboard-owner cue) and the
	// live render is asked for the cursor overlay.
	w.SetInteractive(true)
	require.True(t, w.Interactive())
	interactiveFrame := w.String()
	assert.True(t, fake.cursorRenders[len(fake.cursorRenders)-1],
		"interactive render must request the cursor")
	assert.NotEqual(t, navFrame, interactiveFrame,
		"interactive mode needs a visible cue distinct from nav focus")

	w.SetInteractive(false)
	assert.Equal(t, navFrame, w.String(), "leaving interactive restores the nav frame")
}

// TestDeadTabClause pins the header's " · dead" fragment (#7944): it reads the
// same stamped Exit the tree row's marker and the roster's `exit` field read,
// so the surfaces cannot disagree about whether a tab is dead.
func TestDeadTabClause(t *testing.T) {
	inst := &session.Instance{Tabs: []*session.Tab{
		{Kind: session.TabKindAgent, Name: "Agent"},
		{Kind: session.TabKindShell, Name: "terminal", Exit: &session.TabExit{StatusKnown: true}},
		{Kind: session.TabKindProcess, Name: "serve", Exit: &session.TabExit{StatusKnown: true, Status: 0}},
	}}
	assert.Equal(t, " · dead", deadTabClause(inst, 1), "a dead shell tab names itself dead")
	assert.Equal(t, "", deadTabClause(inst, 0), "a live tab carries no dead clause")
	assert.Equal(t, "", deadTabClause(inst, 5), "an out-of-range tab carries no dead clause")
	// Shell kind only: a stamped PROCESS exit keeps master's unmarked header —
	// its pane carries tmux's own "Pane is dead" screen (#7944 R5).
	assert.Equal(t, "", deadTabClause(inst, 2), "a dead process tab never gets the header marker")
}

// TestTabbedWindowUnpaintedLiveShowsOwnBindingOnly is #8938: a live stream that
// has not painted yet is a blank grid, so the window shows the TabPane's state
// instead, but only state published for the window's own binding. Another
// session's text must never cover the stream.
func TestTabbedWindowUnpaintedLiveShowsOwnBindingOnly(t *testing.T) {
	mk := func(title string) *session.Instance {
		inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: t.TempDir(), Program: "test"})
		require.NoError(t, err)
		return inst
	}
	alpha, beta := mk("alpha"), mk("beta")
	w := newTestTabbedWindow()
	setWindowInstance(w, alpha)
	w.SetRect(layout.Rect{W: 40, H: 12})
	fake := &fakeLiveView{content: "LIVE-GRID", unpainted: true}
	w.SetLive(fake)

	w.InvalidateContent(beta, 0, "beta text")
	view := w.String()
	assert.NotContains(t, view, "beta text", "another binding's state never covers the stream")
	assert.Contains(t, view, "LIVE-GRID")

	w.InvalidateContent(alpha, 0, "Reconnecting…")
	view = w.String()
	assert.Contains(t, view, "Reconnecting…", "an unpainted stream shows the pane's own state")
	assert.NotContains(t, view, "LIVE-GRID")

	fake.unpainted = false
	assert.Contains(t, w.String(), "LIVE-GRID", "the stream renders once it has painted")
}
