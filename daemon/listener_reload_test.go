package daemon

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// TestWebListenerReadsConfigExactlyOncePerRequest is the STRUCTURAL pin for the
// single-snapshot-per-request rule (#2480 PR2): the live handler reads the auth +
// CORS posture EXACTLY ONCE per request, so a config swap landing mid-request can
// never split one authorization across two generations (require_token from one,
// require_loopback_token or cors from the next). A future edit that reintroduces a
// second live read makes this count 2 and trips.
func TestWebListenerReadsConfigExactlyOncePerRequest(t *testing.T) {
	var reads int32
	build := func() requestPosture {
		atomic.AddInt32(&reads, 1)
		return requestPosture{} // nil gate ⇒ authorized; empty cors
	}
	served := false
	h := withLivePosture(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served = true
		w.WriteHeader(http.StatusOK)
	}), build)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/health", nil))

	require.True(t, served, "the request must reach the wrapped handler")
	require.Equal(t, int32(1), atomic.LoadInt32(&reads),
		"the live handler must read the posture exactly once per request (op-entry rule for the request)")
}

// boundWebListeners builds a manager with cfg and binds its web listener through
// webListeners, returning the manager, the listeners, and the resolved bound
// address. Cleanup closes the listeners.
func boundWebListeners(t *testing.T, cfg *config.Config) (*Manager, *webListeners, string) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	m, err := NewManager(cfg)
	require.NoError(t, err)
	wl := newWebListeners(m, newHTTPMux(&controlServer{manager: m}))
	m.webListeners = wl
	failed, err := wl.reconcile(m.Config())
	require.NoError(t, err)
	require.Empty(t, failed)
	t.Cleanup(func() { _ = wl.close() })
	addr := m.lifecycle.snapshot().listeners.TCPBoundAddr
	require.NotEmpty(t, addr, "web listener must be bound")
	return m, wl, addr
}

// loopbackDialAddr rewrites a wildcard bound address to the loopback form a
// client can actually dial: 0.0.0.0 / :: is a bind address, not a
// destination, and http.DefaultClient routes it through HTTP_PROXY on runners
// that define one without a wildcard exemption (#5137 review). The wildcard
// listener accepts loopback, so the same socket is exercised.
//
// loopbackHTTPClient closes the second half of that hole: ProxyFromEnvironment
// can also route a literal loopback dial through HTTP_PROXY when the runner's
// no_proxy lacks 127.0.0.1, and a proxied upgrade is a conn the test's own
// server never accepts — the tracker asserts below then read a tracker no
// client ever reached. A nil-Proxy transport guarantees the dial is direct.
var loopbackHTTPClient = &http.Client{Transport: &http.Transport{Proxy: nil}}

var loopbackDialOpts = &websocket.DialOptions{HTTPClient: loopbackHTTPClient}

func loopbackDialAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	switch host {
	case "0.0.0.0", "::", "":
		return net.JoinHostPort("127.0.0.1", port)
	}
	return addr
}

// reportedAddrListener reports addr from Addr() while accepting on the wrapped
// socket. The two-way swap seams bind real loopback sockets on anonymous ports
// and report the contested endpoints through this wrapper, so no bind in the
// release→rebind gap touches a real contested port — a third-party allocation
// on the shared host (another package's test binary, another test's socket)
// can never win the port the swap is racing for (#6549). Production still
// binds for real; only the test's port claims are deterministic.
type reportedAddrListener struct {
	net.Listener
	addr net.Addr
}

func (l *reportedAddrListener) Addr() net.Addr { return l.addr }

// RealAddr is the wrapped socket's own bound address — what a client can
// actually dial, as opposed to the contested endpoint Addr() reports.
func (l *reportedAddrListener) RealAddr() net.Addr { return l.Listener.Addr() }

