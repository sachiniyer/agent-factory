package session

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// This file holds the external-SIGKILL regression tests for hookProvisioner.reap —
// the classification arm the #2529 fix left uncovered: a delete_cmd killed by a
// signal from OUTSIDE the daemon's own deadline (the host OOM killer, a cgroup
// eviction, or an operator's `kill`) is the same "proof of NOTHING" as a timeout
// and must route to the unknown-state, no-latch class. The helpers and tests here
// share the seam-based fixtures in backend_hook_reap_test.go (same package).

// reapAndExternallyKill runs reap in a goroutine, waits for delete_cmd to spawn and
// record its PID, then SIGKILLs the PROCESS from OUTSIDE the daemon — simulating
// the host OOM killer, a cgroup eviction, or an operator's `kill`/`pkill`. It
// returns the reap error and cleans up the orphaned sleep child the SIGKILLed
// script left behind.
//
// This is the provenance the #2529 fix's timeout arm does NOT cover: the daemon's
// own context deadline has NOT fired (hookDeleteTimeout is generous, and the kill
// lands long before it), so ctx.Err() is nil and runHookScriptUnder's deadline
// wrap does not fire. The bare *exec.ExitError ("signal: killed") reaches reap's
// classification unadorned — exactly the path the new arm catches.
func reapAndExternallyKill(t *testing.T, p *hookProvisioner, pidFile string) error {
	t.Helper()
	// Clear any stale PID from a prior invocation so the wait below proves THIS
	// delete_cmd spawned. The previous invocation's bash is already dead (its
	// reap already returned), so only an orphaned `sleep` is left — and it
	// never rewrites the PID file.
	_ = os.Remove(pidFile)

	done := make(chan error, 1)
	go func() { done <- p.reap() }()

	var pid int
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(pidFile)
		if err != nil || len(data) == 0 {
			return false
		}
		_, err = fmt.Sscan(strings.TrimSpace(string(data)), &pid)
		return err == nil && pid > 0
	}, 10*time.Second, 5*time.Millisecond,
		"delete_cmd never recorded its PID; it may have been killed before writing it")

	// THE EXTERNAL SIGKILL — exactly what an OOM killer / operator kill does.
	// Not the daemon's Cancel (which only fires on a tripped context), so
	// runHookScriptUnder's deadline wrap never attaches context.DeadlineExceeded
	// to the result. The reap gets a bare "signal: killed".
	require.NoError(t, syscall.Kill(pid, syscall.SIGKILL),
		"external SIGKILL of delete_cmd (pid %d) failed", pid)

	select {
	case err := <-done:
		cleanupExternalKillGroup(t, pid)
		return err
	case <-time.After(20 * time.Second):
		cleanupExternalKillGroup(t, pid)
		t.Fatal("reap hung after external SIGKILL of delete_cmd")
		return nil
	}
}

// cleanupExternalKillGroup SIGKILLs the process group the SIGKILLed delete_cmd led
// — Setpgid made the bash PID the group ID, so kill(-pid) reaches the foreground
// `sleep` child that survived the bash SIGKILL and is now orphaned under init. Run
// immediately — while the orphan is still alive and the group is provably ours —
// and not in t.Cleanup, where a recycled pgid could target an unrelated process
// group. ReapGroupOrphans is belt-and-braces for any member the group-kill missed;
// on Darwin it is a no-op and the kill alone suffices (PID 1 reaps the corpse).
func cleanupExternalKillGroup(t *testing.T, pid int) {
	t.Helper()
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	testguard.ReapGroupOrphans(t, pid)
}

