//go:build linux

package proctree

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// netUnixTable renders rows as /proc/net/unix prints them:
// `Num RefCount Protocol Flags Type St Inode [Path]`.
func netUnixTable(rows ...[2]string) []byte {
	out := "Num       RefCount Protocol Flags    Type St Inode Path\n"
	for _, r := range rows {
		line := "0000000000000000: 00000002 00000000 00010000 0001 01 " + r[0]
		if r[1] != "" {
			line += " " + r[1]
		}
		out += line + "\n"
	}
	return []byte(out)
}

// scriptNetUnix stands reads in for the kernel's table: the i-th read of
// any table answers script(i).
func scriptNetUnix(t *testing.T, script func(i int) []byte) {
	t.Helper()
	var mu sync.Mutex
	n := 0
	prev := readNetUnix
	readNetUnix = func(string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		n++
		return script(n), nil
	}
	t.Cleanup(func() { readNetUnix = prev })
}

// The torn read #8831 measured: a row R ahead of the resume point leaves
// its bucket between two read() calls, so X, the row after it, is never
// emitted. R was emitted, and it cannot reappear the same — so a later read
// lacking R proves the earlier one torn, and only a read whose every row
// reappears is returned.
func TestStableNetUnixTableNeverReturnsATornRead(t *testing.T) {
	x := [2]string{"1001", "/s/x.sock"}
	r := [2]string{"1002", ""}
	y := [2]string{"1003", "/s/y.sock"}

	t.Run("a torn read is retried", func(t *testing.T) {
		scriptNetUnix(t, func(i int) []byte {
			if i == 1 {
				return netUnixTable(r) // R emitted, then closed: X skipped
			}
			return netUnixTable(x)
		})
		data, err := stableNetUnixTable("/proc/self/net/unix", &settleBudget{})
		require.NoError(t, err)
		require.Equal(t, netUnixTable(x), data, "the read R vanished from is torn; the next is proved whole")
	})

	t.Run("a bind rehash is a departure too", func(t *testing.T) {
		scriptNetUnix(t, func(i int) []byte {
			if i == 1 {
				return netUnixTable(r) // unbound R…
			}
			return netUnixTable([2]string{r[0], "/s/r.sock"}, x) // …bound since: its row changed
		})
		data, err := stableNetUnixTable("/proc/self/net/unix", &settleBudget{})
		require.NoError(t, err)
		require.Contains(t, string(data), x[1])
	})

	t.Run("an added row proves nothing torn", func(t *testing.T) {
		scriptNetUnix(t, func(i int) []byte {
			if i == 1 {
				return netUnixTable(x)
			}
			return netUnixTable(x, y)
		})
		data, err := stableNetUnixTable("/proc/self/net/unix", &settleBudget{})
		require.NoError(t, err)
		require.Equal(t, netUnixTable(x), data, "an insertion repeats a row, it never hides one")
	})

	// The #8832 review's real-kernel shape: a waiting connection is a row
	// (0, P) — inode 0 until accept() grafts a socket, beside its listener's
	// path — so two waiting connections to one listener share a key. A's
	// only departed row is one of them, accepted and closed between A's
	// read() calls; B still holds the other, so every key of A reappears in
	// B although A skipped x. A read holding an inode-0 row is never proof.
	pending := [2]string{"0", "/s/srv"}
	t.Run("a departed waiting connection masked by another is never proof", func(t *testing.T) {
		scriptNetUnix(t, func(i int) []byte {
			if i == 1 {
				return netUnixTable(pending) // torn: x skipped, the departed (0, P) emitted
			}
			return netUnixTable(pending, x) // the mask keeps (0, P) alive
		})
		data, err := stableNetUnixTable("/proc/self/net/unix", &settleBudget{})
		require.ErrorIs(t, err, errNetUnixUnsettled, "A's every key reappears in B, yet A skipped x")
		require.Nil(t, data)
		var ue *netUnixUnsettledError
		require.ErrorAs(t, err, &ue)
		require.Equal(t, []string{pending[1]}, ue.pending, "the waiting connection that held every read back is named")
	})

	t.Run("a waiting connection that clears lets the next read prove itself", func(t *testing.T) {
		scriptNetUnix(t, func(i int) []byte {
			switch i {
			case 1:
				return netUnixTable(pending)
			case 2:
				return netUnixTable(pending, x)
			}
			return netUnixTable(x) // accepted: no inode-0 row left
		})
		data, err := stableNetUnixTable("/proc/self/net/unix", &settleBudget{})
		require.NoError(t, err)
		require.Equal(t, netUnixTable(x), data, "only a read with no inode-0 row may be A")
	})

	t.Run("an inode-0 row in B is harmless", func(t *testing.T) {
		scriptNetUnix(t, func(i int) []byte {
			if i == 1 {
				return netUnixTable(x)
			}
			return netUnixTable(pending, x)
		})
		data, err := stableNetUnixTable("/proc/self/net/unix", &settleBudget{})
		require.NoError(t, err)
		require.Equal(t, netUnixTable(x), data)
	})

	t.Run("a re-read past the settle budget is never made", func(t *testing.T) {
		scriptNetUnix(t, func(i int) []byte {
			if i == 1 {
				return netUnixTable(r)
			}
			return netUnixTable(x)
		})
		spent := &settleBudget{deadline: time.Now().Add(-time.Millisecond)}
		_, err := stableNetUnixTable("/proc/self/net/unix", spent)
		require.ErrorIs(t, err, errNetUnixUnsettled, "out of time is unsettled, never the unproved first read")
	})

	t.Run("a table that never holds still is an error", func(t *testing.T) {
		scriptNetUnix(t, func(i int) []byte {
			return netUnixTable(x, [2]string{fmt.Sprint(2000 + i), ""})
		})
		_, err := stableNetUnixTable("/proc/self/net/unix", &settleBudget{})
		require.ErrorIs(t, err, errNetUnixUnsettled)
	})
}

