package proctree

import (
	"fmt"
	"time"
)

// TreeCPUMember is one process's contribution to a WorkspaceTreeCPU sum —
// the process-table entry plus the CPU clock read for it. The evaluator
// reports members in its diagnostics, which is what makes "af's own
// machinery kept the rate up" nameable instead of argued.
type TreeCPUMember struct {
	Process Process
	CPU     time.Duration
}

// WorkspaceTreeCPU sums the CPU clock of the processes running INSIDE a
// workspace's panes — the agent and everything it spawned — the tree the
// idle-pause evaluator measures (#5571 W11). af's own machinery is excluded
// by construction, not by subtraction:
//
//   - the agent-server and its subtree are never reached. Panes hang under
//     the workspace's tmux server, which daemonized out of any af ancestry —
//     they were never the agent-server's children;
//   - the tmux server itself contributes nothing. Its own CPU is the probe
//     traffic it services — capture-pane, display-message, list-panes on
//     every sweep tick — plus its reaped jobs: instrumentation, not pane
//     work;
//   - tmux jobs (run-shell, pipe-pane, if-shell, #() formats) never enter:
//     a pane member is exactly a process carrying a PANE root's session id
//     or a pane root's descendant, and a job child keeps the server's
//     session (job.c — unlike forkpty's login_tty, it never calls setsid);
//   - the probes af runs to observe stay outside for the same reason: they
//     are agent-server children, and nothing af spawns adopts a pane
//     session.
//
// A pane root is a direct child of the tmux server that leads its own
// session — the forkpty shape tmux gives every pane. A job looks different
// at every point of its life, and a pane caught before its setsid reads as
// a job that tick: it simply contributes nothing until it exists, which is
// the safe direction. Each pane's members are the union of its root's
// subtree (a pane process that setsid'd keeps its ppid ancestry) and its
// session (a pane process orphaned to init keeps the pane's SID), each
// counted children-inclusive — a build's exited compilers charge their CPU
// to the pane shell at wait(), which is the signal this sum exists for.
//
// The server is pinned by (pid, startID): absent from the snapshot or a
// mismatched start stamp makes the pane set unidentifiable — the panes could
// be quiet or orphaned-and-busy, so the honest answer is an error, matching
// the unmeasurable-is-not-quiet contract every member's clock read carries.
//
// read(pid) is the per-process clock: production passes
// CPUTimeIncludingChildren; tests pass a fabricated table, which is what
// pins the membership without a live process tree.
func WorkspaceTreeCPU(snap map[int]Process, serverPID int, serverStartID uint64, read func(pid int) (time.Duration, error)) (total time.Duration, members []TreeCPUMember, err error) {
	server, live := snap[serverPID]
	if !live || server.StartID != serverStartID {
		return 0, nil, fmt.Errorf("the workspace tmux server (pid %d) is gone or recycled — its pane tree cannot be identified", serverPID)
	}
	seen := map[int]bool{}
	var memberProcs []Process
	// The walk AND the union both grow the member set, so scan it as a queue:
	// a member that leads its own session (a setsid'd pane descendant) unions
	// its own members in turn — the same reparented-to-init coverage a pane
	// root gets, one hop down.
	for _, p := range snap {
		if p.PPID == serverPID && p.SID > 0 && p.SID == p.PID && !seen[p.PID] {
			seen[p.PID] = true
			memberProcs = append(memberProcs, p)
		}
	}
	for i := 0; i < len(memberProcs); i++ {
		p := memberProcs[i]
		var more []Process
		for _, d := range TreeOf(snap, p.PID) {
			more = append(more, d)
		}
		if p.SID > 0 && p.SID == p.PID {
			more = append(more, SessionMembers(snap, p.SID)...)
		}
		for _, m := range more {
			if !seen[m.PID] {
				seen[m.PID] = true
				memberProcs = append(memberProcs, m)
			}
		}
	}
	for _, p := range memberProcs {
		cpu, rerr := read(p.PID)
		if rerr != nil {
			return 0, nil, fmt.Errorf("pid %d (%s): %w", p.PID, p.Comm, rerr)
		}
		total += cpu
		members = append(members, TreeCPUMember{Process: p, CPU: cpu})
	}
	return total, members, nil
}
