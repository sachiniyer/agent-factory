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
	results map[string][]webpush.Result // per endpoint, in order; then 201
	onSend  func()
	// hang makes a device's push service never answer: the send waits for its
	// context, as a real one waits for the timeout or the daemon's stop.
	hang map[string]bool
}

type fakePushSend struct {
	endpoint string
	payload  webNotifyPayload
	ttl      time.Duration
}

func (f *fakePush) Send(ctx context.Context, sub webpush.Subscription, payload []byte, ttl time.Duration) webpush.Result {
	if f.onSend != nil {
		f.onSend()
	}
	f.mu.Lock()
	if f.hang[sub.Endpoint] {
		f.mu.Unlock()
		<-ctx.Done()
		f.mu.Lock()
		f.sent = append(f.sent, fakePushSend{endpoint: sub.Endpoint})
		f.mu.Unlock()
		return webpush.Result{Retry: true, Err: notifyErr("timeout")}
	}
	defer f.mu.Unlock()
	var p webNotifyPayload
	_ = json.Unmarshal(payload, &p)
	f.sent = append(f.sent, fakePushSend{endpoint: sub.Endpoint, payload: p, ttl: ttl})
	if rs := f.results[sub.Endpoint]; len(rs) > 0 {
		f.results[sub.Endpoint] = rs[1:]
		return rs[0]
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
	t      *testing.T
	n      *webNotifier
	push   *fakePush
	now    time.Time
	rows   map[string]webNotifyRow
	rowsMu sync.Mutex // delivery goroutines read rows
	path   string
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
	n.lookup = func(id string) (webNotifyRow, bool) {
		h.rowsMu.Lock()
		defer h.rowsMu.Unlock()
		r, ok := h.rows[id]
		return r, ok
	}
	n.badge = func() int {
		h.rowsMu.Lock()
		defer h.rowsMu.Unlock()
		c := 0
		for _, r := range h.rows {
			if r.att != nil {
				c++
			}
		}
		return c
	}
	n.sender = func() (webNotifySender, error) { return h.push, nil }
	_, err := n.load()
	require.NoError(h.t, err)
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
	h.rowsMu.Lock()
	h.rows[id] = webNotifyRow{title: title, att: att}
	h.rowsMu.Unlock()
	h.n.observe(id, att)
	return att
}

func (h *notifyHarness) clear(id string) {
	h.rowsMu.Lock()
	r := h.rows[id]
	r.att = nil
	h.rows[id] = r
	h.rowsMu.Unlock()
	h.n.observe(id, nil)
}

// flush runs one window's flush and waits for its deliveries, which run on
// their own goroutines.
func (h *notifyHarness) flush() time.Duration {
	held := h.n.flush(make(chan struct{}))
	h.n.sends.Wait()
	return held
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
	h.push.results = map[string][]webpush.Result{
		"https://push.example.net/flaky": {
			{Status: 503, Retry: true, Err: notifyErr("push service error")},
			{Status: 429, Retry: true, RetryAfter: 20 * time.Millisecond, Err: notifyErr("rate limited")},
			{Status: 201},
		},
		"https://push.example.net/gone": {{Status: 410, Gone: true, Err: notifyErr("rejected")}},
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
	_, err := h.n.keys()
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

// TestWebNotify_SendsEndWhenTheDaemonStops: a push service that never answers
// does not hold the daemon's shutdown.
func TestWebNotify_SendsEndWhenTheDaemonStops(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("hung")
	h.push.hang = map[string]bool{"https://push.example.net/hung": true}
	h.now = h.now.Add(time.Minute)
	h.raise("s1", "alpha", "look", "")
	stop := make(chan struct{})
	h.n.flush(stop)
	close(stop)
	done := make(chan struct{})
	go func() { h.n.sends.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a hung send outlived the daemon's stop")
	}
	assert.Len(t, h.push.sends(), 1, "stopped: no retry")
}

// TestWebNotify_AnUnreachableDeviceDelaysNoOne: the phone hears at once while
// the tablet's push service hangs, and the next request is not held up.
func TestWebNotify_AnUnreachableDeviceDelaysNoOne(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("tablet")
	h.device("phone")
	h.push.hang = map[string]bool{"https://push.example.net/tablet": true}
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop); h.n.sends.Wait() })
	sentTo := func(endpoint string, n int) func() bool {
		return func() bool {
			c := 0
			for _, s := range h.push.sends() {
				if s.endpoint == endpoint {
					c++
				}
			}
			return c >= n
		}
	}
	h.now = h.now.Add(time.Minute)
	h.raise("s1", "alpha", "first", "")
	start := time.Now()
	h.n.flush(stop)
	assert.Less(t, time.Since(start), time.Second, "flush hands sends off; it does not wait for them")
	require.Eventually(t, sentTo("https://push.example.net/phone", 1), 2*time.Second, 10*time.Millisecond)

	h.raise("s2", "beta", "second", "")
	h.n.flush(stop)
	require.Eventually(t, sentTo("https://push.example.net/phone", 2), 2*time.Second, 10*time.Millisecond,
		"a later request is not held up behind the hung device")
}

// TestWebNotify_NoRetryOnceAnswered: a request answered while a retry waits
// is not sent late.
func TestWebNotify_NoRetryOnceAnswered(t *testing.T) {
	orig := webNotifyBackoff
	webNotifyBackoff = time.Millisecond
	t.Cleanup(func() { webNotifyBackoff = orig })
	h := newNotifyHarness(t)
	h.device("phone")
	h.push.results = map[string][]webpush.Result{"https://push.example.net/phone": {{Status: 503, Retry: true, Err: notifyErr("push service error")}}}
	h.now = h.now.Add(time.Minute)
	h.raise("s1", "alpha", "look", "")
	h.push.onSend = func() { h.rowsMu.Lock(); r := h.rows["s1"]; r.att = nil; h.rows["s1"] = r; h.rowsMu.Unlock() }
	h.flush()
	assert.Len(t, h.push.sends(), 1, "answered before the retry: no second attempt")
}

