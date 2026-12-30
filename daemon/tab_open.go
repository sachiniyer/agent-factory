package daemon

import (
	"errors"
	"html"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/sachiniyer/agent-factory/agentproto"
)

// GET /v1/tab-open?session=<sid>&tab=<tab id>: where a web tab's Open link points
// (#8941).
//
// The web UI used to build Open from the mirror path and swap it for the tab's
// pool port only once POST /v1/tab-origin and a framed reachability probe had
// both answered, so a click before then, or after a failed probe, opened the
// mirror: an opaque-origin sandbox where the page's own fetch() and localStorage
// fail. Now the link is this route from the first paint, and the daemon decides:
//
//   - the tab gets its pool port (the same mint as POST /v1/tab-origin, so the
//     pane and Open share one port): a redirect to the port's single-use
//     bootstrap, which enters at the target's own path;
//   - the pool is set and the tab qualifies, but no port can be given: a short
//     page that says why, never the mirror;
//   - no pool, a tab that gets no port (off-box, blocked, gone), or a web UI
//     opened at an IPv6 literal: a redirect to the mirror at the target's path
//     and query, which is what Open did before. So too for the default pool
//     (#8944) unless the web UI is at a loopback address and says its probe
//     reached the port (tabOpenToMirror), and when that pool has no port to give.
//
// It authenticates like every control route (withAuth: the bearer header or
// ?access_token=). That query value is the one the mirror's own Open link has
// always carried; it never stays in the address bar, because every answer here is
// a redirect or a page reached only from a refused request, and the mirror is
// handed its cookie directly rather than through another URL.
//
// A GET that allocates is a side effect another website must not be able to
// cause. The cross-site guard before routing refuses every Sec-Fetch-Site but
// same-origin and none. A request without fetch metadata must carry a Referer
// from the web UI itself (an origin this daemon answers to, at a path outside
// /v1/), which turns away another website's link. A mirrored page can forge that
// Referer on a plain-HTTP address, though, so a Referer alone never earns a
// bootstrap (tabOpenProven): on an install that needs no token such a request
// may still pin the tab's port, which is idempotent and limited to a live tab
// that would get one anyway, and is sent to the plain address, not into the tab.
const tabOpenPath = "/v1/tab-open"

