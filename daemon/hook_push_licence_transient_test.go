package daemon

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
)

// hookPushLicenceForRoot is the daemon-side twin of the session-side
// hookUsesProvisionCmd gate. Both must classify and retry unanswered probes so
// the two cannot disagree when the mint's probe and the provision's independent
// resolve race — the bug where a transient git-probe failure was collapsed into
// a fabricated "not licensed" while the provision's own resolve succeeded
// milliseconds later.

// hookPushProbeUnanswered constructs the error shape the codebase classifies as
// "git never answered" — the same chain config.RepoFromPath produces when the
// child is killed or abandoned mid-read.
func hookPushProbeUnanswered(err string) error {
	return fmt.Errorf("%s: %w", err, config.ErrRepoProbeUnanswered)
}

// hookPushAnsweredFailure stands in for a resolved-but-invalid config: a real
// error that is NOT unanswered, so the probe must not retry it.
func hookPushAnsweredFailure(err string) error {
	return fmt.Errorf("%s", err)
}

func swapPushLicenceRetryBudget(t *testing.T, attempts int, pause time.Duration) {
	t.Helper()
	prevA, prevP := hookPushLicenceAttempts, hookPushLicenceRetryPause
	hookPushLicenceAttempts, hookPushLicenceRetryPause = attempts, pause
	t.Cleanup(func() { hookPushLicenceAttempts, hookPushLicenceRetryPause = prevA, prevP })
}

// TestHookPushLicenceForRoot_RetriesAnUnansweredProbeAndSucceeds: the first
// attempts go unanswered (transient load), the last succeeds — the retry loop
// must not fabricate false from the transient failures.
func TestHookPushLicenceForRoot_RetriesAnUnansweredProbeAndSucceeds(t *testing.T) {
	swapPushLicenceRetryBudget(t, 3, 0)

	prev := repoConfigFor
	t.Cleanup(func() { repoConfigFor = prev })

	calls := 0
	repoConfigFor = func(context.Context, string) (*config.ResolvedConfig, error) {
		calls++
		if calls < 3 {
			return nil, hookPushProbeUnanswered("git rev-parse timed out")
		}
		return &config.ResolvedConfig{Config: config.Config{
			HookCredentials: config.HookCredentialsConfig{Push: true},
		}}, nil
	}

	assert.True(t, hookPushLicenceForRoot(context.Background(), "/repo"), "the retry must surface the eventual answer")
	assert.Equal(t, 3, calls, "two unanswered attempts were retried before the third succeeded")
}

// TestHookPushLicenceForRoot_FailsClosedOnPersistentUnanswered: every attempt
// goes unanswered, so the function fails closed (a GitHub token must never be
// handed out without confirmed authorization) but the failure is classified
// and logged rather than collapsed into a bare "not licensed."
func TestHookPushLicenceForRoot_FailsClosedOnPersistentUnanswered(t *testing.T) {
	swapPushLicenceRetryBudget(t, 3, 0)

	prev := repoConfigFor
	t.Cleanup(func() { repoConfigFor = prev })

	calls := 0
	repoConfigFor = func(context.Context, string) (*config.ResolvedConfig, error) {
		calls++
		return nil, hookPushProbeUnanswered("git was killed")
	}

	assert.False(t, hookPushLicenceForRoot(context.Background(), "/repo"),
		"persistent unknown must fail closed — no token without confirmed authorization")
	assert.Equal(t, 3, calls, "the retry budget was exhausted")
}

// TestHookPushLicenceForRoot_AnsweredFailureIsFinal: a resolve that answers
// with a real error (not-a-repo, invalid config) is NOT retried — the answer is
// final and false is correct.
func TestHookPushLicenceForRoot_AnsweredFailureIsFinal(t *testing.T) {
	swapPushLicenceRetryBudget(t, 3, 0)

	prev := repoConfigFor
	t.Cleanup(func() { repoConfigFor = prev })

	calls := 0
	repoConfigFor = func(context.Context, string) (*config.ResolvedConfig, error) {
		calls++
		return nil, hookPushAnsweredFailure("not a git repository")
	}

	assert.False(t, hookPushLicenceForRoot(context.Background(), "/repo"))
	assert.Equal(t, 1, calls, "answered failures must not be retried")
}

