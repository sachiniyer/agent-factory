package app

import (
	"context"
	"errors"
	"time"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/daemon"
)

// The TUI drives every daemon control + read call over the HTTP API client
// (#1592 Phase 2 PR3): it no longer touches the net/rpc control client at all.
// The gob control socket stays for CLI/internal callers; the TUI is now a thin
// HTTP client. Each seam below builds a fresh apiclient.Client per call — the
// same per-call dial the net/rpc callDaemon did — and only daemon.EnsureDaemon
// (a lifecycle concern, transport-agnostic) survives from the old path, to spawn
// the daemon at cold start exactly as callDaemon's implicit ensure used to.
//
// This file is that transport: how a TUI call reaches the daemon (ensure, dial,
// retry). The per-verb seams that ride it live in session_control.go.

// daemonHTTPRetry{Wait,Poll} bound the retry the TUI's HTTP calls tolerate for
// transient daemon lifecycle admission and startup transport races. Three
// conditions clear inside this window: (1) the daemon reports the #829 "still
// restoring sessions" error, (2) an upgrade candidate is in validation
// probation, or (3) daemon-http.sock has not finished binding — it binds
// microseconds AFTER the control socket EnsureDaemon waits for. The values
// mirror the net/rpc callDaemon admission retry (daemonReadyTimeout / a 100ms
// cadence), preserving transport parity.
//
// daemonHTTPRetryWait also bounds the EnsureDaemon phase for a TUI HTTP caller
// that has no deadline of its own, mirroring callDaemon's
// daemonAdmissionRetryWait: a wedged control socket (accepts the dial, never
// services the RPC) cannot park the ensure's ping on an unanswered read or hold
// ensureDaemonMu against every later daemon operation in the process. A caller
// that fronts its own deadline (the conflict refresh) passes it through
// withDaemonHTTPCtx so its deadline bounds the ensure too.
const (
	daemonHTTPRetryWait = 5 * time.Second
	daemonHTTPRetryPoll = 100 * time.Millisecond
)

// withDaemonHTTP ensures a daemon is running, then invokes fn against a fresh
// HTTP client, retrying while lifecycle admission is transiently closed or its
// HTTP socket has not yet bound (transport error). It is the HTTP twin of the
// net/rpc callDaemon: EnsureDaemon spawns the daemon if absent (the TUI relied
// on callDaemon's implicit ensure to boot the daemon at cold start — spawning is
// a lifecycle concern, independent of which transport the control calls take),
// then the call rides daemon-http.sock. A package var so a future integration
// test can point it at a fake without a real daemon. newTestHome stubs the
// higher-level mutation and snapshot-fetch seams, including all-repos discovery,
// so its incidental snapshot polls never reach this launcher. Tests exercising
// this transport must explicitly replace it or provide an isolated daemon.
//
// It is for READS only. It retries every transport failure, including one that
// arrives after the request was sent — harmless for a read, a duplicate or an
// overwrite for a mutation. Mutations use withDaemonHTTPMutation (#4820).
var withDaemonHTTP = func(fn func(*apiclient.Client) error) error {
	return callDaemonHTTP(fn, httpCallRetryable)
}

// withDaemonHTTPMutation is withDaemonHTTP for a call that changes daemon state.
// It retries only while the daemon provably never received the request — a
// refused dial or a missing socket during the bind race, or a lifecycle
// admission refusal the daemon answers before running the handler. A failure
// after the request may have been received is returned at once, never re-sent:
// the daemon may have committed it and lost only the reply (#4820). Callers
// classify that error with apiclient.IsMutationOutcomeUncertain. A package var
// for the same reason as withDaemonHTTP.
var withDaemonHTTPMutation = func(fn func(*apiclient.Client) error) error {
	return callDaemonHTTP(fn, mutationCallRetryable)
}

// callDaemonHTTP is the shared body of withDaemonHTTP and withDaemonHTTPMutation:
// ensure a daemon, dial it, call fn, and repeat fn while retryable says the
// failure is transient, up to daemonHTTPRetryWait.
func callDaemonHTTP(fn func(*apiclient.Client) error, retryable func(error) bool) error {
	c, err := daemonHTTPClient()
	if err != nil {
		return err
	}
	// Every helper here builds a fresh Client for ONE round-trip, and a fresh
	// Client is a fresh http.Transport. A completed keep-alive connection stays in
	// that transport's idle pool with its read-loop goroutine, and the pool is
	// never drained: the transport is unreachable but not collectable, because the
	// goroutine holds it. Measured against a real unix-socket server: 200 one-shot
	// clients leak 400 descriptors (both ends), and two forced GCs reclaim none of
	// them. The TUI polls through here twice every 750ms, so this is the one place
	// it compounds (#3626 review).
	//
	// The same discipline the WS path already applies to its cloned transport
	// (apiclient/stream.go, session/agentserver_remote.go). It costs the keep-alive
	// only for callers that were never going to reuse the connection anyway —
	// which is all of them, since the Client dies with this function.
	defer c.CloseIdleConnections()
	err = fn(c)
	deadline := time.Now().Add(daemonHTTPRetryWait)
	for retryable(err) && time.Now().Before(deadline) {
		time.Sleep(daemonHTTPRetryPoll)
		err = fn(c)
	}
	return err
}

