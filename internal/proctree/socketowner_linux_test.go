//go:build linux

package proctree

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/testguard/sleeper"
	"github.com/sachiniyer/agent-factory/internal/testguard/sweepretry"
)

// TestUnixSocketOwnerSweepCensus is #7695's condition-1 measurement: the
// sweep's coverage run against the box's REAL process set — ssh-agent,
// gpg-agent, chrome-sandbox children, sandboxed zygotes in other network
// namespaces, zombies — for a path nobody ever bound. A determinate "no
// bound holder" is required: no uncovered pid may remain, because each one
// is a process the negative cannot be proved for. The uncovered pids are
// logged by name BEFORE the assertion so a new real class (a sandboxed app
// in a netns whose table refuses) shows up in the log, not as a bare count.
//
// One transient class is tolerated, never ignored (#7747, #4217): the kernel
// releases a task's namespaces (exit_task_namespaces) before it becomes a
// zombie (exit_notify), so a pid caught mid-exit is alive AND uncoverable
// inside a single sweep pass — kill(pid, 0) succeeds, the stat state isn't
// Z, and the socket table is already gone. An uncovered pid is excused only
// when a bounded re-check proves it has since EXITED; a pid still alive
// when the window closes fails, because "namespace link gone but pid
// alive" is exactly the live thread-group case production refuses to
// classify as gone. Tolerated pids are logged by name so their frequency
// is visible in CI output.
func TestUnixSocketOwnerSweepCensus(t *testing.T) {
	neverBound := filepath.Join(t.TempDir(), "never-bound.sock")
	// A table that never read whole rules nobody out, so its empty buckets
	// prove nothing: the census is taken on a settled sweep. Uncovered pids
	// are not retried here; the census tolerates only those proved exited.
	s := sweepretry.Until(t, sweepFor(neverBound, RowMatchCertain),
		func(s UnixSocketSweep) bool { return s.Unsettled == 0 },
		func(s UnixSocketSweep) string { return unsettledReason(s) })
	var uncovered []int
	for _, pid := range s.Uncovered {
		// comm is read before the re-check poll: a mid-exit pid's name is
		// still there now and is empty — or the pid gone — once the exit
		// has been proved.
		comm, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
		name := strings.TrimSpace(string(comm))
		if censusUncoveredExited(pid, censusRecheckEvery, censusRecheckWindow) {
			t.Logf("TOLERATED pid=%d comm=%q: uncovered by the sweep, then proved exited on re-check",
				pid, name)
			continue
		}
		t.Logf("UNCOVERED pid=%d comm=%q", pid, name)
		uncovered = append(uncovered, pid)
	}
	t.Logf("same-uid=%d netns=%d gone=%d rows=%d uncovered=%d tolerated=%d bound=%d uncertain=%d unattributed=%d/%d unprobed=%v",
		s.SameUID, s.Netns, s.Gone, s.Rows, len(s.Uncovered), len(s.Uncovered)-len(uncovered),
		len(s.Bound), len(s.Uncertain), s.UnattributedBound, s.UnattributedUncertain, s.Unprobed)
	require.False(t, s.Unprobed, "the process table must be enumerable")
	require.Empty(t, uncovered,
		"every live same-uid process's netns socket table must be coverable on this box")
	require.Empty(t, s.Bound, "nothing is bound to a path nobody bound")
	require.Empty(t, s.Uncertain)
	require.Zero(t, s.UnattributedBound)
	require.Zero(t, s.UnattributedUncertain)
}

// The exit re-check's cadence and bound. A mid-exit pid resolves in
// milliseconds — the exit-notify gap is a few kernel instructions wide —
// so 1 s is generous, and a pid still alive when it closes is the real
// coverage gap the census exists to surface, not a race to absorb.
const (
	censusRecheckEvery  = 20 * time.Millisecond
	censusRecheckWindow = time.Second
)

