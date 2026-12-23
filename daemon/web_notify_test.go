package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/webpush"
	"github.com/sachiniyer/agent-factory/session"
)

// fakePush stands in for every push service: it records what each device
// would have received and answers with the scripted results, then 201.
type fakePush struct {
	mu      sync.Mutex
	sent    []fakePushSend
	results []webpush.Result
	onSend  func()
}

type fakePushSend struct {
	endpoint string
	payload  webNotifyPayload
	ttl      time.Duration
}

func (f *fakePush) Send(_ context.Context, sub webpush.Subscription, payload []byte, ttl time.Duration) webpush.Result {
	if f.onSend != nil {
		f.onSend()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var p webNotifyPayload
	_ = json.Unmarshal(payload, &p)
	f.sent = append(f.sent, fakePushSend{endpoint: sub.Endpoint, payload: p, ttl: ttl})
	if len(f.results) > 0 {
		r := f.results[0]
		f.results = f.results[1:]
		return r
	}
	return webpush.Result{Status: 201}
}

func (f *fakePush) sends() []fakePushSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakePushSend(nil), f.sent...)
}

// notifyHarness is a notifier over a temp store, a fake session table and a
// clock the test moves.
type notifyHarness struct {
	t    *testing.T
	n    *webNotifier
	push *fakePush
	now  time.Time
	rows map[string]webNotifyRow
	path string
}

func newNotifyHarness(t *testing.T) *notifyHarness {
	t.Helper()
	h := &notifyHarness{
		t:    t,
		push: &fakePush{},
		now:  time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
		rows: map[string]webNotifyRow{},
		path: filepath.Join(t.TempDir(), webNotifyFileName),
	}
	h.n = h.fresh()
	return h
}

// fresh builds a notifier over the same store and session table, as a
// restarted daemon would, and loads the persisted record.
func (h *notifyHarness) fresh() *webNotifier {
	n := newWebNotifier(&webNotifyStore{path: h.path})
	n.now = func() time.Time { return h.now }
	n.lookup = func(id string) (webNotifyRow, bool) { r, ok := h.rows[id]; return r, ok }
	n.badge = func() int {
		c := 0
		for _, r := range h.rows {
			if r.att != nil {
				c++
			}
		}
		return c
	}
	n.sender = func() (webNotifySender, error) { return h.push, nil }
	var devices int
	require.NoError(h.t, n.store.locked(func(st *webNotifyState) (bool, error) {
		devices = len(st.Devices)
		for id, rec := range st.Notified {
			n.notified[id] = rec
		}
		return false, nil
	}))
	n.setActive(devices)
	return n
}

func (h *notifyHarness) device(name string) webpush.Subscription {
	h.t.Helper()
	sub := webpush.Subscription{
		Endpoint: "https://push.example.net/" + name,
		P256dh:   "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4",
		Auth:     "BTBZMqHH6r4Tts7J_aSIgg",
	}
	require.NoError(h.t, h.n.subscribe(sub))
	return sub
}

// raise sets a request on a session and publishes it, as a setter would.
func (h *notifyHarness) raise(id, title, reason, origin string) *session.Attention {
	att := &session.Attention{Reason: reason, SetAt: h.now, Origin: origin}
	h.rows[id] = webNotifyRow{title: title, att: att}
	h.n.observe(id, att)
	return att
}

func (h *notifyHarness) clear(id string) {
	r := h.rows[id]
	r.att = nil
	h.rows[id] = r
	h.n.observe(id, nil)
}

func (h *notifyHarness) flush() time.Duration {
	return h.n.flush(make(chan struct{}))
}

func (h *notifyHarness) state() webNotifyState {
	h.t.Helper()
	var st webNotifyState
	data, err := os.ReadFile(h.path)
	require.NoError(h.t, err)
	require.NoError(h.t, json.Unmarshal(data, &st))
	return st
}

func TestWebNotify_NothingBeforeADeviceOptsIn(t *testing.T) {
	h := newNotifyHarness(t)
	h.raise("s1", "alpha", "look", "")
	h.flush()
	assert.Empty(t, h.push.sends())
	_, err := os.Stat(h.path)
	assert.True(t, os.IsNotExist(err), "no state is written, no key made, until a device opts in")
}

