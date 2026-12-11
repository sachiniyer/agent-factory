package proctree

import (
	"fmt"
	"testing"
	"time"
)

// Two departed children sharing one member parent: the per-entry Kids proof
// can reuse the same counter increase for BOTH entries — the parent's member-
// loop sample holds only ONE child's fold (Kids=100 over the baseline), yet
// each child's check against the post-gap reread (Kids=200) passes, and both
// carries were suppressed — the second child's CPU vanished from the sum,
// reading a busy sibling as idle (#5571 W11). The settle must reconcile the
// SHARED counter's growth: the member charge holds one fold, so the other
// child is credited once.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: both entries passed their individual
// Kids proof and were suppressed — totals stayed 200s while the sibling
// pane burned 100s.
func TestWorkspaceTreeCPU_SiblingFoldsShareTheParentsBudget(t *testing.T) {
	ledger := &TreeLedger{}
	first := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "cc1"},
		140: {PID: 140, PPID: 120, SID: 120, StartID: 14, Comm: "cc2"},
		150: {PID: 150, PPID: 100, SID: 150, StartID: 15, Comm: "sh"},
	}
	entries := map[int]ProcClock{
		120: {StartID: 12, CPU: 50 * time.Second},
		130: {StartID: 13, CPU: 100 * time.Second},
		140: {StartID: 14, CPU: 100 * time.Second},
		150: {StartID: 15, CPU: 50 * time.Second},
	}
	read := func(pid int) (ProcClock, error) {
		c, ok := entries[pid]
		if !ok {
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return c, nil
	}
	total1, _, err := WorkspaceTreeCPU(first, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("first sample: %v", err)
	}
	if total1 != 300*time.Second {
		t.Fatalf("first total = %v, want 300s", total1)
	}

	// Both children die. The parent's member-loop read sees only ONE fold
	// (Kids=100: 130's wait() posted before the sample); the other's posts
	// during the carry probes, so the reread shows Kids=200. The sibling
	// pane accumulates 100s of real work in the same interval.
	delete(entries, 130)
	delete(entries, 140)
	second := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		150: {PID: 150, PPID: 100, SID: 150, StartID: 15, Comm: "sh"},
	}
	// The member loop reads the parent pre-second-reap; the FIRST failed
	// child probe then posts the second fold.
	entries[120] = ProcClock{StartID: 12, CPU: 150 * time.Second, Kids: 100 * time.Second}
	entries[150] = ProcClock{StartID: 15, CPU: 150 * time.Second}
	read = func(pid int) (ProcClock, error) {
		c, ok := entries[pid]
		if !ok {
			if pid == 130 || pid == 140 {
				entries[120] = ProcClock{StartID: 12, CPU: 250 * time.Second, Kids: 200 * time.Second}
			}
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return c, nil
	}
	total2, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("raced sample: %v", err)
	}
	if total2 != 400*time.Second {
		t.Fatalf("total = %v, want 400s — the member charge holds one fold (150s parent) + sibling 150s + the uncovered child 100s", total2)
	}
}