// TestHookPushLicenceForRoot_AnsweredTrueOptInIsFinal: a resolved repo with
// hook_credentials.push = true returns true the first time — no retry needed.
func TestHookPushLicenceForRoot_AnsweredTrueOptInIsFinal(t *testing.T) {
	swapPushLicenceRetryBudget(t, 3, 0)

	prev := repoConfigFor
	t.Cleanup(func() { repoConfigFor = prev })

	calls := 0
	repoConfigFor = func(context.Context, string) (*config.ResolvedConfig, error) {
		calls++
		return &config.ResolvedConfig{Config: config.Config{
			HookCredentials: config.HookCredentialsConfig{Push: true},
		}}, nil
	}

	assert.True(t, hookPushLicenceForRoot(context.Background(), "/repo"))
	assert.Equal(t, 1, calls)
}

// TestHookPushLicenceForRoot_AnsweredFalseOptInIsFinal: a resolved repo with
// hook_credentials.push = false returns false the first time — no retry needed.
func TestHookPushLicenceForRoot_AnsweredFalseOptInIsFinal(t *testing.T) {
	swapPushLicenceRetryBudget(t, 3, 0)

	prev := repoConfigFor
	t.Cleanup(func() { repoConfigFor = prev })

	calls := 0
	repoConfigFor = func(context.Context, string) (*config.ResolvedConfig, error) {
		calls++
		return &config.ResolvedConfig{Config: config.Config{
			HookCredentials: config.HookCredentialsConfig{Push: false},
		}}, nil
	}

	assert.False(t, hookPushLicenceForRoot(context.Background(), "/repo"))
	assert.Equal(t, 1, calls)
}

// TestHookPushLicenceForRoot_EmptyRootIsFalseWithoutProbing: an empty root
// short-circuits without touching repoConfigFor, so no transient failure can
// arise there.
func TestHookPushLicenceForRoot_EmptyRootIsFalseWithoutProbing(t *testing.T) {
	swapPushLicenceRetryBudget(t, 3, 0)

	prev := repoConfigFor
	t.Cleanup(func() { repoConfigFor = prev })

	calls := 0
	repoConfigFor = func(context.Context, string) (*config.ResolvedConfig, error) {
		calls++
		return nil, nil
	}

	assert.False(t, hookPushLicenceForRoot(context.Background(), ""))
	assert.False(t, hookPushLicenceForRoot(context.Background(), "   "))
	assert.Equal(t, 0, calls, "an empty root must not probe")
}

// TestHookPushLicenceForRoot_UsesSameClassificationAsSession: the daemon-side
// gate must classify the same error class as the session-side gate. A
// context.DeadlineExceeded (which ResolveWentUnanswered also covers) must be
// retried, not collapsed into false.
func TestHookPushLicenceForRoot_UsesSameClassificationAsSession(t *testing.T) {
	swapPushLicenceRetryBudget(t, 3, 0)

	prev := repoConfigFor
	t.Cleanup(func() { repoConfigFor = prev })

	calls := 0
	repoConfigFor = func(context.Context, string) (*config.ResolvedConfig, error) {
		calls++
		if calls < 2 {
			return nil, context_DeadlineExceeded()
		}
		return &config.ResolvedConfig{Config: config.Config{
			HookCredentials: config.HookCredentialsConfig{Push: true},
		}}, nil
	}

	require.True(t, hookPushLicenceForRoot(context.Background(), "/repo"),
		"a deadline-exceeded probe is unanswered — it must be retried, not collapsed into false")
	assert.Equal(t, 2, calls)
}

// context_DeadlineExceeded returns a deadline-exceeded error for the test,
// named to avoid clashing with any existing helper.
func context_DeadlineExceeded() error {
	return fmt.Errorf("probe: %w", context.DeadlineExceeded)
}