func TestWebNotify_OncePerRequestAcrossRestart(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("phone")
	h.now = h.now.Add(time.Minute)
	att := h.raise("s1", "alpha", "please look", "")
	h.flush()
	sends := h.push.sends()
	require.Len(t, sends, 1)
	assert.Equal(t, webNotifyPayload{V: 1, Session: "s1", Title: "alpha", Body: "please look", Badge: 1}, sends[0].payload)
	assert.Equal(t, 4*time.Hour, sends[0].ttl)

	// Republished rows with the same request: nothing more.
	h.n.observe("s1", att)
	h.flush()
	// A restart (or upgrade) sweeps the same open request: still nothing.
	h.n = h.fresh()
	h.n.observe("s1", att)
	h.flush()
	assert.Len(t, h.push.sends(), 1, "a request is announced once, ever")
}

func TestWebNotify_RequestRaisedJustBeforeARestartIsStillAnnounced(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("phone")
	h.now = h.now.Add(time.Minute)
	h.raise("s1", "alpha", "look", "") // observed, but the daemon stops before the window ends
	h.n = h.fresh()
	h.n.observe("s1", h.rows["s1"].att) // the boot sweep
	h.flush()
	assert.Len(t, h.push.sends(), 1)
}

func TestWebNotify_RecordIsWrittenBeforeSending(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("phone")
	h.now = h.now.Add(time.Minute)
	att := h.raise("s1", "alpha", "look", "")
	h.push.onSend = func() {
		rec, ok := h.state().Notified["s1"]
		require.True(t, ok, "the request must be recorded before it is sent")
		assert.True(t, rec.SetAt.Equal(att.SetAt))
	}
	h.flush()
	require.Len(t, h.push.sends(), 1)
}

func TestWebNotify_RequestsOpenBeforeOptInAreNotNews(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("old")
	h.now = h.now.Add(time.Minute)
	h.raise("s1", "alpha", "look", "")
	h.now = h.now.Add(time.Second)
	h.device("new") // opts in while s1 is open
	h.flush()
	sends := h.push.sends()
	require.Len(t, sends, 1)
	assert.Equal(t, "https://push.example.net/old", sends[0].endpoint)
}

func TestWebNotify_AnsweredWithinTheWindowIsLeftOut(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("phone")
	h.now = h.now.Add(time.Minute)
	h.raise("s1", "alpha", "look", "")
	h.raise("s2", "beta", "also", "")
	h.clear("s1") // answered before the window closed
	h.flush()
	sends := h.push.sends()
	require.Len(t, sends, 1)
	assert.Equal(t, "s2", sends[0].payload.Session)

	h.raise("s3", "gamma", "x", "")
	h.rows["s3"] = webNotifyRow{title: "gamma"} // answered without a publish yet
	h.flush()
	assert.Len(t, h.push.sends(), 1, "nothing left open: nothing sent")
}

func TestWebNotify_SeveralInOneWindowBecomeOne(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("phone")
	h.now = h.now.Add(time.Minute)
	h.raise("s1", "alpha", "a", "")
	h.raise("s2", "beta", "b", "")
	h.flush()
	sends := h.push.sends()
	require.Len(t, sends, 1)
	p := sends[0].payload
	assert.Equal(t, "2 sessions need you", p.Title)
	assert.Empty(t, p.Session, "several sessions open the app, not one of them")
	assert.Contains(t, p.Body, "alpha")
	assert.Contains(t, p.Body, "beta")
	assert.Equal(t, 2, p.Badge)
}

func TestWebNotify_NewRequestOnTheSameSessionFires_EvenIfTheClockSteppedBack(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("phone")
	h.now = h.now.Add(10 * time.Minute)
	h.raise("s1", "alpha", "first", "")
	h.flush()
	h.now = h.now.Add(-5 * time.Minute) // the clock steps back
	h.raise("s1", "alpha", "second", "")
	h.now = h.now.Add(2 * time.Hour) // past the quiet period by any reading
	h.flush()
	sends := h.push.sends()
	require.Len(t, sends, 2)
	assert.Equal(t, "second", sends[1].payload.Body)
}

func TestWebNotify_AReStampedAutomaticRequestIsNotAnnouncedAgain(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("phone")
	h.now = h.now.Add(time.Minute)
	h.raise("s1", "alpha", "dialog: trust folder?", session.AttentionOriginDialogHold)
	h.flush()
	h.now = h.now.Add(5 * time.Minute)
	att := h.raise("s1", "alpha", "dialog: trust folder? (2)", session.AttentionOriginDialogHold)
	h.flush()
	assert.Len(t, h.push.sends(), 1)
	assert.True(t, h.state().Notified["s1"].SetAt.Equal(att.SetAt), "the record follows the new stamp")

	// Cleared, then raised again: a new request.
	h.clear("s1")
	h.flush()
	_, kept := h.state().Notified["s1"]
	assert.False(t, kept, "a session with no request has no record")
	h.now = h.now.Add(5 * time.Minute)
	h.raise("s1", "alpha", "dialog again", session.AttentionOriginDialogHold)
	h.flush()
	assert.Len(t, h.push.sends(), 2)
}

