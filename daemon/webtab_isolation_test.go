package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// Workspace content never runs with the control origin's authority
// (webtab_isolation.go).

func hasSandboxCSP(h http.Header) bool {
	for _, v := range h.Values("Content-Security-Policy") {
		if strings.TrimSpace(v) == mirrorSandboxCSP {
			return true
		}
	}
	return false
}

// Rule 1: every mirrored web-tab response carries the opaque-origin sandbox, so a
// page opened top-level from the mirror (the pane's "Open") runs exactly as it does
// in the frame. The app's own policy survives beside it.
func TestWorkspaceIsolation_MirroredWebTabIsSandboxed(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'")
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, "<html>app %s</html>", r.URL.Path)
	}))
	defer upstream.Close()
	mux, id, tabID := newWebTabProxyFixture(t, upstream.URL)

	for _, sub := range []string{"", "app/viewer.html", "assets/app.js"} {
		rec := proxyGet(t, mux, id, tabID, sub)
		if rec.Code == http.StatusFound || rec.Code == http.StatusTemporaryRedirect {
			continue // the mirror-root redirect carries no document
		}
		require.Equal(t, http.StatusOK, rec.Code, "%q: %s", sub, rec.Body.String())
		assert.True(t, hasSandboxCSP(rec.Header()), "%q: a mirrored document must run sandboxed: %v", sub, rec.Header().Values("Content-Security-Policy"))
		assert.Contains(t, rec.Header().Values("Content-Security-Policy"), "default-src 'self'", "%q: the app's own policy is kept", sub)
	}
}

// A web tab's own per-tab preview origin is separate from everything by design and
// keeps the real origin its app needs.
func TestWorkspaceIsolation_PreviewOriginWebTabKeepsItsOrigin(t *testing.T) {
	m, previewAddr, _, sid, tid := startPreviewDaemon(t)
	resp := previewHostGet(t, previewHTTPClient(), previewAddr, previewHostOf(t, m, previewAddr, sid, tid), "/")
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.False(t, hasSandboxCSP(resp.Header), "%v", resp.Header.Values("Content-Security-Policy"))
}

