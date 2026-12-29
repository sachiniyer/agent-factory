package app

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/terminal"
	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/store"
	"github.com/sachiniyer/agent-factory/ui/termpane"
)

// This file hosts the lifecycle of the live embedded-terminal attachments
// (#1592 Phase 2 PR6): every visible, eligible pane binds its OWN reconnecting
// WebSocket subscription to that pane's (session, tab) PTY stream — fanned from
// the daemon's clientless capture — and renders the streamed grid instead of a
// capture. The FOCUSED pane routes keystrokes (interactive mode) and mouse events
// to its subscription's INPUT. Exactly one subscription drives a pane's size —
// the focused interactive pane's, via SetSizeOwner (#4480): every other
// attachment is a VIEWER that never writes a RESIZE, so opening a pane, closing
// a sibling, or resizing the outer terminal while watching a session does not
// reflow its tmux scrollback.
//
// The reliability payoff over the old #1089 tmux attach client: a dropped WS
// subscriber reconnects and replays the gap it missed with ?since — there is NO
// capture-pane fallback, no 5s rebind loop, and no client-death signal to poll.
// The termpane's run loop owns resilience; this file just binds/unbinds by pane
// eligibility and focus. Attachments are closed — never killing the session —
// whenever a pane hides, its instance dies, before any full-screen attach (two
// clients on one session would fight over size, #598), and on quit. Everything
// here runs on the bubbletea event loop.

// liveTermAttachment is what the app needs from a termpane: ui.LiveView (render +
// resize) plus the lifecycle half (close) and the interactive-mode input sinks
// (SendKey/SendMouse). It exists so tests can drive the bind/unbind/forward state
// machine with a fake instead of dialing real WS streams. There is deliberately no
// death signal: the WS subscription self-heals via reconnect+replay, so the app
// never falls back to capture (§6.3).
type liveTermAttachment interface {
	Render(width, height int, showCursor bool) string
	Resize(width, height int)
	Painted() bool
	Close() error
	// SendKey forwards one keystroke down the attachment's stream, reporting false
	// when the key has no safe encoding (ignored, never guessed).
	SendKey(msg tea.KeyMsg) bool
	// SendMouse forwards one mouse event at grid cell (x, y) — the interactive-mode
	// in-pane mouse path (#1024 R4). The emulator is mode-aware: the event reaches
	// the inner app only if it enabled mouse tracking, and is dropped otherwise.
	SendMouse(msg tea.MouseMsg, x, y int) bool
	// TerminalModes reports the ownership-affecting terminal snapshot and whether
	// it is known. A disconnected client is unknown; continuous replay or a fresh
	// authoritative repaint re-establishes it. Zero modes are a valid primary-screen
	// state.
	TerminalModes() (terminal.Modes, bool)
	// SetSizeOwner promotes/demotes this attachment as the pane's dimension
	// writer — the live-term counterpart of an attach client's SIGWINCH push
	// (#4480). Promotion asserts the view box as the pane's size; demotion is
	// local-only (leaving interactive never reflows the pane). Only the focused
	// interactive attachment is ever an owner; every other one is a pure viewer
	// whose Resize only re-frames its render crop.
	SetSizeOwner(on bool)
}

// newLiveTermPaneFn is the attachment creation seam. Production dials the daemon
// WS PTY stream for (session, tab); tests swap in a fake factory.
// Read on the event loop only.
var newLiveTermPaneFn = func(s apiclient.StreamSession, tabID string, tab, width, height int) liveTermAttachment {
	return termpane.New(streamDialer(s, tabID, tab), width, height)
}

// syncLiveTermPane reconciles the live attachments with current focus, pane
// visibility, and instance health, then re-checks the interactive-mode invariant
// (the mode cannot outlive its attachment). Called from the 100ms preview tick;
// steady-state cost is a per-visible-pane eligibility check plus map lookups.
func (m *home) syncLiveTermPane() {
	m.reconcileLiveTermPanes()
	m.reconcileSizeOwners()
	m.syncPaneScrollOwners()
	m.enforceInteractiveInvariant()
}