func TestWebNotify_OneNotificationPerSessionPerQuietPeriod(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("phone")
	h.now = h.now.Add(time.Minute)
	h.raise("s1", "alpha", "first", "")
	h.flush()
	h.now = h.now.Add(10 * time.Second)
	h.raise("s1", "alpha", "second", "")
	held := h.flush()
	assert.Len(t, h.push.sends(), 1, "held, not sent, inside the quiet period")
	assert.Equal(t, webNotifyQuiet-10*time.Second, held)
	h.now = h.now.Add(held)
	h.flush()
	sends := h.push.sends()
	require.Len(t, sends, 2, "sent once the quiet period ends")
	assert.Equal(t, "second", sends[1].payload.Body)
}

func TestWebNotify_GoneDeviceIsRemoved_RetriesHonourRetryAfter(t *testing.T) {
	orig := webNotifyBackoff
	webNotifyBackoff = time.Millisecond
	t.Cleanup(func() { webNotifyBackoff = orig })
	h := newNotifyHarness(t)
	h.device("flaky")
	h.device("gone")
	h.push.results = []webpush.Result{
		{Status: 503, Retry: true, Err: notifyErr("push service error")},
		{Status: 429, Retry: true, RetryAfter: 20 * time.Millisecond, Err: notifyErr("rate limited")},
		{Status: 201},
		{Status: 410, Gone: true, Err: notifyErr("rejected")},
	}
	warn := captureWarnings(t)
	info := captureInfo(t)
	h.now = h.now.Add(time.Minute)
	h.raise("s1", "alpha", "look", "")
	start := time.Now()
	h.flush()
	assert.GreaterOrEqual(t, time.Since(start), 20*time.Millisecond, "Retry-After is honoured")
	assert.Len(t, h.push.sends(), 4, "two retries for the flaky device, one try for the gone one")
	devices := h.state().Devices
	require.Len(t, devices, 1)
	assert.Equal(t, "https://push.example.net/flaky", devices[0].Endpoint)
	for _, logs := range []string{warn.String(), info.String()} {
		assert.NotContains(t, logs, "push.example.net", "an endpoint never reaches a log")
		assert.NotContains(t, logs, "BTBZMqHH6r4Tts7J_aSIgg", "a device key never reaches a log")
	}
	assert.Contains(t, info.String(), webpush.Subscription{Endpoint: "https://push.example.net/gone"}.Label())
}

type notifyErr string

func (e notifyErr) Error() string { return string(e) }

func TestWebNotify_PayloadIsClippedAndClean(t *testing.T) {
	long := strings.Repeat("é", 500) + "\x1b[31m"
	p := webNotifyPayloadFor([]webNotifyItem{{id: "s", title: "a\x07b\nc" + long, text: "line1\nline2 " + long}}, 3)
	var got webNotifyPayload
	require.NoError(t, json.Unmarshal(p, &got))
	assert.True(t, strings.HasPrefix(got.Title, "ab c"))
	assert.LessOrEqual(t, len([]rune(got.Title)), webNotifyTitleMax)
	assert.LessOrEqual(t, len([]rune(got.Body)), webNotifyBodyMax)
	assert.True(t, strings.HasPrefix(got.Body, "line1 line2"))
	assert.NotContains(t, got.Body+got.Title, "\x1b")
	assert.Less(t, len(p), webpush.MaxPlaintext/2, "well under 4 KB once encrypted")

	many := make([]webNotifyItem, 50)
	for i := range many {
		many[i] = webNotifyItem{id: "s", title: long}
	}
	assert.Less(t, len(webNotifyPayloadFor(many, 50)), webpush.MaxPlaintext/2)
}

func TestWebNotify_StateFileIsPrivate(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("phone")
	_, err := h.n.store.keys()
	require.NoError(t, err)
	info, err := os.Stat(h.path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	assert.NotEmpty(t, h.state().VAPIDKey)
}

func TestWebNotify_ObserveIsCheapAndBounded(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("phone")
	h.path = filepath.Join(t.TempDir(), "absent", "x.json") // observe never touches the store
	for i := 0; i < webNotifyMaxQueued+10; i++ {
		h.n.observe(strings.Repeat("x", i+1), &session.Attention{SetAt: h.now})
	}
	h.n.mu.Lock()
	defer h.n.mu.Unlock()
	assert.Len(t, h.n.pending, webNotifyMaxQueued)
}
