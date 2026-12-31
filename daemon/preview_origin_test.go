package daemon

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// TestPreviewListener_NeverEmitsCORSAllowOrigin is the load-bearing isolation test
// for #1856 step 3b, and it is deliberately the FIRST one: the per-tab origin buys
// cross-tab read isolation only because the browser blocks a cross-origin read, and
// the browser blocks it only while the preview listener emits NO
// Access-Control-Allow-Origin. An operator's cors_allowed_origins is a CONTROL-PLANE
// key — it exists so a separately-hosted UI can call the daemon API — and it must
// not reach the preview origin: one entry there would hand tab A's dev-server JS a
// readable response from tab B's origin, which is the exact escalation the separate
// origin exists to prevent.
//
// It asserts on a request the gate REJECTS, on purpose: applyCORSPolicy runs before
// the gate, so the header is emitted (or not) independently of authorization. A test
// that only checked an authorized response would miss the 401 path, which is the one
// a cross-tab probe actually takes.
func TestPreviewListener_NeverEmitsCORSAllowOrigin(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.PreviewListenAddr = "127.0.0.1:0"
	// The operator opened CORS for their own separately-hosted control-plane UI.
	cfg.CORSAllowedOrigins = []string{"http://ui.example:3000"}
	m, err := NewManager(cfg)
	require.NoError(t, err)

	closeHTTP, err := startHTTPServer(m, newTaskScheduler(), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, closeHTTP()) }()

	listeners := m.lifecycle.snapshot().listeners
	require.True(t, listeners.PreviewBound)
	previewAddr := listeners.PreviewBoundAddr
	controlAddr := listeners.TCPBoundAddr

	client := previewHTTPClient()

	// The control listener honors the allow-list — that is what the key is FOR, and
	// pinning it here is what makes the preview assertion below a real separation
	// rather than a CORS-is-off-everywhere accident.
	ctlReq, err := http.NewRequest(http.MethodGet, "http://"+controlAddr+"/v1/health", nil)
	require.NoError(t, err)
	ctlReq.Header.Set("Origin", "http://ui.example:3000")
	ctlResp, err := client.Do(ctlReq)
	require.NoError(t, err)
	defer func() { _ = ctlResp.Body.Close() }()
	require.Equal(t, "http://ui.example:3000", ctlResp.Header.Get("Access-Control-Allow-Origin"),
		"the control listener must still honor cors_allowed_origins")

	// The preview listener must NOT, for any path or any outcome.
	for _, path := range []string{"/", "/assets/app.js", "/v1/webtab/s/t/"} {
		req, err := http.NewRequest(http.MethodGet, "http://"+previewAddr+path, nil)
		require.NoError(t, err)
		req.Header.Set("Origin", "http://ui.example:3000")
		resp, err := client.Do(req)
		require.NoError(t, err)
		require.Empty(t, resp.Header.Get("Access-Control-Allow-Origin"),
			"preview origin %q must never emit Access-Control-Allow-Origin — it is what isolates a cross-tab read", path)
		require.NoError(t, resp.Body.Close())
	}

	// A preflight takes the same path and must be equally silent: a browser that
	// gets an allowed preflight will go on to make the credentialed read.
	preflight, err := http.NewRequest(http.MethodOptions, "http://"+previewAddr+"/", nil)
	require.NoError(t, err)
	preflight.Header.Set("Origin", "http://ui.example:3000")
	preflight.Header.Set("Access-Control-Request-Method", "GET")
	pfResp, err := client.Do(preflight)
	require.NoError(t, err)
	defer func() { _ = pfResp.Body.Close() }()
	require.Empty(t, pfResp.Header.Get("Access-Control-Allow-Origin"),
		"a preflight on the preview origin must not be answered with an allow-origin either")
}

