package app

import (
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/store"
	"github.com/sachiniyer/agent-factory/ui/tree"
)

type paneBinding struct {
	instance *session.Instance
	tab      int
}

type panePreviewTxn struct {
	ownerPaneID int
	original    paneBinding
	target      paneBinding
	seq         uint64
}

type panePreviewSuppression struct {
	original paneBindingIdentity
	target   paneBindingIdentity
	// tickOnly marks a suppression recorded by a focus move (Tab / Shift-Tab /
	// LEFT / RIGHT) that dismisses a live preview and lands focus on a
	// DIFFERENT pane. The idle preview tick (inPreviewTick) respects it so the
	// dismissed preview is not re-created on the destination pane within one
	// 100ms tick; a user-driven selectionChanged ignores it so re-selecting the
	// same target still creates a fresh preview (the browsing behavior).
	// hidePane and the Esc / split-commit paths leave this false: their
	// suppressions must hold across user-driven selectionChanged too.
	tickOnly bool
}

// paneBindingIdentity is the durable comparison key for a dismissed preview.
// The binding itself still carries the current ordinal needed to render, but a
// suppression survives an out-of-band reorder by keying non-agent tabs on their
// stable ID. Agent and legacy/id-less tabs use the same name fallback as pane
// reconciliation; the slot remains only for an invalid/incomplete binding.
type paneBindingIdentity struct {
	instance *session.Instance
	tabID    string
	tabName  string
	tab      int
}

// Two capture cadences give a retarget suppressed by the per-pane throttle one
// full tick to dispatch and the measured 4–6ms local capture time to land. A
// slower or wedged capture then degrades from the stale frame to an honest
// loading state instead of leaving the previous session mislabeled forever.
const panePreviewStaleGrace = 2 * paneCaptureMinInterval

type panePreviewStaleExpiredMsg struct {
	ownerPaneID    int
	target         paneBinding
	seq            uint64
	renderRevision uint64
}

func samePaneBinding(a, b paneBinding) bool {
	return a.instance == b.instance && a.tab == b.tab
}

// bindingShowsTarget reports whether a pane bound to binding already shows the
// cursor's target, so no preview is needed: the exact tab when the target is
// tab-specific, otherwise any tab of the same instance (selectionPaneTab).
func bindingShowsTarget(binding, target paneBinding, tabSpecific bool) bool {
	if tabSpecific {
		return samePaneBinding(binding, target)
	}
	return binding.instance == target.instance
}

func paneBindingIdentityOf(binding paneBinding) paneBindingIdentity {
	identity := paneBindingIdentity{instance: binding.instance, tab: binding.tab}
	if binding.instance == nil {
		return identity
	}
	tabs := binding.instance.GetTabs()
	if binding.tab < 0 || binding.tab >= len(tabs) {
		return identity
	}
	tab := tabs[binding.tab]
	if tab.Kind != session.TabKindAgent {
		identity.tabID = tab.ID
	}
	// Keep the name even when an ID is present. A legacy tab or a tab created
	// through an older daemon can be locally ID-less until snapshot backfill; a
	// suppression captured across that transition needs the name as its bridge.
	identity.tabName = tab.Name
	return identity
}

// suppressionIdentityMatches compares the identity captured when a preview was
// dismissed with its current binding. The direction matters: an ID-less saved
// identity may match a later ID-bearing snapshot by name (daemon backfill), but
// a saved stable ID must never fall back to name when a different, newly
// legacy/older-daemon tab is still locally ID-less.
func suppressionIdentityMatches(saved, current paneBindingIdentity) bool {
	if saved.instance != current.instance {
		return false
	}
	if saved.tabID != "" {
		return current.tabID != "" && saved.tabID == current.tabID
	}
	if saved.tabName != "" || current.tabName != "" {
		return saved.tabName != "" && saved.tabName == current.tabName
	}
	return saved.tab == current.tab
}

