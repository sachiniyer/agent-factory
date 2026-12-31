package daemon

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// Per-tab origins for WEB tabs on the shared port pool (#8816).
//
// The mirror (/v1/webtab/) runs a previewed page with an opaque origin, which is
// what keeps it away from the web UI's token, but it also means the page's own
// server is cross-origin to it: its fetch() calls fail, and localStorage throws.
// The preview listener's *.localhost origins fix that only for a browser on the
// daemon's machine. The editor's port pool (editor_port_origin.go) already gives a
// REMOTE viewer a real origin per session; this file hands the same pool's ports
// to web tabs too, one port per tab, so a site works unchanged from another device
// behind tailscale serve.
//
// A web tab's port is held by an OWNER key distinct from any session id
// ("tab:<session>/<tab>"), so the persisted allocation, the per-owner key, the
// single-use bootstrap and the epoch clear are the editor's, unchanged. What this
// file adds is what differs for a web tab:
//
//   - which tabs qualify: a LOOPBACK web tab of a LOCAL session. An external
//     (non-loopback) tab is never proxied at all, and an off-box session's
//     loopback is its workspace's, reached through a relay; both stay as they are.
//   - the request gate every pool port now runs (poolPortCrossOriginRefusal).
//     Ports share one hostname, and browsers treat two ports of one host as the
//     SAME SITE, so a previewed page on one port could otherwise send the editor
//     on another port requests that carry its SameSite=Strict cookie. Untrusted
//     web content now lives beside editors, so a pool port answers only its own
//     origin's requests and a GET navigation into it (the web UI framing it).
const webTabPortOwnerPrefix = "tab:"

// errTabPortsFull marks the refusal a full pool gives. It carries the
// port_pool_full code on the wire (writeHTTPError reads APIErrorCode), so the web
// UI can say the pool is full rather than show a generic failure.
var errTabPortsFull error = poolFullError{}

// errTabPortsWebServed is the same refusal for an editor whose only possible
// ports have all served a web tab, which an editor never reuses. Same error code;
// its envelope data says {"reason": "web_served"}, because archiving sessions
// does not help there, only widening the pool does, and the web UI says so.
var errTabPortsWebServed error = poolFullError{webServed: true}

type poolFullError struct{ webServed bool }

func (poolFullError) Error() string        { return "the tab origin port pool is full" }
func (poolFullError) APIErrorCode() string { return apiproto.ErrorCodePortPoolFull }

// Is makes every poolFullError match errTabPortsFull, whatever its reason.
func (poolFullError) Is(target error) bool {
	_, ok := target.(poolFullError)
	return ok
}

// EnvelopeData is the refusal's machine-readable reason (writeHTTPError).
func (e poolFullError) EnvelopeData() any {
	if e.webServed {
		return map[string]string{"reason": poolFullReasonWebServed}
	}
	return map[string]string{"reason": poolFullReasonLive}
}

// The two reasons a pool is full.
const (
	poolFullReasonLive      = "live_tabs"
	poolFullReasonWebServed = "web_served"
)

// webTabPortOwner is the allocation owner for one web tab. Session ids and tab
// ids never contain "/", so the key splits back unambiguously.
func webTabPortOwner(sessionID, tabID string) string {
	return webTabPortOwnerPrefix + sessionID + "/" + tabID
}

// parseWebTabPortOwner is webTabPortOwner's inverse. ok is false for an editor
// owner (a bare session id).
func parseWebTabPortOwner(owner string) (sessionID, tabID string, ok bool) {
	rest, found := strings.CutPrefix(owner, webTabPortOwnerPrefix)
	if !found {
		return "", "", false
	}
	sessionID, tabID, found = strings.Cut(rest, "/")
	if !found || sessionID == "" || tabID == "" {
		return "", "", false
	}
	return sessionID, tabID, true
}

