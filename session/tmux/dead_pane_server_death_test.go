package tmux

// Dead-server orphan tests for deadPaneProcesses' not-reaped arm.
//
// When an agent-factory tmux session is torn down, its pane's process tree is
// captured BEFORE kill-session so every process af launched can be signalled
// and waited on before the session's worktree is deleted. A held dead pane
// (tmux remain-on-exit) whose root is still running is resolved by
// deadPaneProcesses, whose verdict — capture, empty, or refuse — gates whether
// teardown proceeds to kill-session, reaping, and worktree deletion.
//
// The reuse arm (paneRootReuseProved, added by #8011 as paneRootStillServerChild)
// classifies a markerless live pid behind an unreaped row whose answering
// server cannot report the death fields (deathFields=false) as a determinate
// pid reuse whenever the pid is not a direct child of its tmux server. That
// premise — "an unreaped pane root stays a direct child of its tmux server
// until tmux reaps it" — is FALSE when the tmux server itself dies without
// reaping: the kernel reparents the still-running pane root to init (PPID=1)
// and the server's pid disappears from /proc. The arm then drops the
// session's own live root as an empty capture with a nil error, routing
// teardown to kill-session and worktree deletion over a process still writing.
//
// This test pins the fail-closed behavior for that orphan shape: the reuse
// arm must NOT fire, and the default arm must return errDeadPaneOwnershipAmbiguous,
// leaving the session and workspace intact (the #7988 kill-nothing-while-
// undecided guarantee).

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/proctree"
)

// orphanSnapshot builds a snapshot that models the dead-server orphan: the
// pane root is alive (present) but reparented to init (PPID=1), exactly the
// shape the kernel produces when a tmux server dies without reaping its child.
// The stranger is a REAL live process so proctree.LookupEnv reads its environ
// (no AF_SESSION marker, the legitimate markerless shapes the switch comment
// names: a pre-marker session, an env -i exec, a setuid root, a transient
// read failure). The server entry is the caller's to add or omit.
func orphanSnapshot(t *testing.T) (proctree.Process, map[int]proctree.Process) {
	t.Helper()
	stranger := startStranger(t, nil)
	proc, err := proctree.Lookup(stranger.PID)
	require.NoError(t, err)
	// Model the reparent-to-init: the snapshot shows the root's PPID as 1,
	// not its real parent (this test binary). deadPaneProcesses reads PPID
	// from the snapshot it is handed, so this is the exact evidence a
	// real post-server-death capture would carry.
	snap := map[int]proctree.Process{
		stranger.PID: {
			PID:     stranger.PID,
			PPID:    1,
			StartID: proc.StartID,
			SID:     proc.SID,
			Comm:    proc.Comm,
		},
		1: {PID: 1, PPID: 0, Comm: "init"},
	}
	return stranger, snap
}

// pidAbsentFromSnapshot returns a pid greater than every pid in the snapshot,
// guaranteeing it names no real entry — the shape of a tmux server whose pid
// vanished from /proc when it died.
func pidAbsentFromSnapshot(snap map[int]proctree.Process) int {
	max := 0
	for pid := range snap {
		if pid > max {
			max = pid
		}
	}
	return max + 100000
}

// TestDeadPaneProcesses_OrphanedRootIsRefusedWhenServerDied pins the bug: when
// the tmux server dies without reaping a held dead pane's still-running root,
// the root is reparented to init and the server's pid disappears from /proc.
// The reuse arm must NOT fire on this shape, and the default arm must return
// errDeadPaneOwnershipAmbiguous — never the empty capture that would route
// teardown to kill-session and worktree deletion over a process still writing.
//
// Three server-link shapes all read "not the server's child" yet cannot prove
// a reuse: a named server ABSENT from the snapshot (server gone), a named
// server whose pid is present but no longer tmux-commed (server died and the
// pid was recycled), and a row that names no server at all.
func TestDeadPaneProcesses_OrphanedRootIsRefusedWhenServerDied(t *testing.T) {
	const session = "af_dead_pane_orphan"
	stranger, snap := orphanSnapshot(t)

	// Named server absent: the server died and its pid vanished from /proc.
	// The root it left running is reparented to init, so the snapshot shows
	// the pane root at PPID=1 with no named server to match.
	deadServerPID := pidAbsentFromSnapshot(snap)
	row := paneRow{pid: stranger.PID, dead: true, reaped: false, server: ServerIdentity{PID: deadServerPID}}
	procs, asLive, perr := deadPaneProcesses(snap, session, row)
	require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
		"a dead server's orphaned root (server pid absent) must be refused, not dropped as a determinate reuse")
	require.False(t, asLive, "an orphaned root must not be captured as the pane's live root")
	require.Empty(t, procs, "an orphaned root must capture no survivors while its ownership is undecided")
	require.True(t, proctree.AliveSame(stranger),
		"the orphaned root must not be signalled — kill-nothing-while-undecided (#7988)")

	// Named server present but no longer tmux-commed: the server died and its
	// pid was recycled by a non-tmux process. The reuse argument ("an
	// unreaped root stays the server's child") cannot hold, because the
	// named server is provably no longer a live tmux server.
	recycledPID := deadServerPID
	snap[recycledPID] = proctree.Process{PID: recycledPID, PPID: 1, Comm: "systemd"}
	row = paneRow{pid: stranger.PID, dead: true, reaped: false, server: ServerIdentity{PID: recycledPID}}
	procs, asLive, perr = deadPaneProcesses(snap, session, row)
	require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
		"a named server pid that is no longer tmux-commed may be a dead server — refuse")
	require.False(t, asLive)
	require.Empty(t, procs)
	require.True(t, proctree.AliveSame(stranger), "the orphaned root must not be signalled")

	// Unnamed server: the row cannot name its server at all, so parent
	// evidence alone cannot negate ownership — an orphaned root reparented to
	// init is indistinguishable from a reuse under a non-tmux parent.
	row = paneRow{pid: stranger.PID, dead: true, reaped: false}
	procs, asLive, perr = deadPaneProcesses(snap, session, row)
	require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
		"an orphaned root behind an unnamed server must be refused — the parent link alone cannot exclude it")
	require.False(t, asLive)
	require.Empty(t, procs)
	require.True(t, proctree.AliveSame(stranger), "the orphaned root must not be signalled")
}