// reportedAddrBind binds a real loopback socket on an anonymous port and wraps
// it so Addr() reports address. The requested endpoint is claimed only in wl
// state; the kernel is never asked for it.
func reportedAddrBind(network, address string) (net.Listener, error) {
	real, err := net.Listen(network, "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	resolved, err := net.ResolveTCPAddr(network, address)
	if err != nil {
		real.Close()
		return nil, err
	}
	return &reportedAddrListener{Listener: real, addr: resolved}, nil
}

// getStatus issues a plain GET to http://addr/path and returns the status code.
func getStatus(t *testing.T, addr, path string) int {
	t.Helper()
	resp, err := loopbackHTTPClient.Get("http://" + loopbackDialAddr(addr) + path)
	require.NoError(t, err)
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// TestWebListenerAuthAppliesLiveWithoutRebind proves the decisive property of the
// live-read design (#2480 PR2): a require_token / require_loopback_token tighten
// applies to the NEXT request with no socket rebind — decoupled from the listener,
// so a tightening can never fail in the permissive direction because a rebind failed.
func TestWebListenerAuthAppliesLiveWithoutRebind(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.RequireToken = false
	cfg.RequireLoopbackToken = false
	m, _, addr := boundWebListeners(t, cfg)

	// require_token=false ⇒ a tokenless request is authorized.
	require.Equal(t, http.StatusOK, getStatus(t, addr, "/v1/health"))

	// Tighten live: token mandatory for every peer, loopback included. The address
	// is unchanged, so NO rebind — the live handler reads the new posture per request.
	tightened := *m.Config()
	tightened.RequireToken = true
	tightened.RequireLoopbackToken = true
	m.storeLivePosture(&tightened)

	require.Equal(t, http.StatusUnauthorized, getStatus(t, addr, "/v1/health"),
		"a require_token/require_loopback_token tighten must apply on the next request with no rebind")
	require.Equal(t, addr, m.lifecycle.snapshot().listeners.TCPBoundAddr,
		"the auth tighten must NOT rebind the socket — it is decoupled from the listener")
}

// TestWebListenerRebindsOnListenAddrChange: a listen_addr change rebinds the socket
// in place — the new address serves and the old stops.
func TestWebListenerRebindsOnListenAddrChange(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	m, wl, oldAddr := boundWebListeners(t, cfg)
	require.Equal(t, http.StatusOK, getStatus(t, oldAddr, "/v1/health"))

	freeAddr := heldLoopbackAddr(t, wl)
	next := *m.Config()
	next.ListenAddr = freeAddr
	m.storeLivePosture(&next)

	failed, err := wl.reconcile(&next)
	require.NoError(t, err)
	require.Empty(t, failed)

	newAddr := m.lifecycle.snapshot().listeners.TCPBoundAddr
	require.Equal(t, freeAddr, newAddr, "the listener must rebind to the new address")
	require.Equal(t, http.StatusOK, getStatus(t, newAddr, "/v1/health"), "the new listener serves")

	_, err = http.Get("http://" + oldAddr + "/v1/health")
	require.Error(t, err, "the old listener must stop after a successful rebind")
}

// TestWebListenerRebindFailureKeepsOldListenerServing is THE brick-prevention pin
// (#2480 PR2): a rebind to an unbindable address must keep the OLD listener serving
// and return an actionable error, never leave the daemon unreachable through the
// very API used to fix the address. Bind-new-before-close is the whole point.
func TestWebListenerRebindFailureKeepsOldListenerServing(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	m, wl, oldAddr := boundWebListeners(t, cfg)
	require.Equal(t, http.StatusOK, getStatus(t, oldAddr, "/v1/health"))

	// Occupy a port so a rebind onto it MUST fail with "address already in use".
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer blocker.Close()
	occupied := blocker.Addr().String()

	next := *m.Config()
	next.ListenAddr = occupied
	m.storeLivePosture(&next)

	failed, rerr := wl.reconcile(&next)
	require.Error(t, rerr, "a rebind onto an occupied port must fail")
	require.Contains(t, rerr.Error(), occupied, "the error must name the address")
	require.Contains(t, failed, "network.listen_addr")

	// The property: the OLD listener is still serving — the daemon is not bricked.
	require.Equal(t, http.StatusOK, getStatus(t, oldAddr, "/v1/health"),
		"bind-new-before-close: a failed rebind must keep the old listener serving")
	require.Equal(t, oldAddr, m.lifecycle.snapshot().listeners.TCPBoundAddr,
		"lifecycle must still report the old address after a failed rebind")
}

func TestWebListenersRebindSameAddressAfterListenerDeath(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	m, wl, _ := boundWebListeners(t, cfg)

	tests := []struct {
		name      string
		getHandle func() *tcpListenerHandle
		isBound   func() bool
	}{
		{
			name: "control",
			getHandle: func() *tcpListenerHandle {
				wl.mu.Lock()
				defer wl.mu.Unlock()
				return wl.webHandle
			},
			isBound: func() bool { return m.lifecycle.snapshot().listeners.TCPBound },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handle := tt.getHandle()
			require.NotNil(t, handle)
			require.NoError(t, handle.close())
			require.Eventually(t, func() bool { return !tt.isBound() }, time.Second, 10*time.Millisecond,
				"the done watcher must observe listener death")

			failed, err := wl.reconcile(m.Config())
			require.NoError(t, err)
			require.Empty(t, failed)
			require.Eventually(t, tt.isBound, time.Second, 10*time.Millisecond,
				"reconciling the unchanged configured address must replace the dead listener")
		})
	}
}

type readObservedListener struct {
	net.Listener
	readStarted chan struct{}
}

func (l *readObservedListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &readObservedConn{Conn: conn, readStarted: l.readStarted}, nil
}

type readObservedConn struct {
	net.Conn
	readStarted chan struct{}
	started     atomic.Bool
}

func (c *readObservedConn) Read(p []byte) (int, error) {
	if c.started.CompareAndSwap(false, true) {
		close(c.readStarted)
	}
	return c.Conn.Read(p)
}

func TestWebListenersRetainCloserAfterUnexpectedListenerDeath(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"

	m, err := NewManager(cfg)
	require.NoError(t, err)
	wl := newWebListeners(m, newHTTPMux(&controlServer{manager: m}))
	m.webListeners = wl

	var listener *readObservedListener
	wl.listenTCP = func(network, address string) (net.Listener, error) {
		bound, listenErr := net.Listen(network, address)
		if listenErr != nil {
			return nil, listenErr
		}
		listener = &readObservedListener{Listener: bound, readStarted: make(chan struct{})}
		return listener, nil
	}
	failed, err := wl.reconcile(m.Config())
	require.NoError(t, err)
	require.Empty(t, failed)
	t.Cleanup(func() { _ = wl.close() })

	state := m.lifecycle.snapshot().listeners
	addr := state.TCPBoundAddr
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: localhost\r\n")
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		select {
		case <-listener.readStarted:
			return true
		default:
			return false
		}
	}, time.Second, 10*time.Millisecond, "the server must accept and begin reading the connection")

	require.NoError(t, listener.Close(), "fail the listener without tearing the server down through its handle")
	require.Eventually(t, func() bool {
		wl.mu.Lock()
		defer wl.mu.Unlock()
		return wl.webConfigAddr == ""
	}, time.Second, 10*time.Millisecond, "the done watcher must observe listener death")

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(100*time.Millisecond)))
	_, err = conn.Read(make([]byte, 1))
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	require.True(t, netErr.Timeout(), "the accepted connection must survive listener death before shutdown")

	require.NoError(t, wl.close())
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	_, err = conn.Read(make([]byte, 1))
	require.Error(t, err)
	require.False(t, errors.As(err, &netErr) && netErr.Timeout(),
		"daemon shutdown must still reach and close the accepted connection")
}

