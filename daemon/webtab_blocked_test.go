package daemon

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/agentproto"
)

func TestOpaqueCORSRequestAndGrant(t *testing.T) {
	h := http.Header{}
	assert.False(t, opaqueCORSRequest(h))
	h.Set("Origin", "null")
	assert.False(t, opaqueCORSRequest(h), "no fetch metadata: never counted")
	h.Set("Sec-Fetch-Mode", "navigate")
	assert.False(t, opaqueCORSRequest(h), "a form post or link is a navigation, not a CORS read")
	h.Set("Sec-Fetch-Mode", "cors")
	assert.False(t, opaqueCORSRequest(h), "no destination: not counted")
	// What breaks the page counts; a font, image, style or media load does not:
	// Chromium fetches webfonts in CORS mode, and a site whose font fails works.
	for dest, counts := range map[string]bool{
		"empty": true, "script": true, "worker": true, "sharedworker": true,
		"font": false, "image": false, "style": false, "audio": false, "video": false, "track": false,
	} {
		h.Set("Sec-Fetch-Dest", dest)
		assert.Equal(t, counts, opaqueCORSRequest(h), dest)
	}
	h.Set("Sec-Fetch-Dest", "empty")
	h.Set("Origin", "http://127.0.0.1:8443")
	assert.False(t, opaqueCORSRequest(h))

	for v, want := range map[string]bool{"": false, "*": true, "null": true, " null ": true, "http://127.0.0.1:8443": false} {
		g := http.Header{}
		if v != "" {
			g.Set("Access-Control-Allow-Origin", v)
		}
		assert.Equal(t, want, corsAdmitsOpaque(g), v)
	}
}

func TestWebTabBlockedLimiter(t *testing.T) {
	var l webTabBlockedLimiter
	now := time.Unix(1000, 0)
	assert.True(t, l.allow("s/t", now))
	assert.False(t, l.allow("s/t", now.Add(webTabBlockedInterval-time.Second)))
	assert.True(t, l.allow("s/u", now), "another tab is independent")
	assert.True(t, l.allow("s/t", now.Add(webTabBlockedInterval)))
}

// nextWebTabBlocked waits briefly for a webtab.blocked event; ok is false when
// none arrives.
func nextWebTabBlocked(t *testing.T, ch <-chan agentproto.Event) (webTabBlockedEvent, bool) {
	t.Helper()
	deadline := time.After(300 * time.Millisecond)
	for {
		select {
		case ev := <-ch:
			if ev.Type != agentproto.EventWebTabBlocked {
				continue
			}
			var got webTabBlockedEvent
			require.NoError(t, json.Unmarshal(ev.Data, &got))
			return got, true
		case <-deadline:
			return webTabBlockedEvent{}, false
		}
	}
}

