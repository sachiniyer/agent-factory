package daemon

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/sachiniyer/agent-factory/internal/webpush"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// Web notifications (#8796): a phone that opted in hears when a session
// starts to need the user. observe sees every published row; the worker
// coalesces, rechecks, records and sends, off every lock and the poll loop.
var (
	webNotifyWindow      = 3 * time.Second  // requests this close become one notification
	webNotifyQuiet       = time.Minute      // one notification per session per this long
	webNotifyTTL         = 4 * time.Hour    // how long a push service keeps an undelivered one
	webNotifyRetryCap    = 60 * time.Second // the longest Retry-After honoured
	webNotifyRetries     = 2                // attempts after the first, per device
	webNotifyBackoff     = 2 * time.Second  // the wait before a retry with no Retry-After
	webNotifyMaxInFlight = 64               // delivery goroutines at once
	webNotifyMaxQueued   = 256              // sessions waiting for the window at once
	webNotifyTitleMax    = 80               // runes
	webNotifyBodyMax     = 240              // runes
)

// webNotifySender delivers one payload to one device. Production is a
// webpush.Client; tests substitute a fake push service.
type webNotifySender interface {
	Send(ctx context.Context, sub webpush.Subscription, payload []byte, ttl time.Duration) webpush.Result
}

// webNotifyRow is what the worker reads back about a session before sending.
type webNotifyRow struct {
	title string
	att   *session.Attention
}

type webNotifier struct {
	store *webNotifyStore
	// lookup reads a session's current title and request; badge counts the
	// sessions that need the user. Both take the Manager's lock briefly and
	// are only ever called from the worker, never while sending.
	lookup func(id string) (webNotifyRow, bool)
	badge  func() int
	// sender builds the delivery client; nil until a device opts in.
	sender func() (webNotifySender, error)

	mu       sync.Mutex
	active   bool                   // a device has opted in
	loaded   bool                   // the persisted record is in memory
	notified map[string]webNotified // mirror of the persisted record
	pending  map[string]webNotified // requests waiting for the window
	lastSent map[string]time.Time   // per-session quiet period
	pruned   map[string]bool        // record entries to drop at the next write
	wake     chan struct{}
	sends    sync.WaitGroup // delivery goroutines, joined by run at shutdown
	inFlight int
	stop     <-chan struct{} // the daemon's, once the worker starts
	now      func() time.Time
}

func newWebNotifier(store *webNotifyStore) *webNotifier {
	return &webNotifier{
		store:    store,
		notified: map[string]webNotified{},
		pending:  map[string]webNotified{},
		lastSent: map[string]time.Time{},
		pruned:   map[string]bool{},
		wake:     make(chan struct{}, 1),
		now:      time.Now,
	}
}

// automaticOrigin reports whether a request is raised by af rather than the
// agent or a question: a re-stamp of one of these, with no clear between, is
// the same request and is not announced again.
func automaticOrigin(origin string) bool {
	return origin == session.AttentionOriginDialogHold || origin == session.AttentionOriginTaskMail ||
		origin == session.AttentionOriginSwapUndelivered
}