// The fold budget is per parent and must persist ACROSS samples: a child
// absorbed last tick consumed part of the parent's Kids growth — the same
// growth cannot cover a second sibling absorbed this tick, or that sibling's
// CPU is silently dropped from the sum (#5571 W11). The parent's carried
// entry now tracks KidsClaimed so spent budget stays spent.
//
// Three-snapshot repro: 130's fold lands before sample 2's member read and
// is absorbed against it; 140 stays a zombie through sample 2 and is reaped
// in sample 3's gap — its fold is in the parent's reread but NOT in the
// sampled charge, whose only fold is already spent by 130. Crediting it
// against that spent growth loses its 100s while a sibling pane works.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: attributed reset each sample, so 140 was
// suppressed against 130's already-consumed Kids growth — totals stayed
// 250 → 300 where the real totals were 250 → 400.
func TestWorkspaceTreeCPU_FoldBudgetPersistsAcrossSamples(t *testing.T) {
	ledger := &TreeLedger{}
	first := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "cc1"},
		140: {PID: 140, PPID: 120, SID: 120, StartID: 14, Comm: "cc2"},
		150: {PID: 150, PPID: 100, SID: 150, StartID: 15, Comm: "sh"},
	}
	entries := map[int]ProcClock{
		120: {StartID: 12, CPU: 50 * time.Second},
		130: {StartID: 13, CPU: 100 * time.Second},
		140: {StartID: 14, CPU: 100 * time.Second},
		150: {StartID: 15, CPU: 50 * time.Second},
	}
	secondFoldPosted := false
	read := func(pid int) (ProcClock, error) {
		c, ok := entries[pid]
		if !ok {
			if pid == 140 && !secondFoldPosted {
				// 140's wait() lands in the gap after the member loop.
				secondFoldPosted = true
				entries[120] = ProcClock{StartID: 12, CPU: 250 * time.Second, Kids: 200 * time.Second}
			}
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return c, nil
	}
	total1, _, err := WorkspaceTreeCPU(first, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("first sample: %v", err)
	}
	if total1 != 300*time.Second {
		t.Fatalf("first total = %v, want 300s", total1)
	}

	// Sample 2: 130 reaped before the member read (Kids=100 in the sampled
	// charge); 140 is a zombie — still answering with its final clock.
	entries[120] = ProcClock{StartID: 12, CPU: 150 * time.Second, Kids: 100 * time.Second}
	delete(entries, 130)
	second := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		150: {PID: 150, PPID: 100, SID: 150, StartID: 15, Comm: "sh"},
	}
	total2, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("zombie sample: %v", err)
	}
	if total2 != 300*time.Second {
		t.Fatalf("second total = %v, want 300s — parent (with 130's fold) + sibling + the zombie's final clock", total2)
	}
	if e := ledger.Carried[TreeProcKey{PID: 130, StartID: 13}]; !e.Absorbed {
		t.Fatal("premise: 130's pre-sample fold must be absorbed")
	}

	// Sample 3: the zombie is gone for real — its wait() lands in the gap
	// between the member read (still Kids=100) and the carry probe, so the
	// reread shows Kids=200. 130's absorption already spent 100 of the
	// shared counter; the residue cannot cover 140 too.
	delete(entries, 140)
	entries[150] = ProcClock{StartID: 15, CPU: 150 * time.Second}
	total3, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("gap-reap sample: %v", err)
	}
	if total3 != 400*time.Second {
		t.Fatalf("third total = %v, want 400s — parent + working sibling + 140's once-credited fold", total3)
	}
	if e := ledger.Carried[TreeProcKey{PID: 140, StartID: 14}]; !e.Absorbed {
		t.Fatal("140's fold is proven — it must still be marked absorbed")
	}
}

