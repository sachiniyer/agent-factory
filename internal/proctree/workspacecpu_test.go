package proctree

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// TestWorkspaceTreeCPU_QuietPanePlusAfMachineryReadsIdle is the idle-pause
// regression (#5571 W11): a quiet pane must read quiet while af's own
// machinery burns CPU around it. The agent-server is busy serving probes and
// reaping the tmux clients it execs every tick; the tmux server services the
// capture traffic and reaps a run-shell job; a run-shell job is live in the
// server's session — none of it is pane work, so none of it may be read.
// The parked pane stays parked, and the build pane's exited compiler —
// charged to the pane shell at wait() — DOES count, or a just-finished build
// would read as idle. The code-server subtree DOES count too: work the
// agent-server supervises outside the panes — a build the user started in
// the VS Code terminal — outlives the browser tab that opened it.
func TestWorkspaceTreeCPU_QuietPanePlusAfMachineryReadsIdle(t *testing.T) {
	snap := map[int]Process{
		1:   {PID: 1, Comm: "init", SID: 1},
		10:  {PID: 10, PPID: 1, SID: 10, Comm: "af"},           // agent-server — busy, must not be read
		11:  {PID: 11, PPID: 10, SID: 10, Comm: "tmux"},        // its live capture client — a probe exec
		50:  {PID: 50, PPID: 10, SID: 50, Comm: "code-server"}, // supervised outside the panes — counted
		51:  {PID: 51, PPID: 50, SID: 50, Comm: "node"},        // its language server
		52:  {PID: 52, PPID: 1, SID: 50, Comm: "npm"},          // integrated-terminal build orphaned to init, code-server SID kept
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		110: {PID: 110, PPID: 100, SID: 110, Comm: "cat"},    // quiet pane root
		120: {PID: 120, PPID: 100, SID: 100, Comm: "sh"},     // live run-shell job — server's session
		121: {PID: 121, PPID: 120, SID: 100, Comm: "curl"},   // the job's child — also excluded
		200: {PID: 200, PPID: 100, SID: 200, Comm: "sh"},     // busy pane root
		210: {PID: 210, PPID: 200, SID: 200, Comm: "make"},   // running build
		220: {PID: 220, PPID: 1, SID: 200, Comm: "cc1"},      // build child orphaned to init, pane SID kept
		230: {PID: 230, PPID: 210, SID: 230, Comm: "daemon"}, // setsid'd inside the busy pane — subtree member
		240: {PID: 240, PPID: 1, SID: 230, Comm: "helper"},   // orphaned member of the setsid'd session
		999: {PID: 999, PPID: 1, SID: 999, Comm: "unrelated"},
	}
	clocks := map[int]time.Duration{
		1:   time.Second,
		10:  900 * time.Second, // agent-server: huge — proves exclusion, not subtraction
		11:  800 * time.Second, // the probe exec: also huge — proves the comm filter, not subtraction
		50:  5 * time.Second,
		51:  3 * time.Second,
		52:  7 * time.Second,
		100: 700 * time.Second, // server: probe traffic + reaped jobs — excluded
		110: 100 * time.Millisecond,
		120: 600 * time.Second,
		121: 500 * time.Second,
		200: time.Second + 42*time.Second, // own + reaped compilers — counted
		210: 3 * time.Second,
		220: 4 * time.Second,
		230: 2 * time.Second,
		240: 250 * time.Millisecond,
		999: time.Hour,
	}
	var read []int
	total, members, err := WorkspaceTreeCPU(snap, 100, 7, 10, nil, func(pid int) (ProcClock, error) {
		read = append(read, pid)
		v, ok := clocks[pid]
		if !ok {
			return ProcClock{}, fmt.Errorf("no fabricated clock for pid %d", pid)
		}
		return ProcClock{CPU: v}, nil
	})
	if err != nil {
		t.Fatalf("WorkspaceTreeCPU: %v", err)
	}
	want := 100*time.Millisecond + 5*time.Second + 3*time.Second + 7*time.Second +
		(time.Second + 42*time.Second) + 3*time.Second + 4*time.Second + 2*time.Second + 250*time.Millisecond
	if total != want {
		t.Fatalf("total = %v, want %v — pane processes and supervised work may enter the sum", total, want)
	}
	if len(members) != 9 {
		t.Fatalf("members = %d, want 9 (two pane roots + the code-server root + their descendants, incl. orphans)", len(members))
	}
	readSet := map[int]bool{}
	for _, pid := range read {
		readSet[pid] = true
	}
	for _, pid := range []int{110, 200, 210, 220, 230, 240, 50, 51, 52} {
		if !readSet[pid] {
			t.Fatalf("workspace member pid %d was not measured", pid)
		}
	}
	for _, pid := range []int{1, 10, 11, 100, 120, 121, 999} {
		if readSet[pid] {
			t.Fatalf("pid %d was read — init, the agent-server, its probe execs, the tmux server, jobs, and strangers are not workspace work", pid)
		}
	}
}