// updatePanePreview returns a tea.Cmd the caller MUST dispatch: the
// already-open-tab branch focuses that pane via focusOpenPane, whose relayout
// can auto-hide another pane and hand back the notice's auto-clear timer (#1685).
func (m *home) updatePanePreview(selected *session.Instance, targetTab int, tabSpecific bool, attachedNow bool) tea.Cmd {
	defer m.syncSplitPaneHint()

	if attachedNow || m.interactive || selected == nil {
		m.cancelPanePreview(false)
		return nil
	}
	owner := m.previewOwnerPane()
	if owner == nil {
		m.cancelPanePreview(false)
		return nil
	}
	if m.panePreviewTxn != nil && m.panePreviewTxn.ownerPaneID != owner.ID() {
		m.cancelPanePreview(false)
	}
	w := m.paneWindows[owner.ID()]
	if w == nil {
		m.cancelPanePreview(false)
		return nil
	}
	original := paneBinding{instance: owner.Instance(), tab: owner.Tab()}
	if m.panePreviewTxn != nil && m.panePreviewTxn.ownerPaneID == owner.ID() {
		original = m.panePreviewTxn.original
	}
	target := paneBinding{instance: selected, tab: targetTab}
	// The preview target must match the selected/action tab. An instance row
	// whose active tab is Terminal still names the full (instance, tab)
	// target, so preview and commit cannot diverge (#1415, #1289 class).
	if bindingShowsTarget(original, target, tabSpecific) {
		m.cancelPanePreview(false)
		return nil
	}
	// An explicit 1-9 jump pins the owner pane's committed tab as intent for the
	// current selection epoch: a tree-cursor preview that would move THIS pane
	// onto a different tab is held off until the user navigates (#1885). Mirrors
	// the web #1862 layoutGeneration guard — the jump is a commit, not a peek, so
	// the trailing selectionChanged and any background tick keep rendering the
	// committed tab instead of repainting to the tree cursor's tab. The block
	// above already handled the agree case, so reaching here means the preview
	// genuinely diverges from the committed binding.
	committed := paneBinding{instance: owner.Instance(), tab: owner.Tab()}
	if m.paneJumpIntentPinned(owner.ID()) && !samePaneBinding(committed, target) {
		m.cancelPanePreview(false)
		return nil
	}
	if existing := m.store.FindOpenPane(target.instance, target.tab); existing != nil && existing != owner {
		m.cancelPanePreview(false)
		// Landing on an already-open tab focuses its pane — the open-or-focus
		// contract (#1493). But NEVER from a background refresh (the idle 100ms
		// preview tick, #1558; or a snapshot poll, #1603): doing so would keep
		// yanking focus back onto the selected instance's pane after the user
		// Tabbed to another pane, so the focus ring could never traverse the other
		// panes or rest on the tree. From a background refresh the tab being open
		// elsewhere just means "no preview to show" — leave focus put.
		if !m.inPreviewTick {
			m.focusOpenPane(existing)
			// focusOpenPane's relayout can auto-hide a pane; consume the pending
			// status HERE so its 3s clear timer starts. This is the mouse/preview
			// path (selectionChanged → updatePanePreview), which — unlike
			// openOrFocusPane — has no trailing consume to fall back on (#1685).
			return m.consumePaneAutoHideStatus()
		}
		return nil
	}
	if m.isPanePreviewSuppressed(original, target) {
		m.cancelPanePreview(false)
		return nil
	}
	if m.liveTerms[owner.ID()] != nil {
		m.closeLiveTermPaneFor(owner.ID())
		m.enforceInteractiveInvariant()
	}

	borrowed := m.panePreviewTxn == nil
	previousSeq := w.ContentSeq()
	seq := w.SetPreview(target.instance, target.tab, paneBindingLabel(original))
	m.panePreviewTxn = &panePreviewTxn{
		ownerPaneID: owner.ID(),
		original:    original,
		target:      target,
		seq:         seq,
	}
	// Keep the last completed capture on screen while the existing off-loop
	// refresh pipeline fetches this target. Clearing it to "Loading preview…"
	// made every selection visibly wait on the daemon RPC; resetting the capture
	// timestamp also defeated panesRefresh's 100ms rapid-navigation throttle and
	// dispatched one RPC per arrow key. The render generation above still drops a
	// late capture for an older target, so stale-first painting cannot overwrite a
	// newer selection. If no completed state lands within the grace window, the
	// timer replaces this stale frame with an honest loading state. Repeated
	// refresh ticks for the same target do not restart the timer.
	//
	// A preview that newly borrows one of several committed panes names the
	// pane it covers, as the auto-hide notice does for a pane the layout drops
	// (#8595). A lone pane is the ordinary browsing case and says nothing.
	var notice tea.Cmd
	if borrowed {
		m.setPaneAutoHideStatus(owner, m.store.NumOpenPanes(), "behind a preview; esc returns it")
		notice = m.consumePaneAutoHideStatus()
	}
	if seq == previousSeq {
		return notice
	}
	renderRevision := w.RenderRevision()
	return tea.Batch(notice, tea.Tick(panePreviewStaleGrace, func(time.Time) tea.Msg {
		return panePreviewStaleExpiredMsg{
			ownerPaneID:    owner.ID(),
			target:         target,
			seq:            seq,
			renderRevision: renderRevision,
		}
	}))
}

