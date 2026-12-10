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

// WorkspaceTreeCPU sums the CPU clock of the workspace's processes — the
// pane tree the idle-pause evaluator measures (#5571 W11) plus the subtrees
// the agent-server supervises OUTSIDE the panes (code-server and everything
// it spawns: language servers, debug sessions, builds run in the integrated
// terminal — server-side work that outlives a closed browser tab). af's own
// machinery is excluded by construction, not by subtraction:
//
//   - the agent-server process itself is never counted — only its
//     CHILDREN's subtrees are, so the server's own poll/probe CPU stays out;
//   - the probes af runs to observe stay out twice over: they are
//     `exec tmux …` children of the agent-server, and a DIRECT child of the
//     agent-server carrying comm "tmux" is by construction af's own probe —
//     a user's tmux server is never the agent-server's child (the workspace
//     server is the one being walked, and a user-spawned server forks under
//     a pane shell, inside a pane's subtree);
//   - the tmux server itself contributes nothing. Its own CPU is the probe
//     traffic it services — capture-pane, display-message, list-panes on
//     every sweep tick — plus its reaped jobs: instrumentation, not pane
//     work;
//   - tmux jobs (run-shell, pipe-pane, if-shell, #() formats) never enter:
//     a pane member is exactly a process carrying a PANE root's session id
//     or a pane root's descendant, and a job child keeps the server's
//     session (job.c — unlike forkpty's login_tty, it never calls setsid).
//
// A pane root is a direct child of the tmux server that leads its own
// session — the forkpty shape tmux gives every pane. A job looks different
// at every point of its life, and a pane caught before its setsid reads as
// a job that tick: it simply contributes nothing until it exists, which is
// the safe direction. Each member root's contribution is the union of its
// subtree (a member that setsid'd keeps its ppid ancestry) and its session
// (a member orphaned to init keeps the root's SID), each counted
// children-inclusive — a build's exited compilers charge their CPU to the
// parent at wait(), which is the signal this sum exists for.
//
// remembered carries the session ids verified as workspace sessions across
// samples. A pane root can DIE while its session lives on — `nohup build &
// exit` orphans the build to init, where nothing in the snapshot ties it
// back to the pane — and a sample taken then would count a burning build
// as quiet. Every member's session id is recorded here (except the tmux
// server's and the agent-server's own sessions, which must never admit
// af's machinery), and any process carrying a remembered SID joins the
// membership whether or not its leader survives. The caller owns the map
// and its synchronization, resets it when the pinned server identity
// changes, and may pass nil for a stateless sample.
//
// The tmux server is pinned by (pid, startID): absent from the snapshot or
// a mismatched start stamp makes the pane set unidentifiable — the panes
// could be quiet or orphaned-and-busy, so the honest answer is an error,
// matching the unmeasurable-is-not-quiet contract every member's clock read
// carries. agentPID is the calling agent-server's own pid — its identity is
// not pinned because the caller is definitionally alive.
//
// read(pid) is the per-process clock: production passes
// CPUTimeIncludingChildren; tests pass a fabricated table, which is what
// pins the membership without a live process tree.
func WorkspaceTreeCPU(snap map[int]Process, serverPID int, serverStartID uint64, agentPID int, remembered map[int]struct{}, read func(pid int) (time.Duration, error)) (total time.Duration, members []TreeCPUMember, err error) {
	server, live := snap[serverPID]
	if !live || server.StartID != serverStartID {
		return 0, nil, fmt.Errorf("the workspace tmux server (pid %d) is gone or recycled — its pane tree cannot be identified", serverPID)
	}
	seen := map[int]bool{agentPID: true}
	var memberProcs []Process
	for _, p := range snap {
		// Retained membership: a session verified as workspace work on an
		// earlier sample still counts after its leader dies — the orphan
		// carries the pane's SID and nothing else in the snapshot names it.
		if _, ok := remembered[p.SID]; ok && p.SID > 0 && !seen[p.PID] {
			seen[p.PID] = true
			memberProcs = append(memberProcs, p)
			continue
		}
		// Pane roots: direct children of the tmux server that lead their own
		// session — the forkpty shape.
		if p.PPID == serverPID && p.SID > 0 && p.SID == p.PID && !seen[p.PID] {
			seen[p.PID] = true
			memberProcs = append(memberProcs, p)
			continue
		}
		// Agent-server children: the supervised-outside-panes subtree roots
		// (code-server et al.) — except af's own probe execs, which are
		// direct children carrying comm "tmux".
		if p.PPID == agentPID && p.Comm != "tmux" && !seen[p.PID] {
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
	if remembered != nil {
		agentSID := snap[agentPID].SID
		for _, p := range memberProcs {
			if p.SID > 0 && p.SID != server.SID && p.SID != agentSID {
				remembered[p.SID] = struct{}{}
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
