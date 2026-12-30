package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/peercred"
	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/internal/sockpath"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// The daemon-hosted HTTP/JSON server (#1029 PR 4) makes HTTP just another thin
// client of the same daemon core the net/rpc control socket already exposes
// (#960). It runs INSIDE the daemon, holds the *Manager directly through a
// controlServer, and every route is a uniform 1:1 mirror of an RPC:
//
//	POST /v1/<Method>   JSON body = the RPC request struct
//	                    response  = the shared {data,error} envelope wrapping
//	                                the RPC response struct
//	GET  /v1/health     lifecycle-health alias for Ping
//
// Each route decodes the request body into the EXACT SAME request struct the
// net/rpc handler uses and calls the SAME (*controlServer) method — there is no
// forked logic, so HTTP and RPC can never drift by construction. The response is
// encoded through apiproto.WriteEnvelope, the identical primitive the CLI's
// --json path uses, so the two surfaces are byte-for-byte consistent.
//
// Transport is a dedicated Unix socket (daemon-http.sock) with 0600 perms —
// filesystem permissions are the authentication; there is no TCP port and no
// token (#1029 locked decisions).

// maxHTTPBodyBytes caps a request body so a client cannot exhaust daemon memory.
// 16 MiB comfortably fits any realistic prompt or task payload. It is enforced
// via http.MaxBytesReader, which REJECTS an oversize body (→ 413) rather than
// silently truncating it. var, not const, so tests can shrink it.
var maxHTTPBodyBytes int64 = 16 << 20

// httpReadHeaderTimeout bounds how long the server waits for request headers,
// closing the Slowloris hold-open window (gosec G112). The socket is local and
// 0600, but a defensive default costs nothing.
const httpReadHeaderTimeout = 10 * time.Second

// DaemonHTTPSocketPath returns the path of the daemon's HTTP/JSON Unix socket.
//
// Length-checked at resolution for the same reason as DaemonSocketPath: see
// there, and #1940. This name is the longest of the daemon's sockets, so it is
// the one that overruns first.
func DaemonHTTPSocketPath() (string, error) {
	dir, err := config.GetConfigDir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, daemonHTTPSocketFileName)
	if err := sockpath.Check("daemon HTTP socket", path); err != nil {
		return "", err
	}
	return path, nil
}