// End to end on the sweep: a live listener this process holds, and a table
// read torn exactly where its row was. Before #8831 the sweep parsed the torn
// read, never showed the row to match, and answered a determinate "nobody
// holds it" over a live binder — the verdict that licenses destructive
// cleanup. The row must reach match; and a table that never reads whole
// is unsettled, never a determinate empty.
func TestSweepNeverRulesOutOnATornTable(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "held.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	held := [2]string{socketInodeOf(t, sock), sock}
	match := func(seen *bool) func(string) RowMatch {
		return func(p string) RowMatch {
			if p == sock {
				*seen = true
				return RowMatchCertain
			}
			return RowMatchNone
		}
	}
	determinateEmpty := func(s UnixSocketSweep) bool {
		return !s.Unprobed && len(s.Uncovered) == 0 && s.Unsettled == 0 && len(s.Bound) == 0 && len(s.Uncertain) == 0 &&
			s.UnattributedBound == 0 && s.UnattributedUncertain == 0 && len(s.Pending) == 0
	}

	t.Run("torn once", func(t *testing.T) {
		scriptNetUnix(t, func(i int) []byte {
			if i == 1 {
				return netUnixTable([2]string{"4000000001", ""}) // R emitted, then gone: held skipped
			}
			return netUnixTable(held)
		})
		var seen bool
		s := UnixSocketOwnerSweep(match(&seen))
		require.True(t, seen, "the live listener's row must reach match despite the torn read")
		require.False(t, determinateEmpty(s), "a live binder is never a determinate empty")
	})

	t.Run("a waiting connection that never clears", func(t *testing.T) {
		// A listener that never accepts: its (0, P) row is in every read, so
		// no read is proof — the safe side, and the sweep names P.
		scriptNetUnix(t, func(int) []byte {
			return netUnixTable([2]string{"0", "/s/hung"}, held)
		})
		var seen bool
		s := UnixSocketOwnerSweep(match(&seen))
		require.False(t, seen)
		require.Positive(t, s.Unsettled)
		require.Equal(t, []string{"/s/hung"}, s.UnsettledPending)
		require.False(t, determinateEmpty(s))
	})

	t.Run("torn every time", func(t *testing.T) {
		scriptNetUnix(t, func(i int) []byte {
			return netUnixTable([2]string{fmt.Sprint(4000000000 + i), ""})
		})
		var seen bool
		s := UnixSocketOwnerSweep(match(&seen))
		require.False(t, seen)
		require.Positive(t, s.Unsettled, "a table no read could prove whole is unsettled")
		require.NotContains(t, s.Uncovered, os.Getpid(),
			"churn is not a process af could not read: it is reported apart")
		require.False(t, determinateEmpty(s))
	})
}