// daemonHTTPClient ensures a daemon and returns a Client targeting it. A package
// var so a test can point the production retry policy at a socket it owns,
// without EnsureDaemon; tests that swap it must not run in parallel.
//
// The ensure phase is bounded at daemonHTTPRetryWait so a wedged control socket
// (accepts the dial, never services the RPC) cannot park the ping on an
// unanswered read forever or hold ensureDaemonMu against every later daemon
// operation in the process — the same bound callDaemon applies to its admission
// phase. Callers that front a deadline of their own route through
// withDaemonHTTPCtx so that deadline, not this default floor, bounds the ensure.
var daemonHTTPClient = func() (*apiclient.Client, error) {
	// A remote target's daemon runs on another machine — EnsureDaemon would spawn
	// a superfluous LOCAL daemon we never talk to, so skip it and dial the remote
	// directly (#1592 Phase 3 PR4). The local default is unchanged: ensure + dial.
	if !apiclient.IsRemoteTarget() {
		if err := daemon.EnsureDaemonUntil(time.Now().Add(daemonHTTPRetryWait)); err != nil {
			return nil, err
		}
	}
	return apiclient.NewTargeted()
}

// withDaemonHTTPCtx is withDaemonHTTP for a caller whose context bounds the
// WHOLE chain — the ensure phase as well as the HTTP read. The rebind conflict
// refresh uses it: rebindConflictRefreshTimeout is the bound the doc comment
// promises re-arms the form, and that promise must hold for the entire fetch,
// not only the HTTP read that sits downstream of daemonHTTPClient's
// EnsureDaemonUntil call. The deadline is forwarded to EnsureDaemonUntil, so a
// wedged control socket cannot leave the ensure parked on the ping past the
// caller's deadline; a ctx with no deadline falls back to daemonHTTPRetryWait
// so this seam never hands EnsureDaemon a zero deadline (the unbounded RPC-read
// hazard the runtime-files probe floors its deadline for the same reason). A
// package var, like withDaemonHTTP, so a test can stand in a fetcher without a
// real daemon; tests that swap it must not run in parallel.
var withDaemonHTTPCtx = func(ctx context.Context, fn func(*apiclient.Client) error) error {
	return callDaemonHTTPCtx(ctx, fn, httpCallRetryable)
}

// callDaemonHTTPCtx is callDaemonHTTP with a caller deadline that bounds the
// ensure phase too. The retry window keeps daemonHTTPRetryWait: the deadline
// rules only the ensure and the per-attempt HTTP read, not the transient-failure
// retry budget, so a fast-refusing socket still gets the same admission retry a
// ctx-free caller does.
func callDaemonHTTPCtx(ctx context.Context, fn func(*apiclient.Client) error, retryable func(error) bool) error {
	c, err := daemonHTTPClientCtx(ctx)
	if err != nil {
		return err
	}
	defer c.CloseIdleConnections()
	err = fn(c)
	deadline := time.Now().Add(daemonHTTPRetryWait)
	for retryable(err) && time.Now().Before(deadline) {
		time.Sleep(daemonHTTPRetryPoll)
		err = fn(c)
	}
	return err
}

// daemonHTTPClientCtx is daemonHTTPClient with the ensure phase bounded by the
// caller's context deadline (falling back to daemonHTTPRetryWait when none). A
// package var for the same reason as daemonHTTPClient; tests that swap it must
// not run in parallel.
var daemonHTTPClientCtx = func(ctx context.Context) (*apiclient.Client, error) {
	// A remote target's daemon runs on another machine — EnsureDaemon would
	// spawn a superfluous LOCAL daemon we never talk to, so skip it and dial the
	// remote directly (#1592 Phase 3 PR4). The local default is unchanged:
	// ensure + dial, with the ensure bounded by the caller's deadline.
	if !apiclient.IsRemoteTarget() {
		deadline, ok := ctx.Deadline()
		if !ok {
			deadline = time.Now().Add(daemonHTTPRetryWait)
		}
		if err := daemon.EnsureDaemonUntil(deadline); err != nil {
			return nil, err
		}
	}
	return apiclient.NewTargeted()
}

// httpCallRetryable reports whether an HTTP control error is transient: a
// lifecycle admission refusal classified by daemon, or a transport failure
// while its HTTP socket finishes binding. A daemon application error (session
// not found, invalid repo) comes back as an envelope message — never a
// TransportError — so it is never retried and surfaces to the caller at once.
//
// A cancelled or expired context is NOT retryable, even though it arrives
// dressed as a TransportError (http.Client reports it through the round-trip,
// which this package tags). It means the CALLER gave up, so every retry
// re-issues the call with the same dead context and fails instantly: a bounded
// call (killRPCTimeout) would burn its entire retry window spinning on a request
// that cannot succeed, and would report the deadline seconds after it fired.
func httpCallRetryable(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	return daemon.IsDaemonAdmissionRetryable(err) || apiclient.IsTransportError(err)
}

// mutationCallRetryable is httpCallRetryable narrowed to failures the daemon
// provably never acted on. Any outcome apiclient.IsMutationOutcomeUncertain
// reports — a transport failure after the request may have been received, a
// committed error, an unverifiable reply — is final, so what is left to retry
// is a transport failure that never sent the request and the daemon's own
// admission refusal, which it answers without running the handler (#4820).
func mutationCallRetryable(err error) bool {
	return !apiclient.IsMutationOutcomeUncertain(err) && httpCallRetryable(err)
}