// observe is called for every published session row. It does no I/O, takes
// only n.mu, and never blocks: whatever lock its caller holds is safe.
func (n *webNotifier) observe(id string, att *session.Attention) {
	if n == nil || id == "" {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.active {
		return
	}
	if att == nil {
		delete(n.pending, id)
		if _, ok := n.notified[id]; ok {
			delete(n.notified, id)
			n.pruned[id] = true
		}
		return
	}
	req := webNotified{SetAt: att.SetAt, Origin: att.Origin}
	if prev, ok := n.notified[id]; ok {
		// "Different", not "later": a clock that stepped back must not
		// silence a session.
		if prev.SetAt.Equal(req.SetAt) {
			return
		}
		if automaticOrigin(req.Origin) && prev.Origin == req.Origin {
			n.notified[id] = req // the same automatic request, re-stamped
			delete(n.pruned, id)
			n.pending[id] = webNotified{} // persist the new stamp, announce nothing
			n.signal()
			return
		}
	}
	if p, ok := n.pending[id]; ok && p.SetAt.Equal(req.SetAt) {
		return
	}
	if _, ok := n.pending[id]; !ok && len(n.pending) >= webNotifyMaxQueued {
		log.WarningLog.Printf("web notifications: %d sessions already waiting; one request is not announced", len(n.pending))
		return
	}
	n.pending[id] = req
	n.signal()
}

func (n *webNotifier) signal() {
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

// setActive is called with the device count whenever it may have changed.
func (n *webNotifier) setActive(devices int) {
	n.mu.Lock()
	// Never on before the record is loaded: observe would then judge requests
	// against an empty record and announce ones already announced.
	n.active = devices > 0 && n.loaded
	if !n.active {
		n.pending = map[string]webNotified{}
	}
	n.mu.Unlock()
}

// run is the worker: wait for a request, let the window gather others, then
// flush. It exits when stop closes.
func (n *webNotifier) run(stop <-chan struct{}) {
	defer n.sends.Wait()       // every send's context ends with stop, so this is prompt
	var later <-chan time.Time // a session's quiet period ending
	for {
		select {
		case <-stop:
			return
		case <-n.wake:
		case <-later:
			later = nil
		}
		select {
		case <-stop:
			return
		case <-time.After(webNotifyWindow):
		}
		if next := n.flush(stop); next > 0 {
			later = time.After(next)
		}
	}
}

// webNotifyItem is one request in a notification.
type webNotifyItem struct {
	id    string
	title string
	text  string
	setAt time.Time
}

// flush announces what is still open, recording it before sending. It returns
// how long until a held-back session may be announced, or 0.
func (n *webNotifier) flush(stop <-chan struct{}) time.Duration {
	now := n.now()
	n.mu.Lock()
	var held time.Duration
	// Taken requests are marked notified here, under the lock that takes them,
	// so a republish or a clear observed while the record is being written is
	// judged against the truth: a republish is not queued again, and a clear
	// is not undone by a write that finishes after it. prev holds what to put
	// back if the write fails.
	take := map[string]webNotified{}
	silent := map[string]webNotified{}
	type before struct {
		rec webNotified
		had bool
	}
	prev := map[string]before{}
	for id, req := range n.pending {
		if last, ok := n.lastSent[id]; ok && !req.SetAt.IsZero() && now.Sub(last) < webNotifyQuiet {
			if wait := webNotifyQuiet - now.Sub(last); held == 0 || wait < held {
				held = wait
			}
			continue
		}
		delete(n.pending, id)
		if req.SetAt.IsZero() {
			// A re-stamped automatic request: observe already moved the
			// record; persist what it holds now, if anything.
			if rec, ok := n.notified[id]; ok {
				silent[id] = rec
			}
			continue
		}
		rec, had := n.notified[id]
		prev[id] = before{rec, had}
		n.notified[id] = req
		take[id] = req
	}
	pruned := n.pruned
	n.pruned = map[string]bool{}
	n.mu.Unlock()
	if len(take) == 0 && len(silent) == 0 && len(pruned) == 0 {
		return held
	}
	// putBack undoes a mark that is still ours: an entry observe has since
	// changed or removed belongs to observe.
	putBack := func(id string) {
		if cur, ok := n.notified[id]; !ok || !cur.SetAt.Equal(take[id].SetAt) || cur.Origin != take[id].Origin {
			return
		}
		if p := prev[id]; p.had {
			n.notified[id] = p.rec
		} else {
			delete(n.notified, id)
		}
	}

	// Recheck: leave out what was answered or replaced within the window.
	var items []webNotifyItem
	var gone []string
	for id, req := range take {
		row, ok := n.lookup(id)
		if !ok || row.att == nil || !row.att.SetAt.Equal(req.SetAt) {
			gone = append(gone, id)
			continue
		}
		items = append(items, webNotifyItem{id: id, title: row.title, text: row.att.Reason, setAt: req.SetAt})
	}
	if len(gone) > 0 {
		n.mu.Lock()
		for _, id := range gone {
			putBack(id)
		}
		n.mu.Unlock()
	}

	// Record before sending: a crash in between costs one notification, never
	// a repeat. The same write prunes sessions gone or no longer waiting.
	var devices []webNotifyDevice
	err := n.store.locked(func(st *webNotifyState) (bool, error) {
		if st.Notified == nil {
			st.Notified = map[string]webNotified{}
		}
		for id := range pruned {
			delete(st.Notified, id)
		}
		for id, rec := range silent {
			st.Notified[id] = rec
		}
		for _, it := range items {
			st.Notified[it.id] = take[it.id]
		}
		devices = append(devices, st.Devices...)
		return len(pruned)+len(silent)+len(items) > 0, nil
	})
	n.mu.Lock()
	if err != nil {
		for _, it := range items {
			putBack(it.id)
		}
		for id := range pruned {
			if _, back := n.notified[id]; !back {
				n.pruned[id] = true // retried with the next write
			}
		}
		n.mu.Unlock()
		log.WarningLog.Printf("web notifications: %v; %d request(s) not announced", err, len(items))
		return held
	}
	for _, it := range items {
		n.lastSent[it.id] = now
	}
	n.mu.Unlock()
	if len(items) == 0 || len(devices) == 0 {
		return held
	}

	sender, err := n.sender()
	if err != nil {
		log.WarningLog.Printf("web notifications: %v", err)
		return held
	}
	badge := n.badge()
	// Requests still open, rechecked before any retry: a notification that
	// arrives after the answer is worse than none.
	stillOpen := func(of []webNotifyItem) func() bool {
		return func() bool {
			for _, it := range of {
				if row, ok := n.lookup(it.id); ok && row.att != nil && row.att.SetAt.Equal(it.setAt) {
					return true
				}
			}
			return false
		}
	}
	for _, dev := range devices {
		// A request already open when this device opted in is not its news.
		var mine []webNotifyItem
		for _, it := range items {
			if it.setAt.After(dev.CreatedAt) {
				mine = append(mine, it)
			}
		}
		if len(mine) == 0 {
			continue
		}
		// Each device on its own goroutine: an unreachable one delays neither
		// the others nor the next request. run joins them at shutdown.
		if !n.startSend() {
			log.WarningLog.Printf("web notifications: %d sends already in flight; %s is skipped this time", webNotifyMaxInFlight, dev.Label())
			continue
		}
		go func(dev webNotifyDevice, payload []byte, open func() bool) {
			defer n.sends.Done()
			n.deliver(sender, dev, payload, stop, open)
		}(dev, webNotifyPayloadFor(mine, badge), stillOpen(mine))
	}
	return held
}

// startSend reserves a slot for one delivery goroutine, or reports none free.
func (n *webNotifier) startSend() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.inFlight >= webNotifyMaxInFlight {
		return false
	}
	n.inFlight++
	n.sends.Add(1)
	return true
}

func (n *webNotifier) endSend() {
	n.mu.Lock()
	n.inFlight--
	n.mu.Unlock()
}

// deliver sends with the bounded retries, honouring Retry-After, and drops a
// device the push service says is gone. It logs the device's label only.
func (n *webNotifier) deliver(sender webNotifySender, dev webNotifyDevice, payload []byte, stop <-chan struct{}, open func() bool) webpush.Result {
	defer n.endSend()
	return n.deliverTries(sender, dev, payload, stop, webNotifyRetries, open)
}

// deliverOnce is the test notification: one attempt, no retry.
func (n *webNotifier) deliverOnce(sender webNotifySender, dev webNotifyDevice, payload []byte, stop <-chan struct{}) webpush.Result {
	return n.deliverTries(sender, dev, payload, stop, 0, nil)
}

// webNotifyStopContext is cancelled when stop closes, so a hung push service never
// holds the daemon's shutdown.
func webNotifyStopContext(stop <-chan struct{}) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	if stop != nil {
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	return ctx, cancel
}

func (n *webNotifier) deliverTries(sender webNotifySender, dev webNotifyDevice, payload []byte, stop <-chan struct{}, retries int, open func() bool) webpush.Result {
	base, cancelBase := webNotifyStopContext(stop)
	defer cancelBase()
	var res webpush.Result
	for attempt := 0; attempt <= retries; attempt++ {
		if attempt > 0 && open != nil && !open() {
			return res // answered while we waited: say nothing
		}
		ctx, cancel := context.WithTimeout(base, webpush.SendTimeout)
		res = sender.Send(ctx, dev.Subscription, payload, webNotifyTTL)
		cancel()
		if res.Err == nil || !res.Retry || attempt == retries || base.Err() != nil {
			break
		}
		wait := res.RetryAfter
		if wait <= 0 {
			wait = time.Duration(attempt+1) * webNotifyBackoff
		}
		if wait > webNotifyRetryCap {
			wait = webNotifyRetryCap
		}
		select {
		case <-base.Done():
			return res
		case <-time.After(wait):
		}
	}
	switch {
	case res.Gone:
		log.InfoLog.Printf("web notifications: %s is no longer subscribed; removing it", dev.Label())
		n.removeDevice(dev.Endpoint)
	case res.Err != nil:
		log.WarningLog.Printf("web notifications: %s: %v", dev.Label(), res.Err)
	}
	return res
}

func (n *webNotifier) removeDevice(endpoint string) {
	_ = n.store.lockedThen(func(st *webNotifyState) (bool, error) {
		kept := st.Devices[:0]
		for _, d := range st.Devices {
			if d.Endpoint != endpoint {
				kept = append(kept, d)
			}
		}
		changed := len(kept) != len(st.Devices)
		st.Devices = kept
		return changed, nil
	}, func(st *webNotifyState) { n.setActive(len(st.Devices)) })
}

// webNotifyPayload is what the service worker receives, decrypted. Session is
// an id: the worker builds a same-origin path from it, never a URL from here.
type webNotifyPayload struct {
	V       int    `json:"v"`
	Session string `json:"session,omitempty"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	Badge   int    `json:"badge"`
	Test    bool   `json:"test,omitempty"`
}

func webNotifyPayloadFor(items []webNotifyItem, badge int) []byte {
	p := webNotifyPayload{V: 1, Badge: badge}
	if len(items) == 1 {
		p.Session = items[0].id
		p.Title = clipNotifyText(items[0].title, webNotifyTitleMax)
		p.Body = clipNotifyText(items[0].text, webNotifyBodyMax)
		if p.Body == "" {
			p.Body = "Needs your attention"
		}
	} else {
		p.Title = clipNotifyText(strconv.Itoa(len(items))+" sessions need you", webNotifyTitleMax)
		titles := make([]string, 0, len(items))
		for _, it := range items {
			titles = append(titles, it.title)
		}
		p.Body = clipNotifyText(strings.Join(titles, " · "), webNotifyBodyMax)
	}
	return mustJSON(p)
}

func mustJSON(v any) []byte {
	out, _ := json.Marshal(v)
	return out
}

// clipNotifyText strips control characters (a newline becomes a space) and
// cuts to max runes, with an ellipsis when cut. The result stays far under
// the 4 KB a push message may carry once encrypted.
func clipNotifyText(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			if r == '\n' || r == '\t' || r == '\r' {
				return ' '
			}
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return strings.TrimSpace(string(r[:max-1])) + "…"
	}
	return s
}