func TestWebListenersDisableClosesRetainedServerAfterUnexpectedListenerDeath(t *testing.T) {
	withRetireGrace(t, 200*time.Millisecond)
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"

	m, err := NewManager(cfg)
	require.NoError(t, err)
	wl := newWebListeners(m, newHTTPMux(&controlServer{manager: m}))
	m.webListeners = wl

	var listener *readObservedListener
	wl.listenTCP = func(network, address string) (net.Listener, error) {
		bound, listenErr := net.Listen(network, address)
		if listenErr != nil {
			return nil, listenErr
		}
		listener = &readObservedListener{Listener: bound, readStarted: make(chan struct{})}
		return listener, nil
	}
	failed, err := wl.reconcile(m.Config())
	require.NoError(t, err)
	require.Empty(t, failed)
	t.Cleanup(func() { _ = wl.close() })

	state := m.lifecycle.snapshot().listeners
	addr := state.TCPBoundAddr
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: localhost\r\n")
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		select {
		case <-listener.readStarted:
			return true
		default:
			return false
		}
	}, time.Second, 10*time.Millisecond, "the server must accept and begin reading the connection")

	require.NoError(t, listener.Close(), "fail the listener without tearing the server down through its handle")
	require.Eventually(t, func() bool {
		wl.mu.Lock()
		defer wl.mu.Unlock()
		return wl.webConfigAddr == "" && wl.webHandle != nil
	}, time.Second, 10*time.Millisecond, "listener death must leave only the handle owning the accepted connections")

	disabled := *m.Config()
	disabled.ListenAddr = ""
	m.storeLivePosture(&disabled)
	failed, err = wl.reconcile(&disabled)
	require.NoError(t, err)
	require.Empty(t, failed)

	// The connection now dies at the RETIREMENT DEADLINE rather than the
	// instant reconcile runs (#3722): a config-driven teardown retires its
	// listener so an in-flight reply can flush, and this connection is
	// holding a half-written request that will never finish, so it is
	// exactly the stalled client the deadline exists to evict. The property
	// under test is unchanged — the retained connection must not survive —
	// and shortening the grace keeps the assertion tight rather than
	// widening the read deadline until anything passes. The read window is
	// generous against that 200ms grace on purpose: a slow runner can only
	// make the close LATE, never early, so waiting longer costs nothing and
	// still fails outright if the connection is never closed at all.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = conn.Read(make([]byte, 1))
	var netErr net.Error
	require.Error(t, err)
	require.False(t, errors.As(err, &netErr) && netErr.Timeout(),
		"disabling a dead listener must close its retained accepted connections")
}

