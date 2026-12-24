package daemon

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/internal/hashutil"
	"github.com/sachiniyer/agent-factory/web"
)

// The embedded SPA serving layer for the daemon's HTTP TCP listener (#1592 Phase
// 5 PR2, design §1). Phases 2–4 made the daemon's HTTP mux the whole API; this
// file mounts the browser web client on the catch-all so the SAME listener that
// serves `/v1/...` also serves the app at `/`.
//
// The one load-bearing nuance is the auth split (§1.2): a browser starts with NO
// token, so the static shell (index.html + the JS/CSS bundle) MUST load
// unauthenticated — you cannot paste a token into a page that won't render. But
// every data path stays token-gated exactly as before. webShellHandler encodes
// that split by prefix:
//
//	/v1/...  → the authed API/WS handler (withAuth gate, unchanged)
//	anything else → the embedded static SPA, served WITHOUT a token
//
// This wrapper is applied ONLY to the TCP listener (tcpserver.go). The local unix
// socket keeps its bare mux whose `/` catch-all still 404s, so the web assets are
// never exposed on the socket path — a browser cannot reach a unix socket anyway,
// and keeping them off it means the only new surface is behind the opt-in
// listen_addr token gate.

// webCSP is the Content-Security-Policy served with every static asset. The
// bundle is fully self-contained (esbuild output, no CDN, no external fonts or
// scripts, no off-origin fetch), so `default-src 'self'` is honest and keeps it
// that way: any accidental off-origin dependency introduced later fails loudly in
// the browser instead of silently phoning home.
//
// `style-src 'self' 'unsafe-inline'` is the main relaxation (#1592 Phase 5 PR4):
// the attach terminal's xterm.js DOM renderer injects dynamic <style> elements at
// runtime (glyph dimensions + theme colors, computed from the measured font, so
// they cannot be hashed or moved into a static stylesheet). `default-src 'self'`
// alone would block them and break the terminal. The relaxation is scoped to
// STYLES only — every FETCH directive (script-src, connect-src, font-src)
// still inherits `default-src 'self'`, so the self-contained / no-off-origin
// guarantee the CSP exists to enforce is unchanged; only inline styling is
// permitted, and the app has no untrusted-HTML sink for a style-injection to ride.
// `img-src 'self' data:` lets the client paint a project-colored favicon it
// builds in the page; a data: image fetches nothing and runs no script.
// frame-src is deliberately permissive (self for the daemon web-tab proxy, plus
// any http/https origin for an external web tab): a web tab's whole purpose is to
// embed an arbitrary site. This does NOT weaken the self-contained guarantee for
// the SPA itself — script-src/connect-src/etc. still inherit default-src 'self',
// and a framed document has its OWN (separate) CSP; frame-src only governs which
// URLs the shell may embed. Framed sites are sandboxed (no allow-same-origin) so
// they get an opaque origin and cannot reach the shell or its token.
//
// `frame-ancestors 'self'` (#8816): only the web UI itself may frame the web UI.
// A web tab on a pool port has a real origin on the web UI's own host, so it is
// the SAME SITE: a page there could frame the web UI, which finds its token in
// localStorage (not partitioned for a same-site frame) and runs signed in under
// the page's overlay. shellCSP adds the origins in network.cors_allowed_origins,
// the sites an operator already trusts to embed or call af. The /v1/webtab/
// mirror's proxied answers are not served by this handler and keep their own
// rules.
const webCSP = "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-src 'self' https: http:; frame-ancestors 'self'"

// shellCSP is webCSP plus, as frame-ancestors sources, the origins of
// network.cors_allowed_origins from this request's live posture. An entry a CSP
// cannot express (an IPv6 literal, anything malformed) is left out.
func shellCSP(r *http.Request) string {
	p, ok := requestPostureFrom(r.Context())
	if !ok {
		return webCSP
	}
	csp := webCSP
	for _, o := range p.cors {
		if n := cspOrigin(o); n != "" {
			csp += " " + n
		}
	}
	return csp
}

// noWebShellMessage is what a listener that serves no frontend answers a browser
// with. It is the agent-server's side of the "who serves the web UI" boundary: the
// port exists for a daemon to drive, so a human who lands on it is lost and should
// be handed the real address rather than a bare 404 or a 401.
const noWebShellMessage = "this is an af agent-server (a headless single-workspace backend) and it serves no web UI. " +
	"The web UI is served by the daemon: run 'af daemon' and open http://localhost:8443. " +
	"This server speaks only the /v1/agent/* API that a daemon drives."

