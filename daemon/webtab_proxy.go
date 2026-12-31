package daemon

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/session"
)

// webtabPathPrefix is the path all web-tab reverse-proxy requests sit under. It
// is the one route where the scoped af_webtab_token cookie is honored (see
// webTabAwareToken) so an iframe's sub-resource requests — which cannot carry the
// Authorization header or a query token — still authenticate.
const webtabPathPrefix = "/v1/webtab/"

// webtabTokenCookie carries the bearer token for web-tab sub-resource requests on
// the TCP listener. The proxy handler sets it (scoped to webtabPathPrefix)
// after a header/query token first authorized the iframe's top-level navigation;
// the auth gate then accepts it for FOLLOW-UP requests under that prefix only.
const webtabTokenCookie = "af_webtab_token" //nolint:gosec // cookie name, not a credential

// webtabTokenQueryParam is the query param the daemon's OWN credential rides on a
// web-tab iframe's top-level navigation. It is deliberately DISTINCT from the
// general agentproto.AccessTokenQueryParam ("access_token"): the proxy mirrors the
// framed target's WHOLE query to the dev server, so if the daemon also rode
// ?access_token= it would collide with a target that uses its own ?access_token=.
// The collision is not cosmetic — the daemon would read the app's value as its
// credential and 401 the iframe (auth reads the first value), and the exempt-peer
// strip would remove the app's value instead of the daemon's. A private name keeps
// the two credentials from ever meeting. Mirrored in web/src/tabaddr.ts
// (webProxyPath); shares the cookie's string because it is the same credential on
// a different transport.
const webtabTokenQueryParam = "af_webtab_token" //nolint:gosec // query-param name, not a credential

// webtabErrorHeader marks a proxy failure response the DAEMON generated, as opposed
// to one the dev server itself answered with (#1909).
//
// It exists because status alone cannot tell the two apart. The proxy relays upstream
// statuses unchanged, so an app that serves its own 502 — a framework proxy whose
// backend is down, a local gateway error page — is byte-for-byte indistinguishable
// from af's own "the dev server never answered" 502. The web client suppressed both
// and showed the dead-server fallback, hiding a page the app really served.
//
// The ErrorHandler REPLACES the response when the upstream never answered, and runs
// only then, so a marker set there is present exactly when af generated the failure.
// It is STRIPPED from every upstream response (see ModifyResponse) so the upstream
// cannot forge it: the client trusts this header, and what the client trusts the
// proxy must control (#1879).
const webtabErrorHeader = "X-AF-Webtab-Error"

// webtabErrorUpstreamUnreachable is the only reason af generates a failure for today:
// the transport never got an answer. The client keys on the header's PRESENCE, not
// this value, so a future reason needs no client change.
const webtabErrorUpstreamUnreachable = "upstream-unreachable"

// webTabTarget is where one iframe tab's traffic is sent. The two tab kinds reach
// their upstream over DIFFERENT transports, and this is what carries the
// difference to the proxy.
//
// A WEB tab names a real loopback dev server: URL is its address and the proxy
// dials TCP. A VSCODE tab is served over a unix socket the daemon owns (#1873):
// SocketPath is the real endpoint and URL is a dummy http://vscode.invalid that
// exists only because HTTP needs a host — the transport dials the socket and the
// host never reaches the wire.
type webTabTarget struct {
	// URL is the upstream base URL. Real for a web tab; a dummy for vscode.
	URL string
	// SocketPath, when non-empty, is the unix socket to dial INSTEAD of URL's
	// host. It is set only for a daemon-owned editor.
	SocketPath string
	// Transport dials SocketPath. It belongs to the editor process and outlives
	// the request, so it must be used rather than rebuilt here — see the field
	// comment on vscodeServer.transport for why per-request or shared would both
	// be wrong. Nil for a web tab, which leaves the proxy on http.DefaultTransport.
	Transport *http.Transport
	Kind      session.TabKind
	// RelayedEditor marks the editor of an off-box workspace (W5.4): it is reached
	// through the agent-server's server-owned relay, so it has no SocketPath on this
	// machine, but like a socket target it names no host an attacker could aim — the
	// dialer ignores the address. It earns the same editor treatment as a socket
	// target (no loopback check, no Host rewriting) and nothing a web tab does.
	RelayedEditor bool
}

// isUnixSocket reports whether this target is reached over a unix socket rather
// than TCP — the predicate that decides both the dialer and which safety check
// applies (loopback for TCP, the socket's own 0600-in-0700 perms for a socket).
func (t webTabTarget) isUnixSocket() bool { return t.SocketPath != "" }