// Generations of children under one long-lived parent: an earlier absorbed
// child leaves KidsClaimed spent against ITS baseline horizon — a newer
// child's larger ParentKids baseline must not shrink the residue window
// below what the prior claims already used, or the new child's fold is
// credited on top of a charge that already contains it (#5571 W11).
//
// Repro: 130's fold is absorbed on sample 2; the fresh 140 child is sampled
// live on sample 3 (baseline Kids=100) and reaped before sample 4's member
// read (Kids=200, both folds inside). The window must span back to the
// prior claim's baseline — 200, not the 100 the new baseline alone would
// leave — so 140 is covered rather than double-counted.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: the window excluded the prior claims'
// baseline domain, so 140 was credited again — totals ran 300 → 400 → 550
// for 300 → 350 → 450 of real work, and the phantom's disappearance later
// cancels genuine growth.
func TestWorkspaceTreeCPU_GenerationFoldsShareOneBudgetDomain(t *testing.T) {
	ledger := &TreeLedger{}
	first := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "cc1"},
		150: {PID: 150, PPID: 100, SID: 150, StartID: 15, Comm: "sh"},
	}
	entries := map[int]ProcClock{
		120: {StartID: 12, CPU: 50 * time.Second},
		130: {StartID: 13, CPU: 100 * time.Second},
		150: {StartID: 15, CPU: 50 * time.Second},
	}
	read := func(pid int) (ProcClock, error) {
		c, ok := entries[pid]
		if !ok {
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return c, nil
	}
	total1, _, err := WorkspaceTreeCPU(first, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("first sample: %v", err)
	}
	if total1 != 200*time.Second {
		t.Fatalf("first total = %v, want 200s", total1)
	}

	// Sample 2: 130 exits and is reaped — its fold sits inside the member
	// read (Kids=100) and is absorbed, spending that part of the counter.
	delete(entries, 130)
	entries[120] = ProcClock{StartID: 12, CPU: 150 * time.Second, Kids: 100 * time.Second}
	second := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		150: {PID: 150, PPID: 100, SID: 150, StartID: 15, Comm: "sh"},
	}
	total2, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("second sample: %v", err)
	}
	if total2 != 200*time.Second {
		t.Fatalf("second total = %v, want 200s", total2)
	}

	// Sample 3: the next generation arrives — 140 is live-sampled with the
	// parent's Kids already at 100, so its baseline is 100, not 0.
	entries[140] = ProcClock{StartID: 14, CPU: 100 * time.Second}
	third := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		140: {PID: 140, PPID: 120, SID: 120, StartID: 14, Comm: "cc2"},
		150: {PID: 150, PPID: 100, SID: 150, StartID: 15, Comm: "sh"},
	}
	total3, _, err := WorkspaceTreeCPU(third, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("third sample: %v", err)
	}
	if total3 != 300*time.Second {
		t.Fatalf("third total = %v, want 300s", total3)
	}

	// Sample 4: 140 exits and is reaped BEFORE the member read — the sampled
	// charge (Kids=200) already contains BOTH folds. The budget's baseline
	// domain must reach back to the prior claim's floor so 140's 100s is
	// covered, not credited on top.
	delete(entries, 140)
	entries[120] = ProcClock{StartID: 12, CPU: 250 * time.Second, Kids: 200 * time.Second}
	entries[150] = ProcClock{StartID: 15, CPU: 150 * time.Second}
	total4, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("fourth sample: %v", err)
	}
	if total4 != 400*time.Second {
		t.Fatalf("fourth total = %v, want 400s — parent 250 (both folds inside) + working sibling 150; 140's fold must not be counted again", total4)
	}
	if e := ledger.Carried[TreeProcKey{PID: 140, StartID: 14}]; !e.Absorbed {
		t.Fatal("140's fold is proven inside the sampled charge — it must be absorbed")
	}
}

func TestWorkspaceTreeCPU_DepartedParentFoldCarriesTheDescendantOnce(t *testing.T) {
	ledger := &TreeLedger{}
	first := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "make"},
		140: {PID: 140, PPID: 130, SID: 120, StartID: 14, Comm: "cc1"},
	}
	entries := map[int]ProcClock{
		120: {StartID: 12},
		130: {StartID: 13, CPU: time.Second},
		140: {StartID: 14, CPU: 100 * time.Second},
	}
	read := func(pid int) (ProcClock, error) {
		c, ok := entries[pid]
		if !ok {
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return c, nil
	}
	total1, _, err := WorkspaceTreeCPU(first, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("first sample: %v", err)
	}
	if total1 != 101*time.Second {
		t.Fatalf("first total = %v, want 101s", total1)
	}

	// The compiler exits and the build reaps it while BOTH are still
	// sampled: 130's own Kids counter lands the fold, provably inside the
	// build's children-inclusive charge.
	delete(entries, 140)
	entries[130] = ProcClock{StartID: 13, CPU: 101 * time.Second, Kids: 100 * time.Second}
	mid := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "make"},
	}
	total2, _, err := WorkspaceTreeCPU(mid, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("second sample: %v", err)
	}
	if total2 != 101*time.Second {
		t.Fatalf("second total = %v, want 101s — the sampled fold is inside 130's own charge, not counted twice", total2)
	}
	if e := ledger.Carried[TreeProcKey{PID: 140, StartID: 14}]; !e.Absorbed {
		t.Fatal("the parent's own Kids growth proves the sampled reap — the child must be absorbed")
	}

	// The build exits; the shell's wait() transfers its whole 101s
	// children-inclusive total — the compiler's fold inside — into the
	// shell's charge. The retired child must not resurface.
	delete(entries, 130)
	entries[120] = ProcClock{StartID: 12, CPU: 102 * time.Second, Kids: 102 * time.Second}
	second := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
	}
	total3, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("third sample: %v", err)
	}
	if total3 != 102*time.Second {
		t.Fatalf("third total = %v, want 102s — the absorbed descendant stays retired through the parent's exit", total3)
	}
}