// noPreviewContentMessage is what the preview origin answers a request whose Host
// is not one of its per-tab preview hostnames (#1856) — the bare bound address, a
// plain localhost, anything but an af label. It is deliberately NOT
// noWebShellMessage: that text names the control-plane address
// (http://localhost:8443), and the preview port — which hosts untrusted
// repo/agent-controlled content and answers this branch UNAUTHENTICATED — must
// never advertise the control plane, nor call itself an "agent-server". It
// discloses only that this is the preview origin and that its addresses come from
// the UI: no control-plane address, no state, no hint about what is running.
const noPreviewContentMessage = "this is the af web-tab preview origin; it serves web-tab previews only, " +
	"each on its own hostname handed out by the af web UI. There is nothing to browse at this address."

// noWebShellHandler wraps the authed API handler for listeners that serve NO
// frontend (the agent-server, the preview origin). It answers every non-/v1 path
// with a plain 404 carrying message, and routes /v1/... through the authed handler
// untouched.
//
// The explanatory 404 sits OUTSIDE the gate, in the same place webShellHandler
// serves the shell unauthenticated — a human who opened the wrong port has no token
// to present, so gating the explanation would leave them staring at a bare 401. So
// message must disclose only a fixed, address-free string (no state, no token, no
// workspace detail): it is shown to an UNAUTHENTICATED peer.
func noWebShellHandler(api http.Handler, message string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			api.ServeHTTP(w, r)
			return
		}
		writeHTTPError(w, r, http.StatusNotFound, errors.New(message))
	})
}

// webShellHandler wraps the authed API handler so the TCP listener serves the
// embedded SPA on every non-API path while `/v1/...` keeps flowing through the
// token gate untouched. api is the fully-composed authed handler
// (withAuth(mux, gate, cors)); the static branch deliberately sits OUTSIDE it so
// the shell loads with no token.
func webShellHandler(api http.Handler) http.Handler {
	assets := web.Dist()
	gz := &web.GzipCache{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The API namespace (REST mirror, WS stream, WS events) is entirely under
		// /v1/. Route it to the authed handler so token enforcement, CORS, and the
		// mux's own routing/404 are all preserved verbatim. Everything else is the
		// web app.
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			api.ServeHTTP(w, r)
			return
		}
		serveSPA(assets, gz, w, r)
	})
}

// serveSPA serves the embedded web client for a non-API request. It serves the
// concrete asset when the path names a real embedded file, and falls back to
// index.html for any other path so browser-side client routing works (an unknown
// /path deep-link renders the app, not a 404). The static shell is
// unauthenticated by design (§1.2); the CSP header is set on every response so
// the self-contained guarantee is enforced by the browser.
func serveSPA(assets fs.FS, gz *web.GzipCache, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeHTTPError(w, r, http.StatusMethodNotAllowed,
			fmt.Errorf("method %s not allowed for %q; use GET", r.Method, r.URL.Path))
		return
	}
	w.Header().Set("Content-Security-Policy", shellCSP(r))
	// nosniff pairs with the CSP: the browser must honor the declared
	// Content-Type (set by serveAsset from the extension) and never sniff a
	// JS/HTML bundle into a different type.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// DNS prefetch is not governed by CSP: an anchor inside rendered
	// semi-trusted content would otherwise have its host prefetched.
	w.Header().Set("X-DNS-Prefetch-Control", "off")

	name := path.Clean(strings.TrimPrefix(r.URL.Path, "/"))
	if name == "" || name == "." {
		name = "index.html"
	}
	// path.Clean strips any ".." traversal to a rooted-relative name, but a
	// leading "/" or residual ".." would make fs.FS.Open reject the path; guard
	// explicitly so a hostile path deterministically falls back to the shell
	// rather than erroring.
	if name == ".." || strings.HasPrefix(name, "../") || strings.HasPrefix(name, "/") {
		name = "index.html"
	}

	if serveAsset(assets, gz, name, w, r) {
		return
	}
	// A path that NAMES A FILE but matches no embedded asset is not a client-side
	// route — overwhelmingly it is a previewed dev app's ABSOLUTE-path asset
	// (/assets/app.js, /static/js/bundle.js, /@vite/client's chunks) that resolved
	// against the origin root and escaped its /v1/webtab/ prefix (#1811). Handing
	// it the SPA shell answers "200 text/html" to a request for JavaScript or CSS:
	// the browser aborts the stylesheet on MIME mismatch and feeds the af app's own
	// HTML to a <script>, so the preview breaks with NOTHING reporting an error.
	// 404 makes that failure visible and honest instead.
	//
	// An extension-less deep link is a real client route and still renders the
	// shell — with one exception, spelled out on isEscapedAssetName.
	//
	// This does not RESCUE the asset: attributing it back to its tab would need the
	// request's Referer, and the preview iframe is sandboxed WITHOUT
	// allow-same-origin, so it has an opaque origin and Chromium sends no Referer at
	// all (measured — no referrer policy changes it). Granting the frame a real
	// origin would let a previewed dev server read the SPA's bearer token, which is
	// a far worse trade. An app whose assets are absolute must be served from its
	// own root (see docs/web.md); a dedicated preview origin is the only real fix (#1856).
	if isEscapedAssetName(name) {
		writeHTTPError(w, r, http.StatusNotFound,
			fmt.Errorf("no asset %q; if this is a web-tab preview's absolute-path asset, "+
				"it escaped the tab's proxy prefix — see docs/web.md (absolute-path assets)", r.URL.Path))
		return
	}
	// SPA fallback: the path names no embedded asset, so serve the app shell for
	// client-side routing.
	serveAsset(assets, gz, "index.html", w, r)
}