// startHTTPServer binds the HTTP/JSON server on its own Unix socket and serves
// it in the background, returning a cleanup function that closes its listeners,
// joins dispatched RPC-shaped requests, and unlinks the socket. It shares the
// daemon's live *Manager (via a controlServer built the same way
// startControlServer builds its own), so both
// transports dispatch through one core. The Shutdown RPC is deliberately NOT
// wired here (shutdownCh nil): HTTP mirrors only the client-facing surface, not
// daemon lifecycle control.
func startHTTPServer(manager *Manager, scheduler *taskScheduler, watchers *watcherSupervisor) (func() error, error) {
	socketPath, err := DaemonHTTPSocketPath()
	if err != nil {
		return nil, err
	}
	if err := requireDaemonHomePresent("daemon HTTP socket", socketPath); err != nil {
		return nil, err
	}
	_ = os.Remove(socketPath)

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socketPath, 0600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	if manager.lifecycle != nil {
		manager.lifecycle.setHTTPUnixBound(true)
	}

	cs := &controlServer{
		manager: manager, scheduler: scheduler, watchers: watchers,
		httpRequests: newHTTPRequestDrain(),
	}
	// One mux, shared by both listeners, so the REST/RPC/WS handler graph is
	// single-sourced and the two transports can never drift (§1.1).
	mux := newHTTPMux(cs)
	// The opt-in profiling routes (#3651), mounted HERE and nowhere else. This is
	// the whole enforcement of "unix socket only": the wrapper is a new handler in
	// front of the mux, so the mux handed to newWebListeners below is the unwrapped
	// one and the TCP listeners carry no pprof handler to reach. Off by default,
	// in which case withDebugPprof returns the mux untouched. The opt-in is read
	// from the FROZEN startup config because the route table is built once, here —
	// which is why the key is classified EffectNextDaemonStart.
	unixHandler := withDebugPprof(mux, debugPprofEnabled(manager.cfg))
	srv := &http.Server{
		// The unix socket is trusted transport (0600 perms are the auth, #1029),
		// so it passes a NIL gate: no token enforcement (#1592 Phase 3 PR2,
		// §1.4). The TCP listener below passes a real gate over the same mux.
		// CORS is config-driven (§1.5): empty allow-list ⇒ no ACAO emitted.
		Handler:           withAuth(unixHandler, nil, manager.cfg.CORSAllowedOrigins),
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			// The same kernel question the control socket asks at accept
			// (#5182): which process CONNECTED, resolved to its (pid,
			// start-stamp) instance while the peer provably still owns the
			// slot — resolving here rather than in the handler keeps a peer
			// that exits and has its pid recycled mid-request from lending a
			// stranger the exemption. This is the unix socket's server — the
			// TCP web listeners run their own http.Server with no ConnContext,
			// so a remote peer never acquires a local pid and can never
			// present one a teardown would trust. A read failure leaves the
			// context unchanged: no requester, the pre-#5182 posture.
			pid, err := peercred.ConnPID(conn)
			if err != nil {
				return ctx
			}
			proc, err := proctree.Lookup(pid)
			if err != nil {
				return ctx
			}
			return context.WithValue(ctx, httpPeerRequesterContextKey{}, &proc)
		},
	}

	go func() {
		// Serve returns ErrServerClosed on a clean Close/Shutdown; anything else
		// is worth logging (the listener died unexpectedly).
		err := srv.Serve(listener)
		if manager.lifecycle != nil {
			manager.lifecycle.setHTTPUnixBound(false)
		}
		if err != nil && err != http.ErrServerClosed {
			log.WarningLog.Printf("daemon HTTP server stopped: %v", err)
		}
	}()

	// The restartable web + preview TCP listeners (#2480 PR2). ONE bind path: this
	// initial bind and ApplyConfig's later listen_addr / preview_listen_addr
	// rebinds both go through webListeners, so a rebind cannot drift from the
	// startup bind. Each is ON BY DEFAULT / opt-in exactly as before — an empty
	// listen_addr (or preview_listen_addr) binds nothing — and each honors the same
	// non-fatal discipline: a bind failure is logged, never fatal, because the unix
	// socket and control plane every local client depends on must not regress
	// because a web port could not open. The auth/CORS keys apply live per request
	// (livePosture) and never come through here. A tokenless network bind is
	// REFUSED since #5137 — reconcile declines the socket and logs the reason at
	// ERROR — unless network.allow_unauthenticated_network opts in, in which case
	// bindWebLocked's banner reports the exposure it is serving.
	wl := newWebListeners(manager, mux, newPreviewMux(cs))
	manager.webListeners = wl
	// Reconcile against the LIVE config, not the frozen boot cfg: the unix
	// control socket admits config writes during warm-up before webListeners
	// exists, so an apply that landed in that window already published the live
	// config — binding off the stale boot copy could serve a posture the
	// applied config already revoked (e.g. an allow_unauthenticated_network
	// revocation landing between socket-accept and this reconcile). The
	// snapshot and the reconcile must also be ATOMIC against applies: hold
	// configApplyMu across both, or a revocation apply that finishes between
	// the Config() read and wl.mu records its refusal only for this stale
	// reconcile to clear it and bind the socket under the now-tokenless live
	// config.
	manager.configApplyMu.Lock()
	_, recErr := wl.reconcile(manager.Config())
	manager.configApplyMu.Unlock()
	if recErr != nil {
		log.WarningLog.Printf("daemon web listener(s): %v — retrying in the background", recErr)
		// A startup bind that lost a race (tailnet IP not assigned yet) is retried
		// with capped backoff instead of staying down until a restart (#5571 W9.9).
		wl.retryFailedBinds()
	}

	// The dedicated sandbox callback endpoint (#5571 W3.4). Non-fatal like the
	// web listeners: a daemon that cannot bind it still serves everything else,
	// and sandbox creates degrade through the W3.1 path.
	var sandboxEP *sandboxEndpoint
	if epPath, pathErr := SandboxEndpointSocketPath(); pathErr != nil {
		log.WarningLog.Printf("daemon sandbox callback endpoint disabled: %v", pathErr)
	} else if ep, epErr := manager.startSandboxCallbackEndpoint(mux, epPath); epErr != nil {
		log.WarningLog.Printf("daemon sandbox callback endpoint disabled: %v", epErr)
	} else {
		sandboxEP = ep
	}

	// Ports of live local web tabs listen again once the sessions are restored
	// (#8915), and again whenever the web listener comes up later, so a tab's own
	// address answers before the web UI asks for it. In the background: binding
	// never delays or fails startup, and it stops with the daemon.
	stopTabPortBind := make(chan struct{})
	go manager.keepWebTabPortsBound(cs, stopTabPortBind, webTabPortRebindEvery)

	var closeOnce sync.Once
	var closeErr error
	return func() error {
		closeOnce.Do(func() {
			close(stopTabPortBind)
			manager.setSandboxEndpointSocket("")
			_ = sandboxEP.close()
			// Stop route admission before closing the listeners. Close cancels
			// context-aware calls immediately; the request drain below joins every
			// already-dispatched ordinary RPC, including context-free archive/kill
			// calls, before the daemon takes its terminal checkpoint.
			cs.httpRequests.closeAdmission()
			if manager.lifecycle != nil {
				manager.lifecycle.clearHTTPListeners()
			}
			listenersErr := wl.close()
			unixErr := srv.Close()
			cs.httpRequests.wait()
			// ApplyConfig is itself in the drain. If it passed admission before
			// shutdown, it can rebind a TCP listener after the first close while
			// finishing its committed write. Close once more after every handler
			// has returned so no replacement listener escapes the shutdown fence.
			listenersErr = errors.Join(listenersErr, wl.close())
			if manager.lifecycle != nil {
				manager.lifecycle.clearHTTPListeners()
			}
			closeErr = errors.Join(listenersErr, unixErr)
		})
		return closeErr
	}, nil
}