// The SAME exit shape with the reap inside the sampling gap is the other
// side of the contract: a build that reaps its compiler AFTER its last live
// sample leaves no observable residue — unexplained growth in the shell's
// counter is shared with children born and reaped inside the gap, so the
// descendant's carry must stand (the sum errs upward, never below real
// work — #5571 W11, codex "require transfer evidence").
func TestWorkspaceTreeCPU_PostSampleDescendantReapStaysCounted(t *testing.T) {
	ledger := &TreeLedger{}
	first := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "make"},
		140: {PID: 140, PPID: 130, SID: 120, StartID: 14, Comm: "cc1"},
	}
	entries := map[int]ProcClock{
		120: {StartID: 12},
		130: {StartID: 13, CPU: time.Second},
		140: {StartID: 14, CPU: 100 * time.Second},
	}
	read := func(pid int) (ProcClock, error) {
		c, ok := entries[pid]
		if !ok {
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return c, nil
	}
	total1, _, err := WorkspaceTreeCPU(first, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("first sample: %v", err)
	}
	if total1 != 101*time.Second {
		t.Fatalf("first total = %v, want 101s", total1)
	}

	// The build reaps the compiler and exits inside ONE gap; the shell's
	// wait() transferred the build's whole 101s total. The compiler's reap
	// never appears in the build's sampled counters — the ambiguous residue
	// cannot prove the transfer, so the carry stands.
	delete(entries, 130)
	delete(entries, 140)
	entries[120] = ProcClock{StartID: 12, CPU: 101 * time.Second, Kids: 101 * time.Second}
	second := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
	}
	total2, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("second sample: %v", err)
	}
	if total2 != 201*time.Second {
		t.Fatalf("second total = %v, want 201s — the unproven descendant fold stays counted (the residue is ambiguous)", total2)
	}
	if e := ledger.Carried[TreeProcKey{PID: 140, StartID: 14}]; e.Absorbed {
		t.Fatal("an unproven nested fold must never be absorbed on shared-residue evidence")
	}
}

// A nested exit chain whose reaps all landed inside the sampling gap —
// make → submake → compiler, each parent reaping its child between samples
// — leaves NO observable transfer evidence at any hop: every ancestor's
// own Kids counter predates the child's reap. The descendants all stay
// carried; the sum errs upward over the shell's transferred total rather
// than below real work (the ambiguous-residue failure mode is losing an
// init-reaped contribution entirely — #5571 W11, codex "require transfer
// evidence").
func TestWorkspaceTreeCPU_NestedTransferReconcilesThroughTheWholeChain(t *testing.T) {
	ledger := &TreeLedger{}
	first := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "make"},
		140: {PID: 140, PPID: 130, SID: 120, StartID: 14, Comm: "submake"},
		150: {PID: 150, PPID: 140, SID: 120, StartID: 15, Comm: "cc1"},
	}
	entries := map[int]ProcClock{
		120: {StartID: 12, CPU: time.Second},
		130: {StartID: 13, CPU: time.Second},
		140: {StartID: 14},
		150: {StartID: 15, CPU: 100 * time.Second},
	}
	read := func(pid int) (ProcClock, error) {
		c, ok := entries[pid]
		if !ok {
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return c, nil
	}
	total1, _, err := WorkspaceTreeCPU(first, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("first sample: %v", err)
	}
	if total1 != 102*time.Second {
		t.Fatalf("first total = %v, want 102s", total1)
	}

	// make waits on submake, which waits on the compiler: the whole tree
	// exits and the shell's wait() transfers make's entire 102s
	// children-inclusive total. Every descendant's fold rode inside.
	delete(entries, 130)
	delete(entries, 140)
	delete(entries, 150)
	entries[120] = ProcClock{StartID: 12, CPU: 102 * time.Second, Kids: 102 * time.Second}
	second := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
	}
	total2, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("second sample: %v", err)
	}
	if total2 != 202*time.Second {
		t.Fatalf("second total = %v, want 202s — the unproven compiler fold stays counted on top of the transferred total", total2)
	}
	if e := ledger.Carried[TreeProcKey{PID: 150, StartID: 15}]; e.Absorbed {
		t.Fatal("the compiler's post-gap reap has no counter evidence — it must stay carried")
	}
}

