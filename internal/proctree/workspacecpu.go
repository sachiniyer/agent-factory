package proctree

import (
	"fmt"
	"sort"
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
//     agent-server carrying comm "tmux", or "tmux: client" once the client
//     has renamed itself shortly after exec (#8859), is by construction af's
//     own probe — a user's tmux server is never the agent-server's child (the
//     workspace server is the one being walked, and a user-spawned server
//     forks under a pane shell, inside a pane's subtree). "tmux: server" is
//     not a probe name and stays counted;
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
// The carry is skipped only when the dead member's last-seen parent is a
// LIVE member: a children-inclusive reading demonstrably postdates the
// reaping and already contains the child's CPU — adding it again would
// count the same work twice. That suppression is recorded as Absorbed so a
// later exit of the parent cannot resurrect the child on top of the
// parent's already-folded carry. A parent that retired in the same
// interval left a frozen reading which cannot be proven to postdate the
// child's death, so the child still contributes. Parent records each
// entry's last-seen reaper candidate as a (pid, startID) so the test is
// against a process lifetime, not a number that can be recycled.
type TreeLedger struct {
	SIDs    map[int]struct{}
	Carried map[TreeProcKey]CarriedCPU
}

// CarriedCPU is one remembered member reading plus the parent it was last
// seen under — the fold test needs the parent's identity, not just its
// pid. ParentKids is the parent's reaped-children counter as of this
// member's last live sample: the child is provably folded only when a
// counted parent reading shows that counter grown by the child's CPU —
// the member-loop read alone cannot prove it, since a reap landing
// between that read and the zombie probe posts the fold AFTER the sample
// was taken. Absorbed marks a contribution a live parent's
// children-inclusive reading demonstrably folded: it never contributes
// again, because the parent's own frozen total already holds it when the
// parent later exits.
//
// KidsClaimed lives on the PARENT's own entry: the cumulative CPU of
// absorbed children already charged against this parent's member-loop
// reaped-children counter. A fold budget spent by an earlier sample must
// stay spent — resetting it lets the same Kids growth cover a second
// sibling whose fold is not in the charge at all. KidsClaimedBase is the
// baseline horizon those claims were measured against: the residue check
// and the spent amount must share one domain, so the window reaches back
// to the oldest baseline any claim — earlier or current — used.
//
// Kids is the member's OWN reaped-children counter at its last live sample.
// For a departed parent it is the only unambiguous evidence a descendant's
// fold can have: if the parent reaped the child while both were sampled,
// the parent's own counter grew by that CPU and the fold sits inside the
// parent's own children-inclusive charge — no residue inference needed.
type CarriedCPU struct {
	CPU             time.Duration
	Parent          TreeProcKey
	ParentKids      time.Duration
	Kids            time.Duration
	Absorbed        bool
	KidsClaimed     time.Duration
	KidsClaimedBase time.Duration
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
// read(pid) is the per-process clock+identity: production passes CPUClock;
// tests pass a fabricated table, which is what pins the membership without
// a live process tree. The identity half is what lets a departed member
// still present as a zombie be told apart from a reaped one.
func WorkspaceTreeCPU(snap map[int]Process, serverPID int, serverStartID uint64, agentPID int, ledger *TreeLedger, read func(pid int) (ProcClock, error)) (total time.Duration, members []TreeCPUMember, err error) {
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
		// direct children carrying comm "tmux", or "tmux: client" once the
		// client renames itself. A snapshot taken after the rename used to
		// count the probe, which then exited before its clock was read and
		// failed the whole sample (#8859).
		if p.PPID == agentPID && !isAFProbeComm(p.Comm) && !seen[p.PID] {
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
	// Read members parent-first. memberProcs inherits map order from the
	// snapshot walk, so a child can land before its parent: a reap landing
	// between the two reads then counts the child once live AND once folded
	// into the parent's children-inclusive clock (and the parent's recorded
	// Kids baseline is already post-fold, so the carry can never detect it
	// either). With parents read first a mid-loop reap lands either before
	// the parent's read — the child then answers as a zombie with its final
	// clock, counted once, or is gone and errors the sample, the safe
	// direction — or after both reads, where the fold is provable next tick
	// against the pre-fold Kids baseline. Depth is the count of member
	// ancestors, which puts every member ahead of its member descendants.
	memberSet := make(map[int]struct{}, len(memberProcs))
	for _, p := range memberProcs {
		memberSet[p.PID] = struct{}{}
	}
	depth := make(map[int]int, len(memberProcs))
	for _, p := range memberProcs {
		// A ppid chain cannot cycle in a real snapshot; the chain guard is
		// for fabricated tables only.
		chain := map[int]bool{p.PID: true}
		for ppid := p.PPID; ppid > 0 && !chain[ppid]; {
			chain[ppid] = true
			if _, member := memberSet[ppid]; member {
				depth[p.PID]++
			}
			q, ok := snap[ppid]
			if !ok {
				break
			}
			ppid = q.PPID
		}
	}
	sort.SliceStable(memberProcs, func(a, b int) bool {
		return depth[memberProcs[a].PID] < depth[memberProcs[b].PID]
	})
	var memberIdx map[TreeProcKey]int
	var memberClock map[TreeProcKey]ProcClock
	if ledger != nil {
		memberIdx = make(map[TreeProcKey]int, len(memberProcs))
		memberClock = make(map[TreeProcKey]ProcClock, len(memberProcs))
	}
	for i, p := range memberProcs {
		c, rerr := read(p.PID)
		if rerr != nil {
			return 0, nil, fmt.Errorf("pid %d (%s): %w", p.PID, p.Comm, rerr)
		}
		if p.StartID != 0 && c.StartID != p.StartID {
			// Linux recycled the PID between Snapshot and this read: c is
			// the REPLACEMENT's clock — crediting it to the snapshotted
			// member would charge a near-zero counter under the original's
			// key and overwrite an accumulated carry, cancelling real work.
			// Treat the member as gone this sample: no charge, no ledger
			// write — the carry path counts the original's last reading
			// (the probe's own StartID check rejects the replacement too).
			continue
		}
		total += c.CPU
		if ledger != nil {
			key := TreeProcKey{PID: p.PID, StartID: p.StartID}
			memberIdx[key] = i
			memberClock[key] = c
		}
		members = append(members, TreeCPUMember{Process: p, CPU: c.CPU})
	}
	if ledger != nil {
		agentSID := snap[agentPID].SID
		for _, m := range members {
			p := m.Process
			key := TreeProcKey{PID: p.PID, StartID: p.StartID}
			var parent TreeProcKey
			if q, live := snap[p.PPID]; live {
				parent = TreeProcKey{PID: p.PPID, StartID: q.StartID}
			} else {
				parent = TreeProcKey{PID: p.PPID}
			}
			ledger.Carried[key] = CarriedCPU{
				CPU:             m.CPU,
				Parent:          parent,
				ParentKids:      memberClock[parent].Kids,
				Kids:            memberClock[key].Kids,
				KidsClaimed:     ledger.Carried[key].KidsClaimed,
				KidsClaimedBase: ledger.Carried[key].KidsClaimedBase,
			}
			if p.SID > 0 && p.SID != server.SID && p.SID != agentSID {
				ledger.SIDs[p.SID] = struct{}{}
			}
		}
		// A member gone from the snapshot took its lifetime CPU with it when
		// an EXCLUDED process reaped it: contribute its last reading so the
		// total can never fall — a drop cancelling a sibling's work would
		// read a busy tree as a zero rate. Two refinements bound the carry:
		//
		//   - A member that exited but has NOT been reaped yet sits below
		//     the snapshot's zombie cutoff with its CPU unfrozen-but-final —
		//     it enters the parent's children-inclusive counter only at
		//     wait(), so suppressing it now would lose work that exists.
		//     Reading the member itself distinguishes the states: a zombie
		//     still answers with its final clock (and the same startID — a
		//     recycled pid answers differently), a reaped pid is gone. It
		//     stays counted while it is only dead.
		//   - A truly reaped member whose last-seen parent is itself a
		//     departed member has no live counter to prove its fold against.
		//     The departed parent's OWN reaped-children counter is the only
		//     unambiguous evidence: if it grew by the child's CPU while both
		//     were sampled, the child's fold sits inside the parent's own
		//     children-inclusive charge — counted once wherever the parent
		//     lands. A reap after the parent's last live sample has no
		//     observable residue: unexplained growth in the live counter is
		//     shared with children born and reaped inside the gap, so it is
		//     UNKNOWN, not the descendant's transfer — the carry stands.
		//   - A truly reaped member is suppressed only when its last-seen
		//     parent is ALIVE and a FRESH reading of it proves the fold: the
		//     member-loop parent clock can predate the wait() — a reap
		//     landing between that read and this probe would retire the
		//     child against a counter that does not yet hold it. The proof
		//     is the parent's reaped-children counter (Kids): it jumps
		//     exactly at wait(), so a post-probe reading grown by at least
		//     the carried contribution demonstrates the child's CPU now
		//     lives inside a counted reading. The fresh reading then
		//     becomes the parent's charge — the fold and the parent's own
		//     work since the member-loop read are both in it. An unproven
		//     fold carries the child like a dead parent does — a transient
		//     read failure, a recycled parent pid, or a platform without
		//     children counters (Kids stays zero there: the carry persists
		//     — the sum sees more there, never wrongly less).
		// Absorptions proven this sample are collected per parent and settled
		// after the loop: siblings draw on the same reaped-children counter,
		// and each per-entry proof can reuse one Kids increase — two departed
		// children of one parent could each be suppressed against a counter
		// that holds only ONE of them, losing the other's contribution
		// entirely (a busy tree reading idle).
		pending := map[TreeProcKey][]TreeProcKey{}
		probeReads := map[TreeProcKey]ProcClock{}
		departedPending := map[TreeProcKey][]TreeProcKey{}
		// Two passes, because Carried is a map: every zombie clock is
		// refreshed BEFORE any child's absorption is judged (Codex
		// 4883943445). Judging a reaped child against a departed parent
		// whose probe has not run yet reads the STALE Kids and carries the
		// child next to the parent's soon-refreshed fold — counting it twice
		// whenever map order walks the child first.
		var reaped []TreeProcKey
		for key, e := range ledger.Carried {
			if _, live := memberIdx[key]; live || e.Absorbed {
				continue
			}
			if c, rerr := read(key.PID); rerr == nil && c.StartID == key.StartID {
				// The zombie's clock is final but newer than the entry's —
				// keep the fresher reading or a later reap falls back to a
				// STALE carry and the loss cancels a sibling's work. Kids is
				// retained too: a reap the zombie performed between its last
				// live sample and its death posts into its reaped-children
				// counter, which freezes with it — and the departed settle
				// below is the only place that can still see it. Leaving the
				// stale live value there makes a provably-folded child's
				// carry unprovable and counts it twice (Codex 4883712009).
				e.CPU = c.CPU
				e.Kids = c.Kids
				ledger.Carried[key] = e
				total += c.CPU
				continue
			}
			reaped = append(reaped, key)
		}
		for _, key := range reaped {
			e := ledger.Carried[key]
			if _, live := memberIdx[e.Parent]; live {
				// Retire the entry only on PROOF: the parent's reaped-
				// children counter grew by this member's CPU since the
				// member's last live reading — the wait() that reaped it
				// demonstrably posted the fold into a counter this sample
				// counts. The parent is re-read AFTER the failed probe so
				// a reap landing mid-sample is seen; skipping the re-read
				// would credit the fold to a reading that predates it.
				if pc, perr := read(e.Parent.PID); perr == nil &&
					pc.StartID == e.Parent.StartID &&
					pc.Kids-e.ParentKids >= e.CPU {
					// The fresh pc still updates the parent's carried entry
					// — when it exits, its frozen total rightly contains
					// every fold. How much of the member charge's own fold
					// window covers THIS child is settled per parent below:
					// charging e here (or recharging the parent at pc, whose
					// gap folds may belong to a live-sampled member) would
					// count siblings against the same growth.
					pe := ledger.Carried[e.Parent]
					pe.CPU = pc.CPU
					ledger.Carried[e.Parent] = pe
					e.Absorbed = true
					ledger.Carried[key] = e
					pending[e.Parent] = append(pending[e.Parent], key)
					probeReads[e.Parent] = pc
					continue
				}
			}
			// The child's last-seen parent is DEPARTED: its fold is provably
			// inside the parent's own carried charge only when the parent's
			// own reaped-children counter grew by the child's CPU while both
			// were still sampled — wait() posts into the parent's
			// children-inclusive clock, which that entry already holds. A
			// reap landing AFTER the parent's last live sample is
			// unprovable postmortem: the live counter's residue is shared
			// with children born and reaped inside the gap that were never
			// sampled at all, and that ambiguity must read as UNKNOWN
			// rather than as the descendant's transfer — a fold assumed
			// transferred when init actually reaped the child silently
			// authorizes idle suspension over real work. Proven claims go
			// to the per-parent settle below — one counter increase must
			// never cover two departed siblings; unproven contributions
			// stay carried: the sum errs upward, never below the work the
			// tree still owns.
			if pe, ok := ledger.Carried[e.Parent]; ok &&
				pe.Kids-e.ParentKids >= e.CPU {
				departedPending[e.Parent] = append(departedPending[e.Parent], key)
				continue
			}
			total += e.CPU
		}
		// Settle each parent's fold budget. The member-loop reading holds
		// memberClock Kids of reaped-child CPU; an absorbed child whose own
		// window shows its full fold is COVERED — but only while the shared
		// counter's residue (growth since the oldest sibling baseline) still
		// has room after EVERY prior claim, including siblings absorbed on
		// earlier samples: their spending persists in the parent's
		// KidsClaimed, or one counter increase gets reused across ticks.
		// Whatever the residue cannot cover is credited once here.
		deferredSpent := map[TreeProcKey]time.Duration{}
		for parent, kids := range pending {
			sorted := append([]TreeProcKey(nil), kids...)
			sort.Slice(sorted, func(a, b int) bool {
				ea, eb := ledger.Carried[sorted[a]], ledger.Carried[sorted[b]]
				if ea.ParentKids != eb.ParentKids {
					return ea.ParentKids < eb.ParentKids
				}
				if ea.CPU != eb.CPU {
					return ea.CPU > eb.CPU
				}
				return sorted[a].PID < sorted[b].PID
			})
			window := memberClock[parent].Kids
			minBase := window
			for _, k := range sorted {
				if b := ledger.Carried[k].ParentKids; b < minBase {
					minBase = b
				}
			}
			pe := ledger.Carried[parent]
			// Prior claims were measured against the baseline floor of THEIR
			// settle — the residue check and the spent amount must share one
			// domain, so the window reaches back to the oldest baseline any
			// claim used. Without that horizon a second generation's claim
			// would spend counter growth that is only new to ITS baseline.
			if pe.KidsClaimed > 0 && pe.KidsClaimedBase < minBase {
				minBase = pe.KidsClaimedBase
			}
			window -= minBase
			attributed := pe.KidsClaimed
			var deferred time.Duration
			for _, k := range sorted {
				e := ledger.Carried[k]
				if memberClock[parent].Kids-e.ParentKids >= e.CPU && attributed+e.CPU <= window {
					attributed += e.CPU
					continue
				}
				// Proven on the post-probe read but the member-loop charge
				// predates its fold — the child's counter growth is SPENT
				// either way: it posted into the same cumulative counter
				// the window measures, just after the parent was sampled.
				// Credit it once AND record the claim in KidsClaimed, or a
				// sibling settling later spends the same counter increase
				// a second time and a still-active tree reads flat.
				deferred += e.CPU
				total += e.CPU
			}
			pe.KidsClaimed = attributed + deferred
			pe.KidsClaimedBase = minBase
			ledger.Carried[parent] = pe
			deferredSpent[parent] = deferred
		}
		// Settle each DEPARTED parent's fold budget the same way: pe.Kids is
		// that parent's frozen reaped-children counter — its last live
		// reading, or its zombie-final one when the probe above refreshed it —
		// and one
		// increase in it can never cover two children — the parent reaped a
		// first child while a second was still a zombie, then exited without
		// waiting, and the second child's per-entry proof reuses the SAME
		// growth. Claims draw on the parent's persisted KidsClaimed (earlier
		// samples' spends stay spent) and the window reaches the oldest
		// baseline any claim used, exactly like the live arm. A child the
		// budget cannot cover keeps its carry — the growth is ambiguous
		// between siblings, never proof it was THAT child's fold.
		for parent, kids := range departedPending {
			sorted := append([]TreeProcKey(nil), kids...)
			sort.Slice(sorted, func(a, b int) bool {
				ea, eb := ledger.Carried[sorted[a]], ledger.Carried[sorted[b]]
				if ea.ParentKids != eb.ParentKids {
					return ea.ParentKids < eb.ParentKids
				}
				if ea.CPU != eb.CPU {
					return ea.CPU > eb.CPU
				}
				return sorted[a].PID < sorted[b].PID
			})
			pe := ledger.Carried[parent]
			minBase := pe.Kids
			for _, k := range sorted {
				if b := ledger.Carried[k].ParentKids; b < minBase {
					minBase = b
				}
			}
			if pe.KidsClaimed > 0 && pe.KidsClaimedBase < minBase {
				minBase = pe.KidsClaimedBase
			}
			window := pe.Kids - minBase
			attributed := pe.KidsClaimed
			for _, k := range sorted {
				e := ledger.Carried[k]
				if pe.Kids-e.ParentKids >= e.CPU && attributed+e.CPU <= window {
					attributed += e.CPU
					e.Absorbed = true
					ledger.Carried[k] = e
					continue
				}
				total += e.CPU
			}
			pe.KidsClaimed = attributed
			pe.KidsClaimedBase = minBase
			ledger.Carried[parent] = pe
		}
		// Reconcile live-sampled children of each proven parent against the
		// retained reread: a member that died under the snapshot and was
		// reaped by this parent before the probe had its fold land inside pc
		// — the member-loop charge counted it live AND the parent's frozen
		// entry now carries it, double-counting it the moment the parent
		// exits first. Retire such a carry only on the two-legged proof:
		// the member itself no longer answers (a zombie's clock is final
		// but UNfolded — it keeps its carry) AND the counter's post-read
		// growth net of the deferred claims still covers it.
		for parent, pc := range probeReads {
			available := pc.Kids - memberClock[parent].Kids - deferredSpent[parent]
			var claimed time.Duration
			for mkey := range memberIdx {
				if ledger.Carried[mkey].Parent != parent {
					continue
				}
				if c, rerr := read(mkey.PID); rerr == nil && c.StartID == mkey.StartID {
					continue
				}
				me := ledger.Carried[mkey]
				if available >= me.CPU {
					me.Absorbed = true
					ledger.Carried[mkey] = me
					available -= me.CPU
					claimed += me.CPU
				}
			}
			// Reconciled member folds spent real counter growth: record them
			// in the parent's shared claims like the settle's, or a sibling
			// settling next tick re-spends the same increase and a still-
			// active tree reads flat.
			if claimed > 0 {
				pe := ledger.Carried[parent]
				pe.KidsClaimed += claimed
				ledger.Carried[parent] = pe
			}
		}
		if len(remembered) > 0 {
			// Expire remembered SIDs no snapshot process still carries: the
			// retained-SID membership exists for orphans outliving their pane
			// leader, so the moment the LAST carrier exits the number is dead
			// — and Linux may hand it to an unrelated session whose CPU must
			// never count as workspace work, pinning an idle sandbox awake
			// indefinitely (#5571 W11). A carrier still in the snapshot —
			// zombie included — keeps its SID: the session has not ended.
			present := make(map[int]struct{}, len(snap))
			for _, p := range snap {
				if p.SID > 0 {
					present[p.SID] = struct{}{}
				}
			}
			for sid := range remembered {
				if _, ok := present[sid]; !ok {
					delete(remembered, sid)
				}
			}
		}
	}
	return total, members, nil
}

// isAFProbeComm reports whether a direct child of the agent-server is one of
// af's own `exec tmux …` probes by its task name: "tmux" right after exec,
// "tmux: client" once the client has renamed itself. "tmux: server" is not a
// probe name; IsTmuxTaskName would admit it, so it is not used here.
func isAFProbeComm(comm string) bool {
	return comm == "tmux" || comm == "tmux: client"
}