// localWebTabPortRefusal reports why sessionID's tabID cannot have a pool port,
// or nil when it can: a live, unarchived LOCAL session whose tab is a web tab
// with a loopback target.
func (m *Manager) localWebTabPortRefusal(sessionID, tabID string) error {
	inst := m.trackedStreamSession(sessionID)
	if inst == nil || inst.GetLiveness() == session.LiveArchived {
		return errors.New("no live session with that id")
	}
	if blocked := inst.WebTabServeBlocked(); blocked != nil {
		return blocked
	}
	if inst.Capabilities().Workspace == session.WorkspaceRemote {
		return errors.New("a per-tab origin is for a local session's web tab; an off-box session's tab stays on the shared address")
	}
	kind, target, ok := inst.TabTargetByID(tabID)
	if !ok || kind != session.TabKindWeb {
		return errors.New("the session has no web tab with that id")
	}
	if !session.IsLoopbackWebTarget(target) {
		return errors.New("the web tab's target is not on this machine's loopback, so it is not proxied")
	}
	return nil
}

// How early tabPortFor may take back an owner's port. A live tab's port is never
// taken, whatever its kind, so neither previews nor editors can starve the
// other; whoever asks last falls back to the mirror.
const (
	// rankLive: never. A live owner, or a session whose row is on disk but could
	// not be loaded this pass (deferred on its config, failed to load): its tab
	// is still open in the browser and gets its port back when it loads.
	rankLive = 0
	// rankClosed: a closed tab, or a session with no row left (killed).
	rankClosed = 1
	// rankArchived: an archived session, which can come back and expect its
	// page's storage, so it goes after a closed tab (#8972).
	rankArchived = 2
	// rankUnknown: a session af does not track and cannot yet prove has no row
	// (before the first load, or while a project's instances.json cannot be
	// read). Taken back only when the pool is full, as before #8972.
	rankUnknown = 3
)

// reclaimRank is owner's rank; untracked answers for a session id that is not
// in the manager's instances (untrackedRank).
func (m *Manager) reclaimRank(owner string, untracked func(sid string) int) int {
	sid, tabID, isWeb := parseWebTabPortOwner(owner)
	if !isWeb {
		sid = owner
	}
	inst := m.trackedStreamSession(sid)
	if inst == nil {
		return untracked(sid)
	}
	if isWeb {
		if kind, _, found := inst.TabTargetByID(tabID); !found || kind != session.TabKindWeb {
			return rankClosed
		}
	}
	if inst.GetLiveness() == session.LiveArchived {
		return rankArchived
	}
	return rankLive
}

// untrackedRank reads, once per allocation, what the manager knows about rows
// it does not hold: those refresh read but could not materialize (treeUnloaded),
// whether the first load has finished, and whether any project's rows could not
// be read at all (skippedRepos). Ready is read first, so a finished load's sets
// are the ones seen.
func (m *Manager) untrackedRank() func(sid string) int {
	ready := m.Ready()
	m.mu.Lock()
	unloaded := m.treeUnloaded // never written after publication
	skipped := len(m.skippedRepos) > 0
	m.mu.Unlock()
	return func(sid string) int {
		if _, known := unloaded[sid]; known {
			return rankLive
		}
		if !ready || skipped {
			return rankUnknown
		}
		return rankClosed
	}
}

// webTabVictimLocked picks the owner whose port a web tab takes back (#8972):
// one of the current pool, of a rank from rankClosed to maxRank, not self, whose
// port has (served) or has not served a web tab. Lowest rank first, then the
// longest idle (lastUsed), then pool order. "" when there is none.
func (e *editorPortOrigins) webTabVictimLocked(rank map[string]int, inPool map[int]bool, self string, served bool, maxRank int) string {
	victim := ""
	for id, p := range e.alloc {
		if r := rank[id]; r == rankLive || r > maxRank || id == self || !inPool[p] || e.webServed[p] != served {
			continue
		}
		if victim == "" || e.reclaimsBefore(rank, id, victim) {
			victim = id
		}
	}
	return victim
}

func (e *editorPortOrigins) reclaimsBefore(rank map[string]int, a, b string) bool {
	if rank[a] != rank[b] {
		return rank[a] < rank[b]
	}
	pa, pb := e.alloc[a], e.alloc[b]
	if e.lastUsed[pa] != e.lastUsed[pb] {
		return e.lastUsed[pa] < e.lastUsed[pb]
	}
	return pa < pb
}

// takeBackLocked withdraws owner's port, to be given out again, and returns it.
func (e *editorPortOrigins) takeBackLocked(owner string) int {
	p := e.alloc[owner]
	delete(e.alloc, owner)
	e.freed[p] = e.now().Unix()
	e.dropServerLocked(p)
	return p
}