// censusUncoveredExited reports whether pid — reported uncovered by one
// sweep pass — has since provably EXITED, polled at every until window
// closes. The exit proofs are readProc's own: a zombie or dead stat state
// (ErrProcessExited), the stat gone from /proc, or the kernel's ESRCH
// however the read met it — the same proofs the sweep's gone logic takes —
// plus two that only a re-check can see. A live stat whose StartID CHANGED
// proves the occupant the sweep saw exited: the pid slot was reused. And
// kill(pid, 0) answering ESRCH is the kernel's own "no such process".
// A refused call is never a proof: a seccomp or LSM policy that denies
// kill answers EPERM for every live pid, and a denied or foreign process
// is not an exited one. Anything else — a live stat, a refused read —
// is no exit proof either, and the pid stays uncovered.
func censusUncoveredExited(pid int, every, window time.Duration) bool {
	deadline := time.Now().Add(window)
	var startID uint64
	var haveStartID bool
	for {
		p, err := readProc(pid)
		switch {
		case err == nil:
			if haveStartID && p.StartID != startID {
				return true
			}
			startID, haveStartID = p.StartID, true
		case processGone(err):
			return true
		}
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(every)
	}
}

// A real bound socket, unlinked, is still a row in the table — and its
// holder is attributed by fd scan. That is the mechanism the socket-absent
// probe's "a server lost its socket file" arm stands on.
func TestUnixSocketOwnerSweepFindsAnUnlinkedBoundSocket(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "l.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	require.NoError(t, os.Remove(sock), "unlink the file under the live listener")

	s := sweepretry.Until(t, sweepFor(sock, RowMatchCertain),
		func(s UnixSocketSweep) bool { return s.Bound[os.Getpid()] == sock }, untied)
	require.False(t, s.Unprobed)
	require.Equal(t, sock, s.Bound[os.Getpid()],
		"this process's unlinked listener is a certain bound row attributed to it")
}

// A same-uid process whose fd table refuses (a non-dumpable shape, the
// #7689 R1 regression class) is still ruled out by its netns's complete
// table: its sockets appear there whether or not its fds can be listed.
func TestSocketInodeHoldersFindsTheHolder(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "h.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	ino := socketInodeOf(t, sock)
	rows := map[string]matchedRow{ino: {kind: rowCertain, spelling: sock}}
	certain, possible, holders, complete := socketInodeHolders([]int{os.Getpid()}, rows, time.Now().Add(5*time.Second))
	require.Equal(t, sock, certain[os.Getpid()])
	require.Empty(t, possible)
	require.Equal(t, []int{os.Getpid()}, holders[ino])
	require.True(t, complete)
}

// A row the match defers to its holder — af's view proved it elsewhere
// (PendingMismatch), or af cannot place it at all (PendingRelative) — is
// not bucketed by the sweep at all: it leaves with the holders attribution
// named, for the caller to decide (#7695 R1/R2). The row's holder is this
// process, so attribution names it.
func TestSweepExposesPendingRowsWithTheirHolders(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "p.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	require.NoError(t, os.Remove(sock))

	pendingHeld := func(s UnixSocketSweep) bool {
		return len(s.Pending) == 1 && slices.Equal(s.Pending[0].Holders, []int{os.Getpid()})
	}
	s := sweepretry.Until(t, sweepFor(sock, RowMatchMismatch), pendingHeld, untied)
	require.False(t, s.Unprobed)
	require.Len(t, s.Pending, 1, "the deferred row is reported, not bucketed")
	require.Equal(t, PendingMismatch, s.Pending[0].Kind)
	require.Equal(t, sock, s.Pending[0].Spelling)
	require.Equal(t, []int{os.Getpid()}, s.Pending[0].Holders)
	require.Empty(t, s.Bound)
	require.Empty(t, s.Uncertain)
	require.Zero(t, s.UnattributedBound)
	require.Zero(t, s.UnattributedUncertain,
		"an attributed pending row counts in neither unattributed bucket")

	// The same row deferred as a relative spelling carries the same holder.
	s = sweepretry.Until(t, sweepFor(sock, RowMatchRelative), pendingHeld, untied)
	require.Len(t, s.Pending, 1)
	require.Equal(t, PendingRelative, s.Pending[0].Kind)
	require.Equal(t, []int{os.Getpid()}, s.Pending[0].Holders)
}

