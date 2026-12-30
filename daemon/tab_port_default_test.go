package daemon

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// The default tab-origin pool (#8944). No test here binds a fixed host port:
// every listener goes through the listen seam onto an ephemeral port.

// defaultPoolOf is the default pool of the AF home the test runs in.
func defaultPoolOf(t *testing.T) []int {
	t.Helper()
	home, err := config.GetConfigDir()
	require.NoError(t, err)
	return config.DefaultTabOriginPorts(home)
}

// An unset key gives the default pool; off gives none; an explicit pool wins.
func TestTabOriginPool_UnsetOffExplicit(t *testing.T) {
	m, cs := poolLiveManager(t, nil)
	pool, isDefault, err := m.tabOriginPool()
	require.NoError(t, err)
	assert.True(t, isDefault)
	assert.Equal(t, defaultPoolOf(t), pool)
	port, err := m.tabPortFor(cs, "s1")
	require.NoError(t, err)
	assert.Contains(t, pool, port, "unset: a port of the default pool")

	savePool(t, m, config.TabOriginPortsOff)
	_, isDefault, _ = m.tabOriginPool()
	assert.False(t, isDefault)
	_, err = m.tabPortFor(cs, "s1")
	require.ErrorIs(t, err, errEditorPortsOff, "off")

	savePool(t, m, "9100-9101")
	pool, isDefault, err = m.tabOriginPool()
	require.NoError(t, err)
	assert.False(t, isDefault)
	assert.Equal(t, []int{9100, 9101}, pool)
	port, err = m.tabPortFor(cs, "s1")
	require.NoError(t, err)
	assert.Equal(t, 9100, port, "an explicit pool wins")
}

// Nothing binds a port of the default pool until a tab asks for one.
func TestTabOriginPool_DefaultBindsNothingUntilATabAsks(t *testing.T) {
	m, cs := poolLiveManager(t, nil)
	var binds []int
	real := m.editorPorts.listen
	m.editorPorts.listen = func(p int) (net.Listener, error) {
		binds = append(binds, p)
		return real(p)
	}
	m.bindWebTabPorts(cs)
	result, err := m.ApplyConfig()
	require.NoError(t, err)
	assert.Empty(t, result.Warnings)
	assert.Empty(t, binds, "no allocation yet, so nothing is bound")
	port, err := m.tabPortFor(cs, "s1")
	require.NoError(t, err)
	assert.Equal(t, []int{port}, binds, "only the port the tab asked for")
}

// A port another program holds falls through to the next one, and an owner
// whose port was taken after it got it moves; with every port taken the
// caller gets the bind error, which keeps the mirror.
func TestTabOriginPool_TakenPortFallsThrough(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	pool := defaultPoolOf(t)
	taken := map[int]bool{pool[0]: true, pool[1]: true}
	m, cs := poolLiveManagerInHome(t, taken)
	port, err := m.tabPortFor(cs, "s1")
	require.NoError(t, err)
	assert.Equal(t, pool[2], port, "skips the two taken ports")

	// s1's port is taken by someone else while af is not serving it.
	m.editorPorts.mu.Lock()
	m.editorPorts.dropServerLocked(port)
	delete(m.editorPorts.released, port)
	m.editorPorts.mu.Unlock()
	taken[pool[2]] = true
	moved, err := m.tabPortFor(cs, "s1")
	require.NoError(t, err)
	assert.Equal(t, pool[3], moved)

	for _, p := range pool {
		taken[p] = true
	}
	_, err = m.tabPortFor(cs, "s2")
	require.Error(t, err)
	assert.NotErrorIs(t, err, errEditorPortsOff)
	assert.Contains(t, err.Error(), "bind editor origin port")
}

// The default pool is the same after a restart, and two AF homes draw from
// their own pools.
func TestTabOriginPool_StableShiftAndTwoHomes(t *testing.T) {
	homeA := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", homeA)
	m1, cs1 := poolLiveManagerInHome(t, nil)
	first, err := m1.tabPortFor(cs1, "s1")
	require.NoError(t, err)
	assert.Contains(t, defaultPoolOf(t), first)
	// A restart: a new manager on the same home finds the same pool and port.
	m2, cs2 := poolLiveManagerInHome(t, nil)
	pool2, _, err := m2.tabOriginPool()
	require.NoError(t, err)
	assert.Equal(t, defaultPoolOf(t), pool2)
	again, err := m2.tabPortFor(cs2, "s1")
	require.NoError(t, err)
	assert.Equal(t, first, again)

	// A second home on the same machine gets the pool its own path gives.
	homeB := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", homeB)
	m3, cs3 := poolLiveManagerInHome(t, nil)
	pool3, _, err := m3.tabOriginPool()
	require.NoError(t, err)
	assert.Equal(t, config.DefaultTabOriginPorts(homeB), pool3)
	other, err := m3.tabPortFor(cs3, "s1")
	require.NoError(t, err)
	assert.Contains(t, pool3, other)
}