// touch records that port answered a request, for webTabVictimLocked. In memory
// only: after a restart every port counts as idle since then. A closed tab's page
// still polling its port keeps it recent, which is the port worth reusing last.
func (e *editorPortOrigins) touch(port int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.lastUsed[port] = e.now().UnixNano()
}

// poolPortCrossOriginRefusal is the gate every pool port runs before anything is
// served. It admits:
//
//   - a request the browser attests is same-origin, or one the user started
//     (Sec-Fetch-Site "same-origin" or "none");
//   - a GET navigation from another origin, which is how the web UI frames the
//     tab (and how the bootstrap and probe pages are reached);
//   - with no fetch metadata (an older browser, a Chromium WebSocket handshake, a
//     plain-HTTP tailnet origin), a request whose Origin names this port, or that
//     carries no Origin at all. A no-cors GET without metadata is the one shape
//     left, and Cross-Origin-Resource-Policy (set on every proxied answer) keeps
//     its response from being read or executed elsewhere.
//
// Everything else, including a fetch, a script or image load, a form POST or a
// WebSocket from another port of the same host, is refused before it reaches an
// editor or a dev server.
func poolPortCrossOriginRefusal(r *http.Request, allowedHosts []string) *crossSiteDenial {
	refuse := func(why string) *crossSiteDenial {
		return &crossSiteDenial{
			status: http.StatusForbidden,
			err:    fmt.Errorf("refused a request from another origin (%s): a tab's own address answers only its own page", why),
			logKey: "pool-port:" + why,
		}
	}
	origin := r.Header.Get("Origin")
	if requestsUpgrade(r) {
		if origin != "" && !originNamesRequest(origin, r, allowedHosts) {
			return refuse("websocket from " + echoHost(origin))
		}
		return nil
	}
	switch site := r.Header.Get("Sec-Fetch-Site"); site {
	case "same-origin", "none":
		return nil
	case "":
		if origin == "" || originNamesRequest(origin, r, allowedHosts) {
			return nil
		}
		return refuse("origin " + echoHost(origin))
	default:
		if r.Method == http.MethodGet && r.Header.Get("Sec-Fetch-Mode") == "navigate" {
			return nil
		}
		return refuse(site + " " + r.Header.Get("Sec-Fetch-Mode"))
	}
}

// serveWebTabPort serves an authorized request on a web tab's pool port: the tab's
// dev server at the origin's root, with the per-tab origin's rules (CORS grants
// stripped, no CSP sandbox, the tab's credentials kept from the upstream).
func (cs *controlServer) serveWebTabPort(w http.ResponseWriter, r *http.Request, owner string) {
	m := cs.manager
	sid, tabID, _ := parseWebTabPortOwner(owner)
	if err := m.localWebTabPortRefusal(sid, tabID); err != nil {
		m.editorPorts.invalidate(owner)
		writeWebTabGone(w)
		return
	}
	if isServiceWorkerScript(r) {
		writeHTTPError(w, r, http.StatusForbidden, errServiceWorkerRefused)
		return
	}
	if stripAfCredentialQuery(w, r) {
		return
	}
	escaped := strings.TrimPrefix(r.URL.EscapedPath(), "/")
	rest, err := url.PathUnescape(escaped)
	if err != nil {
		writeHTTPError(w, r, http.StatusBadRequest, errors.New("invalid web tab path"))
		return
	}
	editorPortServe(cs, w, r, webTabRoute{
		sessionID:     sid,
		tabID:         tabID,
		prefix:        "",
		escapedRest:   escaped,
		rest:          rest,
		previewOrigin: true,
		poolPort:      true,
	})
}

// errServiceWorkerRefused is the answer to a web tab's service worker script.
var errServiceWorkerRefused = errors.New("service workers are not available in a web tab: a worker would outlive the tab and intercept the next tab given this port")