func (m *home) expireStalePanePreview(msg panePreviewStaleExpiredMsg) {
	txn := m.panePreviewTxn
	if txn == nil || txn.ownerPaneID != msg.ownerPaneID || txn.seq != msg.seq ||
		!samePaneBinding(txn.target, msg.target) {
		return
	}
	w := m.paneWindows[msg.ownerPaneID]
	if w == nil {
		return
	}
	w.InvalidateContentIfUnchanged(
		msg.target.instance,
		msg.target.tab,
		msg.seq,
		msg.renderRevision,
		"Loading preview…",
	)
}

// effectivePaneBinding resolves what a pane is ACTUALLY SHOWING — the single
// source of truth for "which (instance, tab) is this pane displaying". A pane
// that owns a transient preview renders the preview's TARGET, while
// p.Instance()/p.Tab() keep reporting the committed binding underneath it. Any
// verb that acts on "the thing on screen" must read this, never the raw binding.
//
// Those two being separate sources of truth is the same wrong-target class this
// PR exists to close, one layer down: `w` read the committed tab and destroyed a
// tab the user could not see. The gesture is ordinary — a pane-header click
// focuses a previewing pane without committing or cancelling the preview (Tab
// dismisses it, enterPane commits it; the header click does neither, the
// keyboard-works/mouse-doesn't signature of #1819).
//
// Note the instance can differ too, not just the tab: a preview target is the
// TREE's selection, so a previewing pane can be showing another session
// entirely — which is why this returns a full binding rather than an index.
func (m *home) effectivePaneBinding(p *store.OpenPane) paneBinding {
	if p == nil {
		return paneBinding{}
	}
	if m.paneIsPreviewing(p) {
		return m.panePreviewTxn.target
	}
	return paneBinding{instance: p.Instance(), tab: p.Tab()}
}

func (m *home) cancelPanePreview(focusOwner bool) {
	txn := m.panePreviewTxn
	if txn == nil {
		return
	}
	defer m.syncSplitPaneHint()

	m.panePreviewTxn = nil
	if w := m.paneWindows[txn.ownerPaneID]; w != nil {
		w.ClearPreview()
		w.InvalidateContent(txn.original.instance, txn.original.tab, "Loading pane…")
		m.lastPaneCapture[txn.ownerPaneID] = time.Time{}
	}
	m.clearStaleAutoHideStatus()
	if focusOwner {
		if p := m.openPaneByID(txn.ownerPaneID); p != nil {
			m.focusRegion(layout.PaneRegion(p.ID()))
		}
	}
}

func (m *home) suppressActivePanePreview() {
	if txn := m.panePreviewTxn; txn != nil {
		m.suppressPanePreview(txn.original, txn.target, false)
	}
}

func (m *home) suppressPanePreviewForSelection(owner *store.OpenPane, tickOnly bool) {
	if owner == nil {
		return
	}
	selected := m.store.GetSelectedInstance()
	if selected == nil {
		return
	}
	m.suppressPanePreview(
		paneBinding{instance: owner.Instance(), tab: owner.Tab()},
		paneBinding{instance: selected, tab: m.store.ActiveTab()},
		tickOnly,
	)
}

func (m *home) suppressPanePreview(original, target paneBinding, tickOnly bool) {
	if original.instance == nil || target.instance == nil || samePaneBinding(original, target) {
		return
	}
	m.panePreviewSuppression = &panePreviewSuppression{
		original: paneBindingIdentityOf(original),
		target:   paneBindingIdentityOf(target),
		tickOnly: tickOnly,
	}
}

// bumpSelectionEpochIfMoved advances selectionEpoch when the tree selection has
// moved to a different row since the last selectionChanged, staling any pane
// jump intent pinned in the prior epoch (#1885). The jump's own selectionChanged
// leaves the sidebar cursor put, so the key is unchanged and the pin survives
// the trailing repaint; a real navigation changes the key and re-enables
// tree-cursor previews.
func (m *home) bumpSelectionEpochIfMoved(sel ui.SidebarItem) {
	title := ""
	instID := ""
	if inst := m.sidebar.GetSelectedInstance(); inst != nil {
		title = inst.Title
		// Titles are not identity. A same-title kill/recreate swaps in an ENTIRELY
		// NEW session object under an unchanged cursor row and an unchanged title, so
		// a title-only key reads the swap as "nothing moved" and never stales a pinned
		// pane jump — leaving the stale pin cancelling previews for the REPLACEMENT
		// session until the user happens to navigate away. The stable id (#1195) makes
		// the swap the logical selection change it actually is. Legacy pre-#1195 rows
		// carry no id and fall back to the title, exactly as the reconcile does.
		instID = inst.ID
	}
	// Identity of the selection: the selected row (section/header/instance/tab
	// position) plus the instance title AND its stable id, so an out-of-band instance reorder under
	// a fixed cursor position still reads as a move — AND store.ActiveTab(), which
	// is a selection change the CURSOR does not show. A tree-focus number key
	// retargets the active tab while SyncCursorToActiveTab deliberately leaves the
	// cursor on the instance row; without the active tab in the key that gesture
	// looked like "nothing moved", so a stale pane pin kept cancelling the very
	// preview the user just asked for (the invariant-eats-the-gesture class).
	key := fmt.Sprintf("%d/%t/%d/%t/%d/%s/%s/%d",
		sel.Kind, sel.IsHeader, sel.ItemIndex, sel.IsTab, sel.TabIndex, title, instID, m.store.ActiveTab())
	if key == m.lastSelectionKey {
		return
	}
	m.lastSelectionKey = key
	m.selectionEpoch++
}

