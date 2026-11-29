package tmux

// PID-reuse safety of an unreaped held dead pane (the complement to the
// marker-mismatch guard and the sibling row.reaped refusal in dead_pane.go).
//
// On tmux <3.3 a pane root killed by a signal is reported as pane_dead=1 with
// reaped=false indefinitely, so the kernel may later hand its pid to an
// unrelated process. A launch marker naming THIS session is the only positive
// proof the live pid is still ours; the unmarked pane root of another tmux
// session on the same server is exactly the shape neither the marker-mismatch
// guard nor the live-root "child of a tmux server" check in reap.go can reject
// (both this session's pane root and a foreign one are direct children of the
// same tmux server). Without a fail-closed marker check the whole foreign pane
// tree is captured and signalled by another session's teardown.

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// TestCloseAndWaitForPaneExit_UnreapedDeadPaneSkipsAnUnmarkedForeignPaneRoot
// reproduces the bug end-to-end against a real tmux server: the victim is a
// plain, unmarked `tmux new-session` window on the test's private server, and
// the af teardown is driven by the same mock executor the dead-pane tests use,
// fed an UNREAPED held dead pane row whose pane_pid is the victim's pane root.
//
// Before the fix, deadPaneProcesses' not-reaped arm accepted an unmarked live
// pid as this session's own pane root, the live-root check in reap.go passed
// (the victim IS a child of a tmux server), and the teardown reaped the foreign
// pane tree cleanly while reporting PaneStateKnown/err=nil. After the fix, the
// not-reaped arm requires THIS session's marker; an unmarked pid is ambiguous
// rather than determinate-foreign, so it refuses with a CAPTURE ERROR. That
// keeps captureErr non-nil, so closeAndWaitForPaneExit refuses worktree cleanup
// (PaneStateUnknown) instead of marking the close clean and authorizing
// destructive cleanup over a detached descendant — while still never capturing
// or signalling the victim, which is left untouched.
func TestCloseAndWaitForPaneExit_UnreapedDeadPaneSkipsAnUnmarkedForeignPaneRoot(t *testing.T) {
	testguard.IsolateTmux(t)
	shrinkReapWaits(t)
	// The victim: a plain, unmarked tmux session the user created on the same
	// server — the exact population the marker-mismatch guard cannot see (it
	// has no marker to mismatch). Its pane root is a direct child of the tmux
	// server, so the live-root check in reap.go cannot tell it from this
	// session's own pane root.
	victim := fmt.Sprintf("af_test_unmarked_victim_%d", time.Now().UnixNano())
	require.NoError(t, exec.Command("tmux", "new-session", "-d", "-s", victim, "sleep", "300").Run())
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", ExactTarget(victim)).Run() })
	var victimPID int
	require.Eventually(t, func() bool {
		out, err := exec.Command("tmux", "display-message", "-p", "-t", ExactTarget(victim), "#{pane_pid}").Output()
		if err != nil {
			return false
		}
		victimPID, err = strconv.Atoi(strings.TrimSpace(string(out)))
		return err == nil && victimPID > 1
	}, 5*time.Second, 20*time.Millisecond, "the victim pane never reported its pid")
	victimRoot := processIdentity(t, victimPID)
	t.Cleanup(func() { _ = syscall.Kill(victimPID, syscall.SIGKILL) })

	// Sanity: the victim is exactly the shape the bug fires on — an unmarked
	// child of the tmux server, so neither the marker-mismatch guard nor the
	// live-root check could reject it before this fix.
	_, markerStatus := proctree.LookupEnv(victimPID, EnvMarkerSession)
	require.NotEqual(t, proctree.EnvFound, markerStatus,
		"the victim must not carry an AF_SESSION marker — it models a session af did not launch")
	snap, err := proctree.Snapshot()
	require.NoError(t, err)
	parent, ok := snap[victimRoot.PPID]
	require.True(t, ok && strings.HasPrefix(parent.Comm, "tmux"),
		"the victim pane root must be a direct child of a tmux server (got parent comm %q)", parent.Comm)

	// Feed the victim's pid as an UNREAPED held dead pane row (empty status —
	// the shape tmux <3.3 reports for a signal death indefinitely) into the
	// teardown of an unrelated af session driven by the mock executor.
	s := newTmuxSession(toTmuxName("dead-pane-unmarked", ""), "sh", NewMockPtyFactory(t),
		heldPaneExec(t, victimPID, "", "", "", nil))

	state, err := s.CloseAndWaitForPaneExit()
	require.Error(t, err, "an unmarked pid behind an unreaped dead row must refuse the teardown rather than mark the close clean")
	require.Equal(t, PaneStateUnknown, state)
	require.True(t, proctree.AliveSame(victimRoot),
		"the teardown signalled an unmarked process that reused the dead pane's pid — a foreign session's pane tree was captured")
	require.NoError(t, exec.Command("tmux", "has-session", "-t", ExactTarget(victim)).Run(),
		"the victim tmux session must be untouched")
}

