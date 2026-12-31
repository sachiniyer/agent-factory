package daemon

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// upstreamRecorder is a dev server on loopback that remembers what reached it.
type upstreamRecorder struct {
	mu      sync.Mutex
	srv     *httptest.Server
	cookies []string
	queries []string
	paths   []string
	headers []http.Header
}

func newUpstreamRecorder(t *testing.T, body string) *upstreamRecorder {
	t.Helper()
	u := &upstreamRecorder{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.cookies = append(u.cookies, r.Header.Get("Cookie"))
		u.queries = append(u.queries, r.URL.RawQuery)
		u.paths = append(u.paths, r.URL.EscapedPath())
		u.headers = append(u.headers, r.Header.Clone())
		u.mu.Unlock()
		// What a careless or hostile dev server might answer: a grant to everyone,
		// its own cookie, and a cookie named like af's key for another port.
		w.Header().Set("Access-Control-Allow-Origin", "*")
		// Its own CSP (which must keep applying beside af's), a frame-ancestors
		// that would let anyone frame it, and a year of caching.
		w.Header().Set("Content-Security-Policy", "img-src 'self'; frame-ancestors *")
		w.Header().Set("Cache-Control", "max-age=31536000, immutable")
		// A log-out answer: cookies are kept per host, so this would also clear
		// every other port's key cookie (#8962).
		w.Header().Set("Clear-Site-Data", `"cookies", "storage"`)
		w.Header().Add("Set-Cookie", "app=1; Path=/; SameSite=Lax")
		w.Header().Add("Set-Cookie", editorPortCookiePrefix+"9101=forged; Path=/")
		w.Header().Add("Set-Cookie", editorPortCookiePrefix+"epoch_9101=forged; Path=/")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

type webTabPortFixture struct {
	cs           *controlServer
	m            *Manager
	sid, repoID  string
	tabA, tabB   string
	upA, upB     *upstreamRecorder
	portA, portB int
}

// newWebTabPortFixture builds one local session with two loopback web tabs, each
// on its own pool port, served end to end through the real proxy.
func newWebTabPortFixture(t *testing.T, pool string) *webTabPortFixture {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)
	cfg := config.DefaultConfig()
	cfg.TabOriginPorts = pool
	// The keyed path: a web tab's port enters without a key only on an install that
	// needs no token (#8915), which tab_port_keyless_test.go turns on.
	cfg.RequireToken = true
	m, err := NewManager(cfg)
	require.NoError(t, err)
	m.readyOnce.Do(func() { close(m.ready) })
	f := &webTabPortFixture{cs: &controlServer{manager: m}, m: m}
	inst := startedLocalTabInstance(t, m, repo.ID, repoPath, "webports", "af_webports_agent")
	seeded, err := json.Marshal([]session.InstanceData{{ID: inst.ID, Title: "webports", Path: repoPath, Status: session.Running}})
	require.NoError(t, err)
	require.NoError(t, config.LoadState().SaveInstances(repo.ID, seeded))
	f.sid, f.repoID = inst.ID, repo.ID
	f.upA, f.upB = newUpstreamRecorder(t, "tab A data"), newUpstreamRecorder(t, "tab B data")
	for _, tc := range []struct{ name, url string }{{"pa", f.upA.srv.URL}, {"pb", f.upB.srv.URL}} {
		_, err := m.CreateTab(CreateTabRequest{Title: "webports", RepoID: repo.ID, Kind: "web", URL: tc.url, Name: tc.name})
		require.NoError(t, err)
	}
	for _, tab := range inst.GetTabs() {
		switch tab.Name {
		case "pa":
			f.tabA = tab.ID
		case "pb":
			f.tabB = tab.ID
		}
	}
	require.NotEmpty(t, f.tabA)
	require.NotEmpty(t, f.tabB)
	m.editorPorts.listen = func(int) (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }
	t.Cleanup(func() {
		m.editorPorts.mu.Lock()
		defer m.editorPorts.mu.Unlock()
		for p := range m.editorPorts.servers {
			m.editorPorts.dropServerLocked(p)
		}
	})
	f.portA, err = m.tabPortFor(f.cs, webTabPortOwner(f.sid, f.tabA))
	require.NoError(t, err)
	f.portB, err = m.tabPortFor(f.cs, webTabPortOwner(f.sid, f.tabB))
	require.NoError(t, err)
	require.NotEqual(t, f.portA, f.portB)
	return f
}

func (f *webTabPortFixture) do(port int, req *http.Request, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	f.cs.editorPortHandler(port, rec, req)
	return rec
}

func (f *webTabPortFixture) get(port int, path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	return f.do(port, httptest.NewRequest(http.MethodGet, path, nil), cookies...)
}

// bootstrap spends a fresh bootstrap for tab on port and returns its key cookie.
func (f *webTabPortFixture) bootstrap(t *testing.T, tab string, port int) (*http.Cookie, *http.Cookie, string) {
	t.Helper()
	tok, err := f.m.editorPorts.mintBootstrap(webTabPortOwner(f.sid, tab))
	require.NoError(t, err)
	rec := f.get(port, editorPortBootstrapPath+"?t="+url.QueryEscape(tok))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	key := editorPortCookie(rec, editorPortCookieName(port))
	epoch := editorPortCookie(rec, editorPortEpochCookieName(port))
	require.NotNil(t, key)
	require.NotNil(t, epoch)
	assert.True(t, key.HttpOnly)
	assert.Equal(t, http.SameSiteStrictMode, key.SameSite)
	return key, epoch, tok
}

func TestTabPort_WebTabIsServedOnItsOwnOriginWithoutAfCredentials(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	key, epoch, _ := f.bootstrap(t, f.tabA, f.portA)

	rec := f.get(f.portA, "/data.txt?x=1", key, epoch, &http.Cookie{Name: "app", Value: "1"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "tab A data", rec.Body.String())

	// The dev server got the app's own cookie and query, and nothing of af's.
	f.upA.mu.Lock()
	defer f.upA.mu.Unlock()
	require.Len(t, f.upA.cookies, 1)
	assert.Equal(t, "app=1", f.upA.cookies[0])
	assert.Equal(t, "x=1", f.upA.queries[0])
	for _, h := range f.upA.headers {
		for name, values := range h {
			for _, v := range values {
				assert.NotContains(t, v, key.Value, "the tab's key reached the dev server in %s", name)
			}
		}
	}

	res := rec.Result()
	// Its own origin: no CSP sandbox, no relayed grant to other origins, and no
	// embedding from another port.
	assert.Empty(t, res.Header.Get("Access-Control-Allow-Origin"))
	assert.Equal(t, "same-origin", res.Header.Get("Cross-Origin-Resource-Policy"))
	for _, csp := range res.Header.Values("Content-Security-Policy") {
		assert.NotContains(t, csp, "sandbox")
	}
	// The app's cookie is relayed as it set it; the forged af cookies are not.
	var names []string
	for _, c := range res.Cookies() {
		names = append(names, c.Name)
		if c.Name == "app" {
			assert.False(t, c.Secure, "a plain-HTTP pool port must not force Secure on the app's cookie")
			assert.False(t, c.Partitioned)
		}
	}
	assert.Equal(t, []string{"app"}, names)
}

// What a web tab's pool port forwards (#8960 moved these from the *.localhost
// preview origin, which no longer serves web tabs): the path verbatim at the dev
// server's own root, an encoded ".." refused, and the page's own Origin and
// Referer rewritten to the target's address.
func TestTabPort_ForwardsThePathVerbatimAndRewritesItsOwnOrigin(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	key, epoch, _ := f.bootstrap(t, f.tabA, f.portA)
	for _, path := range []string{"/assets/app.js", "/files/a%2Fb.txt", "/assets/bundle..js"} {
		require.Equal(t, http.StatusOK, f.get(f.portA, path, key, epoch).Code, path)
	}
	assert.Equal(t, http.StatusBadRequest, f.get(f.portA, "/%2E%2E%2Fsecret", key, epoch).Code,
		"an encoded .. segment is refused, not forwarded")

	req := httptest.NewRequest(http.MethodPost, "/api/save", strings.NewReader("{}"))
	req.Host = "example.com"
	req.Header.Set("Origin", "http://example.com")
	req.Header.Set("Referer", "http://example.com/app/page?doc=1")
	require.Equal(t, http.StatusOK, f.do(f.portA, req, key, epoch).Code)

	target, err := url.Parse(f.upA.srv.URL)
	require.NoError(t, err)
	f.upA.mu.Lock()
	defer f.upA.mu.Unlock()
	require.Len(t, f.upA.paths, 4, "the refused path never reached the dev server")
	assert.Equal(t, []string{"/assets/app.js", "/files/a%2Fb.txt", "/assets/bundle..js", "/api/save"}, f.upA.paths)
	last := f.upA.headers[len(f.upA.headers)-1]
	assert.Equal(t, "http://"+target.Host, last.Get("Origin"))
	assert.Equal(t, "http://"+target.Host+"/app/page?doc=1", last.Get("Referer"))
	assert.Equal(t, target.Host, last.Get("X-Forwarded-Host"))
}

func TestTabPort_AnotherTabsOrAnEditorsKeyIsRefused(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	keyA, _, _ := f.bootstrap(t, f.tabA, f.portA)
	// Cookies are not port-scoped, so a browser sends tab A's cookie to tab B's
	// port too; tab B's port compares only its own.
	renamed := &http.Cookie{Name: editorPortCookieName(f.portB), Value: keyA.Value}
	assert.Equal(t, http.StatusUnauthorized, f.get(f.portB, "/", renamed).Code)
	assert.Equal(t, http.StatusUnauthorized, f.get(f.portB, "/").Code)
	// A bootstrap for tab A cannot be spent on tab B's port.
	tok, err := f.m.editorPorts.mintBootstrap(webTabPortOwner(f.sid, f.tabA))
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, f.get(f.portB, editorPortBootstrapPath+"?t="+tok).Code)
	f.upB.mu.Lock()
	defer f.upB.mu.Unlock()
	assert.Empty(t, f.upB.cookies, "tab B's dev server was never reached")
}

func TestTabPort_RequestsFromAnotherOriginAreRefused(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	key, epoch, _ := f.bootstrap(t, f.tabA, f.portA)
	other := "http://example.com:9101" // another port of the same host is still another origin
	for _, tc := range []struct {
		name    string
		method  string
		headers map[string]string
		want    int
	}{
		{name: "fetch from another port", method: http.MethodGet, headers: map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "cors", "Origin": other}, want: http.StatusForbidden},
		{name: "script load from another port", method: http.MethodGet, headers: map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "no-cors"}, want: http.StatusForbidden},
		{name: "form post from another site", method: http.MethodPost, headers: map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Origin": other}, want: http.StatusForbidden},
		{name: "post without metadata from another origin", method: http.MethodPost, headers: map[string]string{"Origin": other}, want: http.StatusForbidden},
		{name: "post from an opaque origin", method: http.MethodPost, headers: map[string]string{"Origin": "null"}, want: http.StatusForbidden},
		{name: "websocket from another port", method: http.MethodGet, headers: map[string]string{"Connection": "Upgrade", "Upgrade": "websocket", "Origin": other}, want: http.StatusForbidden},
		{name: "the web UI framing the tab", method: http.MethodGet, headers: map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}, want: http.StatusOK},
		{name: "the page's own fetch", method: http.MethodGet, headers: map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "cors", "Origin": "http://example.com"}, want: http.StatusOK},
		{name: "own post without metadata", method: http.MethodPost, headers: map[string]string{"Origin": "http://example.com"}, want: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/", strings.NewReader(""))
			req.Host = "example.com"
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := f.do(f.portA, req, key, epoch)
			assert.Equal(t, tc.want, rec.Code, rec.Body.String())
		})
	}
}

