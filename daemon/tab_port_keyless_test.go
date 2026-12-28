package daemon

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setRequireToken publishes the live config with require_token set to on, the
// same publication the control listener's gate reads, and records the default
// loopback web listener as bound, as a serving daemon has it.
func (f *webTabPortFixture) setRequireToken(on bool) {
	c := *f.m.Config()
	c.RequireToken = on
	f.m.storeLivePosture(&c)
	f.m.lifecycle.setTCPBound(c.ListenAddr)
}

// setListenAddr publishes the live config with network.listen_addr set to addr.
func (f *webTabPortFixture) setListenAddr(addr string) {
	c := *f.m.Config()
	c.ListenAddr = addr
	f.m.storeLivePosture(&c)
}

// navigation is a browser's top-level page load of path, started from site.
func navigation(path, site string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Site", site)
	return req
}

// enteredURL is where a keyless entry sends the browser for next.
func enteredURL(next string) string {
	return editorPortBootstrapPath + "?" + keylessEnteredParam + "=1&next=" + url.QueryEscape(next)
}

// restartPorts stands in for a daemon restart: the allocation is read back from
// disk, keys are gone.
func (f *webTabPortFixture) restartPorts(listen func(int) (net.Listener, error)) *editorPortOrigins {
	old := f.m.editorPorts
	old.mu.Lock()
	for p := range old.servers {
		old.dropServerLocked(p)
	}
	old.mu.Unlock()
	restarted := newEditorPortOrigins()
	restarted.listen = listen
	f.m.editorPorts = restarted
	return restarted
}

func freeListen(int) (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }

// #8915: on an install that needs no token, a web tab's own address opens in a
// browser that holds no key, through the bootstrap's steps, and only once.
func TestTabPortKeyless_ANavigationWithoutAKeyEnters(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	f.setRequireToken(false)

	// First visit: no cookie at all. The key and epoch cookies are set, storage is
	// cleared, and the clear page goes on to the entered bootstrap, not the page.
	rec := f.do(f.portA, navigation("/a/?x=1", "none"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	key := editorPortCookie(rec, editorPortCookieName(f.portA))
	epoch := editorPortCookie(rec, editorPortEpochCookieName(f.portA))
	require.NotNil(t, key)
	require.NotNil(t, epoch)
	assert.True(t, key.HttpOnly)
	assert.Equal(t, http.SameSiteStrictMode, key.SameSite)
	assert.Contains(t, rec.Header().Get("Clear-Site-Data"), "storage")
	assert.Contains(t, rec.Body.String(), "entered=1")

	// The entered hop, with the cookie back: on to the requested page.
	rec = f.do(f.portA, navigation(enteredURL("/a/?x=1"), "same-origin"), key, epoch)
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	assert.Equal(t, "/a/?x=1", rec.Header().Get("Location"))
	rec = f.do(f.portA, navigation("/a/?x=1", "same-origin"), key, epoch)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "tab A data", rec.Body.String())

	// A subresource with the keyless key is served too.
	sub := httptest.NewRequest(http.MethodGet, "/data.txt", nil)
	sub.Header.Set("Sec-Fetch-Mode", "cors")
	sub.Header.Set("Sec-Fetch-Site", "same-origin")
	assert.Equal(t, http.StatusOK, f.do(f.portA, sub, key, epoch).Code)

	// The key is this tab's alone.
	assert.Equal(t, http.StatusUnauthorized,
		f.do(f.portB, func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.Header.Set("Sec-Fetch-Mode", "cors")
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			return r
		}(), &http.Cookie{Name: editorPortCookieName(f.portB), Value: key.Value}).Code)
}

// A stale cookie (a restart voided it) and a wrong one are treated as none.
func TestTabPortKeyless_AStaleOrWrongCookieIsTreatedAsNone(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	key, epoch, _ := f.bootstrap(t, f.tabA, f.portA)
	f.setRequireToken(false)
	f.restartPorts(freeListen)

	for name, held := range map[string]*http.Cookie{
		"stale after a restart": key,
		"wrong":                 {Name: key.Name, Value: "wrong"},
	} {
		rec := f.do(f.portA, navigation("/a/", "none"), held, epoch)
		// The epoch is persisted, so the browser's storage is this tab's: no clear page.
		require.Equal(t, http.StatusSeeOther, rec.Code, name)
		assert.Equal(t, enteredURL("/a/"), rec.Header().Get("Location"), name)
		fresh := editorPortCookie(rec, key.Name)
		require.NotNil(t, fresh, name)
		assert.NotEqual(t, key.Value, fresh.Value, name)
		assert.NotEqual(t, "wrong", fresh.Value, name)
	}

	// A pane reloading its stale bootstrap URL enters the same way, at its next.
	rec := f.do(f.portA, navigation(editorPortBootstrapPath+"?t=spent&next=%2Fa%2F", "same-site"), key, epoch)
	require.Equal(t, http.StatusSeeOther, rec.Code)
	assert.Equal(t, enteredURL("/a/"), rec.Header().Get("Location"))
}