// TestDeadPaneProcesses_UnreapedArmRequiresThisSessionsMarker is the
// table-level pin on the refusal shapes of the not-reaped arm: a marker
// naming another session, and no marker at all. The marker-matching positive
// case is covered end-to-end by
// TestCloseAndWaitForPaneExit_DeadPaneWithARunningRootStopsTheRoot (an
// af-launched pane root carries AF_SESSION and is reaped). Both negative
// shapes must refuse (asLive=false, no procs), so the live-root checks in
// reap.go are never even consulted for a pid that was reused. They differ
// in how they refuse: a marker naming another session is a determinate
// foreign process, so the mismatch guard returns a successful empty
// capture; an ABSENT marker is ambiguous, so the not-reaped arm surfaces a
// capture error instead, keeping the close from being marked clean.
func TestDeadPaneProcesses_UnreapedArmRequiresThisSessionsMarker(t *testing.T) {
	const session = "af_dead_pane_reuse"

	// A live, unmarked process behind an unreaped dead row: the kernel reused
	// the dead pane's pid, and the new owner carries no ownership marker. This
	// is the population the bug shipped on (a foreign session's pane root).
	// The snapshot is taken AFTER the process starts so it is PRESENT — the
	// not-reaped arm's case-present branch, the one the fix tightens. An
	// unmarked pid is ambiguous (it may be this session's own pre-marker root),
	// so the arm refuses with a capture error rather than a successful empty
	// capture, so the close cannot authorize destructive cleanup over a
	// detached descendant.
	stranger := startStranger(t, nil)
	require.True(t, inSnapshot(t, stranger.PID), "the stranger must be present in the snapshot for the not-reaped arm to fire")
	snap, err := proctree.Snapshot()
	require.NoError(t, err)
	row := paneRow{pid: stranger.PID, dead: true, reaped: false}
	procs, asLive, perr := deadPaneProcesses(snap, session, row)
	require.Error(t, perr, "an unmarked live pid behind an unreaped dead row must surface a capture error, not a successful empty capture")
	require.False(t, asLive, "an unmarked live pid behind an unreaped dead row must not be captured as a live root")
	require.Empty(t, procs, "an unmarked live pid behind an unreaped dead row must capture no survivors")

	// A live process whose marker names ANOTHER session: the existing
	// marker-mismatch guard, unchanged by this fix. A mismatched marker is a
	// determinate foreign process, so this refuses with a successful empty
	// capture (no error), unlike the unmarked shape above.
	foreign := startStranger(t, []string{EnvMarkerSession + "=af_someone_else"})
	require.True(t, inSnapshot(t, foreign.PID), "the foreign process must be present in the snapshot for the not-reaped arm to fire")
	snap, err = proctree.Snapshot()
	require.NoError(t, err)
	row = paneRow{pid: foreign.PID, dead: true, reaped: false}
	procs, asLive, perr = deadPaneProcesses(snap, session, row)
	require.NoError(t, perr)
	require.False(t, asLive, "a live pid marked for another session must not be captured as a live root")
	require.Empty(t, procs, "a live pid marked for another session must capture no survivors")
}

// inSnapshot reports whether pid is present in a fresh process-table snapshot,
// so a test can prove it is exercising the present arm of deadPaneProcesses.
func inSnapshot(t *testing.T, pid int) bool {
	t.Helper()
	snap, err := proctree.Snapshot()
	require.NoError(t, err)
	_, ok := snap[pid]
	return ok
}