// reconcileSizeOwners keeps the #4480 invariant: exactly the focused
// interactive attachment owns its pane's size; every other attachment is a
// viewer. setInteractive already flips ownership on entry/exit — this
// reconciler covers the drift paths that bypass it: a rebind swapping the
// attachment object mid-interaction (same pane, new subscription — the new one
// starts as a viewer), and focus/pane changes a stale-mode tick hasn't caught
// yet. Idempotent — SetSizeOwner no-ops on an unchanged flag.
func (m *home) reconcileSizeOwners() {
	focused := m.focusedOpenPane()
	for id, lt := range m.liveTerms {
		lt.SetSizeOwner(m.interactive && focused != nil && id == focused.ID())
	}
}

// reconcileLiveTermPanes binds a live attachment to every visible, eligible pane
// and closes attachments for panes that are no longer eligible, visible, or that
// changed binding. A WS drop is handled inside the attachment (reconnect+replay),
// so this never respawns on death and needs no backoff.
func (m *home) reconcileLiveTermPanes() {
	// Full-screen attach: no WS panes. A second client on the same session would
	// fight over size, and our stream would generate tmux traffic in an interactive
	// client's way (#598 class). The attach dispatch path already closed them; this
	// covers any path that flips the flag without going through showHelpScreen.
	//
	// attachTransitioning is checked alongside attached to close the #1661 window:
	// when the one-time attach help is already seen, showHelpScreen closes the panes
	// and then dispatches the attach through a 20ms tea.Tick (beginAttachTransition).
	// For those ~20ms attached is still false and m.state is still stateDefault, so
	// without this a previewTick reconcile RE-CREATES an embedded attachment that then
	// lives THROUGH the full-screen attach — where the attach client's full-screen
	// resize reflows its emulator to garbage — and is kept (same bind key) after
	// detach, rendering a blank/stale grid that never recovers because the stream
	// never dropped. Treating the whole transition as "no WS panes" means the pane is
	// instead freshly rebuilt after detach with a clean repaint. attachTransitioning
	// is written and read only on the event loop, so no atomic is needed.
	if m.attached.Load() || m.attachTransitioning {
		m.closeAllLiveTermPanes()
		return
	}

	want := make(map[int]string, len(m.visiblePanes))
	for _, p := range m.visiblePanes {
		// A pane showing a transient #1321 preview of a DIFFERENT binding renders the
		// daemon-capture of the preview target, not a live grid — skip it so no live
		// stream paints over the preview.
		if m.paneIsPreviewing(p) {
			continue
		}
		// New attachments are created only from stateDefault: an overlay can have a
		// deferred full-screen attach pending (the first-time attach help), and
		// creating a subscription under it would race the attach it made room for.
		// An existing attachment with a stale key is left alone under overlays.
		if key, ok := m.bindLiveTermPaneFor(p, m.state == stateDefault); ok {
			want[p.ID()] = key
		}
	}

	// Close attachments for panes no longer wanted (hidden, ineligible, or now
	// remote/dead — those fall back to daemon-Preview capture).
	for id := range m.liveTerms {
		if _, keep := want[id]; !keep {
			m.closeLiveTermPaneFor(id)
		}
	}
}

// bindLiveTermPaneFor binds pane p to its live attachment and reports the key the
// pane should be tracked under, or ok=false when p cannot hold one right now
// (ineligible binding, no window, or a degenerate layout size). It is the single
// place an attachment is created, shared by the tick-driven reconcile and the
// interactive-activation path so the two can never disagree about what "bindable"
// means (#1819).
//
// create=false means "resolve the key but don't spawn a new subscription" — the
// reconcile's under-overlay mode, which keeps tracking an existing attachment
// without creating one. Callers own the eligibility gates that are about CONTEXT
// rather than the pane itself (full-screen attach, an active preview); this
// function only answers whether the pane can stream.
func (m *home) bindLiveTermPaneFor(p *store.OpenPane, create bool) (string, bool) {
	key, addr, tabID, tab, ok := m.liveBindCandidate(p)
	if !ok {
		return "", false
	}
	w := m.paneWindows[p.ID()]
	if w == nil {
		return "", false
	}
	width, height := w.GetPreviewSize()
	if width < 2 || height < 2 {
		// Not laid out yet (or degenerate): keep any existing attachment but don't
		// create one at a size that would shrink the session's window.
		if m.liveTerms[p.ID()] != nil {
			return m.liveKeys[p.ID()], true
		}
		return "", false
	}
	if m.liveTerms[p.ID()] != nil && m.liveKeys[p.ID()] == key {
		return key, true // already bound; the attachment self-heals, nothing to do
	}
	if !create {
		return key, true
	}
	m.closeLiveTermPaneFor(p.ID())
	tp := newLiveTermPaneFn(addr, tabID, tab, width, height)
	m.liveTerms[p.ID()] = tp
	m.liveKeys[p.ID()] = key
	// The window shows the pane's capture until the stream first paints
	// (#8938). Forget the last capture time so this tick's refresh takes one
	// fresh capture for it; panesRefresh skips the pane after that one.
	delete(m.lastPaneCapture, p.ID())
	w.SetLive(tp)
	// Do not guess primary-screen ownership during the fresh-subscribe window.
	// The stream repaint carries an explicit all-off state when that is true.
	w.SetScrollOwner(ui.ScrollOwnerNone)
	return key, true
}

