package app

import (
	"context"
	"errors"
	"fmt"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/tree"
)

// #2479: a kill that times out against a WEDGED LOCAL daemon must OFFER an
// in-interface restart — the interface runs the recovery — instead of printing a
// shell command. These drive the real handler path: an instanceKilledMsg wrapping
// errDaemonUnresponsive through Update, then the confirm and its async restart.

func setRestartActionForTest(t *testing.T, f func() error) {
	t.Helper()
	prev := restartDaemonAction
	restartDaemonAction = f
	t.Cleanup(func() { restartDaemonAction = prev })
}

func setRemoteTargetForTest(t *testing.T, remote bool) {
	t.Helper()
	prev := isRemoteTarget
	isRemoteTarget = func() bool { return remote }
	t.Cleanup(func() { isRemoteTarget = prev })
}

// wedgedKillResult is the error killSessionThroughDaemon returns on a timeout —
// built the same way, so a change to the wrapping is caught here too.
func wedgedKillResult() error {
	return fmt.Errorf("%w within 60s — the teardown may still finish in the background", errDaemonUnresponsive)
}

func armKilledInstance(t *testing.T, h *home, title string) sessionActionTarget {
	t.Helper()
	inst := newKillableInstance(t, title)
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)
	return captureSessionActionTarget(inst, h.repoID)
}