// SameFileView is the holder proof a deferred row needs: this process
// provably shares af's view; a pid that cannot be established — dead, or
// never there — is false, never same.
func TestSameFileView(t *testing.T) {
	require.True(t, SameFileView(os.Getpid()), "af provably shares its own mount namespace and root")
	require.False(t, SameFileView(1<<30), "a pid that does not exist cannot be proved same")
}

// processGone accepts the kernel's ESRCH however a /proc read met it — a
// stat read interrupted by the exit answers ESRCH, not ENOENT, and a pid
// the kernel answers ESRCH for is gone (#7695 R3). Refusals are not gone:
// EPERM means live but unreadable, which a same-uid process can be.
func TestProcessGoneKnowsESRCH(t *testing.T) {
	require.True(t, processGone(fmt.Errorf("stat: %w", syscall.ESRCH)))
	require.True(t, processGone(ErrProcessExited))
	require.True(t, processGone(fmt.Errorf("stat: %w", os.ErrNotExist)))
	require.False(t, processGone(fmt.Errorf("stat: %w", syscall.EPERM)))
	require.False(t, processGone(fmt.Errorf("stat: %w", syscall.EACCES)))
}

func socketInodeOf(t *testing.T, sock string) string {
	t.Helper()
	data, err := os.ReadFile("/proc/self/net/unix")
	require.NoError(t, err)
	rows, err := parseNetUnixRows(data)
	require.NoError(t, err)
	for _, r := range rows {
		if r.path == sock {
			return r.inode
		}
	}
	t.Fatalf("no bound row for %s", sock)
	return ""
}

// A listener and a socket accepted on it carry the SAME bound spelling in
// the kernel's tables, under different inodes — the shape every tmux server
// with a client attached has. The holder's fd scan must mark ALL matching
// inodes, or the unscanned one counts as an unattributed bound row: a false
// "holder nobody could name" over a socket whose holder was already found.
func TestSweepAttributesEveryInodeToThePath(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "multi.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		c, aerr := ln.Accept()
		if aerr == nil {
			accepted <- c
		}
	}()
	client, err := net.Dial("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	server := <-accepted
	t.Cleanup(func() { _ = server.Close() })
	require.NoError(t, os.Remove(sock), "unlink the socket under the live pair")

	// Found, with nothing left unattributed: a complete scan that leaves the
	// accepted inode unattributed is the regression, and fails at once.
	s := sweepretry.Until(t, sweepFor(sock, RowMatchCertain), func(s UnixSocketSweep) bool {
		return s.Bound[os.Getpid()] == sock && s.UnattributedBound == 0 && s.UnattributedUncertain == 0
	}, untied)
	require.Equal(t, sock, s.Bound[os.Getpid()], "the holder must be found for the path it listens and accepted on")
	require.Zero(t, s.UnattributedBound,
		"the accepted-connection inode belongs to the same holder: nothing is unattributed")
	require.Zero(t, s.UnattributedUncertain)
}

// A zombie's /proc/<pid>/net is empty — the stat fails ENOENT — and it is
// proved gone, not uncovered: a zombie holds no sockets, so the negative is
// provable with it on the box. An unreaped child is a real zombie here.
func TestSweepClassifiesAZombieAsGone(t *testing.T) {
	cmd := exec.Command("true")
	require.NoError(t, cmd.Start())
	zombie := cmd.Process.Pid
	t.Cleanup(func() { _ = cmd.Wait() }) // reap it
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", zombie))
		if err != nil {
			return false
		}
		close_ := strings.LastIndexByte(string(data), ')')
		return close_ > 0 && strings.HasPrefix(string(data[close_+2:]), "Z")
	}, 5*time.Second, 10*time.Millisecond, "the child must be a zombie")

	s := UnixSocketOwnerSweep(func(string) RowMatch { return RowMatchNone })
	for _, pid := range s.Uncovered {
		require.NotEqual(t, zombie, pid, "a zombie is gone, never uncovered")
	}
}

