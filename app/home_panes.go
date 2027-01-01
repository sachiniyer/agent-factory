package app

import (
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/tree"
)

// selectionChanged updates the selection binding and menu based on the
// sidebar selection, and drives the open panes' capture refresh. The
// preview/terminal tmux captures are dispatched via a tea.Cmd (goroutine)
// rather than run synchronously: each call shells out to `tmux capture-pane`
// (~3–5ms locally), and on the bubbletea Update goroutine that cost
// compounded — every previewTickMsg (100ms) blocked the event loop, and the
// first paint after detach paid the full cost on top of waiting up to a full
// tick cycle for the next msg (#579, #559 sibling). The TabPane guards its
// captured state with a mutex so the goroutine can mutate it while View()
// reads it. Synchronous fields touched here (selection binding, menu state)
// stay on the event loop.
func (m *home) selectionChanged() tea.Cmd {
	cmd, _ := m.selectionChangedCmds()
	return cmd
}

// selectionChangedCmds is the body of selectionChanged, returning the batched
// cmd (preview/notice + pane refresh) and whether panesRefresh actually
// dispatched any capture work — false when called while attached, when every
// visible pane is rendered through a live termpane attachment, or when the
// per-pane throttle swallowed every pane. The bool is what the post-detach
// repaint handler (repaintAfterDetachMsg) needs to honor the watchdog-disarm
// contract its comment has always stated ("a cmd carrying only non-capture
// work"): a non-nil batch whose only real work is a non-capture notice timer —
// the all-live-panes case, where panesRefresh skipped every pane (#1089 live
// termpane skip) and dispatched nothing — must STILL end the slow-detach
// watchdog, because no panesRefreshedMsg will ever arrive to do it (#683,
// #4020). selectionChanged drops the bool; no other caller needs it.
func (m *home) selectionChangedCmds() (tea.Cmd, bool) {
	defer m.syncScrollHint()
	selectionStart := time.Now()
	detachTraceMark("selectionChanged-entry")
	sel := m.sidebar.GetSelection()
	// Advance the selection epoch when the cursor genuinely moved, so an explicit
	// pane jump's pinned intent survives its own trailing selectionChanged (the
	// cursor is unchanged) but stales the moment the user navigates (#1885).
	m.bumpSelectionEpochIfMoved(sel)

	// While attached, the workspace is hidden behind the tmux client and the
	// panes will be repainted by repaintAfterDetachMsg as soon as the user
	// detaches. Skip the refresh dispatches so they don't queue
	// capture-pane / gh pr view work behind the user's detach key (#598). The
	// synchronous mutations (binding, menu state) still run so sidebar nav
	// that happens between attach failures is consistent.
	attachedNow := m.attached.Load()

	var previewCmd tea.Cmd
	if sel.Kind == ui.SectionInstances && !sel.IsHeader {
		selected := m.sidebar.GetSelectedInstance()
		// Track the cursor's instance in the store's display selection — what
		// selection-scoped verbs (`s`, Enter-from-tree, tree-focus 1-9) act on —
		// then re-clamp the active tab index against the new instance's tab count.
		m.store.SetSelectedInstance(selected)
		m.clampSelectionTab()
		m.menu.SetInstance(selected)
		m.maybeAutoOpenInitialPane(selected)
		previewTab, previewTabSpecific := m.selectionPaneTab(sel)
		previewCmd = m.updatePanePreview(selected, previewTab, previewTabSpecific, attachedNow)
		detachTrace(selectionStart, "selectionChanged-instance-branch-built-cmds")
	} else {
		// Header row: the menu drops the instance-specific hints; the open
		// panes are untouched (they are explicit bindings, not
		// selection-driven). The startup auto-open still gets its chance —
		// launch rests the cursor on the Instances header (launch selection
		// parity, #1024 PR 2), so with only the instance-branch call above a
		// cold start with restored sessions landed on the empty workspace
		// until the first cursor move (#1099 play-test).
		m.maybeAutoOpenInitialPane(nil)
		m.cancelPanePreview(false)
		m.panePreviewSuppression = nil
		// The footer must name the verbs that work on the row the user sees as
		// selected: the cursor's own row, or — while the cursor rests on a
		// section header — the resting (archived/lost/dead) row the store's
		// display binding still marks with ▾ (#4755). Archived sessions own no
		// live tmux, so the pane preview/auto-open path above deliberately stays
		// in its nil-instance form — only the menu learns the selection. A live
		// binding is NOT adopted onto a header: the panes legitimately keep
		// showing it, and headers carry no live-row verbs.
		m.menu.SetInstance(m.sidebar.RowVerbTarget())
		if selected := m.store.GetSelectedInstance(); selected != nil && !m.store.ContainsInstance(selected) {
			// The sticky binding dangles — its instance was removed (e.g. the
			// last instance killed while attached). Drop it so the pane verbs
			// can't target a dead session.
			m.store.SetSelectedInstance(nil)
		}
	}

	// The pane-focus `s` hint follows the STORE's selection (what handleOpenPane
	// resolves), not the tree's row-scoped target above. They diverge while the
	// cursor rests on a section header: RowVerbTarget returns nil for a live
	// binding (above), but the store keeps the selection and `s` still opens it —
	// so the hint must be fed the post-branch store selection to stay honest.
	m.menu.SetOpenPaneTarget(m.store.GetSelectedInstance())

	refresh, dispatchedCapture := m.panesRefresh(attachedNow)
	return tea.Batch(previewCmd, refresh), dispatchedCapture
}