// vscodeProxyRecorder is getVSCodeProxy returning the whole response.
func vscodeProxyRecorder(t *testing.T, mux *http.ServeMux, id, tabID, sub string) *httptest.ResponseRecorder {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, vscodeProxyPath(id, tabID, sub), nil))
		if rec.Code == http.StatusOK {
			return rec
		}
		if !strings.Contains(rec.Body.String(), "still starting") || time.Now().After(deadline) {
			t.Fatalf("GET %s: status %d, body %s", vscodeProxyPath(id, tabID, sub), rec.Code, rec.Body.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// testCommit is a realistic VS Code product segment: <quality>-<40 hex commit>.
const testCommit = "stable-1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d"

// Rule 3 for a LOCAL editor, through the real proxy: only the workbench keeps a real
// origin on the mirror; every other path the editor serves is sandboxed, in any
// spelling a case-insensitive or decoding router would still route.
func TestWorkspaceIsolation_LocalEditorSandboxesAllButTheWorkbench(t *testing.T) {
	binary := writeFakeVSCodeBinary(t, "code-server", nil)
	manager, id, tabID, _ := newVSCodeFixture(t, binary)
	mux := newHTTPMux(&controlServer{manager: manager})

	for _, sub := range []string{"", "static/out/vs/code/browser/workbench/workbench.html",
		testCommit + "/static/out/vs/workbench/workbench.web.main.js", "_static/out/browser/serviceWorker.js"} {
		rec := vscodeProxyRecorder(t, mux, id, tabID, sub)
		assert.Contains(t, rec.Body.String(), fakeVSCodeMarker)
		assert.False(t, hasSandboxCSP(rec.Header()), "%q: the workbench needs a real origin", sub)
	}
	for _, sub := range []string{"proxy/3000/", "PROXY/3000/", "Proxy/3000/x", "%70roxy/3000/", "absproxy/5173/index.html", "AbsProxy/5173/",
		"vscode-remote-resource?path=/repo/evil.html", testCommit + "/vscode-remote-resource?path=/repo/x.svg",
		"STATIC/out/x.html", "%73tatic/out/x.html", "web-extension-resource/x/y.html", "login", "unknown/route.html"} {
		rec := vscodeProxyRecorder(t, mux, id, tabID, sub)
		assert.True(t, hasSandboxCSP(rec.Header()), "%q: anything but the workbench must run sandboxed", sub)
	}
}

// Rule 2: the mirror never serves a RELAYED editor (the VS Code tab of an off-box
// workspace), and refuses before resolving the target, so the editor is not
// started on the workspace's host for nothing. Its own origin is not refused.
func TestWorkspaceIsolation_MirrorRefusesARelayedEditor(t *testing.T) {
	binary := writeFakeVSCodeBinary(t, "code-server", nil)
	manager, _, _, _ := newVSCodeFixture(t, binary)
	repoPath := setupControlRepo(t)
	inst, err := session.NewInstance(session.InstanceOptions{Title: "offbox", Path: repoPath, Program: "claude"})
	require.NoError(t, err)
	inst.SetBackend(remoteTypeBackend{session.NewFakeBackend()})
	inst.SetStartedForTest(true)
	inst.AddTabWithIDForTest("tab-editor", "VS Code", session.TabKindVSCode)
	manager.mu.Lock()
	manager.instances[daemonInstanceKey("repo-offbox", "offbox")] = inst
	manager.mu.Unlock()
	editor, relayed := manager.trackedEditorTab(inst.ID, "tab-editor")
	require.True(t, editor && relayed)

	cs := &controlServer{manager: manager}
	// By stable id and by title alike: WebTabTarget resolves both, so the
	// refuse-before-start check must too.
	for _, addr := range []string{inst.ID, "offbox"} {
		rec := httptest.NewRecorder()
		newHTTPMux(cs).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, vscodeProxyPath(addr, "tab-editor", ""), nil))
		assert.Contains(t, rec.Body.String(), "only on an", "%s: the mirror shows the notice: %s", addr, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "network.preview_listen_addr")
		assert.Contains(t, rec.Body.String(), "network.tab_origin_ports")
		assert.NotContains(t, rec.Body.String(), "runtime cannot run an editor",
			"%s: refused before the target resolved — resolving would have tried to start the editor", addr)
	}

	// The same tab on an editor's own origin goes on to resolve (and here fails,
	// because the fake backend has no editor relay) — it is not the mirror's refusal.
	own := httptest.NewRecorder()
	cs.serveWebTabRoute(own, httptest.NewRequest(http.MethodGet, "/", nil), webTabRoute{
		sessionID: inst.ID, tabID: "tab-editor", previewOrigin: true,
	})
	assert.NotContains(t, own.Body.String(), "only on an")
}

func TestEditorPathKeepsItsOrigin(t *testing.T) {
	for _, rest := range []string{"", "/", "vscode", "vscode/", "static/out/x.js", "static/out/vs/workbench/contrib/webview/browser/pre/index.html",
		testCommit + "/", testCommit + "/static/out/vs/workbench/workbench.web.main.js", "vscode/" + testCommit + "/static/x.css",
		"callback", testCommit + "/callback", "oss-dev/static/x.js", "_static/out/browser/serviceWorker.js"} {
		assert.True(t, editorPathKeepsItsOrigin(rest), "the workbench: %q", rest)
	}
	for _, rest := range []string{
		// code-server's port proxy, in the spellings its case-insensitive router accepts
		"proxy/3000/", "PROXY/3000/", "Proxy/3000", "absproxy/5173/", "ABSPROXY/5173/", "%70roxy/3000/", "proxy%2F3000",
		// worktree files, at the root and under the product segment
		"vscode-remote-resource", testCommit + "/vscode-remote-resource", "a/b/vscode-remote-resource",
		// the allow-listed names, in any other spelling, place or shape
		"STATIC/x.js", "Static/x.js", "%73tatic/x.js", "static", "static%2Fx.js", "_STATIC/x", "_static", "vscode/_static/x",
		"CALLBACK", "callback/x", "x/static/y.js", testCommit, strings.ToUpper(testCommit) + "/static/x.js", "stable-xyz/static/x.js",
		// everything else the editors serve, and anything unknown
		"web-extension-resource/x", "login", "healthz", "update/check", "mint-key", "manifest.json", "version", "anything/else.html"} {
		assert.False(t, editorPathKeepsItsOrigin(rest), "not the workbench: %q", rest)
	}
}