func (cs *controlServer) tabOpenHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// Every answer leaves this URL, which may carry the token, so none of them
	// may name it to the next hop.
	w.Header().Set("Referrer-Policy", "no-referrer")
	// Nor may any answer stay at it. A page served at a URL that carries the
	// token leaves the token in the address bar and in history (which Safari
	// syncs), where a redirect source does not. So when the token rode in the
	// URL, every answer that would be a page is a redirect to the web UI, at the
	// session's route where there is one: a plain click on Open works there, and
	// the pane says itself when the pool is full (independent review of #8942).
	tokenInURL := agentproto.AccessTokenFromQuery(r.URL.Query()) != ""
	sid, tabID := r.URL.Query().Get("session"), r.URL.Query().Get("tab")
	badIDs := sid == "" || tabID == "" || strings.Contains(sid, "/") || strings.Contains(tabID, "/")
	toWebUI := func() {
		if badIDs {
			seeOther(w, "/")
			return
		}
		seeOther(w, webUISessionRoute(sid))
	}
	page := func(status int, title, body string) {
		if tokenInURL {
			toWebUI()
			return
		}
		writeTabOpenNotice(w, status, title, body)
	}
	m := cs.manager
	if m == nil {
		if tokenInURL {
			toWebUI()
			return
		}
		writeHTTPError(w, r, http.StatusServiceUnavailable, errors.New("daemon has no session manager"))
		return
	}
	if badIDs {
		if tokenInURL {
			toWebUI()
			return
		}
		writeHTTPError(w, r, http.StatusBadRequest, errors.New(tabOpenPath+" requires non-empty session and tab query params"))
		return
	}
	if site := strings.ToLower(r.Header.Get("Sec-Fetch-Site")); (site == "cross-site" || site == "same-site") && isTabOpenPageLoad(r) {
		if tokenInURL {
			// The page could not link back without repeating the token.
			toWebUI()
			return
		}
		writeTabOpenClickThrough(w, sid, tabID, r.URL.Query().Get(tabOpenReachedParam) == "1")
		return
	}
	if !tabOpenFromWebUI(r, editorPortAllowedHosts(cs)) {
		page(http.StatusForbidden, "Open this tab from af",
			"This link opens a web tab only when the af web UI starts it. Open the tab from its session in the af web UI.")
		return
	}
	if m.localWebTabPortRefusal(sid, tabID) != nil {
		openOnMirror(w, r, m, sid, tabID)
		return
	}
	// A web UI opened at an IPv6 literal stays on the mirror, as its pane does
	// (tabOriginHandler): the pool listens on 127.0.0.1 only, so the port at
	// that literal would refuse the connection (#8818).
	if mintFromIPv6Literal(r) {
		openOnMirror(w, r, m, sid, tabID)
		return
	}
	// The default pool's port only when the web UI is at a loopback address and
	// its probe reached the port; otherwise the mirror, as before #8941 (#8944).
	if m.tabOpenToMirror(r) {
		openOnMirror(w, r, m, sid, tabID)
		return
	}
	target := ""
	if inst := m.trackedStreamSession(sid); inst != nil {
		_, target, _ = inst.TabTargetByID(tabID)
	}
	next := webTabTargetNext(target)
	// A bootstrap is minted only for a request that proves it is the web UI's:
	// the browser attests it, or it carries the daemon's token. Without either,
	// only a Referer vouched for it, and a mirrored page can forge one on a
	// plain-HTTP address (Codex review on #8942). Such a request gets no
	// bootstrap: on an install that needs no token it goes to the tab's plain
	// address, where the keyless entry (#8915) judges it under its own rules,
	// and otherwise to the mirror, as Open did before.
	mint := tabOpenProven(r)
	if !mint && !m.webTabNeedsNoToken() {
		openOnMirror(w, r, m, sid, tabID)
		return
	}
	var loc string
	var err error
	if mint {
		var resp editorOriginResponse
		resp, _, err = cs.mintWebTabPort(r, sid, tabID)
		loc = resp.BootstrapURL + "&next=" + url.QueryEscape(next)
	} else {
		var port int
		port, err = m.tabPortFor(cs, webTabPortOwner(sid, tabID))
		loc = poolPortOrigin(r, port) + next
	}
	_, defaultPool, _ := m.tabOriginPool()
	switch {
	case errors.Is(err, errEditorPortsOff), err != nil && defaultPool:
		// A full default pool, or one whose ports are all taken, keeps the mirror.
		openOnMirror(w, r, m, sid, tabID)
		return
	case errors.Is(err, errTabPortsFull):
		page(http.StatusConflict, "No address for this tab",
			"Every port in network.tab_origin_ports belongs to a live tab, so this tab has no address of its own. Widen the pool, or archive sessions you are done with, then open the tab again.")
		return
	case err != nil:
		page(http.StatusServiceUnavailable, "No address for this tab",
			"This tab could not get its own address: "+err.Error())
		return
	}
	seeOther(w, loc)
}

// tabOpenProven reports whether r proves it is the web UI's own Open: the
// browser attests it is same-origin or user-started, or it carries the daemon's
// token. The token is compared here, not taken from the gate: on an install that
// needs none, the gate admits any value, so presence alone proves nothing.
func tabOpenProven(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return true
	}
	tok := webTabAwareToken(r)
	if tok == "" {
		return false
	}
	path, err := TokenPath()
	if err != nil {
		return false
	}
	want, err := LoadToken(path)
	return err == nil && ConstantTimeEqual(tok, want)
}

// seeOther answers 303 to loc exactly as given. http.Redirect would clean a
// relative loc's path, fragment included (a//b, #/users/../admin), and open
// somewhere other than the target (independent review of #8942).
func seeOther(w http.ResponseWriter, loc string) {
	w.Header().Set("Location", loc)
	w.WriteHeader(http.StatusSeeOther)
}

