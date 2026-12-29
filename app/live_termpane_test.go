package app

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/terminal"
)

// fakeLiveTerm drives the per-pane live-attachment state machine (#1592 Phase 2
// PR6) and the interactive-mode key/mouse forwarding without dialing real WS
// streams. It has no death signal: the real attachment self-heals via
// reconnect+replay, so the app never observes a "client died" event.
type fakeLiveTerm struct {
	closed bool
	// keys records every message forwarded through SendKey, as
	// tea.KeyMsg.String() values.
	keys []string
	// mice records every event forwarded through SendMouse with its grid-local
	// coordinates (#1024 R4 interactive forwarding).
	mice []forwardedMouse
	// sizeOwner records the ownership flag SetSizeOwner last drove — the #4480
	// invariant is that exactly the focused interactive attachment is true.
	sizeOwner bool
	// unpainted models a stream whose first repaint has not landed (#8938).
	unpainted  bool
	modes      terminal.Modes
	modesKnown bool
}

// forwardedMouse is one SendMouse call as the fake recorded it.
type forwardedMouse struct {
	msg  tea.MouseMsg
	x, y int
}

func newFakeLiveTerm() *fakeLiveTerm { return &fakeLiveTerm{modesKnown: true} }

// Render stands in for the streamed grid, echoing whatever has been SendKey'd
// into it. The echo lets a test assert the pane RENDERS what the user typed —
// not merely that some attachment exists — which is what separates a working
// pane from the "input accepted, display stale" symptom (a live attachment that
// takes keystrokes while the window renders something else). With no keys sent
// it is exactly the old constant, so snapshot expectations are unaffected.
func (f *fakeLiveTerm) Render(width, height int, showCursor bool) string {
	return "FAKE-LIVE-GRID" + strings.Join(f.keys, "")
}
func (f *fakeLiveTerm) Resize(width, height int) {}
func (f *fakeLiveTerm) Painted() bool            { return !f.unpainted }
func (f *fakeLiveTerm) Close() error             { f.closed = true; return nil }
func (f *fakeLiveTerm) SendKey(msg tea.KeyMsg) bool {
	f.keys = append(f.keys, msg.String())
	return true
}

func (f *fakeLiveTerm) SendMouse(msg tea.MouseMsg, x, y int) bool {
	f.mice = append(f.mice, forwardedMouse{msg: msg, x: x, y: y})
	return true
}

func (f *fakeLiveTerm) TerminalModes() (terminal.Modes, bool) {
	return f.modes, f.modesKnown
}

func (f *fakeLiveTerm) SetSizeOwner(on bool) { f.sizeOwner = on }

// stubLiveTermFactory points the attachment seam at fake attachments and returns
// the created fakes + the session addresses they were created for.
func stubLiveTermFactory(t *testing.T) (created *[]*fakeLiveTerm, addrs *[]apiclient.StreamSession) {
	t.Helper()
	var fakes []*fakeLiveTerm
	var dialed []apiclient.StreamSession
	orig := newLiveTermPaneFn
	newLiveTermPaneFn = func(s apiclient.StreamSession, tabID string, tab, width, height int) liveTermAttachment {
		f := newFakeLiveTerm()
		fakes = append(fakes, f)
		dialed = append(dialed, s)
		return f
	}
	t.Cleanup(func() { newLiveTermPaneFn = orig })
	return &fakes, &dialed
}

// focusedFake returns the fakeLiveTerm bound to the focused pane, or nil. It is
// the per-pane replacement for the old single h.liveTerm cast.
func focusedFake(h *home) *fakeLiveTerm {
	lt, _ := h.focusedLiveTerm()
	f, _ := lt.(*fakeLiveTerm)
	return f
}

// liveTestHome is a home with one started (mock tmux) instance opened as the
// focused pane at a real layout size — the eligible-bind baseline.
func liveTestHome(t *testing.T) (*home, *session.Instance) {
	t.Helper()
	h := newTestHome(t)
	inst := startedLocalInstance(t, "live")
	selectInstance(h, inst)
	resizeHome(h, 120, 40)
	openTestPane(t, h, inst, 0)
	return h, inst
}