// isServerOwnedEditor reports whether the target is an editor af itself started and
// reaches by a dialer that ignores the URL: a local socket, or a relayed one. It is
// the predicate for the checks that ask "does this URL name a host?", which such a
// target answers no to. Arbitrary web targets never satisfy it.
func (t webTabTarget) isServerOwnedEditor() bool {
	return t.isUnixSocket() || (t.RelayedEditor && t.Kind == session.TabKindVSCode)
}

// roundTripper is the proxy's transport for this target: the editor's socket
// dialer, or nil to leave httputil.ReverseProxy on http.DefaultTransport.
//
// It returns an INTERFACE, so a nil *http.Transport must become a nil
// RoundTripper explicitly — assigning a typed nil pointer to the interface field
// would make it non-nil, and ReverseProxy would call it and panic instead of
// falling back to the default.
func (t webTabTarget) roundTripper() http.RoundTripper {
	if t.Transport == nil {
		return nil
	}
	return t.Transport
}

// WebTabTarget resolves the target of the iframe tab addressed by tabID —
// the tab's STABLE id (#1738), not its ordinal — in the session addressed by
// sessionID. It errors when the session or tab is missing, when the session is
// archived, or when the tab is not an iframe kind. It also returns the tab's kind,
// which the proxy needs to shape the upstream request.
//
// Addressing by id is what keeps an open preview pinned to the dev server it was
// opened on: closing a LOWER tab shifts every higher ordinal down, so an
// ordinal-keyed proxy would silently start relaying a DIFFERENT tab's dev server
// to a frame that never navigated (#1810). An id that names no live tab resolves
// to nothing — a clean 404 — rather than to whatever now occupies its old slot.
// A VSCODE pane rides the same guarantee: a moved tab can never repoint it at
// another session's editor.
//
// For a web tab the target is the normalized URL stored at create time. For a
// VSCODE tab there is no stored URL by design: the target is the daemon-managed
// per-session code-server, ENSURED here — spawned on the first request and
// respawned if it died. Resolving on every request is what makes the editor
// self-heal (a crashed editor recovers on the next render or pane reload) and
// what makes restore work with no stored state: the editor's socket is live only
// while its process is, so a persisted target could only ever be a dead endpoint
// after a restart.
//
// A missing editor binary surfaces as errVSCodeBinaryMissing, which the proxy
// renders as an install hint rather than an error.
func (m *Manager) WebTabTarget(sessionID, tabID string) (webTabTarget, error) {
	instance, repoID, title, err := m.resolveStreamSession(sessionID, "")
	if err != nil {
		return webTabTarget{}, err
	}
	if instance == nil {
		return webTabTarget{}, fmt.Errorf("session %q not found", sessionID)
	}
	// An archived session is INERT, so its preserved web tab must not be served
	// (#1809 follow-up). Archive keeps the tab's URL so a restore can render it
	// again, but the target is a bare loopback address captured whenever the tab was
	// created: the dev server behind it is long gone, and the port may now host
	// something else entirely. Proxying it would make an archived session reach into
	// a live port on the daemon's machine — the opposite of inert. The tab starts
	// resolving again the moment a restore begins (its worktree is home by then).
	//
	// WebTabServeBlocked, not the settled IsArchived: the fence has to go up when
	// the archive STARTS, not when it finishes. BeginArchive raises OpArchiving and
	// only then tears tmux down and moves the worktree, so a gate on LiveArchived
	// alone would let an already-open iframe keep proxying through that whole
	// teardown. This route is not serialized with ArchiveSession (a proxied request
	// must not block behind a worktree move), so the fence lives on the instance.
	//
	// Checked before the tab lookup: it is a property of the SESSION, so it holds
	// however the tab is addressed.
	//
	// It fences a VSCODE tab too, for a different reason with the same conclusion:
	// serving one SPAWNS an editor, and an archived session's worktree has been
	// moved out to the archive dir. (ensureVSCodeServer refuses on its own via
	// TabSpawnBlocked — this just refuses earlier, before any kind lookup.) The
	// message stays kind-agnostic because this runs before the kind is known.
	if blocked := instance.WebTabServeBlocked(); blocked != nil {
		return webTabTarget{}, fmt.Errorf("cannot open the tab of session %q: %w", sessionID, blocked)
	}
	// A paused hook row must wake BEFORE the tab lookup: a row reloaded after
	// a restart stages its tabs in pendingMetadataTabs, leaving Tabs empty
	// until the resume binds a transport and materializes them — resolving
	// first would answer "no such tab" for a tab that exists once the session
	// is awake, and the lookup is itself what a serving op must survive
	// (#5571 W11). The wake gates inside relayTransport/remoteEditorTarget
	// only see rows that get this far.
	if instance.IsHookRemote() {
		// The wake is synchronous — the tab lookup below depends on it —
		// but it must still be visible to drainDaemon: a shutdown racing
		// the resume could take its terminal checkpoint while this handler
		// rebuilds a tunnel and persists the row, and the provider script
		// outlives the daemon itself. Register just the wake portion as a
		// background mutation — the proxy connection that follows is
		// long-lived and must not hold the drain open (#5571 W11).
		if _, ok := m.beginBackgroundMutation(); !ok {
			return webTabTarget{}, fmt.Errorf("session %q is paused and the daemon is shutting down; cannot resume it", sessionID)
		}
		err := m.ensureRemoteAwake(repoID, instance)
		m.backgroundMutationWG.Done()
		if err != nil {
			return webTabTarget{}, err
		}
	}
	// Resolved under ONE lock: id→ordinal then ordinal→tab takes the instance lock
	// twice, and a tab closing between the two shifts a LOWER ordinal away, leaving
	// the captured index in range but pointing at a different tab — which would
	// serve that tab's dev server under this id, the very misroute id-keying (#1810)
	// exists to prevent. A bounds check cannot see it; single-lock resolution can.
	kind, tabURL, ok := instance.TabTargetByID(tabID)
	if !ok {
		return webTabTarget{}, fmt.Errorf("session %q has no tab with id %q (it may have been closed)", sessionID, tabID)
	}
	switch kind {
	case session.TabKindWeb:
		if strings.TrimSpace(tabURL) == "" {
			return webTabTarget{Kind: kind}, fmt.Errorf("web tab %q of session %q has no target URL", tabID, sessionID)
		}
		// An off-box session's loopback is the WORKSPACE's, not the daemon host's:
		// dial it through the agent-server relay (W5.1). It never falls back to the
		// daemon's own TCP stack — a relay that cannot be had is an error, because
		// serving the daemon's 127.0.0.1:N under this session's tab would surface an
		// unrelated daemon-local service (#3062).
		if instance.Capabilities().Workspace == session.WorkspaceRemote && session.IsLoopbackWebTarget(tabURL) {
			tr, terr := m.relayTransport(instance, repoID, title)
			if terr != nil {
				return webTabTarget{Kind: kind}, terr
			}
			return webTabTarget{URL: tabURL, Transport: tr, Kind: kind}, nil
		}
		return webTabTarget{URL: tabURL, Kind: kind}, nil
	case session.TabKindVSCode:
		// An off-box workspace's editor runs on its HOST and is relayed (W5.4);
		// the daemon's own supervisor is rooted at a daemon-host directory the
		// workspace does not have, and must never be pointed at one.
		if instance.Capabilities().Workspace == session.WorkspaceRemote {
			return m.remoteEditorTarget(instance, repoID, title)
		}
		endpoint, err := m.ensureVSCodeServer(instance, repoID, title)
		if err != nil {
			return webTabTarget{Kind: kind}, err
		}
		return webTabTarget{
			URL:        vscodeUpstreamURL,
			SocketPath: endpoint.SocketPath,
			Transport:  endpoint.Transport,
			Kind:       kind,
		}, nil
	default:
		return webTabTarget{Kind: kind}, fmt.Errorf("tab %q of session %q is not a web or vscode tab", tabID, sessionID)
	}
}