func TestTabPort_FullPoolReclaimsOnlyGoneTabsAndSaysItIsFull(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9102")
	// Tabs A and B hold two ports; an owner whose tab no longer exists takes the
	// third, and it is the only reclaimable one.
	gone := webTabPortOwner(f.sid, "0000000000000000")
	goneport, err := f.m.tabPortFor(f.cs, gone)
	require.NoError(t, err)
	before := f.m.editorPorts.epochFor(goneport)

	// The live session's editor asks next. The only port it could take back served
	// a web tab, and an editor never takes one: refused, coded, saying why.
	_, err = f.m.tabPortFor(f.cs, f.sid)
	require.ErrorIs(t, err, errTabPortsFull)
	assert.Contains(t, err.Error(), "served a web tab")
	assert.NotContains(t, err.Error(), "belongs to a live tab", "that would be untrue: the port's tab is gone")

	// Another web tab may: the gone tab's port is taken back with a fresh epoch.
	next := webTabPortOwner(f.sid, "1111111111111111")
	got, err := f.m.tabPortFor(f.cs, next)
	require.NoError(t, err)
	assert.Equal(t, goneport, got)
	assert.NotEqual(t, before, f.m.editorPorts.epochFor(got))
	assert.Equal(t, f.portA, mustPort(t, f, f.tabA), "a live web tab keeps its port")
	assert.Equal(t, f.portB, mustPort(t, f, f.tabB), "a live web tab keeps its port")
}