func TestSyncLiveTermPaneBindsFocusedPane(t *testing.T) {
	h, inst := liveTestHome(t)
	fakes, addrs := stubLiveTermFactory(t)

	h.syncLiveTermPane()

	require.Len(t, *fakes, 1, "the visible eligible pane must bind a live attachment")
	assert.Equal(t, apiclient.StreamSession{ID: inst.ID}, (*addrs)[0],
		"attachment targets the pane's session by stable id, id-only")
	p := h.focusedOpenPane()
	require.NotNil(t, p)
	require.NotNil(t, h.liveTerms[p.ID()])
	assert.True(t, h.paneWindows[p.ID()].HasLive(), "the window renders through the attachment")

	// Steady state: same binding, no rebind churn.
	h.syncLiveTermPane()
	assert.Len(t, *fakes, 1)

	// A live pane's capture polling is skipped: panesRefresh must not dispatch a
	// daemon-Preview fetch for it.
	h.lastPaneCapture = map[int]time.Time{}
	_, _ = h.panesRefresh(false)
	assert.NotContains(t, h.lastPaneCapture, p.ID(), "live pane must not capture-poll")
}

// TestLivePaneScrollFillCapturesDespiteLiveSkip is the #1704 regression. When a
// live pane enters scroll mode (Ctrl+U) it stops rendering the streamed live
// grid and shows the capture viewport instead — which is EMPTY until the
// off-loop scrollback fill runs. panesRefresh normally skips capture for a live
// pane, but that skip must NOT apply while a scroll fill is pending, or the
// viewport stays blank forever and Ctrl+D can never restore it. Before the fix
// `if w.HasLive() { continue }` swallowed the fill; now it is gated on
// !NeedsScrollFill so the one-shot fill lands.
func TestLivePaneScrollFillCapturesDespiteLiveSkip(t *testing.T) {
	h, _ := liveTestHome(t)
	_, _ = stubLiveTermFactory(t)
	h.syncLiveTermPane()

	p := h.focusedOpenPane()
	require.NotNil(t, p)
	w := h.paneWindows[p.ID()]
	require.True(t, w.HasLive(), "pane renders through the live attachment")

	// Ctrl+U enters scroll mode: the live render is replaced by the capture
	// viewport, empty with a pending fill.
	w.ScrollUp()
	require.True(t, w.NeedsScrollFill(), "scroll entry leaves a pending scrollback fill")

	// The pending fill MUST get a capture dispatched even though the pane is live
	// — otherwise the viewport renders blank until scroll mode is left (#1704).
	h.lastPaneCapture = map[int]time.Time{}
	_, _ = h.panesRefresh(false)
	assert.Contains(t, h.lastPaneCapture, p.ID(),
		"a live pane with a pending scroll fill must capture the scrollback (#1704)")
}

func TestSyncLiveTermPaneSurvivesFocusOnTree(t *testing.T) {
	h, _ := liveTestHome(t)
	fakes, _ := stubLiveTermFactory(t)
	h.syncLiveTermPane()
	require.Len(t, *fakes, 1)

	// Focus moving to the tree must NOT churn the attachment: every VISIBLE pane
	// stays bound regardless of where the focus ring points.
	h.focusRegion("tree")
	h.syncLiveTermPane()
	assert.Len(t, *fakes, 1)
	assert.False(t, (*fakes)[0].closed)
}

func TestHidePaneClosesLiveAttachment(t *testing.T) {
	h, _ := liveTestHome(t)
	fakes, _ := stubLiveTermFactory(t)
	h.syncLiveTermPane()
	require.Len(t, *fakes, 1)

	_, _ = h.handleHidePane()

	assert.True(t, (*fakes)[0].closed, "hiding the pane must close its attachment")
	assert.Empty(t, h.liveTerms)
}

func TestSyncLiveTermPaneSkipsIneligiblePanes(t *testing.T) {
	h := newTestHome(t)
	inst := addTreeInstance(t, h, "unstarted") // never started: not eligible
	h.sidebar.SetSelectedInstance(0)
	h.store.SetSelectedInstance(inst)
	resizeHome(h, 120, 40)
	openTestPane(t, h, inst, 0)
	fakes, _ := stubLiveTermFactory(t)

	h.syncLiveTermPane()

	assert.Empty(t, *fakes, "an unstarted instance must not bind")
	assert.Empty(t, h.liveTerms)
}

func TestSyncLiveTermPaneClosesWhileAttached(t *testing.T) {
	h, _ := liveTestHome(t)
	fakes, _ := stubLiveTermFactory(t)
	h.syncLiveTermPane()
	require.Len(t, *fakes, 1)

	h.attached.Store(true)
	h.syncLiveTermPane()

	assert.True(t, (*fakes)[0].closed, "a full-screen attach must close every live attachment (#598 class)")
	assert.Empty(t, h.liveTerms)

	// And nothing rebinds while attached.
	h.syncLiveTermPane()
	assert.Len(t, *fakes, 1)
}

