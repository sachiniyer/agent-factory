package daemon

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// Per-session editor origins for REMOTE viewers (W5.2, #5571).
//
// editor_origin.go partitions an editor's browser storage per session with a
// *.localhost label, which only works for a viewer on the daemon's own machine: a
// remote viewer's browser resolves *.localhost to ITS loopback. Behind a single
// front-door hostname the one thing left that separates browser origins is the
// PORT, so an operator declares a pool (network.tab_origin_ports) and each
// session's editor is served on its own port from that pool:
//
//	https://<front-door hostname>:<session's port>
//
// The allocation is persisted (editor-origin-ports.json beside editor-origin-secret)
// so a session keeps its port, and with it its IndexedDB, across daemon restarts.
// The daemon binds each allocated port on LOOPBACK ONLY; the operator exposes the
// same ports (tailscale serve --https=<port> 127.0.0.1:<port>), exactly as the
// main UI is exposed.
//
// THE CREDENTIAL. What sits behind a port is a code-server with auth disabled, i.e.
// a shell in the worktree, so network reachability is not a credential (settled
// decision 4 keeps the single operator token and puts tailnet identity out of
// scope). Each session has an in-memory KEY, accepted only as an HttpOnly cookie
// named for that session's port. A client obtains it only through
// POST /v1/editor-origin — behind the operator token — which returns a SINGLE-USE
// bootstrap URL on the editor's own origin: visiting it sets the cookie and
// redirects, so the key never lives on in a URL. Cookies are scoped by host and
// path, not port (RFC 6265 §8.5), so the cookie NAME carries the port and the
// handler compares against that port's session key alone: session A's key is
// refused on session B's origin. Keys die with the session's editor
// (stopVSCodeForInstance) and with the daemon; clients re-bootstrap.
const (
	editorPortStoreFile      = "editor-origin-ports.json"
	editorPortBootstrapPath  = "/_af/editor-bootstrap"
	editorPortProbePath      = "/_af/editor-probe"
	editorPortCookiePrefix   = "af_editor_" //nolint:gosec // cookie name prefix, not a credential
	editorPortBootstrapTTL   = 60 * time.Second
	editorPortMaxPendingBoot = 4
	// editorPortRebindWait bounds how long serveLocked retries a port this daemon
	// itself just released (#8932). It runs under e.mu, so it stays far under a
	// second; a probe of the fork window saw it clear within 50ms under load.
	editorPortRebindWait = 250 * time.Millisecond
	editorPortRebindStep = 5 * time.Millisecond
)

// errEditorPortsOff names the key that turns the feature on.
var errEditorPortsOff = errors.New("per-tab origins are off: set network.tab_origin_ports to a pool of loopback ports (for example 9100-9119) and expose them behind your front door (for example `tailscale serve --https=9100 127.0.0.1:9100`)")

type editorBootstrap struct {
	sessionID string
	expires   time.Time
}

type editorPortOrigins struct {
	mu     sync.Mutex
	alloc  map[string]int // session id -> port; mirrors the store file
	epochs map[int]string // port -> token minted when it was last assigned
	freed  map[int]int64  // port -> unix seconds it last lost its session
	// lastUsed is when each port last answered a request (unix ns, in memory).
	lastUsed map[int]int64
	// webServed marks every port that has ever served a web tab (#8816), which an
	// editor never takes (tabPortFor).
	webServed map[int]bool
	// framers is, per owner, the web UI origins that minted its bootstraps, most
	// recent first and at most maxFramersPerOwner: the only pages besides the port
	// itself that may frame it (frameAncestors). Persisted with the allocation, so
	// a pane still loads after a restart (#8915). invalidate drops them in memory
	// only; an owner that still holds its port gets the same origins back from the
	// store after a restart.
	framers map[string][]string
	loaded  bool
	servers map[int]*http.Server
	// released marks a port whose listener this daemon closed and has not bound
	// since: only such a port gets serveLocked's short EADDRINUSE retry (#8932).
	released map[int]bool
	keys     map[string]string
	// keyless is, per web tab owner, the key its keyless entry hands out (#8915).
	// Apart from keys, so it counts only while the install needs no token.
	keyless map[string]string
	boots   map[string]editorBootstrap
	now     func() time.Time
	// listen is a seam so tests need not bind a pool port.
	listen func(port int) (net.Listener, error)
}

