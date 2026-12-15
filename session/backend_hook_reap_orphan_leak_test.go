package session

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The timed-out delete_cmd orphan leak (#2440 gap): runHookScript armed every
// hook script with its own process group (Setpgid) so a FAILED launch's tree could
// be torn down before delete_cmd reaped — but only the launch path ever consumed
// that group (quiesceLaunchGroup), and later pause/resume (killHookScriptGroup).
// delete_cmd's group was armed-but-never-consumed: when the hookDeleteTimeout
// deadline SIGKILLed the script, os/exec's default Cancel killed only the LEADER,
// leaving its forked descendants — curl, terraform, a provider CLI — surviving in
// the group forever. The daemon's reap loop does NOT latch on a timeout, so it
// re-spawned delete_cmd on every retry, stacking a fresh set of orphans on top
// of the last on a cadence that settles at 5 minutes.
//
// The fix gives runHookScriptUnder a group-aware Cancel (SIGKILL the whole
// process group, not just the leader) so the deadline tears the tree down the way
// quiesceLaunchGroup and killHookScriptGroup already do — safe at the deadline
// because the group is provably fresh.
//
// These tests assert the OUTCOME the fix is for: a delete_cmd killed at its
// deadline leaves NO surviving descendant, and a retry's fresh delete_cmd does not
// race a survivor of the attempt it replaced. The proof is non-signaling (a marker
// an orphan would write if it lived), matching the established pattern in
// requireProvisionCmdQuiescesChild and TestHookReapKillsAnOrphanedLaunchChildBeforeDeleting.

// deleteCmdOrphanFixtures builds a delete_cmd that logs its invocation, backgrounds
// an orphan child that writes marker after the deadline would have killed the
// leader, records its own pid for cleanup, and then sleeps past its own bound.
// Returns the script path, the marker path, the pid file path, and registers a
// t.Cleanup that SIGKILLs the delete_cmd process group — a no-op when the fix
// worked (the deadline already drained the group), belt-and-braces when it did
// not, so a regressing test cannot leak the orphan it just proved survived.
func deleteCmdOrphanFixtures(t *testing.T) (deleteCmd, marker, pidFile string) {
	t.Helper()
	dir := t.TempDir()
	marker = filepath.Join(dir, "orphan-finished-here")
	pidFile = filepath.Join(dir, "delete.pid")
	// The orphan: a provider CLI that "finishes provisioning" — writing the
	// marker — one second after a 300ms deadline killed the leader. A survivor
	// writes it; a child the group-kill reached does not. `sleep 1` sits well
	// past the deadline and well inside the assertion window, so load that
	// deschedules the spawn cannot make the marker appear early (which would
	// false-pass) and the window is one-sided in the safe direction.
	deleteCmd = writeHookScript(t, filepath.Join(dir, "delete.sh"), fmt.Sprintf(`
echo "$name" >> %s/delete-ran.log
echo $$ > %s
( sleep 1; echo "still billing" > %s ) &
sleep 30
`, shellsuggest.Arg(dir), shellsuggest.Arg(pidFile), shellsuggest.Arg(marker)))
	t.Cleanup(func() {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		var pid int
		if _, e := fmt.Sscan(strings.TrimSpace(string(data)), &pid); e != nil || pid <= 0 {
			return
		}
		// kill(-pid) reaches every member of the group Setpgid made the bash pid
		// the id of — the foreground `sleep 30` and the backgrounded subshell a
		// regressing fix would leave alive. Run immediately, while the group is
		// provably ours, and not in a deferred-at-tempdir-removal slot where a
		// recycled pgid could target an unrelated process group — the same
		// discipline cleanupExternalKillGroup keeps. ReapGroupOrphans collects
		// any zombie the group-kill orphans under the test's subreaper mark.
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		testguard.ReapGroupOrphans(t, pid)
	})
	return deleteCmd, marker, pidFile
}

// assertNoOrphanMarker fails the test if marker appears within the window. A
// surviving orphan writes the marker; a child the group-kill reached does not, so
// the marker's absence across the window in which it would land is the non-
// signaling proof the deadline tore the tree down. One-sided in the safe
// direction: load pushes the orphan's write LATER, never earlier, so a window
// that comfortably exceeds the orphan's own sleep catches every real survivor
// while a kernel deschedule cannot manufacture a false pass.
func assertNoOrphanMarker(t *testing.T, marker string, window time.Duration) {
	t.Helper()
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("a delete_cmd child outlived the timed-out reap and wrote %s: "+
				"the group-aware Cancel did not tear the tree down — the orphan keeps "+
				"acting on the host after delete_cmd was killed, and the retry loop "+
				"would stack a fresh set on top of it", marker)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestHookReapTimeoutKillsDeleteCmdProcessGroup is the headline regression: a
// delete_cmd SIGKILLed at its hookDeleteTimeout deadline must take its whole
// process group with it, not just the leader. Before the fix, os/exec's default
// Cancel SIGKILLed only the script leader, so a backgrounded `terraform`/`curl`
// child survived in the group the script led (Setpgid) and kept acting on the
// host after delete_cmd was dead — exactly the silent host-side leak the reap
// path's own rationale ("every descendant of a teardown-in-progress is garbage")
// says cannot happen.
//
// Against master the marker appears ~1s after the reap returned (the orphan
// finishing its work); with the fix the group-aware Cancel SIGKILLs the whole
// group at the deadline and the marker never appears.
func TestHookReapTimeoutKillsDeleteCmdProcessGroup(t *testing.T) {
	shrinkHookTimeouts(t, completingLaunchBound, 300*time.Millisecond)
	deleteCmd, marker, _ := deleteCmdOrphanFixtures(t)

	p := &hookProvisioner{
		hooks: config.RemoteHooks{DeleteCmd: deleteCmd},
		spec:  ProvisionSpec{Title: "timed-out delete orphan", CloneURL: "https://example.invalid/repo.git"},
		slug:  Slugify("timed-out delete orphan"),
	}
	p.launchStarted = true

	start := time.Now()
	err := p.reap()
	// The #2529 classification the fix must preserve: a timed-out delete_cmd is
	// unknown-state (retain the record) and must NOT latch (so the daemon
	// re-runs delete_cmd). Asserted here so a regression that broke the group
	// kill by, say, dropping the DeadlineExceeded wrap could not hide behind a
	// green orphan assertion.
	require.Error(t, err, "a delete_cmd killed at its deadline is a failed reap")
	require.True(t, errors.Is(err, ErrWorkspaceStateUnknown),
		"a timed-out delete_cmd must wrap ErrWorkspaceStateUnknown so the record is retained, got: %v", err)
	require.True(t, TeardownStateUnknown(err),
		"a timed-out delete_cmd must be unknown-state so the record is retained, got: %v", err)
	assert.False(t, p.reaped,
		"a timed-out reap must not latch — reaped is what the next poll consults, and a latch serves a cached error and deletes the record one poll later (#2529)")
	assert.Less(t, time.Since(start), 5*time.Second,
		"reap must still return at its own bound, not wait on the wedged delete_cmd")

	// THE OUTCOME CLAIM: no descendant of the timed-out delete_cmd survived. The
	// orphan sleeps 1s before writing the marker; the deadline killed the leader
	// at 300ms. A group-aware Cancel killed the orphan in the same instant, so
	// the marker never appears across a window that comfortably exceeds the
	// orphan's own sleep. Against master the marker appears ~700ms after reap
	// returned.
	assertNoOrphanMarker(t, marker, 2500*time.Millisecond)
}

// TestHookReapTimeoutOrphansDoNotAccumulateAcrossRetries locks the half of the
// bug the title names: the daemon's reap loop does NOT latch on a timeout, so it
// RE-RUNS delete_cmd on every poll. Before the fix each attempt stacked a fresh
// set of orphans on top of the last (a wedged terraform from attempt 1 still
// running when attempt 2's delete_cmd spawned 5 minutes later). With the group-
// aware Cancel, each timed-out attempt's tree is torn down before the next
// spawns, so no survivor from the first is alive to race the second.
//
// The proof is the marker from the FIRST attempt never appearing across the
// window that includes the second attempt's full run: a first-attempt survivor
// would write it well inside that window, and a second attempt that actually
// re-ran delete_cmd (proved by the run count going 1 -> 2) without interference
// is the no-accumulation contract.
func TestHookReapTimeoutOrphansDoNotAccumulateAcrossRetries(t *testing.T) {
	const bound = 300 * time.Millisecond
	shrinkHookTimeouts(t, completingLaunchBound, bound)

	// A single provisioner, reaped twice — the shape of the daemon's kill-retry
	// loop re-invoking reap() on the same row. Both attempts time out, so both
	// must leave no survivor and neither must latch.
	h := newHookState(t, "exit 0\n", "")
	deleteCmd, marker, _ := deleteCmdOrphanFixtures(t)
	// Replace newHookState's default delete with the orphan-scripting one, but
	// keep its delete-ran.log at h.dir so deleteRunCount observes both attempts.
	// (deleteCmd writes to the dir deleteCmdOrphanFixtures created; that dir is
	// distinct from h.dir, so the count is read off the fixtures' dir below.)
	h.delete = deleteCmd

	p := &hookProvisioner{
		hooks: config.RemoteHooks{LaunchCmd: h.launch, DeleteCmd: deleteCmd},
		spec:  ProvisionSpec{Title: "stacked orphan retries", CloneURL: "https://example.invalid/repo.git"},
		slug:  Slugify("stacked orphan retries"),
	}
	p.launchStarted = true

	// The fixtures' delete writes delete-ran.log into ITS own tempdir, so the
	// count is read there — not h.deleteRunCount, which points at h.dir.
	fixturesDir := filepath.Dir(marker)
	deleteRanLog := filepath.Join(fixturesDir, "delete-ran.log")
	runCount := func() int {
		data, err := os.ReadFile(deleteRanLog)
		if err != nil {
			return 0
		}
		return strings.Count(string(data), "\n")
	}

	first, firstTook := timeReap(p)
	require.Error(t, first, "first timed-out reap must fail")
	require.True(t, errors.Is(first, ErrWorkspaceStateUnknown),
		"first timed-out reap must be unknown-state")
	require.False(t, p.reaped, "first timed-out reap must not latch")
	require.GreaterOrEqual(t, firstTook, bound,
		"the first reap must run the wedged delete_cmd into its bound")
	require.Equal(t, 1, runCount(), "delete_cmd ran once before the first timeout")

	// The window between attempts must be short enough that a surviving
	// first-attempt orphan (which writes the marker at ~1s) would still be
	// caught writing it DURING the second reap — but the second reap itself
	// blocks for the bound, and the marker lands ~700ms after the first reap
	// returned. A small gap keeps the second attempt inside that window without
	// waiting the full 1s the orphan needs (the claim is that the orphan is
	// dead, so the marker never lands at all — a watch across the whole
	// second-attempt interval catches any survivor).
	second, secondTook := timeReap(p)
	require.Error(t, second,
		"a second reap whose delete_cmd is again timed out must not return nil — a nil would let deleteSessionRecord delete the record and orphan the workspace one poll later")
	require.True(t, errors.Is(second, ErrWorkspaceStateUnknown),
		"a re-run timed-out reap must keep returning ErrWorkspaceStateUnknown")
	require.False(t, p.reaped,
		"a re-run timed-out reap must still not memoize, or the poll after this one gets a cached error and no delete_cmd at all")
	require.GreaterOrEqual(t, secondTook, bound,
		"the second reap must ACTUALLY re-invoke delete_cmd, not skip it via a latch: it has to block on the still-wedged script for the full bound")
	require.Equal(t, 2, runCount(),
		"the second reap must re-invoke delete_cmd (count 1 -> 2), not return a latched error")

	// THE OUTCOME CLAIM: the first attempt's orphan never wrote its marker
	// across the whole window that spans both attempts. Against master the
	// first orphan writes it ~700ms after the first reap returned — inside
	// this window — so a survivor is caught; with the fix each attempt's tree
	// was torn down at its own deadline and the marker never appears.
	assertNoOrphanMarker(t, marker, 2500*time.Millisecond)
}

// TestHookReapExternalSignalDeathKillsDeleteCmdProcessGroup extends the fix to
// the OTHER provenance the bug report names: a delete_cmd killed by a signal
// from OUTSIDE the daemon's own deadline (the host OOM killer, a cgroup
// eviction, or an operator's `kill`). The deadline arm's group-aware Cancel
// does not cover this — the context never fired, so Cancel never ran — so reap's
// signal-death classification arm now calls killHookScriptGroup, the same helper
// a failed pause_cmd/resume_cmd already uses, to tear the surviving tree down at
// the one moment the pgid is provably fresh (the script just died in this
// attempt). The #2529 classification (ErrWorkspaceStateUnknown, no latch) is
// preserved exactly — this only adds the group kill.
//
// replicaReapExternallyKillLeader keeps the group ALIVE after reap returns — the
// shared reapAndExternallyKill calls cleanupExternalKillGroup inline, which would
// mask whether production reached the tree. The fixtures' t.Cleanup does the
// group kill after the test body, so a regressing test (orphan survives to write
// the marker and fail the assertion) still cannot leak it.
func TestHookReapExternalSignalDeathKillsDeleteCmdProcessGroup(t *testing.T) {
	shrinkHookTimeouts(t, completingLaunchBound, 5*time.Second)
	deleteCmd, marker, pidFile := deleteCmdOrphanFixtures(t)

	p := &hookProvisioner{
		hooks: config.RemoteHooks{DeleteCmd: deleteCmd},
		spec:  ProvisionSpec{Title: "externally killed delete orphan", CloneURL: "https://example.invalid/repo.git"},
		slug:  Slugify("externally killed delete orphan"),
	}
	p.launchStarted = true

	err := externallyKillReapLeader(t, p, pidFile)
	require.Error(t, err, "a delete_cmd killed by an external signal is a failed reap")
	assert.True(t, errors.Is(err, ErrWorkspaceStateUnknown),
		"an externally SIGKILLed delete_cmd must wrap ErrWorkspaceStateUnknown so the record is retained, got: %v", err)
	assert.False(t, p.reaped,
		"an externally SIGKILLed delete_cmd must NOT latch — reaped is what the next poll consults (#2529)")

	// THE OUTCOME CLAIM: the externally-killed delete_cmd's orphan child did not
	// survive. Before the fix the external-kill arm classified and returned
	// without signalling the group, leaving the orphan (and the daemon's next
	// retry racing it) — only the test harness's cleanupExternalKillGroup ever
	// reached it. With killHookScriptGroup at the signal-death arm, production
	// tears the tree down before returning, so the orphan never writes the
	// marker across the window.
	assertNoOrphanMarker(t, marker, 2500*time.Millisecond)
}

// externallyKillReapLeader runs reap in a goroutine, waits for delete_cmd to
// spawn and record its PID, then SIGKILLs the PROCESS from OUTSIDE the daemon —
// simulating the host OOM killer, a cgroup eviction, or an operator's `kill` —
// and returns the reap error. It is reapAndExternallyKill WITHOUT the inline
// cleanupExternalKillGroup: that helper's group kill would mask whether
// production's killHookScriptGroup reached the tree, so the group is left intact
// for the marker assertion, and the fixtures' t.Cleanup reaps it after the test
// body. Error handling and timeouts mirror the shared helper so production never
// sees a third provenance's process-state shape that the existing tests don't
// already drive.
func externallyKillReapLeader(t *testing.T, p *hookProvisioner, pidFile string) error {
	t.Helper()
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

	require.NoError(t, syscall.Kill(pid, syscall.SIGKILL),
		"external SIGKILL of delete_cmd (pid %d) failed", pid)

	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("reap hung after external SIGKILL of delete_cmd")
		return nil
	}
}