// newHTTPMux builds the route table by iterating servedHTTPRoutes() — the public
// `af api` catalog (httpRoutes) plus the internal, non-cataloged routes
// (internalHTTPRoutes). Every route has a POST /v1/<Method> handler dispatching
// to the matching controlServer method; GET /v1/health is a liveness alias for
// Ping. The public catalog (#1029 PR 5) still mirrors only client-facing session
// and task ops; the internal routes (#1592 Phase 2 PR3) let the TUI drop net/rpc
// and reach ResumeFromLimit and the Pause/ResumeStatusPoll attach-coordination
// over HTTP without advertising them in `af api`. Shutdown, ReloadTasks, and
// bare Ping remain absent from both — daemon lifecycle, not a client verb.
func newHTTPMux(cs *controlServer) *http.ServeMux {
	mux := http.NewServeMux()

	for _, rt := range servedHTTPRoutes() {
		mux.HandleFunc(rt.Path, cs.trackHTTPRPC(rt.handler(cs)))
	}

	// WS data plane (#1592 Phase 2 PR5): the PTY stream broker + its stream-info
	// indirection, and the events-plane fan-out. These are NOT REST/RPC mirrors —
	// they upgrade to WebSockets — so they live outside servedHTTPRoutes (the `af
	// api` RPC catalog) and register here with method+path patterns (a non-GET to
	// a stream path is a 405 from the mux). The TUI consumes them for live panes,
	// attach, and events (#1592 Phase 2 PR6/PR7), and they ride the same auth/CORS
	// seam startHTTPServer wraps the mux in.
	mux.HandleFunc("GET /v1/sessions/{id}/stream", cs.streamHandler)
	mux.HandleFunc("GET /v1/sessions/{id}/stream-info", cs.streamInfoHandler)
	mux.HandleFunc("GET /v1/events", cs.eventsHandler)

	// The web config-assistant stream (#2467): a bare-session PTY WebSocket for the
	// daemon-owned config assistant, which has no Instance and so is unreachable
	// through the session stream route above. The path names no session — the daemon
	// resolves THE assistant itself — so, like the stream routes, these are not
	// REST/RPC mirrors and register here rather than in the httpRoutes catalog. POST
	// spawns-or-reuses, GET streams, DELETE reaps; all behind the same auth/CORS seam.
	mux.HandleFunc("POST /v1/config-assistant", cs.configAssistantHandler)
	mux.HandleFunc("GET /v1/config-assistant/stream", cs.configAssistantStreamHandler)
	mux.HandleFunc("DELETE /v1/config-assistant", cs.configAssistantDeleteHandler)

	// The account-login stream (#3385): the same bare-session PTY WebSocket for a
	// login pane, which likewise has no Instance. It DOES take an account in the
	// query — the daemon maps it to a pane its own supervisor spawned, so the only
	// sessions reachable are login panes this daemon started — and it is a stream,
	// not an RPC mirror, so it registers here beside its sibling rather than in the
	// httpRoutes catalog. The spawn and the account reads are RPCs (AccountLogin,
	// ListAccounts, RegisterAccount) and live in the catalog with everything else.
	mux.HandleFunc("GET /v1/account-login/stream", cs.accountLoginStreamHandler)

	// The web-tab preview credential (#1856 step 2): an authenticated control-plane
	// client fetches the preview origin's ephemeral token here, then delivers it to
	// the preview iframe (step 3). Internal, not an `af api` RPC — like the stream
	// routes it registers directly rather than through the httpRoutes catalog.
	mux.HandleFunc("GET /v1/preview-auth", cs.previewAuthHandler)
	// W5.2: the operator-token-authenticated mint of a session's editor-origin
	// bootstrap URL for remote viewers. POST, not GET: it allocates.
	mux.HandleFunc("POST /v1/editor-origin", cs.editorOriginHandler)
	// #8816: the same mint for one local web tab's own origin on the shared pool.
	mux.HandleFunc("POST /v1/tab-origin", cs.tabOriginHandler)
	// #8941: a web tab's Open link. A GET a plain link can point at, so it
	// redirects rather than answering JSON; tab_open.go says how it is guarded.
	mux.HandleFunc("GET "+tabOpenPath, cs.tabOpenHandler)

	// The web-tab reverse proxy: not a JSON-envelope RPC (it relays a dev
	// server's raw HTTP/asset/WS traffic), so it is registered directly here like
	// the stream routes rather than in the httpRoutes catalog. No method filter —
	// a framed dev app issues GET/POST/WS to its own origin (this proxy path).
	//
	// {tabId} is the tab's STABLE id (#1738), not its ordinal: an ordinal-keyed
	// route silently repointed an open preview at a different dev server whenever a
	// LOWER tab was closed (#1810). There is no deprecated ordinal fallback — the
	// web client ships embedded in this same binary (web/embed.go), so there is no
	// version skew to bridge, and an ordinal that resolved would be the very
	// misroute this addresses. A stale id 404s; {rest...} is the mirrored upstream
	// path (see webTabProxyHandler).
	mux.HandleFunc(webtabPathPrefix+"{sessionId}/{tabId}/{rest...}", cs.webTabProxyHandler)

	// Catch-all: any other path is an unknown route → 404 with the envelope.
	// ServeMux routes the longest prefix match, so a real route above always
	// wins and only genuinely-unknown paths (e.g. /v1/Nope, /) land here.
	//
	// On the unix socket this 404 is the final word — the socket never serves the
	// web app (#1592 Phase 5 PR2). On the TCP listener, webShellHandler
	// (tcpserver.go) sits IN FRONT of this mux and intercepts every non-/v1 path
	// to serve the embedded SPA, so the browser sees index.html here instead of
	// this 404; only genuinely-unknown /v1/ paths still reach it there.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeHTTPError(w, r, http.StatusNotFound, fmt.Errorf("unknown route %q", r.URL.Path))
	})

	return mux
}

