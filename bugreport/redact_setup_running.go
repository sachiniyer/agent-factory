package bugreport

import "github.com/sachiniyer/agent-factory/session"

// redactSetupRunning marks each output line of a running off-box setup
// (#5571 W2.6): the lines quote the hook's own output, user-chosen text that
// can hold tokens and paths. The count and the start time survive for triage.
// It returns a copy, never writing through to the caller's row.
func redactSetupRunning(r *session.SetupRunningData) *session.SetupRunningData {
	if r == nil {
		return nil
	}
	out := &session.SetupRunningData{Since: r.Since, Output: make([]string, len(r.Output))}
	for i := range out.Output {
		out.Output[i] = redactedMarker
	}
	return out
}