// TestSyncLiveTermPaneClosesWhileAttachTransitioning is the #1661 regression: the
// window between the attach dispatch (which closes the panes) and the attach
// actually starting. When the one-time attach help is already seen, showHelpScreen
// closes the panes and dispatches the attach through a 20ms tea.Tick, during which
// attached is still false and m.state is still stateDefault. A reconcile in that
// window must NOT rebuild an attachment — one rebuilt here would live through the
// full-screen attach, be reflowed to garbage by the attach client's resize, and be
// kept (stale/blank) after detach because its stream never dropped.
func TestSyncLiveTermPaneClosesWhileAttachTransitioning(t *testing.T) {
	h, _ := liveTestHome(t)
	fakes, _ := stubLiveTermFactory(t)
	h.syncLiveTermPane()
	require.Len(t, *fakes, 1)

	// The attach is dispatched but not yet started: attached is false, state is
	// still default — only attachTransitioning marks the in-flight attach.
	h.attachTransitioning = true
	require.False(t, h.attached.Load())
	require.Equal(t, stateDefault, h.state)

	h.syncLiveTermPane()
	assert.True(t, (*fakes)[0].closed, "the pending attach must release every live attachment")
	assert.Empty(t, h.liveTerms)

	// And nothing rebinds during the transition — otherwise a pane created here
	// survives into the attach and renders stale after detach (#1661).
	h.syncLiveTermPane()
	assert.Len(t, *fakes, 1, "no attachment may be rebuilt while the attach is in flight")

	// Once the attach fully unwinds (detach clears both flags), a fresh attachment
	// is rebuilt — with a clean emulator, not the corrupted one.
	h.attachTransitioning = false
	h.syncLiveTermPane()
	require.Len(t, *fakes, 2, "detach must rebuild a fresh attachment")
	assert.False(t, (*fakes)[1].closed)
}

func TestAttachHelpScreenClosesLiveAttachment(t *testing.T) {
	h, _ := liveTestHome(t)
	fakes, _ := stubLiveTermFactory(t)
	h.syncLiveTermPane()
	require.Len(t, *fakes, 1)

	// The full-screen attach dispatch path (all four call sites funnel through
	// showHelpScreen with helpTypeInstanceAttach) must release the attachments
	// before the attach starts — even when the help overlay defers it.
	_, _ = h.showHelpScreen(helpTypeInstanceAttach{}, nil)

	assert.True(t, (*fakes)[0].closed)
	assert.Empty(t, h.liveTerms)
}

func TestQuitClosesLiveAttachment(t *testing.T) {
	h, _ := liveTestHome(t)
	fakes, _ := stubLiveTermFactory(t)
	h.syncLiveTermPane()
	require.Len(t, *fakes, 1)

	_, _ = h.handleQuit()

	assert.True(t, (*fakes)[0].closed, "quit must not orphan a stream goroutine")
	assert.Empty(t, h.liveTerms)
}

// TestLiveBindKeyIncludesTabID is the regression test for the id-adoption rebind
// (#1779). A legacy or older-daemon projection can open before its stable ID is
// known, so that pane connects positionally (?tab=). When the next snapshot
// adopts the real id, nothing else about the pane changes — same pane id,
// same ordinal, same tmux name — so a bind key built only from those would be
// unchanged and the pane would keep its ORDINAL connection for life. It could then
// send keystrokes to a DIFFERENT tab once another client closes a lower one. The id
// must therefore be part of the key, so adoption itself forces the rebind that
// reconnects with ?tab_id=.
func TestLiveBindKeyIncludesTabID(t *testing.T) {
	h, inst := liveTestHome(t)
	p := openTestPane(t, h, inst, 1)

	// Model an older-daemon projection before ID backfill: bound positionally.
	inst.Tabs[1].ID = ""
	keyBefore, _, tabIDBefore, _, ok := h.liveBindCandidate(p)
	require.True(t, ok)
	assert.Empty(t, tabIDBefore, "a tab with no adopted id streams by ordinal")

	// The snapshot adopts the daemon-minted id. NOTHING else about the pane changed.
	inst.Tabs[1].ID = "adopted-stable-id"
	keyAfter, _, tabIDAfter, _, ok := h.liveBindCandidate(p)
	require.True(t, ok)
	assert.Equal(t, "adopted-stable-id", tabIDAfter)

	assert.NotEqual(t, keyBefore, keyAfter,
		"adopting a tab's stable id must change the bind key, or the pane keeps its stale ordinal-addressed connection")
}