// ensureVSCodeServer returns the unix-socket endpoint of the editor serving
// instance's worktree, starting it if needed. Keyed by daemonInstanceKey — the
// same key kill/archive stop it under — so every vscode tab and every pane in a
// session shares ONE editor.
func (m *Manager) ensureVSCodeServer(instance *session.Instance, repoID, title string) (vscodeEndpoint, error) {
	if m.vscode == nil {
		return vscodeEndpoint{}, fmt.Errorf("daemon has no VS Code supervisor")
	}
	key := daemonInstanceKey(repoID, title)
	if err := m.requireCurrentVSCodeInstance(instance, key, title); err != nil {
		return vscodeEndpoint{}, err
	}
	// Never START an editor for a session that is archived or being torn down.
	// This route is NOT serialized with KillSession/ArchiveSession — it must not
	// be, since spawning blocks for seconds and would stall them — so without this
	// gate a stale iframe refresh (or simply selecting an archived row that still
	// has a vscode tab) could spawn an editor AFTER teardown already stopped one,
	// leaving a daemon-owned code-server rooted at a worktree that is being moved
	// or removed. TabSpawnBlocked is the same predicate CreateTab uses to refuse a
	// tab on an archived/mid-archive/mid-kill session: "may this session gain a
	// process right now" is exactly the question being asked here.
	//
	// It closes the archive window completely (BeginArchive raises the fence before
	// teardown) and most of the kill window; the post-spawn check below and each
	// destructive verb's confirmed final stop catch anything that still races in,
	// so the invariant holds on timing rather than on luck.
	if err := instance.TabSpawnBlocked(); err != nil {
		return vscodeEndpoint{}, err
	}
	if instance.UserKilled() {
		return vscodeEndpoint{}, fmt.Errorf("session %q has been killed", title)
	}
	worktree := instance.GetWorktreePath()
	if strings.TrimSpace(worktree) == "" {
		return vscodeEndpoint{}, fmt.Errorf("session %q has no worktree to open in VS Code", title)
	}
	endpoint, err := m.vscode.ensureServerForInstanceInScope(
		key, instance.ID, worktree, vscodeAccountScopeForInstance(instance))
	// The post-spawn recheck below must run on errVSCodeStarting too, NOT just on
	// success. ensureServer REGISTERS the server in v.servers before returning that
	// sentinel, so a cold spawn that merely outran the start grace has left a LIVE,
	// daemon-owned code-server behind — the "error" reports a slow start, not a
	// failed one. Bare-returning here (as this did) skipped the recheck for exactly
	// the spawns that take longest, which is precisely when a concurrent
	// close/archive/kill is most likely to have won the race. The notice page's
	// auto-refresh cannot heal it either: the retry re-enters WebTabTarget, the tab
	// id no longer resolves, and it 404s without ever touching the supervisor — so
	// the editor would live until daemon shutdown.
	//
	// Every OTHER error means no server was registered, so there is nothing to
	// reclaim and the recheck would be pointless work.
	if err != nil && !errors.Is(err, errVSCodeStarting) {
		return vscodeEndpoint{}, err
	}
	if unwanted := m.stopVSCodeIfUnwanted(instance, key, title); unwanted != nil {
		return vscodeEndpoint{}, unwanted
	}
	if err != nil {
		// Still starting, and still wanted: let the caller render the retry notice.
		return vscodeEndpoint{}, err
	}
	return endpoint, nil
}