// heldTCPListener reserves a listening socket on host's :0 and returns its
// bound address plus a listenTCP-shaped factory that hands THE HELD SOCKET to
// the first bind requesting that address — every other request falls through
// to next. The reserved port never crosses a release→rebind window (#7460 —
// the window is what let a runner's other process take the port between the
// check and the use): the socket holding it IS the socket the code under test
// ends up serving on, so the port can never be lost and the bound address is
// still the reserved one. A reservation no bind ever consumed is closed at
// cleanup; a consumed one belongs to the listener that adopted it and goes
// down with wl.close().
func heldTCPListener(t *testing.T, host string, next func(network, address string) (net.Listener, error)) (string, func(network, address string) (net.Listener, error)) {
	t.Helper()
	held, err := net.Listen("tcp", host+":0")
	require.NoError(t, err)
	addr := held.Addr().String()
	var consumed atomic.Bool
	t.Cleanup(func() {
		if !consumed.Load() {
			_ = held.Close()
		}
	})
	return addr, func(network, address string) (net.Listener, error) {
		if address == addr && consumed.CompareAndSwap(false, true) {
			return held, nil
		}
		return next(network, address)
	}
}

// heldLoopbackAddr installs heldTCPListener on wl's listenTCP so the first
// bind under test that asks for the returned address adopts the reservation
// socket (#7460). Binds of any other address fall through to wl's listenTCP
// as it stood when this was installed.
func heldLoopbackAddr(t *testing.T, wl *webListeners) string {
	t.Helper()
	wl.mu.Lock()
	addr, listenTCP := heldTCPListener(t, "127.0.0.1", wl.listenTCP)
	wl.listenTCP = listenTCP
	wl.mu.Unlock()
	return addr
}

// deadPortAddr reserves a port that stays provably unbound for the whole
// test: a socket held bound to it that is never listen()ed. The kernel
// refuses every other bind to the port — ours included — and refuses every
// client dial, so "an address nothing is serving on" is literally true for
// the test's duration rather than being a released grab any other process
// could win between the release and the use (#7460). host must be an IPv4
// literal; "0.0.0.0" reserves on every interface, "127.0.0.1" on loopback.
func deadPortAddr(t *testing.T, host string) string {
	t.Helper()
	ip := net.ParseIP(host).To4()
	require.NotNil(t, ip, "deadPortAddr needs an IPv4 literal, got %q", host)
	var addr4 [4]byte
	copy(addr4[:], ip)
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, unix.IPPROTO_TCP)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unix.Close(fd) })
	require.NoError(t, unix.Bind(fd, &unix.SockaddrInet4{Addr: addr4}))
	sa, err := unix.Getsockname(fd)
	require.NoError(t, err)
	return net.JoinHostPort(host, strconv.Itoa(sa.(*unix.SockaddrInet4).Port))
}

// The same-port rebind tests (#5140). A listen_addr move that keeps the port and
// overlaps the old bind — wildcard ↔ specific — can never bind-new-before-close:
// a wildcard owns every address on its port, so the new socket meets the old one
// still holding it. Those pairs take the inverse order: release the old listener,
// bind the new, and re-bind the old on failure, so the daemon never reports a
// same-port move as deferred while a port its own socket could have freed is the
// only thing in the way.

// boundPort extracts the kernel-chosen port from a resolved bound address.
func boundPort(t *testing.T, boundAddr string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(boundAddr)
	require.NoError(t, err)
	return port
}

// TestSetListenAddrSamePortNarrowingRepliesOnTheListenerItMoves is the reported
// defect (#5140) end to end over the wire: a remote SetConfigValue narrowing
// network.listen_addr on the SAME port — 0.0.0.0:P to a specific :P — must come
// back 200 on the old connection, name the new address as now-serving, and leave
// it answering. The old listener was released before the new bind, so this is
// also the pin that releasing first still drains the reply that caused it.
//
// RED on master: bind-new-before-close has the new specific bind meet the
// wildcard still owning every address on the port — EADDRINUSE, deferred, and
// the operator is told the daemon is "still serving" an address that nothing
// new will ever reach.
func TestSetListenAddrSamePortNarrowingRepliesOnTheListenerItMoves(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "0.0.0.0:0"
	cfg.AllowUnauthenticatedNetwork = true // #5137: a tokenless wildcard bind needs the opt-in
	m, _, oldBound := boundWebListeners(t, cfg)
	port := boundPort(t, oldBound)
	// Dial the wildcard listener over loopback.
	dialAddr := "127.0.0.1:" + port
	require.Equal(t, http.StatusOK, getStatus(t, dialAddr, "/v1/health"))

	newAddr := "127.0.0.1:" + port
	status, env, raw := postSetConfigValue(t, dialAddr, "network.listen_addr", newAddr)

	require.Equal(t, http.StatusOK, status, "body: %s", raw)
	require.Nil(t, env.Error, "body: %s", raw)
	require.NotNil(t, env.Data, "body: %s", raw)
	require.NotNil(t, env.Data.Result)
	require.Equal(t, newAddr, env.Data.Result.Value, "the reply must echo the value that was written")
	require.Equal(t, newAddr, env.Data.ListenerAddr,
		"the reply must name the address the daemon is now accepting on")

	require.Equal(t, http.StatusOK, getStatus(t, newAddr, "/v1/health"),
		"a same-port narrowing must apply live — the new address serves")
	require.Equal(t, newAddr, m.lifecycle.snapshot().listeners.TCPBoundAddr)
}