// A wedged LOCAL daemon: the kill handler opens the restart confirm; accepting it
// runs the in-interface restart rather than surfacing any shell command.
func TestKillTimeout_OffersInInterfaceRestart(t *testing.T) {
	setRemoteTargetForTest(t, false)
	restartCalled := false
	setRestartActionForTest(t, func() error {
		restartCalled = true
		return nil
	})

	h := newTestHome(t)
	resizeHome(h, 120, 45) // roomy, so the confirm renders its full copy
	target := armKilledInstance(t, h, "wedged")

	// The kill came back with the wedged-daemon error: the handler must open a
	// confirm, not drop a shell command into the error box.
	model, _ := h.Update(instanceKilledMsg{target: target, err: wedgedKillResult()})
	hm := model.(*home)
	require.Equal(t, stateConfirm, hm.state, "a wedged local daemon must open the restart confirm")
	require.NotNil(t, hm.confirmationOverlay)
	dialog := hm.confirmationOverlay.Render()
	assert.Contains(t, dialog, "Restart it?", "the confirm must offer the restart")
	assert.NotContains(t, dialog, "af daemon restart", "the offer must not print the shell command")
	assert.Contains(t, dialog, "may be dropped", "the confirm must warn that sessions can be dropped (#2176)")

	// Accept the confirm: it forwards daemonRestartRequestedMsg, which dispatches
	// the async restart cmd.
	model, cmd := hm.handleStateConfirm(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	require.Equal(t, stateDefault, model.(*home).state)
	require.NotNil(t, cmd, "accepting the confirm must forward the restart request")

	reqMsg := cmd()
	require.IsType(t, daemonRestartRequestedMsg{}, reqMsg)
	_, restartCmd := h.Update(reqMsg)
	require.NotNil(t, restartCmd, "the request must dispatch the restart cmd off the event loop")

	// Run the restart cmd the way bubbletea would.
	doneMsg := restartCmd()
	restarted, ok := doneMsg.(daemonRestartedMsg)
	require.True(t, ok, "restart cmd must emit daemonRestartedMsg, got %T", doneMsg)
	require.NoError(t, restarted.err)
	assert.True(t, restartCalled, "the in-interface restart must actually run the restart action")

	// Success feedback, and no lingering shell instruction.
	_, _ = h.Update(restarted)
	assert.NotContains(t, h.errBox.FullError(), "af daemon restart")
}

// A REMOTE target's daemon is on another machine, so a local restart cannot help:
// the handler must NOT offer it, and must fall through to the plain error rather
// than pop a confirm that would do nothing.
func TestKillTimeout_RemoteTargetDoesNotOfferRestart(t *testing.T) {
	setRemoteTargetForTest(t, true)
	setRestartActionForTest(t, func() error {
		t.Fatal("a remote target must never run the local daemon restart")
		return nil
	})

	h := newTestHome(t)
	target := armKilledInstance(t, h, "remote-wedged")

	model, _ := h.Update(instanceKilledMsg{target: target, err: wedgedKillResult()})
	hm := model.(*home)
	assert.NotEqual(t, stateConfirm, hm.state, "a remote wedged daemon must not open a local-restart confirm")
	// #4824: a wedged remote daemon may have torn the session down with only the
	// reply lost, so the outcome is unknown — say "could not be confirmed", never
	// the "session is retained" recovery that would invite a second kill of a
	// session that may already be gone.
	assert.Nil(t, hm.recovery, "a remote wedged daemon must not show the 'session is retained' recovery")
	assert.Contains(t, hm.errBox.FullError(), "could not be confirmed", "the unknown-outcome message must surface instead")
	assert.NotContains(t, hm.errBox.FullError(), "failed to kill", "the kill is not known to have failed")
}

// When the restart itself cannot run, the last-resort fallback is a clear message
// — the one place naming the manual command is honest, because the in-interface
// recovery was attempted and failed.
func TestDaemonRestartFailure_FallsBackToAClearMessage(t *testing.T) {
	setRestartActionForTest(t, func() error {
		return fmt.Errorf("spawn refused")
	})

	h := newTestHome(t)
	_, _ = h.handleDaemonRestarted(daemonRestartedMsg{err: fmt.Errorf("spawn refused")})

	full := h.errBox.FullError()
	assert.Contains(t, full, "could not restart the daemon", "the fallback must say the restart failed")
	assert.Contains(t, full, "spawn refused", "the fallback must carry the underlying cause")
	assert.Contains(t, full, "af daemon restart", "the last-resort fallback may name the manual command")
}

// TestKillTimeout_RemoteWedgedDaemonRoutesToUnknownOutcome is the regression lock
// for #4824 on the REMOTE arm of handleInstanceKilled. A kill that times out
// against a wedged remote daemon (errDaemonUnresponsive) is an outcome the client
// cannot confirm — the daemon may have torn the session down with only the reply
// lost — so it must surface "could not be confirmed", never the "session is
// retained" recovery that invites a second kill of a session that may already be
// gone.
//
// killSessionThroughDaemon rewraps the timeout into errDaemonUnresponsive with a
// single %w, dropping context.DeadlineExceeded from the chain, so the handler
// cannot rely on mutationOutcomeUnknown (which keys on the deadline) and must
// route on the error identity instead. The first three assertions pin that root
// cause; the rest pin the routing it forces, end-to-end through Update.
func TestKillTimeout_RemoteWedgedDaemonRoutesToUnknownOutcome(t *testing.T) {
	setRemoteTargetForTest(t, true)
	setRestartActionForTest(t, func() error {
		t.Fatal("a remote target must never run the local daemon restart")
		return nil
	})

	// Root cause: the rewrap keeps only errDaemonUnresponsive and drops the
	// deadline, so mutationOutcomeUnknown cannot recognize the timeout as
	// uncertain — the handler must not depend on that signal for this error.
	wrapped := wedgedKillResult()
	require.True(t, errors.Is(wrapped, errDaemonUnresponsive), "precondition: the timeout wraps errDaemonUnresponsive")
	require.False(t, errors.Is(wrapped, context.DeadlineExceeded), "the rewrap drops the deadline from the chain")
	require.False(t, mutationOutcomeUnknown(wrapped), "mutationOutcomeUnknown cannot see this as uncertain — the handler routes by identity instead")

	h := newTestHome(t)
	inst := newKillableInstance(t, "remote-wedged")
	require.NoError(t, inst.Transition(session.BeginKill()))
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)
	target := captureSessionActionTarget(inst, h.repoID)

	model, _ := h.Update(instanceKilledMsg{target: target, err: wrapped})
	hm := model.(*home)

	require.NotEqual(t, stateConfirm, hm.state, "a remote wedged daemon must not open a local-restart confirm")
	require.Nil(t, hm.recovery, "a remote timeout is an unknown outcome, not a 'retained' session")
	assert.Contains(t, hm.errBox.FullError(), "could not be confirmed", "the #4824 unknown-outcome wording must surface")
	assert.Contains(t, hm.errBox.FullError(), "the sidebar", "the message must point the user at authoritative state before retrying")
	assert.NotContains(t, hm.errBox.FullError(), "session is retained", "the retained wording wrongly implies the kill did not run")
	assert.NotContains(t, hm.errBox.FullError(), "failed to kill", "the kill is not known to have failed")
	assert.Contains(t, hm.errBox.FullError(), "remote-wedged", "the notice must name the session whose outcome is unknown")

	// The fence still reverts: holding it would strand the row if the kill never
	// ran, and the next snapshot removes the row if the kill landed.
	assert.NotEqual(t, session.OpKilling, inst.GetInFlightOp(), "the optimistic kill fence reverts so the row cannot strand")
	assert.Contains(t, collectTitles(h.store.GetInstances()), "remote-wedged",
		"the row is not removed on a guess; the snapshot decides")
}