// An editor refused because the only FREE port served a web tab says so too.
func TestTabPort_AnEditorRefusedForAFreeWebServedPortSaysWhy(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9102")
	gone := webTabPortOwner(f.sid, "0000000000000000")
	_, err := f.m.tabPortFor(f.cs, gone)
	require.NoError(t, err)
	f.m.editorPorts.mu.Lock()
	delete(f.m.editorPorts.alloc, gone) // free now, still web-served
	f.m.editorPorts.mu.Unlock()
	_, err = f.m.tabPortFor(f.cs, f.sid)
	require.ErrorIs(t, err, errTabPortsFull)
	assert.Contains(t, err.Error(), "served a web tab")
	assert.NotContains(t, err.Error(), "belongs to a live tab")
}

func TestTabPort_APoolOfLiveTabsIsFull(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9101")
	_, err := f.m.tabPortFor(f.cs, webTabPortOwner(f.sid, "1111111111111111"))
	require.ErrorIs(t, err, errTabPortsFull)
	assert.Contains(t, err.Error(), "belongs to a live tab")
}

func TestTabPort_AnEditorNeverTakesAPortThatServedAWebTab(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	// Tabs A and B took two ports. The editor takes a third, never A's or B's.
	ed, err := f.m.tabPortFor(f.cs, f.sid)
	require.NoError(t, err)
	assert.NotEqual(t, f.portA, ed)
	assert.NotEqual(t, f.portB, ed)
	assert.False(t, f.m.editorPorts.webServed[ed])

	// A web tab prefers a port that already served one: a gone tab's port before
	// the untouched fourth.
	gone := webTabPortOwner(f.sid, "0000000000000000")
	goneport, err := f.m.tabPortFor(f.cs, gone)
	require.NoError(t, err)
	f.m.editorPorts.mu.Lock()
	delete(f.m.editorPorts.alloc, gone) // freed, still web-served
	f.m.editorPorts.mu.Unlock()
	again, err := f.m.tabPortFor(f.cs, webTabPortOwner(f.sid, "2222222222222222"))
	require.NoError(t, err)
	assert.Equal(t, goneport, again)

	// Remembered across a restart.
	reloaded := newEditorPortOrigins()
	reloaded.mu.Lock()
	require.NoError(t, reloaded.loadLocked())
	reloaded.mu.Unlock()
	for _, p := range []int{f.portA, f.portB, goneport} {
		assert.True(t, reloaded.webServed[p], "port %d", p)
	}
	assert.False(t, reloaded.webServed[ed])
}