// isEscapedAssetName reports whether a name that matched no embedded asset is a
// previewed dev app's escaped ASSET rather than one of our own client routes —
// i.e. whether the honest answer is 404 instead of the SPA shell.
//
// A file extension is the usual tell (/assets/app.js). It is not the only one: a
// bundler serves part of its runtime from a reserved "@" NAMESPACE with no
// extension at all, and Vite injects exactly such a script — <script type="module"
// src="/@vite/client"> — into every page it serves, so it is the FIRST thing an
// escaped Vite preview asks us for. On the extension test alone it read as a deep
// link and got index.html back with 200 text/html, leaving the browser to parse
// our HTML as an ES module — the silent breakage #1811 set out to make honest, on
// the single most common preview stack. /@id/, /@fs/ and /@react-refresh ride the
// same namespace.
//
// A leading "@" is safe to claim: it is a bundler convention, never a route this
// app mints, and this runs only AFTER a real embedded asset failed to match — so
// a future asset actually named "@…" would have been served already and never
// reaches here.
func isEscapedAssetName(name string) bool {
	return path.Ext(name) != "" || strings.HasPrefix(name, "@")
}

// contentTypeByExt pins the media type for extensions http.ServeContent would
// otherwise get wrong for us. It is consulted before ServeContent, which honors a
// Content-Type we set ourselves and only guesses when we don't.
//
// .webmanifest is the whole list, and it needs pinning for a specific reason: Go's
// built-in table doesn't carry it, so ServeContent would fall through to sniffing
// the bytes — and a manifest sniffs as text/plain, because it IS just JSON. Pair
// that with the X-Content-Type-Options: nosniff we set on every asset and the
// browser is told, authoritatively, that the web app manifest is a text file.
// Registering it in the global mime table instead would work but is worse: it is
// process-wide mutable state that any package could stomp, whereas this is local to
// the handler that depends on it.
var contentTypeByExt = map[string]string{
	".webmanifest": "application/manifest+json",
}

// mermaidFrameAsset is the one embedded file that does NOT carry webCSP: the
// document the Docs live preview's render iframe navigates to (web/src/
// md_mermaid.ts, #6669). The whole mermaid library is INLINE in the file, so
// the document runs on a CSP its own headers describe rather than webCSP:
// default-src 'none' with a single hash source for the one module the file
// ships. The hash is computed at build time (web/build.mjs writes the
// sidecar) — the meta-CSP alternative is impossible (meta-delivered CSP
// cannot express hash sources either), and a URL source could never spell
// every origin this host may be reached at (IPv6 literals, proxy-mounted
// paths). A hash source rather than a stamped nonce keeps the served bytes
// static, which is what makes the validators below stable across restarts.
const mermaidFrameAsset = "lazy/mermaid-frame.html"

// mermaidFrameHashAsset is the build's sidecar: the base64 sha256 of the
// frame document's script ELEMENT text, which is the value CSP hash sources
// are defined over — not the file bytes.
const mermaidFrameHashAsset = "lazy/mermaid-frame.sha256"

// mermaidFrameCSP is the frame document's whole policy, computed once from
// the embedded sidecar. Nothing fetches, nothing navigates, nothing embeds —
// the inline module (hash-tagged) runs, mermaid writes inline styles, and an
// img node may paint inline data:. Every other directive a diagram could
// reach is 'none'.
//
// Two directives isolate the document itself rather than a load it names
// (#6669 re-review): the iframe element's own sandbox attribute only applies
// when af is the one framing it — this file is public (the static shell is
// pre-auth), so a foreign origin could frame it UNSANDBOXED and run the
// library at the daemon's real origin, where af's token sits in storage.
// `sandbox allow-scripts` gives the document an opaque origin however it is
// loaded — framed by anyone, or opened top-level — and `frame-ancestors
// 'self'` refuses foreign framing outright, so the only page that ever sees
// the document execute is this origin's own.
var mermaidFrameCSP = sync.OnceValue(func() string {
	sum, err := fs.ReadFile(web.Dist(), mermaidFrameHashAsset)
	if err != nil {
		panic("webserve: embedded " + mermaidFrameHashAsset + " missing (run `make web-build`): " + err.Error())
	}
	return "default-src 'none'; script-src 'sha256-" + strings.TrimSpace(string(sum)) + "'; " +
		"style-src 'unsafe-inline'; img-src data:; font-src 'none'; " +
		"connect-src 'none'; media-src 'none'; object-src 'none'; " +
		"frame-src 'none'; worker-src 'none'; child-src 'none'; " +
		"manifest-src 'none'; base-uri 'none'; form-action 'none'; " +
		"sandbox allow-scripts; frame-ancestors 'self'"
})