// The unsampled-sibling repro: a child born and reaped entirely inside the
// sampling gap inflates the shell's reaped-children counter exactly like a
// transferred descendant fold would — spending that ambiguous residue on a
// departed descendant whose CPU init actually reaped silently LOSES the
// real contribution and authorizes an idle pause over 100s of live work
// (#5571 W11).
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: the descendant's carry retires against
// residue it never posted and the isolated totals read 101s → 101s.
func TestWorkspaceTreeCPU_UnsampledSiblingFoldCannotStandInForADescendant(t *testing.T) {
	ledger := &TreeLedger{}
	first := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "make"},
		140: {PID: 140, PPID: 130, SID: 120, StartID: 14, Comm: "cc1"},
	}
	entries := map[int]ProcClock{
		120: {StartID: 12},
		130: {StartID: 13, CPU: time.Second},
		140: {StartID: 14, CPU: 100 * time.Second},
	}
	read := func(pid int) (ProcClock, error) {
		c, ok := entries[pid]
		if !ok {
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return c, nil
	}
	total1, _, err := WorkspaceTreeCPU(first, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("first sample: %v", err)
	}
	if total1 != 101*time.Second {
		t.Fatalf("first total = %v, want 101s", total1)
	}

	// The build exits (its wait() posts only its own 1s — the compiler was
	// reparented to init, which reaped it), and a 100-second sibling was
	// born and reaped inside the SAME gap: the shell's Kids grew 101 with
	// the compiler's fold nowhere in it.
	delete(entries, 130)
	delete(entries, 140)
	entries[120] = ProcClock{StartID: 12, CPU: 102 * time.Second, Kids: 101 * time.Second}
	second := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
	}
	total2, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("second sample: %v", err)
	}
	if total2 != 202*time.Second {
		t.Fatalf("second total = %v, want 202s — the init-reaped compiler's 100s is real work, not residue", total2)
	}
	if e := ledger.Carried[TreeProcKey{PID: 140, StartID: 14}]; e.Absorbed {
		t.Fatal("an unsampled sibling's fold must never stand in as the descendant's transfer")
	}
}

func TestWorkspaceTreeCPU_SiblingFoldIsNotTheDepartedParentsResidue(t *testing.T) {
	ledger := &TreeLedger{}
	first := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "make"},
		140: {PID: 140, PPID: 130, SID: 120, StartID: 14, Comm: "cc1"},
		150: {PID: 150, PPID: 120, SID: 120, StartID: 15, Comm: "cc2"},
		160: {PID: 160, PPID: 100, SID: 160, StartID: 16, Comm: "sh"},
	}
	entries := map[int]ProcClock{
		120: {StartID: 12},
		130: {StartID: 13, CPU: time.Second},
		140: {StartID: 14, CPU: 100 * time.Second},
		150: {StartID: 15, CPU: 100 * time.Second},
		160: {StartID: 16},
	}
	read := func(pid int) (ProcClock, error) {
		c, ok := entries[pid]
		if !ok {
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return c, nil
	}
	total1, _, err := WorkspaceTreeCPU(first, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("first sample: %v", err)
	}
	if total1 != 201*time.Second {
		t.Fatalf("first total = %v, want 201s", total1)
	}

	// The build exits WITHOUT waiting on 140 — the compiler is adopted and
	// reaped by init, so its 100s is lost to every member and its carry is
	// legitimate. The shell's 101s Kids growth is 130(1s) + 150(100s): the
	// sibling's fold must NOT stand in as 130's residue for 140 to claim.
	delete(entries, 130)
	delete(entries, 140)
	delete(entries, 150)
	entries[120] = ProcClock{StartID: 12, CPU: 101 * time.Second, Kids: 101 * time.Second}
	entries[160] = ProcClock{StartID: 16, CPU: 100 * time.Second}
	second := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		160: {PID: 160, PPID: 100, SID: 160, StartID: 16, Comm: "sh"},
	}
	total2, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("second sample: %v", err)
	}
	if total2 != 301*time.Second {
		t.Fatalf("second total = %v, want 301s — shell 101 + pane 100 + compiler carry 100; the sibling fold must not retire 140", total2)
	}
	if e := ledger.Carried[TreeProcKey{PID: 140, StartID: 14}]; e.Absorbed {
		t.Fatal("140 was reaped by init, not by 130 — its carry must not be absorbed")
	}
}