// newPreviewOriginFixture brings up a REAL daemon HTTP stack — control listener,
// preview listener, the production gate, shell wrapper and CORS posture — over a
// session holding one web tab per target. Since #8960 only a VS Code tab gets a
// preview origin, so a test that wants one adds it with addVSCodeTab; the web tabs
// are the session's ordinary content and the mirror's. It returns the manager, the preview
// listener's bound address, the session id, and each tab's stable id.
//
// The full stack rather than a hand-built handler chain on purpose: every property
// under test here (who may address a tab, what CORS comes back, what the shell
// answers off a preview host) is a property of the WIRING, so a test that rebuilt
// the chain itself would keep passing after the wiring drifted.
func newPreviewOriginFixture(t *testing.T, targets ...string) (m *Manager, previewAddr, sessionID string, tabIDs []string) {
	t.Helper()
	m, sessionID, tabIDs = newPreviewDaemonWithTabs(t, nil, targets...)
	listeners := m.lifecycle.snapshot().listeners
	require.True(t, listeners.PreviewBound, "the preview listener must bind for these tests")
	return m, listeners.PreviewBoundAddr, sessionID, tabIDs
}

// newPreviewDaemonWithTabs is newPreviewOriginFixture's general form: it brings up
// the same real stack over a session holding one web tab per target, with an
// optional hook to tune the config before the manager is built (the strict-auth
// tests need require_token).
//
// Every preview test goes through it because a preview origin is minted only for a
// LIVE VS Code tab — /v1/preview-auth refuses to register an arbitrary (session,
// tab) pair, since the control listener is tokenless by default and a cross-origin
// page could otherwise drive that registry.
func newPreviewDaemonWithTabs(t *testing.T, tune func(*config.Config), targets ...string) (m *Manager, sessionID string, tabIDs []string) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)

	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	const autoPreviewListenAddr = "preview-fixture:auto"
	// A CONCRETE preview port, not ":0". Editor origins are withheld on an ephemeral
	// port on purpose — an origin is scheme+host+PORT, so a port the kernel re-picks
	// every bind cannot carry the stable origin an editor's browser state depends on.
	// A test that wants to exercise editor origins therefore has to configure the port
	// a real operator would; grabbing a free one keeps that faithful without pinning a
	// fixed number that concurrent tests would collide on. The sentinel lets the tune
	// hook opt out by supplying its own address: disabled and deliberately-conflicted
	// fixtures must stay one-shot, while only this helper-owned address is retried.
	cfg.PreviewListenAddr = autoPreviewListenAddr
	if tune != nil {
		tune(cfg)
	}
	autoPreview := cfg.PreviewListenAddr == autoPreviewListenAddr

	var closeHTTP func() error
	startHTTP := func(attemptCfg *config.Config, requirePreview bool, listenTCP func(network, address string) (net.Listener, error)) error {
		candidate, err := newManagerWithOptions(attemptCfg, managerOptions{listenTCP: listenTCP})
		if err != nil {
			return err
		}
		closeCandidate, err := startHTTPServer(candidate, newTaskScheduler(), nil)
		if err != nil {
			return err
		}
		if requirePreview && !candidate.lifecycle.snapshot().listeners.PreviewBound {
			if closeErr := closeCandidate(); closeErr != nil {
				return fmt.Errorf("%w (and closing the failed attempt: %v)",
					errPreviewFixtureListenerUnbound, closeErr)
			}
			return errPreviewFixtureListenerUnbound
		}
		m = candidate
		closeHTTP = closeCandidate
		return nil
	}

	if autoPreview {
		err = retryPreviewFixtureBind(previewFixtureBindAttempts, func() error {
			// The configured port is a LISTENER this attempt holds open until
			// startHTTPServer's own bind takes it over — a grabbed-then-
			// released port could be re-taken in between (#7460).
			addr, listenTCP := heldTCPListener(t, "127.0.0.1", net.Listen)
			attemptCfg := *cfg
			attemptCfg.PreviewListenAddr = addr
			return startHTTP(&attemptCfg, true, listenTCP)
		})
	} else {
		err = startHTTP(cfg, false, nil)
	}
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeHTTP()) })

	const title = "previeworigin"
	inst := startedLocalTabInstance(t, m, repo.ID, repoPath, title, "af_"+title+"_agent")
	for i, target := range targets {
		_, err := m.CreateTab(CreateTabRequest{
			Title: title, RepoID: repo.ID, Kind: "web", URL: target, Name: fmt.Sprintf("web%d", i),
		})
		require.NoError(t, err)
	}
	tabs := inst.GetTabs()
	require.Len(t, tabs, len(targets)+1, "agent tab plus one web tab per target")
	for i := range targets {
		require.NotEmpty(t, tabs[i+1].ID, "the preview origin is derived from the tab's STABLE id")
		tabIDs = append(tabIDs, tabs[i+1].ID)
	}

	// Deliberately NOT asserting PreviewBound here: the withhold tests tune the
	// config so the listener is disabled or its bind fails, and they need a REAL tab
	// so their assertion is about BOUND-NESS and not about tab existence. Callers
	// that require a bound listener assert it themselves.
	return m, inst.ID, tabIDs
}