// TestLiveBindKeyChangesWhenTabIdentitySwapsAtSameOrdinal: the same guarantee for
// the close+recreate case. A different tab arriving at the SAME ordinal (another
// client closed this one and made a new one) shares the pane id, the ordinal, and
// even the tmux name — only the stable id differs. The key must still change, or
// the pane stays attached to the tab that no longer exists.
func TestLiveBindKeyChangesWhenTabIdentitySwapsAtSameOrdinal(t *testing.T) {
	h, inst := liveTestHome(t)
	p := openTestPane(t, h, inst, 1)

	inst.Tabs[1].ID = "tab-a"
	keyA, _, _, _, ok := h.liveBindCandidate(p)
	require.True(t, ok)

	// Tab a was closed and replaced at the same ordinal by a different tab.
	inst.Tabs[1].ID = "tab-b"
	keyB, _, _, _, ok := h.liveBindCandidate(p)
	require.True(t, ok)

	assert.NotEqual(t, keyA, keyB,
		"a different tab identity at the same ordinal must force a rebind")
}

// TestInteractiveOwnsFocusedPaneSize pins the #4480 ownership invariant:
// exactly the focused INTERACTIVE attachment may write RESIZE frames — every
// other attachment is a pure viewer whose layout changes are render-only. Enter
// promotes the focused pane's attachment; exit demotes without pushing the
// viewer box back onto the session.
func TestInteractiveOwnsFocusedPaneSize(t *testing.T) {
	h, inst := liveTestHome(t)
	p0 := h.focusedOpenPane()
	require.NotNil(t, p0)
	p1 := openTestPane(t, h, inst, 1) // second pane; becomes focused

	fakes, _ := stubLiveTermFactory(t)
	h.syncLiveTermPane()
	require.Len(t, *fakes, 2, "both visible panes must bind")
	for _, f := range *fakes {
		assert.False(t, f.sizeOwner, "no attachment owns the size before interactive")
	}

	// Enter interactive on the focused pane (p1): it owns, the other viewer does not.
	h.setInteractive(true)
	focused := h.focusedOpenPane()
	require.NotNil(t, focused)
	require.Equal(t, p1.ID(), focused.ID())
	focusedAttachment := h.liveTerms[focused.ID()].(*fakeLiveTerm)
	var other *fakeLiveTerm
	for _, f := range *fakes {
		if f != focusedAttachment {
			other = f
		}
	}
	require.NotNil(t, other)
	assert.True(t, focusedAttachment.sizeOwner, "the focused interactive attachment owns the size")
	assert.False(t, other.sizeOwner, "a non-focused attachment stays a viewer")

	// Leaving interactive demotes without a size write — local-only.
	h.setInteractive(false)
	assert.False(t, focusedAttachment.sizeOwner, "leaving interactive must drop ownership")
	assert.False(t, other.sizeOwner)
}

// TestInteractiveRebindKeepsOwnership covers the drift path reconcileSizeOwners
// exists for: a pane rebound mid-interaction (bind-key change swaps the
// attachment object) must have its NEW attachment promoted on the next sync —
// a fresh subscription starts as a viewer.
func TestInteractiveRebindKeepsOwnership(t *testing.T) {
	h, inst := liveTestHome(t)
	fakes, _ := stubLiveTermFactory(t)
	h.syncLiveTermPane()
	require.Len(t, *fakes, 1)
	p := h.focusedOpenPane()
	require.NotNil(t, p)

	h.setInteractive(true)
	assert.True(t, (*fakes)[0].sizeOwner)

	// Force a rebind while interactive: the tab adopts its stable id (#1779),
	// which changes the bind key and swaps the attachment object.
	inst.Tabs[0].ID = "adopted-id"
	h.syncLiveTermPane()

	require.Len(t, *fakes, 2, "the rebind must swap in a fresh attachment")
	assert.True(t, (*fakes)[0].closed)
	assert.True(t, (*fakes)[1].sizeOwner,
		"the replacement attachment must be promoted — interactive mode outlives the rebind")
}