// stopVSCodeIfUnwanted re-checks, AFTER a spawn, that the editor still has a
// reason to exist — stopping it and returning why if not, or nil if it should be
// served. It is the closing half of the spawn window: this route deliberately
// does NOT take the op-lock (a spawn blocks for seconds and would stall
// KillSession/ArchiveSession/CloseTab behind it), so every condition
// ensureVSCodeServer checked BEFORE the spawn can change during it. Checking only
// before would leave the window wide open for exactly the seconds a spawn takes.
//
// All three questions must be re-asked, because they fail independently:
//
//   - TabSpawnBlocked: archive raises its fence (BeginArchive) and then MOVES the
//     worktree. An editor started against the old path now serves bytes that are
//     gone. ArchiveTeardownWithClaim keeps the vscode tab (it is metadata-only, #1817), so
//     the tab check alone says "still wanted" and cannot catch this. That was
//     masked while archive still (wrongly) stripped the tab — the tab check
//     returned false and stopped the editor BY ACCIDENT — so fixing the archive
//     drop is what makes this check load-bearing rather than theoretical.
//   - UserKilled: kill does not filter tabs off the stale instance pointer this
//     request holds, so the tab check passes and the editor would survive against
//     a REMOVED worktree.
//   - instanceHasVSCodeTab: CloseTab stops the editor under that same op-lock, so
//     the tab this request resolved can be closed — and its stopFor already run —
//     mid-spawn. The editor would then belong to no tab: nothing renders it, and
//     no close/archive/kill path for a tab that no longer exists will ever stop
//     it.
//
// The destructive paths' confirmed stop before record deletion is the belt to
// this brace; this keeps the "inert session ⇒ no editor" invariant from resting
// on which goroutine reaches v.mu first.
func (m *Manager) stopVSCodeIfUnwanted(instance *session.Instance, key, title string) error {
	err := func() error {
		if err := m.requireCurrentVSCodeInstance(instance, key, title); err != nil {
			return err
		}
		if err := instance.TabSpawnBlocked(); err != nil {
			return err
		}
		if instance.UserKilled() {
			return fmt.Errorf("session %q has been killed", title)
		}
		if !instanceHasVSCodeTab(instance) {
			return fmt.Errorf("the VS Code tab of session %q was closed", title)
		}
		return nil
	}()
	if err != nil {
		if stopErr := m.stopVSCodeForInstance(key, instance.ID); stopErr != nil {
			return errors.Join(err, fmt.Errorf("stopping the unwanted VS Code editor: %w", stopErr))
		}
	}
	return err
}

// requireCurrentVSCodeInstance makes the manager's stable session resolution a
// spawn fence. A stale pointer can retain live-looking tabs after a dead-root
// reap or same-title recreation; pointer equality here proves it is still the
// exact stable instance tracked under this key.
func (m *Manager) requireCurrentVSCodeInstance(instance *session.Instance, key, title string) error {
	m.mu.Lock()
	current := m.instances[key]
	m.mu.Unlock()
	if current != instance {
		return fmt.Errorf("session %q changed identity before its VS Code editor could be served", title)
	}
	return nil
}