func TestTabPort_AServiceWorkerCannotBeRegisteredOnAWebTabsPort(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	key, epoch, _ := f.bootstrap(t, f.tabA, f.portA)
	for _, h := range []map[string]string{
		{"Service-Worker": "script"},
		{"Sec-Fetch-Dest": "serviceworker", "Sec-Fetch-Site": "same-origin"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/sw.js", nil)
		for k, v := range h {
			req.Header.Set(k, v)
		}
		rec := f.do(f.portA, req, key, epoch)
		assert.Equal(t, http.StatusForbidden, rec.Code, "%v", h)
		assert.Contains(t, rec.Body.String(), "service workers are not available")
	}
	f.upA.mu.Lock()
	for _, h := range f.upA.headers {
		assert.Empty(t, h.Get("Service-Worker"), "a worker script request reached the dev server")
	}
	f.upA.mu.Unlock()
	// The same file as an ordinary resource is served.
	assert.Equal(t, http.StatusOK, f.get(f.portA, "/sw.js", key, epoch).Code)
}

func TestEditorPort_AnEditorKeepsItsServiceWorkers(t *testing.T) {
	f := newEditorPortFixture(t)
	a := f.bootstrap(t, f.sidA, f.portA)
	req := httptest.NewRequest(http.MethodGet, "/stable/static/out/vs/workbench/contrib/webview/browser/pre/service-worker.js", nil)
	req.Header.Set("Service-Worker", "script")
	req.AddCookie(a)
	rec := httptest.NewRecorder()
	f.cs.editorPortHandler(f.portA, rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, []string{f.sidA}, f.served)
}

func mustPort(t *testing.T, f *webTabPortFixture, tab string) int {
	t.Helper()
	p, err := f.m.tabPortFor(f.cs, webTabPortOwner(f.sid, tab))
	require.NoError(t, err)
	return p
}

func TestTabPort_MintEndpoint(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9101")
	mint := func(sid, tab string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/tab-origin?session="+url.QueryEscape(sid)+"&tab="+url.QueryEscape(tab), nil)
		req.Host = "box.tailnet.ts.net"
		req.Header.Set("X-Forwarded-Proto", "https")
		rec := httptest.NewRecorder()
		f.cs.tabOriginHandler(rec, req)
		return rec
	}
	rec := mint(f.sid, f.tabA)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "https://box.tailnet.ts.net:")
	assert.Contains(t, rec.Body.String(), editorPortBootstrapPath+"?t=")
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

	assert.Equal(t, http.StatusBadRequest, mint(f.sid, "").Code)
	assert.Equal(t, http.StatusConflict, mint(f.sid, "nope").Code)
	assert.Equal(t, http.StatusConflict, mint("nope", f.tabA).Code)

	// Both ports belong to the two live tabs; a third tab is refused with the code
	// the web UI keys its "pool is full" notice on.
	_, err := f.m.CreateTab(CreateTabRequest{Title: "webports", RepoID: f.repoID, Kind: "web", URL: f.upA.srv.URL, Name: "pc"})
	if err != nil {
		t.Skipf("cannot create a third tab here: %v", err)
	}
	var third string
	for _, tab := range f.m.trackedStreamSession(f.sid).GetTabs() {
		if tab.Name == "pc" {
			third = tab.ID
		}
	}
	full := mint(f.sid, third)
	assert.Equal(t, http.StatusConflict, full.Code)
	var env apiproto.Envelope
	env.Error = &apiproto.EnvelopeError{}
	require.NoError(t, json.Unmarshal(full.Body.Bytes(), &env))
	require.NotNil(t, env.Error)
	assert.Equal(t, apiproto.ErrorCodePortPoolFull, env.Error.Code)
}

func TestTabPort_ExternalAndOffBoxTabsDoNotQualify(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	inst := f.m.trackedStreamSession(f.sid)
	_, err := f.m.CreateTab(CreateTabRequest{Title: "webports", RepoID: f.repoID, Kind: "web", URL: "https://example.com/", Name: "ext"})
	require.NoError(t, err)
	var ext string
	for _, tab := range inst.GetTabs() {
		if tab.Name == "ext" {
			ext = tab.ID
		}
	}
	require.Error(t, f.m.localWebTabPortRefusal(f.sid, ext))
	require.NoError(t, f.m.localWebTabPortRefusal(f.sid, f.tabA))
}

func TestTabPort_KeysNeverReachTheLog(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	warnings := captureWarnings(t)
	info := captureInfo(t)
	key, epoch, tok := f.bootstrap(t, f.tabA, f.portA)
	_ = f.get(f.portA, "/", key, epoch)
	// A refused cross-origin request and a refused key are logged or answered;
	// neither may carry a credential.
	req := httptest.NewRequest(http.MethodPost, "/?t="+tok, nil)
	req.Header.Set("Origin", "http://evil.example")
	_ = f.do(f.portA, req, key)
	_ = f.get(f.portB, "/", &http.Cookie{Name: editorPortCookieName(f.portB), Value: key.Value})
	for _, logged := range []string{warnings.String(), info.String()} {
		assert.NotContains(t, logged, key.Value)
		assert.NotContains(t, logged, tok)
	}
}

func TestTabPort_ReassignedPortClearsThePreviousTabsStorage(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9102")
	gone := webTabPortOwner(f.sid, "0000000000000000")
	port, err := f.m.tabPortFor(f.cs, gone)
	require.NoError(t, err)
	tok, err := f.m.editorPorts.mintBootstrap(gone)
	require.NoError(t, err)
	first := f.get(port, editorPortBootstrapPath+"?t="+tok)
	oldEpoch := editorPortCookie(first, editorPortEpochCookieName(port))
	require.NotNil(t, oldEpoch)

	// The gone tab's port goes to a new tab; the browser still holds the old epoch.
	fresh := webTabPortOwner(f.sid, f.tabA+"x")
	got, err := f.m.tabPortFor(f.cs, fresh)
	require.NoError(t, err)
	require.Equal(t, port, got)
	tok, err = f.m.editorPorts.mintBootstrap(fresh)
	require.NoError(t, err)
	rec := f.get(port, editorPortBootstrapPath+"?t="+tok, oldEpoch)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Header().Get("Clear-Site-Data"), "storage")
	assert.Contains(t, rec.Body.String(), "localStorage.clear()")
}

func TestPoolPortCrossOriginRefusal_IsPure(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	assert.Nil(t, poolPortCrossOriginRefusal(req, nil), "a request with no Origin and no metadata")
	req.Header.Set("Sec-Fetch-Site", "none")
	assert.Nil(t, poolPortCrossOriginRefusal(req, nil), "a typed URL")
}

