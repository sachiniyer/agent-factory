package session

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// TestAccountSwapSkipsAConclusivelyClosedProcessTabAfterAnUnansweredRestoreRebind
// is the end-to-end repro of the bug's reachable sequence at the session-package
// logic level: swap 1 conclusively stops a running process tab (latching
// ClosedConclusively); the swap's respawn re-runs setupTabs, and the process
// tab's restore probe goes UNANSWERED (a wedged has-session, the shape
// restoreProcessTab's !known branch handles); swap 2 then runs stopForAccountSwap
// again. With the fix the unaddressed rebind (ReattachOnly(dir, false)) preserves
// the latched ClosedConclusively, so swap 2's skip guard fires and the already-dead
// tab is skipped. Without the fix the rebind clears the latch, swap 2 reads the
// conclusively-closed tab as "vanished unobserved", the close runs blind, and the
// ENTIRE swap refuses with ErrAccountSwapAgentTeardownBlind — fencing recovery
// off for the daemon's lifetime.
//
// This combines the two halves the existing pin tests isolated — a conclusive
// close that latches the proof (TestCloseAndWaitForPaneExit_ConclusiveNonBlindLatchesClosedConclusively)
// and a non-inert process tab that refuses on a blind close
// (TestAccountSwapStillRefusesARunningProcessTabThatVanishesUnobserved) — across
// the unanswered rebind the #4506 merge inserted between them.
func TestAccountSwapSkipsAConclusivelyClosedProcessTabAfterAnUnansweredRestoreRebind(t *testing.T) {
	name := scopeAgent + "__watch"
	m := newTmuxModel(t, scopeAgent, name)
	inst := swapInstance(t, m, processRow("watch", "work"))
	require.NoError(t, (&LocalBackend{}).setupTabs(inst))
	watchTmux := tabByID(t, inst, "watch").tmux
	require.True(t, m.alive[name], "the process tab is running before the swap")
	require.False(t, watchTmux.ClosedConclusively(), "no close has run yet")

	// Swap 1: stop the running process tab conclusively. A running pane's
	// non-blind close latches ClosedConclusively — the proof the next swap's
	// stop pass needs to skip this already-dead tab (#703b4a70).
	require.NoError(t, inst.StopForAccountSwap(), "swap 1 stops the running tabs")
	require.False(t, m.alive[name], "swap 1 killed the process tab's session")
	require.True(t, watchTmux.ClosedConclusively(),
		"swap 1's conclusive non-blind close latches the proof the fix preserves")

	// The swap's respawn runs setupTabs again. The process tab's restore probe
	// goes UNANSWERED — a wedged has-session seconds after the agent's own
	// spawn probes all answered — the exact shape restoreProcessTab's !known
	// branch handles. Without the fix ReattachOnly(dir, false) clears the
	// latched proof; with the fix it is preserved (the rebind claims no
	// liveness, so the proof it never invalidated survives).
	previousProbe := probeRestoredTabSession
	probeRestoredTabSession = func(session *tmux.TmuxSession) (bool, bool) {
		if session == watchTmux {
			return false, false // unanswered: a wedged has-session
		}
		return session.ProbeSession()
	}
	t.Cleanup(func() { probeRestoredTabSession = previousProbe })
	require.NoError(t, (&LocalBackend{}).setupTabs(inst), "the respawn's setupTabs pass rebinds the process tab")
	// Soft assertion so the test continues to swap 2 and demonstrates the
	// user-visible refusal on baseline: without the fix the latch is cleared
	// here AND swap 2 below refuses with ErrAccountSwapAgentTeardownBlind.
	assert.True(t, watchTmux.ClosedConclusively(),
		"an unanswered rebind must preserve the conclusive-close proof — the fix; without it swap 2 below refuses")
	watch := tabByID(t, inst, "watch")
	assert.False(t, watch.inert, "unproven absence must not make the tab inert")

	// The swap's respawn brought the agent tab back up before setupTabs ran
	// (respawnWithConversation re-spawns the agent panes, then setupTabs restores
	// siblings). Model that post-respawn state so swap 2's stop pass reaches the
	// process tab instead of refusing on an already-dead agent tab.
	m.mu.Lock()
	m.alive[scopeAgent] = true
	m.mu.Unlock()

	// Swap 2 on the same instance. With the fix, stopForAccountSwap's skip guard
	// fires: ClosedConclusivelyAndStillAbsent re-proves the gone process tab's
	// session absent and the tab is skipped. Without the fix the latch was
	// cleared and the already-dead process tab reads as "vanished unobserved",
	// the close runs blind, and the swap refuses with
	// ErrAccountSwapAgentTeardownBlind — fencing recovery off for the daemon's
	// lifetime (MarkStartupStateUnknown; accountSwapResumeEligible=false).
	require.NoError(t, inst.StopForAccountSwap(),
		"swap 2 must skip the conclusively-closed process tab, not refuse with ErrAccountSwapAgentTeardownBlind")
}