func (m *Manager) stopVSCodeForInstance(key, instanceID string) error {
	// Kill, archive and account swap all pass through here under the session's
	// daemonInstanceKey; drop the session's cached relay transport with the
	// editor so removed sessions do not accumulate them. It is rebuilt on demand.
	m.evictRelayTransport(key)
	// And withdraw the session's editor-origin key (W5.2): the editor is going away
	// (archive, kill, swap), so no cookie issued for it may outlive it.
	m.editorPorts.invalidate(instanceID)
	err := m.vscode.stopForInstance(key, instanceID)
	if err != nil {
		m.warn().Printf("vscode: could not determine or complete teardown for session id %q: %v", instanceID, err)
	}
	return err
}

// cleanWebTabTokenBootstrap persists the daemon credential presented on the
// app-origin web-tab navigation and, when the private query transport is present,
// redirects to the same request URI without it. It reports whether it wrote that
// redirect.
//
// The caller is behind withAuth, so a query value reaching this point has already
// been compared with the daemon's token. Existing cookie-authorized requests do
// not reissue the cookie: only a credential PRESENTED in the header or query does.
func cleanWebTabTokenBootstrap(w http.ResponseWriter, r *http.Request) bool {
	return cleanBootstrapToken(w, r, webtabTokenQueryParam, webtabTokenCookie, webtabPathPrefix)
}

// afCredentialQueryParams is the full set of private query params any af auth gate
// will accept as a bearer: the daemon's (af_webtab_token) and the preview origin's
// (af_preview_token). The clean-before-render sanitizer must scrub EVERY one of
// them from the URL it redirects to, not just the one the current flow authorized
// on — see cleanBootstrapToken. This is the webtab_url.go rule ("the STRIPPED set
// must cover everything the AUTH GATE would ACCEPT") applied to the redirect URL,
// which is the surface #2400 is actually about.
// previewTokenCookie and previewTokenQueryParam are the RETIRED preview-credential
// transports (#1856 step 3a). Nothing mints or accepts either any more, but both
// names are still scrubbed from anything travelling toward a previewed dev server:
// an upgraded browser can still hold one, and the rule is "strip everything any af
// gate has ever accepted".
const previewTokenCookie = "af_preview_token"     //nolint:gosec // cookie name, not a credential
const previewTokenQueryParam = "af_preview_token" //nolint:gosec // query-param name, not a credential

var afCredentialQueryParams = []string{webtabTokenQueryParam, previewTokenQueryParam}

// cleanBootstrapToken is the #2400 clean-before-render primitive, shared by the
// app-origin web-tab flow and the preview-origin flow (#1856). It moves the
// credential presented on the Authorization header or this flow's private query
// param into an HttpOnly cookie scoped to cookiePath, then redirects to the same
// request URI with EVERY af credential param removed, so no app JS ever sees any
// af bearer in its own window.location.
//
// It SETS only cookieName (this flow's own credential), but STRIPS the whole
// afCredentialQueryParams set. That asymmetry is the #2400 fix generalized to two
// credentials: on the preview origin a navigation can legitimately carry both
// (?af_preview_token authorizes it, ?af_webtab_token rides along because the two
// origins share a cookie jar and query surface), and leaving the OTHER param in
// the redirect URL would strand the daemon bearer — the higher-value credential —
// in the document the preview page renders under. Both callers pass DIFFERENT
// queryParam/cookieName so the two credentials are never written to, or read from,
// each other's cookie; keeping this one function is deliberate — two hand-copied
// clean-before-render blocks are exactly the drift #2400's own class warns about.
func cleanBootstrapToken(w http.ResponseWriter, r *http.Request, queryParam, cookieName, cookiePath string) bool {
	presented := agentproto.BearerToken(r.Header.Get(agentproto.AuthHeader))
	if presented == "" {
		presented = r.URL.Query().Get(queryParam)
	}
	if presented != "" {
		setBootstrapTokenCookie(w, r, cookieName, presented, cookiePath)
	}

	cleanRawQuery := r.URL.RawQuery
	for _, p := range afCredentialQueryParams {
		cleanRawQuery = stripRawQueryParam(cleanRawQuery, p)
	}
	if cleanRawQuery == r.URL.RawQuery {
		return false
	}

	cleanURL := *r.URL
	cleanURL.RawQuery = cleanRawQuery
	cleanURL.ForceQuery = false
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, cleanURL.RequestURI(), http.StatusTemporaryRedirect)
	return true
}

// setBootstrapTokenCookie stores an already-authenticated credential in the
// HttpOnly, SameSite=Strict cookie name, scoped to path. GET /v1/tab-open uses it
// too, to hand the mirror its cookie without putting the token in another URL.
func setBootstrapTokenCookie(w http.ResponseWriter, r *http.Request, name, value, path string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     path,
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteStrictMode,
	})
}