// readAllString drains and closes a response body.
func readAllString(t *testing.T, resp *http.Response) string {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return string(body)
}

// echoUpstream is a dev server that reports the exact path (and its escaped
// spelling), so a test can prove what the proxy forwarded rather than assume it.
func echoUpstream(t *testing.T, name string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintf(w, "server=%s path=%s escaped=%s query=%s cookie=%s host=%s xfh=%s",
			name, r.URL.Path, r.URL.EscapedPath(), r.URL.RawQuery, r.Header.Get("Cookie"), r.Host,
			r.Header.Get("X-Forwarded-Host"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestPreviewOrigin_RewritesSetCookieToItsOwnHost pins the cookie rewrite the
// preview listener applies (rewriteSetCookiePaths with repartition, which only the
// preview listener asks for: its origin is CROSS-SITE with the SPA). Since #8960
// only an editor is served there, and no code-server runs on a test box, so this
// drives the rewrite directly. Domain is dropped, so a cookie stays host-only for
// its own origin; the Path is left alone at prefix "".
func TestPreviewOrigin_RewritesSetCookieToItsOwnHost(t *testing.T) {
	h := http.Header{}
	h.Add("Set-Cookie", "sid=1; Path=/api; Domain=localhost; HttpOnly")
	rewriteSetCookiePaths(h, "", true)
	resp := &http.Response{Header: h}
	require.Len(t, resp.Cookies(), 1)
	c := resp.Cookies()[0]
	require.Equal(t, "sid", c.Name)
	require.Equal(t, "/api", c.Path, "at prefix \"\" the cookie path is already correct")
	require.Empty(t, c.Domain,
		"Domain must be dropped: a Domain=localhost cookie would be sent to EVERY *.localhost origin")

	// The frame is CROSS-SITE with the SPA, so a Lax or Strict cookie — the default —
	// is withheld on every request from it, including same-origin ones.
	require.Equal(t, http.SameSiteNoneMode, c.SameSite,
		"Lax/Strict mean NEVER SENT in a cross-site frame, so the cookie is inert unless rewritten")
	require.Contains(t, h.Get("Set-Cookie"), "SameSite=None",
		"and it must reach the browser spelled that way, not merely parse as it")
	require.True(t, c.Secure, "SameSite=None requires Secure; *.localhost is trustworthy so the browser takes it")
	require.True(t, c.Partitioned,
		"partitioned keeps this in a jar keyed to the top-level site rather than creating an ambient third-party cookie")
}

// TestMirrorRoute_LeavesAppCookieSemanticsAlone is the other half of the previous
// test: the rewrite must not reach the mirror. The mirrored preview is same-origin with the SPA, so the app's own
// SameSite choice is honored there and must survive untouched.
func TestMirrorRoute_LeavesAppCookieSemanticsAlone(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("Set-Cookie", "sid=1; Path=/api; HttpOnly")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)

	m, _, sessionID, tabIDs := newPreviewOriginFixture(t, upstream.URL)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, webtabPathPrefix+sessionID+"/"+tabIDs[0]+"/api/login", nil)
	newHTTPMux(&controlServer{manager: m}).ServeHTTP(rec, req)

	// Asserted on the SERIALIZED header, which is what the browser actually reads.
	// The parsed enum is a trap here: http.SameSiteDefaultMode is 1, while a cookie
	// carrying no SameSite attribute parses to the zero value 0 — so comparing against
	// the named constant tests something other than "the app's attribute is untouched".
	setCookie := rec.Header().Get("Set-Cookie")
	require.NotEmpty(t, setCookie)
	require.NotContains(t, setCookie, "SameSite",
		"the mirror is same-origin with the SPA: the app's cookie semantics are already correct there")
	require.NotContains(t, setCookie, "Partitioned")
	require.NotContains(t, setCookie, "Secure", "and must not be forced Secure on a plain-HTTP mirror")
	require.Contains(t, setCookie, "Path=/v1/webtab/", "it is still re-scoped under the tab's prefix")
}

// TestMirrorRoute_RelaysUpstreamCORS pins that the MIRRORED route relays the dev
// server's CORS headers: it is same-origin with the SPA and always has. A tab's own
// origin strips them instead (stripCORSGrants; on a pool port,
// TestTabPort_WebTabIsServedOnItsOwnOriginWithoutAfCredentials).
func TestMirrorRoute_RelaysUpstreamCORS(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		_, _ = w.Write([]byte("body"))
	}))
	t.Cleanup(upstream.Close)

	m, _, sessionID, tabIDs := newPreviewOriginFixture(t, upstream.URL)
	mirrored := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, webtabPathPrefix+sessionID+"/"+tabIDs[0]+"/", nil)
	newHTTPMux(&controlServer{manager: m}).ServeHTTP(mirrored, req)
	require.Equal(t, "*", mirrored.Header().Get("Access-Control-Allow-Origin"),
		"the app-origin mirror keeps relaying upstream CORS")
}