// A server that is absent or recycled makes the pane set unidentifiable:
// the panes may be quiet or orphaned-and-busy, so the probe must error —
// never sum a tree it cannot name.
func TestWorkspaceTreeCPU_UnidentifiedServerIsUnknown(t *testing.T) {
	snap := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
	}
	read := func(int) (ProcClock, error) { return ProcClock{CPU: time.Second}, nil }
	if _, _, err := WorkspaceTreeCPU(snap, 100, 8, 10, nil, read); err == nil {
		t.Fatal("a recycled server pid was accepted — a foreign tree could be measured as this workspace")
	}
	if _, _, err := WorkspaceTreeCPU(snap, 300, 1, 10, nil, read); err == nil {
		t.Fatal("a missing server was accepted — orphaned panes would read as nothing running")
	}
}

// A pane root that DIES mid-window — `nohup build & exit` — orphans its build
// to init with the pane's SID still on it. Nothing in a fresh snapshot names
// that session, so retention across samples is what keeps the build counted:
// the first call sees the pane alive and remembers its SID, the second sees
// only the orphan and still sums it.
func TestWorkspaceTreeCPU_OrphanedPaneSessionStaysCounted(t *testing.T) {
	// Every member a sample can measure must have a table entry — a departed
	// member's probe needs an error for "reaped", and a fabricated StartID
	// for "still there as a zombie".
	clocks := map[int]ProcClock{
		50:  {},
		110: {},
		210: {CPU: 42 * time.Second},
	}
	read := func(pid int) (ProcClock, error) {
		c, ok := clocks[pid]
		if !ok {
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return c, nil
	}
	ledger := &TreeLedger{}
	alive := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		110: {PID: 110, PPID: 100, SID: 110, Comm: "sh"},
		210: {PID: 210, PPID: 110, SID: 110, Comm: "build"},
	}
	if _, _, err := WorkspaceTreeCPU(alive, 100, 7, 10, ledger, read); err != nil {
		t.Fatalf("live pane sample: %v", err)
	}
	if _, ok := ledger.SIDs[110]; !ok {
		t.Fatal("the pane session was not retained")
	}
	// The pane root exited: the build is init-adopted, and nothing but the
	// retained SID ties it back to the workspace.
	orphaned := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		210: {PID: 210, PPID: 1, SID: 110, Comm: "build"},
		999: {PID: 999, PPID: 1, SID: 999, Comm: "unrelated"},
	}
	total, members, err := WorkspaceTreeCPU(orphaned, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("orphaned sample: %v", err)
	}
	// The orphan's 42s plus the dead pane root's carried last read (0s).
	if total != 42*time.Second || len(members) != 1 {
		t.Fatalf("total = %v members = %d — the dead pane's build dropped out of the sum", total, len(members))
	}
	// And a session NEVER verified — the stranger's own session — stays out.
	if _, ok := ledger.SIDs[999]; ok {
		t.Fatal("an unverified session entered the retained set")
	}
	// A stateless caller (nil ledger) reads the same orphaned snapshot as
	// empty — retention is the ledger's, not the snapshot's.
	total, members, err = WorkspaceTreeCPU(orphaned, 100, 7, 10, nil, read)
	if err != nil {
		t.Fatalf("stateless sample: %v", err)
	}
	if total != 0 || len(members) != 0 {
		t.Fatalf("stateless total = %v — proving the retention, not the snapshot, carried the orphan", total)
	}
	// The agent-server's own session must never enter the retained set: its
	// children (code-server) are members but share the server's SID, and
	// retaining it would admit every future probe exec.
	ledger = &TreeLedger{}
	withServer := map[int]Process{
		10:  {PID: 10, PPID: 1, SID: 10, Comm: "af"},
		50:  {PID: 50, PPID: 10, SID: 10, Comm: "code-server"},
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
	}
	if _, _, err := WorkspaceTreeCPU(withServer, 100, 7, 10, ledger, read); err != nil {
		t.Fatalf("server-session sample: %v", err)
	}
	if _, ok := ledger.SIDs[10]; ok {
		t.Fatal("the agent-server's session entered the retained set — probe execs would count as work")
	}
}