func TestRewriteSetCookiePaths_DropsAfCookiesOnEveryRoute(t *testing.T) {
	h := http.Header{}
	h.Add("Set-Cookie", "app=1; Path=/")
	h.Add("Set-Cookie", webtabTokenCookie+"=x; Path=/")
	h.Add("Set-Cookie", previewTokenCookie+"=x; Path=/")
	h.Add("Set-Cookie", editorPortCookiePrefix+"9100=x; Path=/")
	h.Add("Set-Cookie", editorPortCookiePrefix+"9100=\"x y\"; Path=/") // a line Go's parser may refuse
	rewriteSetCookiePaths(h, "")
	values := h.Values("Set-Cookie")
	require.Len(t, values, 1, "%v", values)
	assert.True(t, strings.HasPrefix(values[0], "app=1"))
}

func TestBootstrapNext_OnlySameOriginPaths(t *testing.T) {
	for raw, want := range map[string]string{
		"":                       "/",
		"/":                      "/",
		"/app/viewer.html?x=1#f": "/app/viewer.html?x=1#f",
		"//evil.example/":        "/",
		"/\\evil.example/":       "/",
		"https://evil.example/":  "/",
		"javascript:alert(1)":    "/",
		"relative":               "/",
		"/a\nb":                  "/",
	} {
		assert.Equal(t, want, bootstrapNext(raw), raw)
	}
}

func TestTabPort_BootstrapEntersAtTheTargetsPath(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	_, epoch, _ := f.bootstrap(t, f.tabA, f.portA)
	tok, err := f.m.editorPorts.mintBootstrap(webTabPortOwner(f.sid, f.tabA))
	require.NoError(t, err)
	// A browser that already carries this port's epoch is redirected straight in.
	rec := f.get(f.portA, editorPortBootstrapPath+"?t="+url.QueryEscape(tok)+"&next="+url.QueryEscape("/app/viewer.html?x=1"), epoch)
	require.Equal(t, http.StatusSeeOther, rec.Code)
	assert.Equal(t, "/app/viewer.html?x=1", rec.Header().Get("Location"))
	// A first visit clears storage and then enters at the same path.
	tok, err = f.m.editorPorts.mintBootstrap(webTabPortOwner(f.sid, f.tabA))
	require.NoError(t, err)
	rec = f.get(f.portA, editorPortBootstrapPath+"?t="+url.QueryEscape(tok)+"&next="+url.QueryEscape("/app/</script>.html"))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `location.replace("/app/\u003c/script\u003e.html")`)
	assert.NotContains(t, rec.Body.String(), "/app/</script>")
}

// After the pool is narrowed, a full pool takes back only a port inside it, never
// one an owner still holds from the wider pool before (#8816).
func TestTabPort_ReclaimStaysInsideTheCurrentPool(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9105")
	// A gone tab holds the lowest port of the wide pool.
	old := webTabPortOwner(f.sid, "0000000000000000")
	f.m.editorPorts.mu.Lock()
	for owner := range f.m.editorPorts.alloc {
		delete(f.m.editorPorts.alloc, owner)
	}
	f.m.editorPorts.mu.Unlock()
	oldPort, err := f.m.tabPortFor(f.cs, old)
	require.NoError(t, err)
	require.Equal(t, 9100, oldPort)

	// Narrow the pool to two ports and fill them with A and B.
	cfg := *f.m.Config()
	cfg.TabOriginPorts = "9104-9105"
	f.m.storeLivePosture(&cfg)
	pa, err := f.m.tabPortFor(f.cs, webTabPortOwner(f.sid, f.tabA))
	require.NoError(t, err)
	pb, err := f.m.tabPortFor(f.cs, webTabPortOwner(f.sid, f.tabB))
	require.NoError(t, err)
	assert.ElementsMatch(t, []int{9104, 9105}, []int{pa, pb})

	// A third owner finds the pool full; the gone tab's 9100 is outside it, so it
	// is not taken back, and the request is refused rather than given 9100.
	got, err := f.m.tabPortFor(f.cs, webTabPortOwner(f.sid, "1111111111111111"))
	require.ErrorIs(t, err, errTabPortsFull, "got port %d", got)
}