// previewFixtureRepoID reads back the repo id of the fixture's session, so a test
// can drive CloseTab without the fixture having to hand out its whole request shape.
func previewFixtureRepoID(t *testing.T, m *Manager, sessionID string) string {
	t.Helper()
	inst, repoID, _, err := m.resolveStreamSession(sessionID, "")
	require.NoError(t, err)
	require.NotNil(t, inst)
	return repoID
}

// TestPreviewHostLabel_Parsing pins the Host parse the gate and the shell wrapper
// both depend on: only the exact shape af mints, directly under .localhost, is a
// per-tab origin. Everything else is a fail-closed miss, which is what makes the
// hostname a credential rather than a routing hint.
func TestPreviewHostLabel_Parsing(t *testing.T) {
	label := editorOriginLabel("secret", "s1")

	for _, host := range []string{
		label + ".localhost",
		label + ".localhost:8444",
		strings.ToUpper(label) + ".LOCALHOST:8444", // Host is case-insensitive
		label + ".localhost.:8444",                 // a single trailing root dot
	} {
		got, ok := previewHostLabel(host)
		require.True(t, ok, "%q must parse as a per-tab preview origin", host)
		require.Equal(t, label, got)
	}

	for _, host := range []string{
		"",
		"localhost:8444",
		"127.0.0.1:8444",
		"[::1]:8444",
		label,                        // no suffix at all
		label + ".example.com:8444",  // right label, wrong parent
		label + ".sub.localhost:844", // not directly under the suffix
		"af.localhost:8444",          // af-prefixed but far too short
		label + "x.localhost:8444",   // right prefix, wrong length
		// Right length, but 0/1/8/9 are outside the base32 alphabet, so this can never
		// be a minted label — the alphabet check is what keeps a guess from being
		// mistaken for a shape af produces.
		"af01234567890123456789012345678901.localhost",
	} {
		_, ok := previewHostLabel(host)
		require.False(t, ok, "%q must NOT be read as a per-tab preview origin", host)
	}
}

