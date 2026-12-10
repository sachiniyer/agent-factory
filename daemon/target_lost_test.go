package daemon

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The #8150 refusal classification, pinned against the REAL refusal producers
// rather than copied strings — the same contract notattempted_marker_test.go
// enforces for its marker, at the other end of the wire: net/rpc flattens the
// refusal to its text, so the classifier is a phrase match and only the
// Lost/Dead wordings count toward a task's target-lost run.
func TestIsTargetNotLiveErrMatchesTheLostAndDeadRefusals(t *testing.T) {
	require.True(t, isTargetNotLiveErr(promptTargetLivenessError("captain", session.LiveLost)))
	require.True(t, isTargetNotLiveErr(promptTargetLivenessError("captain", session.LiveDead)))

	// The flattened form is what actually comes back over the control socket.
	flat := errors.New(promptTargetLivenessError("captain", session.LiveLost).Error())
	require.True(t, isTargetNotLiveErr(flat))

	// Every other refusal wording stays out of the count: Archived has its own
	// recovery verb, the stale-Ready refusal converts on the next status pass,
	// and a usage-limit park is a live session.
	require.False(t, isTargetNotLiveErr(promptTargetLivenessError("captain", session.LiveArchived)))
	require.False(t, isTargetNotLiveErr(sessionNotRunningPromptRefusal("captain")))
	require.False(t, isTargetNotLiveErr(taskPromptTargetLivenessError("captain", session.LiveLimitReached, true)))
	require.False(t, isTargetNotLiveErr(errors.New("failed to send prompt: i/o timeout")))
	require.False(t, isTargetNotLiveErr(nil))
}

// The marked refusal keeps the notAttempted tag through its extra wrap, so the
// watch paths still refund the rate slot while the cron defer sees the mark.
func TestTargetLostMarkedErrorPreservesTheChains(t *testing.T) {
	inner := notAttempted(fmt.Errorf("failed to deliver prompt to target session %q: %w",
		"captain", promptTargetLivenessError("captain", session.LiveLost)))
	err := &targetLostMarkedError{err: inner}
	assert.True(t, isTargetLostMarkedErr(err))
	assert.True(t, errors.Is(err, errNotAttempted))
	assert.True(t, isTargetNotLiveErr(err), "the refusal text must still classify inside its wraps")
	assert.False(t, isTargetLostMarkedErr(inner))
	assert.False(t, isTargetLostMarkedErr(nil))
}

// A latched terminal overlay ("stopped", "errored: ...") hides the row's
// freshly stamped "target-lost" on daemon-backed listings; the publication
// hook retires it so the marker shows (#8150, Codex P2).
func TestPublishTargetLostMarkRetiresTheTerminalOverlay(t *testing.T) {
	w := &taskWatcher{taskID: "f9a0b1c2"}
	w.terminalStatus = "stopped"
	w.publishTargetLostMark()
	assert.Empty(t, w.terminalStatus)
}

// The backoff refusal answers both its own sentinel and errNotAttempted — a
// gated attempt provably delivered nothing — and carries the window's end.
func TestTargetBackedOffErrorIsAndCarriesNext(t *testing.T) {
	next := time.Date(2026, time.October, 27, 12, 30, 0, 0, time.UTC)
	err := &targetBackedOffError{next: next}
	assert.True(t, errors.Is(err, errTargetBackedOff))
	assert.True(t, errors.Is(err, errNotAttempted), "a gated attempt must refund its rate slot")
	assert.Contains(t, err.Error(), "2026-10-27T12:30:00Z")
	var as *targetBackedOffError
	require.True(t, errors.As(err, &as))
	assert.Equal(t, next, as.next)
}
