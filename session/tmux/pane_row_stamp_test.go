package tmux

// End-to-end coverage for the live-row stamp handling in parsePaneRow.
//
// The @af_pane_pid stamp is the fallback authority when tmux ≥3.8 reports
// pane_pid empty: 3.8 gates pane_pid on a non-closed fd (e03a937c), so a pane
// whose pty EOF'd reports it empty whether the root exited OR closed its tty
// and kept running. Two live-row shapes (pane_dead=0, pane_pid empty) must be
// told apart by the stamp's verdict:
//
//   - A FRESH stamp (deaths gap 1) names a root that already died while the
//     pane is live — a respawn whose reaped pid the kernel may have reissued —
//     and parsePaneRow refuses it: the original acceptance arm
//     `verdict == stampFresh -> pid = stampPID` was ungated on row.dead, so a
//     live row adopted the reaped pid and fed it straight into the live-root
//     capture (which only checks "pid in snapshot" and "parent comm starts
//     with tmux"). On a real tmux the harmful shape arises from a commandless
//     respawn-pane whose fork fails (pane_dead=0, pane_pid empty, stamp still
//     fresh for an already-reaped root). The row.dead gate (#8092) refuses it.
//   - A PENDING stamp (deaths gap 0) names a root that has NOT died — the
//     steady state of "closed its tty, keeps running" — so parsePaneRow
//     resolves the still-running root and the capture path stops it. This is
//     the supported shape tmux ≥3.8 reports for a pane whose root closed its
//     terminal but kept running, and the fixture below proves it is captured.

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// liveStampedRowExpand is the live counterpart of deadPaneExpand: it builds a
// row expander that answers #{pane_dead} as "0" (a live pane) with an EMPTY
// #{pane_pid} — the shape tmux >=3.8 reports for any pane whose pty fd closed
// — and an @af_pane_pid stamp whose verdict the state selects: a fresh pane
// (gap 1) is the harmful shape the gate must refuse; a pending pane (gap 0) is
// the still-running root the acceptance arm resolves.
func liveStampedRowExpand(stamp string, state paneState) *strings.Replacer {
	return strings.NewReplacer(
		"#{pane_pid}", "",
		"#{pane_dead}", "0",
		"#{pane_dead_status}", "",
		"#{pane_dead_signal}", "",
		"#{pane_dead_time}", "",
		"#{"+PanePidMarker+"}", stamp,
		"#{"+paneDeathsMarker+"}", state.deaths,
		"#{pane_tty}", state.tty,
		paneCommandMatchField, state.cmdMatch(),
		// After paneCommandMatchField so the == token is consumed whole.
		"#{pane_start_command}", state.startCmd,
		"#{version}", "3.8",
	)
}

// liveStampedMock answers every pane query as a live row carrying an empty
// pane_pid: the shape the fresh-stamp gate must refuse, or the pending-stamp
// acceptance arm must resolve, depending on the state's deaths counter.
func liveStampedMock(expand *strings.Replacer, killed *bool) cmd_test.MockCmdExec {
	return deadPaneMock(expand, killed)
}

// tmuxVictimRoot starts a plain tmux session on the test's private server and
// returns the pane root's process identity — a direct child of the tmux
// server, which is the exact population the live-root capture accepts (pid in
// snapshot, parent comm starts with "tmux"). This is the shape the dead-pane
// proof stack exists to refuse; the harmful live row makes the live path
// bypass it.
func tmuxVictimRoot(t *testing.T, name string) proctree.Process {
	t.Helper()
	require.NoError(t, exec.Command("tmux", "new-session", "-d", "-s", name, "sleep", "300").Run())
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", ExactTarget(name)).Run() })
	var pid int
	require.Eventually(t, func() bool {
		out, err := exec.Command("tmux", "display-message", "-p", "-t", ExactTarget(name), "#{pane_pid}").Output()
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(out)))
		return err == nil && pid > 1
	}, 5*time.Second, 20*time.Millisecond, "the victim pane never reported its pid")
	root := processIdentity(t, pid)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return root
}