// TestPreviewOriginRegistry_CapEvictsOldest pins the registry's bound: a caller that
// already holds the daemon bearer cannot grow the map without limit by minting
// origins for ids that name nothing. Eviction is oldest-first and self-heals, since
// the web client re-registers a tab every time it mounts its pane.
func TestPreviewOriginRegistry_CapEvictsOldest(t *testing.T) {
	reg := newPreviewOriginRegistry()
	first := editorOriginLabel("secret", "s0")
	for i := 0; i <= previewOriginRegistryMax; i++ {
		sid := fmt.Sprintf("s%d", i)
		reg.register(editorOriginLabel("secret", sid), sid, "t")
	}
	_, ok := reg.lookup(first)
	require.False(t, ok, "the oldest entry must be evicted once the cap is exceeded")

	newest := editorOriginLabel("secret", fmt.Sprintf("s%d", previewOriginRegistryMax))
	ref, ok := reg.lookup(newest)
	require.True(t, ok, "the newest entry must survive")
	require.Equal(t, previewTabRef{sessionID: fmt.Sprintf("s%d", previewOriginRegistryMax), tabID: "t"}, ref)

	// Re-registering an existing label must not grow the order list (or the cap would
	// evict live entries every time a pane remounted).
	reg2 := newPreviewOriginRegistry()
	for i := 0; i < 5; i++ {
		reg2.register("same-label", "s", "t")
	}
	require.Len(t, reg2.order, 1, "re-registering the same label must not append a duplicate")
}

// TestPreviewOrigin_DoesNotShadowAppPathsOrMethods pins that the editor owns the
// WHOLE path space of its preview origin and every method on it.
//
// The control listener's posture wrapper answers OPTIONS itself (a CORS preflight
// shortcut) and serves /v1/auth-info before the mux. Both are control-plane
// conveniences, and on a preview origin both would silently steal a route from the
// editor. No code-server runs on a test box, so reaching the editor's own notice is
// what proves the request got past both shortcuts.
func TestPreviewOrigin_DoesNotShadowAppPathsOrMethods(t *testing.T) {
	upstream := echoUpstream(t, "app")
	m, _, sessionID, _ := newPreviewOriginFixture(t, upstream.URL)
	editorTab := addVSCodeTab(t, m, sessionID)
	origin := previewOriginFor(m, sessionID, editorTab)
	require.NotEmpty(t, origin)
	host := strings.TrimPrefix(origin, "http://")
	previewAddr := m.lifecycle.snapshot().listeners.PreviewBoundAddr
	client := previewHTTPClient()

	// A path the control plane reserves is the EDITOR's here.
	resp := previewHostGet(t, client, previewAddr, host, "/v1/auth-info")
	body := readAllString(t, resp)
	require.NotContains(t, body, "auth_required", "the control-plane probe must not answer here")
	require.True(t, strings.Contains(body, "VS Code") || strings.Contains(body, "code-server"),
		"/v1/auth-info must reach the editor, got: %s", body)

	// So does OPTIONS, which the CORS preflight shortcut would otherwise swallow.
	req, err := http.NewRequest(http.MethodOptions, "http://"+previewAddr+"/api/thing", nil)
	require.NoError(t, err)
	req.Host = host
	optResp, err := client.Do(req)
	require.NoError(t, err)
	optBody := readAllString(t, optResp)
	require.NotEqual(t, http.StatusNoContent, optResp.StatusCode,
		"OPTIONS must reach the editor, not be answered 204 by the preflight shortcut")
	require.True(t, strings.Contains(optBody, "VS Code") || strings.Contains(optBody, "code-server"),
		"OPTIONS must reach the editor, got: %s", optBody)
}

