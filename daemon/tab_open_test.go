package daemon

import (
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
)

// GET /v1/tab-open (#8941): a web tab's Open link, which the daemon resolves to
// the tab's own port.

// tabOpenUIHost is the address the web UI is reached at in the handler-level
// tests below.
const tabOpenUIHost = "127.0.0.1:8443"

// openReq is the web UI's Open request for tab, with hdr added.
func (f *webTabPortFixture) openReq(tab, query string, hdr map[string]string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, tabOpenPath+"?session="+url.QueryEscape(f.sid)+"&tab="+url.QueryEscape(tab)+query, nil)
	req.Host = tabOpenUIHost
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return req
}

// open runs the handler on the web UI's Open request for tab.
func (f *webTabPortFixture) open(tab string, hdr map[string]string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.cs.tabOpenHandler(rec, f.openReq(tab, "", hdr))
	return rec
}

// fromWebUI is what a browser with fetch metadata sends on the web UI's own link.
var fromWebUI = map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}

// newTab adds a loopback web tab named name and returns its id.
func (f *webTabPortFixture) newTab(t *testing.T, name, target string) string {
	t.Helper()
	_, err := f.m.CreateTab(CreateTabRequest{Title: "webports", RepoID: f.repoID, Kind: "web", URL: target, Name: name})
	require.NoError(t, err)
	for _, tab := range f.m.trackedStreamSession(f.sid).GetTabs() {
		if tab.Name == name {
			return tab.ID
		}
	}
	t.Fatalf("tab %q was not created", name)
	return ""
}

// allocated reports whether tab holds a pool port.
func (f *webTabPortFixture) allocated(tab string) bool {
	_, ok := f.m.editorPorts.snapshotAlloc()[webTabPortOwner(f.sid, tab)]
	return ok
}

// requirePortBootstrap checks rec redirects to tab's own port's bootstrap,
// entering at next, follows it on the port, and returns the key cookie it set.
func (f *webTabPortFixture) requirePortBootstrap(t *testing.T, rec *httptest.ResponseRecorder, port int, next string) *http.Cookie {
	t.Helper()
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"), "the Open URL may carry the token; it must not reach the port as a Referer")
	loc, err := url.Parse(rec.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "http", loc.Scheme)
	assert.Equal(t, "127.0.0.1:"+strconv.Itoa(port), loc.Host, "the same port the pane's POST /v1/tab-origin gets")
	assert.Equal(t, editorPortBootstrapPath, loc.Path)
	assert.NotEmpty(t, loc.Query().Get("t"))
	assert.Equal(t, next, loc.Query().Get("next"))
	assert.NotContains(t, loc.RawQuery, "access_token")
	entered := f.get(port, loc.RequestURI())
	key := editorPortCookie(entered, editorPortCookieName(port))
	require.NotNil(t, key, "the bootstrap Open leads to sets the tab's key: %d %s", entered.Code, entered.Body.String())
	return key
}

func TestTabOpen_RedirectsToTheTabsOwnPort(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	key := f.requirePortBootstrap(t, f.open(f.tabA, fromWebUI), f.portA, "/")
	// The key opens the tab's page on its port.
	_, epoch, _ := f.bootstrap(t, f.tabA, f.portA)
	assert.Equal(t, http.StatusOK, f.get(f.portA, "/", key, epoch).Code)

	// A tab whose target has a path, a query and a fragment enters there.
	deep := f.newTab(t, "deep", f.upA.srv.URL+"/app/view.html?x=1#f")
	rec := f.open(deep, fromWebUI)
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	loc, err := url.Parse(rec.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "/app/view.html?x=1#f", loc.Query().Get("next"))
	assert.True(t, f.allocated(deep), "Open gets the tab its port, as the pane would")
}