// A remembered SID is only safe while a live member owns it: once the LAST
// carrier exits, Linux may hand the numeric SID to an unrelated session, and
// the retained-membership check would admit that stranger — and everything it
// spawns — as workspace work, keeping an idle sandbox awake forever. The SID
// must expire when its workspace session ends, i.e. the first sample with no
// carrier in the snapshot (#5571 W11).
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: SIDs are only populated, never pruned, so
// the reused SID admits the stranger's CPU indefinitely.
func TestWorkspaceTreeCPU_RememberedSIDExpiresWithItsSession(t *testing.T) {
	clocks := map[int]ProcClock{
		110: {},
		210: {CPU: 42 * time.Second},
		300: {CPU: 99 * time.Second},
	}
	read := func(pid int) (ProcClock, error) {
		c, ok := clocks[pid]
		if !ok {
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return c, nil
	}
	ledger := &TreeLedger{}
	alive := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		110: {PID: 110, PPID: 100, SID: 110, Comm: "sh"},
		210: {PID: 210, PPID: 110, SID: 110, Comm: "build"},
	}
	if _, _, err := WorkspaceTreeCPU(alive, 100, 7, 10, ledger, read); err != nil {
		t.Fatalf("live pane sample: %v", err)
	}
	if _, ok := ledger.SIDs[110]; !ok {
		t.Fatal("the pane session was not retained")
	}

	// The whole session exits — an empty sample drops the remembered SID.
	empty := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
	}
	if _, _, err := WorkspaceTreeCPU(empty, 100, 7, 10, ledger, read); err != nil {
		t.Fatalf("empty sample: %v", err)
	}
	if _, ok := ledger.SIDs[110]; ok {
		t.Fatal("a SID with no carrier left must expire — the number is dead")
	}

	// An unrelated session that lands the SAME numeric SID is admitted only
	// through the retained set — which no longer names it. The retired pane's
	// own carries still count (that work is the workspace's); the stranger's
	// 99s must not.
	reused := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		300: {PID: 300, PPID: 1, SID: 110, StartID: 30, Comm: "stranger"},
	}
	total, members, err := WorkspaceTreeCPU(reused, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("reused-SID sample: %v", err)
	}
	if total != 42*time.Second || len(members) != 0 {
		t.Fatalf("total = %v members = %d — the recycled SID admitted an unrelated session's work", total, len(members))
	}

	// A carrier still in the snapshot keeps the SID: a zombie build member
	// answers its own session before the last reap lands.
	ledger = &TreeLedger{}
	if _, _, err := WorkspaceTreeCPU(alive, 100, 7, 10, ledger, read); err != nil {
		t.Fatalf("live pane sample: %v", err)
	}
	zombieLeft := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		210: {PID: 210, PPID: 1, SID: 110, Comm: "build"},
	}
	if _, _, err := WorkspaceTreeCPU(zombieLeft, 100, 7, 10, ledger, read); err != nil {
		t.Fatalf("orphaned sample: %v", err)
	}
	if _, ok := ledger.SIDs[110]; !ok {
		t.Fatal("a SID with a carrier still in the snapshot must stay remembered")
	}
}

// The pane retire mid-window case from review: pane A exits after burning
// 100s — its root's reaping charges that CPU to the excluded tmux server —
// while pane B accumulates the same 100s. Without carried contributions the
// two samples read identically and the rate is ZERO for a workload that was
// anything but. The carried map keeps retired contributions in the sum, so
// the total stays a monotonic counter.
func TestWorkspaceTreeCPU_RetiredPaneCPUDoesNotCancelLiveWork(t *testing.T) {
	ledger := &TreeLedger{}
	first := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		110: {PID: 110, PPID: 100, SID: 110, StartID: 11, Comm: "build"},
		111: {PID: 111, PPID: 110, SID: 110, StartID: 14, Comm: "linker"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
	}
	// The fabricated stat table doubles as the zombie probe: a pid deleted
	// from it answers "gone" (reaped), an entry left behind answers with its
	// StartID — a zombie, still present below the snapshot's cutoff.
	entries := map[int]ProcClock{
		110: {StartID: 11, CPU: 100 * time.Second},
		111: {StartID: 14, CPU: 30 * time.Second},
		120: {StartID: 12, CPU: 50 * time.Second},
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
	if total1 != 180*time.Second {
		t.Fatalf("first total = %v, want 180s", total1)
	}

	// Pane A retired WHOLE — root and its child exited in the same interval.
	// The root was reaped (its table row is gone); the child exited but its
	// new parent has not wait()ed yet — a zombie the snapshot drops while
	// its CPU sits in no one's counter. Pane B kept working. A live-only
	// sum reads 150s again — a zero rate for 100s of work (Codex's
	// simultaneous-retirement repro).
	delete(entries, 110)
	entries[120] = ProcClock{StartID: 12, CPU: 150 * time.Second}
	second := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
	}
	total2, members, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("second sample: %v", err)
	}
	if len(members) != 1 {
		t.Fatalf("members = %d, want just the surviving pane", len(members))
	}
	if total2 != 280*time.Second {
		t.Fatalf("total = %v, want 280s — the retired pane's 100s AND its unreaped child's 30s must still contribute", total2)
	}
	if rate := total2 - total1; rate != 100*time.Second {
		t.Fatalf("delta = %v, want the surviving pane's 100s of work", rate)
	}
	// A recycled pid must not inherit the carry: pane A's pid reused by a NEW
	// process carries a different startID, so the dead A's 100s stays AND the
	// new process counts only its own clock — keyed on the lifetime, not the
	// number. The zombie probe is the same identity check: the recycled
	// entry answers with startID 99, not the dead pane's 11.
	entries[110] = ProcClock{StartID: 99, CPU: 5 * time.Second}
	entries[130] = ProcClock{StartID: 12, CPU: 2 * time.Second}
	third := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		110: {PID: 110, PPID: 100, SID: 110, StartID: 99, Comm: "recycled"},
		130: {PID: 130, PPID: 100, SID: 130, StartID: 12, Comm: "sh"},
	}
	total3, _, err := WorkspaceTreeCPU(third, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("third sample: %v", err)
	}
	if want := 100*time.Second + 30*time.Second + 150*time.Second + 5*time.Second + 2*time.Second; total3 != want {
		t.Fatalf("total = %v, want %v — dead carries stay, and the recycled pid counts only its own clock", total3, want)
	}
	if got := ledger.Carried[TreeProcKey{PID: 110, StartID: 11}].CPU; got != 100*time.Second {
		t.Fatalf("the dead pane's carry = %v — the recycled pid absorbed it", got)
	}
	if got := ledger.Carried[TreeProcKey{PID: 110, StartID: 99}].CPU; got != 5*time.Second {
		t.Fatalf("the recycled pid's entry = %v — it inherited the predecessor's clock", got)
	}
}