// TestPreviewOrigin_ExpiredAddressRendersNotice pins what a stale preview origin
// shows. The everyday case since #8960 is a web tab's preview address from an
// earlier release, still open or bookmarked: web tabs no longer get one, so its
// label names nothing. This route is FRAMED, so the reply is rendered AT THE USER,
// and a JSON 401 envelope in the pane is exactly what the notice pages exist to
// avoid.
func TestPreviewOrigin_ExpiredAddressRendersNotice(t *testing.T) {
	upstream := echoUpstream(t, "app")
	_, previewAddr, _, _ := newPreviewOriginFixture(t, upstream.URL)
	_, port, err := net.SplitHostPort(previewAddr)
	require.NoError(t, err)

	// A well-formed label nothing here registers: right shape, unknown.
	stale := "af" + strings.Repeat("a", previewLabelEncoding.EncodedLen(previewLabelBytes)) + previewHostSuffix + ":" + port
	resp := previewHostGet(t, previewHTTPClient(), previewAddr, stale, "/")
	body := readAllString(t, resp)

	require.Contains(t, body, "Preview address expired",
		"a stale preview origin must render the notice, not a JSON auth envelope")
	require.Contains(t, body, "Open the tab from af again", "#8960: it says how to get the tab back")
	require.NotContains(t, body, `"error"`, "a framed reply must never be the JSON envelope")
	require.NotContains(t, body, "bearer token", "the pane must not talk about a credential the user never sees")
	require.NotContains(t, body, "http-equiv=\"refresh\"",
		"the address can never become valid again — a self-refreshing page would spin forever")
}

// TestPreviewOrigin_ProbeHostAnswersUnauthenticated pins the reachability probe the
// web client needs before it will switch a frame to a per-tab origin.
//
// It answers the one question no server-side signal can: whether THIS BROWSER can
// reach the preview port. Under `ssh -L 8443:127.0.0.1:8443 remote` the page's
// location is loopback while the preview port is unforwarded on the far end, and
// Safari does not resolve *.localhost at all — both indistinguishable from the
// daemon's side. It must be unauthenticated (the client holds no credential for a
// port it has not reached yet) and must disclose nothing beyond its own existence.
func TestPreviewOrigin_ProbeHostAnswersUnauthenticated(t *testing.T) {
	upstream := echoUpstream(t, "app")
	_, previewAddr, _, _ := newPreviewOriginFixture(t, upstream.URL)
	_, port, err := net.SplitHostPort(previewAddr)
	require.NoError(t, err)

	resp := previewHostGet(t, previewHTTPClient(), previewAddr, previewProbeLabel+previewHostSuffix+":"+port, "/")
	require.Equal(t, http.StatusOK, resp.StatusCode, "the probe must answer without any credential")
	require.Equal(t, "no-store", resp.Header.Get("Cache-Control"),
		"a cached yes must not outlive a listener that has gone away")
	body := readAllString(t, resp)
	require.Contains(t, body, previewProbeMessage, "the probe page must post the signal the client waits for")
	require.NotContains(t, body, "8443", "it must not advertise the control-plane address")
	require.NotContains(t, body, "server=app", "it must not be proxied to any dev server")

	// The reserved label can never collide with a minted one: it is not a valid tab
	// label, so no tab could ever be addressed at it.
	require.False(t, isPreviewLabel(previewProbeLabel),
		"the probe label must be unable to name a tab")
}

// TestPreviewAuth_DoesNotRefreshOnUnknownSession pins that the mint guard reads only
// the ALREADY-RESTORED map. /v1/preview-auth is a GET, and under the default
// tokenless-loopback posture any cross-origin page can drive it without being able to
// read the reply — so a miss path that runs findSessionByStableID + refreshLocked
// would let that page force repeated disk work with random session ids. The guard
// that stopped the registry being filled must not hand over a cheaper amplifier.
func TestPreviewAuth_DoesNotRefreshOnUnknownSession(t *testing.T) {
	upstream := echoUpstream(t, "app")
	m, _, sessionID, _ := newPreviewOriginFixture(t, upstream.URL)
	editorTab := addVSCodeTab(t, m, sessionID)

	// A live editor tab still validates through the tracked map.
	requireIframeTabOK(t, m, sessionID, editorTab, true)

	// Unknown ids answer false, and do so from memory. resolveStreamSession is the
	// refreshing path; trackedStreamSession is the one this must use.
	for _, id := range []string{"no-such-session", "", "af-" + sessionID, sessionID + "x"} {
		requireIframeTabOK(t, m, id, editorTab, false, "unknown session %q must not validate", id)
		require.Nil(t, m.trackedStreamSession(id), "and must not be resolvable from the tracked map")
	}
	// A known session with an unknown tab is equally a miss, with no refresh either.
	requireIframeTabOK(t, m, sessionID, "no-such-tab", false)
}