// TestKillTimeout_LocalWedgedDaemonStillOffersRestart guards the other arm of the
// errDaemonUnresponsive branch: the restructure must not change the LOCAL
// behavior, which keeps the more specific in-interface restart offer (#2479)
// rather than the generic "could not be confirmed" message.
func TestKillTimeout_LocalWedgedDaemonStillOffersRestart(t *testing.T) {
	setRemoteTargetForTest(t, false)
	setRestartActionForTest(t, func() error { return nil })

	h := newTestHome(t)
	resizeHome(h, 120, 45)
	target := armKilledInstance(t, h, "local-wedged")

	model, _ := h.Update(instanceKilledMsg{target: target, err: wedgedKillResult()})
	hm := model.(*home)
	require.Equal(t, stateConfirm, hm.state, "a wedged local daemon must still open the restart confirm")
	require.NotNil(t, hm.confirmationOverlay)
	assert.Contains(t, hm.confirmationOverlay.Render(), "Restart it?", "the confirm must offer the restart")
	assert.Nil(t, hm.recovery, "the local restart offer preempts the 'retained' recovery")
	assert.Empty(t, hm.errBox.FullError(), "the restart offer preempts the unknown-outcome message")
}

// TestKillTimeout_RestartOfferDoesNotClobberRailFilterOverlay is the regression
// lock for the "don't pop a modal onto them" convention (#7379 /
// instanceStartedMsg's userStillWatching guard in home_update.go) on the
// daemon-restart offer path. An async kill that times out with
// errDaemonUnresponsive can complete while the user is in ANY non-default UI
// state — here the rail status filter (#8449 TP-2, `f`).
//
// Before the fix the offer branch only checked project scope, so
// confirmActionWithDetail unconditionally set m.state = stateConfirm, replacing
// the filter overlay and discarding the user's un-submitted checkbox toggles;
// dismissing the dialog then returned to stateDefault with the filter gone and
// no way to resume it. The fix gates the offer on m.state == stateDefault and
// otherwise routes to the existing non-modal handleError(mutationOutcomeError)
// fallback — the same path the remote-target and actionElsewhere arms already
// take — so the user keeps their filter overlay and in-progress edits, and the
// wedged-daemon outcome is reported on the bar instead.
func TestKillTimeout_RestartOfferDoesNotClobberRailFilterOverlay(t *testing.T) {
	setRemoteTargetForTest(t, false)
	setRestartActionForTest(t, func() error {
		t.Fatal("the restart action must not run while the user is in a non-default state")
		return nil
	})

	h := newTestHome(t)
	resizeHome(h, 120, 45)
	target := armKilledInstance(t, h, "wedged")

	// Open the rail status filter from stateDefault, the way the `f` key does.
	model, _ := h.showRailFilterOverlay()
	hm := model.(*home)
	require.Equal(t, stateFilterRail, hm.state, "the rail filter must be open")
	require.NotNil(t, hm.selectionOverlay, "the filter overlay must be set")
	states := tree.RailStates()
	require.NotEmpty(t, states, "the filter must have at least one checkbox row")

	// Toggle the cursor row's checkbox (space), capturing before/after so the
	// preservation assertion is independent of the default filter state.
	before := hm.selectionOverlay.Checks()
	_, _ = hm.Update(tea.KeyMsg{Type: tea.KeySpace})
	afterToggle := hm.selectionOverlay.Checks()
	require.Len(t, afterToggle, len(before))
	require.NotEqual(t, before[0], afterToggle[0],
		"space must toggle the cursor row's checkbox while the filter is open")
	toggledShown := afterToggle[0]

	// The async kill comes back with the wedged-daemon error while the filter is
	// still open. Before the fix this flipped m.state to stateConfirm and stamped
	// a fresh confirmationOverlay for the daemon-restart offer, orphaning the
	// filter overlay and its edits.
	model, _ = hm.Update(instanceKilledMsg{target: target, err: wedgedKillResult()})
	hm = model.(*home)

	require.Equal(t, stateFilterRail, hm.state,
		"the wedged-daemon outcome must not pop a modal over the open filter — the user keeps their UI state")
	require.Nil(t, hm.confirmationOverlay,
		"the restart confirm must not be raised over a non-default state")
	require.NotNil(t, hm.selectionOverlay,
		"the filter overlay must remain open so the user can resume and submit their edits")
	preserved := hm.selectionOverlay.Checks()
	require.Len(t, preserved, len(before))
	require.Equal(t, afterToggle[0], preserved[0],
		"the toggled checkbox must be preserved (the in-progress filter edit was not discarded)")

	// The outcome is reported non-modally on the bar, the way the remote-target
	// and actionElsewhere arms already route it.
	assert.Contains(t, hm.errBox.FullError(), "could not be confirmed",
		"the wedged local daemon must fall through to the non-modal outcome-unknown notice")
	assert.Contains(t, hm.errBox.FullError(), "wedged",
		"the notice must name the session whose kill outcome is unknown")

	// The user can still complete the filter they were editing: Enter applies the
	// boxes. After submit the toggled rail state is reflected on the sidebar, so
	// the edit survived the async interruption.
	model, _ = hm.Update(tea.KeyMsg{Type: tea.KeyEnter})
	hm = model.(*home)
	require.Equal(t, stateDefault, hm.state, "Enter must close the filter overlay")
	require.Nil(t, hm.selectionOverlay, "Enter must nil the filter overlay on submit")
	require.Equal(t, toggledShown, hm.sidebar.RailStateShown(states[0]),
		"the toggled checkbox must be applied to the sidebar filter on submit")
}