func newEditorPortOrigins() *editorPortOrigins {
	return &editorPortOrigins{
		alloc:     map[string]int{},
		epochs:    map[int]string{},
		freed:     map[int]int64{},
		lastUsed:  map[int]int64{},
		webServed: map[int]bool{},
		framers:   map[string][]string{},
		servers:   map[int]*http.Server{},
		released:  map[int]bool{},
		keys:      map[string]string{},
		keyless:   map[string]string{},
		boots:     map[string]editorBootstrap{},
		now:       time.Now,
		listen: func(port int) (net.Listener, error) {
			return net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		},
	}
}

func editorPortStorePath() (string, error) {
	dir, err := config.GetConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, editorPortStoreFile), nil
}

type editorPortStoreDoc struct {
	Ports map[string]int `json:"ports"`
	// Epochs is a random token per port, replaced every time the port is handed to a
	// session. It is what lets a browser be told its origin-scoped storage belongs to
	// a previous owner (see bootstrapPage).
	Epochs map[string]string `json:"epochs,omitempty"`
	// Freed is when each port last lost its session (unix seconds), so reassignment
	// can prefer the port that has been idle longest.
	Freed map[string]int64 `json:"freed,omitempty"`
	// WebServed lists every port that has ever served a web tab (#8816): an editor
	// never takes one. Remembered for good, so a restart cannot forget a port a
	// still-open preview page might reach.
	WebServed []int `json:"web_served,omitempty"`
	// Framers is the web UI origins that may frame each owner's port (#8915),
	// validated on load by the rule allowFramer writes with. No key is stored.
	Framers map[string][]string `json:"framers,omitempty"`
}

// loadLocked reads the persisted allocation once. A missing file is empty.
func (e *editorPortOrigins) loadLocked() error {
	if e.loaded {
		return nil
	}
	path, err := editorPortStorePath()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		var doc editorPortStoreDoc
		if jerr := json.Unmarshal(data, &doc); jerr != nil {
			log.WarningLog.Printf("editor origin port store %s is unreadable (%v); reallocating", path, jerr)
		} else {
			if doc.Ports != nil {
				e.alloc = doc.Ports
			}
			for k, v := range doc.Epochs {
				if p, aerr := strconv.Atoi(k); aerr == nil {
					e.epochs[p] = v
				}
			}
			for k, v := range doc.Freed {
				if p, aerr := strconv.Atoi(k); aerr == nil {
					e.freed[p] = v
				}
			}
			for _, p := range doc.WebServed {
				e.webServed[p] = true
			}
			for owner, list := range doc.Framers {
				if _, ok := e.alloc[owner]; !ok {
					continue
				}
				if valid := validFramers(list); len(valid) > 0 {
					e.framers[owner] = valid
				}
			}
		}
	}
	// A web tab's port is web-served whatever the file says, so a store written by
	// an older binary cannot hand one to an editor.
	for owner, p := range e.alloc {
		if _, _, ok := parseWebTabPortOwner(owner); ok {
			e.webServed[p] = true
		}
	}
	e.loaded = true
	return nil
}