// The fold, not the loss: a member that exits under a SURVIVING member parent
// is reaped by that parent — and a member's clock is children-inclusive, so
// the parent's next reading already contains the child's CPU. Carrying the
// child's last reading on top would count the same work twice (a 100-second
// child under an idle parent would read 100s, then 200s, for zero new work).
func TestWorkspaceTreeCPU_ReapedByAMemberIsNotCountedTwice(t *testing.T) {
	ledger := &TreeLedger{}
	first := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "compiler"},
	}
	// A pid in the table answers the probe (a zombie — still present below
	// the snapshot cutoff); a pid deleted from it is gone for real (reaped).
	entries := map[int]ProcClock{
		120: {StartID: 12, CPU: 50 * time.Second},
		130: {StartID: 13, CPU: 100 * time.Second},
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
	if total1 != 150*time.Second {
		t.Fatalf("first total = %v, want 150s", total1)
	}

	// The compiler EXITS but the shell has not wait()ed yet: it drops out of
	// the snapshot as a zombie while its CPU sits in NO ONE's counter — the
	// parent's children-inclusive clock only grows at reap time. Its final
	// clock (110s — it burned 10 more between the last live reading and
	// exit) still answers the probe, and must REPLACE the stale carry:
	// falling back to the live reading after the reap would lose those 10s.
	entries[130] = ProcClock{StartID: 13, CPU: 110 * time.Second}
	second := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
	}
	total2, members, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("zombie sample: %v", err)
	}
	if len(members) != 1 {
		t.Fatalf("members = %d, want just the surviving shell", len(members))
	}
	if total2 != 160*time.Second {
		t.Fatalf("total = %v, want 160s — the zombie's own clock must still count: nothing has folded it yet", total2)
	}
	if got := ledger.Carried[TreeProcKey{PID: 130, StartID: 13}].CPU; got != 110*time.Second {
		t.Fatalf("the zombie's carry = %v, want its FINAL 110s kept — a stale carry would be lost at the reap", got)
	}

	// THEN the shell reaps it: the stat row is gone and the shell's next
	// children-inclusive reading carries the whole 110s — its Kids counter
	// (cutime+cstime) jumped by exactly the child's final clock at wait(),
	// which is what proves the fold rather than presumes it. Nothing worked
	// at all in this interval — the total must stay FLAT, not +110s.
	delete(entries, 130)
	entries[120] = ProcClock{StartID: 12, CPU: 160 * time.Second, Kids: 110 * time.Second}
	total3, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("reaped sample: %v", err)
	}
	if total3 != 160*time.Second {
		t.Fatalf("total = %v, want 160s — the reaped child's CPU folded into the parent's reading; counting the carry double-books it", total3)
	}

	// And when the PARENT exits a sample later, its frozen carry already
	// holds the child's folded 110s — the child's entry must stay retired or
	// the same work is counted a third time (the three-snapshot repro:
	// 160s → 160s → 270s of phantom work for a quiet machine).
	delete(entries, 120)
	third := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
	}
	total4, _, err := WorkspaceTreeCPU(third, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("parent-exit sample: %v", err)
	}
	if total4 != 160*time.Second {
		t.Fatalf("total = %v, want 160s — the parent's carry already holds the absorbed child; resurrecting it double-books the fold", total4)
	}
}