// TestKillTimeout_RestartOfferDoesNotReplaceExistingConfirm locks the worst case
// on the same unguarded path: a live stateConfirm dialog — here a pending kill for
// a second session — being silently replaced by the daemon-restart offer. Before
// the fix confirmActionWithDetail overwrote m.confirmationOverlay (and its
// OnConfirm/OnCancel), so the user's next keypress answered the restart question
// and the destructive action they were confirming never ran. The fix leaves the
// existing dialog untouched and routes the wedged outcome to the non-modal bar
// notice instead; confirming afterwards still runs the user's intended action.
func TestKillTimeout_RestartOfferDoesNotReplaceExistingConfirm(t *testing.T) {
	setRemoteTargetForTest(t, false)
	setRestartActionForTest(t, func() error {
		t.Fatal("the restart action must not run over an already-open confirm dialog")
		return nil
	})

	h := newTestHome(t)
	resizeHome(h, 120, 45)
	// alpha's kill is the one that hangs against the wedged daemon; its async
	// instanceKilledMsg lands while the user is mid-confirming beta's kill.
	alphaTarget := armKilledInstance(t, h, "alpha")
	beta := newKillableInstance(t, "beta")
	h.store.AddInstance(beta)
	h.sidebar.SelectInstance(beta)
	require.Same(t, beta, h.sidebar.GetSelectedInstance(), "beta must be selectable for its kill dialog")

	// Open the kill confirmation for beta — stateConfirm with beta's dialog.
	model, _ := h.handleKill()
	hm := model.(*home)
	require.Equal(t, stateConfirm, hm.state, "the kill verb must open beta's confirmation")
	require.NotNil(t, hm.confirmationOverlay, "beta's kill dialog must be open")
	betaDialog := hm.confirmationOverlay
	dialogText := betaDialog.Render()
	require.Contains(t, dialogText, "beta", "the open dialog must be beta's kill confirmation")
	require.NotContains(t, dialogText, "Restart it?", "beta's kill dialog is not the daemon-restart offer")

	// alpha's wedged-kill result arrives while beta's confirm is still open. Before
	// the fix this replaced betaDialog with the restart offer (OnConfirm swapped to
	// a daemonRestartRequestedMsg), silently dropping beta's pending kill.
	model, _ = hm.Update(instanceKilledMsg{target: alphaTarget, err: wedgedKillResult()})
	hm = model.(*home)

	require.Equal(t, stateConfirm, hm.state,
		"the wedged-daemon outcome must not pop a modal over the open confirm — the user keeps their dialog")
	require.Same(t, betaDialog, hm.confirmationOverlay,
		"the existing confirmation overlay must not be replaced by the daemon-restart offer")
	assert.Contains(t, hm.confirmationOverlay.Render(), "beta",
		"the dialog still belongs to beta's kill, not the restart offer")
	assert.NotContains(t, hm.confirmationOverlay.Render(), "Restart it?",
		"the restart-offer text must not appear over the existing confirm")

	// The outcome is reported non-modally on the bar, naming alpha (the wedged
	// session), without disturbing beta's dialog.
	assert.Contains(t, hm.errBox.FullError(), "could not be confirmed",
		"alpha's wedged kill must fall through to the non-modal outcome-unknown notice")
	assert.Contains(t, hm.errBox.FullError(), "alpha",
		"the notice must name the session whose kill outcome is unknown")

	// Confirming still runs the user's intended action — beta's kill
	// (startKillMsg) — never the daemon restart (daemonRestartRequestedMsg).
	model, cmd := hm.handleStateConfirm(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	hm = model.(*home)
	require.Equal(t, stateDefault, hm.state, "confirming closes the dialog")
	require.NotNil(t, cmd, "the confirm must forward beta's kill action")
	forwarded := cmd()
	require.IsType(t, startKillMsg{}, forwarded,
		"confirming must run beta's kill, not the daemon restart")
}

// TestKillTimeout_RestartOfferDoesNotArmOverRecoveryOverlay locks the stateless
// recovery-overlay blind spot in the daemon-restart offer gate. The guard comment
// says the offer must not fire while "any other overlay owns the keyboard", but
// the full-screen recovery overlay (m.recovery, raised by showSessionRecovery on a
// prior async kill/archive/create/save failure) is a stateless modal: it owns the
// keyboard (beginUserInput consumes every key to dismiss it) yet never changes
// m.state. So the m.state == stateDefault gate alone passes while m.recovery is up,
// and confirmActionWithDetail arms the restart confirm (stateConfirm +
// confirmationOverlay) behind a View() that renders only the recovery screen — the
// dialog is invisible. The user's dismissal keystroke is consumed by beginUserInput
// (which dispatches nothing), so the hidden dialog survives; with m.recovery
// cleared, View() now paints it, and a reflexive follow-up key (Enter is aliased to
// the default confirm key 'y') confirms a daemon restart that drops running
// sessions. The fix requires m.recovery == nil alongside stateDefault, so the offer
// never arms over the recovery and the wedged outcome falls through to the existing
// non-modal outcome-unknown notice — exactly as the gate already does for every
// state-keyed non-default UI state (#8550).
//
// Reproduction, modeled on the existing #8550 regression locks: two mid-kill
// sessions; beta's kill completes first with a plain error that raises the recovery
// screen; alpha's kill then times out against the wedged LOCAL daemon while the
// recovery is up.
func TestKillTimeout_RestartOfferDoesNotArmOverRecoveryOverlay(t *testing.T) {
	setRemoteTargetForTest(t, false)
	restartCalled := false
	setRestartActionForTest(t, func() error {
		restartCalled = true
		t.Fatal("the restart action must never run while a recovery overlay is on screen or just dismissed")
		return nil
	})

	h := newTestHome(t)
	resizeHome(h, 120, 45) // roomy, so a confirm would render its full copy if armed
	alphaTarget := armKilledInstance(t, h, "alpha")
	beta := newKillableInstance(t, "beta")
	h.store.AddInstance(beta)
	betaTarget := captureSessionActionTarget(beta, h.repoID)
	require.Len(t, h.store.GetInstances(), 2)

	// Beta's kill comes back with a plain (non-unresponsive, non-unknown) error:
	// handleInstanceKilled routes it to showSessionRecovery, raising the
	// stateless full-screen recovery overlay. m.state stays stateDefault — the
	// exact condition the offer gate's m.state == stateDefault check cannot
	// distinguish from a truly idle UI.
	_, _ = h.Update(instanceKilledMsg{target: betaTarget, err: errors.New("daemon refused the kill")})
	require.NotNil(t, h.recovery, "the plain kill error must raise the recovery overlay")
	require.Equal(t, stateDefault, h.state, "recovery never changes m.state")
	require.Nil(t, h.confirmationOverlay, "raising recovery must not arm a confirm")

	// Alpha's kill times out against the wedged LOCAL daemon while the recovery
	// is up. Before the fix, the m.state == stateDefault gate passed (recovery
	// never changed it), confirmActionWithDetail armed the restart confirm
	// (m.state = stateConfirm, m.confirmationOverlay installed) behind a View()
	// that renders only the recovery screen.
	model, _ := h.Update(instanceKilledMsg{target: alphaTarget, err: wedgedKillResult()})
	hm := model.(*home)

	require.NotNil(t, hm.recovery, "the recovery overlay must stay up over the wedged outcome")
	require.NotEqual(t, stateConfirm, hm.state,
		"the restart confirm must not arm while the recovery overlay owns the keyboard")
	require.Nil(t, hm.confirmationOverlay,
		"the restart confirm overlay must not be installed behind the recovery screen")

	// View() short-circuits on m.recovery: the recovery text is rendered, and the
	// (now-not-)armed restart dialog is absent.
	view := hm.View()
	assert.Contains(t, ansi.Strip(view), "Cannot kill session",
		"the recovery screen must render over the wedged-kill outcome")
	assert.NotContains(t, ansi.Strip(view), "Restart it?",
		"the restart dialog must not appear behind the recovery screen")

	// The wedged outcome is reported non-modally on the bar, the way the
	// remote-target, actionElsewhere, and other non-default-state arms already
	// route it — naming alpha, the session whose kill outcome is unknown.
	assert.Contains(t, hm.errBox.FullError(), "could not be confirmed",
		"the wedged local daemon must fall through to the non-modal outcome-unknown notice")
	assert.Contains(t, hm.errBox.FullError(), "alpha",
		"the notice must name the session whose kill outcome is unknown")

	// Dismiss the recovery with a key press (the screen's named action).
	// beginUserInput consumes the key without dispatching. Before the fix this
	// left the armed stateConfirm dialog behind; with the fix m.state is still
	// stateDefault and no confirm overlay exists.
	model, _ = hm.Update(tea.KeyMsg{Type: tea.KeySpace})
	hm = model.(*home)
	require.Nil(t, hm.recovery, "a key press dismisses the recovery overlay")
	require.Equal(t, stateDefault, hm.state, "no confirm must survive the recovery dismissal")
	require.Nil(t, hm.confirmationOverlay, "no confirm overlay must surface after dismissal")

	// The follow-up key that, before the fix, would have confirmed the hidden
	// restart dialog: 'y' is the default confirm key (Enter is aliased to it for
	// un-escalated dialogs). With the dialog never armed this is a plain
	// default-state keypress; the restart must never dispatch.
	model, cmd := hm.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	hm = model.(*home)
	require.Equal(t, stateDefault, hm.state, "a default-state keypress must not arm a confirm")
	require.Nil(t, hm.confirmationOverlay, "the restart confirm must not surface post-dismissal")
	if cmd != nil {
		// Run any returned cmd the way bubbletea would, so a dispatched
		// daemonRestartRequestedMsg would reach the restart stub.
		if msg := cmd(); msg != nil {
			_, _ = h.Update(msg)
		}
	}
	assert.False(t, restartCalled, "the daemon restart must never run from a recovery dismissal + confirm key")
}
