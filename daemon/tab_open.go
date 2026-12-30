package daemon

import (
	"errors"
	"net/http"
	"net/url"
	"path"
	"strings"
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
//     and query, which is what Open did before.
//
// It authenticates like every control route (withAuth: the bearer header or
// ?access_token=). That query value is the one the mirror's own Open link has
// always carried; it never stays in the address bar, because every answer here is
// a redirect or a page reached only from a refused request, and the mirror is
// handed its cookie directly rather than through another URL.
//
// A GET that allocates is a side effect another website must not be able to
// cause, so beyond the cross-site guard that runs before routing (which refuses
// every Sec-Fetch-Site but same-origin and none), a request without fetch
// metadata must carry a Referer from the web UI itself: an origin this daemon
// answers to, at a path outside /v1/, which is where a mirrored page lives.
const tabOpenPath = "/v1/tab-open"

func (cs *controlServer) tabOpenHandler(w http.ResponseWriter, r *http.Request) {
	m := cs.manager
	if m == nil {
		writeHTTPError(w, r, http.StatusServiceUnavailable, errors.New("daemon has no session manager"))
		return
	}
	sid, tabID := r.URL.Query().Get("session"), r.URL.Query().Get("tab")
	if sid == "" || tabID == "" || strings.Contains(sid, "/") || strings.Contains(tabID, "/") {
		writeHTTPError(w, r, http.StatusBadRequest, errors.New(tabOpenPath+" requires non-empty session and tab query params"))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	// Every answer leaves this URL, which may carry the token, so none of them
	// may name it to the next hop.
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !tabOpenFromWebUI(r, editorPortAllowedHosts(cs)) {
		writeTabOpenNotice(w, http.StatusForbidden, "Open this tab from af",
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
	resp, _, err := cs.mintWebTabPort(r, sid, tabID)
	switch {
	case errors.Is(err, errEditorPortsOff):
		openOnMirror(w, r, m, sid, tabID)
		return
	case errors.Is(err, errTabPortsFull):
		writeTabOpenNotice(w, http.StatusConflict, "No address for this tab",
			"Every port in network.tab_origin_ports belongs to a live tab, so this tab has no address of its own. Widen the pool, or archive sessions you are done with, then open the tab again.")
		return
	case err != nil:
		writeTabOpenNotice(w, http.StatusServiceUnavailable, "No address for this tab",
			"This tab could not get its own address: "+err.Error())
		return
	}
	target := ""
	if inst := m.trackedStreamSession(sid); inst != nil {
		_, target, _ = inst.TabTargetByID(tabID)
	}
	http.Redirect(w, r, resp.BootstrapURL+"&next="+url.QueryEscape(webTabTargetNext(target)), http.StatusSeeOther)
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
	http.Redirect(w, r, mirrorOpenURL(m, sid, tabID), http.StatusSeeOther)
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

// writeTabOpenNotice is a plain page for an Open that cannot reach the tab.
func writeTabOpenNotice(w http.ResponseWriter, status int, title, body string) {
	// Set before the status: writeTabNoticePage's own headers come too late.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	writeTabNoticePage(w, title, body, false)
}
