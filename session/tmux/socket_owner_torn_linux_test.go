//go:build linux

package tmux

import (
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// tornTable renders a /proc/net/unix reading: header, then each row as
// `Num RefCount Protocol Flags Type St Inode [Path]`.
func tornTable(rows ...[2]string) []byte {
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

// listenerRow is the real table row of a live listener this test holds.
func listenerRow(t *testing.T, sock string) [2]string {
	t.Helper()
	data, err := os.ReadFile("/proc/self/net/unix")
	require.NoError(t, err)
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) == 8 && f[7] == sock {
			return [2]string{f[6], sock}
		}
	}
	t.Fatalf("no table row for %s", sock)
	return [2]string{}
}

// The #8831 verdict, end to end through the probe: this test holds a live
// listener on the socket path, the file is gone so the socket-absent probe
// runs, and the kernel's table reading is torn exactly where the listener's
// row was. On a single read the sweep never saw the row and answered "no
// server running" over a live binder — the verdict that licenses
// destructive cleanup. Fed through the seam, no reading may get there: a
// torn read is retried until one is proved whole, and a table that never
// settles holds the path back and says why.
func TestSocketVerdictNeverNoOwnerOnATornTable(t *testing.T) {
	sock := testguard.SocketPath(t, "torn.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	held := listenerRow(t, sock)
	require.NoError(t, os.Remove(sock), "the file is gone, the binder lives: the probe runs")

	script := func(t *testing.T, read func(i int) []byte) {
		var mu sync.Mutex
		n := 0
		restore := proctree.SetNetUnixReadForTest(func(string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			n++
			return read(n), nil
		})
		t.Cleanup(restore)
	}

	t.Run("torn once", func(t *testing.T) {
		// The first read emitted R, then R was closed and the listener's row
		// slid back past the resume point; every later read is whole.
		script(t, func(i int) []byte {
			if i == 1 {
				return tornTable([2]string{"4000000001", ""})
			}
			return tornTable(held)
		})
		require.False(t, noServerRunningFromAbsent(t, sock),
			"a live binder whose row one read skipped is still claimed")
		s := probeSocketOwners(sock)
		_, named := s.bound[os.Getpid()]
		require.True(t, named || s.unattributedBound > 0,
			"the row reached the matcher: its holder is named, or unattributed when the scan ran out of time")
		require.Zero(t, s.unsettled)
	})

	t.Run("never settles", func(t *testing.T) {
		script(t, func(i int) []byte {
			return tornTable([2]string{strconv.Itoa(4000000000 + i), ""})
		})
		require.False(t, noServerRunningFromAbsent(t, sock),
			"a table that never read whole rules no owner out")
		servers, bound, unidentified, unattributed, unsettled := possibleSocketOwners(sock)
		require.Positive(t, unsettled)
		owners := withUnsettledSocketTables(describeSocketOwners(servers, bound, unidentified, unattributed),
			servers, bound, unidentified, unattributed)
		require.Equal(t, "a tmux server may be running for this user: the kernel's unix-socket table "+
			"changed under every read af made, so no process could be ruled out as its owner", owners,
			"churn alone holds the socket back, and the refusal says so rather than naming a server")
	})
}