// TestWebListenerSamePortNarrowingAppliesLive pins the reconcile-level move:
// wildcard → specific on the same port rebinds in place rather than failing.
func TestWebListenerSamePortNarrowingAppliesLive(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "0.0.0.0:0"
	cfg.AllowUnauthenticatedNetwork = true // #5137: a tokenless wildcard bind needs the opt-in
	m, wl, oldBound := boundWebListeners(t, cfg)
	port := boundPort(t, oldBound)
	require.Equal(t, http.StatusOK, getStatus(t, "127.0.0.1:"+port, "/v1/health"))

	newAddr := "127.0.0.1:" + port
	next := *m.Config()
	next.ListenAddr = newAddr
	m.storeLivePosture(&next)

	failed, err := wl.reconcile(&next)
	require.NoError(t, err, "a same-port narrowing must apply live (#5140)")
	require.Empty(t, failed)

	require.Equal(t, newAddr, m.lifecycle.snapshot().listeners.TCPBoundAddr)
	require.Equal(t, http.StatusOK, getStatus(t, newAddr, "/v1/health"))
}

// TestWebListenerSamePortWideningAppliesLive is the mirror image: specific →
// wildcard on the same port fails bind-first identically (the wildcard meets
// the old specific bind), so it takes the same release-then-bind path.
func TestWebListenerSamePortWideningAppliesLive(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	m, wl, oldAddr := boundWebListeners(t, cfg)
	port := boundPort(t, oldAddr)
	require.Equal(t, http.StatusOK, getStatus(t, oldAddr, "/v1/health"))

	newAddr := "0.0.0.0:" + port
	next := *m.Config()
	next.ListenAddr = newAddr
	next.AllowUnauthenticatedNetwork = true // #5137: the wildcard target needs the opt-in
	m.storeLivePosture(&next)

	failed, err := wl.reconcile(&next)
	require.NoError(t, err, "a same-port widening must apply live (#5140)")
	require.Empty(t, failed)

	// The bound address is the wildcard — which the kernel may report as the
	// IPv4 "0.0.0.0" or the dual-stack "[::]" depending on platform — on the
	// SAME port.
	boundHost, boundP, err := net.SplitHostPort(m.lifecycle.snapshot().listeners.TCPBoundAddr)
	require.NoError(t, err)
	require.Equal(t, port, boundP)
	require.True(t, net.ParseIP(boundHost).IsUnspecified(),
		"the bound host must be a wildcard, got %q", boundHost)
	require.Equal(t, http.StatusOK, getStatus(t, "127.0.0.1:"+port, "/v1/health"),
		"the widened wildcard listener still answers on loopback")
}

