package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/web"
)

// apiSpy stands in for the authed API handler webShellHandler wraps. It records
// that a request reached it and answers 200, so a test can assert which paths are
// routed to the API branch (token-gated) vs the static SPA branch.
type apiSpy struct{ reached bool }

func (s *apiSpy) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	s.reached = true
	w.Header().Set("X-Api-Reached", "1")
	w.WriteHeader(http.StatusOK)
}

// TestWebShellHandler_RoutesApiVsStatic pins the auth split (#1592 Phase 5 PR2):
// /v1/... flows to the authed API handler untouched, while every other path is
// served the embedded SPA WITHOUT reaching the API — so the static shell needs no
// token but the data plane stays gated.
func TestWebShellHandler_RoutesApiVsStatic(t *testing.T) {
	spy := &apiSpy{}
	srv := httptest.NewServer(webShellHandler(spy))
	defer srv.Close()

	// /v1/ is routed to the API handler.
	spy.reached = false
	resp, err := http.Get(srv.URL + "/v1/Snapshot")
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.True(t, spy.reached, "/v1/ path must reach the authed API handler")
	require.Equal(t, "1", resp.Header.Get("X-Api-Reached"))
	// The API branch must NOT carry the static CSP — that is set only on the shell.
	require.Empty(t, resp.Header.Get("Content-Security-Policy"))

	// A non-/v1 path is served the SPA and never touches the API handler.
	spy.reached = false
	resp, err = http.Get(srv.URL + "/")
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.False(t, spy.reached, "static path must not reach the API handler")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, string(body), `id="app"`, "/ must serve the index.html shell")
}

// TestServeSPA_StaticAssetsAndFallback covers the static branch: the CSP + nosniff
// headers, concrete-asset serving with the right content type, and the SPA
// fallback to index.html for unknown deep-link paths.
func TestServeSPA_StaticAssetsAndFallback(t *testing.T) {
	srv := httptest.NewServer(webShellHandler(&apiSpy{}))
	defer srv.Close()

	// The bundled JS asset: served with the CSP + a JS content type.
	resp, err := http.Get(srv.URL + "/af-web.js")
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-src 'self' https: http:; frame-ancestors 'self'", resp.Header.Get("Content-Security-Policy"))
	require.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
	require.Contains(t, resp.Header.Get("Content-Type"), "javascript")
	require.NotEmpty(t, body)

	// The extracted CSS asset exists and is served with a CSS content type.
	resp, err = http.Get(srv.URL + "/af-web.css")
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, resp.Header.Get("Content-Type"), "css")

	// An unknown deep link falls back to the index.html shell (client-side routing),
	// still with the CSP set.
	resp, err = http.Get(srv.URL + "/sessions/deadbeef")
	require.NoError(t, err)
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-src 'self' https: http:; frame-ancestors 'self'", resp.Header.Get("Content-Security-Policy"))
	require.Contains(t, string(body), `id="app"`, "unknown path must fall back to index.html")

	// A path traversal attempt is contained: it resolves to the shell, never
	// escapes the embed root.
	resp, err = http.Get(srv.URL + "/../../etc/passwd")
	require.NoError(t, err)
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, string(body), `id="app"`)
}

// TestServeSPA_EscapedAssetIs404NotTheShell is the #1811 regression test.
//
// A previewed dev app's ABSOLUTE-path asset (/assets/app.js — what Vite, CRA,
// Next and any static site emit) resolves against the ORIGIN ROOT, escaping the
// /v1/webtab/ prefix entirely and landing here. The SPA history-fallback used to
// answer it "200 text/html" with af's own shell, so a <script> received an HTML
// document as JavaScript and a stylesheet was aborted on MIME mismatch — the
// preview broke with nothing reporting an error anywhere.
//
// It cannot be RESCUED (the preview iframe's opaque-origin sandbox means the
// browser sends no Referer to attribute it by — see serveSPA), so the requirement
// is that it fails HONESTLY: a 404, never the shell.
func TestServeSPA_EscapedAssetIs404NotTheShell(t *testing.T) {
	srv := httptest.NewServer(webShellHandler(&apiSpy{}))
	defer srv.Close()

	// The exact shapes real dev servers emit.
	for _, p := range []string{
		"/assets/app.js",       // Vite build output
		"/assets/app.css",      // Vite build output
		"/static/js/bundle.js", // CRA/webpack
		"/src/main.tsx",        // Vite dev
		"/favicon.ico",
		"/img/logo.png",
	} {
		t.Run(p, func(t *testing.T) {
			resp, err := http.Get(srv.URL + p)
			require.NoError(t, err)
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			require.Equal(t, http.StatusNotFound, resp.StatusCode,
				"%s must 404, not be answered with the SPA shell", p)
			require.NotContains(t, string(body), `id="app"`,
				"%s was answered with the af SPA's own HTML — the #1811 silent failure", p)
			require.NotContains(t, resp.Header.Get("Content-Type"), "text/html",
				"%s must not be answered as HTML", p)
		})
	}
}