// TestHookReapExternalSignalDeathIsUnknownState is the external-SIGKILL regression:
// a delete_cmd killed by a signal from OUTSIDE the daemon's own deadline — the host
// OOM killer, a cgroup eviction, or an operator's `kill` — is the same "proof of
// NOTHING" as a timeout (covered by TestHookReapTimeoutIsUnknownState): the remote
// workspace may still be running, so the reap error must wrap ErrWorkspaceStateUnknown
// so deleteSessionRecord RETAINS the record, and the latch must stay unset so the
// kill-retry loop re-runs delete_cmd rather than serving a cached non-unknown error.
//
// Against master this FAILED: the external kill left ctx.Err() nil, so
// runHookScriptUnder's deadline wrap did not fire; the bare "signal: killed"
// *exec.ExitError (ProcessState.Exited() == false, the kernel's signature of a
// signal death) reached the "answered" latch, was memoized as known-state, and
// deleteSessionRecord deleted the record while the sandbox may still be billing.
// The fix adds a fourth classification arm — a spawned delete_cmd whose
// ProcessState.Exited() is false died by signal (any provenance) — routing it to
// the same unknown-state, no-latch class as the timeout. Same physical event
// ("signal: killed"), opposite provenance, one classification.
func TestHookReapExternalSignalDeathIsUnknownState(t *testing.T) {
	shrinkHookTimeouts(t, completingLaunchBound, 5*time.Second)
	pidFile := filepath.Join(t.TempDir(), "delete.pid")
	h := newHookState(t, "exit 0\n",
		fmt.Sprintf(`echo $$ > %s
sleep 30`, shellsuggest.Arg(pidFile)))
	p := newHookProvisioner(h, "externally killed reap")
	p.launchStarted = true

	err := reapAndExternallyKill(t, p, pidFile)
	require.Error(t, err, "a delete_cmd killed by an external signal is a failed reap")
	assert.True(t, errors.Is(err, ErrWorkspaceStateUnknown),
		"an externally SIGKILLed delete_cmd must wrap ErrWorkspaceStateUnknown so deleteSessionRecord refuses to delete the record, got: %v", err)
	assert.True(t, TeardownStateUnknown(err),
		"an externally SIGKILLed delete_cmd must be unknown-state so the record is retained, got: %v", err)
	assert.False(t, p.reaped,
		"an externally SIGKILLed delete_cmd must NOT latch — reaped is what the next poll consults, and a latch serves a cached, non-unknown error and deletes the record one poll later (#2529)")
	// The underlying death really IS a signal death — the kernel's proof the
	// process did not reach its own exit — which is the discriminator the new arm
	// keys on. A bare exit-9 would have Exited()==true and correctly latch as
	// answered (TestHookReapAnsweredErrorIsKnownStateAndLatches); the fix must
	// not redirect a genuine answer into the unknown-state class.
	var exitErr *exec.ExitError
	if assert.ErrorAs(t, err, &exitErr,
		"the reap error must carry the underlying *exec.ExitError so its ProcessState classifies the death") {
		assert.False(t, exitErr.Exited(),
			"the delete_cmd must have died by signal (Exited()==false), not reached its own exit — Exited()==true is the known-state 'answered' path the new arm must NOT redirect")
	}
	assert.Contains(t, err.Error(), p.slug, "the failure must still name the orphaned sandbox")
}

// TestHookReapExternalSignalDeathIsReRunnable is the no-latch contract for an
// externally SIGKILLed delete_cmd, mirroring TestHookReapTimeoutIsReRunnable and
// TestHookReapNeverSpawnedIsReRunnable: the daemon's finishUserKill re-invokes
// reap() on every poll for a retained (unknown-state) record, so a signal death
// that latched would make the second call return the cached error and never
// re-run delete_cmd — the record gets deleted and the sandbox is orphaned one poll
// later, the same #2529 defect the timeout arm guards on the provenance it missed.
func TestHookReapExternalSignalDeathIsReRunnable(t *testing.T) {
	shrinkHookTimeouts(t, completingLaunchBound, 5*time.Second)
	pidFile := filepath.Join(t.TempDir(), "delete.pid")
	h := newHookState(t, "exit 0\n",
		fmt.Sprintf(`echo $$ > %s
sleep 30`, shellsuggest.Arg(pidFile)))
	p := newHookProvisioner(h, "re-runnable externally killed reap")
	p.launchStarted = true

	first := reapAndExternallyKill(t, p, pidFile)
	require.Error(t, first, "first externally-killed reap must fail")
	require.True(t, errors.Is(first, ErrWorkspaceStateUnknown),
		"first externally-killed reap must be unknown-state")
	require.False(t, p.reaped,
		"first externally-killed reap must NOT latch — reaped is what the next poll consults")
	require.Equal(t, 1, h.deleteRunCount(t),
		"delete_cmd ran once before the external SIGKILL")

	second := reapAndExternallyKill(t, p, pidFile)
	require.Error(t, second,
		"a second reap whose delete_cmd is again externally killed must not return nil — a nil would let deleteSessionRecord delete the record and orphan the workspace one poll later")
	require.True(t, errors.Is(second, ErrWorkspaceStateUnknown),
		"a re-run externally-killed reap must keep returning ErrWorkspaceStateUnknown")
	require.True(t, TeardownStateUnknown(second),
		"the retained row depends on TeardownStateUnknown staying true across retries")
	require.False(t, p.reaped,
		"a re-run externally-killed reap must still not memoize, or the poll after this one gets a cached error and no delete_cmd at all")
	require.Equal(t, 2, h.deleteRunCount(t),
		"the second reap must ACTUALLY re-invoke delete_cmd, not return a latched error: the delete-ran count must go from 1 to 2")
}