// TestWebListenerSamePortRebindFailureRestoresOldListener: when the SAME-port
// new bind cannot succeed even with the port released — here a third party
// holds the new address, expressed through the listen seam — the old address is
// re-bound and the daemon keeps serving on it. The property under test is
// stronger than "still serving": the listener had to be released for the retry,
// so the handle that answers afterwards must be a NEW one — the rollback — not
// the socket that was never touched.
func TestWebListenerSamePortRebindFailureRestoresOldListener(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	m, wl, oldAddr := boundWebListeners(t, cfg)
	port := boundPort(t, oldAddr)

	newAddr := "0.0.0.0:" + port
	// Deny ONLY the requested address, so the release-then-bind retry fails
	// EADDRINUSE and the rollback re-bind of the old address must restore it.
	// The rollback bind itself goes through reportedAddrBind: it reports
	// oldAddr in wl state while the socket lives on an anonymous port, so the
	// freed P can never be claimed by a third party in the release→rebind gap
	// (#6549).
	realBound := map[string]net.Addr{}
	wl.listenTCP = func(network, address string) (net.Listener, error) {
		if address == newAddr {
			return nil, fmt.Errorf("listen %s: %w", address, syscall.EADDRINUSE)
		}
		l, err := reportedAddrBind(network, address)
		if err == nil {
			realBound[address] = l.(*reportedAddrListener).RealAddr()
		}
		return l, err
	}

	wl.mu.Lock()
	released := wl.webHandle
	wl.mu.Unlock()

	next := *m.Config()
	next.ListenAddr = newAddr
	next.AllowUnauthenticatedNetwork = true // #5137: the wildcard target needs the opt-in
	m.storeLivePosture(&next)

	failed, rerr := wl.reconcile(&next)
	require.Error(t, rerr, "the same-port rebind must report failure")
	require.Contains(t, rerr.Error(), "daemon still serving on the previous address")
	require.Contains(t, failed, "network.listen_addr")

	require.Equal(t, http.StatusOK,
		getStatus(t, realBound[oldAddr].String(), "/v1/health"),
		"the rollback re-bind must leave the old address serving")
	require.Equal(t, oldAddr, m.lifecycle.snapshot().listeners.TCPBoundAddr,
		"lifecycle must still report the old bound address after a rollback")
	wl.mu.Lock()
	restored := wl.webHandle
	wl.mu.Unlock()
	require.NotSame(t, released, restored,
		"the listener answering after a rollback is a re-bound socket, not the one that was released")
}

// TestWebListenerDifferentPortBindFailureKeepsSameHandle pins the UNCHANGED
// half of the contract: when the port itself moves, bind-new-before-close is
// the only order tried — a failure must not cost the old listener even a
// release-and-rollback bounce, so the SAME handle still owns it afterwards.
func TestWebListenerDifferentPortBindFailureKeepsSameHandle(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	m, wl, oldAddr := boundWebListeners(t, cfg)

	// Occupy a DIFFERENT port so the rebind onto it fails EADDRINUSE.
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer blocker.Close()

	wl.mu.Lock()
	before := wl.webHandle
	wl.mu.Unlock()

	next := *m.Config()
	next.ListenAddr = blocker.Addr().String()
	m.storeLivePosture(&next)

	failed, rerr := wl.reconcile(&next)
	require.Error(t, rerr, "a rebind onto an occupied different port must fail")
	require.Contains(t, failed, "network.listen_addr")

	wl.mu.Lock()
	after := wl.webHandle
	wl.mu.Unlock()
	require.Same(t, before, after,
		"a different-port failure must leave the old listener untouched — no release-then-bind bounce")
	require.Equal(t, http.StatusOK, getStatus(t, oldAddr, "/v1/health"))
	require.Equal(t, oldAddr, m.lifecycle.snapshot().listeners.TCPBoundAddr)
}

// TestWebListenerSamePortDistinctAddressKeepsSameHandle pins the OTHER half of
// the same-port gate: sharing a port does not make the held listener the cause.
// A move between two DISTINCT specific addresses (127.0.0.1:P → 127.0.0.2:P)
// could have coexisted, so its EADDRINUSE belongs to someone else's socket and
// the healthy listener must not be released on speculation — the SAME handle
// keeps serving, exactly like a different-port failure.
func TestWebListenerSamePortDistinctAddressKeepsSameHandle(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	m, wl, oldAddr := boundWebListeners(t, cfg)
	port := boundPort(t, oldAddr)

	// The conflict on the new address is a third party's, expressed through the
	// listen seam (127.0.0.2 need not be bindable in the test environment).
	newAddr := "127.0.0.2:" + port
	wl.listenTCP = func(network, address string) (net.Listener, error) {
		if address == newAddr {
			return nil, fmt.Errorf("listen %s: %w", address, syscall.EADDRINUSE)
		}
		return net.Listen(network, address)
	}

	wl.mu.Lock()
	before := wl.webHandle
	wl.mu.Unlock()

	next := *m.Config()
	next.ListenAddr = newAddr
	m.storeLivePosture(&next)

	failed, rerr := wl.reconcile(&next)
	require.Error(t, rerr, "a rebind onto an occupied distinct address must fail")
	require.Contains(t, failed, "network.listen_addr")

	wl.mu.Lock()
	after := wl.webHandle
	wl.mu.Unlock()
	require.Same(t, before, after,
		"a same-port failure our listener did not cause must leave it untouched — no release-then-bind bounce")
	require.Equal(t, http.StatusOK, getStatus(t, oldAddr, "/v1/health"))
	require.Equal(t, oldAddr, m.lifecycle.snapshot().listeners.TCPBoundAddr)
}