// ensureLiveTermPaneFor installs pane p's live attachment for the interactive-
// activation path, reporting whether p ended up bound (#1819).
//
// Activation must not inherit a reconcile skip it can itself resolve. The
// tick-driven reconcile passes over panes whose CONTEXT says "no live grid right
// now", and a transient #1321 preview is exactly such a context that entering the
// pane ends — tree navigation leaves the last-focused pane previewing and CLOSES
// its attachment, so a click-to-interact used to reach a reconcile that skipped
// the pane, find it unbound, and report failure. Resolving the preview here and
// reconciling is what keeps an ordinary local, ready, visible pane off the `o`
// fallback.
//
// Deliberately no force-create: this reconciles on the SAME gates as the tick, so
// the two can never disagree about what is bindable. A pane the reconcile still
// refuses is one the `o` fallback is the honest answer for — remote, dead/lost,
// in-flight, unsized/auto-hidden, or mid-full-screen-attach (where the reconcile
// closes everything, so forcing a bind here would recreate the very stream #598
// forbids).
func (m *home) ensureLiveTermPaneFor(p *store.OpenPane) bool {
	if p == nil {
		return false
	}
	// A preview still painting over the pane at activation is a stale tree-nav
	// artifact — the callers that mean to enter the preview TARGET commit the txn
	// first (handleEnter, enterPane), which rebinds the pane and clears this. Drop
	// it rather than letting the reconcile skip the pane: interactive mode forwards
	// keystrokes into the pane's OWN binding, so the preview must stop rendering
	// over the session the user is about to type into. updatePanePreview enforces
	// the same exclusion from the other side (it cancels while m.interactive).
	if m.paneIsPreviewing(p) {
		m.suppressActivePanePreview()
		m.cancelPanePreview(false)
	}
	// Reconcile every visible pane exactly as the tick would — each visible pane
	// owns its own stream (#1592 PR6), so activation must not narrow that to the
	// entered one.
	m.syncLiveTermPane()
	return m.liveTerms[p.ID()] != nil
}

// paneIsPreviewing reports whether pane p currently owns a transient #1321 preview
// binding (so it renders capture, not a live grid).
func (m *home) paneIsPreviewing(p *store.OpenPane) bool {
	return m.panePreviewTxn != nil && m.panePreviewTxn.ownerPaneID == p.ID()
}

// interactivePollPauseCmd holds (and renews) the #1160 capture-poll pause lease
// for the session the user is typing into through the FOCUSED interactive pane
// (#1586), and releases it once that stops. Holding the lease makes the daemon
// treat the session as attached and DEFER automated task deliveries into it, so a
// scheduled prompt can't paste into and submit the user's in-progress input.
//
// It runs from the preview tick, AFTER syncLiveTermPane has settled interactive
// mode, and returns a best-effort RPC cmd (or nil) rather than dialing the daemon
// on the event loop. Full-screen attach owns its own heartbeat and closes the
// embedded attachments (dropping interactive mode), so this yields while
// m.attached is set. Event-loop only.
// interactiveLeaseMu serialises the interactive path's pause/resume RPCs and drops
// any intent an newer one has superseded (#3028 review).
//
// These are returned as tea.Cmds and dispatched through tea.Batch, which gives no
// ordering: with a slow pause RPC the four calls of a lifecycle swap can execute as
// old resume, new pause, old pause, new resume. Per-lifecycle holders make that
// safe in the dangerous direction — the final resume removes the new holder, so no
// live draft is left unprotected — but the late OLD pause stays in the map, keeping
// the poll and automated delivery suppressed for the rest of its lease after
// interactive mode has ended.
//
// Each dispatch takes a sequence number ON THE EVENT LOOP, where the intents are
// already correctly ordered, and the executor applies only the newest it has seen.
// A superseded intent is dropped rather than queued: it describes a state the user
// has already left, and every hold it might have skipped is lease-bounded anyway.
// This is the same "wait for the in-flight pause before resuming" guarantee the
// full-screen attach gets from runStatusPollResume, expressed for a path whose
// calls are not confined to one goroutine.
var (
	interactiveLeaseMu      sync.Mutex
	interactiveLeaseApplied uint64
	interactiveLeaseSeq     atomic.Uint64
)

