package daemon

import (
	"context"
	"fmt"
	"io/fs"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
)

// hookPushLicenceForRoot is the daemon-side twin of the session-side
// hookUsesProvisionCmd gate. Both must classify and retry every resolve error
// so the two cannot disagree when the mint's probe and the provision's
// independent resolve race — the bug where a transient git-probe failure was
// collapsed into a fabricated "not licensed" while the provision's own resolve
// succeeded milliseconds later.

// hookPushProbeUnanswered constructs the error shape the codebase classifies as
// "git never answered" — the same chain config.RepoFromPath produces when the
// child is killed or abandoned mid-read.
func hookPushProbeUnanswered(err string) error {
	return fmt.Errorf("%s: %w", err, config.ErrRepoProbeUnanswered)
}

// hookPushAnsweredFailure stands in for a resolved-but-invalid config: a real
// error that is NOT unanswered (config.ResolveWentUnanswered returns false for
// it). The fix retries every error class, so this is now retried and fails
// closed like any other.
func hookPushAnsweredFailure(err string) error {
	return fmt.Errorf("%s", err)
}

// hookPushProbeTransientFsError constructs the raw *fs.PathError shape that
// escapes from the in-repo/global/legacy config readers and checkout-marker
// reads when the filesystem fails transiently (EMFILE/ENFILE/EIO). It does
// not carry config.ErrRepoProbeUnanswered, so the previous classification
// treated it as an answered verdict about the path — the bug.
func hookPushProbeTransientFsError(msg string) error {
	return fmt.Errorf("%s: %w", msg, &fs.PathError{
		Op: "read", Path: "/repo/.agent-factory/config.toml", Err: syscall.EIO,
	})
}

// hookPushProbeTransientGitExit constructs the shape a git child produces when
// it completes with a nonzero exit for a transient infrastructure reason (EIO
// inside git). config.probeWentUnanswered classifies a completed nonzero exit
// as "answered" (git ran, diagnosed, exited), so the error does not carry
// config.ErrRepoProbeUnanswered — but the exit proves nothing about the path
// if the failure was environmental.
func hookPushProbeTransientGitExit(msg string) error {
	err := exec.Command("false").Run()
	if err == nil {
		panic("false did not exit nonzero")
	}
	return fmt.Errorf("%s: %w", msg, err)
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

// TestHookPushLicenceForRoot_RetriesEveryFailureBeforeFailingClosed: a resolve
// that fails with any error — including an "answered" failure shape like
// not-a-repo or invalid-config — is retried within the budget and fails
// closed, so a transient environmental failure is not fabricated as a final
// "not licensed" verdict on the first try. The previous implementation
// treated non-unanswered errors as final verdicts about the path (returning
// false on attempt 1), but the "answered" class also held transient
// environmental failures that prove nothing about the hook push licence.
func TestHookPushLicenceForRoot_RetriesEveryFailureBeforeFailingClosed(t *testing.T) {
	swapPushLicenceRetryBudget(t, 3, 0)

	prev := repoConfigFor
	t.Cleanup(func() { repoConfigFor = prev })

	calls := 0
	probeErr := hookPushAnsweredFailure("not a git repository")
	repoConfigFor = func(context.Context, string) (*config.ResolvedConfig, error) {
		calls++
		return nil, probeErr
	}

	assert.False(t, hookPushLicenceForRoot(context.Background(), "/repo"),
		"a failure must fail closed — no token without confirmed authorization")
	assert.Equal(t, 3, calls, "every failure must be retried within the budget, not just unanswered")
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
// context.DeadlineExceeded (which ResolveWentUnanswered also covers) is
// retried like every other error, not collapsed into false.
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

// TestHookPushLicenceForRoot_RetriesATransientFsErrorAndSucceeds: the core
// regression. A raw *fs.PathError (EIO reading the in-repo config) does NOT
// carry config.ErrRepoProbeUnanswered, so the previous classification treated
// it as an answered verdict about the path and fabricated false on the first
// try — collapsing the provision-time clone into an unauthenticated fetch
// while the session-side twin's probe of the same repo succeeded. The fix
// retries every error, so a transient fs failure is retried within the budget
// and the eventual answer is surfaced.
func TestHookPushLicenceForRoot_RetriesATransientFsErrorAndSucceeds(t *testing.T) {
	swapPushLicenceRetryBudget(t, 3, 0)

	prev := repoConfigFor
	t.Cleanup(func() { repoConfigFor = prev })

	calls := 0
	resolve := func(context.Context, string) (*config.ResolvedConfig, error) {
		calls++
		if calls < 3 {
			return nil, hookPushProbeTransientFsError("failed to read in-repo config")
		}
		return &config.ResolvedConfig{Config: config.Config{
			HookCredentials: config.HookCredentialsConfig{Push: true},
		}}, nil
	}
	repoConfigFor = resolve

	assert.True(t, hookPushLicenceForRoot(context.Background(), "/repo"),
		"the retry must surface the eventual answer, not the transient failure")
	assert.Equal(t, 3, calls, "two transient fs failures were retried before the third succeeded")
}

// TestHookPushLicenceForRoot_FailsClosedOnATransientFsError: a persistent
// transient *fs.PathError (EIO) is retried within the budget and fails closed
// after exhaustion — never fabricated as a silent "not licensed" on the first
// try. The error does NOT carry config.ErrRepoProbeUnanswered, proving the
// previous classification fell into exactly the gap the bug describes.
func TestHookPushLicenceForRoot_FailsClosedOnATransientFsError(t *testing.T) {
	swapPushLicenceRetryBudget(t, 3, 0)

	prev := repoConfigFor
	t.Cleanup(func() { repoConfigFor = prev })

	calls := 0
	probeErr := hookPushProbeTransientFsError("failed to read in-repo config")
	repoConfigFor = func(context.Context, string) (*config.ResolvedConfig, error) {
		calls++
		return nil, probeErr
	}

	assert.False(t, hookPushLicenceForRoot(context.Background(), "/repo"),
		"a transient fs failure must fail closed — no token without confirmed authorization")
	assert.Equal(t, 3, calls, "a transient fs error must be retried within the budget, not treated as answered-final")
	assert.False(t, config.ResolveWentUnanswered(probeErr),
		"the probe error must NOT be classified unanswered — this is the gap the previous classification fell into")
}

// TestHookPushLicenceForRoot_FailsClosedOnATransientGitExit: a git child that
// completes with a nonzero exit (here standing in for a transient EIO inside
// git) is classified as "answered" by config.probeWentUnanswered, so it does
// NOT carry config.ErrRepoProbeUnanswered. The previous classification treated
// it as a final verdict, but a transient nonzero exit proves nothing about the
// path. The fix retries every error and fails closed after exhaustion.
func TestHookPushLicenceForRoot_FailsClosedOnATransientGitExit(t *testing.T) {
	swapPushLicenceRetryBudget(t, 3, 0)

	prev := repoConfigFor
	t.Cleanup(func() { repoConfigFor = prev })

	calls := 0
	probeErr := hookPushProbeTransientGitExit("failed to get git repo root")
	repoConfigFor = func(context.Context, string) (*config.ResolvedConfig, error) {
		calls++
		return nil, probeErr
	}

	assert.False(t, hookPushLicenceForRoot(context.Background(), "/repo"),
		"a transient git exit must fail closed — no token without confirmed authorization")
	assert.Equal(t, 3, calls, "a transient git exit must be retried within the budget, not treated as answered-final")
	assert.False(t, config.ResolveWentUnanswered(probeErr),
		"the probe error must NOT be classified unanswered — this is the gap the previous classification fell into")
}