// forwardAppCookies forwards the dev app's cookies upstream while stripping every
// af credential cookie, so a cookie-backed dev server sees its session/CSRF
// cookies but never a daemon or preview bearer.
//
// It strips BOTH af_webtab_token AND af_preview_token, and that second name is
// load-bearing, not defensive tidiness. Cookies are scoped by (host, path), NOT
// by port (RFC 6265 §8.5), so the app origin (127.0.0.1:8443) and the preview
// origin (:8444) share ONE cookie jar: once the preview flow mints af_preview_token
// (scoped to the same /v1/webtab/ path), the browser sends it here too, and
// forwarding it upstream would hand a single GLOBAL preview credential to the
// arbitrary repo/agent-controlled dev server — cross-session preview access, the
// exact escalation the separate origin exists to prevent. The rule is the same one
// webtab_url.go states for the strip set: it must cover everything ANY af gate
// would accept (webTabAwareToken reads af_webtab_token; previewPresentedToken reads
// af_preview_token), so both names are stripped here.
func forwardAppCookies(r *http.Request) {
	cookies := r.Cookies()
	r.Header.Del("Cookie")
	var b strings.Builder
	for _, c := range cookies {
		if isAfCredentialCookie(c.Name) {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("; ")
		}
		b.WriteString(c.Name)
		b.WriteString("=")
		b.WriteString(c.Value)
	}
	if b.Len() > 0 {
		r.Header.Set("Cookie", b.String())
	}
}

// isAfCredentialCookie reports whether name is one of af's own cookies: the
// mirror's token, the preview origin's, or a pool port's key or epoch. They are
// kept from the upstream on the way in (forwardAppCookies) and refused from it on
// the way out (rewriteSetCookiePaths).
func isAfCredentialCookie(name string) bool {
	return name == webtabTokenCookie || name == previewTokenCookie || strings.HasPrefix(name, editorPortCookiePrefix)
}

// rewriteSetCookiePaths re-scopes the dev app's Set-Cookie headers under the
// tab's proxy path prefix so a cookie the app set for "/" (or "/api", …) lands on
// the proxied path the browser actually uses, coexisting with the daemon's
// /v1/webtab/ token cookie. Domain is dropped so the cookie defaults to the proxy
// (daemon) host rather than the dev server's own host. Unparseable Set-Cookie
// lines are passed through untouched.
// repartitionPreviewCookie makes an upstream app cookie usable inside a per-tab
// preview frame, which is a CROSS-SITE context.
//
// This is the dev app's cookies, not af's, and it is a regression the origin split
// causes rather than one it inherits. On the mirrored route the frame is same-origin
// with the SPA, so an ordinary session cookie — no SameSite attribute, therefore Lax
// by default — is sent and login flows work. On a per-tab origin the frame's site
// differs from the top-level's ("localhost" is an effective TLD), so its
// site-for-cookies is null and EVERY Lax or Strict cookie is withheld, including
// same-origin ones. A cookie-backed app (Django, Rails, Laravel, anything with
// sessions) would look permanently logged out the moment an operator enabled
// preview_listen_addr.
//
// SameSite=None is therefore not a relaxation here: in this context Lax and Strict
// mean "never sent at all", so the cookie is inert either way and rewriting it is the
// only spelling under which it functions. Secure rides along because None requires
// it, and *.localhost is a potentially-trustworthy origin so the browser accepts it
// over plain HTTP. Partitioned (CHIPS) keeps the cookie in a jar keyed to this
// top-level site, so the rewrite does not quietly create an ambient third-party
// cookie and it survives third-party-cookie blocking.
//
// Applied ONLY on a preview origin: the mirror keeps the app's own semantics
// untouched, so nothing changes for the deployment that has them working today.
func repartitionPreviewCookie(c *http.Cookie) {
	c.SameSite = http.SameSiteNoneMode
	c.Secure = true
	c.Partitioned = true
}