// TestWebNotify_UnreadableStateNamesTheFileAndRecovers: the log and the
// route say which file; a subscribe after the repair works without a restart.
func TestWebNotify_UnreadableStateNamesTheFileAndRecovers(t *testing.T) {
	h := newNotifyHarness(t)
	require.NoError(t, os.WriteFile(h.path, []byte("{not json"), 0o600))
	n := newWebNotifier(&webNotifyStore{path: h.path})
	n.now = func() time.Time { return h.now }
	_, err := n.load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), h.path)
	assert.NotContains(t, err.Error(), "not json", "never the content")

	sub := webpush.Subscription{Endpoint: "https://push.example.net/phone", P256dh: testP256dh, Auth: testAuth}
	err = n.subscribe(sub)
	require.Error(t, err)
	assert.Contains(t, err.Error(), h.path)

	require.NoError(t, os.Remove(h.path)) // the repair
	require.NoError(t, n.subscribe(sub))
	n.mu.Lock()
	defer n.mu.Unlock()
	assert.True(t, n.active && n.loaded)
}

// TestWebNotify_UnparseableKeyDropsTheDevices: a new key makes every old
// subscription useless, so they go with it.
func TestWebNotify_UnparseableKeyDropsTheDevices(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("phone")
	require.NoError(t, h.n.store.locked(func(st *webNotifyState) (bool, error) {
		st.VAPIDKey = "AA"
		return true, nil
	}))
	keys, err := h.n.keys()
	require.NoError(t, err)
	require.NotNil(t, keys)
	st := h.state()
	assert.Empty(t, st.Devices)
	assert.NotEqual(t, "AA", st.VAPIDKey)
	h.n.mu.Lock()
	assert.False(t, h.n.active)
	h.n.mu.Unlock()
}

// TestWebNotify_ARepublishDuringTheWriteIsNotAnnouncedAgain: a status update
// republishes the row while the record is being written; the request is
// already marked notified, so it is not queued a second time.
func TestWebNotify_ARepublishDuringTheWriteIsNotAnnouncedAgain(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("phone")
	h.now = h.now.Add(time.Minute)
	att := h.raise("s1", "alpha", "look", "")
	h.n.store.duringWrite = func() { h.n.observe("s1", att) }
	h.flush()
	h.n.store.duringWrite = nil
	h.now = h.now.Add(time.Hour)
	h.flush()
	assert.Len(t, h.push.sends(), 1)
}

// TestWebNotify_AClearDuringTheWriteIsNotUndone: an automatic request is
// re-stamped, then cleared while that stamp is being written; the next
// automatic request is new and is announced, not taken for the old one.
func TestWebNotify_AClearDuringTheWriteIsNotUndone(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("phone")
	h.now = h.now.Add(time.Minute)
	h.raise("s1", "alpha", "dialog", session.AttentionOriginDialogHold)
	h.flush()
	h.now = h.now.Add(5 * time.Minute)
	h.raise("s1", "alpha", "dialog (2)", session.AttentionOriginDialogHold) // re-stamp: silent
	h.n.store.duringWrite = func() { h.clear("s1") }
	h.flush()
	h.n.store.duringWrite = nil
	h.now = h.now.Add(5 * time.Minute)
	h.raise("s1", "alpha", "a new dialog", session.AttentionOriginDialogHold)
	h.flush()
	sends := h.push.sends()
	require.Len(t, sends, 2, "after a clear, the next automatic request is news")
	assert.Equal(t, "a new dialog", sends[1].payload.Body)
}

// TestWebNotify_AFailedWriteRollsBack: nothing is sent, and the request is
// announced once the record can be written.
func TestWebNotify_AFailedWriteRollsBack(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("phone")
	h.now = h.now.Add(time.Minute)
	att := h.raise("s1", "alpha", "look", "")
	good := h.n.store.path
	h.n.store.path = filepath.Join(h.path, "not-a-dir", "x.json") // the state file is not a directory
	h.flush()
	assert.Empty(t, h.push.sends())
	h.n.mu.Lock()
	_, marked := h.n.notified["s1"]
	h.n.mu.Unlock()
	assert.False(t, marked, "an unrecorded request is not marked")
	h.n.store.path = good
	h.n.observe("s1", att) // the next republish
	h.flush()
	assert.Len(t, h.push.sends(), 1)
}

// TestWebNotify_ARemovalNeverTurnsOffANewerSubscribe: a subscribe that waits
// on the store's lock while a gone device is being removed must leave
// notifications on. The device count is mirrored under that lock by every
// writer, so the later writer's count is the one that stays.
func TestWebNotify_ARemovalNeverTurnsOffANewerSubscribe(t *testing.T) {
	for i := 0; i < 20; i++ {
		h := newNotifyHarness(t)
		gone := h.device("gone")
		next := webpush.Subscription{Endpoint: "https://push.example.net/next", P256dh: gone.P256dh, Auth: gone.Auth}
		done := make(chan error, 1)
		h.n.store.duringWrite = func() {
			h.n.store.duringWrite = nil
			go func() { done <- h.n.subscribe(next) }()
		}
		h.n.removeDevice(gone.Endpoint)
		require.NoError(t, <-done)
		h.n.mu.Lock()
		active := h.n.active
		h.n.mu.Unlock()
		require.True(t, active, "iteration %d: a device is subscribed", i)
	}
}