// A fold proven on the post-probe read but NOT inside the member-loop charge
// — the reap landed between them — is credited once at settle. Its counter
// growth is spent just the same: it posted into the parent's cumulative
// reaped-children counter after the parent was sampled, so the claim must be
// recorded in KidsClaimed like a covered sibling's. Without the record the
// growth stays unexplained, and a later sibling's own window check passes on
// it — retiring a carry that never rode inside the charge (#5571 W11).
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: two children reaped after the parent's
// member read are absorbed without claims; a third sibling reaped by init
// then spends the same growth and is suppressed, dropping 100s of real work.
func TestWorkspaceTreeCPU_DeferredFoldClaimsItsSpentGrowth(t *testing.T) {
	ledger := &TreeLedger{}
	first := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "make"},
		131: {PID: 131, PPID: 120, SID: 120, StartID: 15, Comm: "link"},
		140: {PID: 140, PPID: 120, SID: 120, StartID: 14, Comm: "cc1"},
	}
	entries := map[int]ProcClock{
		120: {StartID: 12},
		130: {StartID: 13, CPU: 100 * time.Second},
		131: {StartID: 15, CPU: 100 * time.Second},
		140: {StartID: 14},
	}
	reaped := false
	read := func(pid int) (ProcClock, error) {
		if reaped && (pid == 130 || pid == 131) {
			// The wait() lands here: the probe discovers each reap AND the
			// folds post into the parent's counter — AFTER the member loop
			// already read the parent's pre-fold clock.
			entries[120] = ProcClock{StartID: 12, CPU: 200 * time.Second, Kids: 200 * time.Second}
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		c, ok := entries[pid]
		if !ok {
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return c, nil
	}

	total1, _, err := WorkspaceTreeCPU(first, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("first sample: %v", err)
	}
	if total1 != 200*time.Second {
		t.Fatalf("first total = %v, want 200s", total1)
	}

	// Both builds exit; the shell reaps them in the gap between its own
	// member-loop read and the carries' post-probe reads. The third child
	// does 100s of work meanwhile.
	reaped = true
	entries[140] = ProcClock{StartID: 14, CPU: 100 * time.Second}
	second := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		140: {PID: 140, PPID: 120, SID: 120, StartID: 14, Comm: "cc1"},
	}
	total2, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("second sample: %v", err)
	}
	if total2 != 300*time.Second {
		t.Fatalf("second total = %v, want 300s — sibling 100 + the two deferred folds 200", total2)
	}
	if got := ledger.Carried[TreeProcKey{PID: 120, StartID: 12}].KidsClaimed; got != 200*time.Second {
		t.Fatalf("parent KidsClaimed = %v, want 200s — the deferred folds' growth is spent too", got)
	}

	// The third child exits and is reaped by INIT — its 100s never posts
	// into the shell's counter, so its carry is legitimate. The 200s of
	// unexplained-at-the-time growth the deferred folds left must NOT cover
	// it: they were claimed when they were credited.
	delete(entries, 140)
	third := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
	}
	total3, _, err := WorkspaceTreeCPU(third, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("third sample: %v", err)
	}
	if total3 != 300*time.Second {
		t.Fatalf("third total = %v, want 300s — shell charge 200 + the init-reaped carry 100; the spent growth must not absorb it", total3)
	}
	if e := ledger.Carried[TreeProcKey{PID: 140, StartID: 14}]; !e.Absorbed {
		t.Fatal("the init-reaped child is still proven against the post-probe window — absorbed, then credited at settle")
	}
}