// isServiceWorkerScript reports whether r fetches a service worker's script,
// for registration or an update check. Every browser marks that request with
// Service-Worker: script, and Fetch Metadata adds Sec-Fetch-Dest: serviceworker.
//
// A web tab's pool port refuses it, so a previewed page can never register a
// worker (#8816). A worker is not removed with the tab: it stays in the
// browser at scope /, and when the port goes to another tab, the next bootstrap
// navigation reaches the worker before it reaches the daemon. A hostile page's
// worker could redeem that single-use token itself and drive the next owner's
// origin, which may be an editor, and even an ordinary PWA would show the old
// site in the new tab and keep the clear page from running. An editor's port
// keeps its workers, which VS Code's webviews need.
func isServiceWorkerScript(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Service-Worker"), "script") ||
		strings.EqualFold(r.Header.Get("Sec-Fetch-Dest"), "serviceworker")
}

// tabOriginHandler answers POST /v1/tab-origin?session=<sid>&tab=<tab id> on the
// control listener, behind the operator token like every control route: a pool
// port for one local web tab, and a single-use bootstrap URL on it. POST so a
// cross-origin no-cors GET cannot drive an allocation.
//
// 404 when the pool is off (network.tab_origin_ports "off"), or is the default
// pool and the web UI is not at a loopback address (#8944), 409 with the
// port_pool_full code when every port belongs to a live tab, 409 otherwise when the tab
// does not qualify (archived, off-box, external target).
func (cs *controlServer) tabOriginHandler(w http.ResponseWriter, r *http.Request) {
	m := cs.manager
	if m == nil {
		writeHTTPError(w, r, http.StatusServiceUnavailable, errors.New("daemon has no session manager"))
		return
	}
	sid, tabID := r.URL.Query().Get("session"), r.URL.Query().Get("tab")
	if sid == "" || tabID == "" || strings.Contains(sid, "/") || strings.Contains(tabID, "/") {
		writeHTTPError(w, r, http.StatusBadRequest, errors.New("/v1/tab-origin requires non-empty session and tab query params"))
		return
	}
	if err := m.localWebTabPortRefusal(sid, tabID); err != nil {
		writeHTTPError(w, r, http.StatusConflict, err)
		return
	}
	if mintFromIPv6Literal(r) {
		writeHTTPError(w, r, http.StatusConflict, errMintFromIPv6)
		return
	}
	resp, status, err := cs.mintWebTabPort(r, sid, tabID)
	if err != nil {
		writeHTTPError(w, r, status, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	// The same shape as /v1/editor-origin's answer, so the web UI follows one
	// path for both kinds of tab.
	writeHTTPSuccess(w, r, resp)
}

// mintWebTabPort gets or reuses the pool port of sessionID's web tab tabID, which
// the caller has checked qualifies (localWebTabPortRefusal), and mints a
// single-use bootstrap on it for the web UI r came from. POST /v1/tab-origin and
// GET /v1/tab-open share it, so a framed pane and Open land on the same port.
// On failure, status is the one POST /v1/tab-origin answers with: 404 when the
// pool is off (errEditorPortsOff), 409 when no port can be given.
func (cs *controlServer) mintWebTabPort(r *http.Request, sessionID, tabID string) (editorOriginResponse, int, error) {
	m := cs.manager
	owner := webTabPortOwner(sessionID, tabID)
	if !m.defaultPoolOffered(r) {
		return editorOriginResponse{}, http.StatusNotFound, errEditorPortsOff
	}
	port, err := m.tabPortFor(cs, owner)
	if err != nil {
		if errors.Is(err, errEditorPortsOff) {
			return editorOriginResponse{}, http.StatusNotFound, err
		}
		return editorOriginResponse{}, http.StatusConflict, err
	}
	m.editorPorts.allowFramer(owner, webUIOrigin(r))
	tok, err := m.editorPorts.mintBootstrap(owner)
	if err != nil {
		return editorOriginResponse{}, http.StatusInternalServerError, err
	}
	origin := poolPortOrigin(r, port)
	_, defaultPool, _ := m.tabOriginPool()
	return editorOriginResponse{
		Origin:       origin,
		BootstrapURL: origin + editorPortBootstrapPath + "?t=" + url.QueryEscape(tok),
		Port:         port,
		DefaultPool:  defaultPool,
	}, 0, nil
}

// poolPortOrigin is the origin a pool port is reached at from the browser that
// asked: the same host and scheme it reached the web UI on, with the pool port.
func poolPortOrigin(r *http.Request, port int) string {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	scheme := "http"
	if requestIsHTTPS(r) {
		scheme = "https"
	}
	return scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port))
}

