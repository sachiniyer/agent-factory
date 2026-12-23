package session

// HasUpdatedWithBaseline preserves the local tmux monitor's reattach-baseline
// signal for AgentServer.Snapshot. Backend.HasUpdated remains the compatibility
// projection for callers that only need changed/prompt/content.
func (b *LocalBackend) HasUpdatedWithBaseline(i *Instance) (updated bool, hasPrompt bool, content string, baseline bool) {
	i.mu.RLock()
	s := i.started
	ts := i.tmuxLocked()
	i.mu.RUnlock()

	if !s || ts == nil {
		return false, false, "", false
	}
	return ts.HasUpdatedWithBaselineExpectingTeardown(i.teardownExpected)
}

// HasUpdatedObserved additionally reports whether the probe actually captured
// the pane (#5221 review): a wedged/dead monitor and a failed capture-pane
// all collapse to the all-false observation, which bookkeeping that measures
// observed silence must not count. Only this backend can make the
// distinction, so localAgentServer consults it before falling back to the
// narrower contracts. The last return marks a changed capture that is only a
// daemon-driven resize's reflow — churn, not the agent's work (#7434).
func (b *LocalBackend) HasUpdatedObserved(i *Instance) (updated bool, hasPrompt bool, content string, baseline bool, captured bool, reflow bool) {
	i.mu.RLock()
	s := i.started
	ts := i.tmuxLocked()
	i.mu.RUnlock()

	if !s || ts == nil {
		return false, false, "", false, false, false
	}
	return ts.HasUpdatedObserved(i.teardownExpected)
}

// CaptureProvedLive reports whether the capture HasUpdatedObserved just took
// proved the session live, so the daemon's idle poll can skip its has-session
// (#6976).
func (b *LocalBackend) CaptureProvedLive(i *Instance) bool {
	i.mu.RLock()
	ts := i.tmuxLocked()
	i.mu.RUnlock()
	return ts != nil && ts.CaptureProvedLive()
}

// resetAgentBrokerCaptures is the single post-replacement hook for every local
// pane respawn. A handoff and a recovery both replace the process behind the
// same stable tab; retaining a broker capture from either old pane strands every
// existing and future subscriber on a silent read loop. replaced is the
// runtime verdict: a verified reattach to a surviving pane is NOT a
// replacement — the broker loop resets but the runtime generation and the
// wall claims pinned to it must stay, or a reattached runtime's unchanged
// banner re-mints the claim its own pane already retired (#6972, Codex).
func resetAgentBrokerCaptures(i *Instance, replaced bool) {
	if replaced {
		i.noteAgentRuntimeReplaced()
	}
	if as, ok := i.AgentServer().(*localAgentServer); ok {
		as.resetBrokerCaptures()
	}
}