// No pool: Open goes to the mirror, as it did before. A token presented on the
// link becomes the mirror's cookie rather than travelling in another URL.
func TestTabOpen_WithNoPoolOpensTheMirror(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	c := *f.m.Config()
	c.TabOriginPorts = config.TabOriginPortsOff
	f.m.storeLivePosture(&c)

	mirror := webtabPathPrefix + url.PathEscape(f.sid) + "/" + url.PathEscape(f.tabA) + "/"
	rec := f.open(f.tabA, fromWebUI)
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	assert.Equal(t, mirror, rec.Header().Get("Location"))
	assert.Empty(t, rec.Result().Cookies(), "no token was presented, so none is stored")

	rec = httptest.NewRecorder()
	f.cs.tabOpenHandler(rec, f.openReq(f.tabA, "&access_token=secret-token-value", fromWebUI))
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	assert.Equal(t, mirror, rec.Header().Get("Location"))
	assert.NotContains(t, rec.Header().Get("Location"), "secret-token-value")
	var cookie *http.Cookie
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == webtabTokenCookie {
			cookie = ck
		}
	}
	require.NotNil(t, cookie, "the mirror gets the presented token as its cookie")
	assert.Equal(t, "secret-token-value", cookie.Value)
	assert.Equal(t, webtabPathPrefix, cookie.Path)
	assert.True(t, cookie.HttpOnly)
	assert.Equal(t, http.SameSiteStrictMode, cookie.SameSite)
}

// A tab that gets no port (here an external target; off-box and archived
// sessions take the same branch) opens as before, and is given no port.
func TestTabOpen_ATabThatGetsNoPortOpensTheMirror(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	ext := f.newTab(t, "ext", "https://example.com/")
	rec := f.open(ext, fromWebUI)
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	assert.Equal(t, webtabPathPrefix+url.PathEscape(f.sid)+"/"+url.PathEscape(ext)+"/", rec.Header().Get("Location"))
	assert.False(t, f.allocated(ext))
}

// The pool is set and the tab qualifies, but every port belongs to a live tab:
// a page that says why, never the mirror.
func TestTabOpen_AFullPoolSaysWhy(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9101")
	third := f.newTab(t, "pc", f.upA.srv.URL)
	rec := f.open(third, fromWebUI)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Empty(t, rec.Header().Get("Location"), "not a redirect to the mirror")
	assert.Contains(t, rec.Header().Get("Content-Type"), "text/html")
	assert.Contains(t, rec.Body.String(), "network.tab_origin_ports")
	assert.Contains(t, rec.Body.String(), "Widen the pool")
}

// Another site cannot make the daemon allocate a port or enter a tab through
// Open. With fetch metadata the guard before routing refuses it (see
// TestTabOpen_ThroughTheControlListener); without, the Referer must be the web
// UI's, which another site's and a mirrored page's (as sent) are not. A forged
// root Referer is TestTabOpen_AForgedRootRefererGetsNoBootstrap.
func TestTabOpen_RefusesAnotherSite(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	fresh := f.newTab(t, "fresh", f.upA.srv.URL)
	for name, hdr := range map[string]map[string]string{
		"no metadata, no Referer":       {},
		"no metadata, another site":     {"Referer": "https://evil.example/page"},
		"no metadata, another port":     {"Referer": "http://127.0.0.1:3000/"},
		"no metadata, a mirrored page":  {"Referer": "http://" + tabOpenUIHost + "/v1/webtab/s/t/app.html"},
		"no metadata, a cleaned mirror": {"Referer": "http://" + tabOpenUIHost + "//x/../v1/webtab/s/t/"},
		"cross-site":                    {"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate"},
		"same-site":                     {"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate"},
	} {
		rec := f.open(fresh, hdr)
		assert.Equal(t, http.StatusForbidden, rec.Code, name)
		assert.Empty(t, rec.Header().Get("Location"), name)
		assert.Empty(t, rec.Result().Cookies(), name)
		assert.Contains(t, rec.Body.String(), "af web UI", name)
		assert.False(t, f.allocated(fresh), "%s: refused before any port was given", name)
	}
	// The differential: the web UI's own link, with and without fetch metadata,
	// and a URL the user typed.
	for name, hdr := range map[string]map[string]string{
		"same-origin": fromWebUI,
		"typed":       {"Sec-Fetch-Site": "none", "Sec-Fetch-Mode": "navigate"},
	} {
		f.requirePortBootstrap(t, f.open(fresh, hdr), mustPort(t, f, fresh), "/")
		assert.True(t, f.allocated(fresh), name)
	}
}