// A keyless entry on a port whose browser storage belongs to a previous owner
// clears it, as the bootstrap does.
func TestTabPortKeyless_AReusedPortClearsStorage(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	_, oldEpoch, _ := f.bootstrap(t, f.tabA, f.portA)
	f.setRequireToken(false)
	// The port was handed to a new owner since: its epoch changed.
	f.m.editorPorts.mu.Lock()
	f.m.editorPorts.epochs[f.portA] = "a-later-owner"
	f.m.editorPorts.mu.Unlock()

	rec := f.do(f.portA, navigation("/a/", "none"), oldEpoch)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Header().Get("Clear-Site-Data"), "storage")
	assert.Contains(t, rec.Body.String(), "localStorage.clear()")
	assert.Equal(t, "a-later-owner", editorPortCookie(rec, editorPortEpochCookieName(f.portA)).Value)
}

// A browser that drops cookies gets a notice at the entered hop, not a loop.
func TestTabPortKeyless_ABrowserThatDropsCookiesDoesNotLoop(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	f.setRequireToken(false)
	rec := f.do(f.portA, navigation(enteredURL("/a/"), "same-origin"))
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Empty(t, rec.Header().Get("Location"))
	assert.Nil(t, editorPortCookie(rec, editorPortCookieName(f.portA)), "no second entry")
	assert.Contains(t, rec.Body.String(), "did not keep")
}

// A navigation another website started gets a link, not the tab; one without
// fetch metadata enters only when its Referer is this origin.
func TestTabPortKeyless_ACrossSiteNavigationGetsAClickThrough(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	f.setRequireToken(false)
	assertClickThrough := func(rec *httptest.ResponseRecorder, what string) {
		t.Helper()
		require.Equal(t, http.StatusOK, rec.Code, what)
		assert.Contains(t, rec.Body.String(), `<a href="/a/?x=1&amp;y=2">Open the web tab</a>`, what)
		assert.Nil(t, editorPortCookie(rec, editorPortCookieName(f.portA)), what)
		assert.Contains(t, rec.Header().Get("Content-Security-Policy"), "frame-ancestors", what)
		assert.Equal(t, "same-origin", rec.Header().Get("Referrer-Policy"), what)
	}
	assertClickThrough(f.do(f.portA, navigation("/a/?x=1&y=2", "cross-site")), "cross-site")

	bare := httptest.NewRequest(http.MethodGet, "/a/?x=1&y=2", nil)
	bare.Host = "box.tailnet.ts.net:9100"
	assertClickThrough(f.do(f.portA, bare), "no metadata, no Referer")
	foreign := httptest.NewRequest(http.MethodGet, "/a/?x=1&y=2", nil)
	foreign.Host = "box.tailnet.ts.net:9100"
	foreign.Header.Set("Referer", "http://evil.example/")
	assertClickThrough(f.do(f.portA, foreign), "no metadata, another site's Referer")

	clicked := httptest.NewRequest(http.MethodGet, "/a/", nil)
	clicked.Host = "box.tailnet.ts.net:9100"
	clicked.Header.Set("Referer", "http://box.tailnet.ts.net:9100/a/")
	rec := f.do(f.portA, clicked)
	assert.NotNil(t, editorPortCookie(rec, editorPortCookieName(f.portA)), "the link's own click enters")
}

// Only a GET navigation enters without a key.
func TestTabPortKeyless_ANonNavigationIsRefused(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	f.setRequireToken(false)
	fetch := httptest.NewRequest(http.MethodGet, "/data.txt", nil)
	fetch.Header.Set("Sec-Fetch-Mode", "cors")
	fetch.Header.Set("Sec-Fetch-Site", "same-origin")
	ws := httptest.NewRequest(http.MethodGet, "/ws", nil)
	ws.Header.Set("Connection", "Upgrade")
	ws.Header.Set("Upgrade", "websocket")
	post := httptest.NewRequest(http.MethodPost, "/a/", strings.NewReader("x"))
	post.Header.Set("Sec-Fetch-Site", "same-origin")
	post.Header.Set("Sec-Fetch-Mode", "navigate")
	for name, req := range map[string]*http.Request{"fetch": fetch, "websocket": ws, "post": post} {
		rec := f.do(f.portA, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, name)
		assert.Nil(t, editorPortCookie(rec, editorPortCookieName(f.portA)), name)
	}
	assert.Empty(t, f.upA.headers, "nothing reached the dev server")
}