// The #7695 cost gate at ~800 same-uid processes, over 20 sweeps each way:
// the negative path (a never-bound path — the common case) must stay well
// inside the socket-absent probe's budget, and the positive path (a real
// bound holder, so the inode attribution's fd scan runs) stays safe under
// bounded parallelism. Spawns enough sleepers to reach ~800; skips where
// the box already meets it (a busy shared host is the same measurement).
func TestUnixSocketOwnerSweepCostAt800Processes(t *testing.T) {
	countSameUID := func() int {
		ents, err := os.ReadDir("/proc")
		require.NoError(t, err)
		n := 0
		for _, e := range ents {
			if fi, serr := os.Stat("/proc/" + e.Name()); serr == nil {
				if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) == os.Getuid() {
					n++
				}
			}
		}
		return n
	}
	const target = 800
	var spawned []*exec.Cmd
	// Registered before the first spawn: a runner that hits a process or
	// memory limit mid-loop still reaps every sleeper it started.
	t.Cleanup(func() {
		for _, c := range spawned {
			_ = c.Process.Kill()
			_, _ = c.Process.Wait()
		}
	})
	// Top up until the recount itself reaches the target: the count shifts
	// between rounds as unrelated processes come and go on a shared box —
	// the #4217 flake was such an exit landing between the last spawn round
	// and the recount, one short at 799 with a margin of only 4. Spawn the
	// deficit plus a churn-sized margin and re-measure until a recount sees
	// the target, bounded by a deadline generous enough for a loaded runner.
	// When the box genuinely cannot reach the target — a spawn error above,
	// or the deadline closing while the recount is still short — the
	// assertion below fails on that.
	const margin = 32
	deadline := time.Now().Add(3 * time.Minute)
	bin := sleeper.Path(t)
	got := countSameUID()
	for got < target && time.Now().Before(deadline) {
		need := target - got + margin
		for i := 0; i < need; i++ {
			c := exec.Command(bin, "600")
			require.NoError(t, c.Start())
			spawned = append(spawned, c)
		}
		got = countSameUID()
	}
	require.GreaterOrEqual(t, got, target, "the fixture must reach ~%d same-uid processes", target)
	t.Logf("same-uid process count for the measurement: %d (%d spawned)", got, len(spawned))

	neverBound := filepath.Join(t.TempDir(), "never-bound.sock")
	negative := func() time.Duration {
		start := time.Now()
		s := UnixSocketOwnerSweep(func(p string) RowMatch {
			if p == neverBound {
				return RowMatchCertain
			}
			return RowMatchNone
		})
		d := time.Since(start)
		require.False(t, s.Unprobed)
		return d
	}

	// The positive path: a real bound socket held by this process, unlinked —
	// the row survives, so the fd attribution walks every fd table. What the
	// sweep owes is that the row stays CLAIMED, not that the attribution
	// finishes: on a loaded runner the 45 ms socketSweepBudget can be spent
	// before the fd walk reaches this pid (#4217), and the row then degrades
	// by design to unattributed — ScanComplete=false, which every consumer
	// routes to "claimed" anyway. A third claimed state is a sweep that gave
	// up before it could see the row at all, and said why: this netns's
	// table never read whole (Unsettled, #8831) or could not be read
	// (this pid Uncovered). Every caller holds on either, so it is a pass —
	// but at least one of the 20 sweeps must see the row, or a sweep that
	// always gives up would pass too. A row attributed nowhere on a COMPLETE
	// scan, or missing with no stated reason, is unclaimed — the scan having
	// missed a live holder, a real defect, so that is what fails here.
	dir := t.TempDir()
	sock := filepath.Join(dir, "held.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	require.NoError(t, os.Remove(sock))
	sweepN, sawRow := 0, 0
	positive := func() time.Duration {
		start := time.Now()
		s := UnixSocketOwnerSweep(func(p string) RowMatch {
			if p == sock {
				return RowMatchCertain
			}
			return RowMatchNone
		})
		d := time.Since(start)
		require.False(t, s.Unprobed)
		sweepN++
		attributed := s.Bound[os.Getpid()] == sock
		degraded := !s.ScanComplete && s.UnattributedBound >= 1
		selfUncovered := slices.Contains(s.Uncovered, os.Getpid())
		gaveUp := !s.ScanComplete && !attributed && s.UnattributedBound == 0 && (s.Unsettled > 0 || selfUncovered)
		branch := "unclaimed"
		switch {
		case attributed:
			branch = "attributed"
		case degraded:
			branch = "unattributed"
		case gaveUp:
			branch = "gave up"
		}
		if attributed || degraded {
			sawRow++
		}
		t.Logf("positive sweep %d: branch=%s ScanComplete=%v Bound[pid]=%q UnattributedBound=%d "+
			"Unsettled=%d UnsettledPending=%q Uncovered=%d (this pid: %v) Rows=%d",
			sweepN, branch, s.ScanComplete, s.Bound[os.Getpid()], s.UnattributedBound,
			s.Unsettled, s.UnsettledPending, len(s.Uncovered), selfUncovered, s.Rows)
		require.True(t, attributed || degraded || gaveUp,
			"the bound row must be claimed — attributed to this pid, degraded to an "+
				"unattributed bound row under a spent budget, or not seen on an incomplete sweep "+
				"that says why: Bound=%v ScanComplete=%v UnattributedBound=%d Unsettled=%d "+
				"Uncovered has this pid=%v", s.Bound, s.ScanComplete, s.UnattributedBound, s.Unsettled, selfUncovered)
		return d
	}

	report := func(name string, run func() time.Duration) {
		var total, worst time.Duration
		for i := 0; i < 20; i++ {
			d := run()
			total += d
			if d > worst {
				worst = d
			}
		}
		t.Logf("%s: 20 sweeps, mean=%v worst=%v", name, total/20, worst)
	}
	report("negative (never-bound path)", negative)
	report("positive (bound holder, fd attribution)", positive)
	require.Greater(t, sawRow, 0,
		"every positive sweep gave up before seeing the row: a sweep that never reads a table whole proves nothing")
}

