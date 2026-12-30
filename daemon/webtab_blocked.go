package daemon

import (
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// Telling a web tab why its page's own requests fail on the mirror (#8816).
//
// A page on the /v1/webtab/ mirror runs with an opaque origin, so every fetch or
// XHR it makes to its own server is a CORS request sent with `Origin: null`. Its
// answer reaches the page only with an Access-Control-Allow-Origin that admits
// null, and af deliberately adds none. The page sees only a TypeError, so the
// daemon, which sees both halves, says so: a webtab.blocked event names the tab,
// and the web UI shows a hint naming the cause and the fix.
//
// Counted, and only counted, is a request the browser itself marks as a CORS
// request (Sec-Fetch-Mode: cors) for a fetch, XHR, module script or worker
// (Sec-Fetch-Dest; never a font, image, style or media) from an opaque origin
// (Origin: null) that is
// answered without a grant admitting it — by the dev server, by the daemon's own
// preflight answer, or by the token gate. Navigations (a form post, a link),
// no-cors loads (scripts, styles, images, the favicon), WebSockets and requests
// a browser sends without fetch metadata never count, so a site that works never
// sees the hint. Only a web tab that exists counts, and the event carries ids
// and the pool setting, never a URL, query or body.
//
// Who can raise it, accepted (#8819 review): not only the page itself. The gate's
// hooks run before authentication and the proxy's on any request that reaches the
// mirror, so anyone who can reach the listener and knows a session and tab id can
// make that tab's pane show the hint. That buys them a fixed text and commands,
// the daemon's own pool setting, at most once per tab every 20 seconds, for tabs
// that exist (the limiter keeps no entry for an invented id), so it is left so.

// webTabBlockedInterval bounds how often one tab's event is published. A page
// that polls its server would otherwise publish one per request; a reload after
// the interval publishes again, so a client that reconnects learns it anew.
const webTabBlockedInterval = 20 * time.Second

// webTabBlockedEvent is the webtab.blocked payload.
type webTabBlockedEvent struct {
	SessionID string `json:"session_id"`
	TabID     string `json:"tab_id"`
	// Pool is network.tab_origin_ports as configured ("" when off), so the hint
	// can name the next step for this machine.
	Pool string `json:"pool"`
}

// webTabBlockedLimiter remembers when each tab last published. The zero value is
// ready to use.
type webTabBlockedLimiter struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// allow reports whether key may publish now, and records it if so.
func (l *webTabBlockedLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last = map[string]time.Time{}
	}
	if t, ok := l.last[key]; ok && now.Sub(t) < webTabBlockedInterval {
		return false
	}
	if len(l.last) >= 256 {
		for k, t := range l.last {
			if now.Sub(t) >= webTabBlockedInterval {
				delete(l.last, k)
			}
		}
	}
	l.last[key] = now
	return true
}

// opaqueCORSRequest reports whether h is the browser's own CORS request from an
// opaque-origin document, for something whose failure breaks the page: a fetch
// or XHR (destination "empty"), a module script, or a worker.
//
// The destination matters (#8819 review). Chromium also fetches webfonts in CORS
// mode, and a crossorigin image is one too; a refused font or image leaves a site
// that works, so either would raise a hint that is not true. A failed module
// script or worker does break the page, so those count.
func opaqueCORSRequest(h http.Header) bool {
	if h.Get("Origin") != "null" || !strings.EqualFold(h.Get("Sec-Fetch-Mode"), "cors") {
		return false
	}
	switch strings.ToLower(h.Get("Sec-Fetch-Dest")) {
	case "empty", "script", "worker", "sharedworker":
		return true
	}
	return false
}

// corsAdmitsOpaque reports whether a response's grant lets an opaque origin read
// it. "*" admits any uncredentialed request, "null" admits an opaque origin
// explicitly; anything else (absent, a named origin) does not.
func corsAdmitsOpaque(h http.Header) bool {
	v := strings.TrimSpace(h.Get("Access-Control-Allow-Origin"))
	return v == "*" || v == "null"
}

// framedAppIDs extracts the session and tab id of a /v1/webtab/ request, the way
// isFramedAppPath judges it.
func framedAppIDs(r *http.Request) (sessionID, tabID string, ok bool) {
	if !isFramedAppPath(r) {
		return "", "", false
	}
	segs := strings.Split(strings.TrimPrefix(muxCleanPath(r.URL.EscapedPath()), "/"), "/")
	sid, err1 := url.PathUnescape(segs[2])
	tid, err2 := url.PathUnescape(segs[3])
	if err1 != nil || err2 != nil {
		return "", "", false
	}
	return sid, tid, true
}

// noteFramedCORSRefusal is the control listener's gate hook: a mirrored page's
// CORS request the gate answered itself (a preflight, or a token denial) failed.
func (m *Manager) noteFramedCORSRefusal(r *http.Request) {
	if !opaqueCORSRequest(r.Header) {
		return
	}
	if sid, tid, ok := framedAppIDs(r); ok {
		m.noteWebTabBlocked(sid, tid)
	}
}

// noteWebTabBlocked publishes webtab.blocked for one web tab, at most once per
// webTabBlockedInterval.
func (m *Manager) noteWebTabBlocked(sessionID, tabID string) {
	if m == nil || sessionID == "" || tabID == "" {
		return
	}
	inst := m.trackedStreamSession(sessionID)
	if inst == nil {
		return
	}
	if kind, _, ok := inst.TabTargetByID(tabID); !ok || kind != session.TabKindWeb {
		return
	}
	if !m.webTabBlocked.allow(sessionID+"/"+tabID, time.Now()) {
		return
	}
	pool := ""
	if cfg := m.Config(); cfg != nil && !strings.EqualFold(strings.TrimSpace(cfg.TabOriginPorts), config.TabOriginPortsOff) {
		pool = cfg.TabOriginPorts
	}
	m.publishEvent(agentproto.EventWebTabBlocked, webTabBlockedEvent{SessionID: sessionID, TabID: tabID, Pool: pool})
}