// An editor's port keeps the key on an install that needs no token: it serves a
// shell.
func TestTabPortKeyless_AnEditorPortStillNeedsItsKey(t *testing.T) {
	f := newEditorPortFixture(t)
	require.False(t, f.m.Config().RequireToken, "the fixture is a tokenless install")
	req := navigation("/", "none")
	rec := httptest.NewRecorder()
	f.cs.editorPortHandler(f.portA, rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Nil(t, editorPortCookie(rec, editorPortCookieName(f.portA)))
	assert.Empty(t, f.served)
}

// require_token=true and an armed probation floor keep the key, and turning the
// token on applies to the next request, whatever cookie the browser holds.
func TestTabPortKeyless_ATokenKeepsTheKey(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	refused := func(what string, cookies ...*http.Cookie) {
		t.Helper()
		rec := f.do(f.portA, navigation("/a/", "none"), cookies...)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, what)
		assert.Nil(t, editorPortCookie(rec, editorPortCookieName(f.portA)), what)
	}
	refused("require_token=true")

	f.setRequireToken(false)
	f.m.setTokenFloor(true)
	refused("probation floor armed")
	f.m.setTokenFloor(false)

	// No control listener serves anyone: listen_addr empty, a tokenless network
	// bind refused (#5137), or a listener configured but not bound.
	f.setListenAddr("")
	f.m.lifecycle.clearTCPBound()
	refused("listen_addr empty")
	f.setListenAddr("0.0.0.0:8443")
	f.m.lifecycle.setTCPRefused("0.0.0.0:8443", "refused")
	refused("tokenless network bind refused")
	f.setListenAddr("127.0.0.1:8443")
	f.m.lifecycle.clearTCPBound()
	refused("listener configured but not bound")
	f.setRequireToken(false)

	rec := f.do(f.portA, navigation("/a/", "none"))
	key := editorPortCookie(rec, editorPortCookieName(f.portA))
	epoch := editorPortCookie(rec, editorPortEpochCookieName(f.portA))
	require.NotNil(t, key)
	require.Equal(t, http.StatusOK, f.do(f.portA, navigation("/a/", "same-origin"), key, epoch).Code)

	f.setRequireToken(true)
	refused("token turned on: no key", epoch)
	refused("token turned on: the keyless key", key, epoch)
	// A bootstrap the web UI mints still works.
	k, e, _ := f.bootstrap(t, f.tabA, f.portA)
	assert.Equal(t, http.StatusOK, f.get(f.portA, "/a/", k, e).Code)
}

// The addresses allowed to frame a tab are kept with the allocation, so a pane
// still loads after a restart; the list is validated on load as on write, and a
// store written without it still loads.
func TestTabPortKeyless_FramersSurviveARestart(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	req := httptest.NewRequest(http.MethodPost, "/v1/tab-origin?session="+url.QueryEscape(f.sid)+"&tab="+url.QueryEscape(f.tabA), nil)
	req.Header.Set("Origin", "http://127.0.0.1:8899")
	rec := httptest.NewRecorder()
	f.cs.tabOriginHandler(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	f.restartPorts(freeListen)
	want := "frame-ancestors 'self' http://127.0.0.1:8899"
	assert.Equal(t, want, f.get(f.portA, editorPortProbePath).Header().Get("Content-Security-Policy"))

	// A hand-edited store: the list is filtered and bounded by the write rule, and
	// an owner with no allocation is dropped.
	path, err := editorPortStorePath()
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))
	owner := webTabPortOwner(f.sid, f.tabA)
	doc["framers"] = map[string]any{
		owner: []string{"http://evil\r\nX: y", "javascript:x", "http://a:1", "http://a:1", "http://b:1",
			"http://c:1", "http://d:1", "http://e:1", "http://[::1]:1"},
		"tab:nobody/0000": []string{"http://a:1"},
	}
	data, err = json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	restarted := f.restartPorts(freeListen)
	assert.Equal(t, "frame-ancestors 'self' http://a:1 http://b:1 http://c:1 http://d:1", f.get(f.portA, editorPortProbePath).Header().Get("Content-Security-Policy"))
	_, known := restarted.framers["tab:nobody/0000"]
	assert.False(t, known)

	// An older store with no framers still loads its allocation.
	delete(doc, "framers")
	data, err = json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	restarted = f.restartPorts(freeListen)
	got, ok := restarted.sessionForPort(f.portA)
	assert.True(t, ok)
	assert.Equal(t, owner, got)
	assert.Equal(t, "frame-ancestors 'self'", restarted.frameAncestors(owner))
}