// The reap can land INSIDE a sample: the parent's member-loop read runs
// first, the departed-child probe runs second, and the wait() that posts
// the fold sits between them. Crediting the child to the stale member
// reading loses the contribution outright — Codex's repro has the total
// stay flat while a sibling pane accumulates the same amount, a zero rate
// over 100 CPU-seconds of real work. The fix re-reads the parent AFTER
// the failed probe and retires the child only when the parent's
// reaped-children counter provably grew by the child's clock; the parent
// is then charged its fresh reading, so the fold lands in the total
// through the parent instead of the carry.
func TestWorkspaceTreeCPU_ReapRacingTheParentReadStillCountsTheFold(t *testing.T) {
	ledger := &TreeLedger{}
	first := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "compiler"},
		140: {PID: 140, PPID: 100, SID: 140, StartID: 14, Comm: "sh"},
	}
	entries := map[int]ProcClock{
		120: {StartID: 12, CPU: 50 * time.Second},
		130: {StartID: 13, CPU: 100 * time.Second},
		140: {StartID: 14, CPU: 200 * time.Second},
	}
	reaped := false
	read := func(pid int) (ProcClock, error) {
		if pid == 130 && reaped {
			// The wait() lands here: the probe discovers the reap AND
			// posts the fold into the parent's counter — AFTER the
			// member loop already read the parent's pre-fold clock.
			entries[120] = ProcClock{StartID: 12, CPU: 150 * time.Second, Kids: 100 * time.Second}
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
	if total1 != 350*time.Second {
		t.Fatalf("first total = %v, want 350s", total1)
	}

	// The compiler exits and is reaped in the same interval; the sibling
	// pane accumulates 100s of real work. The member loop reads the
	// parent's 50s pre-fold clock, THEN the probe finds the child gone.
	reaped = true
	second := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		140: {PID: 140, PPID: 100, SID: 140, StartID: 14, Comm: "sh"},
	}
	entries[140] = ProcClock{StartID: 14, CPU: 300 * time.Second}
	total2, members, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("raced sample: %v", err)
	}
	if total2 != 450*time.Second {
		t.Fatalf("total = %v, want 450s — the fold posted mid-sample must charge through the parent's fresh reading", total2)
	}
	if rate := total2 - total1; rate != 100*time.Second {
		t.Fatalf("delta = %v, want exactly the sibling's 100s — crediting the stale parent reading drops the child and reads 100s of work as idle", rate)
	}
	if e := ledger.Carried[TreeProcKey{PID: 130, StartID: 13}]; !e.Absorbed {
		t.Fatal("the reaped child must be marked absorbed against the proven fold")
	}
	for _, m := range members {
		if m.Process.PID == 120 && m.CPU != 50*time.Second {
			t.Fatalf("the parent's member charge = %v, want its SAMPLED 50s — charging the post-loop reread would double-count folds of already-sampled children", m.CPU)
		}
	}
	if got := ledger.Carried[TreeProcKey{PID: 120, StartID: 12}].CPU; got != 150*time.Second {
		t.Fatalf("the parent's carried entry = %v, want the fresh 150s — a stale entry would undercount after the parent's own exit", got)
	}

	// And the fold, once absorbed, stays flat: both panes keep working,
	// the child never contributes again.
	entries[120] = ProcClock{StartID: 12, CPU: 170 * time.Second, Kids: 100 * time.Second}
	entries[140] = ProcClock{StartID: 14, CPU: 320 * time.Second}
	total3, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("settled sample: %v", err)
	}
	if total3 != 490*time.Second {
		t.Fatalf("total = %v, want 490s — only real work since the fold", total3)
	}
}