// A cookie named like one of af's own (isAfCredentialCookie) is dropped, whatever
// the route. Cookies are scoped by host, not port (RFC 6265 §8.5), so on a pool
// port a previewed dev server could otherwise overwrite another tab's key or
// epoch cookie, which a page's own script cannot do to an HttpOnly cookie but a
// response header can (#8816).
//
// repartition applies repartitionPreviewCookie, for a *.localhost preview origin
// only. A pool port's frame is same-site with the web UI (one host), so the app's
// own SameSite works there unchanged, and forcing Secure would make a browser on
// a plain-HTTP pool port drop every app cookie.
func rewriteSetCookiePaths(h http.Header, prefix string, repartition bool) {
	values := h.Values("Set-Cookie")
	if len(values) == 0 {
		return
	}
	rewritten := make([]string, 0, len(values))
	for _, line := range values {
		c, err := http.ParseSetCookie(line)
		if err != nil {
			// Browsers accept some lines Go's parser refuses, so an unparseable one
			// is relayed as before, unless its name is one of af's own.
			name, _, _ := strings.Cut(line, "=")
			if !isAfCredentialCookie(strings.TrimSpace(name)) {
				rewritten = append(rewritten, line)
			}
			continue
		}
		if isAfCredentialCookie(c.Name) {
			continue
		}
		orig := c.Path
		// Collapse leading slashes rather than mirroring them, which is the one
		// place the cookie re-scope deliberately parts company with the path mirror
		// (#2777). A cookie Path is matched by the browser against the request path
		// it will actually send, and this daemon's router cleans repeated slashes
		// out of a request path before any handler sees it (net/http ServeMux
		// redirects "/p//api" to "/p/api"), so a cookie scoped to a doubled-slash
		// path would match no request the browser ever makes and the app would
		// silently lose it. Empty means "/" per RFC 6265 §5.2.4.
		orig = "/" + strings.TrimLeft(orig, "/")
		c.Path = joinURLPath(prefix, orig)
		c.Domain = "" // default to the proxy host
		if repartition {
			repartitionPreviewCookie(c)
		}
		if s := c.String(); s != "" {
			rewritten = append(rewritten, s)
		}
	}
	h.Del("Set-Cookie")
	for _, v := range rewritten {
		h.Add("Set-Cookie", v)
	}
}

// rewriteRedirectLocation sends an upstream redirect back through this tab's
// proxy prefix, so the browser follows it to the proxied app rather than to the
// daemon's own origin (#1843). A dev app that 302s to "/login" would otherwise
// navigate the iframe to the daemon's /login — a 404 — breaking every login and
// post-action redirect flow, which is the primary reason the proxy exists.
//
// Only 3xx Location is rewritten. On a redirect the header is NAVIGATIONAL: the
// browser follows it, so it must name a browser-reachable path. On a 2xx (201
// Created, say) it instead IDENTIFIES a resource — the app's own JS may compare it
// against a canonical id it already holds, and prefixing it would corrupt that
// comparison for no navigational gain.
func rewriteRedirectLocation(resp *http.Response, prefix string, target *url.URL) {
	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return
	}
	loc := resp.Header.Get("Location")
	if loc == "" { // 304, or a 3xx that carries none
		return
	}
	if dest, ok := rewriteUpstreamRef(loc, prefix, target); ok {
		resp.Header.Set("Location", dest)
	}
}

// rewriteRefreshURL rewrites the url= of a Refresh header ("5; url=/login"), which
// some dev apps and frameworks use as a delayed redirect. It escapes the prefix
// exactly the way a Location does, and it is the same rewrite, so it is fixed
// alongside. Refresh is not status-gated: it is a meta-refresh equivalent and
// normally rides a 200.
//
// A Refresh without a url= re-fetches the current URL, which is already correct
// under the prefix, so it is left alone.
func rewriteRefreshURL(h http.Header, prefix string, target *url.URL) {
	v := h.Get("Refresh")
	if v == "" {
		return
	}
	delay, rest, ok := strings.Cut(v, ";")
	if !ok {
		return
	}
	const urlKey = "url="
	trimmed := strings.TrimSpace(rest)
	if len(trimmed) < len(urlKey) || !strings.EqualFold(trimmed[:len(urlKey)], urlKey) {
		return
	}
	raw := strings.TrimSpace(trimmed[len(urlKey):])
	// The value may be quoted; keep whichever quoting the app chose.
	quote := ""
	if len(raw) >= 2 && (raw[0] == '"' || raw[0] == '\'') && raw[len(raw)-1] == raw[0] {
		quote = string(raw[0])
		raw = raw[1 : len(raw)-1]
	}
	dest, ok := rewriteUpstreamRef(raw, prefix, target)
	if !ok {
		return
	}
	h.Set("Refresh", strings.TrimSpace(delay)+"; url="+quote+dest+quote)
}