// rpcHandler adapts a controlServer method — the same one net/rpc dispatches —
// into an HTTP handler. It enforces POST, decodes the JSON body into the RPC
// request struct, calls the method, and encodes the response struct in the
// shared envelope. Status mapping (kept pragmatic, documented here):
//
//	200 — success: {"data": <resp>, "error": null}
//	400 — malformed / unreadable JSON request body, or unknown request field
//	404 — the addressed tab is gone (session.ErrTabGone — the same mapping the
//	      stream data plane applies, shared so an id-keyed RPC answers like
//	      the WS it drives, #5571 W4.3)
//	405 — wrong HTTP verb (not POST)
//	413 — request body exceeds maxHTTPBodyBytes
//	503 — daemon warm-up or upgrade probation (typed, retryable)
//	500 — any other handler (validation or execution) error
//
// 404 for unknown routes is handled by the mux's catch-all, not here. A rejected
// body (400 or 413) short-circuits before the manager call, so an oversize or
// malformed request is never dispatched.
func rpcHandler[Req any, Resp any](call func(Req, *Resp) error) http.HandlerFunc {
	return rpcHandlerCtx(func(_ context.Context, req Req, resp *Resp) error {
		return call(req, resp)
	})
}

// rpcHandlerCtx is rpcHandler for handlers that take the request context, so a
// long-running RPC (CreateSession's readiness wait) is cancelled when the HTTP
// client disconnects — r.Context() is done the moment the connection drops. This
// is what stops an abandoned create from leaving a pane-poll spinning on the
// daemon.
// rpcHandlerCtxPtr adapts a handler whose request is a pointer — the tracked
// teardown methods take *Req so the net/rpc argv pointer (and thus the
// requester unregister parked under it) is shared with the transport (#5182).
func rpcHandlerCtxPtr[Req any, Resp any](call func(context.Context, *Req, *Resp) error) http.HandlerFunc {
	return rpcHandlerCtx(func(ctx context.Context, req Req, resp *Resp) error {
		return call(ctx, &req, resp)
	})
}