// selectionPaneTab is the tab of the cursor's instance that the workspace is
// asked to show, and whether that tab is specific. A tab row names its own tab.
// An instance row names the active tab, and counts as specific only when that
// is not the first tab, so a pane already on any tab of the instance shows it.
// selectionChanged and the launch restore (showRestoredCursorInWorkspace) both
// read the target here, so the two cannot disagree about it (#7293).
func (m *home) selectionPaneTab(sel ui.SidebarItem) (tab int, tabSpecific bool) {
	if sel.IsTab {
		return sel.TabIndex, true
	}
	tab = m.store.ActiveTab()
	return tab, tab != 0
}

// clampSelectionTab bounds the selection's active tab index against the
// selected instance's tab count — the tree-selection half of the clamping the
// per-pane windows do for their own bindings (#930 PR 4 class).
func (m *home) clampSelectionTab() {
	n := len(tree.TabLabels(m.store.GetSelectedInstance()))
	if cur := m.store.ActiveTab(); cur >= n && n > 0 {
		m.store.SetActiveTab(n - 1)
	} else if cur < 0 {
		m.store.SetActiveTab(0)
	}
}

// maybeAutoOpenInitialPane opens the first selected instance's tab as the
// first pane, once per TUI run, so launch doesn't land on an empty workspace
// (#1088). Focus is NOT moved — the user is on the tree at startup. Once the
// latch is set the workspace is entirely verb-driven: hiding every pane
// leaves it empty until `s` opens one.
//
// A nil selected falls back to the root session, or the first sidebar instance
// when there is no root (firstAutoOpenCandidate): launch never auto-selects a
// row (the cursor rests on the Instances header — #1024 PR 2), so a cold start
// with restored sessions has no selection to auto-open from. The fallback opens
// the pane without touching the selection, and because selectionChanged
// re-enters on every preview tick, it also re-fires once a restored instance
// leaves a transient status (#1099 play-test).
//
// paneLostToPrune (#8981) re-opens it for the cursor's own row after
// pruneDeadPanes emptied the workspace: those panes were not hidden, so the
// workspace is not the user's choice of empty. No fallback row there — only a
// selected session gets the pane.
func (m *home) maybeAutoOpenInitialPane(selected *session.Instance) {
	if m.store.NumOpenPanes() > 0 {
		return
	}
	if m.initialPaneOpened && (!m.paneLostToPrune || selected == nil) {
		return
	}
	if selected == nil {
		selected = firstAutoOpenCandidate(m.store.GetInstances())
		if selected == nil {
			return
		}
	}
	// A row pruneDeadPanes would close (an archived one) gets no pane: it would
	// only be pruned again on the same refresh.
	if selected.HasInFlightOp() || !m.paneCanRender(selected) {
		return
	}
	m.initialPaneOpened = true
	m.openPaneWindow(selected, m.store.ActiveTab())
	m.relayout()
}