// bootstrapNext is where a web tab's bootstrap sends the browser once the cookie
// is set: the tab target's own path and query (the web UI passes them as
// ?next=), so a tab whose target is /app/viewer.html opens there rather than at
// the dev server's root. Only a same-origin absolute path is honoured; anything
// that could leave the origin ("//host", "/\\host", a scheme, control
// characters) falls back to "/".
func bootstrapNext(raw string) string {
	if raw == "" || raw[0] != '/' || len(raw) > 2048 {
		return "/"
	}
	if len(raw) > 1 && (raw[1] == '/' || raw[1] == '\\') {
		return "/"
	}
	for _, c := range raw {
		if c < 0x20 || c == 0x7f || c == '\\' {
			return "/"
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
		return "/"
	}
	return raw
}

// maxFramersPerOwner bounds the web UI origins remembered per owner. One owner
// is often opened from two addresses (loopback and the tailnet name); a few more
// cover a second front door without letting the list grow.
const maxFramersPerOwner = 4

// framerOriginRe is what a remembered origin may contain once rebuilt from its
// parsed parts: it goes into a response header, so nothing else gets through.
var framerOriginRe = regexp.MustCompile(`^https?://[A-Za-z0-9.\-]+(:[0-9]{1,5})?$`)

// mintOriginRaw is the origin of the web UI page that made an authenticated mint
// request: its Origin header when it names one, otherwise the address the
// request reached (scheme by requestIsHTTPS, plus Host).
func mintOriginRaw(r *http.Request) string {
	raw := r.Header.Get("Origin")
	if raw == "" || raw == "null" {
		scheme := "http"
		if requestIsHTTPS(r) {
			scheme = "https"
		}
		raw = scheme + "://" + r.Host
	}
	return raw
}

// webUIOrigin is mintOriginRaw normalized for a frame-ancestors source, or "".
func webUIOrigin(r *http.Request) string {
	return cspOrigin(mintOriginRaw(r))
}

// mintFromIPv6Literal reports whether the web UI that is minting was reached at
// an IPv6 literal. A CSP source expression cannot name one, so the pool port's
// frame-ancestors could never admit that web UI and every pane would be blank;
// the mint is refused instead and the tab stays on the mirror (#8818).
func mintFromIPv6Literal(r *http.Request) bool {
	u, err := url.Parse(mintOriginRaw(r))
	return err == nil && strings.HasPrefix(u.Host, "[")
}

// errMintFromIPv6 is that refusal.
var errMintFromIPv6 = errors.New("a tab cannot get an address of its own when the af web UI is opened at an IPv6 literal, which a frame-ancestors policy cannot name; open the web UI at a host name or an IPv4 address")

// cspOrigin normalizes raw to a scheme://host[:port] a CSP source expression can
// carry, or "" when it cannot: not http(s), a path, query, fragment or userinfo,
// an IPv6 literal (CSP has no syntax for one), or any character outside the
// safe set. It goes into a response header, so nothing else gets through.
func cspOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	origin := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
	if !framerOriginRe.MatchString(origin) {
		return ""
	}
	return origin
}

// allowFramer remembers origin as a web UI that may frame owner's port, and
// persists the list with the allocation when it changed (#8915).
func (e *editorPortOrigins) allowFramer(owner, origin string) {
	if origin == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	old := e.framers[owner]
	list := validFramers(append([]string{origin}, old...))
	if slices.Equal(list, old) {
		return
	}
	e.framers[owner] = list
	if err := e.saveLocked(); err != nil {
		log.WarningLog.Printf("tab origin ports: could not persist the addresses allowed to frame %q: %v", owner, err)
	}
}