// runInteractiveLease applies one lease intent unless a newer one already has.
func runInteractiveLease(seq uint64, apply func()) {
	interactiveLeaseMu.Lock()
	defer interactiveLeaseMu.Unlock()
	if seq <= interactiveLeaseApplied {
		return // superseded on the event loop before this goroutine got the lock
	}
	interactiveLeaseApplied = seq
	apply()
}

func (m *home) interactivePollPauseCmd() tea.Cmd {
	// The session the user is actively typing into in-pane, if any. Interactive
	// mode is only ever true while the FOCUSED pane has a live attachment, whose
	// instance is a local, started session. Capture the same stable identity the
	// full-screen attach heartbeat uses; title is only legacy/display context.
	want := sessionActionTarget{}
	if m.interactive && !m.attached.Load() {
		if p := m.focusedOpenPane(); p != nil {
			if inst := p.Instance(); inst != nil {
				want = captureSessionActionTarget(inst, m.repoID)
			}
		}
	}

	// Capture the seams on the event loop before any goroutine reads them
	// (the #964 per-home-field discipline).
	pause := m.pauseStatusPoll
	resume := m.resumeStatusPoll

	if want.isZero() {
		if m.interactivePauseTarget.isZero() {
			return nil
		}
		// Interactive ended (or focus left the pane): release the lease now so the
		// daemon resumes delivering into the session immediately.
		release := m.interactivePauseTarget.resumeStatusPollRequestAs(m.interactivePauseHolder)
		m.interactivePauseTarget = sessionActionTarget{}
		m.interactivePauseHolder = ""
		m.interactivePauseAt = time.Time{}
		seq := interactiveLeaseSeq.Add(1)
		return func() tea.Msg {
			runInteractiveLease(seq, func() { _ = resume(release) })
			return nil
		}
	}

	if !want.sameIdentity(m.interactivePauseTarget) {
		// Newly interactive on this session (or the focused session changed): release
		// any previous hold and pause the new target.
		prev := m.interactivePauseTarget
		// The OUTGOING lifecycle's holder travels with its resume, and the incoming
		// one gets a freshly minted id (#3028 review). These commands run through
		// tea.Batch, so a resume for the previous lifecycle can land AFTER the new
		// pause; sharing one id would make that late resume delete the lease the new
		// lifecycle just took, resuming the poll and automated delivery while the
		// user types. Distinct ids make the stale resume address a holder nobody
		// holds — a no-op — which is the same reason each attach mints its own.
		prevHolder := m.interactivePauseHolder
		holder := newStatusPollHolder("preview")
		m.interactivePauseTarget = want
		m.interactivePauseHolder = holder
		m.interactivePauseAt = time.Now()
		seq := interactiveLeaseSeq.Add(1)
		return func() tea.Msg {
			runInteractiveLease(seq, func() {
				if !prev.isZero() {
					_ = resume(prev.resumeStatusPollRequestAs(prevHolder))
				}
				_ = pause(want.pauseStatusPollRequestAs(holder))
			})
			return nil
		}
	}

	// Still interactive on the same session: renew the lease, throttled to the same
	// cadence full-screen attach uses (statusPollRenewInterval).
	if time.Since(m.interactivePauseAt) < statusPollRenewInterval {
		return nil
	}
	m.interactivePauseAt = time.Now()
	holder := m.interactivePauseHolder
	seq := interactiveLeaseSeq.Add(1)
	return func() tea.Msg {
		runInteractiveLease(seq, func() { _ = pause(want.pauseStatusPollRequestAs(holder)) })
		return nil
	}
}