// Two children, ONE reap inside the parent's own sampled counter: cc2
// exits first and drops below the zombie cutoff while make's counter is
// still empty, make then reaps cc1 while BOTH are still sampled (the
// live arm claims that 100s), and finally make exits without waiting on
// the zombie — init reaps it in the gap. cc2's per-entry proof
// (parent Kids - baseline >= its CPU) reuses the SAME 100s growth cc1
// already spent: pe.KidsClaimed must carry that spend into the departed
// settle, or the growth covers both children and the zombie's real 100s
// is silently lost (#5571 W11).
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: the departed-parent arm ignored
// KidsClaimed entirely — cc2 absorbed against the spent growth and a
// pane doing fresh work alongside read a flat total, authorizing an idle
// suspension over a live workspace.
func TestWorkspaceTreeCPU_DepartedParentSharesItsFoldBudgetAcrossChildren(t *testing.T) {
	ledger := &TreeLedger{}
	first := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "make"},
		140: {PID: 140, PPID: 130, SID: 120, StartID: 14, Comm: "cc1"},
		150: {PID: 150, PPID: 130, SID: 120, StartID: 15, Comm: "cc2"},
		160: {PID: 160, PPID: 100, SID: 160, StartID: 16, Comm: "sh"},
	}
	entries := map[int]ProcClock{
		120: {StartID: 12},
		130: {StartID: 13, CPU: time.Second},
		140: {StartID: 14, CPU: 100 * time.Second},
		150: {StartID: 15, CPU: 100 * time.Second},
		160: {StartID: 16},
	}
	read := func(pid int) (ProcClock, error) {
		c, ok := entries[pid]
		if !ok {
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return c, nil
	}
	total1, _, err := WorkspaceTreeCPU(first, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("first sample: %v", err)
	}
	if total1 != 201*time.Second {
		t.Fatalf("first total = %v, want 201s", total1)
	}

	// cc2 exits first — a zombie below the snapshot cutoff — while make's
	// counter is still EMPTY: its carry's baseline (ParentKids) is the
	// pre-fold 0, so make's later fold satisfies its per-entry window.
	second := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "make"},
		140: {PID: 140, PPID: 130, SID: 120, StartID: 14, Comm: "cc1"},
		160: {PID: 160, PPID: 100, SID: 160, StartID: 16, Comm: "sh"},
	}
	total2, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("second sample: %v", err)
	}
	if total2 != 201*time.Second {
		t.Fatalf("second total = %v, want 201s — the zombie still answers its own read", total2)
	}

	// cc1 exits and make reaps it while BOTH are sampled: make's own Kids
	// lands the 100s fold; the live arm absorbs cc1 and records the spend
	// on make's entry. cc2 keeps answering as a zombie.
	delete(entries, 140)
	entries[130] = ProcClock{StartID: 13, CPU: 101 * time.Second, Kids: 100 * time.Second}
	third := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "make"},
		160: {PID: 160, PPID: 100, SID: 160, StartID: 16, Comm: "sh"},
	}
	total3, _, err := WorkspaceTreeCPU(third, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("third sample: %v", err)
	}
	if total3 != 201*time.Second {
		t.Fatalf("third total = %v, want 201s — cc1's fold is inside make's charge, cc2 still carried fresh", total3)
	}
	if got := ledger.Carried[TreeProcKey{PID: 130, StartID: 13}].KidsClaimed; got != 100*time.Second {
		t.Fatalf("make KidsClaimed = %v, want 100s — cc1's fold already spent the counter growth", got)
	}

	// make exits WITHOUT waiting on the zombie and init reaps it — cc2's
	// 100s never posts anywhere. The shell's wait() transfers make's 201s
	// children-inclusive total; the other pane burns 100s of fresh work.
	delete(entries, 130)
	delete(entries, 150)
	entries[120] = ProcClock{StartID: 12, CPU: 102 * time.Second, Kids: 201 * time.Second}
	entries[160] = ProcClock{StartID: 16, CPU: 100 * time.Second}
	fourth := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		160: {PID: 160, PPID: 100, SID: 160, StartID: 16, Comm: "sh"},
	}
	total4, _, err := WorkspaceTreeCPU(fourth, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("fourth sample: %v", err)
	}
	if total4 != 302*time.Second {
		t.Fatalf("fourth total = %v, want 302s — shell 102 + pane 100 + cc2's init-reaped 100; the spent fold must not cover it", total4)
	}
	if e := ledger.Carried[TreeProcKey{PID: 150, StartID: 15}]; e.Absorbed {
		t.Fatal("make's only observed fold was already claimed by cc1 — cc2's carry must stand")
	}
}