func mirrorRequest(mux *http.ServeMux, sid, tab, sub string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v1/webtab/%s/%s/%s", sid, tab, sub), nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestWebTabBlocked_AMirroredPagesRefusedFetchIsReportedOnce(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("data")) // like python3 -m http.server: no CORS header at all
	}))
	t.Cleanup(plain.Close)
	granting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "null")
		_, _ = w.Write([]byte("data"))
	}))
	t.Cleanup(granting.Close)
	manager, mux, _, sid, tabs, _ := newWebTabProxyFixtureN(t, plain.URL, granting.URL)
	_, ch := manager.events.subscribe()
	cors := map[string]string{"Origin": "null", "Sec-Fetch-Mode": "cors", "Sec-Fetch-Dest": "empty"}

	// A navigation, a no-cors load, a CORS-mode webfont or image, and a request
	// without metadata are not counted.
	for _, dest := range []string{"font", "image"} {
		require.Equal(t, http.StatusOK, mirrorRequest(mux, sid, tabs[0], "f.woff2", map[string]string{"Origin": "null", "Sec-Fetch-Mode": "cors", "Sec-Fetch-Dest": dest}).Code)
	}
	require.Equal(t, http.StatusOK, mirrorRequest(mux, sid, tabs[0], "", map[string]string{"Origin": "null", "Sec-Fetch-Mode": "navigate"}).Code)
	require.Equal(t, http.StatusOK, mirrorRequest(mux, sid, tabs[0], "favicon.ico", map[string]string{"Sec-Fetch-Mode": "no-cors"}).Code)
	require.Equal(t, http.StatusOK, mirrorRequest(mux, sid, tabs[0], "data.txt", map[string]string{"Origin": "null"}).Code)
	_, got := nextWebTabBlocked(t, ch)
	assert.False(t, got, "only a refused CORS read is reported")

	// A site that grants null works on the mirror: nothing to report.
	require.Equal(t, http.StatusOK, mirrorRequest(mux, sid, tabs[1], "data.txt", cors).Code)
	_, got = nextWebTabBlocked(t, ch)
	assert.False(t, got, "a working site never gets the hint")

	// The page's own fetch to a plain server: relayed unchanged, and reported.
	rec := mirrorRequest(mux, sid, tabs[0], "data.txt?secret=1", cors)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"), "af adds no grant")
	ev, got := nextWebTabBlocked(t, ch)
	require.True(t, got)
	assert.Equal(t, webTabBlockedEvent{SessionID: sid, TabID: tabs[0], Pool: ""}, ev)

	// Rate-limited per tab: a page that polls does not flood the events plane.
	require.Equal(t, http.StatusOK, mirrorRequest(mux, sid, tabs[0], "data.txt", cors).Code)
	_, got = nextWebTabBlocked(t, ch)
	assert.False(t, got)
}

func TestWebTabBlocked_GateRefusalsOfAMirroredPageAreReported(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(plain.Close)
	manager, _, _, sid, tabs, _ := newWebTabProxyFixtureN(t, plain.URL)
	_, ch := manager.events.subscribe()

	// The daemon's own preflight answer carries no grant for an opaque origin.
	req := httptest.NewRequest(http.MethodOptions, fmt.Sprintf("/v1/webtab/%s/%s/api", sid, tabs[0]), nil)
	req.Header.Set("Origin", "null")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Dest", "empty")
	manager.noteFramedCORSRefusal(req)
	ev, got := nextWebTabBlocked(t, ch)
	require.True(t, got)
	assert.Equal(t, tabs[0], ev.TabID)

	// Not a web tab, not a mirror path, or not an opaque CORS read: ignored.
	manager.webTabBlocked = webTabBlockedLimiter{}
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodOptions, fmt.Sprintf("/v1/webtab/%s/%s/api", sid, "no-such-tab"), nil),
		httptest.NewRequest(http.MethodOptions, "/v1/Snapshot", nil),
	} {
		r.Header.Set("Origin", "null")
		r.Header.Set("Sec-Fetch-Mode", "cors")
		r.Header.Set("Sec-Fetch-Dest", "empty")
		manager.noteFramedCORSRefusal(r)
	}
	plainReq := httptest.NewRequest(http.MethodOptions, fmt.Sprintf("/v1/webtab/%s/%s/api", sid, tabs[0]), nil)
	manager.noteFramedCORSRefusal(plainReq)
	_, got = nextWebTabBlocked(t, ch)
	assert.False(t, got)
}

func TestWebTabBlocked_ServePostureCallsTheHookForPreflightAndDenial(t *testing.T) {
	var seen []string
	p := requestPosture{
		gate:              &authGate{expectedToken: func() (string, error) { return "tok", nil }},
		framedCORSRefused: func(r *http.Request) { seen = append(seen, r.Method) },
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Fatal("must not reach the handler") })
	for _, method := range []string{http.MethodOptions, http.MethodGet} {
		req := httptest.NewRequest(method, "/v1/webtab/s/t/api", nil)
		req.RemoteAddr = "100.64.0.9:5555" // a tailnet peer: not loopback, so the token is required
		servePosture(httptest.NewRecorder(), req, next, p)
	}
	assert.Equal(t, []string{http.MethodOptions, http.MethodGet}, seen)
}