// The carry-absorption reread runs AFTER the whole member loop, so it sits
// outside the parent-first ordering that guards the member reads: a SECOND
// child of the same parent can be reaped in that gap, folding a live-sampled
// member's CPU into the refreshed parent clock on top of the departed child
// being proven. Charging the parent at that fresh reading counts the
// live member twice (#5571 W11). The fix keeps the parent's sampled charge
// and credits only the departed child's own contribution.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: the parent's charge was replaced by the
// post-gap reread, returning 350s where 250s of work exists.
func TestWorkspaceTreeCPU_AbsorbRereadDoesNotRecountALiveChild(t *testing.T) {
	ledger := &TreeLedger{}
	first := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "compiler"},
		140: {PID: 140, PPID: 120, SID: 120, StartID: 14, Comm: "linker"},
	}
	entries := map[int]ProcClock{
		120: {StartID: 12, CPU: 50 * time.Second},
		130: {StartID: 13, CPU: 100 * time.Second},
		140: {StartID: 14, CPU: 100 * time.Second},
	}
	reaped := false
	read := func(pid int) (ProcClock, error) {
		if pid == 130 && reaped {
			// The probe finds the departed child gone AND the parent has
			// since reaped BOTH children: the member loop already read the
			// parent (50s, Kids 0) and the still-live linker (100s), so the
			// reread's 250s clock folds the linker on top of its member
			// charge — and the linker itself no longer answers either.
			entries[120] = ProcClock{StartID: 12, CPU: 250 * time.Second, Kids: 200 * time.Second}
			delete(entries, 140)
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		c, ok := entries[pid]
		if !ok {
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return c, nil
	}

	if _, _, err := WorkspaceTreeCPU(first, 100, 7, 10, ledger, read); err != nil {
		t.Fatalf("first sample: %v", err)
	}

	reaped = true
	second := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		140: {PID: 140, PPID: 120, SID: 120, StartID: 14, Comm: "linker"},
	}
	total, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("raced sample: %v", err)
	}
	if total != 250*time.Second {
		t.Fatalf("total = %v, want 250s — the live linker is charged once; the fresh parent reading must not recount it", total)
	}
	if e := ledger.Carried[TreeProcKey{PID: 130, StartID: 13}]; !e.Absorbed {
		t.Fatal("the departed child must still be marked absorbed — its fold is proven")
	}
	if e := ledger.Carried[TreeProcKey{PID: 140, StartID: 14}]; !e.Absorbed {
		t.Fatal("the reaped linker's carry must be retired against the fold it rode inside the retained reread")
	}

	// Now the parent and the linker are both gone. The linker's 100s is
	// inside the parent's frozen 250s carry; its own entry must not spend
	// it a second time.
	delete(entries, 120)
	third := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
	}
	total, _, err = WorkspaceTreeCPU(third, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("departed-parent sample: %v", err)
	}
	if total != 250*time.Second {
		t.Fatalf("total = %v, want 250s — the parent carry already holds the linker's fold; recounting it reads 100s of phantom work", total)
	}
}

// The reconcile that retires a live-sampled member's carry spends real
// counter growth — the fold it proved inside the retained reread posted into
// the parent's reaped-children counter. That spend must be recorded in the
// parent's shared fold claims like a settled pending child's, or the growth
// stays unexplained and a sibling settling NEXT tick passes its own window
// check on it — retiring a carry that never rode inside the charge (#5571
// W11).
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: a member folded during the reread leaves
// its growth unclaimed; a third sibling reaped by init on the next sample is
// then suppressed against the same spent growth, dropping its contribution
// while the pane beside it is doing real work.
func TestWorkspaceTreeCPU_LiveSampledFoldClaimIsRecorded(t *testing.T) {
	ledger := &TreeLedger{}
	first := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "compiler"},
		140: {PID: 140, PPID: 120, SID: 120, StartID: 14, Comm: "linker"},
		150: {PID: 150, PPID: 120, SID: 120, StartID: 15, Comm: "test"},
		160: {PID: 160, PPID: 100, SID: 160, StartID: 16, Comm: "sh"},
	}
	entries := map[int]ProcClock{
		120: {StartID: 12},
		130: {StartID: 13, CPU: 100 * time.Second},
		140: {StartID: 14},
		150: {StartID: 15},
		160: {StartID: 16},
	}
	reaped := false
	read := func(pid int) (ProcClock, error) {
		if pid == 130 && reaped {
			// The probe finds the compiler gone AND the parent has since
			// reaped it AND the linker: the member loop already read the
			// parent's pre-fold clock, so the reread's 250s holds both
			// folds on top of the member charges.
			entries[120] = ProcClock{StartID: 12, CPU: 250 * time.Second, Kids: 200 * time.Second}
			delete(entries, 140)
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
	if total1 != 100*time.Second {
		t.Fatalf("first total = %v, want 100s", total1)
	}

	// The compiler departs; the linker dies under the snapshot and is reaped
	// by the shell in the probe gap. The test binary does 50s of real work.
	reaped = true
	entries[140] = ProcClock{StartID: 14, CPU: 100 * time.Second}
	entries[150] = ProcClock{StartID: 15, CPU: 50 * time.Second}
	second := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		140: {PID: 140, PPID: 120, SID: 120, StartID: 14, Comm: "linker"},
		150: {PID: 150, PPID: 120, SID: 120, StartID: 15, Comm: "test"},
		160: {PID: 160, PPID: 100, SID: 160, StartID: 16, Comm: "sh"},
	}
	total2, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("second sample: %v", err)
	}
	if total2 != 250*time.Second {
		t.Fatalf("second total = %v, want 250s — linker 100 + test 50 + the deferred compiler fold 100", total2)
	}
	if got := ledger.Carried[TreeProcKey{PID: 120, StartID: 12}].KidsClaimed; got != 200*time.Second {
		t.Fatalf("parent KidsClaimed = %v, want 200s — the deferred fold AND the reconciled member fold are both spent", got)
	}

	// The test binary exits and is reaped by INIT — its 50s never posts into
	// the shell's counter, so its carry is legitimate. The 200s the earlier
	// claims spent must NOT cover it. The second pane does 100s of new work.
	delete(entries, 150)
	entries[160] = ProcClock{StartID: 16, CPU: 100 * time.Second}
	third := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		160: {PID: 160, PPID: 100, SID: 160, StartID: 16, Comm: "sh"},
	}
	total3, _, err := WorkspaceTreeCPU(third, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("third sample: %v", err)
	}
	if total3 != 400*time.Second {
		t.Fatalf("third total = %v, want 400s — shell charge 250 + pane work 100 + the init-reaped carry 50", total3)
	}
}