// tabOpenFromWebUI reports whether r may have come from the web UI's own Open
// link: one the browser attests is same-origin or user-started, or, without
// fetch metadata (a plain-HTTP tailnet origin, an older browser), one whose
// Referer is an origin this daemon answers to at a path outside /v1/. The web UI
// is never served under /v1/; a mirrored page is, and it must not open other tabs.
func tabOpenFromWebUI(r *http.Request, allowedHosts []string) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return true
	case "":
		ref, err := url.Parse(r.Header.Get("Referer"))
		if err != nil || ref.Scheme == "" || ref.Host == "" {
			return false
		}
		if p := path.Clean("/" + ref.Path); p == "/v1" || strings.HasPrefix(p, "/v1/") {
			return false
		}
		return originNamesRequest(ref.Scheme+"://"+ref.Host, r, allowedHosts)
	default:
		return false
	}
}

// webTabTargetNext is the bootstrap's next for a web tab: its target's own path,
// query and fragment, as the web UI passes it to the framed bootstrap.
func webTabTargetNext(target string) string {
	u, err := url.Parse(target)
	if err != nil {
		return "/"
	}
	next := u.RequestURI()
	if u.Fragment != "" {
		next += "#" + u.EscapedFragment()
	}
	return bootstrapNext(next)
}

// openOnMirror sends Open to the tab's mirror address, the one the web UI's Open
// link named before #8941 (webProxyPath): the target's own path and query under
// the tab's prefix. Built here rather than left to the mirror root's redirect,
// which skips a root target and so would drop the query of /?doc=123. A token
// presented here becomes the mirror's cookie, so it does not travel in a second
// URL.
func openOnMirror(w http.ResponseWriter, r *http.Request, m *Manager, sid, tabID string) {
	if tok := webTabAwareToken(r); tok != "" {
		setBootstrapTokenCookie(w, r, webtabTokenCookie, tok, webtabPathPrefix)
	}
	seeOther(w, mirrorOpenURL(m, sid, tabID))
}

// mirrorOpenURL is the tab's mirror address at its target's path, query and
// fragment, or the tab's mirror root when the target is unknown.
func mirrorOpenURL(m *Manager, sid, tabID string) string {
	prefix := webtabPathPrefix + url.PathEscape(sid) + "/" + url.PathEscape(tabID)
	target := ""
	if inst := m.trackedStreamSession(sid); inst != nil {
		_, target, _ = inst.TabTargetByID(tabID)
	}
	u, err := url.Parse(target)
	if target == "" || err != nil {
		return prefix + "/"
	}
	dest := joinURLPath(prefix, u.EscapedPath())
	if u.RawQuery != "" {
		dest += "?" + u.RawQuery
	}
	if u.Fragment != "" {
		dest += "#" + u.EscapedFragment()
	}
	return dest
}

// writeTabOpenClickThrough answers a page load of this route that the browser
// labels cross-site or same-site, the one the cross-site guard lets through
// (isTabOpenPageLoad). WebKit labels that way a modified click or an "open in
// new tab" on the web UI's own Open link, which the web UI's script cannot
// intercept (#8941), so the user gets one more click: the link here is this
// route again, and a click on af's own page is same-origin, which earns a
// bootstrap. It is the same page whoever asks and whatever the ids name, so it
// allocates, mints and reveals nothing, and it cannot be framed under a decoy.
// A request that carried a token never gets here: the link would have to repeat
// the token, and the page would sit at the token's URL, so it is redirected to
// the web UI instead (tabOpenHandler).
func writeTabOpenClickThrough(w http.ResponseWriter, sid, tabID string, reached bool) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	w.WriteHeader(http.StatusOK)
	link := tabOpenPath + "?session=" + url.QueryEscape(sid) + "&tab=" + url.QueryEscape(tabID)
	if reached {
		link += "&" + tabOpenReachedParam + "=1"
	}
	_, _ = io.WriteString(w, `<!doctype html><meta charset="utf-8"><title>Open this web tab?</title>`+
		`<p>This address opens an af web tab.</p><p><a href="`+html.EscapeString(link)+`">Open the web tab</a></p>`)
}

// webUISessionRoute is the web UI's own route for session sid (web/src/route.ts).
func webUISessionRoute(sid string) string {
	return "/#/session/" + url.PathEscape(sid)
}

// writeTabOpenNotice is a plain page for an Open that cannot reach the tab.
func writeTabOpenNotice(w http.ResponseWriter, status int, title, body string) {
	// Set before the status: writeTabNoticePage's own headers come too late.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	writeTabNoticePage(w, title, body, false)
}