func (e *editorPortOrigins) saveLocked() error {
	path, err := editorPortStorePath()
	if err != nil {
		return err
	}
	if err := config.MkdirAllUnderAFHome(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	doc := editorPortStoreDoc{Ports: e.alloc, Epochs: map[string]string{}, Freed: map[string]int64{}}
	for p, v := range e.epochs {
		doc.Epochs[strconv.Itoa(p)] = v
	}
	for p, v := range e.freed {
		doc.Freed[strconv.Itoa(p)] = v
	}
	for p := range e.webServed {
		doc.WebServed = append(doc.WebServed, p)
	}
	slices.Sort(doc.WebServed)
	for owner, list := range e.framers {
		if _, ok := e.alloc[owner]; ok && len(list) > 0 {
			if doc.Framers == nil {
				doc.Framers = map[string][]string{}
			}
			doc.Framers[owner] = list
		}
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return config.WithFileLock(path, func() error {
		return config.AtomicWriteFileRefusingLink(path, append(data, '\n'), 0o600)
	})
}

// tabPortFor allocates (or returns the persisted) pool port for owner — a session
// id for its editor, or webTabPortOwner for a web tab (#8816) — and makes sure its
// loopback listener is up. When the pool is full it takes back one port whose
// owner is reclaimable (reclaimRank), and otherwise refuses with
// errTabPortsFull.
func (m *Manager) tabPortFor(cs *controlServer, owner string) (int, error) {
	pool, _, err := m.tabOriginPool()
	if err != nil {
		return 0, err
	}
	if len(pool) == 0 {
		return 0, errEditorPortsOff
	}
	e := m.editorPorts
	if e == nil {
		return 0, errEditorPortsOff
	}
	sessionID := owner
	// Resolved before taking e.mu: it takes m.mu, and nothing here may hold e.mu
	// across a manager lock.
	reclaimable := map[string]int{}
	untracked := m.untrackedRank()
	for id := range e.snapshotAlloc() {
		reclaimable[id] = m.reclaimRank(id, untracked)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.loadLocked(); err != nil {
		return 0, fmt.Errorf("load editor origin ports: %w", err)
	}
	inPool := map[int]bool{}
	for _, p := range pool {
		inPool[p] = true
	}
	_, _, isWeb := parseWebTabPortOwner(sessionID)
	port, ok := e.alloc[sessionID]
	if ok && !inPool[port] {
		ok = false // the pool moved; the old port is no longer ours to serve
		delete(e.alloc, sessionID)
	}
	if ok && !isWeb && e.webServed[port] {
		// An editor sitting on a port that has served a web tab, which only an
		// older binary could have arranged (it neither kept nor honoured the mark):
		// move it to a clean port rather than keep serving it there.
		ok = false
		delete(e.alloc, sessionID)
		e.freed[port] = e.now().Unix()
		e.dropServerLocked(port)
	}
	// A port another program holds is skipped (#8944): the owner moves to another
	// port, and with none left gets the bind error, which keeps the mirror.
	var bindErr error
	taken := map[int]bool{}
	if ok {
		if bindErr = e.serveLocked(cs, port); bindErr == nil {
			return port, nil
		}
		ok = false
		taken[port] = true
		delete(e.alloc, sessionID)
		e.freed[port] = e.now().Unix()
	}
	if !ok {
		used := map[int]bool{}
		for _, p := range e.alloc {
			used[p] = true
		}
		free := func() []int {
			var out []int
			for _, p := range pool {
				if !used[p] && !taken[p] {
					out = append(out, p)
				}
			}
			return out
		}
		// An editor never takes a port that has served a web tab (#8816). A
		// page of that former web tab may still be open in another window or a popup
		// it opened, and once this browser bootstraps the editor its requests would
		// carry the editor's key: untrusted preview script, same-origin with a shell
		// in the worktree. A web tab may take any port, and reuses one that has
		// already served a web tab, so previews do not spread over the ports editors
		// can still use. Web tab to web tab is the case this cannot close; see
		// docs/web.md.
		usable := func(p int) bool { return isWeb || !e.webServed[p] }
		var candidates, tainted []int
		for _, p := range free() {
			if usable(p) {
				candidates = append(candidates, p)
			} else {
				tainted = append(tainted, p)
			}
		}
		// A web tab reuses a port that served one, taking it back from a closed tab
		// if none is free, before it takes a clean port (#8972): otherwise every web
		// tab ever opened would use up one more port editors can never take.
		if isWeb && !slices.ContainsFunc(candidates, func(p int) bool { return e.webServed[p] }) {
			if v := e.webTabVictimLocked(reclaimable, inPool, sessionID, true, rankArchived); v != "" {
				candidates = append(candidates, e.takeBackLocked(v))
			}
		}
		if len(candidates) == 0 {
			// Full: take back ONE port whose owner is gone or archived.
			var victim string
			if isWeb {
				// Full: rankUnknown too, a web-served port before a clean one.
				if victim = e.webTabVictimLocked(reclaimable, inPool, sessionID, true, rankUnknown); victim == "" {
					victim = e.webTabVictimLocked(reclaimable, inPool, sessionID, false, rankUnknown)
				}
			} else {
				for id, p := range e.alloc {
					// Only a port of the CURRENT pool may be taken back. An owner still
					// holding a port from an earlier, wider pool is reclaimable too, but
					// handing out its port would bind one the operator no longer declared
					// (#8816, found by the web selftest).
					if reclaimable[id] == rankLive || id == sessionID || !inPool[p] {
						continue
					}
					if !usable(p) {
						// Reclaimable, but it served a web tab: an editor may not take it.
						tainted = append(tainted, p)
						continue
					}
					if victim == "" || p < e.alloc[victim] {
						victim = id
					}
				}
			}
			if victim != "" {
				candidates = []int{e.takeBackLocked(victim)}
			}
		}
		if len(candidates) == 0 {
			// tainted holds every port this editor could otherwise have had, free or
			// reclaimable. Saying "belongs to a live tab" then would be untrue.
			if len(tainted) > 0 {
				return 0, fmt.Errorf("%w: every port in network.tab_origin_ports that is free or could be taken back has served a web tab, and an editor never reuses one (a page of that tab could still be open); widen the pool (for example 9100-9139)", errTabPortsWebServed)
			}
			return 0, fmt.Errorf("%w: every port in network.tab_origin_ports (%d) belongs to a live tab; widen the pool (for example 9100-9139)", errTabPortsFull, len(pool))
		}
		// Least recently used first: a never-used port (no freed time) before one
		// freed long ago before one freed just now, so the longest-idle origin is
		// reused and the window in which a browser may still hold its old owner's
		// storage is as short as the pool allows. Pool order breaks ties. A web tab
		// first prefers a port that has already served one (above).
		better := func(p, q int) bool {
			if isWeb && e.webServed[p] != e.webServed[q] {
				return e.webServed[p]
			}
			return e.freed[p] < e.freed[q]
		}
		slices.SortStableFunc(candidates, func(p, q int) int {
			switch {
			case better(p, q):
				return -1
			case better(q, p):
				return 1
			}
			return 0
		})
		for _, p := range candidates {
			if bindErr = e.serveLocked(cs, p); bindErr != nil {
				continue
			}
			epoch, err := generateToken()
			if err != nil {
				e.dropServerLocked(p)
				return 0, err
			}
			e.alloc[sessionID] = p
			e.epochs[p] = epoch
			delete(e.freed, p)
			if isWeb {
				e.webServed[p] = true
			}
			if err := e.saveLocked(); err != nil {
				delete(e.alloc, sessionID)
				e.dropServerLocked(p)
				return 0, fmt.Errorf("persist editor origin port: %w", err)
			}
			return p, nil
		}
	}
	return 0, bindErr
}

func (e *editorPortOrigins) snapshotAlloc() map[string]int {
	e.mu.Lock()
	defer e.mu.Unlock()
	_ = e.loadLocked()
	out := make(map[string]int, len(e.alloc))
	for k, v := range e.alloc {
		out[k] = v
	}
	return out
}

func (e *editorPortOrigins) dropServerLocked(port int) {
	if srv := e.servers[port]; srv != nil {
		_ = srv.Close()
		delete(e.servers, port)
		e.released[port] = true
	}
}

func (e *editorPortOrigins) serveLocked(cs *controlServer, port int) error {
	if e.servers[port] != nil {
		return nil
	}
	ln, err := e.listen(port)
	// srv.Close closed our socket, but a child the daemon forked and that has not
	// reached exec yet still holds a copy of it for a moment, so the port reads
	// as in use (#8932). Only for a port we released ourselves, and only briefly:
	// a port another program holds is refused as before, at most this much later.
	// Nothing is served meanwhile; the copy dies at the child's exec.
	for deadline := time.Now().Add(editorPortRebindWait); err != nil && e.released[port] &&
		errors.Is(err, syscall.EADDRINUSE) && time.Now().Before(deadline); {
		time.Sleep(editorPortRebindStep)
		ln, err = e.listen(port)
	}
	delete(e.released, port) // one grace per release, so a held port fails fast next time
	if err != nil {
		return fmt.Errorf("bind editor origin port %d on loopback: %w", port, err)
	}
	srv := &http.Server{
		Handler:           editorPortServerHandler(cs, port, ln.Addr().String()),
		ReadHeaderTimeout: 10 * time.Second,
	}
	e.servers[port] = srv
	go func() { _ = srv.Serve(ln) }()
	return nil
}

// editorPortServerHandler is the whole handler a pool port's server runs. The
// Host guard (hostguard.go) is its outermost layer: a pool port serves a shell in
// the worktree, so it answers only Hosts that name this daemon — localhost and
// loopback IPs, the address the client reached, and network.allowed_hosts (the front-door name
// tailscale serve forwards, port and all). The allow-list is read per request,
// like the control listener's, so an edit needs no rebind.
func editorPortServerHandler(cs *controlServer, port int, boundAddr string) http.Handler {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cs.editorPortHandler(port, w, r) })
	return withHostGuard(inner, editorPortListenerLabel(port), config.ListenAddrHostName(boundAddr),
		func() []string { return editorPortAllowedHosts(cs) })
}

// editorPortAllowedHosts is network.allowed_hosts from the daemon's live config.
// A control server with no manager allows only this machine's own names.
func editorPortAllowedHosts(cs *controlServer) []string {
	if cs == nil || cs.manager == nil {
		return nil
	}
	if cfg := cs.manager.Config(); cfg != nil {
		return cfg.AllowedHosts
	}
	return nil
}

// sessionForPort is the reverse of the allocation.
func (e *editorPortOrigins) sessionForPort(port int) (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	// Read the persisted allocation first, so a port answers for its owner even
	// before anything in this daemon's lifetime has allocated.
	_ = e.loadLocked()
	for id, p := range e.alloc {
		if p == port {
			return id, true
		}
	}
	return "", false
}

// keyLocked returns the session's key, minting it on first use.
func (e *editorPortOrigins) keyLocked(sessionID string) (string, error) {
	return mintKeyLocked(e.keys, sessionID)
}

// mintKeyLocked returns keys[owner], minting it on first use.
func mintKeyLocked(keys map[string]string, owner string) (string, error) {
	if k := keys[owner]; k != "" {
		return k, nil
	}
	k, err := generateToken()
	if err != nil {
		return "", err
	}
	keys[owner] = k
	return k, nil
}

// mintBootstrap issues a single-use token for sessionID, bounded per session.
func (e *editorPortOrigins) mintBootstrap(sessionID string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, err := e.keyLocked(sessionID); err != nil {
		return "", err
	}
	now := e.now()
	pending := 0
	for tok, b := range e.boots {
		if now.After(b.expires) {
			delete(e.boots, tok)
		} else if b.sessionID == sessionID {
			pending++
		}
	}
	if pending >= editorPortMaxPendingBoot {
		for tok, b := range e.boots {
			if b.sessionID == sessionID {
				delete(e.boots, tok)
			}
		}
	}
	tok, err := generateToken()
	if err != nil {
		return "", err
	}
	e.boots[tok] = editorBootstrap{sessionID: sessionID, expires: now.Add(editorPortBootstrapTTL)}
	return tok, nil
}

// consumeBootstrap spends tok for sessionID: valid once, for that session only.
func (e *editorPortOrigins) consumeBootstrap(tok, sessionID string) (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	b, ok := e.boots[tok]
	if !ok {
		return "", false
	}
	delete(e.boots, tok) // spent whether or not it was valid for this port
	if e.now().After(b.expires) || b.sessionID != sessionID {
		return "", false
	}
	key := e.keys[sessionID]
	return key, key != ""
}

// invalidate withdraws every credential of a session whose editor is gone
// (archive, kill, restart of the editor).
func (e *editorPortOrigins) invalidate(sessionID string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.keys, sessionID)
	delete(e.keyless, sessionID)
	delete(e.framers, sessionID)
	for tok, b := range e.boots {
		if b.sessionID == sessionID {
			delete(e.boots, tok)
		}
	}
}