// openClient follows no redirect, so each answer is read as sent.
var openClient = &http.Client{
	Transport:     &http.Transport{Proxy: nil},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// serveControl binds the fixture's daemon a real control listener on loopback,
// with the token required of every peer, loopback included, or of none, and
// returns its address and the token.
func (f *webTabPortFixture) serveControl(t *testing.T, requireToken bool) (string, string) {
	t.Helper()
	token, err := EnsureToken(mustTokenPath(t))
	require.NoError(t, err)
	c := *f.m.Config()
	c.ListenAddr = "127.0.0.1:0"
	c.RequireToken = requireToken
	c.RequireLoopbackToken = requireToken
	f.m.storeLivePosture(&c)
	wl := newWebListeners(f.m, newHTTPMux(f.cs))
	f.m.webListeners = wl
	failed, err := wl.reconcile(&c)
	require.NoError(t, err)
	require.Empty(t, failed)
	t.Cleanup(func() { _ = wl.close() })
	addr := f.m.lifecycle.snapshot().listeners.TCPBoundAddr
	require.NotEmpty(t, addr)
	return loopbackDialAddr(addr), token
}

// openOver sends GET /v1/tab-open for tab to the listener at addr.
func (f *webTabPortFixture) openOver(t *testing.T, addr, tab, query string, hdr map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+tabOpenPath+"?session="+url.QueryEscape(f.sid)+"&tab="+url.QueryEscape(tab)+query, nil)
	require.NoError(t, err)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := openClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// Through the real control listener: the token is required where the install
// requires it and not where it does not, and the cross-site guard refuses
// another site before the route runs.
func TestTabOpen_ThroughTheControlListener(t *testing.T) {
	for _, requireToken := range []bool{true, false} {
		t.Run("require_token="+strconv.FormatBool(requireToken), func(t *testing.T) {
			f := newWebTabPortFixture(t, "9100-9103")
			addr, token := f.serveControl(t, requireToken)
			fresh := f.newTab(t, "fresh", f.upA.srv.URL)
			withToken := "&access_token=" + url.QueryEscape(token)

			for name, hdr := range map[string]map[string]string{
				"cross-site": {"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate"},
				"same-site":  {"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate"},
			} {
				resp := f.openOver(t, addr, fresh, withToken, hdr)
				assert.Equal(t, http.StatusForbidden, resp.StatusCode, name)
				assert.Empty(t, resp.Header.Get("Location"), name)
				assert.False(t, f.allocated(fresh), "%s: the guard refuses before any port is given", name)
			}

			// A page load WebKit labels cross-site (a modified click on Open) passes
			// the real gate and guard. Carrying the token in its URL, it is sent to
			// the web UI rather than answered at that URL, and allocates nothing.
			resp := f.openOver(t, addr, fresh, withToken, pageLoadFrom("cross-site"))
			require.Equal(t, http.StatusSeeOther, resp.StatusCode)
			assert.Equal(t, "/#/session/"+url.PathEscape(f.sid), resp.Header.Get("Location"))
			assert.NotContains(t, resp.Header.Get("Location"), token)
			assert.False(t, f.allocated(fresh), "the click-through allocates nothing")
			if requireToken {
				assert.Equal(t, http.StatusUnauthorized, f.openOver(t, addr, fresh, "", pageLoadFrom("cross-site")).StatusCode)
			} else {
				bare := f.openOver(t, addr, fresh, "", pageLoadFrom("cross-site"))
				require.Equal(t, http.StatusOK, bare.StatusCode)
				bp, err := io.ReadAll(bare.Body)
				require.NoError(t, err)
				assert.Contains(t, string(bp), `>Open the web tab</a>`, "with no token to repeat, the page links to the route")
				assert.False(t, f.allocated(fresh))
			}

			resp = f.openOver(t, addr, fresh, "", fromWebUI)
			if requireToken {
				assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "no token where one is required")
				assert.False(t, f.allocated(fresh))
				resp = f.openOver(t, addr, fresh, withToken, fromWebUI)
			}
			require.Equal(t, http.StatusSeeOther, resp.StatusCode)
			loc, err := url.Parse(resp.Header.Get("Location"))
			require.NoError(t, err)
			assert.Equal(t, editorPortBootstrapPath, loc.Path)
			assert.Equal(t, strconv.Itoa(mustPort(t, f, fresh)), loc.Port())
			assert.False(t, strings.Contains(resp.Header.Get("Location"), token), "the token never travels on")
			assert.Equal(t, "no-referrer", resp.Header.Get("Referrer-Policy"))
		})
	}
}