// enforceInteractiveInvariant drops back to nav mode whenever interactive mode's
// premise breaks: the mode means "keystrokes forward into the FOCUSED pane's live
// attachment", so a closed/hidden pane, focus moved off the pane, a missing
// attachment, or a shell tab with a stamped exit each end it. A dead shell's
// tmux session is gone outright — there is no held pane, so the missing-
// attachment check alone never says so; the stamped Exit is the readable
// signal, landing via the async probe pass or the roster reconcile a poll or
// two after the death is provable (#7944). Every keystroke and every sync
// tick funnels through
// this, so the stale-mode window is at most one tick. Idempotent.
func (m *home) enforceInteractiveInvariant() {
	if !m.interactive {
		return
	}
	p := m.focusedOpenPane()
	if p == nil || m.liveTerms[p.ID()] == nil || tabExited(p.Instance(), p.Tab()) {
		m.setInteractive(false)
	}
}

// tabExited reports whether the SHELL tab at idx already carries a recorded
// exit — the stamp the async probe pass or the roster reconcile wrote —
// without probing tmux. Callers running per-keystroke pay only a lock; a
// provable death that has not been stamped yet is interactiveTabGuard's
// read, not this one (#7944). Only the shell kind ends interactive mode: a
// dead process tab's pane still exists, so interactive there stays exactly
// as on master.
func tabExited(inst *session.Instance, idx int) bool {
	if inst == nil {
		return false
	}
	tabs := inst.GetTabs()
	if idx < 0 || idx >= len(tabs) {
		return false
	}
	return tabs[idx].Kind == session.TabKindShell && tabs[idx].Exit != nil
}

// setInteractive flips interactive mode (#1089, RFC §2.3) and keeps every
// dependent surface coherent: the status bar collapses to (or restores from) the
// Ctrl-] escape hatch, and the pane windows' green interactive cue follows the
// focused pane. Interactive entry also hands the focused attachment size
// ownership (#4480) and exit revokes it — an owner promotion asserts the view
// box as the pane's size, so entering interactive resizes the session to the
// box the user will type into, while leaving it (or closing the pane) never
// pushes the viewer's box back onto the session. Idempotent; event-loop only.
func (m *home) setInteractive(on bool) {
	m.interactive = on
	m.menu.SetInteractive(on)
	focused := m.focusedOpenPane()
	for id, w := range m.paneWindows {
		w.SetInteractive(on && focused != nil && id == focused.ID())
	}
	m.reconcileSizeOwners()
}

// focusedLiveTerm returns the focused pane's live attachment (and the pane), or
// (nil, nil) when the focus ring isn't on a pane or that pane has no attachment.
// It is the interactive-mode input target.
func (m *home) focusedLiveTerm() (liveTermAttachment, *store.OpenPane) {
	p := m.focusedOpenPane()
	if p == nil {
		return nil, nil
	}
	return m.liveTerms[p.ID()], p
}

// liveBindCandidate resolves a pane to its bind key + stream coordinates
// (the session address — see streamAddress — then tabID, tab), or ok=false when the pane is not eligible for a live attachment
// (remote instances, not-started/transitional/dead instances, tabs with no
// session). The key changes whenever the pane, its tab index, or the underlying
// session name changes, which is exactly when a rebind is needed.
func (m *home) liveBindCandidate(p *store.OpenPane) (key string, addr apiclient.StreamSession, tabID string, tab int, ok bool) {
	if p == nil {
		return "", apiclient.StreamSession{}, "", 0, false
	}
	tab = p.Tab()
	name := liveSessionName(p.Instance(), tab)
	if name == "" {
		return "", apiclient.StreamSession{}, "", 0, false
	}
	inst := p.Instance()
	// Address the stream by the tab's STABLE id (#1738) so a reorder/close can't
	// misroute it; empty (a legacy tab or an older daemon's create response)
	// falls back to the ordinal in DialStream.
	tabID, _ = inst.TabIDAt(tab)
	// The id is part of the bind key, not just the stream coordinates (#1779).
	// An older daemon can omit the create-response ID, so that pane connects
	// positionally; when a later snapshot adopts the real id, nothing else in the
	// key changes, so without the id here the pane would keep its old ORDINAL
	// connection forever and could send keystrokes to a different tab after another
	// client reorders/closes a lower one. Keying on the id makes id adoption itself
	// a rebind, so the pane reconnects with ?tab_id= the moment one is known.
	return fmt.Sprintf("%d/%d/%s/%s", p.ID(), tab, name, tabID), streamAddress(inst, m.repoID), tabID, tab, true
}