// keyMatchesAny reports whether any presented value (cookieValues) equals
// owner's stored key, or with keyless its keyless entry's key.
func (e *editorPortOrigins) keyMatchesAny(owner string, presented []string, keyless bool) bool {
	_, ok := e.keyIfPresented(owner, presented, keyless)
	return ok
}

// keyIfPresented returns owner's key when one of presented matches it. With
// keyless, the key its keyless entry handed out counts too (#8915).
func (e *editorPortOrigins) keyIfPresented(owner string, presented []string, keyless bool) (string, bool) {
	e.mu.Lock()
	key, free := e.keys[owner], e.keyless[owner]
	e.mu.Unlock()
	if anyMatches(key, presented) {
		return key, true
	}
	if keyless && anyMatches(free, presented) {
		return free, true
	}
	return "", false
}

// anyMatches reports whether any presented value equals want, comparing each in
// constant time. Empty never matches.
func anyMatches(want string, presented []string) bool {
	if want == "" {
		return false
	}
	ok := false
	for _, v := range presented {
		if v != "" && subtle.ConstantTimeCompare([]byte(want), []byte(v)) == 1 {
			ok = true
		}
	}
	return ok
}

// cookieValues is every value r carries for the cookie name, in the order sent.
//
// Not r.Cookie, which returns only the first: cookies are scoped by host, not
// port, so a page on another pool port can set a cookie of the SAME name with a
// longer Path, which the browser sends first ("cookie tossing", #8816).
// It cannot overwrite the real HttpOnly Path=/ cookie, so the real value is still
// in the list; accepting a match anywhere in it keeps a tossed value from locking
// an editor out or forcing its storage to be cleared on every open. Accepting any
// match is safe because keys and epochs are random: a page cannot plant one that
// matches.
func cookieValues(r *http.Request, name string) []string {
	var out []string
	for _, c := range r.Cookies() {
		if c.Name == name {
			out = append(out, c.Value)
		}
	}
	return out
}

