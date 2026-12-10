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
// TreeLedger retains the cross-sample evidence a single snapshot cannot
// carry. The caller owns it and its synchronization, resets it when the
// pinned server identity changes, and may pass nil for a stateless sample.
//
// SIDs are the session ids verified as workspace sessions. A pane root can
// DIE while its session lives on — `nohup build & exit` orphans the build
// to init, where nothing in the snapshot ties it back to the pane — and a
// sample taken then would count a burning build as quiet. Every member's
// session id is recorded (except the tmux server's and the agent-server's
// own sessions, which must never admit af's machinery), and any process
// carrying a remembered SID joins the membership whether or not its leader
// survives.
//
// Carried keeps the last CPU clock read for every member ever counted,
// keyed by (pid, startID) so a recycled pid never inherits it. A member
// that EXITS between samples — its root reaped by the tmux server, whose
// own accounting is deliberately excluded — takes its lifetime CPU with
// it: the live sum can then drop, and a concurrent workload accumulating
// the same amount nets a zero rate that reads as idle. Carried adds the
// missing contributions back to the sum so the total stays a monotonic
// counter instead of a live-only snapshot.
//
// The carry is skipped when the dead member's reaper is itself counted: a
// member's clock is children-inclusive, so a child reaped by a live member
// (or folded into another carried member's last reading) is already inside
// that reading — adding it again would double the same work, reading an
// idle interval as busy and postponing the window. Parent records each
// entry's last-seen reaper candidate as a (pid, startID) so the test is
// against a process lifetime, not a number that can be recycled.
type TreeLedger struct {
	SIDs    map[int]struct{}
	Carried map[TreeProcKey]CarriedCPU
}

// CarriedCPU is one remembered member reading plus the parent it was last
// seen under — the fold test needs the parent's identity, not just its pid.
type CarriedCPU struct {
	CPU    time.Duration
	Parent TreeProcKey
}

// TreeProcKey pins a carried contribution to one process lifetime: a pid
// recycled onto a new process never inherits its predecessor's CPU.
type TreeProcKey struct {
	PID     int
	StartID uint64
}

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
func WorkspaceTreeCPU(snap map[int]Process, serverPID int, serverStartID uint64, agentPID int, ledger *TreeLedger, read func(pid int) (time.Duration, error)) (total time.Duration, members []TreeCPUMember, err error) {
	server, live := snap[serverPID]
	if !live || server.StartID != serverStartID {
		return 0, nil, fmt.Errorf("the workspace tmux server (pid %d) is gone or recycled — its pane tree cannot be identified", serverPID)
	}
	if ledger != nil {
		if ledger.SIDs == nil {
			ledger.SIDs = map[int]struct{}{}
		}
		if ledger.Carried == nil {
			ledger.Carried = map[TreeProcKey]CarriedCPU{}
		}
	}
	var remembered map[int]struct{}
	if ledger != nil {
		remembered = ledger.SIDs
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
	// Build the two indexes once, not per member: TreeOf and SessionMembers
	// each rebuild theirs over the whole snapshot on every call, so running
	// them inside the expansion made a sample quadratic — hundreds of MB and
	// half a second on a 3,000-process build tree, on every tick. Direct
	// children and same-session pids are all the expansion needs; the queue
	// itself walks the descendants deeper as they become members.
	children := make(map[int][]int, len(snap))
	bySID := make(map[int][]int, len(snap))
	for pid, p := range snap {
		children[p.PPID] = append(children[p.PPID], pid)
		if p.SID > 0 {
			bySID[p.SID] = append(bySID[p.SID], pid)
		}
	}
	for i := 0; i < len(memberProcs); i++ {
		p := memberProcs[i]
		admit := func(pid int) {
			if !seen[pid] {
				seen[pid] = true
				memberProcs = append(memberProcs, snap[pid])
			}
		}
		for _, pid := range children[p.PID] {
			admit(pid)
		}
		if p.SID > 0 && p.SID == p.PID {
			for _, pid := range bySID[p.SID] {
				admit(pid)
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
	if ledger != nil {
		agentSID := snap[agentPID].SID
		liveKeys := make(map[TreeProcKey]bool, len(members))
		for _, m := range members {
			p := m.Process
			key := TreeProcKey{PID: p.PID, StartID: p.StartID}
			liveKeys[key] = true
			var parent TreeProcKey
			if q, live := snap[p.PPID]; live {
				parent = TreeProcKey{PID: p.PPID, StartID: q.StartID}
			} else {
				parent = TreeProcKey{PID: p.PPID}
			}
			ledger.Carried[key] = CarriedCPU{CPU: m.CPU, Parent: parent}
			if p.SID > 0 && p.SID != server.SID && p.SID != agentSID {
				ledger.SIDs[p.SID] = struct{}{}
			}
		}
		// Every process a reading could fold into: live members and every
		// remembered entry. A dead member whose last-seen parent is in this
		// set was reaped by a counted process — its CPU is already inside
		// that parent's reading, so contributing its own would count it
		// twice. (The approximation errs the other way only for a child
		// that outlived its member parent: its parent went to an excluded
		// reaper first, and the tail it ran up before dying is lost.)
		counted := make(map[TreeProcKey]bool, len(liveKeys)+len(ledger.Carried))
		for k := range liveKeys {
			counted[k] = true
		}
		for k := range ledger.Carried {
			counted[k] = true
		}
		// A member gone from the snapshot took its lifetime CPU with it when
		// an EXCLUDED process reaped it: contribute its last reading so the
		// total can never fall — a drop cancelling a sibling's work would
		// read a busy tree as a zero rate.
		for key, e := range ledger.Carried {
			if !liveKeys[key] && !counted[e.Parent] {
				total += e.CPU
			}
		}
	}
	return total, members, nil
}