// liveSessionName resolves an (instance, tab) to the name a live attachment would
// stream, or "" when embedding is not possible: not-started/transitional/dead/
// lost instances, in-flight ops, and tabs with no stream. It doubles as the
// eligibility predicate the Enter path uses to choose in-pane interactive vs
// full-screen attach.
//
// Two shapes qualify. A local-worktree tab streams under its tmux session name.
// An off-box tab (ssh/sandbox/docker/hook, #5571 W4.8) has no local tmux session,
// so its bind identity is the tab's stable id: the daemon already serves its PTY
// over the same WS by that id (W4.4), with the grid repaint, cursor and size
// from W4.2, so the pane streams exactly like a local one instead of polling
// Preview. The hook backend ("remote") shares that agent-server WS stream plane
// since #1592 Phase 4 PR7 deleted its standalone terminal_cmd attach machinery.
func liveSessionName(inst *session.Instance, tab int) string {
	if inst == nil || !inst.Started() {
		return ""
	}
	local := inst.Capabilities().Workspace == session.WorkspaceLocalWorktree
	if !local && !inst.StreamsViaAgentServer() {
		return ""
	}
	// No live stream for a row with an in-flight op (create/kill/archive) or a
	// vanished session (Dead/Lost) (#1195). A LimitReached agent is still alive
	// (throttled), so it keeps its name and stays streamable.
	if inst.HasInFlightOp() {
		return ""
	}
	switch inst.GetLiveness() {
	case session.LiveDead, session.LiveLost:
		return ""
	}
	// A tombstoned row whose teardown keeps failing is going away though its
	// liveness still says otherwise: the daemon short-circuits status polling
	// for tombstoned rows and never rewrites liveness during the kill-pending
	// period, so without this gate the pane stays live-bind-eligible and
	// TabbedWindow renders the live grid instead of the TabPane that carries
	// the #8381 fallback text (#8383). Nothing streams behind it anymore.
	if inst.KillPendingSnapshot() != nil {
		return ""
	}
	if local {
		return inst.TabTmuxName(tab)
	}
	// Only a PTY-bearing tab can stream. Web and docs tabs own no process and
	// vscode tabs are a browser surface, so attaching one would blank the pane
	// that otherwise shows the tab's placeholder (#5825).
	tabs := inst.GetTabs()
	if tab < 0 || tab >= len(tabs) || !tabBearsPTY(tabs[tab].Kind) {
		return ""
	}
	id, _ := inst.TabIDAt(tab)
	return id
}

// closeLiveTermPaneFor releases one pane's live attachment: unbind the window's
// render source, then close the subscription (the session keeps running). Idempotent.
func (m *home) closeLiveTermPaneFor(paneID int) {
	lt := m.liveTerms[paneID]
	if lt == nil {
		delete(m.liveKeys, paneID)
		return
	}
	if w := m.paneWindows[paneID]; w != nil {
		w.SetLive(nil)
		// The pane is capture-backed again. Preserve an immediate scroll gesture
		// while its next detached snapshot resolves the current target's owner.
		w.SetScrollOwnerResolving()
	}
	if err := lt.Close(); err != nil {
		log.WarningLog.Printf("termpane: close pane %d: %v", paneID, err)
	}
	delete(m.liveTerms, paneID)
	delete(m.liveKeys, paneID)
}

// closeAllLiveTermPanes releases every live attachment. Used on full-screen attach
// and quit.
func (m *home) closeAllLiveTermPanes() {
	for id := range m.liveTerms {
		m.closeLiveTermPaneFor(id)
	}
}

// tabBearsPTY reports whether a tab of this kind runs a process behind a PTY.
func tabBearsPTY(kind session.TabKind) bool {
	switch kind {
	case session.TabKindAgent, session.TabKindShell, session.TabKindProcess:
		return true
	}
	return false
}