func rpcHandlerCtx[Req any, Resp any](call func(context.Context, Req, *Resp) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeHTTPError(w, r, http.StatusMethodNotAllowed,
				fmt.Errorf("method %s not allowed; use POST", r.Method))
			return
		}
		var req Req
		if err := decodeHTTPRequest(w, r, &req); err != nil {
			// An oversize body (MaxBytesReader tripped) is a distinct 413;
			// everything else is ordinary malformed input → 400.
			status := http.StatusBadRequest
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				status = http.StatusRequestEntityTooLarge
			}
			writeHTTPError(w, r, status, err)
			return
		}
		var resp Resp
		// Teardown handlers park their requester unregistrations on this
		// per-request queue (trackTeardownRequester, #5182); drain it only
		// after the reply has been flushed into the socket, so the requester
		// stays exempt for as long as it is still waiting on this answer.
		pending := &pendingUntracks{}
		ctx := context.WithValue(withHTTPRPCRequester(r), teardownReplyPendingContextKey{}, pending)
		if err := call(ctx, req, &resp); err != nil {
			status := httpStatusForTab(err)
			var shaped interface{ HTTPStatus() int }
			if IsDaemonAdmissionRetryable(err) || IsDaemonStoppingErr(err) {
				// A stopping daemon is unavailable too, though not one to
				// retry against (#7440).
				status = http.StatusServiceUnavailable
			} else if errors.As(err, &shaped) {
				// A refusal that names its own status (projectReboundError's
				// 409, proposal conflicts) keeps it; the rest stay a 500.
				status = shaped.HTTPStatus()
			}
			writeHTTPError(w, r, status, err)
			flushHTTPResponse(w)
			pending.drain()
			return
		}
		writeHTTPSuccess(w, r, resp)
		flushHTTPResponse(w)
		pending.drain()
	}
}

// flushHTTPResponse forces the buffered reply into the socket now rather than
// on handler return, so teardown-requester unregistrations released right
// after it genuinely trail the reply (#5182). net/http's response writer
// always satisfies http.Flusher here; the check is only for wrapped writers
// in tests.
func flushHTTPResponse(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// healthHandler answers GET /v1/health by calling Ping. OK establishes
// liveness; the phase/identity/listener fields establish whether the responder
// is the expected fully ready daemon.
func healthHandler(cs *controlServer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeHTTPError(w, r, http.StatusMethodNotAllowed,
				fmt.Errorf("method %s not allowed; use GET", r.Method))
			return
		}
		var resp PingResponse
		_ = cs.Ping(PingRequest{}, &resp)
		writeHTTPSuccess(w, r, resp)
	}
}