// TestServeSPA_EscapedBundlerAssetIs404NotTheShell is the post-#1858 regression
// test: the honest-404 rule was written as an EXTENSION test, and a bundler's
// reserved "@" namespace carries no extension.
//
// It matters because /@vite/client is not an exotic path — Vite injects
// <script type="module" src="/@vite/client"> into every page it dev-serves, so an
// escaped Vite preview asks for it FIRST. Falling through to the shell handed that
// module tag an HTML document and reproduced the exact #1811 silent break on the
// most common preview stack of all.
func TestServeSPA_EscapedBundlerAssetIs404NotTheShell(t *testing.T) {
	srv := httptest.NewServer(webShellHandler(&apiSpy{}))
	defer srv.Close()

	// Extension-less paths Vite really serves out of its "@" namespace.
	for _, p := range []string{
		"/@vite/client",    // injected into every dev page
		"/@react-refresh",  // the react plugin's HMR runtime
		"/@id/virtual:foo", // a resolved virtual module
		"/@fs/home/u/proj", // an out-of-root file
	} {
		t.Run(p, func(t *testing.T) {
			resp, err := http.Get(srv.URL + p)
			require.NoError(t, err)
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			require.Equal(t, http.StatusNotFound, resp.StatusCode,
				"%s is a bundler asset and must 404, not be answered with the SPA shell", p)
			require.NotContains(t, string(body), `id="app"`,
				"%s was answered with the af SPA's own HTML — the #1811 silent failure, via the extensionless path", p)
			require.NotContains(t, resp.Header.Get("Content-Type"), "text/html",
				"%s must not be answered as HTML", p)
		})
	}
}

// TestServeSPA_DeepLinkStillGetsTheShell guards the other side of the #1811 rule:
// a path is refused only when it reads as an ASSET (an extension, or a bundler's
// "@" namespace). An ordinary extension-less path is a real client-side route and
// must still render the app, so neither honest-404 rule can break deep linking.
func TestServeSPA_DeepLinkStillGetsTheShell(t *testing.T) {
	srv := httptest.NewServer(webShellHandler(&apiSpy{}))
	defer srv.Close()

	for _, p := range []string{"/", "/sessions/deadbeef", "/projects/my-repo", "/tasks"} {
		t.Run(p, func(t *testing.T) {
			resp, err := http.Get(srv.URL + p)
			require.NoError(t, err)
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Contains(t, string(body), `id="app"`, "%s is a client route and must render the shell", p)
		})
	}
}

// TestServeSPA_RejectsNonGet pins that the static branch only answers GET/HEAD; a
// mutating verb on a non-API path is a 405, not a silent index.html.
func TestServeSPA_RejectsNonGet(t *testing.T) {
	srv := httptest.NewServer(webShellHandler(&apiSpy{}))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/", "text/plain", strings.NewReader("x"))
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
}

// TestServeSPA_ManifestContentType pins the one MIME the embedded tree can't get
// right on its own (feat: PWA). Go's built-in table has no .webmanifest, so
// ServeContent would sniff the bytes — and a manifest sniffs as text/plain, because
// it IS just JSON. With nosniff on every asset that mislabelling is authoritative.
// The manifest must arrive as application/manifest+json, parse, and carry the fields
// an install actually depends on.
func TestServeSPA_ManifestContentType(t *testing.T) {
	srv := httptest.NewServer(webShellHandler(&apiSpy{}))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/manifest.webmanifest")
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "application/manifest+json", resp.Header.Get("Content-Type"))
	// nosniff is what makes the Content-Type above load-bearing rather than a hint.
	require.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))

	var manifest struct {
		Name       string `json:"name"`
		ShortName  string `json:"short_name"`
		StartURL   string `json:"start_url"`
		Scope      string `json:"scope"`
		Display    string `json:"display"`
		ThemeColor string `json:"theme_color"`
		Icons      []struct {
			Src     string `json:"src"`
			Sizes   string `json:"sizes"`
			Purpose string `json:"purpose"`
		} `json:"icons"`
	}
	require.NoError(t, json.Unmarshal(body, &manifest), "manifest must be valid JSON")
	require.Equal(t, "Agent Factory", manifest.Name)
	require.Equal(t, "af", manifest.ShortName)
	require.Equal(t, "/", manifest.StartURL)
	require.Equal(t, "/", manifest.Scope)
	require.Equal(t, "standalone", manifest.Display)
	require.NotEmpty(t, manifest.ThemeColor)
	// A maskable icon is the one Chrome/Android cannot substitute for, so pin it
	// here as well as in icons.test.ts — this side proves it survives EMBEDDING,
	// which a Node test reading src/ cannot.
	var maskable bool
	for _, icon := range manifest.Icons {
		if icon.Purpose == "maskable" {
			maskable = true
		}
	}
	require.True(t, maskable, "manifest must declare a maskable icon")
}