func TestWorkspaceSandboxPolicyMatrix(t *testing.T) {
	mirror := webTabRoute{rest: "x", escapedRest: "x"}
	own := webTabRoute{rest: "x", escapedRest: "x", previewOrigin: true}
	assert.Equal(t, mirrorSandboxCSP, workspaceSandboxPolicy(mirror, session.TabKindWeb))
	assert.Empty(t, workspaceSandboxPolicy(own, session.TabKindWeb), "a per-tab preview origin keeps its origin")
	for _, route := range []webTabRoute{{}, {previewOrigin: true}, {rest: "static/x.js", escapedRest: "static/x.js"}} {
		assert.Empty(t, workspaceSandboxPolicy(route, session.TabKindVSCode), "the workbench keeps its origin: %+v", route)
	}
	for _, route := range []webTabRoute{mirror, own, {rest: "proxy/3000/", escapedRest: "PROXY/3000/", previewOrigin: true}} {
		assert.Equal(t, mirrorSandboxCSP, workspaceSandboxPolicy(route, session.TabKindVSCode),
			"anything but the workbench is sandboxed on every route: %+v", route)
	}
}

// Rule 5: a workspace response never acts on a whole origin it shares.
func TestConfineOriginHeaders(t *testing.T) {
	const prefix = "/v1/webtab/s1/t1"
	mirror := webTabRoute{prefix: prefix}
	own := webTabRoute{previewOrigin: true}
	run := func(route webTabRoute, kind session.TabKind, set map[string]string) http.Header {
		h := http.Header{}
		for k, v := range set {
			h.Set(k, v)
		}
		confineOriginHeaders(h, route, kind)
		return h
	}
	wipe := map[string]string{"Clear-Site-Data": `"storage", "cookies"`}
	assert.Empty(t, run(mirror, session.TabKindWeb, wipe).Get("Clear-Site-Data"), "the web UI's origin")
	assert.Empty(t, run(mirror, session.TabKindVSCode, wipe).Get("Clear-Site-Data"), "the web UI's origin")
	assert.Empty(t, run(own, session.TabKindVSCode, wipe).Get("Clear-Site-Data"), "an editor's origin belongs to the editor")
	assert.NotEmpty(t, run(own, session.TabKindWeb, wipe).Get("Clear-Site-Data"), "a web tab's own preview origin is the app's")
	port := webTabRoute{previewOrigin: true, poolPort: true}
	assert.Empty(t, run(port, session.TabKindVSCode, wipe).Values("Clear-Site-Data"), "an editor's port belongs to the editor")
	assert.Equal(t, `"storage"`, run(port, session.TabKindWeb, wipe).Get("Clear-Site-Data"), "a tab port keeps per-origin types")

	// The scope is set to EXACTLY the tab's prefix, whatever the app asked for — a
	// computed value cannot be clamped safely (a browser reads "\" as "/" where
	// Go's path does not), so nothing the app sends is echoed.
	for _, value := range []string{"/", "/app/", `\..\..\`, "..\\..\\", `\\evil\`, "../../../", "%2e%2e/", "http://127.0.0.1:8443/"} {
		got := run(mirror, session.TabKindWeb, map[string]string{"Service-Worker-Allowed": value}).Get("Service-Worker-Allowed")
		assert.Equal(t, prefix+"/", got, "Service-Worker-Allowed %q is forced to the tab prefix", value)
	}
	assert.Empty(t, run(mirror, session.TabKindWeb, nil).Values("Service-Worker-Allowed"), "nothing is added")
	// A web tab's own preview origin is the app's to scope; it is left alone there.
	assert.Equal(t, "/", run(own, session.TabKindWeb, map[string]string{"Service-Worker-Allowed": "/"}).Get("Service-Worker-Allowed"))
}

// #8962: cookies are kept per host, so on a web tab's port Clear-Site-Data keeps
// only the types a browser keeps per origin.
func TestConfineClearSiteData(t *testing.T) {
	for _, c := range []struct {
		in   []string
		want []string
	}{
		{[]string{`"cookies"`}, nil},
		{[]string{`"*"`}, []string{`"cache", "storage", "executionContexts"`}},
		{[]string{`"cache"`, `"cookies"`, ` "storage" `}, []string{`"cache", "storage"`}},
		{[]string{`"cache","COOKIES" ,	"Storage"`}, []string{`"cache", "Storage"`}},
		{[]string{`cookies, cache`}, []string{`cache`}},
		{[]string{`"cookies";a=1, "cook\ies", "*"`}, []string{`"cache", "storage", "executionContexts"`}},
		{[]string{`"prefetchCache", "cookies", "clientHints"`}, []string{`"prefetchCache", "clientHints"`}},
		{[]string{` , ,`}, nil},
		{[]string{`"executionContexts"`}, []string{`"executionContexts"`}},
	} {
		h := http.Header{}
		for _, v := range c.in {
			h.Add("Clear-Site-Data", v)
		}
		confineClearSiteData(h)
		assert.Equal(t, c.want, h.Values("Clear-Site-Data"), "%q", c.in)
	}
	h := http.Header{}
	confineClearSiteData(h)
	assert.NotContains(t, h, "Clear-Site-Data", "nothing is added")
}

func TestEditorPathUnderStaticRoot(t *testing.T) {
	for _, rest := range []string{
		"static/out/x.js",
		testCommit + "/static/out/vs/workbench/contrib/webview/browser/pre/index.html",
		"vscode/" + testCommit + "/static/out/x.css",
		"_static/out/browser/serviceWorker.js",
		testCommit + "/static/out/vs/workbench/services/extensions/worker/webWorkerExtensionHostIframe.html",
		"oss-dev/static/out/x.js",
		// code-server decodes + case-folds, so these are under static too.
		"%73tatic/out/x.js", strings.ToUpper(testCommit) + "/STATIC/out/x.js", testCommit + "/static%2fout/x.js",
	} {
		assert.True(t, editorPathUnderStaticRoot(rest), rest)
	}
	for _, rest := range []string{
		"", "/", "callback", "vscode", testCommit + "/", testCommit,
		// the port proxy's own "static" is relayed content, not an editor static root
		"proxy/3000/static/x.js", "absproxy/5173/static/app.js",
		"vscode-remote-resource", "login", "web-extension-resource/x",
	} {
		assert.False(t, editorPathUnderStaticRoot(rest), rest)
	}
}

func TestEditorNonCanonicalRefusal(t *testing.T) {
	refused := func(escapedRest string) bool {
		return editorNonCanonicalRefusal(webTabRoute{escapedRest: escapedRest, rest: escapedRest}) != nil
	}
	// Canonical rests (no leading slash, already cleaned) pass; a single trailing
	// slash is canonical.
	for _, esc := range []string{"", "static/out/x.js", "proxy/3000/", testCommit + "/static/out/x.js", "vscode/" + testCommit + "/static/"} {
		assert.False(t, refused(esc), "canonical: %q", esc)
	}
	// An EXTRA leading slash — what an editor-origin port leaves after stripping one
	// from "//…" (P1b) — is a leading empty segment and must be refused, not trimmed.
	for _, esc := range []string{"/static/out/x.js", "/webview/browser/pre/index.html", "//x"} {
		assert.True(t, refused(esc), "leading empty segment: %q", esc)
	}
	// The rest of the class: inner empty/dot segments, encoded separators, malformed.
	for _, esc := range []string{"static//out/x.js", "a/./b", "a/../b", "static%2fout/x", "a%5cb", "bad%zz"} {
		assert.True(t, refused(esc), "non-canonical: %q", esc)
	}
}

// webviewParentOrigin must read the query exactly as the host page's URLSearchParams
// does, so the daemon judges the value the page acts on.
func TestWebviewParentOrigin(t *testing.T) {
	present := func(q, want string) {
		v, count := webviewParentOrigin(q)
		assert.GreaterOrEqual(t, count, 1, "%q: parentOrigin should be present", q)
		assert.Equal(t, want, v, "%q", q)
	}
	absent := func(q string) {
		_, count := webviewParentOrigin(q)
		assert.Equal(t, 0, count, "%q: no parentOrigin key", q)
	}
	present("parentOrigin=http://127.0.0.1:9100", "http://127.0.0.1:9100")
	present("id=1&parentOrigin=http://x", "http://x")
	present("parentOrigin=http%3A%2F%2Fx%3A1", "http://x:1")
	// An encoded KEY still decodes to parentOrigin, as URLSearchParams reads it.
	present("%70arentOrigin=http://evil", "http://evil")
	present("%70%61rentOrigin=http://evil", "http://evil")
	// URLSearchParams.get returns the FIRST; a ";" is a literal, not a separator.
	present("parentOrigin=http://a&parentOrigin=http://b", "http://a")
	if _, count := webviewParentOrigin("parentOrigin=http://a&parentOrigin=http://b"); count != 2 {
		t.Errorf("two parentOrigin keys should count 2, got %d", count)
	}
	present("parentOrigin=http://good;x=1&y=2", "http://good;x=1")
	present("parentOrigin=", "")
	// No parentOrigin KEY: a ";" does not start one (URLSearchParams ignores ";"),
	// "+" is a space (so "parent Origin" is a different key), and %2b is a literal "+".
	absent("id=1")
	absent("a=1;parentOrigin=http://evil")
	absent("parent+Origin=http://evil")
	absent("par%2bentOrigin=http://evil")
}

// Rule 6: a webview-host request is admitted only when the editor's own page loads
// it — the browser attests same-origin, or parentOrigin names the request's own
// origin. A cross-port loader (same host, another editor port) is refused.
func TestEditorStaticDocumentRefusal(t *testing.T) {
	const host = "127.0.0.1:9100"
	webviewHost := testCommit + "/static/out/vs/workbench/contrib/webview/browser/pre/index.html"
	workerHost := testCommit + "/static/out/vs/workbench/services/extensions/worker/webWorkerExtensionHostIframe.html"
	build := func(path, query, dest, site string) *http.Request {
		target := "/v1/webtab/s/t/" + path
		if query != "" {
			target += "?" + query
		}
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.Host = host
		if dest != "" {
			r.Header.Set("Sec-Fetch-Dest", dest)
		}
		if site != "" {
			r.Header.Set("Sec-Fetch-Site", site)
		}
		return r
	}
	refused := func(path, query, dest, site string) bool {
		return editorStaticDocumentRefusal(build(path, query, dest, site), webTabRoute{escapedRest: path}, nil) != nil
	}
	// Both host pages, framed cross-port (same-site) as iframe/frame/object/embed —
	// refused, WITHOUT either page being named in the rule.
	for _, p := range []string{webviewHost, workerHost} {
		for _, dest := range []string{"iframe", "frame", "object", "embed", "document"} {
			assert.True(t, refused(p, "", dest, "same-site"), "%s cross-port as %s", p, dest)
			assert.True(t, refused(p, "", dest, "cross-site"), "%s cross-site as %s", p, dest)
			// The editor's own page (same-origin), and a user-typed URL (none), load it.
			assert.False(t, refused(p, "", dest, "same-origin"), "%s same-origin as %s", p, dest)
			assert.False(t, refused(p, "", dest, "none"), "%s none as %s", p, dest)
		}
	}
	// A sub-resource under static is not a framing: admitted whatever the site, across
	// the allow-list.
	for _, dest := range []string{"script", "style", "image", "font", "empty", "worker", "serviceworker", "manifest", "audio", "video"} {
		assert.False(t, refused(testCommit+"/static/out/x", "", dest, "cross-site"), "sub-resource dest %q", dest)
	}
	// Inverted allow-list: a dest this does not recognise — a future nested context
	// like fencedframe, or anything new — is treated as framing and refused cross-port.
	for _, dest := range []string{"fencedframe", "somenewdest"} {
		assert.True(t, refused(webviewHost, "", dest, "same-site"), "unknown/new nested dest %q is refused cross-port", dest)
		assert.False(t, refused(webviewHost, "", dest, "same-origin"), "unknown/new nested dest %q is allowed same-origin", dest)
	}
	// Not under a static root: the port proxy and the shell are this rule's business
	// never, even framed cross-site.
	assert.False(t, refused("proxy/3000/", "", "iframe", "cross-site"), "the port proxy is not a static root")
	assert.False(t, refused("", "", "iframe", "cross-site"), "the shell root is exempt (framed cross-origin to show an editor port)")
	// Old browser (no Sec-Fetch-Dest): the parentOrigin fallback, judged on DECODED
	// keys exactly as URLSearchParams reads them. A host-page load carries
	// parentOrigin; a bare sub-resource does not.
	assert.True(t, refused(webviewHost, "parentOrigin=http://127.0.0.1:9101", "", ""), "old browser, foreign parentOrigin")
	assert.True(t, refused(workerHost, "parentOrigin=http://127.0.0.1:9101", "", ""), "old browser, foreign parentOrigin (worker)")
	assert.False(t, refused(webviewHost, "parentOrigin=http://127.0.0.1:9100", "", ""), "old browser, own parentOrigin")
	assert.False(t, refused(webviewHost, "id=1", "", ""), "old browser, no parentOrigin (sub-resource)")
	// An ENCODED parentOrigin key must not slip past (P1a): %70arentOrigin decodes
	// to parentOrigin, which the page reads but a raw-substring test would miss.
	assert.True(t, refused(webviewHost, "%70arentOrigin=http://127.0.0.1:9101", "", ""), "old browser, encoded foreign parentOrigin key")
	assert.True(t, refused(workerHost, "%70%61rentOrigin=http://127.0.0.1:9101", "", ""), "old browser, encoded foreign parentOrigin key (worker)")
	assert.False(t, refused(webviewHost, "%70arentOrigin=http://127.0.0.1:9100", "", ""), "old browser, encoded own parentOrigin key")
	assert.True(t, refused(webviewHost, "parentOrigin=http://a;x=1&parentOrigin=http://b", "", ""), "old browser, first parentOrigin names another origin")
}

// Rule 6 through the real proxy: a foreign loader is refused before the editor
// serves the host page, and the editor's own page gets it at a real origin (rule 3).
func TestWorkspaceIsolation_WebviewHostRefusesAForeignLoader(t *testing.T) {
	binary := writeFakeVSCodeBinary(t, "code-server", nil)
	manager, id, tabID, _ := newVSCodeFixture(t, binary)
	mux := newHTTPMux(&controlServer{manager: manager})
	hostPath := testCommit + "/static/out/vs/workbench/contrib/webview/browser/pre/index.html"

	// Warm the editor with a plain workbench GET so the host request below is not
	// answered by the "still starting" notice.
	vscodeProxyRecorder(t, mux, id, tabID, "")

	foreign := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, vscodeProxyPath(id, tabID, hostPath)+"?parentOrigin=http://127.0.0.1:9101", nil)
	req.Host = "127.0.0.1:9100"
	mux.ServeHTTP(foreign, req)
	assert.Equal(t, http.StatusForbidden, foreign.Code, "a cross-port loader is refused: %s", foreign.Body.String())

	// The same, reached by a percent-encoded host path that code-server would decode:
	// still recognized as the host, still refused (bypass 1).
	encPath := testCommit + "/static/out/vs/workbench/contrib/%77ebview/browser/pre/index.html"
	enc := httptest.NewRecorder()
	encReq := httptest.NewRequest(http.MethodGet, vscodeProxyPath(id, tabID, encPath)+"?parentOrigin=http://127.0.0.1:9101", nil)
	encReq.Host = "127.0.0.1:9100"
	mux.ServeHTTP(enc, encReq)
	assert.Equal(t, http.StatusForbidden, enc.Code, "an encoded host path is still guarded: %s", enc.Body.String())

	own := httptest.NewRecorder()
	ownReq := httptest.NewRequest(http.MethodGet, vscodeProxyPath(id, tabID, hostPath), nil)
	ownReq.Header.Set("Sec-Fetch-Site", "same-origin")
	mux.ServeHTTP(own, ownReq)
	require.Equal(t, http.StatusOK, own.Code, own.Body.String())
	assert.Contains(t, own.Body.String(), fakeVSCodeMarker)
	assert.False(t, hasSandboxCSP(own.Header()), "the webview host is the workbench; it keeps a real origin")
}

// Rule 5 through the real proxy, on the mirror.
func TestWorkspaceIsolation_MirrorConfinesOriginWideHeaders(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Clear-Site-Data", `"*"`)
		w.Header().Set("Service-Worker-Allowed", "/")
		w.Header().Set("Content-Type", "text/javascript")
		fmt.Fprint(w, "self.onfetch = () => {}")
	}))
	defer upstream.Close()
	mux, id, tabID := newWebTabProxyFixture(t, upstream.URL)
	rec := proxyGet(t, mux, id, tabID, "sw.js")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, rec.Header().Values("Clear-Site-Data"))
	assert.Equal(t, webtabPathPrefix+id+"/"+tabID+"/", rec.Header().Get("Service-Worker-Allowed"))
}

// The header's flags are the web client's mirror-frame sandbox; web/src/tabaddr.test.ts
// pins webSandbox(false, false) to the same literal.
func TestMirrorSandboxMatchesTheClientsFrameSandbox(t *testing.T) {
	assert.Equal(t, "sandbox allow-scripts allow-forms allow-popups allow-modals", mirrorSandboxCSP)
}

// Rule 4: an editor's WebSocket is accepted only from the editor's own origin. The
// fake stands in for openvscode-server, which checks no Origin itself, so whatever
// is refused here af refused. A refused handshake is answered before the target
// resolves, so it never starts the editor either.
func TestWorkspaceIsolation_EditorWebSocketOnlyFromItsOwnOrigin(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "argv")
	binary := writeFakeVSCodeBinary(t, "openvscode-server", map[string]string{fakeVSCodeArgsEnv: argsFile})
	manager, id, tabID, _ := newVSCodeFixture(t, binary)
	srv := httptest.NewServer(newHTTPMux(&controlServer{manager: manager}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + vscodeProxyPath(id, tabID, "ws")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dial := func(origin string) (*websocket.Conn, *http.Response, error) {
		h := http.Header{}
		if origin != "" {
			h.Set("Origin", origin)
		}
		return websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: h})
	}
	_, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
	foreign := []string{
		"http://127.0.0.1:3000", // a dev server on another port of this host
		"null",                  // a sandboxed page: rule 3's, or a mirrored web tab's
		"http://localhost:" + port,
		"http://attacker.example",
		"http://127.0.0.1:" + port + ".attacker.example",
	}
	for _, origin := range foreign {
		c, resp, err := dial(origin)
		if c != nil {
			_ = c.CloseNow()
		}
		require.Error(t, err, "Origin %q must not reach the editor's WebSocket", origin)
		require.NotNil(t, resp, "Origin %q: %v", origin, err)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, "Origin %q", origin)
	}
	// The same tab addressed by its session's TITLE is refused before it starts too.
	byTitle := "ws" + strings.TrimPrefix(srv.URL, "http") + vscodeProxyPath("vscodeproxy", tabID, "ws")
	c, resp, err := websocket.Dial(ctx, byTitle, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"null"}}})
	if c != nil {
		_ = c.CloseNow()
	}
	require.Error(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "by title")
	_, statErr := os.Stat(argsFile)
	assert.True(t, os.IsNotExist(statErr), "a refused handshake, by id or title, must not start the editor (argv file: %v)", statErr)

	// The editor's own page (and a non-browser client, which sends no Origin) still
	// gets a real, relaying connection.
	waitForVSCodeReady(t, srv.Client(), srv.URL+vscodeProxyPath(id, tabID, ""))
	for _, origin := range []string{srv.URL, ""} {
		c, _, err := dial(origin)
		require.NoError(t, err, "Origin %q is the editor's own", origin)
		require.NoError(t, c.Write(ctx, websocket.MessageText, []byte("af-own-origin")))
		_, got, err := c.Read(ctx)
		require.NoError(t, err)
		assert.Equal(t, "af-own-origin", string(got))
		_ = c.CloseNow()
	}
	// A running editor is refused the same way.
	c, resp, err = dial("http://127.0.0.1:3000")
	if c != nil {
		_ = c.CloseNow()
	}
	require.Error(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
}

// Rule 4 holds on an editor's OWN origin too (the preview listener's editor origin
// and the editor-origin ports reach the same core with previewOrigin set): there it
// protects the editor from a page on any other origin, the browser's other tabs
// included.
func TestWorkspaceIsolation_EditorWebSocketRuleOnItsOwnOrigin(t *testing.T) {
	binary := writeFakeVSCodeBinary(t, "openvscode-server", nil)
	manager, id, tabID, _ := newVSCodeFixture(t, binary)
	cs := &controlServer{manager: manager}
	const host = "afabc123.localhost:8444"
	serve := func(origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/ws", nil)
		req.Host = host
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		cs.serveWebTabRoute(rec, req, webTabRoute{sessionID: id, tabID: tabID, escapedRest: "ws", rest: "ws", previewOrigin: true})
		return rec
	}
	const refusal = "editor accepts connections only from its own page"
	for _, origin := range []string{
		"http://127.0.0.1:8443",         // the web UI's origin is another origin here
		"http://afother.localhost:8444", // another session's editor
		"null",
	} {
		rec := serve(origin)
		assert.Equal(t, http.StatusForbidden, rec.Code, "Origin %q on %s: %s", origin, host, rec.Body.String())
		assert.Contains(t, rec.Body.String(), refusal)
	}
	// Its own origin passes the rule (and goes on to the editor, which a recorder
	// cannot hand a connection to — what matters here is that af did not refuse it).
	assert.NotContains(t, serve("http://"+host).Body.String(), refusal)
}

func TestEditorUpgradeRefusal(t *testing.T) {
	upgrade := func(host, origin string, mutate func(*http.Request)) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/v1/webtab/s/t/ws", nil)
		r.Host = host
		r.Header.Set("Connection", "keep-alive, Upgrade")
		r.Header.Set("Upgrade", "websocket")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if mutate != nil {
			mutate(r)
		}
		return r
	}
	refused := func(r *http.Request, allowed ...string) bool { return editorUpgradeRefusal(r, allowed) != nil }

	// Its own origin, and no Origin at all (not a browser), are admitted.
	assert.False(t, refused(upgrade("127.0.0.1:8443", "http://127.0.0.1:8443", nil)))
	assert.False(t, refused(upgrade("127.0.0.1:8443", "", nil)))
	assert.False(t, refused(upgrade("box.ts.net", "https://box.ts.net", func(r *http.Request) {
		r.Header.Set("X-Forwarded-Proto", "https") // tailscale serve keeps Host
	})))
	// Behind a same-host proxy that rewrote Host: the browser's name, admitted by
	// network.allowed_hosts, from a loopback peer — exactly as the web UI's streams.
	behindProxy := func(r *http.Request) {
		r.RemoteAddr = "127.0.0.1:5555"
		r.Header.Set("X-Forwarded-Host", "box.example.com")
	}
	assert.False(t, refused(upgrade("127.0.0.1:8443", "http://box.example.com", behindProxy), "box.example.com"))
	assert.True(t, refused(upgrade("127.0.0.1:8443", "http://box.example.com", behindProxy)), "a forwarded name the daemon does not answer to vouches for nothing")

	// Any other origin is refused, whatever the upgrade's spelling.
	for _, origin := range []string{"null", "http://127.0.0.1:3000", "http://localhost:8443", "https://127.0.0.1:8443/x", "http://attacker.example"} {
		assert.True(t, refused(upgrade("127.0.0.1:8443", origin, nil)), origin)
	}
	assert.True(t, refused(upgrade("127.0.0.1:8443", "null", func(r *http.Request) { r.Header.Set("Connection", "upgrade") })))
	assert.True(t, refused(upgrade("127.0.0.1:8443", "null", func(r *http.Request) { r.Header.Del("Upgrade") })), "a Connection: upgrade alone counts")
	assert.True(t, refused(upgrade("127.0.0.1:8443", "null", func(r *http.Request) { r.Header.Set("Upgrade", "h2c") })), "every upgrade, not only websocket")

	// A request that asks for no protocol switch is not this rule's.
	plain := httptest.NewRequest(http.MethodGet, "/v1/webtab/s/t/", nil)
	plain.Host = "127.0.0.1:8443"
	plain.Header.Set("Origin", "null")
	assert.False(t, refused(plain))
}