// decodeHTTPRequest reads the size-capped body and unmarshals it into dst. An
// empty body is treated as a zero-value request, so no-argument RPCs (ListTasks,
// an all-repo Snapshot, health) work with no body at all — or with an explicit
// empty one:
//
//	curl -d ''
//
// (Indented so gofmt cannot rewrite the doubled quote into a typographic ”
// character, which is what this line used to print — a curl example that fails
// if pasted.)
//
// Unknown-field handling depends on WHO sent the request, because the same
// "unknown field" means opposite things to the two populations of caller:
//
//   - HAND-AUTHORED (curl, `af api`, a script): no agentproto.ClientVersionHeader.
//     An unknown key is almost certainly a typo, and dropping it silently can
//     WIDEN an RPC — a typo'd `repo_idd` leaves RepoID empty and turns a one-repo
//     Snapshot into an all-repo Snapshot. These stay STRICT, preserving #1264/#1273
//     exactly (see TestHTTP_UnknownJSONField_400).
//   - AN af CLIENT (TUI/CLI/web): carries the header. The daemon is upgraded
//     INDEPENDENTLY of its clients (#960 makes it the sole writer, and `af upgrade`
//     restarts it under live TUIs), so a newer client legitimately sends additive
//     fields this daemon has never heard of. Strict-rejecting them turns every
//     version skew into a hard failure: shipping `tab_id` on PreviewRequest (#1779)
//     made a newer TUI's 100ms preview poll 400 against any older daemon with
//     `unknown field "tab_id"`. Per the #1029 additive-envelope contract those
//     fields MUST degrade gracefully, so unknown keys are IGNORED here.
//
// The header is not trusted input and this is not an auth boundary: a hand-rolled
// request that sets it merely opts out of typo checking, which is the same deal
// every af client takes. Note this only helps daemons built from this change
// onward — an already-deployed older daemon still rejects, which is why the
// client also self-diagnoses the skew (apiclient.skewError).
//
// The cap is enforced with http.MaxBytesReader (NOT io.LimitReader): once the
// body exceeds maxHTTPBodyBytes the read fails with an *http.MaxBytesError, so an
// oversize request is REJECTED, never truncated-then-accepted. The error is
// returned wrapped (chain preserved) so the caller can errors.As it to a 413.
func decodeHTTPRequest(w http.ResponseWriter, r *http.Request, dst any) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxHTTPBodyBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return fmt.Errorf("request body exceeds %d-byte limit: %w", maxHTTPBodyBytes, err)
		}
		return fmt.Errorf("failed to read request body: %w", err)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err == nil {
		if _, present := fields["auto_yes"]; present {
			return config.RemovedAutoYesError()
		}
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if r.Header.Get(agentproto.ClientVersionHeader) == "" {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("malformed JSON request body: %w", err)
	}
	// The trailing-data probe decodes into a json.RawMessage, NOT into an empty
	// struct (#3406). Strict mode is a property of the DECODER, not of one call, so
	// a second value decoded into `struct{}{}` under DisallowUnknownFields failed
	// with `unknown field "repo_id"` — naming a field that exists and is spelled
	// correctly, on the very population this whole branch exists to help. A
	// hand-authoring user then hunts a typo that is not there, while the actual
	// fault — a second JSON value in the body — goes unmentioned. RawMessage accepts
	// any well-formed value with no field policy at all, so the probe answers the
	// only question it is asking: is there more after the first value?
	//
	// It also makes the two populations agree. The same body previously produced
	// "multiple JSON values" for an af client and "unknown field" for curl, purely
	// because of a header that is documented as opting out of TYPO checking.
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return fmt.Errorf("malformed JSON request body: multiple JSON values — the body must hold exactly one JSON value, and this one continues after the first ends. Two concatenated objects (`{…}{…}`) are the usual cause; send one object, or an array if the endpoint takes a list")
		}
		return fmt.Errorf("malformed JSON request body: %w", err)
	}
	return nil
}

// writeHTTPSuccess encodes data in a success envelope with a 200.
func writeHTTPSuccess(w http.ResponseWriter, r *http.Request, data any) {
	writeHTTPEnvelope(w, r, http.StatusOK, apiproto.Success(data))
}