// TestServeSPA_PWAAssetsAreEmbedded proves the whole install surface actually made it
// through go:embed and is reachable unauthenticated, which is where it has to be: a
// browser fetches the manifest, the worker, and the icons with no token, before the
// app has ever run. The failure this catches is a build that forgot to copy them into
// dist/ — the Go tests never run `make web-build`, so the embedded tree is whatever
// was committed.
func TestServeSPA_PWAAssetsAreEmbedded(t *testing.T) {
	spy := &apiSpy{}
	srv := httptest.NewServer(webShellHandler(spy))
	defer srv.Close()

	for _, tc := range []struct{ path, wantType string }{
		{"/sw.js", "text/javascript"},
		{"/icons/icon.svg", "image/svg+xml"},
		{"/icons/favicon-16.png", "image/png"},
		{"/icons/favicon-32.png", "image/png"},
		{"/icons/apple-touch-icon-180.png", "image/png"},
		{"/icons/icon-192.png", "image/png"},
		{"/icons/icon-512.png", "image/png"},
		{"/icons/icon-maskable-512.png", "image/png"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			spy.reached = false
			resp, err := http.Get(srv.URL + tc.path)
			require.NoError(t, err)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			_ = resp.Body.Close()

			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.False(t, spy.reached, "a static asset must not reach the authed API handler")
			require.NotEmpty(t, body)
			require.Contains(t, resp.Header.Get("Content-Type"), tc.wantType)
		})
	}
}

// TestServeSPA_ServiceWorkerIsStamped guards the cache-busting stamp end to end. A
// worker shipped with its literal __AF_SHELL_VERSION__ placeholder would name one
// permanent cache across every future build, so an auto-updated af could keep serving
// the pre-update shell from it. The committed dist/sw.js carries that placeholder on
// purpose (#4116); web.Dist replaces it with a hash of the embedded shell, and this is
// the check that the daemon serves the replaced file rather than the committed one.
func TestServeSPA_ServiceWorkerIsStamped(t *testing.T) {
	srv := httptest.NewServer(webShellHandler(&apiSpy{}))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/sw.js")
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotContains(t, string(body), "__AF_SHELL_VERSION__",
		"the served worker still carries the placeholder — web.Dist must stamp sw.js")
	require.Regexp(t, `af-shell-\$\{VERSION\}`, string(body), "sw.js must name a versioned cache")
	require.Regexp(t, `const VERSION = "[0-9a-f]{12}"`, string(body), "sw.js must carry a stamped content hash")
}