// validFramers is list with every entry that is not a normalized origin
// (cspOrigin) dropped, duplicates removed, and at most maxFramersPerOwner kept:
// the rule for a list both in memory and loaded from the store.
func validFramers(list []string) []string {
	var out []string
	for _, o := range list {
		if len(out) == maxFramersPerOwner {
			break
		}
		if o != "" && cspOrigin(o) == o && !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	return out
}

// frameAncestors is the CSP every answer on owner's port carries: framable by
// the port itself and the web UI origins that minted its bootstraps, nothing
// else. An unknown owner gets 'self' alone.
func (e *editorPortOrigins) frameAncestors(owner string) string {
	e.mu.Lock()
	list := append([]string(nil), e.framers[owner]...)
	e.mu.Unlock()
	return strings.TrimSpace("frame-ancestors 'self' " + strings.Join(list, " "))
}

// writePoolPortExpired answers with the expired notice for a pool port, with status
// when it is not 0, and withdraws the frame restriction set at the top of the
// handler for this page alone (#8818). The notice is what a pane shows
// when its key or its web UI origin went stale: after a daemon restart, an
// invalidate, or in a second window at another address, so whichever web UI
// frames it must be able to. It carries no secret and nothing to act on, so
// anyone may frame it; every answer that needs a key keeps the restriction.
func writePoolPortExpired(w http.ResponseWriter, status int, web bool) {
	w.Header().Del("Content-Security-Policy")
	if status != 0 {
		w.WriteHeader(status)
	}
	// Worded for the kind of tab behind the port.
	if web {
		writeTabNoticePage(w, "Tab address expired",
			"This web tab needs a fresh key — reload the af web UI to reopen it.", false)
		return
	}
	writeEditorPortExpiredPage(w)
}

// tabOriginPoolBindCheck tries, on loopback, each port of a newly saved
// network.tab_origin_ports pool that this daemon does not already serve, and
// closes it again: ports are bound one per tab when a tab first asks, so this
// is what keeps a save from reporting a port another process holds as in
// effect. It returns a warning naming each port that cannot be bound, and
// whether none of the pool's ports is usable. An empty or invalid pool returns
// nothing; the save path has already validated it.
func (m *Manager) tabOriginPoolBindCheck(spec string) (warning string, none bool) {
	pool, err := config.ParseTabOriginPorts(spec)
	if err != nil || len(pool) == 0 || m.editorPorts == nil {
		return "", false
	}
	e := m.editorPorts
	e.mu.Lock()
	defer e.mu.Unlock()
	var bad []string
	for _, p := range pool {
		if e.servers[p] != nil {
			continue
		}
		ln, err := e.listen(p)
		if err != nil {
			bad = append(bad, fmt.Sprintf("%d (%v)", p, err))
			continue
		}
		_ = ln.Close()
	}
	if len(bad) == 0 {
		return "", false
	}
	none = len(bad) == len(pool)
	what := "a tab given one stays on the shared address until it is free"
	if none {
		what = "no tab gets an origin of its own until one is free"
	}
	return fmt.Sprintf("network.tab_origin_ports: %d of %d ports cannot be bound on loopback right now, so %s: %s",
		len(bad), len(pool), what, strings.Join(bad, ", ")), none
}

// liveVSCodeTab returns the stable id of any live VS Code tab in sessionID. There is
// one editor per session, so every vscode tab addresses the same code-server and any
// of them will do: a session's editor port must not depend on one particular tab
// still existing.
func (m *Manager) liveVSCodeTab(sessionID string) (string, bool) {
	if !m.Ready() {
		return "", false
	}
	// The restored map: this runs on EVERY editor sub-resource request, and
	// resolveStreamSession's miss path reads session state off disk. A miss here
	// means the session is gone, which is an answer, not a reason to go looking on
	// disk (#2948).
	instance := m.trackedStreamSession(sessionID)
	if instance == nil {
		return "", false
	}
	for _, tab := range instance.GetTabs() {
		if tab.Kind == session.TabKindVSCode && tab.ID != "" {
			return tab.ID, true
		}
	}
	return "", false
}

// stripAfCredentialQuery redirects to the same URL with every af credential query
// param removed, and reports whether it wrote that redirect. It is
// cleanBootstrapToken's scrub half WITHOUT the cookie half: a pool port's
// credential is its key cookie, so a param found here is a leftover (a pasted or
// bookmarked URL) to be removed, never one to be stored.
func stripAfCredentialQuery(w http.ResponseWriter, r *http.Request) bool {
	clean := r.URL.RawQuery
	for _, p := range afCredentialQueryParams {
		clean = stripRawQueryParam(clean, p)
	}
	if clean == r.URL.RawQuery {
		return false
	}
	cleanURL := *r.URL
	cleanURL.RawQuery = clean
	cleanURL.ForceQuery = false
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, cleanURL.RequestURI(), http.StatusTemporaryRedirect)
	return true
}