// rewriteOriginHeader replaces the browser-facing origin in the request headers that
// carry one — Origin and Referer — with the upstream target's own.
//
// It exists because the per-tab preview origin's HOSTNAME is that tab's credential
// (#1856), and a header quoting it hands that credential to the untrusted dev server,
// which will write it into an ordinary request log. Host and X-Forwarded-Host are
// handled at the call site; these two are the rest of the class.
//
// Rewritten, not deleted: an app that checks Origin for CSRF should see the same
// value it would have seen served directly, and Referer's path/query are ordinary
// app data — only its origin part is secret, so only that part changes.
//
// ONLY the tab's OWN origin is rewritten, and that restriction is the whole safety of
// this function rather than a refinement of it. Rewriting every non-empty Origin
// LAUNDERS a hostile one: a form POST from http://evil.example (or an `Origin: null`
// from a sandboxed frame) to a known — or leaked — af<label>.localhost URL would be
// delivered to the dev server looking same-origin, defeating the one signal an
// upstream CSRF guard has. Since this rewrite exists precisely because labels can
// escape into logs, "the attacker knows the label" is the case it must survive, not
// the case it can assume away.
//
// A foreign or opaque Origin is therefore passed through UNTOUCHED, so the upstream
// sees it for what it is and can refuse. It carries no secret of ours: it is the
// attacker's own origin, not the tab's label.
func rewriteOriginHeader(h http.Header, target *url.URL, ownOrigin string) {
	targetOrigin := target.Scheme + "://" + target.Host
	// Only OUR origin is laundered into the target's; anything else stays as it is.
	if h.Get("Origin") == ownOrigin {
		h.Set("Origin", targetOrigin)
	}
	ref := h.Get("Referer")
	if ref == "" {
		return
	}
	parsed, err := url.Parse(ref)
	if err != nil {
		// Unparseable: it cannot be edited safely, and no correct app depends on a
		// malformed Referer. Dropping leaks nothing and asserts nothing.
		h.Del("Referer")
		return
	}
	if parsed.Scheme+"://"+parsed.Host != ownOrigin {
		return // a Referer from somewhere else is the sender's own, and the upstream's business
	}
	parsed.Scheme, parsed.Host, parsed.User = target.Scheme, target.Host, nil
	h.Set("Referer", parsed.String())
}

// corsGrantHeaders are the response headers by which a server hands a DIFFERENT
// origin permission to read it (or to time it). Every one is stripped from an
// upstream response on a per-tab preview origin: cross-tab isolation there is the
// browser's refusal to expose one tab origin's response to another, and each of
// these is a way for the previewed dev server to waive exactly that refusal.
//
// Timing-Allow-Origin is included deliberately. It grants no body, but it turns
// the Resource Timing API into a cross-origin side channel over a surface whose
// contents are another session's, and nothing legitimate on this route needs it.
var corsGrantHeaders = []string{
	"Access-Control-Allow-Origin",
	"Access-Control-Allow-Credentials",
	"Access-Control-Allow-Methods",
	"Access-Control-Allow-Headers",
	"Access-Control-Expose-Headers",
	"Access-Control-Max-Age",
	"Timing-Allow-Origin",
}

// stripCORSGrants removes every corsGrantHeaders entry. Del is canonical-key based,
// so a lowercase or oddly-cased spelling from the upstream is caught too.
func stripCORSGrants(h http.Header) {
	for _, name := range corsGrantHeaders {
		h.Del(name)
	}
}

// stripFrameAncestors removes the frame-ancestors directive from any
// Content-Security-Policy response headers, leaving the rest of each policy
// intact, so a dev server's CSP can't block its own same-origin preview from
// being framed. Other directives (script-src, etc.) are preserved verbatim.
func stripFrameAncestors(h http.Header) {
	values := h.Values("Content-Security-Policy")
	if len(values) == 0 {
		return
	}
	rewritten := make([]string, 0, len(values))
	for _, policy := range values {
		directives := strings.Split(policy, ";")
		kept := directives[:0]
		for _, d := range directives {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(d)), "frame-ancestors") {
				continue
			}
			kept = append(kept, d)
		}
		rewritten = append(rewritten, strings.Join(kept, ";"))
	}
	h.Del("Content-Security-Policy")
	for _, p := range rewritten {
		if strings.TrimSpace(p) != "" {
			h.Add("Content-Security-Policy", p)
		}
	}
}

// requestIsHTTPS reports whether the request reached the daemon over TLS, so the
// web-tab token cookie can carry Secure exactly when the browser will accept it.
//
// The daemon's own listener serves PLAIN HTTP by design (tcpserver.go — the
// HTTP-only migration removed TLS), and a browser SILENTLY DROPS a Secure cookie
// delivered over http:// to a non-localhost origin. Flagging it unconditionally
// therefore killed the cookie in the one deployment it exists for — a network
// (Tailscale/SSH) peer with require_token=true — so every iframe sub-resource
// 401'd and the preview rendered unstyled (#1808). Loopback hid the bug: Chrome
// treats http://127.0.0.1 as a secure context AND loopback peers are token-exempt.
//
// r.TLS covers a future direct-TLS listener; X-Forwarded-Proto covers the
// RECOMMENDED deployment, where a front proxy terminates TLS and speaks plain HTTP
// to the daemon — there the cookie both can and should be Secure. The header is
// only trusted to ADD the flag: a peer that forges it merely asks for a stricter
// cookie its own plain-HTTP browser will then refuse to store, which fails closed
// (a broken preview) rather than open. It can never remove protection or
// authenticate anything — the token itself is still verified by the auth gate.
func requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	// A proxy chain may append (X-Forwarded-Proto: https, http); the FIRST entry is
	// the scheme the original client actually used.
	proto, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}
