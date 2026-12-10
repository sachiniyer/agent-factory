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
	total, members, err := WorkspaceTreeCPU(snap, 100, 7, 10, nil, func(pid int) (time.Duration, error) {
		read = append(read, pid)
		v, ok := clocks[pid]
		if !ok {
			return 0, fmt.Errorf("no fabricated clock for pid %d", pid)
		}
		return v, nil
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
	read := func(int) (time.Duration, error) { return time.Second, nil }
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
	read := func(pid int) (time.Duration, error) {
		if pid == 210 {
			return 42 * time.Second, nil
		}
		return 0, nil
	}
	remembered := map[int]struct{}{}
	alive := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		110: {PID: 110, PPID: 100, SID: 110, Comm: "sh"},
		210: {PID: 210, PPID: 110, SID: 110, Comm: "build"},
	}
	if _, _, err := WorkspaceTreeCPU(alive, 100, 7, 10, remembered, read); err != nil {
		t.Fatalf("live pane sample: %v", err)
	}
	if _, ok := remembered[110]; !ok {
		t.Fatal("the pane session was not retained")
	}
	// The pane root exited: the build is init-adopted, and nothing but the
	// retained SID ties it back to the workspace.
	orphaned := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		210: {PID: 210, PPID: 1, SID: 110, Comm: "build"},
		999: {PID: 999, PPID: 1, SID: 999, Comm: "unrelated"},
	}
	total, members, err := WorkspaceTreeCPU(orphaned, 100, 7, 10, remembered, read)
	if err != nil {
		t.Fatalf("orphaned sample: %v", err)
	}
	if total != 42*time.Second || len(members) != 1 {
		t.Fatalf("total = %v members = %d — the dead pane's build dropped out of the sum", total, len(members))
	}
	// And a session NEVER verified — the stranger's own session — stays out.
	if _, ok := remembered[999]; ok {
		t.Fatal("an unverified session entered the retained set")
	}
	// A stateless caller (nil remembered) reads the same orphaned snapshot as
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
	remembered = map[int]struct{}{}
	withServer := map[int]Process{
		10:  {PID: 10, PPID: 1, SID: 10, Comm: "af"},
		50:  {PID: 50, PPID: 10, SID: 10, Comm: "code-server"},
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
	}
	if _, _, err := WorkspaceTreeCPU(withServer, 100, 7, 10, remembered, read); err != nil {
		t.Fatalf("server-session sample: %v", err)
	}
	if _, ok := remembered[10]; ok {
		t.Fatal("the agent-server's session entered the retained set — probe execs would count as work")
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
	read := func(pid int) (time.Duration, error) {
		if pid == 110 {
			return 0, boom
		}
		return time.Second, nil
	}
	if _, _, err := WorkspaceTreeCPU(snap, 100, 7, 10, nil, read); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the member's read failure", err)
	}
}