// TestWebListenerSamePortRollbackFailureClearsBoundState: when BOTH the retry
// and the rollback re-bind fail, the daemon has no listener — and its state must
// say so synchronously. The retired listener's done-watcher cannot take wl.mu
// until reconcile returns, so bound state left standing would answer
// ListenerAddress with the very address the error declares dead.
func TestWebListenerSamePortRollbackFailureClearsBoundState(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	m, wl, oldAddr := boundWebListeners(t, cfg)
	port := boundPort(t, oldAddr)

	// Deny the requested address AND the rollback re-bind of the old one.
	newAddr := "0.0.0.0:" + port
	wl.listenTCP = func(network, address string) (net.Listener, error) {
		if address == newAddr || address == oldAddr {
			return nil, fmt.Errorf("listen %s: %w", address, syscall.EADDRINUSE)
		}
		return net.Listen(network, address)
	}

	next := *m.Config()
	next.ListenAddr = newAddr
	next.AllowUnauthenticatedNetwork = true // #5137: the wildcard target needs the opt-in
	m.storeLivePosture(&next)

	failed, rerr := wl.reconcile(&next)
	require.Error(t, rerr, "the rollback failure must surface")
	require.Contains(t, rerr.Error(), "the daemon has no TCP listener")
	require.Contains(t, failed, "network.listen_addr")

	require.Empty(t, wl.listenerAddress("network.listen_addr"),
		"no listener is accepting, so no bound address may be reported")
	require.Empty(t, wl.webConfigAddress())
	require.False(t, m.lifecycle.snapshot().listeners.TCPBound,
		"lifecycle bound state must be cleared synchronously")
	require.Empty(t, m.lifecycle.snapshot().listeners.TCPBoundAddr)

	// The failed listener key is still retryable: a later apply of the same
	// address re-attempts the bind rather than deciding the state matches.
	next2 := *m.Config()
	m.storeLivePosture(&next2)
	wl.listenTCP = net.Listen
	failed, err := wl.reconcile(&next2)
	require.NoError(t, err, "after the state cleared, re-applying retries the bind")
	require.Empty(t, failed)
	require.Equal(t, http.StatusOK, getStatus(t, "127.0.0.1:"+port, "/v1/health"),
		"the retried bind serves on the requested address")
}

// TestWebListenerSamePortLeadingZeroPortAppliesLive: port SPELLINGS the
// validator accepts (config/listen_addr.go lets every net.Listen port form
// through — service names, leading zeros) must compare equal after resolution.
// A "043123" port is the same port as the resolved "43123"; a raw string
// compare would miss the overlap and leave a valid same-port move deferred.
func TestWebListenerSamePortLeadingZeroPortAppliesLive(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "0.0.0.0:0"
	cfg.AllowUnauthenticatedNetwork = true // #5137: a tokenless wildcard bind needs the opt-in
	m, wl, oldBound := boundWebListeners(t, cfg)
	port := boundPort(t, oldBound)

	newAddr := "127.0.0.1:0" + port
	next := *m.Config()
	next.ListenAddr = newAddr
	m.storeLivePosture(&next)

	failed, err := wl.reconcile(&next)
	require.NoError(t, err, "a leading-zero spelling of the same port must still take the release path (#5140)")
	require.Empty(t, failed)

	boundHost, boundP, err := net.SplitHostPort(m.lifecycle.snapshot().listeners.TCPBoundAddr)
	require.NoError(t, err)
	require.Equal(t, port, boundP)
	require.Equal(t, "127.0.0.1", boundHost)
	require.Equal(t, http.StatusOK, getStatus(t, "127.0.0.1:"+port, "/v1/health"))
}

// TestWebListenerSamePortIPv6WideningAppliesLive covers the family the OpError
// can lose: net.Listen("tcp", "[::]:P") may report the Addr of its last
// internal bind attempt as 0.0.0.0:P, so the gate must take the requested
// spelling's family — a v6-only listener widening to the v6 wildcard is the
// same overlap shape as the IPv4 narrowing and must apply live.
func TestWebListenerSamePortIPv6WideningAppliesLive(t *testing.T) {
	probe, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback in this environment: %v", err)
	}
	probe.Close()

	cfg := config.DefaultConfig()
	cfg.ListenAddr = "[::1]:0"
	m, wl, oldAddr := boundWebListeners(t, cfg)
	port := boundPort(t, oldAddr)

	newAddr := "[::]:" + port
	next := *m.Config()
	next.ListenAddr = newAddr
	next.AllowUnauthenticatedNetwork = true // #5137: the wildcard target needs the opt-in
	m.storeLivePosture(&next)

	failed, rerr := wl.reconcile(&next)
	require.NoError(t, rerr, "an IPv6 same-port widening must apply live (#5140)")
	require.Empty(t, failed)

	boundHost, boundP, err := net.SplitHostPort(m.lifecycle.snapshot().listeners.TCPBoundAddr)
	require.NoError(t, err)
	require.Equal(t, port, boundP)
	require.True(t, net.ParseIP(boundHost).IsUnspecified())
}