// The mirror fallback keeps the target's path, query and fragment, as the web
// UI's Open link did before #8941: a root target's query too, which the mirror
// root's own redirect skips (Codex review on #8942).
func TestTabOpen_TheMirrorFallbackKeepsTheTargetsQuery(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	rootq := f.newTab(t, "rootq", f.upA.srv.URL+"/?doc=123")
	deep := f.newTab(t, "deepq", f.upA.srv.URL+"/app/view.html?x=1#f")
	c := *f.m.Config()
	c.TabOriginPorts = config.TabOriginPortsOff
	f.m.storeLivePosture(&c)
	prefix := webtabPathPrefix + url.PathEscape(f.sid) + "/"
	for tab, want := range map[string]string{
		rootq: prefix + url.PathEscape(rootq) + "/?doc=123",
		deep:  prefix + url.PathEscape(deep) + "/app/view.html?x=1#f",
	} {
		rec := f.open(tab, fromWebUI)
		require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
		assert.Equal(t, want, rec.Header().Get("Location"))
	}
}

// A web UI opened at an IPv6 literal stays on the mirror, as its pane does: the
// pool listens on 127.0.0.1 only, so http://[::1]:<port> would refuse the
// connection (Codex review on #8942).
func TestTabOpen_AnIPv6LiteralViewerStaysOnTheMirror(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	fresh := f.newTab(t, "v6", f.upA.srv.URL+"/?doc=1")
	req := f.openReq(fresh, "", fromWebUI)
	req.Host = "[::1]:8443"
	rec := httptest.NewRecorder()
	f.cs.tabOpenHandler(rec, req)
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	assert.Equal(t, webtabPathPrefix+url.PathEscape(f.sid)+"/"+url.PathEscape(fresh)+"/?doc=1", rec.Header().Get("Location"))
	assert.False(t, f.allocated(fresh), "no port is given to a viewer that could not reach it")
}

// pendingBoots counts tab's unspent bootstraps.
func (f *webTabPortFixture) pendingBoots(tab string) int {
	owner := webTabPortOwner(f.sid, tab)
	f.m.editorPorts.mu.Lock()
	defer f.m.editorPorts.mu.Unlock()
	n := 0
	for _, b := range f.m.editorPorts.boots {
		if b.sessionID == owner {
			n++
		}
	}
	return n
}

// A mirrored page on a plain-HTTP address sends no fetch metadata and can cut
// its Referer down to the web UI's root (Codex review on #8942). Such a request
// proves nothing, so it never earns a bootstrap: on a token install it goes to
// the mirror, as Open did before, unless it carries the daemon's real token; on
// an install that needs no token it goes to the tab's plain address, where the
// keyless entry gives it a click-through, not the tab.
func TestTabOpen_AForgedRootRefererGetsNoBootstrap(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	token, err := EnsureToken(mustTokenPath(t))
	require.NoError(t, err)
	fresh := f.newTab(t, "forged", f.upA.srv.URL+"/app/")
	forged := map[string]string{"Referer": "http://" + tabOpenUIHost + "/"}
	openWith := func(query string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		f.cs.tabOpenHandler(rec, f.openReq(fresh, query, forged))
		return rec
	}
	mirror := webtabPathPrefix + url.PathEscape(f.sid) + "/" + url.PathEscape(fresh) + "/app/"

	// A token install: the mirror, with no port and no bootstrap; a value that
	// is not the daemon's token proves nothing either.
	for name, query := range map[string]string{"no token": "", "a wrong token": "&access_token=not-the-token"} {
		rec := openWith(query)
		require.Equal(t, http.StatusSeeOther, rec.Code, name)
		assert.Equal(t, mirror, rec.Header().Get("Location"), name)
		assert.False(t, f.allocated(fresh), name)
		assert.Zero(t, f.pendingBoots(fresh), name)
	}
	// The daemon's real token is proof: the web UI's link carries it.
	f.requirePortBootstrap(t, openWith("&access_token="+url.QueryEscape(token)), mustPort(t, f, fresh), "/app/")

	// An install that needs no token: the plain address, never a bootstrap.
	f.setRequireToken(false)
	before := f.pendingBoots(fresh)
	for range 6 {
		rec := openWith("")
		require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
		assert.Equal(t, "http://127.0.0.1:"+strconv.Itoa(mustPort(t, f, fresh))+"/app/", rec.Header().Get("Location"))
	}
	assert.Equal(t, before, f.pendingBoots(fresh), "a forged request mints nothing, so it cannot churn the pending bootstraps")
	// Followed as an image or a navigation would, still without fetch metadata and
	// with the forged Referer: the keyless entry asks for a click, sets no key.
	entry := httptest.NewRequest(http.MethodGet, "/app/", nil)
	entry.Header.Set("Referer", "http://"+tabOpenUIHost+"/")
	rec := f.do(mustPort(t, f, fresh), entry)
	assert.Contains(t, rec.Body.String(), "Open the web tab")
	assert.Nil(t, editorPortCookie(rec, editorPortCookieName(mustPort(t, f, fresh))))
}

