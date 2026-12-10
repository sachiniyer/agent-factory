package proctree

import (
	"fmt"
	"time"
)

// WorkspaceTreeCPU sums the CPU clock of the pane tree hanging under a
// workspace's tmux server — the tree the idle-pause evaluator measures
// (#5571 W11). tmux daemonizes on first use, so the panes do NOT hang under
// the agent-server: they hang under the server, and a pane process orphaned
// to init keeps its pane root's session id. Both populations are covered —
// the server's subtree and the union of every pane session leader's members.
//
// Three populations get three accountings, by who reaps their children:
//
//   - the instrument root's subtree (the agent-server): own time only. Its
//     children are af's per-tick probes — tmux clients, status reads — and
//     counting what it reaped would read the probe's own noise as churn.
//   - the tmux server: own time only. The server reaps every job it ever
//     spawned — run-shell, pipe-pane, if-shell, #() formats — and every pane
//     process at exit: instrumentation and lifecycle bookkeeping, not work
//     running inside a live pane. Jobs still live are excluded from the sum
//     outright: a job never calls setsid (job.c vs forkpty's login_tty), so
//     a server descendant whose session id is the server's is a job or a
//     job's descendant, never a pane.
//   - every other member — panes, their descendants, and orphan-to-init
//     processes still carrying a pane session — includes its reaped
//     children: a build's exited compilers charge their CPU to the pane
//     shell at wait(), which is exactly the signal this sum exists to catch.
//
// The server is pinned by (pid, startID): absent from the snapshot or a
// mismatched start stamp makes the tree unidentifiable — its panes could be
// quiet or orphaned-and-busy, so the honest answer is an error, matching the
// unmeasurable-is-not-quiet contract every member's clock read also carries.
//
// read(pid, inclChildren) is the per-process clock: production passes
// CPUTime/CPUTimeIncludingChildren; tests pass a fabricated table, which is
// what pins the attribution without a live process tree.
func WorkspaceTreeCPU(snap map[int]Process, serverPID int, serverStartID uint64, instrumentRoot int, read func(pid int, inclChildren bool) (time.Duration, error)) (total time.Duration, processes int, err error) {
	server, live := snap[serverPID]
	if !live || server.StartID != serverStartID {
		return 0, 0, fmt.Errorf("the workspace tmux server (pid %d) is gone or recycled — its pane tree cannot be identified", serverPID)
	}
	instrument := map[int]bool{}
	var instrumentList []Process
	for _, p := range TreeOf(snap, instrumentRoot) {
		instrument[p.PID] = true
		instrumentList = append(instrumentList, p)
	}
	seen := map[int]bool{}
	var tree []Process
	for _, p := range TreeOf(snap, serverPID) {
		// A job keeps the server's session; a pane leads its own. Only a
		// POSITIVE session match excludes — where the server or the member's
		// SID could not be read (sidUnknown, or a backend that does not fill
		// it), nothing is provably a job and the member stays: undercounting
		// a busy tree is the failure direction this probe must not take.
		if instrument[p.PID] || (server.SID > 0 && p.PID != serverPID && p.SID == server.SID) {
			continue
		}
		seen[p.PID] = true
		tree = append(tree, p)
	}
	for _, p := range append([]Process(nil), tree...) {
		if p.PID == serverPID || p.SID <= 0 || p.SID != p.PID {
			continue
		}
		for _, m := range SessionMembers(snap, p.SID) {
			if !seen[m.PID] && !instrument[m.PID] {
				seen[m.PID] = true
				tree = append(tree, m)
			}
		}
	}
	for _, p := range instrumentList {
		cpu, rerr := read(p.PID, false)
		if rerr != nil {
			return 0, 0, fmt.Errorf("pid %d (%s): %w", p.PID, p.Comm, rerr)
		}
		total += cpu
		processes++
	}
	for _, p := range tree {
		cpu, rerr := read(p.PID, p.PID != serverPID)
		if rerr != nil {
			return 0, 0, fmt.Errorf("pid %d (%s): %w", p.PID, p.Comm, rerr)
		}
		total += cpu
		processes++
	}
	return total, processes, nil
}