// writeHTTPError encodes err in a failure envelope with the given status. The
// envelope body is always returned on error, never a bare status.
func writeHTTPError(w http.ResponseWriter, r *http.Request, status int, err error) {
	// A lifecycle refusal carries its code in the envelope, and its message
	// without the code the control socket's text leads with (#7474). Only an
	// unwrapped one: a handler that wraps a refusal ran, so its outcome is not
	// one a client may retry, exactly as on the control socket.
	if refusal, ok := err.(*lifecycleRefusalError); ok {
		writeHTTPEnvelope(w, r, status, apiproto.FailureWithCode(refusal.refusal.Message, refusal.refusal.Code))
		return
	}
	type codedError interface {
		APIErrorCode() string
	}
	var coded codedError
	if errors.As(err, &coded) {
		env := apiproto.FailureWithCode(err.Error(), coded.APIErrorCode())
		env.Error.StoredID = apiproto.StoredID(err)
		// An error can carry data the client needs to recover, such as the three
		// versions of a conflicting proposal save.
		var withData interface{ EnvelopeData() any }
		if errors.As(err, &withData) {
			env.Data = withData.EnvelopeData()
		}
		writeHTTPEnvelope(w, r, status, env)
		return
	}
	// A stale stable-id refusal is a bare 404 on the status line — the same
	// status the catch-all gives an unknown route — so without a code the two
	// are indistinguishable on the wire. tab_gone lets a remote client
	// reconstruct session.ErrTabGone instead of guessing (#5571 W4.3).
	if errors.Is(err, session.ErrTabGone) {
		writeHTTPEnvelope(w, r, status,
			apiproto.FailureWithCode(err.Error(), apiproto.ErrorCodeTabGone))
		return
	}
	// A verified resource errno is worth a machine-readable code on the wire:
	// the errno's errors.Is identity dies in serialization, so the code is how
	// a client-side classifier still sees "the remote ran out of a kernel
	// resource" rather than a generic message string (#5295 review).
	if lostRestoreResourceErrno(err) {
		writeHTTPEnvelope(w, r, status,
			apiproto.FailureWithCode(err.Error(), apiproto.ErrorCodeResourceExhausted))
		return
	}
	// A deadline inside the operation — the archive RPC's inner git push
	// deadline, not this transport's — serializes just as lossy: the client
	// receives an uncoded message string its bounded-deadline arm cannot
	// re-see, so a stalled origin would charge the structural budget until
	// give-up. The resource check above deliberately wins when both hold —
	// a resource verdict is the stronger environmental signal (#5295 review).
	if errors.Is(err, context.DeadlineExceeded) {
		writeHTTPEnvelope(w, r, status,
			apiproto.FailureWithCode(err.Error(), apiproto.ErrorCodeDeadlineExceeded))
		return
	}
	writeHTTPEnvelope(w, r, status, apiproto.Failure(err.Error()))
}

// writeHTTPEnvelope is the single write path for both success and failure so the
// Content-Type, status, and byte-identical envelope shape stay uniform. The
// body is serialized before WriteHeader so Content-Length accompanies it: a
// length-delimited response is COMPLETE the moment the handler's flush pushes
// it into the socket, with no chunked terminator left for handler return to
// write — which is what makes flushHTTPResponse a real reply-completed hook
// for teardown-requester release (#5182).
func writeHTTPEnvelope(w http.ResponseWriter, r *http.Request, status int, env apiproto.Envelope) {
	if env.Error != nil {
		// Keep provenance separate from the machine-readable outcome code.
		// Copy the error so serializing it does not mutate the caller's envelope.
		err := *env.Error
		err.DaemonRejected = err.Code != apiproto.ErrorCodeMutationCommitted
		env.Error = &err
	}
	var body bytes.Buffer
	if err := apiproto.WriteEnvelope(&body, env); err != nil {
		if !httpResponseWriteAbandoned(r, err) {
			log.WarningLog.Printf("failed to marshal HTTP response envelope: %v", err)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(body.Len()))
	w.WriteHeader(status)
	if _, err := w.Write(body.Bytes()); err != nil && !httpResponseWriteAbandoned(r, err) {
		log.WarningLog.Printf("failed to write HTTP response envelope: %v", err)
	}
}

// httpResponseWriteAbandoned reports a response write that failed after the
// client disconnected. Raw socket errors are expected only after the request
// context has been canceled; otherwise they are warnings worth investigating.
func httpResponseWriteAbandoned(r *http.Request, err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, net.ErrClosed) ||
		(r != nil && r.Context().Err() != nil &&
			(errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)))
}