// paneCaptureMinInterval floors each open pane's capture cadence. At the
// previewTick period (100ms) it admits one capture per pane per tick — the
// one-capture-per-pane budget of RFC §5.2 — and swallows the extra
// selectionChanged calls rapid tree navigation fires between ticks. If
// tmux-server contention ever resurfaces (#598 class), raising this ONE
// constant (e.g. to 250ms) degrades every pane's refresh without touching
// the tick.
const paneCaptureMinInterval = 100 * time.Millisecond

// panesRefresh keeps the open-pane list coherent and returns the visible
// panes' throttled capture cmds (nil when there is nothing to do) and whether
// it actually dispatched any capture work — false when called while attached,
// when every visible pane is rendered through a live termpane attachment
// (#1089's HasLive skip), or when the per-pane throttle swallowed every
// pane. A false return with visible, open panes means no panesRefreshedMsg
// will ever arrive: the post-detach watchdog disarm relies on this, because
// panesRefreshedMsg is the only other thing that ends the armed watchdog
// (#683 class, #4020). Runs on the event loop (#1088, generalizing the PR-5
// paneBRefresh).
func (m *home) panesRefresh(attachedNow bool) (tea.Cmd, bool) {
	// Prune panes whose instance left the projection (killed here, or
	// removed by an external kill the snapshot reconcile mirrored) rather
	// than keep rendering a dead session's last capture.
	if m.pruneDeadPanes() {
		m.relayout()
	}
	// All panes pause while attached (#598): no capture work may queue
	// behind the user's detach key. Auto-hidden panes don't capture either —
	// they are invisible.
	if attachedNow {
		return nil, false
	}
	var cmds []tea.Cmd
	for _, p := range m.visiblePanes {
		w := m.paneWindows[p.ID()]
		if w == nil {
			continue
		}
		// The pane's tab index can dangle when its instance's tab set shrank
		// (e.g. another view closed the tab this pane was showing).
		w.ClampActiveTab()
		// A pane rendering through a live termpane attachment doesn't poll
		// capture-pane (#1089): the attach client already streams the same
		// content, tmux-flow-limited. Capture resumes the tick after the
		// attachment closes.
		//
		// EXCEPT when it just entered scroll mode (#1704): scroll mode stops
		// rendering the live terminal and shows the capture viewport instead
		// (String()'s liveShowing gate is false while IsScrolling), so the
		// one-shot off-loop scrollback fill MUST run even for a live pane —
		// otherwise the viewport stays empty and the pane renders blank until
		// scroll mode is left. NeedsScrollFill is true only until that single
		// fill lands (the controller transitions loading→ready), so a live pane
		// resumes skipping capture for every subsequent scroll keystroke.
		needsFill := w.NeedsScrollFill()
		// A live pane that has not painted yet renders its capture instead
		// (#8938), so it gets one capture after its attachment binds:
		// bindLiveTermPaneFor clears lastPaneCapture, and the capture sets it.
		if w.HasLive() && !needsFill && (w.LivePainted() || !m.lastPaneCapture[p.ID()].IsZero()) {
			continue
		}
		// A pane that just entered scroll mode has an empty scroll viewport
		// waiting for its off-loop scrollback capture (#1637): bypass the throttle
		// so the fill lands on this refresh instead of up to a tick later, which
		// would flash a blank viewport. Scroll-mode entry no longer captures on the
		// event loop, so this off-loop fill is the only place that populates it.
		if !needsFill && time.Since(m.lastPaneCapture[p.ID()]) < paneCaptureMinInterval {
			continue
		}
		m.lastPaneCapture[p.ID()] = time.Now()
		// Claim the fill before dispatching so the next refresh in the
		// dispatch→land window sees NeedsScrollFill go false and does not fire a
		// redundant capture (#1709). NeedsScrollFill re-arms if this capture fails
		// to publish (view changed mid-flight), so a genuinely-owed fill still runs.
		if needsFill {
			w.BeginScrollFill()
		}
		binding, seq := m.renderBindingForPane(p)
		cmds = append(cmds, refreshPaneBindingCmd(w, binding.instance, binding.tab, seq))
	}
	return tea.Batch(cmds...), len(cmds) > 0
}