// pinPaneJumpIntent marks a pane's committed tab as explicit intent for the
// current selection epoch: an explicit 1-9 jump is a commit that a tree-cursor
// preview must not repaint away until the user navigates (#1885).
func (m *home) pinPaneJumpIntent(paneID int) {
	if m.paneJumpIntent == nil {
		m.paneJumpIntent = make(map[int]uint64)
	}
	m.paneJumpIntent[paneID] = m.selectionEpoch
}

// paneJumpIntentPinned reports whether the pane still holds an explicit jump
// intent for the current selection epoch. A navigation bumps the epoch and
// stales the pin, so this reads false again once the user has moved on.
func (m *home) paneJumpIntentPinned(paneID int) bool {
	gen, ok := m.paneJumpIntent[paneID]
	return ok && gen == m.selectionEpoch
}

func (m *home) isPanePreviewSuppressed(original, target paneBinding) bool {
	suppressed := m.panePreviewSuppression
	if suppressed == nil {
		return false
	}
	if !suppressionIdentityMatches(suppressed.target, paneBindingIdentityOf(target)) {
		m.panePreviewSuppression = nil
		return false
	}
	if !suppressionIdentityMatches(suppressed.original, paneBindingIdentityOf(original)) {
		return false
	}
	// A focus-move dismissal (tickOnly) re-keyed the suppression on the
	// destination pane so the idle preview tick does not re-create the
	// just-dismissed preview there. A user-driven selectionChanged must still
	// be free to (re)create that preview — the user actively re-anchored the
	// cursor — so a tickOnly suppression only gates the background tick.
	if suppressed.tickOnly && !m.inPreviewTick {
		return false
	}
	return true
}

func (m *home) commitPanePreviewReplace() (*store.OpenPane, tea.Cmd) {
	txn := m.panePreviewTxn
	if txn == nil {
		return nil, nil
	}
	if err := previewCommitError(txn.target.instance); err != nil {
		return nil, m.handleNotice(err)
	}
	owner := m.openPaneByID(txn.ownerPaneID)
	if owner == nil {
		m.cancelPanePreview(false)
		return nil, nil
	}
	if existing := m.store.FindOpenPane(txn.target.instance, txn.target.tab); existing != nil && existing != owner {
		m.cancelPanePreview(false)
		m.store.TouchOpenPane(existing)
		m.relayout()
		m.focusRegion(layout.PaneRegion(existing.ID()))
		refresh, _ := m.panesRefresh(m.attached.Load())
		return existing, tea.Batch(
			refresh,
			m.consumePaneAutoHideStatus(),
		)
	}
	w := m.paneWindows[owner.ID()]
	m.panePreviewTxn = nil
	if w != nil {
		w.ClearPreview()
		w.InvalidateContent(txn.target.instance, txn.target.tab, "Loading pane…")
	}
	if !m.store.RebindOpenPane(owner, txn.target.instance, txn.target.tab) {
		return nil, nil
	}
	m.store.TouchOpenPane(owner)
	m.lastPaneCapture[owner.ID()] = time.Time{}
	m.relayout()
	m.focusRegion(layout.PaneRegion(owner.ID()))
	// Both successful commit branches relayout directly rather than through
	// focusOpenPane/openOrFocusPane. Drain any auto-hide status here so neither
	// branch can leave a notice without its clear timer (#2639).
	refresh, _ := m.panesRefresh(m.attached.Load())
	return owner, tea.Batch(
		refresh,
		m.consumePaneAutoHideStatus(),
	)
}