// The symmetric residue of the race fix: a departed member whose probe
// fails but whose parent's reaped-children counter does NOT show the fold
// is not provably absorbed — a transient read failure, a recycled parent
// pid, or a platform without children counters all look alike — so the
// child keeps contributing until a counted parent reading can carry the
// proof. Overcounting is the safe direction; an unprovable suppression is
// how a busy tree reads idle.
func TestWorkspaceTreeCPU_UnprovenFoldStillCarriesTheChild(t *testing.T) {
	ledger := &TreeLedger{}
	first := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "compiler"},
	}
	entries := map[int]ProcClock{
		120: {StartID: 12, CPU: 50 * time.Second},
		130: {StartID: 13, CPU: 100 * time.Second},
	}
	read := func(pid int) (ProcClock, error) {
		c, ok := entries[pid]
		if !ok {
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return c, nil
	}
	if _, _, err := WorkspaceTreeCPU(first, 100, 7, 10, ledger, read); err != nil {
		t.Fatalf("first sample: %v", err)
	}

	// The child drops from the snapshot and the probe fails — but the
	// parent's reaped-children counter is flat: the fold is not provable,
	// so the carried 100s keeps contributing.
	delete(entries, 130)
	second := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},
	}
	total, _, err := WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("unproven sample: %v", err)
	}
	if total != 150*time.Second {
		t.Fatalf("total = %v, want 150s — an unproven fold must not retire the carry", total)
	}
	if e := ledger.Carried[TreeProcKey{PID: 130, StartID: 13}]; e.Absorbed {
		t.Fatal("an unproven fold must not mark the child absorbed")
	}

	// Once the fold does post, the NEXT sample proves it against the same
	// recorded baseline and retires the entry then.
	entries[120] = ProcClock{StartID: 12, CPU: 150 * time.Second, Kids: 100 * time.Second}
	total, _, err = WorkspaceTreeCPU(second, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("proven sample: %v", err)
	}
	if total != 150*time.Second {
		t.Fatalf("total = %v, want 150s — the proven fold charges through the parent", total)
	}
	if e := ledger.Carried[TreeProcKey{PID: 130, StartID: 13}]; !e.Absorbed {
		t.Fatal("the posted fold must retire the child on the next sample")
	}
}

// An unreadable member clock is unmeasurable, and unmeasurable is not quiet:
// the error propagates rather than summing a partial tree.
func TestWorkspaceTreeCPU_UnreadableMemberIsUnknown(t *testing.T) {
	snap := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		110: {PID: 110, PPID: 100, SID: 110, Comm: "cat"},
	}
	boom := errors.New("gone between snapshot and read")
	read := func(pid int) (ProcClock, error) {
		if pid == 110 {
			return ProcClock{}, boom
		}
		return ProcClock{CPU: time.Second}, nil
	}
	if _, _, err := WorkspaceTreeCPU(snap, 100, 7, 10, nil, read); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the member's read failure", err)
	}
}