// TestServeSPA_MermaidFrameDocument pins the #6669 frame contract at the
// serving layer. The Docs renderer's sandboxed iframe navigates to
// lazy/mermaid-frame.html — a real document, not srcdoc, because WebKit gives
// srcdoc the page's CSP where 'self' matches nothing in an opaque origin. The
// file must arrive with its OWN CSP: a sha256'd script-src over
// default-src 'none' (the hash recomputed here from the served body, never
// from the sidecar the implementation reads), every other load denied, and
// the two directives that isolate the DOCUMENT itself — sandbox so it runs
// opaque however it is loaded, frame-ancestors 'self' so only this origin
// can frame it. The response must also carry cache validators: the file is
// ~5 MB inline, and a re-opened frame must answer 304, not refetch the
// library. Every OTHER asset keeps the shell's webCSP verbatim. Expectations
// are derived from the served bytes and a literal path list — never the
// implementation's own predicates — so a scope widened or narrowed in
// webserve.go fails here.
func TestServeSPA_MermaidFrameDocument(t *testing.T) {
	spy := &apiSpy{}
	srv := httptest.NewServer(webShellHandler(withAuth(spy, nil, nil)))
	defer srv.Close()

	get := func(p string) (http.Header, string) {
		resp, err := http.Get(srv.URL + p)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.Header, string(body)
	}

	h, body := get("/" + mermaidFrameAsset)
	csp := h.Get("Content-Security-Policy")
	require.Contains(t, csp, "default-src 'none'", "the frame CSP must deny by default")
	require.Contains(t, csp, "connect-src 'none'", "the frame must fetch nothing")
	require.Contains(t, csp, "sandbox allow-scripts",
		"the doc must run in an opaque origin however it is loaded — the iframe attribute only covers af's own framing")
	require.Contains(t, csp, "frame-ancestors 'self'",
		"only this origin may frame the doc — foreign framing runs the library at the daemon's real origin")
	require.NotContains(t, csp, "frame-ancestors *", "frame-ancestors must name 'self', not a wildcard")
	require.NotContains(t, csp, "script-src 'unsafe-inline'", "script-src is a hash, never a blanket inline grant")
	require.NotContains(t, csp, "nonce-", "script-src is a hash source — the bytes carry no stamped secret")
	// The CSP's hash must name the served script ELEMENT's text, recomputed
	// here from the body — not the sidecar the handler reads, so a drifted
	// sidecar fails.
	hdrHash := regexp.MustCompile(`script-src 'sha256-([A-Za-z0-9+/=]+)'`).FindStringSubmatch(csp)
	require.Len(t, hdrHash, 2, "script-src must be exactly one sha256 source")
	const openTag = `<script type="module">`
	i := strings.Index(body, openTag)
	j := strings.LastIndex(body, "</script>")
	require.Greater(t, i, -1, "the document must carry its one inline module")
	require.Greater(t, j, i, "the module element must close")
	scriptSum := sha256.Sum256([]byte(body[i+len(openTag) : j]))
	require.Equal(t, base64.StdEncoding.EncodeToString(scriptSum[:]), hdrHash[1],
		"the CSP hash must be the sha256 of the script element's text")
	require.NotContains(t, body, "nonce=", "the body's script element carries no nonce")
	require.Empty(t, h.Get("Access-Control-Allow-Origin"), "no CORS grant — the frame fetches nothing")

	// Validators: an unconditional GET serves the library, a conditional one
	// does not. The ETag is a content hash, so it survives a daemon restart —
	// the second GET still answers 304 instead of resending ~5 MB.
	etag := h.Get("Etag")
	require.NotEmpty(t, etag, "the frame document must carry a validator")
	require.Equal(t, "no-cache", h.Get("Cache-Control"),
		"no-cache, not a max-age: a revalidation after an upgrade must re-fetch")
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/"+mermaidFrameAsset, nil)
	require.NoError(t, err)
	req.Header.Set("If-None-Match", etag)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body304, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusNotModified, resp.StatusCode, "a matching validator must answer 304")
	require.Empty(t, body304, "a 304 carries no body")
	require.Equal(t, etag, resp.Header.Get("Etag"), "the 304 echoes its validator")
	require.Equal(t, mermaidFrameCSP(), resp.Header.Get("Content-Security-Policy"),
		"the 304 still carries the frame policy")

	// Every other embedded asset keeps the shell CSP and emits no CORS grant.
	// The walk skips the frame asset by its literal name — not by any
	// predicate the implementation could widen — so a widened scope fails.
	require.NoError(t, fs.WalkDir(web.Dist(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || p == mermaidFrameAsset {
			return nil
		}
		h, _ := get("/" + p)
		require.Equal(t, webCSP, h.Get("Content-Security-Policy"), "%s must keep the shell CSP", p)
		require.Empty(t, h.Get("Access-Control-Allow-Origin"), "%s must emit no ACAO", p)
		return nil
	}))

	// Lookalike names cannot inherit the frame's policy: a near-miss path is
	// the shell or a 404, never the frame CSP.
	for _, p := range []string{"/lazy/mermaid-frame.htm", "/lazy/mermaid-frame", "/lazy/mermaid-frame.htmlx"} {
		h, _ := get(p)
		require.Equal(t, webCSP, h.Get("Content-Security-Policy"), "%s must keep webCSP", p)
	}

	// And the API side is the documented posture, untouched: the frame's
	// opaque origin serializes as Origin "null", which is never echoed.
	req, err = http.NewRequest(http.MethodGet, srv.URL+"/v1/health", nil)
	require.NoError(t, err)
	req.Header.Set("Origin", "null")
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Empty(t, resp.Header.Get("Access-Control-Allow-Origin"), "Origin null is never echoed on the API")
}

// The web UI may be framed only by itself and the sites an operator already
// trusts in network.cors_allowed_origins (#8816): a page on a pool port is the
// same site as the web UI and would otherwise frame it, signed in.
func TestShellCSPFrameAncestors(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	require.Equal(t, webCSP, shellCSP(req), "no posture: 'self' alone")
	require.True(t, strings.HasSuffix(webCSP, "; frame-ancestors 'self'"))

	p := requestPosture{cors: []string{"https://Embed.example", "http://[::1]:3000", "https://x.example/path", "not an origin", "http://dash.example:8080"}}
	req = req.WithContext(context.WithValue(req.Context(), requestPostureKey{}, &p))
	require.Equal(t, webCSP+" https://embed.example http://dash.example:8080", shellCSP(req))
}