// mermaidFrameETag is the frame document's cache validator: a hash of the
// embedded bytes, so it changes exactly when the file does and survives
// daemon restarts — a revalidation after a restart still answers 304, and
// only a real af upgrade refetches the document. The document is ~5 MB raw
// (the whole mermaid library inline); without a validator every frame open
// paid that again, which is the #6669 re-review's phone-perf finding.
var mermaidFrameETag = sync.OnceValue(func() string {
	data, err := fs.ReadFile(web.Dist(), mermaidFrameAsset)
	if err != nil {
		panic("webserve: embedded " + mermaidFrameAsset + " missing (run `make web-build`): " + err.Error())
	}
	return `"` + hashutil.SHA256Hex(data) + `"`
})

// etagMatches reports whether an If-None-Match header selects etag — the
// header is a comma list of validators, "*" matches anything, and a weak
// prefix still matches for GET.
func etagMatches(ifNoneMatch, etag string) bool {
	for _, cand := range strings.Split(ifNoneMatch, ",") {
		cand = strings.TrimSpace(cand)
		if cand == "*" || strings.TrimPrefix(cand, "W/") == etag {
			return true
		}
	}
	return false
}

// serveAsset writes the embedded file named `name` and returns true, or returns
// false without writing if the name does not resolve to a regular file (missing,
// or a directory) so the caller can fall back to the shell. The asset bytes are
// small (a bundle + a page), so reading them whole and handing http.ServeContent
// a bytes.Reader is simpler than plumbing a Seeker and gives correct
// Content-Type/HEAD/Range handling for free.
func serveAsset(assets fs.FS, gz *web.GzipCache, name string, w http.ResponseWriter, r *http.Request) bool {
	f, err := assets.Open(name)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || info.IsDir() {
		return false
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return false
	}
	if ct, ok := contentTypeByExt[path.Ext(name)]; ok {
		w.Header().Set("Content-Type", ct)
	}
	if name == mermaidFrameAsset {
		// The frame document gets its own CSP (overriding the shell's, which
		// serveSPA already wrote) and cache validators. The bytes are static —
		// hash-authorized script, no stamped nonce — so a revalidation answers
		// 304 and a re-opened render frame does not fetch the library again.
		w.Header().Set("Content-Security-Policy", mermaidFrameCSP())
		w.Header().Set("Cache-Control", "no-cache")
		etag := mermaidFrameETag()
		w.Header().Set("ETag", etag)
		if etagMatches(r.Header.Get("If-None-Match"), etag) {
			// A 304 must carry the headers the 200 would have carried (RFC
			// 9110 §15.4.5): the validators and the Vary the compression
			// branch below would set — never the body.
			w.Header().Add("Vary", "Accept-Encoding")
			w.WriteHeader(http.StatusNotModified)
			return true
		}
	}
	// Zero modtime → ServeContent emits no Last-Modified and does no caching
	// negotiation; it still infers Content-Type from the extension and handles
	// HEAD. The assets are embedded and versioned with the binary, so per-file
	// modtimes carry no meaning.
	//
	// Text assets are served gzipped when the request allows it (#6417): the shell
	// is ~1 MB raw and ~250 KB compressed, which is the difference between a usable
	// page and 20+ s of "Connecting…" on a 3G link. The compressed form is built
	// once per process (web.GzipCache), never per request. Vary is set on every
	// compressible response, whichever form this client gets, so a shared cache
	// cannot hand the compressed bytes to a client that did not ask for them. The
	// body is still ServeContent's, so Content-Type, HEAD and Range work as before
	// (a Range addresses the encoded bytes, as for any Content-Encoding).
	body := data
	if web.Compressible(name, len(data)) {
		w.Header().Add("Vary", "Accept-Encoding")
		if gz != nil && web.AcceptsGzip(r.Header.Get("Accept-Encoding")) {
			body = gz.Get(name, data)
			w.Header().Set("Content-Encoding", "gzip")
			// ServeContent omits Content-Length when Content-Encoding is set;
			// the length is known, so say it rather than fall back to chunking.
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		}
	}
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(body))
	return true
}