// TestWorkspaceTreeCPU_MemberReadsAreParentFirst is the live-member half of
// the reap race (#5571 W11): the member list inherits map order, so a child
// could be read before its member parent — a reap between the two reads then
// charges the child's CPU once live AND once folded into the parent's
// children-inclusive clock, and the parent's already-incremented Kids makes
// the duplication invisible to the carry. The fix reads members in ancestor
// order, so the parent's clock is sampled before the child's.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: map order is uncontrolled — with enough
// members it eventually puts the descendant first, and the injected reap
// between the reads produces the phantom sum the finding reported.
func TestWorkspaceTreeCPU_MemberReadsAreParentFirst(t *testing.T) {
	snap := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		120: {PID: 120, PPID: 100, SID: 120, StartID: 12, Comm: "sh"},   // pane root
		130: {PID: 130, PPID: 120, SID: 120, StartID: 13, Comm: "make"}, // subtree member
		140: {PID: 140, PPID: 130, SID: 120, StartID: 14, Comm: "cc1"},  // deeper member
		200: {PID: 200, PPID: 1, SID: 200, StartID: 15, Comm: "orphan"}, // remembered member, no member ancestor
		999: {PID: 999, PPID: 1, SID: 999, Comm: "unrelated"},
	}
	ledger := &TreeLedger{SIDs: map[int]struct{}{120: {}, 200: {}}}
	start := map[int]uint64{100: 7, 120: 12, 130: 13, 140: 14, 200: 15}
	var order []int
	read := func(pid int) (ProcClock, error) {
		order = append(order, pid)
		return ProcClock{StartID: start[pid], CPU: time.Second}, nil
	}
	if _, _, err := WorkspaceTreeCPU(snap, 100, 7, 10, ledger, read); err != nil {
		t.Fatalf("sample: %v", err)
	}
	at := map[int]int{}
	for i, pid := range order {
		at[pid] = i
	}
	for _, pair := range [][2]int{{120, 130}, {130, 140}} {
		if at[pair[0]] > at[pair[1]] {
			t.Fatalf("read order %v puts member %d before its member parent %d — a reap between the reads counts the child twice", order, pair[1], pair[0])
		}
	}

	// The mid-loop interleave the ordering buys: the parent reads first
	// (pre-fold), the reap lands and the child's read fails — the sample
	// refuses rather than reporting 130+140 counted twice.
	reaped := map[int]bool{}
	read = func(pid int) (ProcClock, error) {
		if pid == 120 {
			reaped[140] = true // wait() lands after the parent's read
		}
		if reaped[pid] {
			return ProcClock{}, fmt.Errorf("pid %d is gone", pid)
		}
		return ProcClock{StartID: start[pid], CPU: time.Second}, nil
	}
	if _, _, err := WorkspaceTreeCPU(snap, 100, 7, 10, ledger, read); err == nil {
		t.Fatal("a child reaped between its member parent's read and its own must fail the sample, not be double-counted")
	}

	// And the zombie shape of the same gap: the child still answers with
	// its final clock, so it counts once — and the parent's Kids recorded
	// with its live sample stays pre-fold, so next tick's carry can still
	// prove where the child's CPU went.
	read = func(pid int) (ProcClock, error) {
		if pid == 120 {
			reaped[140] = true
		}
		if reaped[pid] {
			return ProcClock{StartID: 14, CPU: 42 * time.Second}, nil // zombie: final clock, same StartID
		}
		return ProcClock{StartID: start[pid], CPU: time.Second}, nil
	}
	total, _, err := WorkspaceTreeCPU(snap, 100, 7, 10, ledger, read)
	if err != nil {
		t.Fatalf("zombie mid-loop sample: %v", err)
	}
	if total != 45*time.Second {
		t.Fatalf("total = %v, want 45s (120/130/200 live + the zombie's final 42s counted once)", total)
	}
}

// TestWorkspaceTreeCPU_ProbeCommBeforeAndAfterClientRename is #8859: a tmux
// client renames itself to "tmux: client" shortly after exec, so af's probe
// must stay out of the tree under both names — counted, it exits before its
// clock is read and fails the whole sample. "tmux: server" is no probe name
// and stays counted, and a vanished member elsewhere still fails the sample.
func TestWorkspaceTreeCPU_ProbeCommBeforeAndAfterClientRename(t *testing.T) {
	gone := fmt.Errorf("open /proc/11/stat: %w", errors.New("no such file or directory"))
	for _, tc := range []struct {
		comm    string
		counted bool
	}{
		{comm: "tmux", counted: false},
		{comm: "tmux: client", counted: false},
		{comm: "tmux: server", counted: true},
		{comm: "code-server", counted: true},
	} {
		t.Run(tc.comm, func(t *testing.T) {
			snap := map[int]Process{
				10:  {PID: 10, PPID: 1, SID: 10, Comm: "af"},
				11:  {PID: 11, PPID: 10, SID: 10, Comm: tc.comm},
				100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
				110: {PID: 110, PPID: 100, SID: 110, Comm: "sh"},
			}
			// pid 11 has exited by the time its clock is read, the race
			// the issue's daemon log shows.
			total, _, err := WorkspaceTreeCPU(snap, 100, 7, 10, nil, func(pid int) (ProcClock, error) {
				switch pid {
				case 11:
					return ProcClock{}, gone
				case 110:
					return ProcClock{CPU: time.Second}, nil
				}
				return ProcClock{}, fmt.Errorf("pid %d must not be read", pid)
			})
			if tc.counted {
				if err == nil {
					t.Fatalf("comm %q is a workspace member: its vanished clock must fail the sample, got total %v", tc.comm, total)
				}
				return
			}
			if err != nil {
				t.Fatalf("comm %q is af's own probe and must not be read: %v", tc.comm, err)
			}
			if total != time.Second {
				t.Fatalf("total = %v, want 1s (the pane root alone)", total)
			}
		})
	}
}