// TestWebListenerSameEndpointRespellingKeepsSandboxCredentials: a change that
// resolves to the identical endpoint (127.0.0.1:43123 → 127.0.0.1:043123) still
// has to release and re-bind the socket — but nothing MOVED, so it must not run
// the move announcement that revokes every sandbox callback credential.
func TestWebListenerSameEndpointRespellingKeepsSandboxCredentials(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	m, wl, oldAddr := boundWebListeners(t, cfg)
	port := boundPort(t, oldAddr)

	_, err := m.sandboxTokens.mint("session-1")
	require.NoError(t, err)
	before := m.sandboxTokens.invalidationCount()

	newAddr := "127.0.0.1:0" + port
	next := *m.Config()
	next.ListenAddr = newAddr
	m.storeLivePosture(&next)

	failed, rerr := wl.reconcile(&next)
	require.NoError(t, rerr, "a respelling of the same endpoint must apply live")
	require.Empty(t, failed)
	require.Equal(t, m.sandboxTokens.invalidationCount(), before,
		"the resolved endpoint never changed, so no credential may be revoked")
	require.Equal(t, http.StatusOK, getStatus(t, oldAddr, "/v1/health"))
	require.Equal(t, newAddr, wl.webConfigAddress())
}

// TestWebListenerSamePortSwapFlushesInflightRequest: releasing the old listener
// before the new bind must not drop a request already IN THE HANDLER on it.
// retire() stops accepting and frees the port synchronously, then drains active
// connections under the usual grace — the same drain a post-bind retire runs,
// just sequenced before the bind — so a request mid-handler across the swap
// still gets its reply. (A request whose headers are only partially read when
// Shutdown begins is dropped by net/http itself — readRequest returns after
// inShutdown is set and the serve loop never runs the handler — which is true
// of every retirement, not just this path.)
func TestWebListenerSamePortSwapFlushesInflightRequest(t *testing.T) {
	// A grace this test can never reach — it is about the DRAIN, not the
	// deadline (same rationale as TestRetiredListenerDrainsAnInFlightRequest).
	withRetireGrace(t, time.Minute)
	m, wl, addr, entered, release := hangingControlListener(t)
	port := boundPort(t, addr)

	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	_, err = fmt.Fprintf(conn, "GET /v1/hang HTTP/1.1\r\nHost: %s\r\n\r\n", addr)
	require.NoError(t, err)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the request never reached the handler")
	}

	// The listener widens on the SAME port — the release-then-bind path — while
	// the request is in the handler…
	next := *m.Config()
	next.ListenAddr = "0.0.0.0:" + port
	next.AllowUnauthenticatedNetwork = true // #5137: the wildcard target needs the opt-in
	m.storeLivePosture(&next)
	failed, err := wl.reconcile(&next)
	require.NoError(t, err, "the same-port widening must succeed while the request is in flight")
	require.Empty(t, failed)

	// …which then finishes, and its reply reaches the client.
	release()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	raw, err := io.ReadAll(conn)
	require.NoError(t, err)
	require.Contains(t, string(raw), "200 OK", "the in-flight reply must reach the client")
	require.Contains(t, string(raw), "drained")

	require.Equal(t, http.StatusOK, getStatus(t, "127.0.0.1:"+port, "/v1/hang"),
		"the widened listener serves on loopback (/v1/hang returns immediately once released)")
}

// A listener rebind, an opt-out and an unexpected death no longer revoke sandbox
// callback credentials (#5571 W3.6): the callback rides the dedicated endpoint,
// not the client listener those events change.
func TestWebListenerChangesKeepSandboxCredentials(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	m, wl, _ := boundWebListeners(t, cfg)
	secret, err := m.sandboxTokens.mint("session-1")
	require.NoError(t, err)
	before := m.sandboxTokens.invalidationCount()
	stillRegistered := func(step string) {
		t.Helper()
		_, ok := m.sandboxTokens.sessionFor(secret)
		require.True(t, ok, "%s must not revoke the sandbox callback credential", step)
		require.Equal(t, before, m.sandboxTokens.invalidationCount(), "%s must not invalidate outstanding credentials", step)
	}

	moved := *m.Config()
	moved.ListenAddr = heldLoopbackAddr(t, wl)
	m.storeLivePosture(&moved)
	failed, err := wl.reconcile(&moved)
	require.NoError(t, err)
	require.Empty(t, failed)
	stillRegistered("a listener rebind")

	off := *m.Config()
	off.ListenAddr = ""
	m.storeLivePosture(&off)
	failed, err = wl.reconcile(&off)
	require.NoError(t, err)
	require.Empty(t, failed)
	stillRegistered("turning the client listener off")
}