// rearmAutoHideNoticeClear drops commitPanePreviewReplace's panesRefresh
// capture (it was computed against attached=false and would contend with the
// full-screen attach) and re-arms the auto-hide notice's 3-second clear timer
// when the commit installed one (#2639). Without this, attaching a preview
// whose target is already open in another pane at a width that auto-hides the
// owner leaves the "X hidden" notice on screen indefinitely — the notice is
// installed synchronously inside the commit, but its clear timer lives in the
// dropped cmd, and the post-detach repaint does not recreate it. prevNotice is
// the paneAutoHideNoticeID captured before the commit; an unchanged id means
// the commit installed no notice, so attachCmd is returned alone.
func (m *home) rearmAutoHideNoticeClear(prevNotice uint64, attachCmd tea.Cmd) tea.Cmd {
	if m.paneAutoHideNoticeID != prevNotice && m.paneAutoHideNoticeID != 0 {
		return tea.Batch(attachCmd, m.clearTransientMessageAfterDelay(m.paneAutoHideNoticeID))
	}
	return attachCmd
}

func (m *home) commitPanePreviewAlongside() tea.Cmd {
	txn := m.panePreviewTxn
	if txn == nil {
		return nil
	}
	if err := previewCommitError(txn.target.instance); err != nil {
		return m.handleNotice(err)
	}
	if m.openPaneByID(txn.ownerPaneID) == nil {
		m.cancelPanePreview(false)
		return nil
	}
	target := txn.target
	m.suppressActivePanePreview()
	m.cancelPanePreview(false)
	_, cmd := m.openOrFocusPane(target.instance, target.tab)
	return cmd
}

func previewCommitError(inst *session.Instance) error {
	if inst == nil {
		return fmt.Errorf("no preview to commit")
	}
	if inst.HasInFlightOp() {
		return fmt.Errorf("cannot commit preview for %q: session operation in flight", inst.Title)
	}
	switch inst.GetLiveness() {
	case session.LiveDead:
		return fmt.Errorf("cannot commit preview for %q: session no longer running", inst.Title)
	case session.LiveLost:
		return fmt.Errorf("cannot commit preview for %q: session was lost", inst.Title)
	case session.LiveArchived:
		// An archived session has no live tmux binding, and pruneDeadPanes closes
		// any pane bound to one on the next tick — so committing a split-pane
		// preview here would flash a pane that immediately vanishes. Reject it like
		// Dead/Lost, matching interactiveGuard's archived case (#1633).
		return fmt.Errorf("cannot commit preview for %q: session is archived", inst.Title)
	}
	return nil
}

func (m *home) syncSplitPaneHint() {
	if m.menu == nil {
		return
	}
	m.menu.SetSplitPaneAvailable(m.splitPaneAvailable())
}

func (m *home) splitPaneAvailable() bool {
	txn := m.panePreviewTxn
	return txn != nil && previewCommitError(txn.target.instance) == nil
}

func (m *home) renderBindingForPane(p *store.OpenPane) (paneBinding, uint64) {
	w := m.paneWindows[p.ID()]
	if m.panePreviewTxn != nil && m.panePreviewTxn.ownerPaneID == p.ID() {
		return m.panePreviewTxn.target, m.panePreviewTxn.seq
	}
	if w == nil {
		return paneBinding{instance: p.Instance(), tab: p.Tab()}, 0
	}
	return paneBinding{instance: p.Instance(), tab: p.Tab()}, w.ContentSeq()
}

func (m *home) previewOwnerPane() *store.OpenPane {
	if p := m.visiblePaneByID(m.lastFocusedPaneID); p != nil {
		return p
	}
	if p := m.focusedOpenPane(); p != nil {
		return p
	}
	if len(m.visiblePanes) > 0 {
		return m.visiblePanes[0]
	}
	return nil
}

func (m *home) visiblePaneByID(id int) *store.OpenPane {
	if id == 0 {
		return nil
	}
	for _, p := range m.visiblePanes {
		if p.ID() == id {
			return p
		}
	}
	return nil
}

func (m *home) openPaneByID(id int) *store.OpenPane {
	if id == 0 {
		return nil
	}
	for _, p := range m.store.OpenPanes() {
		if p.ID() == id {
			return p
		}
	}
	return nil
}

func paneBindingLabel(binding paneBinding) string {
	if binding.instance == nil {
		return "no session"
	}
	label, ok := tree.TabLabelAt(binding.instance, binding.tab)
	if !ok {
		labels := tree.TabLabels(binding.instance)
		if binding.tab >= 0 && binding.tab < len(labels) {
			label = labels[binding.tab]
		}
	}
	if label == "" {
		return tree.DisplayTitle(binding.instance)
	}
	return fmt.Sprintf("%s · %s", tree.DisplayTitle(binding.instance), label)
}