// focusedContentPane resolves which content pane scroll/attach keys act on:
// the focused pane when the focus ring points at one; with the tree or
// automations focused, the pane showing the selection's (instance, active
// tab) if that tab is open and visible. Returns (nil, nil) when no pane
// applies — the workspace may be empty (#1088).
func (m *home) focusedContentPane() (*ui.TabbedWindow, *session.Instance) {
	if p := m.focusedOpenPane(); p != nil {
		return m.paneWindows[p.ID()], p.Instance()
	}
	selected := m.store.GetSelectedInstance()
	if selected == nil {
		return nil, nil
	}
	if p := m.store.FindOpenPane(selected, m.store.ActiveTab()); p != nil {
		for _, vis := range m.visiblePanes {
			if vis == p {
				return m.paneWindows[p.ID()], p.Instance()
			}
		}
	}
	return nil, nil
}

// panesRefreshedMsg signals that the off-loop tab capture finished. The msg
// itself carries no payload — bubbletea calls View() after every Update return
// regardless of the msg type, and TabPane already published the captured
// content into its own mutex-guarded state inside the goroutine. Sending the
// msg back is what actually wakes the event loop so View() runs against the
// fresh content.
type panesRefreshedMsg struct{}

func refreshPaneBindingCmd(tw *ui.TabbedWindow, selected *session.Instance, activeTab int, seq uint64) tea.Cmd {
	return func() tea.Msg {
		cmdStart := time.Now()
		detachTraceMark("refreshPanesCmd-goroutine-entry")
		if err := tw.UpdateContentAt(selected, activeTab, seq); err != nil && !paneRefreshTearingDown(selected, err) {
			log.WarningLog.Printf("UpdateContent failed: %v", err)
		}
		detachTrace(cmdStart, "refreshPanesCmd-goroutine-exit")
		return panesRefreshedMsg{}
	}
}

// paneRefreshTearingDown reports the expected race where a capture dispatched
// before a session delete reaches the daemon after teardown has started.
func paneRefreshTearingDown(selected *session.Instance, err error) bool {
	return selected != nil && selected.IsTearingDown() && err.Error() == fmt.Sprintf("session %q is being deleted", selected.Title)
}

// repaintAfterDetachMsg is dispatched by the attach goroutine immediately
// after `<-ch` unblocks. Without it the first post-detach paint waits up
// to ~100ms for the next previewTickMsg (the goroutine sets stateDefault
// but bubbletea has no event queued, so View() does not re-run). The
// handler hands the actual refresh off to a tea.Cmd so the tmux
// capture-pane calls don't block the event loop (#579).
type repaintAfterDetachMsg struct{}

type keyupMsg struct {
	name keys.KeyName
}

func (m *home) keydownCallback(name keys.KeyName) tea.Cmd {
	m.menu.Keydown(name)
	return func() tea.Msg {
		select {
		case <-m.ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
		return keyupMsg{name: name}
	}
}
