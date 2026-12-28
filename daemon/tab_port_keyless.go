package daemon

import (
	"fmt"
	"html"
	"net/http"
	"net/url"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
)

// A web tab's own address on an install that needs no token (#8915).
//
// A pool port's key reaches a browser only through a single-use bootstrap the web
// UI mints, and lives in the daemon's memory. So the plain address of a web tab
// ("Open in a new tab", a Home Screen app, another device) never had a key, and
// every restart voided the keys of tabs still open. When the control listener asks
// no peer for a token, the web UI itself opens with no login, and the tokenless
// /v1/webtab/ mirror already serves the same tab to any peer. A web tab's port
// then enters by itself, through the bootstrap's own steps; it admits less than
// the mirror does:
//
//   - only a GET navigation enters. A fetch, a subresource or a WebSocket still
//     needs the key cookie, so nothing but a page load reaches the tab without one.
//   - a navigation another website started (Sec-Fetch-Site: cross-site) does not
//     enter by itself; it gets a page with a link that opens the tab. With no
//     fetch metadata (an older browser, a plain-HTTP tailnet origin) a navigation
//     enters only when its Referer is this origin, which is what that link sends.
//   - the entry runs once: it sends the browser to the bootstrap path marked as
//     entered, which goes on to the requested page only when the key cookie came
//     back. A browser that drops cookies gets a notice there instead of a loop.
//   - the key handed out is kept apart from the bootstrap's, and counts only while
//     the install still needs no token: turning the token on applies to the next
//     request, whatever cookie a browser holds.
//
// Editor ports keep the key whatever the install: they serve a shell.

// keylessEnteredParam marks the bootstrap request a keyless entry sends the browser
// to, so the entry happens once per navigation.
const keylessEnteredParam = "entered"

// webTabNeedsNoToken reports whether the control listener currently asks no peer
// for the bearer token: require_token off and the upgrade-probation floor not
// armed, read from the paired publication the control gate reads (servedPosture).
// The loopback exemption does not count: behind tailscale serve every peer looks
// like loopback. Anything unreadable keeps the key.
func (m *Manager) webTabNeedsNoToken() bool {
	if m == nil {
		return false
	}
	cfg := m.servedPosture()
	return cfg != nil && !cfg.RequireToken
}

// keylessKey returns owner's keyless-entry key, minting it on first use.
func (e *editorPortOrigins) keylessKey(owner string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return mintKeyLocked(e.keyless, owner)
}

// enterWebTabKeyless answers a request on a web tab's port that carries no valid
// key, on an install that needs no token. next is the validated same-origin path
// the browser asked for.
func (cs *controlServer) enterWebTabKeyless(w http.ResponseWriter, r *http.Request, port int, owner, next string) {
	m := cs.manager
	if r.URL.Path == editorPortBootstrapPath && r.URL.Query().Get(keylessEnteredParam) == "1" {
		// The entry already ran, and the key cookie it set did not come back.
		writePoolPortNotice(w, http.StatusForbidden, "Cookies are off",
			"This browser did not keep the web tab's cookie, so the tab cannot open here. Allow cookies for this address and reload.")
		return
	}
	if !isPlainNavigation(r) {
		writePoolPortExpired(w, http.StatusUnauthorized, true)
		return
	}
	sid, tabID, _ := parseWebTabPortOwner(owner)
	if err := m.localWebTabPortRefusal(sid, tabID); err != nil {
		writeWebTabGone(w)
		return
	}
	if !navigationFromThisSite(r, editorPortAllowedHosts(cs)) {
		writeWebTabClickThrough(w, next)
		return
	}
	key, err := m.editorPorts.keylessKey(owner)
	if err != nil {
		writeHTTPError(w, r, http.StatusInternalServerError, err)
		return
	}
	entered := editorPortBootstrapPath + "?" + keylessEnteredParam + "=1&next=" + url.QueryEscape(next)
	enterPoolPort(w, r, port, key, m.editorPorts.epochFor(port), entered, true)
}

// isPlainNavigation reports whether r is a GET page load: Sec-Fetch-Mode navigate,
// or, with no fetch metadata at all, any GET that is not a WebSocket.
func isPlainNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet || requestsUpgrade(r) {
		return false
	}
	mode, site := r.Header.Get("Sec-Fetch-Mode"), r.Header.Get("Sec-Fetch-Site")
	return mode == "navigate" || (mode == "" && site == "")
}

// navigationFromThisSite reports whether a navigation may enter by itself: one
// the browser attests the user or this site started, or, without fetch metadata,
// one whose Referer is this origin.
func navigationFromThisSite(r *http.Request, allowedHosts []string) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "same-site", "none":
		return true
	case "":
		ref, err := url.Parse(r.Header.Get("Referer"))
		if err != nil || ref.Scheme == "" || ref.Host == "" {
			return false
		}
		return originNamesRequest(ref.Scheme+"://"+ref.Host, r, allowedHosts)
	default:
		return false
	}
}

// writeWebTabClickThrough answers a navigation that may not have started on this
// address (another website's, or one without fetch metadata and a Referer from
// here): a link that opens the tab, so the user decides. Its wording claims
// neither case. It keeps the port's frame-ancestors,
// so no other site can frame the link under a decoy, and sends its own origin as
// the Referer so the click enters on a browser without fetch metadata.
func writeWebTabClickThrough(w http.ResponseWriter, next string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>Open this web tab?</title>`+
		`<p>This address opens an af web tab.</p>`+
		`<p><a href="%s">Open the web tab</a></p>`, html.EscapeString(next))
}

// writeWebTabGone is the notice for a port whose web tab was closed, archived or
// pointed elsewhere, where reloading the web UI does not bring it back.
func writeWebTabGone(w http.ResponseWriter) {
	writePoolPortNotice(w, 0, "Web tab closed",
		"This web tab was closed, archived or pointed at another address. Open it again from its session in the af web UI.")
}

// writePoolPortNotice is a notice page anyone may frame, like the expired notice:
// it carries no secret and nothing to act on.
func writePoolPortNotice(w http.ResponseWriter, status int, title, body string) {
	w.Header().Del("Content-Security-Policy")
	if status != 0 {
		w.WriteHeader(status)
	}
	writeTabNoticePage(w, title, body, false)
}

// bindWebTabPorts binds the port of every allocated web tab that still qualifies
// (localWebTabPortRefusal), so a tab's address answers after a restart before the
// web UI asks for it again. Run once the sessions are restored. A port that cannot
// be bound is logged and skipped; nothing here fails or delays startup.
func (m *Manager) bindWebTabPorts(cs *controlServer) {
	if m == nil || m.editorPorts == nil {
		return
	}
	pool, err := config.ParseTabOriginPorts(m.Config().TabOriginPorts)
	if err != nil || len(pool) == 0 {
		return
	}
	inPool := map[int]bool{}
	for _, p := range pool {
		inPool[p] = true
	}
	e := m.editorPorts
	for owner, port := range e.snapshotAlloc() {
		sid, tabID, ok := parseWebTabPortOwner(owner)
		if !ok || !inPool[port] || m.localWebTabPortRefusal(sid, tabID) != nil {
			continue
		}
		e.mu.Lock()
		err := e.serveLocked(cs, port)
		e.mu.Unlock()
		if err != nil {
			log.WarningLog.Printf("tab origin ports: web tab %s/%s keeps its port %d but it could not be bound at startup: %v", sid, tabID, port, err)
		}
	}
}