// The mirror address is sent exactly as built: http.Redirect would clean a //
// in the path and dot segments in a hash route (independent review of #8942).
func TestTabOpen_TheMirrorLocationIsNotCleaned(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	slashes := f.newTab(t, "slashes", f.upA.srv.URL+"/a//b/")
	hash := f.newTab(t, "hash", f.upA.srv.URL+"/docs/#/users/../admin")
	c := *f.m.Config()
	c.TabOriginPorts = config.TabOriginPortsOff
	f.m.storeLivePosture(&c)
	prefix := webtabPathPrefix + url.PathEscape(f.sid) + "/"
	for tab, want := range map[string]string{
		slashes: prefix + url.PathEscape(slashes) + "/a//b/",
		hash:    prefix + url.PathEscape(hash) + "/docs/#/users/../admin",
	} {
		rec := f.open(tab, fromWebUI)
		require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
		assert.Equal(t, want, rec.Header().Get("Location"))
	}
}

// pageLoadFrom is a browser's top-level page load labelled site.
func pageLoadFrom(site string) map[string]string {
	return map[string]string{"Sec-Fetch-Site": site, "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}
}

// The cross-site guard lets through exactly one shape: a top-level page load of
// GET /v1/tab-open labelled cross-site or same-site, which WebKit gives a
// modified click on Open (Codex thread 5093330789). Everything else stays refused.
func TestTabOpen_TheGuardLetsThroughOnlyAPageLoadOfTheRoute(t *testing.T) {
	req := func(method, path string, hdr map[string]string) *http.Request {
		r := httptest.NewRequest(method, path, nil)
		r.Host = tabOpenUIHost
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		return r
	}
	q := "?session=s&tab=t"
	for _, site := range []string{"cross-site", "same-site"} {
		assert.Nil(t, crossSiteRefusal(req(http.MethodGet, tabOpenPath+q, pageLoadFrom(site)), nil, nil, true), site)
	}
	for name, r := range map[string]*http.Request{
		"an image":              req(http.MethodGet, tabOpenPath+q, map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "no-cors", "Sec-Fetch-Dest": "image"}),
		"a frame":               req(http.MethodGet, tabOpenPath+q, map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}),
		"a navigation, no dest": req(http.MethodGet, tabOpenPath+q, map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate"}),
		"a fetch":               req(http.MethodGet, tabOpenPath+q, map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "cors", "Sec-Fetch-Dest": "empty"}),
		"a HEAD":                req(http.MethodHead, tabOpenPath+q, pageLoadFrom("cross-site")),
		"a POST":                req(http.MethodPost, tabOpenPath+q, pageLoadFrom("cross-site")),
		"another label":         req(http.MethodGet, tabOpenPath+q, pageLoadFrom("weird")),
		"a longer path":         req(http.MethodGet, tabOpenPath+"/x"+q, pageLoadFrom("cross-site")),
		"an escaped spelling":   req(http.MethodGet, "/v1/tab%2Dopen"+q, pageLoadFrom("cross-site")),
		"the pane's mint":       req(http.MethodGet, "/v1/tab-origin"+q, pageLoadFrom("cross-site")),
		"another route":         req(http.MethodGet, "/v1/health", pageLoadFrom("cross-site")),
		"the mirror's sibling":  req(http.MethodGet, "/v1/preview-auth"+q, pageLoadFrom("same-site")),
	} {
		d := crossSiteRefusal(r, nil, nil, true)
		if assert.NotNil(t, d, name) {
			assert.Equal(t, http.StatusForbidden, d.status, name)
		}
	}
}