// A PID recycled between Snapshot and the clock read returns the
// REPLACEMENT's StartID — attributing its fresh counter to the
// snapshotted member charges near-zero under the original's key and,
// worse, overwrites the accumulated carry so the lost work never comes
// back. The mismatched read must be rejected so the carry path keeps
// counting the original's last real reading (#5571 W11).
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: a 100-second pane whose PID is
// replaced reads 0s under its own key — totals drop to the sibling
// pane's 100s alone and the carry is rewritten to zero.
func TestWorkspaceTreeCPU_RecycledMemberPIDKeepsItsCarry(t *testing.T) {
	ledger := &TreeLedger{}
	snap := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		160: {PID: 160, PPID: 100, SID: 160, StartID: 16, Comm: "sh"},
	}
	entries := map[int]ProcClock{
		100: {StartID: 7},
		120: {StartID: 12, CPU: 100 * time.Second},
		160: {StartID: 16},
	}
	read := func(pid int) (ProcClock, error) {
		c, ok := entries[pid]
		if !ok {
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return c, nil
	}
	total1, _, err := WorkspaceTreeCPU(snap, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("first sample: %v", err)
	}
	if total1 != 100*time.Second {
		t.Fatalf("first total = %v, want 100s", total1)
	}

	// PID 120 is recycled between the snapshot and the clock reads: the
	// same stale snapshot shape is re-fed, but read(120) now answers the
	// REPLACEMENT process — fresh counter, different StartID.
	entries[120] = ProcClock{StartID: 999}
	entries[160] = ProcClock{StartID: 16, CPU: 100 * time.Second}
	total2, _, err := WorkspaceTreeCPU(snap, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("second sample: %v", err)
	}
	if total2 != 200*time.Second {
		t.Fatalf("second total = %v, want 200s — the original's 100s carry stands next to the sibling's fresh work", total2)
	}
	if got := ledger.Carried[TreeProcKey{PID: 120, StartID: 12}].CPU; got != 100*time.Second {
		t.Fatalf("original's carry = %v, want its last real 100s — the replacement's zero must not overwrite it", got)
	}
}

// Codex finding 4883712009: a parent that waits on its child and then becomes
// a ZOMBIE before the next snapshot must retain its final reaped-children
// counter — the zombie still answers its own read, and its Kids is the only
// evidence that can prove the child's fold sits inside the parent's final
// children-inclusive charge. Keeping the stale live Kids would carry the
// child again: 1s parent + 100s reaped child reads 201s.
func TestWorkspaceTreeCPU_ZombieParentRetainsItsFinalChildrenCounter(t *testing.T) {
	ledger := &TreeLedger{}
	first := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "make"},
		140: {PID: 140, PPID: 130, SID: 120, StartID: 14, Comm: "cc1"},
	}
	entries := map[int]ProcClock{
		120: {StartID: 12},
		130: {StartID: 13, CPU: time.Second},
		140: {StartID: 14, CPU: 100 * time.Second},
	}
	read := func(pid int) (ProcClock, error) {
		c, ok := entries[pid]
		if !ok {
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return c, nil
	}
	total1, _, err := WorkspaceTreeCPU(first, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("first sample: %v", err)
	}
	if total1 != 101*time.Second {
		t.Fatalf("first total = %v, want 101s", total1)
	}

	// make waits on cc1 (its reaped-children counter lands the 100s fold)
	// and dies before the next snapshot — still answerable as a zombie:
	// its final clock is children-inclusive AND its Kids holds the reap.
	// cc1 is gone entirely (make reaped it before dying).
	delete(entries, 140)
	entries[130] = ProcClock{StartID: 13, CPU: 101 * time.Second, Kids: 100 * time.Second}
	second := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
	}
	total2, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("second sample: %v", err)
	}
	if total2 != 101*time.Second {
		t.Fatalf("second total = %v, want 101s — cc1's fold is provably inside make's zombie-final counter", total2)
	}
	if got := ledger.Carried[TreeProcKey{PID: 130, StartID: 13}].Kids; got != 100*time.Second {
		t.Fatalf("zombie Kids = %v, want the retained 100s final counter", got)
	}
}