// poolLiveManagerInHome is poolLiveManager in the AF home the test already set.
func poolLiveManagerInHome(t *testing.T, refuse map[int]bool) (*Manager, *controlServer) {
	t.Helper()
	m, err := NewManager(config.DefaultConfig())
	require.NoError(t, err)
	m.editorPorts.listen = func(port int) (net.Listener, error) {
		if refuse[port] {
			return nil, errors.New("address already in use")
		}
		return net.Listen("tcp", "127.0.0.1:0")
	}
	t.Cleanup(func() {
		m.editorPorts.mu.Lock()
		defer m.editorPorts.mu.Unlock()
		for p := range m.editorPorts.servers {
			m.editorPorts.dropServerLocked(p)
		}
	})
	return m, &controlServer{manager: m}
}

// A web UI at a non-loopback address is not offered the default pool: the pane
// gets the "off" answer and Open the mirror. At loopback it is, and Open goes
// to the port only once the web UI says its probe reached it.
func TestTabOriginPool_DefaultOnlyForALoopbackWebUI(t *testing.T) {
	f := newWebTabPortFixture(t, "")
	_, isDefault, _ := f.m.tabOriginPool()
	require.True(t, isDefault)
	fresh := f.newTab(t, "fresh", f.upA.srv.URL+"/app/")
	mirror := webtabPathPrefix + url.PathEscape(f.sid) + "/" + url.PathEscape(fresh) + "/app/"

	mint := func(host, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/tab-origin?session="+url.QueryEscape(f.sid)+"&tab="+url.QueryEscape(fresh), nil)
		req.Host = host
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		f.cs.tabOriginHandler(rec, req)
		return rec
	}
	for _, tc := range []struct{ host, origin string }{
		{"box.tailnet.ts.net", ""},
		{"192.168.1.20:8443", ""},
		{"127.0.0.1:8443", "https://box.tailnet.ts.net"},
	} {
		rec := mint(tc.host, tc.origin)
		assert.Equal(t, http.StatusNotFound, rec.Code, "%+v: %s", tc, rec.Body.String())
		assert.False(t, f.allocated(fresh), "%+v: nothing allocated", tc)

		req := f.openReq(fresh, "&reached=1", fromWebUI)
		req.Host = tc.host
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		open := httptest.NewRecorder()
		f.cs.tabOpenHandler(open, req)
		require.Equal(t, http.StatusSeeOther, open.Code)
		assert.Equal(t, mirror, open.Header().Get("Location"), "%+v: Open goes to the mirror", tc)
	}

	for _, host := range []string{"127.0.0.1:8443", "localhost:8443"} {
		rec := mint(host, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Regexp(t, `"default_pool":\s*true`, rec.Body.String())
	}

	// At loopback, Open without the probe's word goes to the mirror (a click
	// before the probe answered, or a probe that failed), and with it to the port.
	rec := f.open(fresh, fromWebUI)
	require.Equal(t, http.StatusSeeOther, rec.Code)
	assert.Equal(t, mirror, rec.Header().Get("Location"))
	reached := httptest.NewRecorder()
	f.cs.tabOpenHandler(reached, f.openReq(fresh, "&reached=1", fromWebUI))
	require.Equal(t, http.StatusSeeOther, reached.Code)
	loc, err := url.Parse(reached.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, editorPortBootstrapPath, loc.Path)

	// A cross-site page load keeps the flag on its click-through link.
	through := httptest.NewRecorder()
	f.cs.tabOpenHandler(through, f.openReq(fresh, "&reached=1", pageLoadFrom("cross-site")))
	assert.Contains(t, through.Body.String(), "reached=1")
}

// An explicit pool keeps #8941's Open: to the port, with or without the flag,
// and from any address the daemon answers.
func TestTabOriginPool_ExplicitPoolOpenIsUnchanged(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	fresh := f.newTab(t, "fresh", f.upA.srv.URL+"/app/")
	rec := f.open(fresh, fromWebUI)
	require.Equal(t, http.StatusSeeOther, rec.Code)
	loc, err := url.Parse(rec.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, editorPortBootstrapPath, loc.Path)
	assert.NotContains(t, rec.Body.String(), "default_pool")
}

// A default pool with no port to give sends Open to the mirror, not to a page.
func TestTabOriginPool_NoPortInTheDefaultPoolOpensTheMirror(t *testing.T) {
	f := newWebTabPortFixture(t, "")
	fresh := f.newTab(t, "fresh", f.upA.srv.URL+"/")
	f.m.editorPorts.listen = func(int) (net.Listener, error) { return nil, errors.New("address already in use") }
	rec := httptest.NewRecorder()
	f.cs.tabOpenHandler(rec, f.openReq(fresh, "&reached=1", fromWebUI))
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	assert.Equal(t, webtabPathPrefix+url.PathEscape(f.sid)+"/"+url.PathEscape(fresh)+"/", rec.Header().Get("Location"))
}