// TestCloseAndWaitForPaneExit_LiveRowWithFreshStampDoesNotAdoptAReusedPid is
// the end-to-end proof that the row.dead gate on the stampFresh acceptance
// arm prevents a live row with an empty pane_pid from adopting the stamp's pid.
//
// The victim is a real tmux pane root — a direct child of the tmux server, so
// the live-root capture's only checks ("pid in snapshot" and "parent comm
// starts with tmux") would both pass if the stamp's pid were adopted. Before
// the gate, parsePaneRow parsed the harmful row (pane_dead=0, pane_pid empty,
// fresh stamp naming the victim) with no error, row.dead=false routed it
// straight into the live-root capture, and the teardown captured and
// signalled the victim's whole tree. After the gate, parsePaneRow fails
// closed ("invalid pane pid"), the pane is never captured, and the victim is
// left untouched.
//
// The same evidence on a DEAD row (pane_dead=1) goes through deadPaneProcesses,
// whose reaped arm refuses determinately — exactly the contrast the gate
// restores for the live path.
func TestCloseAndWaitForPaneExit_LiveRowWithFreshStampDoesNotAdoptAReusedPid(t *testing.T) {
	testguard.IsolateTmux(t)
	shrinkReapWaits(t)

	victimRoot := tmuxVictimRoot(t, fmt.Sprintf("af_test_live_stamp_victim_%d", time.Now().UnixNano()))

	// Sanity: the victim IS the population the bug fires on — a live process
	// whose parent is a tmux server, so both live-root checks pass.
	snap, err := proctree.Snapshot()
	require.NoError(t, err)
	parent, ok := snap[victimRoot.PPID]
	require.True(t, ok && strings.HasPrefix(parent.Comm, "tmux"),
		"the victim pane root must be a direct child of a tmux server (got parent comm %q)", parent.Comm)

	// The harmful row: live (pane_dead=0), empty pane_pid, fresh stamp naming
	// the victim's pid. Before the gate this adopted the stamp's pid as a live
	// pane root and captured the victim's tree.
	stamp := strconv.Itoa(victimRoot.PID) + ":0:/dev/pts/0"
	killed := false
	s := newTmuxSession(toTmuxName("live-stamp-adoption", ""), "sh", NewMockPtyFactory(t),
		liveStampedMock(liveStampedRowExpand(stamp, freshPane()), &killed))

	state, err := s.CloseAndWaitForPaneExit()
	require.Error(t, err,
		"a live row with an empty pane_pid must fail closed rather than adopt the stamp's pid")
	require.Contains(t, err.Error(), "invalid pane pid",
		"the refusal must surface the parse failure so the operator knows what to retry")
	require.Equal(t, PaneStateUnknown, state,
		"a capture failure keeps the worktree-unsafe — the process tree was not established")
	require.True(t, killed,
		"kill-session still runs — a parse refusal is about the process tree, not the session")
	require.True(t, proctree.AliveSame(victimRoot),
		"the reissued pid behind a live row must not be captured or signalled — the dead-pane proof stack was bypassed")
}

// TestPaneRowsToProcesses_LiveRowWithFreshStampFailsClosed is the capture-level
// pin: the harmful row produces a capture error and captures NO processes,
// even when the stamped pid names a real tmux-child process in the snapshot.
// This is the direct safety property the gate restores — before the fix the
// row parsed cleanly and the live-root checks in paneRowsToProcesses captured
// the pid's tree and kernel session.
func TestPaneRowsToProcesses_LiveRowWithFreshStampFailsClosed(t *testing.T) {
	testguard.IsolateTmux(t)

	victimRoot := tmuxVictimRoot(t, fmt.Sprintf("af_test_rows_victim_%d", time.Now().UnixNano()))

	// Sanity: the stamped pid names a real tmux-child process — the exact
	// population the live-root capture accepts (pid in snapshot, parent comm
	// "tmux"), and the population the bug would have captured before the gate.
	snap, err := proctree.Snapshot()
	require.NoError(t, err)
	parent, ok := snap[victimRoot.PPID]
	require.True(t, ok && strings.HasPrefix(parent.Comm, "tmux"),
		"the victim pane root must be a direct child of a tmux server for the live-root capture to accept it")

	// The harmful row: pane_dead=0 (live), empty pane_pid, fresh stamp naming
	// the victim's pid — the shape a failed respawn-pane fork leaves.
	row := "|0|71726000000|" + strconv.Itoa(victimRoot.PID) + ":0:/dev/pts/0|1|/dev/pts/0|1"
	captured, perr := paneRowsToProcesses(row, "af_test_rows", nil)
	require.Error(t, perr,
		"a live row with an empty pane_pid must produce a capture error, not a clean capture")
	require.Contains(t, perr.Error(), "invalid pane pid",
		"the capture error must carry the parse failure")
	require.Empty(t, captured.Procs,
		"no process must be captured from a live row whose pane_pid is empty")
	require.True(t, proctree.AliveSame(victimRoot),
		"the stamped pid must not be captured or signalled")
}