// The two pool-full refusals share the port_pool_full code, and their envelope
// data names the reason, so the web UI can say the true one (#8819 review).
func TestTabPort_PoolFullEnvelopeNamesTheReason(t *testing.T) {
	decode := func(err error) (string, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		writeHTTPError(rec, httptest.NewRequest(http.MethodPost, "/v1/tab-origin", nil), http.StatusConflict, err)
		var env struct {
			Data  struct{ Reason string } `json:"data"`
			Error struct{ Code string }   `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		return env.Error.Code, env.Data.Reason
	}

	f := newWebTabPortFixture(t, "9100-9102")
	gone := webTabPortOwner(f.sid, "0000000000000000")
	_, err := f.m.tabPortFor(f.cs, gone)
	require.NoError(t, err)
	// An editor whose only possible port served a web tab (a gone one's).
	_, err = f.m.tabPortFor(f.cs, f.sid)
	require.ErrorIs(t, err, errTabPortsFull)
	code, reason := decode(err)
	assert.Equal(t, apiproto.ErrorCodePortPoolFull, code)
	assert.Equal(t, poolFullReasonWebServed, reason)

	// A pool whose every port belongs to a live tab.
	g := newWebTabPortFixture(t, "9100-9101")
	_, err = g.m.tabPortFor(g.cs, webTabPortOwner(g.sid, "1111111111111111"))
	require.ErrorIs(t, err, errTabPortsFull)
	code, reason = decode(err)
	assert.Equal(t, apiproto.ErrorCodePortPoolFull, code)
	assert.Equal(t, poolFullReasonLive, reason)
}

// Cookie tossing (#8816 independent review, P2-1): a page on another pool port
// sets a same-named cookie with a longer Path, which the browser sends first.
// The real value is still presented, and it is enough.
func TestEditorPort_ATossedCookieDoesNotLockAnEditorOutOrWipeIt(t *testing.T) {
	f := newEditorPortFixture(t)
	first := f.bootstrapRaw(t, f.sidA, f.portA)
	key := editorPortCookie(first, editorPortCookieName(f.portA))
	epoch := editorPortCookie(first, editorPortEpochCookieName(f.portA))
	require.NotNil(t, key)
	require.NotNil(t, epoch)
	tossedKey := &http.Cookie{Name: key.Name, Value: "TOSSED"}
	tossedEpoch := &http.Cookie{Name: epoch.Name, Value: "TOSSED"}

	// The tossed key comes first; the editor still loads.
	assert.Equal(t, http.StatusOK, f.do(f.portA, "/static/workbench.js", tossedKey, key).Code)
	// Only tossed values: refused, as before.
	assert.Equal(t, http.StatusUnauthorized, f.do(f.portA, "/static/workbench.js", tossedKey).Code)

	// A tossed epoch ahead of the real one no longer forces the clear page.
	rec := f.bootstrapRaw(t, f.sidA, f.portA, tossedEpoch, epoch)
	assert.Equal(t, http.StatusSeeOther, rec.Code, "the browser's real epoch matches, so its storage is kept")
	assert.Empty(t, rec.Header().Get("Clear-Site-Data"))
}

// Framing (P2-2): every pool-port answer may be framed only by the port itself and
// the web UI origins that minted its bootstraps.
func TestTabPort_OnlyTheWebUICanFrameAPoolPort(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	mint := func(origin string) {
		req := httptest.NewRequest(http.MethodPost, "/v1/tab-origin?session="+url.QueryEscape(f.sid)+"&tab="+url.QueryEscape(f.tabA), nil)
		req.Host = "box.tailnet.ts.net"
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		f.cs.tabOriginHandler(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	mint("http://127.0.0.1:8899")
	mint("https://box.tailnet.ts.net")
	mint("http://evil\r\nX: y") // not an origin: ignored
	key, epoch, _ := f.bootstrap(t, f.tabA, f.portA)

	want := "frame-ancestors 'self' https://box.tailnet.ts.net http://127.0.0.1:8899"
	rec := f.get(f.portA, "/a/", key, epoch)
	require.Equal(t, http.StatusOK, rec.Code)
	csp := rec.Result().Header.Values("Content-Security-Policy")
	require.NotEmpty(t, csp)
	assert.Equal(t, want, csp[0])
	assert.Contains(t, csp, "img-src 'self'", "the app's own policy still applies, beside af's")
	for _, v := range csp {
		assert.NotContains(t, v, "frame-ancestors *")
	}
	// The daemon's own pages carry it too: the probe (which the web UI frames) and
	// a refusal.
	assert.Equal(t, want, f.get(f.portA, editorPortProbePath).Header().Get("Content-Security-Policy"))
	// The expired notice (no key) may be framed by anyone: it must render in a pane
	// whose key or origin went stale, and it has no secret.
	assert.Empty(t, f.get(f.portA, "/a/").Header().Values("Content-Security-Policy"))
	// Another owner's port knows nothing of these web UIs.
	assert.Equal(t, "frame-ancestors 'self'", f.get(f.portB, editorPortProbePath).Header().Get("Content-Security-Policy"))

	// Bounded: the most recent maxFramersPerOwner.
	for i := 0; i < 6; i++ {
		f.m.editorPorts.allowFramer("o", fmt.Sprintf("http://h%d:1", i))
	}
	assert.Equal(t, "frame-ancestors 'self' http://h5:1 http://h4:1 http://h3:1 http://h2:1", f.m.editorPorts.frameAncestors("o"))
}

func TestWebUIOrigin(t *testing.T) {
	for origin, want := range map[string]string{
		"https://Box.Tailnet.ts.net": "https://box.tailnet.ts.net",
		"http://127.0.0.1:8899":      "http://127.0.0.1:8899",
		"http://[::1]:8899":          "", // a CSP source cannot name an IPv6 literal
		"http://x.example/path":      "",
		"javascript:alert(1)":        "",
		"http://a b":                 "",
		"http://h;frame-ancestors *": "",
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/tab-origin", nil)
		req.Header.Set("Origin", origin)
		assert.Equal(t, want, webUIOrigin(req), origin)
	}
	// No Origin: the address the request reached.
	req := httptest.NewRequest(http.MethodPost, "/v1/tab-origin", nil)
	req.Host = "box.tailnet.ts.net"
	req.Header.Set("X-Forwarded-Proto", "https")
	assert.Equal(t, "https://box.tailnet.ts.net", webUIOrigin(req))
}

// HTTP cache on reuse (P2-3): a web tab's port is never cached, whatever its dev
// server asks; an editor's port keeps its caching.
func TestTabPort_AWebTabsPortIsNeverCached(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	key, epoch, _ := f.bootstrap(t, f.tabA, f.portA)
	rec := f.get(f.portA, "/a/", key, epoch)
	require.Equal(t, http.StatusOK, rec.Code)
	for _, v := range rec.Result().Header.Values("Cache-Control") {
		assert.Equal(t, "no-store", v)
	}
	assert.NotEmpty(t, rec.Result().Header.Values("Cache-Control"))
	assert.Equal(t, []string{`"storage"`}, rec.Result().Header.Values("Clear-Site-Data"),
		"a tab port clears only its own origin, never the host's cookies (#8962)")
	// The daemon's own answers on that port too.
	assert.Equal(t, "no-store", f.get(f.portA, "/a/").Header().Get("Cache-Control"))

	e := newEditorPortFixture(t)
	a := e.bootstrap(t, e.sidA, e.portA)
	assert.Empty(t, e.do(e.portA, "/static/x.js", a).Header().Get("Cache-Control"), "an editor's caching is its own")
}

// Downgrade (P3-1): an editor found on a port that has served a web tab (only an
// older binary can arrange that) is moved to a clean port.
func TestTabPort_AnEditorOnAWebServedPortIsReHomed(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	ed, err := f.m.tabPortFor(f.cs, f.sid)
	require.NoError(t, err)
	f.m.editorPorts.mu.Lock()
	f.m.editorPorts.webServed[ed] = true
	f.m.editorPorts.mu.Unlock()
	again, err := f.m.tabPortFor(f.cs, f.sid)
	require.NoError(t, err)
	assert.NotEqual(t, ed, again)
	assert.False(t, f.m.editorPorts.webServed[again])
}

// After a daemon restart the open pane's port answers the expired notice, and the
// notice must render in that pane: with no web UI origin known, it is not held
// to frame-ancestors 'self'. Once the web UI asks again, every answer, the
// notice included, is framable by it alone (#8818 review).
func TestTabPort_TheExpiredNoticeStaysVisibleAfterARestart(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	mint := func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/tab-origin?session="+url.QueryEscape(f.sid)+"&tab="+url.QueryEscape(f.tabA), nil)
		req.Header.Set("Origin", "http://127.0.0.1:8899")
		rec := httptest.NewRecorder()
		f.cs.tabOriginHandler(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	mint()
	key, epoch, _ := f.bootstrap(t, f.tabA, f.portA)
	require.Equal(t, http.StatusOK, f.get(f.portA, "/a/", key, epoch).Code)

	// A restart: the allocation is read back from disk, keys and origins are gone.
	restarted := newEditorPortOrigins()
	restarted.listen = f.m.editorPorts.listen
	f.m.editorPorts = restarted
	rec := f.get(f.portA, "/a/", key, epoch)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Contains(t, rec.Body.String(), "reload the af web UI")
	assert.Empty(t, rec.Header().Values("Content-Security-Policy"), "the notice must render in the pane that still shows the tab")

	// The web UI asks again: everything on the port is held to it once more.
	mint()
	want := "frame-ancestors 'self' http://127.0.0.1:8899"
	assert.Empty(t, f.get(f.portA, "/a/", key, epoch).Header().Values("Content-Security-Policy"), "a stale key's notice is never restricted")
	key, epoch, _ = f.bootstrap(t, f.tabA, f.portA)
	served := f.get(f.portA, "/a/", key, epoch)
	require.Equal(t, http.StatusOK, served.Code)
	assert.Equal(t, want, served.Result().Header.Values("Content-Security-Policy")[0], "a keyed answer")
}

// A web UI opened at an IPv6 literal gets no pool port: frame-ancestors cannot
// name it, so every pane would be blank. The tab stays on the mirror (#8818).
func TestTabPort_AMintFromAnIPv6LiteralIsRefused(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	for origin, refused := range map[string]bool{
		"http://[::1]:8899":     true,
		"http://127.0.0.1:8899": false,
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/tab-origin?session="+url.QueryEscape(f.sid)+"&tab="+url.QueryEscape(f.tabA), nil)
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		f.cs.tabOriginHandler(rec, req)
		if refused {
			assert.Equal(t, http.StatusConflict, rec.Code, origin)
			assert.Contains(t, rec.Body.String(), "IPv6 literal")
		} else {
			assert.Equal(t, http.StatusOK, rec.Code, origin)
		}
	}
	// With no Origin, the address the request reached decides.
	req := httptest.NewRequest(http.MethodPost, "/v1/tab-origin", nil)
	req.Host = "[::1]:8899"
	assert.True(t, mintFromIPv6Literal(req))
	req.Host = "127.0.0.1:8899"
	assert.False(t, mintFromIPv6Literal(req))
}

// A layout change re-inserts the tab's iframe, which reloads it from the bootstrap
// URL it was first given, a spent token (#8819 review). With this tab's valid key
// in the browser it enters again, epoch check and next included; without it, the
// spent URL is refused as before.
func TestTabPort_ASpentBootstrapWithTheKeyEntersAgain(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	key, epoch, tok := f.bootstrap(t, f.tabA, f.portA)
	replay := editorPortBootstrapPath + "?t=" + url.QueryEscape(tok) + "&next=" + url.QueryEscape("/a/?x=1")

	rec := f.get(f.portA, replay, key, epoch)
	assert.Equal(t, http.StatusSeeOther, rec.Code)
	assert.Equal(t, "/a/?x=1", rec.Header().Get("Location"))

	// The key without this port's epoch: the clear page, as a first use would.
	rec = f.get(f.portA, replay, key)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Header().Get("Clear-Site-Data"), "storage")

	// next is validated as on a first use.
	evil := editorPortBootstrapPath + "?t=" + url.QueryEscape(tok) + "&next=" + url.QueryEscape("//evil.example/")
	assert.Equal(t, "/", f.get(f.portA, evil, key, epoch).Header().Get("Location"))

	// No key, a stale key, or another tab's key: refused.
	assert.Equal(t, http.StatusForbidden, f.get(f.portA, replay).Code)
	assert.Equal(t, http.StatusForbidden, f.get(f.portA, replay, &http.Cookie{Name: key.Name, Value: "stale"}).Code)
	keyB, _, _ := f.bootstrap(t, f.tabB, f.portB)
	assert.Equal(t, http.StatusForbidden, f.get(f.portA, replay, &http.Cookie{Name: key.Name, Value: keyB.Value}).Code)
}

// #8972: web tabs opened and closed one after another reuse one port rather
// than each using up a clean one, so an editor still gets a clean port after
// them, and the reused port clears the previous tab's storage.
func TestTabPort_WebTabsOpenedAndClosedInTurnReuseOnePort(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9107")
	used := map[int]bool{}
	var prevPort int
	var prevEpoch *http.Cookie
	for i := range 10 {
		// A tab id the session does not have: closed as soon as it has its port.
		owner := webTabPortOwner(f.sid, fmt.Sprintf("%016d", i))
		port, err := f.m.tabPortFor(f.cs, owner)
		require.NoError(t, err)
		used[port] = true
		tok, err := f.m.editorPorts.mintBootstrap(owner)
		require.NoError(t, err)
		var cookies []*http.Cookie
		if prevEpoch != nil {
			require.Equal(t, prevPort, port)
			cookies = append(cookies, prevEpoch)
		}
		rec := f.get(port, editorPortBootstrapPath+"?t="+url.QueryEscape(tok), cookies...)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Header().Get("Clear-Site-Data"), "storage", "tab %d enters through the clear page", i)
		prevPort, prevEpoch = port, editorPortCookie(rec, editorPortEpochCookieName(port))
		require.NotNil(t, prevEpoch)
	}
	assert.Len(t, used, 1, "ten closed web tabs, one port: %v", used)
	f.m.editorPorts.mu.Lock()
	assert.Len(t, f.m.editorPorts.webServed, 3, "tabs A and B, and the one reused port")
	f.m.editorPorts.mu.Unlock()

	ed, err := f.m.tabPortFor(f.cs, f.sid)
	require.NoError(t, err)
	assert.False(t, f.m.editorPorts.webServed[ed], "the editor gets a clean port")
}

// Which owner a web tab takes a port back from (#8972): a closed tab's before an
// archived session's, then the longest idle, then pool order; never a live
// owner's, its own, one outside the pool, or one of the other kind of port.
func TestTabPort_WebTabVictimOrder(t *testing.T) {
	e := newEditorPortOrigins()
	e.alloc = map[string]int{
		"live": 9100, "archived-old": 9101, "closed-recent": 9102, "closed-old": 9103,
		"closed-clean": 9104, "closed-outside": 9200, "self": 9105, "unknown-old": 9106,
	}
	for _, p := range []int{9100, 9101, 9102, 9103, 9105, 9106, 9200} {
		e.webServed[p] = true
	}
	e.lastUsed = map[int]int64{9101: 1, 9102: 50, 9103: 10, 9105: 0}
	rank := map[string]int{"live": rankLive, "archived-old": rankArchived, "closed-recent": rankClosed,
		"closed-old": rankClosed, "closed-clean": rankClosed, "closed-outside": rankClosed, "self": rankClosed,
		"unknown-old": rankUnknown}
	inPool := map[int]bool{}
	for p := 9100; p <= 9107; p++ {
		inPool[p] = true
	}
	pick := func() string { return e.webTabVictimLocked(rank, inPool, "self", true, rankArchived) }
	assert.Equal(t, "closed-old", pick(), "longest idle closed tab")
	delete(e.alloc, "closed-old")
	assert.Equal(t, "closed-recent", pick(), "a closed tab before an archived session")
	delete(e.alloc, "closed-recent")
	assert.Equal(t, "archived-old", pick())
	delete(e.alloc, "archived-old")
	assert.Empty(t, pick(), "never a live owner's, its own, one outside the pool, or an unknown one early")
	assert.Equal(t, "unknown-old", e.webTabVictimLocked(rank, inPool, "self", true, rankUnknown), "an unknown one when the pool is full")
	assert.Equal(t, "closed-clean", e.webTabVictimLocked(rank, inPool, "self", false, rankUnknown))

	// A port's answers keep it recent.
	f := newWebTabPortFixture(t, "9100-9103")
	f.m.editorPorts.lastUsed[f.portA] = 0
	f.get(f.portA, "/")
	assert.NotZero(t, f.m.editorPorts.lastUsed[f.portA])
}

// The MIRRORED route relays the dev server's CORS headers and its cookie
// semantics: it is same-origin with the web UI and always has. A tab's own port
// strips the CORS grants instead (TestTabPort_WebTabIsServedOnItsOwnOriginWithoutAfCredentials).
func TestMirrorRoute_RelaysUpstreamCORSAndCookies(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, webtabPathPrefix+f.sid+"/"+f.tabA+"/page", nil)
	newHTTPMux(f.cs).ServeHTTP(rec, req)
	assert.Equal(t, "*", rec.Header().Get("Access-Control-Allow-Origin"), "the mirror keeps relaying upstream CORS")
	setCookie := strings.Join(rec.Header().Values("Set-Cookie"), "\n")
	assert.Contains(t, setCookie, "app=1")
	assert.Contains(t, setCookie, "SameSite=Lax", "the app's own SameSite is kept")
	assert.NotContains(t, setCookie, "Partitioned")
	assert.NotContains(t, setCookie, "Secure", "and is not forced Secure on a plain-HTTP mirror")
	assert.NotContains(t, setCookie, editorPortCookiePrefix, "af's own cookie names never come from upstream")
}
