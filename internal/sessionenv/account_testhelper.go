package sessionenv

// RosterUnprovenAgentForTest puts agent on the account roster WITHOUT a launch
// proof — the registration-only state no real agent is in today, and the state
// gemini occupied between #3609 (rostered) and #3639 (launch-proven).
//
// It exists so a surface that reports accountEntry from OUTSIDE this package —
// the CLI's `af accounts add --json`, the daemon's register/list routes — can
// exercise the registration-only branch without waiting for a real agent to be
// admitted without a proof. The sessionenv tests reach the same state by
// mutating accountConfigVars directly (rosterAnUnprovenAgent); that helper is
// unexported, and an external test binary cannot see it, so this is the seam.
//
// It returns a restore func that removes the agent from the roster, so a test
// that rosters one does not leak it into the next case in the same binary. The
// follow-up map is set too, so AccountRegistrationOnly_NamesItsFollowUp cannot
// fail on a test-registered agent in the same binary.
//
// Panics if agent is already on the roster: a test that reuses a real agent
// name would silently mask the real agent's launch proof, which is the one
// outcome this seam exists to avoid.
func RosterUnprovenAgentForTest(agent, configVar, followUp string) func() {
	if _, exists := accountConfigVars[agent]; exists {
		panic("RosterUnprovenAgentForTest: " + agent + " is already on the account roster; pick a name no real agent uses")
	}
	accountConfigVars[agent] = configVar
	if followUp != "" {
		accountLaunchProofFollowUps[agent] = followUp
	}
	return func() {
		delete(accountConfigVars, agent)
		delete(accountLaunchProofFollowUps, agent)
	}
}
