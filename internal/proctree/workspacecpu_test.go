package proctree

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// cpuTable is a fabricated per-process clock for WorkspaceTreeCPU tests: [0]
// is the own-time answer, [1] the children-inclusive one, and the calls log
// records which accounting each pid was asked for.
type cpuTable map[int][2]time.Duration

func (t cpuTable) read(calls *[][2]int) func(pid int, inclChildren bool) (time.Duration, error) {
	return func(pid int, inclChildren bool) (time.Duration, error) {
		*calls = append(*calls, [2]int{pid, boolToInt(inclChildren)})
		v, ok := t[pid]
		if !ok {
			return 0, fmt.Errorf("no fabricated clock for pid %d", pid)
		}
		return v[boolToInt(inclChildren)], nil
	}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// TestWorkspaceTreeCPU_QuietPanePlusAfChurnReadsIdle is the idle-pause
// regression (#5571 W11): a quiet pane must stay quiet while af's own
// instrumentation churns around it. The tmux server reaps a run-shell job
// every probe tick (its reaped-children clock never sits still) and the
// agent-server reaps the tmux clients it spawned — none of that is pane
// work, so neither may enter the sum. At the same time, a real build's
// exited compiler children — charged to the pane shell at wait() — DO enter
// it, or a just-finished build would read as idle.
func TestWorkspaceTreeCPU_QuietPanePlusAfChurnReadsIdle(t *testing.T) {
	snap := map[int]Process{
		1:   {PID: 1, Comm: "init", SID: 1},
		10:  {PID: 10, PPID: 1, SID: 10, Comm: "af"},
		11:  {PID: 11, PPID: 10, SID: 10, Comm: "tmux"},
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
		110: {PID: 110, PPID: 100, SID: 110, Comm: "cat"},
		120: {PID: 120, PPID: 100, SID: 100, Comm: "sh"},   // live run-shell job — server's session
		121: {PID: 121, PPID: 120, SID: 100, Comm: "curl"}, // the job's own child — also excluded
		200: {PID: 200, PPID: 100, SID: 200, Comm: "sh"},   // busy pane leader
		210: {PID: 210, PPID: 200, SID: 200, Comm: "make"},
		220: {PID: 220, PPID: 1, SID: 200, Comm: "cc1"}, // build child orphaned to init, pane SID kept
		999: {PID: 999, PPID: 1, SID: 999, Comm: "unrelated"},
	}
	const (
		serverOwn    = 2 * time.Second
		serverReaped = 900 * time.Second // churned run-shell children — must NOT count
		agentOwn     = 1 * time.Second
		agentReaped  = 800 * time.Second // reaped probe clients — must NOT count
		paneOwn      = 100 * time.Millisecond
		paneReaped   = 42 * time.Second // the finished build's compilers — MUST count
	)
	clocks := cpuTable{
		1:   {time.Second, time.Second},
		10:  {agentOwn, agentReaped},
		11:  {500 * time.Millisecond, 500 * time.Millisecond},
		100: {serverOwn, serverReaped},
		110: {paneOwn, paneOwn},
		200: {time.Second, time.Second + paneReaped},
		210: {3 * time.Second, 3 * time.Second},
		220: {4 * time.Second, 4 * time.Second},
		999: {time.Hour, time.Hour},
	}
	var calls [][2]int
	total, n, err := WorkspaceTreeCPU(snap, 100, 7, 10, clocks.read(&calls))
	if err != nil {
		t.Fatalf("WorkspaceTreeCPU: %v", err)
	}
	want := agentOwn + 500*time.Millisecond + serverOwn + paneOwn + (time.Second + paneReaped) + 3*time.Second + 4*time.Second
	if total != want {
		t.Fatalf("total = %v, want %v (instrument and tmux-job churn must not enter the sum)", total, want)
	}
	if n != 7 {
		t.Fatalf("processes = %d, want 7 (server, cat pane, busy pane+build+orphan, agent-server+client)", n)
	}
	readAs := map[[2]int]bool{}
	for _, c := range calls {
		readAs[c] = true
	}
	for pid, incl := range map[int]bool{10: false, 11: false, 100: false, 110: true, 200: true, 210: true, 220: true} {
		if !readAs[[2]int{pid, boolToInt(incl)}] {
			t.Fatalf("pid %d was not read with inclChildren=%v", pid, incl)
		}
	}
	for _, pid := range []int{120, 121, 999, 1} {
		if readAs[[2]int{pid, 0}] || readAs[[2]int{pid, 1}] {
			t.Fatalf("pid %d entered the sum — jobs, their children, and non-workspace processes must not be read", pid)
		}
	}
}

// A server that is absent or recycled makes the pane tree unidentifiable:
// the panes may be quiet or orphaned-and-busy, so the probe must error —
// never sum a tree it cannot name.
func TestWorkspaceTreeCPU_UnidentifiedServerIsUnknown(t *testing.T) {
	snap := map[int]Process{
		100: {PID: 100, PPID: 1, SID: 100, StartID: 7, Comm: "tmux: server"},
	}
	read := func(int, bool) (time.Duration, error) { return time.Second, nil }
	if _, _, err := WorkspaceTreeCPU(snap, 100, 8, 10, read); err == nil {
		t.Fatal("a recycled server pid was accepted — a foreign tree could be measured as this workspace")
	}
	if _, _, err := WorkspaceTreeCPU(snap, 300, 1, 10, read); err == nil {
		t.Fatal("a missing server was accepted — orphaned panes would read as nothing running")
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
	read := func(pid int, _ bool) (time.Duration, error) {
		if pid == 110 {
			return 0, boom
		}
		return time.Second, nil
	}
	if _, _, err := WorkspaceTreeCPU(snap, 100, 7, 10, read); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the member's read failure", err)
	}
}
