package daemon

import (
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// addrInUse is the error net.Listen returns for a port something still holds.
func addrInUse(port int) error {
	return &net.OpError{Op: "listen", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port},
		Err: os.NewSyscallError("bind", syscall.EADDRINUSE)}
}

// heldListen makes listen on port fail EADDRINUSE for the first `held` calls (all
// of them when held < 0), counting every call on it.
func heldListen(f *webTabPortFixture, port, held int) *int {
	calls := 0
	f.m.editorPorts.listen = func(p int) (net.Listener, error) {
		if p == port {
			calls++
			if held < 0 || calls <= held {
				return nil, addrInUse(p)
			}
		}
		return net.Listen("tcp", "127.0.0.1:0")
	}
	return &calls
}

// takeOverGoneTabsPort fills the pool with tabs A, B and a tab that no longer
// exists, and returns the gone tab's port and the owner that will take it back.
func takeOverGoneTabsPort(t *testing.T) (*webTabPortFixture, int, string) {
	f := newWebTabPortFixture(t, "9100-9102")
	port, err := f.m.tabPortFor(f.cs, webTabPortOwner(f.sid, "0000000000000000"))
	require.NoError(t, err)
	return f, port, webTabPortOwner(f.sid, "1111111111111111")
}

// #8932: taking back a deleted tab's port closes its listener and binds the port
// again at once, and a child the daemon forked that has not reached exec yet can
// still hold the socket for that moment. A port af itself just released is
// served again rather than refused.
func TestTabPort_APortJustReleasedIsBoundAgainWhenBrieflyHeld(t *testing.T) {
	f, port, next := takeOverGoneTabsPort(t)
	old := f.m.editorPorts.servers[port]
	require.NotNil(t, old)
	calls := heldListen(f, port, 2)

	got, err := f.m.tabPortFor(f.cs, next)
	require.NoError(t, err)
	assert.Equal(t, port, got)
	assert.Equal(t, 3, *calls, "retried until the bind succeeded")
	srv := f.m.editorPorts.servers[port]
	require.NotNil(t, srv)
	assert.NotSame(t, old, srv, "the old tab's server is not the one serving")
	assert.Empty(t, f.m.editorPorts.released, "the mark goes once the port is bound")
}

// A port that stays held — another program took it — is still refused with the
// present message, within the short wait, and the next ask fails at once.
func TestTabPort_APortThatStaysHeldIsRefusedPromptly(t *testing.T) {
	f, port, next := takeOverGoneTabsPort(t)
	calls := heldListen(f, port, -1)

	start := time.Now()
	_, err := f.m.tabPortFor(f.cs, next)
	require.Error(t, err)
	assert.Less(t, time.Since(start), time.Second)
	assert.Contains(t, err.Error(), "bind editor origin port")
	assert.Contains(t, err.Error(), "on loopback")
	assert.ErrorIs(t, err, syscall.EADDRINUSE)
	assert.Nil(t, f.m.editorPorts.servers[port], "nothing serves the port")

	*calls = 0
	_, err = f.m.tabPortFor(f.cs, next)
	require.ErrorIs(t, err, syscall.EADDRINUSE)
	assert.Equal(t, 1, *calls, "one grace per release: a held port fails fast after it")
}

// A port af never served gets no grace: something else holds it.
func TestTabPort_APortNeverReleasedIsRefusedAtOnce(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9102")
	free := 9102
	if f.portA == free || f.portB == free {
		t.Fatalf("fixture took %d", free)
	}
	calls := heldListen(f, free, -1)
	_, err := f.m.tabPortFor(f.cs, webTabPortOwner(f.sid, "0000000000000000"))
	require.ErrorIs(t, err, syscall.EADDRINUSE)
	assert.Equal(t, 1, *calls)
}
