package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
)

// The hook push-credential gate hangs forever when the repo-config resolve it
// depends on runs under context.Background(): a git wedged on a stalled mount
// never returns, so the classify-and-retry loop in hookPushLicenceForRoot never
// engages (it only classifies errors a call RETURNS). These tests drive the
// REAL repoConfigFor — the seam the loop calls, not a stub — against a wedged
// git shim on PATH, the same shape config/repo_waitdelay_test.go's
// TestRepoProbeWaitDelayDoesNotRescueAWedgedGit pins for the bounded helpers
// themselves. They assert the per-attempt budget turns the stall into a
// classified deadline failure and the gate fails closed within a bounded time
// rather than blocking with no refusal and no log line.

// reapWedgedGitShimChildren kills every pid a git shim recorded in pidFile. The
// shim deliberately backgrounds a sleep that outlives the killed shim shell —
// exec.CommandContext kills only the direct child, never the shell's own
// children — so without this a -count=N run leaks sleeps on a shared machine
// (#3594 review discipline; mirrors config/repo_waitdelay_test.go's
// reapShimChildren).
func reapWedgedGitShimChildren(t *testing.T, pidFile string) {
	t.Helper()
	t.Cleanup(func() {
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		for _, field := range strings.Fields(string(raw)) {
			if pid, convErr := strconv.Atoi(field); convErr == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
}

// installWedgedGitShim puts a git shim first on PATH that backgrounds a sleep
// and waits, so the shim process (and its inherited stdout pipe) never completes
// on its own: a git wedged on a stale mount under context.Background() never
// returns. The sleep's pid is recorded for reaping. The real PATH stays behind
// the shim so the shim's own /bin/sh utilities still resolve.
func installWedgedGitShim(t *testing.T, pidFile string) {
	t.Helper()
	binDir := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\nsleep 30 &\necho $! >> '%s'\nwait\n", pidFile)
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestRepoConfigFor_AWedgedGitReturnsBeforeThePerAttemptBudget is the seam-level
// regression for the hang. Before the fix repoConfigFor called the unbounded
// config.RepoFromPath/ResolveConfigForRepo, so a wedged git blocked the first
// attempt forever. The bounded variants now clamp each attempt to
// hookRepoProbeBudget, turning the stall into context.DeadlineExceeded — which
// ResolveWentUnanswered classifies as unanswered, exactly the shape the retry
// loop handles.
func TestRepoConfigFor_AWedgedGitReturnsBeforeThePerAttemptBudget(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "wedged.pids")
	reapWedgedGitShimChildren(t, pidFile)
	installWedgedGitShim(t, pidFile)

	// A tight budget keeps the test fast; repoConfigFor clamps to it via
	// context.WithTimeout.
	prev := hookRepoProbeBudget
	hookRepoProbeBudget = 400 * time.Millisecond
	t.Cleanup(func() { hookRepoProbeBudget = prev })

	done := make(chan error, 1)
	go func() {
		_, err := repoConfigFor(context.Background(), t.TempDir())
		done <- err
	}()
	select {
	case err := <-done:
		require.Error(t, err, "a wedged git must return a deadline error, not hang")
		assert.True(t, config.ResolveWentUnanswered(err),
			"the deadline failure must be classified as unanswered so the retry loop engages, got: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("repoConfigFor still blocked after 15s with a wedged git — the per-attempt budget did not bound it")
	}
}

// TestHookPushLicenceForRoot_AWedgedGitFailsClosedWithinABoundedTime is the whole
// gate regression: under a wedged git the gate must exhaust its retry budget and
// fail closed — a GitHub token must never be handed out without confirmed
// authorization — within a bounded time, rather than blocking forever with no
// refusal and no log line. This is the exact shape the #8435 retry loop was
// added to guarantee, and the shape the unbounded repoConfigFor defeated.
func TestHookPushLicenceForRoot_AWedgedGitFailsClosedWithinABoundedTime(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "wedged.pids")
	reapWedgedGitShimChildren(t, pidFile)
	installWedgedGitShim(t, pidFile)

	// Tight budget + 2 attempts keeps the gate fast while still exercising the
	// retry path: the first attempt times out, is classified unanswered, and is
	// retried; the second times out too and the gate fails closed with its
	// operator-visible warning.
	prevBudget, prevAtt, prevPause := hookRepoProbeBudget, hookPushLicenceAttempts, hookPushLicenceRetryPause
	hookRepoProbeBudget = 300 * time.Millisecond
	hookPushLicenceAttempts = 2
	hookPushLicenceRetryPause = 10 * time.Millisecond
	t.Cleanup(func() {
		hookRepoProbeBudget = prevBudget
		hookPushLicenceAttempts = prevAtt
		hookPushLicenceRetryPause = prevPause
	})

	start := time.Now()
	done := make(chan bool, 1)
	go func() { done <- hookPushLicenceForRoot(context.Background(), t.TempDir()) }()
	select {
	case licensed := <-done:
		elapsed := time.Since(start)
		assert.False(t, licensed,
			"a wedged git must fail closed — no token without confirmed authorization")
		// Two ~300ms attempts plus a 10ms pause plus the WaitDelay drain each
		// attempt's pipe (a small, deadline-derived allowance). Comfortably
		// under a second under the budget; the guard exists to prove it did
		// not hang, not to time the happy path.
		assert.Less(t, elapsed, 5*time.Second,
			"the gate must return within a bounded time, not hang — the retry loop exhausted the budget in %v", elapsed)
	case <-time.After(20 * time.Second):
		t.Fatal("hookPushLicenceForRoot still blocked after 20s with a wedged git — the hang is not fixed")
	}
}

// TestHookPushLicenceForRoot_TheCallerContextIsHonoured verifies the per-attempt
// budget is not the ONLY thing that bounds a probe: the caller's own context is
// threaded into repoConfigFor, so a request cancelled by a client disconnect
// or a provision-time teardown breaks an in-flight probe even before the budget
// elapses. The stub blocks until ctx is done — the shape a wedged git or a
// cancelled request produces — and the gate must return promptly after the
// cancel rather than waiting for the per-attempt budget on every attempt.
func TestHookPushLicenceForRoot_TheCallerContextIsHonoured(t *testing.T) {
	prev := repoConfigFor
	t.Cleanup(func() { repoConfigFor = prev })

	// retryPause=0 so the loop accrues no sleep between the fast-cancelled
	// attempts after the cancel lands.
	swapPushLicenceRetryBudget(t, 5, 0)
	// A budget far larger than the cancel delay, so a prompt return proves the
	// cancel — not the budget — ended it.
	prevBudget := hookRepoProbeBudget
	hookRepoProbeBudget = 5 * time.Second
	t.Cleanup(func() { hookRepoProbeBudget = prevBudget })

	repoConfigFor = func(ctx context.Context, _ string) (*config.ResolvedConfig, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	done := make(chan bool, 1)
	go func() { done <- hookPushLicenceForRoot(ctx, "/repo") }()
	select {
	case licensed := <-done:
		elapsed := time.Since(start)
		assert.False(t, licensed, "a cancelled probe must fail closed")
		assert.Less(t, elapsed, 500*time.Millisecond,
			"the caller context must be honoured: cancel unblocks the in-flight probe promptly, not after the per-attempt budget, got %v", elapsed)
	case <-time.After(10 * time.Second):
		t.Fatal("a cancelled context did not break the in-flight probe — the caller context is not honoured")
	}
}
