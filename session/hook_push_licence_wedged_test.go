package session

import (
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

// The session-side hook provision_cmd probe (hookUsesProvisionCmd) is the twin
// of the daemon-side hookPushLicenceForRoot gate; both must classify and retry
// so the two cannot disagree when the mint's probe and the provision's
// independent resolve race. Before the fix resolveHookRepoConfig's underlying
// resolveRepoConfig called the unbounded config.RepoFromPath/ResolveConfigForRepo
// under context.Background(), so a wedge blocked the first attempt forever and
// resolveHookProvisionCmd's retry never engaged. The bounded resolveHookRepoConfig
// clamps each attempt to hookProbeResolveBudget, turning the stall into
// context.DeadlineExceeded — which ResolveWentUnanswered classifies as
// unanswered, the same shape the daemon twin produces.

// reapHookWedgedShimChildren kills every pid a git shim recorded in pidFile.
// The wedged shim deliberately backgrounds a sleep that outlives the killed
// shim shell — exec.CommandContext kills only the direct child, never the
// shell's own children — so without this a -count=N run leaks sleeps on a shared
// machine (#3594 review discipline; mirrors config/repo_waitdelay_test.go).
func reapHookWedgedShimChildren(t *testing.T, pidFile string) {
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

// installHookWedgedGitShim puts a git shim first on PATH that backgrounds a sleep
// and waits, so the shim (and its inherited stdout pipe) never completes on its
// own: a git wedged on a stale mount under context.Background() never returns.
// The sleep's pid is recorded for reaping.
func installHookWedgedGitShim(t *testing.T, pidFile string) {
	t.Helper()
	binDir := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\nsleep 30 &\necho $! >> '%s'\nwait\n", pidFile)
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestResolveHookRepoConfig_AWedgedGitReturnsBeforeThePerAttemptBudget is the
// seam-level regression for the session twin: the bounded resolver must turn a
// wedged git into a classified deadline failure rather than hanging forever.
func TestResolveHookRepoConfig_AWedgedGitReturnsBeforeThePerAttemptBudget(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "wedged.pids")
	reapHookWedgedShimChildren(t, pidFile)
	installHookWedgedGitShim(t, pidFile)

	prev := hookProbeResolveBudget
	hookProbeResolveBudget = 400 * time.Millisecond
	t.Cleanup(func() { hookProbeResolveBudget = prev })

	done := make(chan error, 1)
	go func() {
		_, err := resolveHookRepoConfig(t.TempDir())
		done <- err
	}()
	select {
	case err := <-done:
		require.Error(t, err, "a wedged git must return a deadline error, not hang")
		assert.True(t, config.ResolveWentUnanswered(err),
			"the deadline failure must be classified as unanswered so resolveHookProvisionCmd's retry loop engages, got: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("resolveHookRepoConfig still blocked after 15s with a wedged git — the per-attempt budget did not bound it")
	}
}

// TestHookUsesProvisionCmd_AWedgedGitDegradesLoudlyWithinABoundedTime is the
// whole-gate regression for the session twin: under a wedged git the probe must
// exhaust its retry budget and return an error — so mintForProvision can
// degrade loudly (the silence the feature exists to prevent) — within a bounded
// time, rather than blocking the provision forever. Uses the REAL
// hookUsesProvisionCmd (not a stub) so the bounded resolveHookRepoConfig path
// runs end to end.
func TestHookUsesProvisionCmd_AWedgedGitDegradesLoudlyWithinABoundedTime(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "wedged.pids")
	reapHookWedgedShimChildren(t, pidFile)
	installHookWedgedGitShim(t, pidFile)

	// Tight budget + 2 attempts keeps the gate fast while still exercising the
	// retry path: the first attempt times out, is classified unanswered, and is
	// retried; the second times out too and the probe returns its
	// unresolved-probe error.
	prevBudget, prevAtt, prevPause := hookProbeResolveBudget, hookProbeAttempts, hookProbeRetryPause
	hookProbeResolveBudget = 300 * time.Millisecond
	hookProbeAttempts = 2
	hookProbeRetryPause = 10 * time.Millisecond
	t.Cleanup(func() {
		hookProbeResolveBudget = prevBudget
		hookProbeAttempts = prevAtt
		hookProbeRetryPause = prevPause
	})

	start := time.Now()
	type result struct {
		uses bool
		err  error
	}
	done := make(chan result, 1)
	go func() {
		uses, err := hookUsesProvisionCmd(t.TempDir())
		done <- result{uses, err}
	}()
	select {
	case got := <-done:
		elapsed := time.Since(start)
		assert.False(t, got.uses,
			"a wedged git must not fabricate a provision_cmd answer — it must degrade to unknown")
		require.Error(t, got.err, "a persistent unanswered probe must surface its error so mintForProvision degrades loudly")
		assert.ErrorIs(t, got.err, config.ErrRepoProbeUnanswered,
			"the returned error must carry the unanswered sentinel, the shape resolveHookProvisionCmd surfaces")
		// Two ~300ms attempts plus a 10ms pause plus each attempt's WaitDelay
		// pipe drain (a small, deadline-derived allowance). Comfortably under a
		// second; the guard proves the gate did not hang.
		assert.Less(t, elapsed, 5*time.Second,
			"the probe must return within a bounded time, not hang — the retry loop exhausted the budget in %v", elapsed)
	case <-time.After(20 * time.Second):
		t.Fatal("hookUsesProvisionCmd still blocked after 20s with a wedged git — the twin hang is not fixed")
	}
}