// TestCloseAndWaitForPaneExit_LiveRowWithPendingStampCapturesTheRunningRoot is
// the end-to-end proof that a LIVE row (pane_dead=0) with an empty pane_pid and
// a PENDING stamp (deaths gap 0) resolves the still-running root the stamp
// names — tmux ≥3.8's "root closed its tty, keeps running" shape — and the
// teardown captures and stops it instead of refusing.
//
// The fresh-stamp test above refuses a fresh stamp (gap 1) on a live row
// because the stamped root already died and its pid may have been reissued.
// A pending stamp (gap 0) names a root that has NOT died: the deaths counter
// has not moved because the root is still running, so the stamp's pid IS the
// live pane root — exactly the process the capture path must find and stop.
func TestCloseAndWaitForPaneExit_LiveRowWithPendingStampCapturesTheRunningRoot(t *testing.T) {
	testguard.IsolateTmux(t)
	shrinkReapWaits(t)

	victimRoot := tmuxVictimRoot(t, fmt.Sprintf("af_test_live_stamp_pending_%d", time.Now().UnixNano()))

	// Sanity: the victim IS the population the acceptance arm lands on — a
	// live process whose parent is a tmux server, so both live-root checks
	// ("pid in snapshot" and "parent comm starts with tmux") pass once the
	// stamp resolves the pid.
	snap, err := proctree.Snapshot()
	require.NoError(t, err)
	parent, ok := snap[victimRoot.PPID]
	require.True(t, ok && strings.HasPrefix(parent.Comm, "tmux"),
		"the victim pane root must be a direct child of a tmux server (got parent comm %q)", parent.Comm)

	// The live row: pane_dead=0, empty pane_pid, pending stamp (deaths gap 0)
	// naming the victim's pid — the shape a tmux ≥3.8 pane whose root closed
	// its tty but keeps running reports. The acceptance arm resolves the
	// victim's pid and the capture path finds and stops it.
	stamp := strconv.Itoa(victimRoot.PID) + ":0:/dev/pts/0"
	killed := false
	s := newTmuxSession(toTmuxName("live-stamp-pending", ""), "sh", NewMockPtyFactory(t),
		liveStampedMock(liveStampedRowExpand(stamp, pendingPane()), &killed))

	state, err := s.CloseAndWaitForPaneExit()
	require.NoError(t, err,
		"a live row with an empty pane_pid and a pending stamp names the still-running root — the teardown must capture and stop it")
	require.Equal(t, PaneStateKnown, state,
		"a captured and reaped running root is a conclusive teardown")
	require.True(t, killed,
		"kill-session runs once the root is captured")
	require.False(t, proctree.AliveSame(victimRoot),
		"the running root named by a pending stamp on a live row must be captured and stopped")
}

// TestPaneRowsToProcesses_LiveRowWithPendingStampCapturesTheRoot is the
// capture-level pin: the accepted row captures the stamped pid's tree,
// because the pending verdict resolves a still-running root the snapshot
// lists. This is the direct acceptance property — the fresh-stamp counterpart
// refuses; the pending-stamp acceptance captures.
func TestPaneRowsToProcesses_LiveRowWithPendingStampCapturesTheRoot(t *testing.T) {
	testguard.IsolateTmux(t)

	victimRoot := tmuxVictimRoot(t, fmt.Sprintf("af_test_rows_pending_%d", time.Now().UnixNano()))

	snap, err := proctree.Snapshot()
	require.NoError(t, err)
	parent, ok := snap[victimRoot.PPID]
	require.True(t, ok && strings.HasPrefix(parent.Comm, "tmux"),
		"the victim pane root must be a direct child of a tmux server for the live-root capture to accept it")

	// The live row: pane_dead=0, empty pane_pid, pending stamp (deaths gap 0)
	// naming the victim's pid — the shape tmux ≥3.8 reports for a root that
	// closed its tty but keeps running.
	row := "|0||" + strconv.Itoa(victimRoot.PID) + ":0:/dev/pts/0|0|/dev/pts/0|1"
	captured, perr := paneRowsToProcesses(row, "af_test_rows_pending", nil)
	require.NoError(t, perr,
		"a live row with an empty pane_pid and a pending stamp must resolve the running root, not fail closed")
	var capturedPID int
	for _, p := range captured.Procs {
		if p.PID == victimRoot.PID {
			capturedPID = p.PID
		}
	}
	require.Equal(t, victimRoot.PID, capturedPID,
		"the running root named by a pending stamp on a live row must be captured")
	require.True(t, proctree.AliveSame(victimRoot),
		"paneRowsToProcesses captures the root; it does not signal it")
}