// The ports of live local web tabs listen again at startup; a port that cannot be
// bound is logged and skipped, and a tab that no longer qualifies is not bound.
func TestTabPortKeyless_LiveWebTabPortsAreBoundAtStartup(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	gone := webTabPortOwner(f.sid, "0000000000000000")
	gonePort, err := f.m.tabPortFor(f.cs, gone)
	require.NoError(t, err)
	warnings := captureWarnings(t)
	f.setRequireToken(false)

	var mu sync.Mutex
	var tried []int
	f.restartPorts(func(p int) (net.Listener, error) {
		mu.Lock()
		tried = append(tried, p)
		mu.Unlock()
		if p == f.portB {
			return nil, errors.New("address already in use")
		}
		return freeListen(p)
	})
	f.m.bindWebTabPorts(f.cs)

	e := f.m.editorPorts
	e.mu.Lock()
	_, boundA := e.servers[f.portA]
	_, boundB := e.servers[f.portB]
	_, boundGone := e.servers[gonePort]
	e.mu.Unlock()
	assert.True(t, boundA)
	assert.False(t, boundB)
	assert.False(t, boundGone, "a gone tab's port is not bound")
	assert.NotContains(t, tried, gonePort)
	assert.Contains(t, warnings.String(), "could not be bound")
}

// A tab that was closed, archived or retargeted says so; reloading the web UI
// does not bring it back.
func TestTabPortKeyless_AClosedTabHasItsOwnWording(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	gone := webTabPortOwner(f.sid, "0000000000000000")
	port, err := f.m.tabPortFor(f.cs, gone)
	require.NoError(t, err)
	tok, err := f.m.editorPorts.mintBootstrap(gone)
	require.NoError(t, err)
	boot := f.get(port, editorPortBootstrapPath+"?t="+url.QueryEscape(tok))
	key := editorPortCookie(boot, editorPortCookieName(port))
	epoch := editorPortCookie(boot, editorPortEpochCookieName(port))
	require.NotNil(t, key)

	for name, rec := range map[string]*httptest.ResponseRecorder{
		"with a key": f.get(port, "/", key, epoch),
		"keyless": func() *httptest.ResponseRecorder {
			f.setRequireToken(false)
			return f.do(port, navigation("/", "none"))
		}(),
	} {
		assert.Contains(t, rec.Body.String(), "was closed, archived or pointed off this machine", name)
		assert.NotContains(t, rec.Body.String(), "reload the af web UI", name)
		assert.Empty(t, rec.Header().Values("Content-Security-Policy"), name)
	}
}

// With no control listener serving (listen_addr empty), nothing is bound at
// startup and no port goes keyless.
func TestTabPortKeyless_NoWebListenerBindsNothingAtStartup(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	f.setRequireToken(false)
	f.setListenAddr("")
	f.m.lifecycle.clearTCPBound()
	var tried []int
	f.restartPorts(func(p int) (net.Listener, error) {
		tried = append(tried, p)
		return freeListen(p)
	})
	f.m.bindWebTabPorts(f.cs)
	assert.Empty(t, tried)
	rec := f.do(f.portA, navigation("/a/", "none"))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Nil(t, editorPortCookie(rec, editorPortCookieName(f.portA)))
}

// A web listener that binds only after ready (a retried startup bind), or
// require_token turned off while it stays bound, still gets the live web tabs'
// ports bound, and the watcher stops with the daemon.
func TestTabPortKeyless_AListenerBoundLateBindsThePorts(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	f.setRequireToken(false)
	f.m.lifecycle.clearTCPBound()
	f.restartPorts(freeListen)
	bound := func() bool {
		e := f.m.editorPorts
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.servers[f.portA] != nil && e.servers[f.portB] != nil
	}

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.m.keepWebTabPortsBound(f.cs, stop, 10*time.Millisecond)
	}()
	time.Sleep(50 * time.Millisecond)
	assert.False(t, bound(), "nothing is bound while the listener is down")

	f.m.lifecycle.setTCPBound(f.m.Config().ListenAddr)
	assert.Eventually(t, bound, 5*time.Second, 10*time.Millisecond)

	close(stop)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the watcher did not stop")
	}

	// require_token turned off while the listener stays bound also binds them.
	f.setRequireToken(true)
	f.restartPorts(freeListen)
	stop, done = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		f.m.keepWebTabPortsBound(f.cs, stop, 10*time.Millisecond)
	}()
	time.Sleep(50 * time.Millisecond)
	assert.False(t, bound(), "nothing is bound while the install needs a token")
	f.setRequireToken(false)
	assert.Eventually(t, bound, 5*time.Second, 10*time.Millisecond)
	close(stop)
	<-done
}