// What the guard lets through gets a static click-through and nothing else: no
// port, no bootstrap, no cookie, the same page whether or not the tab exists,
// unframable, and never the token. Its link, clicked on af's own page, is
// same-origin and reaches the tab.
func TestTabOpen_ACrossSitePageLoadGetsAClickThrough(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	fresh := f.newTab(t, "ct", f.upA.srv.URL+"/a/")
	link := html.EscapeString(tabOpenPath + "?session=" + url.QueryEscape(f.sid) + "&tab=" + url.QueryEscape(fresh))
	var first string
	for _, site := range []string{"cross-site", "same-site"} {
		rec := f.open(fresh, pageLoadFrom(site))
		require.Equal(t, http.StatusOK, rec.Code, site)
		assert.Empty(t, rec.Header().Get("Location"), site)
		assert.Empty(t, rec.Result().Cookies(), site)
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"), site)
		assert.Contains(t, rec.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'", site)
		assert.Contains(t, rec.Body.String(), `href="`+link+`"`, site)
		assert.False(t, f.allocated(fresh), "%s: nothing is allocated", site)
		assert.Zero(t, f.pendingBoots(fresh), "%s: nothing is minted", site)
		first = rec.Body.String()
	}
	// A tab that does not exist gets the same page, its ids aside.
	bogus := f.open("no-such-tab", pageLoadFrom("cross-site"))
	assert.Equal(t, http.StatusOK, bogus.Code)
	assert.Equal(t, strings.ReplaceAll(first, url.QueryEscape(fresh), "no-such-tab"), bogus.Body.String())

	// A request that carried a token in its URL is not answered with a page at
	// that URL: it is sent to the web UI's session route, which holds no token.
	rec := httptest.NewRecorder()
	f.cs.tabOpenHandler(rec, f.openReq(fresh, "&access_token=secret-token-value", pageLoadFrom("cross-site")))
	require.Equal(t, http.StatusSeeOther, rec.Code)
	assert.Equal(t, "/#/session/"+url.PathEscape(f.sid), rec.Header().Get("Location"))
	assert.Empty(t, rec.Body.String())
	assert.False(t, f.allocated(fresh))
	assert.Zero(t, f.pendingBoots(fresh))

	// The click on the page is same-origin, and reaches the tab.
	f.requirePortBootstrap(t, f.open(fresh, fromWebUI), mustPort(t, f, fresh), "/a/")
}

// No page is ever served at a URL that carries the token: every answer that
// would be one (the refusal, the full pool, a failure, malformed ids) is a
// redirect to the web UI instead, so the token is only ever a redirect source
// and never stays in the address bar or history (independent review of #8942).
// The same requests without a token still get their pages.
func TestTabOpen_NoPageIsServedAtATokenURL(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9101")
	third := f.newTab(t, "pc", f.upA.srv.URL) // both ports belong to tabs A and B
	session := "/#/session/" + url.PathEscape(f.sid)
	const tok = "&access_token=secret-token-value"
	run := func(tab, query string, hdr map[string]string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		f.cs.tabOpenHandler(rec, f.openReq(tab, query, hdr))
		return rec
	}
	noMeta := map[string]string{"Referer": "https://evil.example/"}
	for name, tc := range map[string]struct {
		tab        string
		hdr        map[string]string
		pageStatus int
	}{
		"not from the web UI": {third, noMeta, http.StatusForbidden},
		"the pool is full":    {third, fromWebUI, http.StatusConflict},
	} {
		withTok := run(tc.tab, tok, tc.hdr)
		assert.Equal(t, http.StatusSeeOther, withTok.Code, name)
		assert.Equal(t, session, withTok.Header().Get("Location"), name)
		assert.NotContains(t, withTok.Body.String(), "secret-token-value", name)
		assert.Equal(t, tc.pageStatus, run(tc.tab, "", tc.hdr).Code, "%s: without a token the page is served", name)
	}
	// Malformed ids have no session to go to: the web UI's root.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, tabOpenPath+"?session=&tab=x"+tok, nil)
	f.cs.tabOpenHandler(rec, req)
	assert.Equal(t, http.StatusSeeOther, rec.Code)
	assert.Equal(t, "/", rec.Header().Get("Location"))
	rec = httptest.NewRecorder()
	f.cs.tabOpenHandler(rec, httptest.NewRequest(http.MethodGet, tabOpenPath+"?session=&tab=x", nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.False(t, f.allocated(third))
}

func mustTokenPath(t *testing.T) string {
	t.Helper()
	p, err := TokenPath()
	require.NoError(t, err)
	return p
}
