package ui

import (
	"strings"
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

// TestTabbedWindowRebindNeverDrawsTheOldTabsText is the #8939 review case for
// #8938: a pane on tab A at index 1 shows A through a painted stream. Another
// client closes the lower tab, so index 1 is now tab B, and the pane rebinds to
// a new stream that has not painted. A's text must never stand in for it, under
// B's header; only what is published after the bind may.
func TestTabbedWindowRebindNeverDrawsTheOldTabsText(t *testing.T) {
	inst, err := session.NewInstance(session.InstanceOptions{Title: "alpha", Path: t.TempDir(), Program: "test"})
	require.NoError(t, err)
	inst.AddTabWithIDForTest("t-lower", "lower", session.TabKindShell)
	inst.AddTabWithIDForTest("t-a", "tab-a", session.TabKindShell)
	inst.AddTabWithIDForTest("t-b", "tab-b", session.TabKindShell)
	w := newTestTabbedWindow()
	setWindowInstance(w, inst)
	w.setActiveTab(1)
	// Wide and tall enough that a fallback draws the full logo.
	w.SetRect(layout.Rect{W: 100, H: 24})
	w.SetLive(&fakeLiveView{content: "STREAM-A"})
	w.InvalidateContent(inst, 1, "TEXT-OF-TAB-A")
	require.Contains(t, w.String(), "STREAM-A", "premise: the painted stream renders")

	inst.Tabs = inst.Tabs[1:] // closed elsewhere: index 1 is now tab B
	fresh := &fakeLiveView{content: "STREAM-B", unpainted: true}
	w.SetLive(fresh)
	view := w.String()
	assert.NotContains(t, view, "TEXT-OF-TAB-A", "the old tab's text never stands in for the new stream")
	assert.NotContains(t, view, "STREAM-B", "an unpainted stream is a blank grid; it is not drawn")
	assert.NotContains(t, view, "█", "a bind never flashes the logo (#8939 review): the body is empty")
	lines := strings.Split(view, "\n")
	for _, line := range lines[2 : len(lines)-1] {
		assert.Empty(t, strings.Trim(line, "│ "), "the body under the header is empty")
	}
	assert.Contains(t, view, "connecting…", "the header says the body is not the live stream yet")

	w.InvalidateContent(inst, 1, "TEXT-OF-TAB-B")
	view = w.String()
	assert.Contains(t, view, "TEXT-OF-TAB-B", "text published after the bind stands in")
	assert.Contains(t, view, "█", "premise: at this size a fallback does draw the logo")

	fresh.unpainted = false
	view = w.String()
	assert.Contains(t, view, "STREAM-B", "the stream renders once it has painted")
	assert.NotContains(t, view, "connecting…")
}