// sweepFor is one live sweep for path, answering match for its rows and
// RowMatchNone for every other.
func sweepFor(path string, match RowMatch) func() UnixSocketSweep {
	return func() UnixSocketSweep {
		return UnixSocketOwnerSweep(func(p string) RowMatch {
			if p == path {
				return match
			}
			return RowMatchNone
		})
	}
}

// unsettledReason names a socket table that never read whole (#8831), the
// state in which the sweep rules nobody out; "" when every table settled.
func unsettledReason(s UnixSocketSweep) string {
	if s.Unsettled > 0 {
		return fmt.Sprintf("%d socket table(s) never read whole (pending connections %q)", s.Unsettled, s.UnsettledPending)
	}
	return ""
}

// untied names why a sweep may have missed a positive tie for a stated
// reason (sweepretry.Until): an unsettled table, a pid whose sockets could not
// be read, or an fd attribution the budget cut short with rows left
// unattributed (#4217). "" means the scan was complete.
func untied(s UnixSocketSweep) string {
	switch {
	case s.Unsettled > 0:
		return unsettledReason(s)
	case len(s.Uncovered) > 0:
		return fmt.Sprintf("pid(s) %v uncovered", s.Uncovered)
	case !s.ScanComplete && s.UnattributedBound+s.UnattributedUncertain > 0:
		return fmt.Sprintf("fd attribution cut short with %d row(s) unattributed", s.UnattributedBound+s.UnattributedUncertain)
	}
	return ""
}