func (e *editorPortOrigins) epochFor(port int) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.epochs[port]
}

func editorPortEpochCookieName(port int) string {
	return editorPortCookiePrefix + "epoch_" + strconv.Itoa(port)
}

func editorPortCookieName(port int) string { return editorPortCookiePrefix + strconv.Itoa(port) }

// editorPortHandler serves one pool port: only its session's editor, only to a
// request carrying that session's cookie (or spending its bootstrap token).
func (cs *controlServer) editorPortHandler(port int, w http.ResponseWriter, r *http.Request) {
	m := cs.manager
	if m == nil || m.editorPorts == nil {
		writeHTTPError(w, r, http.StatusServiceUnavailable, errors.New("daemon has no session manager"))
		return
	}
	// sid is the port's OWNER: a session id for an editor, or webTabPortOwner for
	// a web tab (#8816). Keys, bootstraps and epochs are all per owner.
	sid, ok := m.editorPorts.sessionForPort(port)
	if ok {
		m.editorPorts.touch(port)
	}
	// Every answer of a pool port, the daemon's own pages included, may be framed
	// only by itself and by the web UI addresses that minted this owner's
	// bootstrap (#8816): a page on a sibling port is the same SITE, so
	// SameSite=Strict sends it the key cookie, and without this it could frame a
	// signed-in editor and overlay it. Set before anything is written; a proxied
	// app's own CSP is added beside it by the proxy, and policies intersect.
	w.Header().Set("Content-Security-Policy", m.editorPorts.frameAncestors(sid))
	if !ok {
		writePoolPortExpired(w, 0, false)
		return
	}
	_, _, webTab := parseWebTabPortOwner(sid)
	if webTab {
		// A web tab's port is not cached by the browser (#8816): on a
		// plain-HTTP pool no script can clear the HTTP cache, so a reused port
		// would otherwise show the former tab's cached page, running as the new
		// owner. The proxy overrides the app's own caching the same way.
		w.Header().Set("Cache-Control", "no-store")
	}
	if d := poolPortCrossOriginRefusal(r, editorPortAllowedHosts(cs)); d != nil {
		refuseCrossSite(w, r, d)
		return
	}
	if r.URL.Path == editorPortProbePath && r.Method == http.MethodGet {
		// The probe proves the port is reachable AND that a cookie set on it comes
		// back (#8819): a browser that refuses cookies would complete a
		// bootstrap, never keep the key, and sit on the expired notice. The page
		// sets a throwaway cookie, asks again with ?c=1, and posts its message only
		// if the cookie was sent; otherwise the web UI keeps the mirror.
		if r.URL.Query().Get("c") == "1" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			if len(cookieValues(r, editorPortProbeCookieName(port))) > 0 {
				_, _ = io.WriteString(w, "1")
			} else {
				_, _ = io.WriteString(w, "0")
			}
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     editorPortProbeCookieName(port),
			Value:    "1",
			Path:     editorPortProbePath,
			HttpOnly: true,
			Secure:   requestIsHTTPS(r),
			SameSite: http.SameSiteStrictMode,
			MaxAge:   300,
		})
		writeEditorPortProbePage(w)
		return
	}
	keys := cookieValues(r, editorPortCookieName(port))
	// A web tab on an install that needs no token also enters without a key
	// (#8915); keyless is read per request, so turning the token on applies to the
	// next one.
	keyless := webTab && m.webTabNeedsNoToken()
	if r.URL.Path == editorPortBootstrapPath && r.Method == http.MethodGet {
		key, ok := m.editorPorts.consumeBootstrap(r.URL.Query().Get("t"), sid)
		if !ok {
			// A spent (or unknown) token, but the browser already holds this owner's
			// valid key for this port: a frame reloaded from the bootstrap URL it was
			// first pointed at, which is what a layout change does (re-inserting an
			// iframe reloads it from its src). Enter exactly as a first use would,
			// epoch check and next included (#8819). Without the key the URL
			// is worth nothing and is refused as before.
			key, ok = m.editorPorts.keyIfPresented(sid, keys, keyless)
			if !ok {
				if keyless {
					cs.enterWebTabKeyless(w, r, port, sid, bootstrapNext(r.URL.Query().Get("next")))
					return
				}
				writePoolPortExpired(w, http.StatusForbidden, webTab)
				return
			}
		}
		// A web tab enters at its target's own path (#8816); an editor at its root.
		next := "/"
		if webTab {
			next = bootstrapNext(r.URL.Query().Get("next"))
		}
		enterPoolPort(w, r, port, key, m.editorPorts.epochFor(port), next, webTab)
		return
	}
	if !m.editorPorts.keyMatchesAny(sid, keys, keyless) {
		if keyless {
			cs.enterWebTabKeyless(w, r, port, sid, bootstrapNext(r.URL.RequestURI()))
			return
		}
		writePoolPortExpired(w, http.StatusUnauthorized, webTab)
		return
	}
	if webTab {
		cs.serveWebTabPort(w, r, sid)
		return
	}
	// The key is only as good as the session behind it.
	inst := m.trackedStreamSession(sid)
	tabID, live := m.liveVSCodeTab(sid)
	if inst == nil || inst.GetLiveness() == session.LiveArchived || !live {
		m.editorPorts.invalidate(sid)
		writePoolPortExpired(w, 0, false)
		return
	}
	if stripAfCredentialQuery(w, r) {
		return
	}
	escaped := strings.TrimPrefix(r.URL.EscapedPath(), "/")
	rest, err := url.PathUnescape(escaped)
	if err != nil {
		writeHTTPError(w, r, http.StatusBadRequest, errors.New("invalid editor path"))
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

// editorPortProbeMessage is what the probe page posts to its parent: a fixed,
// secret-free string, so the signal is that it arrived at all.
const editorPortProbeMessage = "af-editor-origin-ok"

// writeEditorPortProbePage answers the browser's reachability probe (#6002). The
// daemon cannot tell whether the viewer can reach an allocated editor port (it may
// not be forwarded or exposed through `tailscale serve`), so the client frames this
// page before navigating. It is served before the key check — the viewer has no
// credential yet and the page carries nothing — and no-store so a stale yes cannot
// outlive the listener.
func writeEditorPortProbePage(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = io.WriteString(w, `<!doctype html><html><head><meta charset="utf-8"><title>af editor probe</title></head>`+
		`<body><script>fetch(location.pathname+"?c=1",{cache:"no-store",credentials:"same-origin"})`+
		`.then(function(r){return r.text();}).then(function(t){if(t==="1")parent.postMessage(`+
		strconv.Quote(editorPortProbeMessage)+`,"*");},function(){});</script></body></html>`)
}

// editorPortProbeCookieName is the throwaway cookie the probe round-trips. Its
// af_editor_ prefix keeps it from the upstream and from any dev server's
// Set-Cookie, like the key.
func editorPortProbeCookieName(port int) string {
	return editorPortCookiePrefix + "probe_" + strconv.Itoa(port)
}

// editorPortServe is the proxy core an authorized request reaches; a var so a test
// can observe that the gate admitted a request without starting a real editor.
var editorPortServe = func(cs *controlServer, w http.ResponseWriter, r *http.Request, route webTabRoute) {
	cs.serveWebTabRoute(w, r, route)
}

func writeEditorPortExpiredPage(w http.ResponseWriter) {
	writeTabNoticePage(w, "Editor address expired",
		"This editor needs a fresh session key — reload the af web UI to reopen it.", false)
}

type editorOriginResponse struct {
	Origin       string `json:"origin"`
	BootstrapURL string `json:"bootstrap_url"`
	Port         int    `json:"port"`
	// DefaultPool says the port is from the default pool (#8944), which nobody
	// exposed on purpose: a browser that cannot reach it stays on the mirror
	// without a notice asking to expose it.
	DefaultPool bool `json:"default_pool,omitempty"`
}

// editorOriginHandler answers POST /v1/editor-origin?session=<sid> on the control
// listener, behind the operator token like every control route. POST so a
// cross-origin no-cors GET cannot drive an allocation.
func (cs *controlServer) editorOriginHandler(w http.ResponseWriter, r *http.Request) {
	m := cs.manager
	if m == nil {
		writeHTTPError(w, r, http.StatusServiceUnavailable, errors.New("daemon has no session manager"))
		return
	}
	sid := r.URL.Query().Get("session")
	if sid == "" {
		writeHTTPError(w, r, http.StatusBadRequest, errors.New("/v1/editor-origin requires a non-empty session query param"))
		return
	}
	if inst := m.trackedStreamSession(sid); inst == nil || inst.GetLiveness() == session.LiveArchived {
		writeHTTPError(w, r, http.StatusNotFound, errors.New("no live session with that id"))
		return
	}
	if _, live := m.liveVSCodeTab(sid); !live {
		writeHTTPError(w, r, http.StatusConflict, errors.New("the session has no editor tab"))
		return
	}
	if mintFromIPv6Literal(r) {
		writeHTTPError(w, r, http.StatusConflict, errMintFromIPv6)
		return
	}
	// The default pool is for a web UI at a loopback address (#8944).
	var port int
	err := errEditorPortsOff
	if m.defaultPoolOffered(r) {
		port, err = m.tabPortFor(cs, sid)
	}
	if err != nil {
		status := http.StatusConflict
		if errors.Is(err, errEditorPortsOff) {
			status = http.StatusNotFound
		}
		writeHTTPError(w, r, status, err)
		return
	}
	m.editorPorts.allowFramer(sid, webUIOrigin(r))
	tok, err := m.editorPorts.mintBootstrap(sid)
	if err != nil {
		writeHTTPError(w, r, http.StatusInternalServerError, err)
		return
	}
	origin := poolPortOrigin(r, port)
	_, defaultPool, _ := m.tabOriginPool()
	w.Header().Set("Cache-Control", "no-store")
	writeHTTPSuccess(w, r, editorOriginResponse{
		Origin:       origin,
		BootstrapURL: origin + editorPortBootstrapPath + "?t=" + url.QueryEscape(tok),
		Port:         port,
		DefaultPool:  defaultPool,
	})
}

// editorPortClearScript removes every origin-scoped store a browser may hold for the
// origin, then enters the editor. It is the fallback for what Clear-Site-Data cannot
// do: that header is honoured only in a secure context, and this origin may be plain
// HTTP on a tailnet. Both run; either alone suffices where it works.
const editorPortClearScript = `(async function(){
var done=function(){location.replace(__AF_NEXT__);};
try{localStorage.clear();}catch(e){}
try{sessionStorage.clear();}catch(e){}
try{
 if(navigator.serviceWorker){var rs=await navigator.serviceWorker.getRegistrations();await Promise.all(rs.map(function(r){return r.unregister();}));}
}catch(e){}
try{
 if(window.caches){var ks=await caches.keys();await Promise.all(ks.map(function(k){return caches.delete(k);}));}
}catch(e){}
try{
 if(indexedDB&&indexedDB.databases){var dbs=await indexedDB.databases();await Promise.all(dbs.map(function(d){return new Promise(function(res){var q=indexedDB.deleteDatabase(d.name);q.onsuccess=q.onerror=q.onblocked=function(){res();};});}));}
}catch(e){}
done();
})();`

// writeEditorPortClearPage answers a bootstrap whose browser may hold a previous
// owner's storage for this origin: it clears it (Clear-Site-Data where the browser
// honours it, the script everywhere) and then enters the editor. The cookies were
// set on this same response and survive: "cookies" is deliberately not in the header.
func writeEditorPortClearPage(w http.ResponseWriter, webTab bool, next string) {
	what := "editor"
	if webTab {
		what = "web tab"
	}
	// next is a validated same-origin path (bootstrapNext). json.Marshal escapes
	// <, > and & so it cannot close the script element it is placed in.
	quoted, err := json.Marshal(next)
	if err != nil {
		quoted = []byte(`"/"`)
	}
	script := strings.Replace(editorPortClearScript, "__AF_NEXT__", string(quoted), 1)
	w.Header().Set("Clear-Site-Data", `"cache", "storage"`)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>Opening %s…</title>`+
		`<noscript><meta http-equiv="refresh" content="0;url=%s"></noscript>`+
		`<p>Opening %s…</p><script>%s</script>`, what, html.EscapeString(next), what, script)
}

// enterPoolPort is the bootstrap's entry, once the browser has earned key: the key
// and epoch cookies, then next, through the clear page when the browser's storage
// for this origin may belong to a previous owner of the port. The keyless entry
// of a web tab (#8915) runs the same steps.
func enterPoolPort(w http.ResponseWriter, r *http.Request, port int, key, epoch, next string, webTab bool) {
	secure := requestIsHTTPS(r)
	http.SetCookie(w, &http.Cookie{
		Name:     editorPortCookieName(port),
		Value:    key,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   30 * 24 * 3600,
	})
	// The epoch cookie records which owner of this port the browser's storage
	// belongs to. Long-lived on purpose: expiring it would clear a session's own
	// editor state for nothing.
	http.SetCookie(w, &http.Cookie{
		Name:     editorPortEpochCookieName(port),
		Value:    epoch,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   400 * 24 * 3600,
	})
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if anyMatches(epoch, cookieValues(r, editorPortEpochCookieName(port))) {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	// First visit, or this port has been reassigned since: whatever this browser
	// holds for the origin belongs to a previous session's editor (or to nobody),
	// and the new session's editor must not inherit it.
	writeEditorPortClearPage(w, webTab, next)
}
