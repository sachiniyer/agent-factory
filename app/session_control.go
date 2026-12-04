package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// The TUI drives every daemon control + read call over the HTTP API client
// (#1592 Phase 2 PR3): it no longer touches the net/rpc control client at all.
// The gob control socket stays for CLI/internal callers; the TUI is now a thin
// HTTP client. Each seam below builds a fresh apiclient.Client per call — the
// same per-call dial the net/rpc callDaemon did — and only daemon.EnsureDaemon
// (a lifecycle concern, transport-agnostic) survives from the old path, to spawn
// the daemon at cold start exactly as callDaemon's implicit ensure used to.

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

type sessionStartRequest struct {
	Title    string
	RepoPath string
	Program  string
	Prompt   string
	// Backend is the runtime picked in the naming form's backend field (#1933),
	// or "" to let the repo's `backend` config key decide — the same defaulting
	// `af sessions create` applies when --backend is absent.
	Backend string
	// Host is the listed host picked in the same field (#5571 W6.3), or "".
	Host string
	// Account is the credential account picked in the naming form's account field
	// (#3844), or "" for the ambient identity — the same default `af sessions
	// create` applies with no --account. It is a directory name in the DAEMON's
	// account registry and never carries credential material.
	Account string
	// ProgramChosen records whether Program was a user CHOICE — a picker pick
	// or launch --program — rather than a wire value the account-pairing or
	// implicit-resolution rules produced. A failed-create draft needs the
	// distinction the wire string alone cannot carry: a non-empty Program may
	// only be the account-pinned echo of the displayed default, which must
	// restore config-following rather than chosen (#4889 review).
	ProgramChosen bool
	// AccountChosen is the same distinction for Account: an explicit "Ambient
	// identity" pick and an untouched field both serialize as "", but only
	// the untouched one may be re-preselected with the daemon's default on
	// restore — overwriting a deliberate ambient pick would lose the user's
	// input (#4889 review).
	AccountChosen bool
}

// daemonHealth is the Ping the host-pick gate reads — the daemon's capability
// bits and version. A package var so a test can stand in for an older daemon.
var daemonHealth = func(c *apiclient.Client) (daemon.PingResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return c.Health(ctx)
}

// gateHostPick runs send only when the daemon affirmed it honors the host field
// on this surface (#5571 W6.3). An older daemon drops the field silently, so a
// session or task the user pinned to a host would run on the repo's default
// backend instead, with the TUI reporting success. Refusing here, before anything
// is sent, leaves the user's input retained and tells them to upgrade the daemon.
// An empty host is no pick and is never gated, so every non-host write is
// byte-for-byte what it was.
func gateHostPick(c *apiclient.Client, surface daemon.HostPickSurface, host string, send func() error) error {
	if host == "" {
		return send()
	}
	resp, err := daemonHealth(c)
	if err := surface.Require("the host pick", resp, err, host); err != nil {
		return err
	}
	return send()
}

var startSessionThroughDaemon = func(_ *session.Instance, req sessionStartRequest) (*session.Instance, error) {
	var data *session.InstanceData
	err := withDaemonHTTPMutation(func(c *apiclient.Client) error {
		return gateHostPick(c, daemon.HostPickOnCreate, req.Host, func() error {
			var e error
			data, e = c.CreateSession(daemon.CreateSessionRequest{
				Title:    req.Title,
				RepoPath: req.RepoPath,
				Program:  req.Program,
				Prompt:   req.Prompt,
				Backend:  req.Backend,
				Host:     req.Host,
				Account:  req.Account,
			})
			return e
		})
	})
	if err != nil {
		return nil, err
	}
	return session.FromInstanceData(*data)
}

// killRPCTimeout bounds the kill round-trip so the TUI can never wedge on a
// daemon that accepts the request and then never answers — the failure that
// stranded rows in `Deleting` forever with no error shown. It is deliberately
// generous: a kill tears down tmux, removes a worktree, and prunes a branch, so
// seconds are normal and only a genuinely stuck daemon reaches a minute.
//
// This bound is scoped to the kill rather than applied to every local call on
// purpose. The local socket has no overall deadline BY DESIGN (apiclient.Client's
// requestTimeout doc): a local CreateSession legitimately runs long provisioning a
// worktree and waiting for agent readiness, and a blanket timeout would sever it.
// Kill is different only in that its caller holds a fence that nothing else can
// clear.
//
// A var, not a const, so the regression test can shorten it and assert the bound
// actually fires rather than waiting a real minute.
var killRPCTimeout = 60 * time.Second

// errDaemonUnresponsive marks a control call that timed out because the daemon
// took the request and went quiet. The kill handler matches on it to OFFER an
// in-interface daemon restart (#2479) rather than print a shell command: the
// message names what happened and leaves the recovery to the TUI's own restart
// affordance, which the handler surfaces as a confirm.
var errDaemonUnresponsive = errors.New("daemon did not respond")

var killSessionThroughDaemon = func(request daemon.KillSessionRequest) error {
	ctx, cancel := context.WithTimeout(context.Background(), killRPCTimeout)
	defer cancel()
	err := withDaemonHTTPMutation(func(c *apiclient.Client) error {
		return c.KillSession(ctx, request)
	})
	// The ensure phase (daemonHTTPClient → daemon.EnsureDaemonUntil) fails BEFORE
	// KillSession is ever sent: its admission-deadline error wraps both
	// daemon.ErrAdmissionDeadline and context.DeadlineExceeded. Recognize it
	// FIRST — the request was never dispatched, so there is no in-flight
	// teardown to "still finish in the background", no 60s bound in force, and
	// the daemon did not "take the request and go quiet". The handler routes
	// this to "the session is retained" (showSessionRecovery) rather than the
	// errDaemonUnresponsive restart offer, which is built on the post-send
	// timeout premise and would invite restarting a daemon that may merely be
	// blocked (and drop live sessions doing so). Preserving the underlying error
	// in the chain via %w (the rewrap below drops it) is also what lets
	// mutationOutcomeUnknown recognize a never-sent kill as NOT uncertain — a
	// request that never left the process is definitive, not unknown.
	if errors.Is(err, daemon.ErrAdmissionDeadline) {
		return fmt.Errorf("the daemon was not reachable for the kill request — no teardown was started: %w", err)
	}
	// A deadline here means the daemon took the request and went quiet, so this
	// client genuinely does not know whether the teardown happened — say exactly
	// that instead of implying the kill failed. The row reverts to its real
	// liveness and the next daemon snapshot reconciles whichever way it went, so a
	// teardown that did complete still lands.
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf(
			"%w within %s — it may be wedged or busy recovering this session; the teardown "+
				"may still finish in the background", errDaemonUnresponsive, killRPCTimeout)
	}
	return err
}

// archiveRPCTimeout bounds the archive round-trip so the TUI can never wedge on a
// daemon that accepts the request and then never answers — the same failure that
// stranded rows in `Deleting` forever with no error shown, fixed for kill by
// killRPCTimeout (#1921). Archive holds exactly the kind of fence the kill comment
// scopes that bound to: the optimistic OpArchiving raised by handleArchive is owned
// by its completion handler (instanceArchivedMsg) and cleared by nothing else while
// the RPC hangs, and a wedged snapshot poll never reconciles it either, so an
// unbounded read strands the row in `archiving` indefinitely and leaves the TUI as
// the only recovery path.
//
// The bound must EXCEED the daemon-side archive's own push budget
// (session.AgentArchiveCallTimeout, 3m) plus the operation-lock wait (opLockTimeout,
// 30s) the archive takes in front of it. The in-sandbox push is context-free, so a
// deadline that fires first reports a healthy large-tree/slow-link archive — still
// progressing server-side — as a wedge, recreating the premature-caller-timeout
// behavior AgentArchiveCallTimeout was raised to prevent (daemon/sandbox_preserve.go
// makes the same argument for ordering sandboxPushTimeout above it). Sized at
// AgentArchiveCallTimeout + 1m so the daemon's legitimate push + op-lock completes
// before this fires, while a genuinely stuck daemon is still caught in minutes
// rather than hanging forever. A var, not a const, so the regression test can
// shorten it and assert the bound actually fires rather than waiting the real span.
var archiveRPCTimeout = session.AgentArchiveCallTimeout + time.Minute

// restoreRPCTimeout bounds the restore round-trip for the same reason as
// archiveRPCTimeout: handleRestore raises an optimistic OpRestoring whose
// completion handler (instanceRestoredMsg) is the only clearer while the RPC hangs,
// so a wedged daemon would strand the row in `restoring` forever. A var for the
// same test reason as archiveRPCTimeout.
var restoreRPCTimeout = session.AgentArchiveCallTimeout + 90*time.Second

// archiveSessionThroughDaemon / restoreSessionThroughDaemon route archive and
// restore verbs through the daemon (the single writer). Package vars so the app
// test suite can stub them without dialing a real daemon. Each bounds its
// round-trip with archiveRPCTimeout / restoreRPCTimeout — the local socket carries
// no read deadline of its own — mirroring killSessionThroughDaemon.
//
// A deadline here means the daemon took the request and went quiet, so the client
// does not know whether the archive/restore happened: rewrap it as
// errDaemonUnresponsive with the "may still finish in the background" hedge. The
// underlying error is PRESERVED in the chain via a second %w on purpose: the
// archive/restore handlers classify the outcome with mutationOutcomeUnknown (which
// keys on context.DeadlineExceeded), unlike kill which matches errDaemonUnresponsive
// directly (see handleInstanceKilled). A single-%w rewrap (kill's shape) would drop
// context.DeadlineExceeded and route the timeout to the definitive "session is
// retained" recovery instead of the honest "could not be confirmed — the daemon may
// have done it". An ensure-phase admission deadline (daemon.ErrAdmissionDeadline) is
// recognized FIRST: the request was never dispatched, so mutationMayHaveLanded
// excludes it as definitive and the handler reports the row retained rather than
// uncertain — the same honest "not reachable / not started" rewrap kill uses. A
// never-sent transport deadline (apiclient.IsTransportErrorNotSent — the ctx
// expired BEFORE the transport obtained a connection, e.g. a remote HTTPS endpoint
// accepting TCP then stalling mid-TLS-handshake, so roundTrip returns a
// TransportError{NotSent: true} wrapping context.DeadlineExceeded) is recognized
// alongside it for the same reason: no request byte reached the daemon, so there is
// no in-flight operation to "still finish in the background", and the handler
// already classifies a NotSent failure as definitive (mutationOutcomeUnknown keys
// off NotSent), so routing it through the DeadlineExceeded rewrap would print
// "may still finish" for a request that provably never left the process.
var archiveSessionThroughDaemon = func(request daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, error) {
	var path string
	var workspace *session.ArchivedWorkspaceData
	ctx, cancel := context.WithTimeout(context.Background(), archiveRPCTimeout)
	defer cancel()
	err := withDaemonHTTPMutation(func(c *apiclient.Client) error {
		var e error
		path, workspace, e = c.ArchiveSessionCtx(ctx, request)
		return e
	})
	if errors.Is(err, daemon.ErrAdmissionDeadline) || apiclient.IsTransportErrorNotSent(err) {
		return path, workspace, fmt.Errorf("the daemon was not reachable for the archive request — no archive was started: %w", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return path, workspace, fmt.Errorf("%w within %s — the archive may still finish in the background: %w", errDaemonUnresponsive, archiveRPCTimeout, err)
	}
	return path, workspace, err
}

var restoreSessionThroughDaemon = func(request daemon.RestoreSessionRequest) (string, error) {
	var path string
	ctx, cancel := context.WithTimeout(context.Background(), restoreRPCTimeout)
	defer cancel()
	err := withDaemonHTTPMutation(func(c *apiclient.Client) error {
		var e error
		path, e = c.RestoreSessionCtx(ctx, request)
		return e
	})
	if errors.Is(err, daemon.ErrAdmissionDeadline) || apiclient.IsTransportErrorNotSent(err) {
		return path, fmt.Errorf("the daemon was not reachable for the restore request — no restore was started: %w", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return path, fmt.Errorf("%w within %s — the restore may still finish in the background: %w", errDaemonUnresponsive, restoreRPCTimeout, err)
	}
	return path, err
}

// deleteProjectThroughDaemon routes the TUI's delete-project verb (#1735)
// through the daemon (the single writer): it archives the repo's live sessions
// (restorable), tears down any in-place ones, and drops its root_agents opt-in.
// A package var so the app test suite can stub it without dialing a real daemon.
var deleteProjectThroughDaemon = func(repoRoot, repoID string) (daemon.DeleteProjectResponse, error) {
	var resp daemon.DeleteProjectResponse
	err := withDaemonHTTPMutation(func(c *apiclient.Client) error {
		var e error
		resp, e = c.DeleteProject(daemon.DeleteProjectRequest{RepoPath: repoRoot, RepoID: repoID})
		return e
	})
	return resp, err
}

// registerProjectThroughDaemon routes the TUI's add-project verb (#2456) through
// the daemon — the single writer (#960) — which resolves + validates the path,
// records it in the #2355 project registry, and publishes projects.changed. The
// caller (handleAddProject) forwards the already-locally-resolved absolute root
// and switches on its own, so only the error matters here. A package var so the
// app test suite can stub it without dialing a real daemon.
var registerProjectThroughDaemon = func(path string) error {
	return withDaemonHTTPMutation(func(c *apiclient.Client) error {
		_, e := c.RegisterProject(path)
		return e
	})
}

// registerProjectURLThroughDaemon is the add-project verb for a git URL (W9.10):
// the daemon clones it on its own host and registers the checkout. A package var
// for the same reason as registerProjectThroughDaemon.
var registerProjectURLThroughDaemon = func(url string) error {
	return withDaemonHTTPMutation(func(c *apiclient.Client) error {
		_, e := c.RegisterProjectURL(url)
		return e
	})
}

// rebindProjectThroughDaemon routes the TUI's rebind-project verb — the picker's
// `b` — through the daemon (the single writer): config.RebindProject moves the
// registration's stable id to the replacement checkout, refusing a path another
// project owns, and publishes projects.changed. expectedRoot/expectedCheckoutID
// are the (root, checkout) pair the picker showed; the daemon refuses the
// rebind if the registry has moved on since (#4822). A package var so the app
// test suite can stub it without dialing a real daemon.
var rebindProjectThroughDaemon = func(projectID, expectedRoot, expectedCheckoutID, path string) (config.Project, error) {
	var project config.Project
	err := withDaemonHTTPMutation(func(c *apiclient.Client) error {
		var e error
		project, e = c.RebindProject(projectID, expectedRoot, expectedCheckoutID, path)
		return e
	})
	return project, err
}

// resumeFromLimitThroughDaemon routes the TUI's `c` (retry usage-limit session)
// verb (#1146) through the daemon — the single writer (#960) — which re-spawns
// the agent if it exited, re-delivers the pending prompt, and clears the limit
// state. The response rides back so a committed-but-not-a-resume outcome — a
// pending handoff mission queued into the scheduled limit retry — can surface
// its own note instead of reading as a failure (#6928 review). A package var
// so the app test suite can stub it without dialing a real daemon.
var resumeFromLimitThroughDaemon = func(request daemon.ResumeFromLimitRequest) (daemon.ResumeFromLimitResponse, error) {
	var response daemon.ResumeFromLimitResponse
	err := withDaemonHTTPMutation(func(c *apiclient.Client) error {
		resp, e := c.ResumeFromLimit(request)
		response = resp
		return e
	})
	return response, err
}

// confirmHandoffDeliveryThroughDaemon routes the "mark delivered" half of the
// resolve-delivery picker (#4429) through the daemon: retire the pending
// mission on the operator's attestation without a resend. A package var so the
// app test suite can stub it without dialing a real daemon.
var confirmHandoffDeliveryThroughDaemon = func(request daemon.ConfirmHandoffDeliveryRequest) error {
	return withDaemonHTTPMutation(func(c *apiclient.Client) error {
		_, err := c.ConfirmHandoffDelivery(request)
		return err
	})
}

// handoffSessionThroughDaemon routes the TUI's handoff verb (#2013) through the
// daemon — the single writer (#960) — which swaps the session's agent program in
// place, re-launches it in the same worktree, and delivers the mission brief. It
// returns the agent and account pair the daemon actually resolved, so the TUI
// reports the swap that happened rather than the picker's potentially stale view.
// A package var so the app test suite can stub it without dialing a real daemon.
var handoffSessionThroughDaemon = func(req daemon.HandoffSessionRequest) (daemon.HandoffSessionResponse, error) {
	var response daemon.HandoffSessionResponse
	err := withDaemonHTTPMutation(func(c *apiclient.Client) error {
		resp, e := c.HandoffSession(req)
		response = resp
		if e != nil {
			return e
		}
		return nil
	})
	return response, err
}

// SetHandoffRunnerForTest swaps the handoff seam (#2013) so a test can assert the
// TUI routes its handoff through the daemon — without dialing a real one.
func SetHandoffRunnerForTest(fn func(daemon.HandoffSessionRequest) (daemon.HandoffSessionResponse, error)) func() {
	prev := handoffSessionThroughDaemon
	handoffSessionThroughDaemon = fn
	return func() { handoffSessionThroughDaemon = prev }
}

// triggerTaskThroughDaemon runs a task by ID through the daemon's single shared
// trigger path — the SAME entrypoint `af tasks trigger` and the cron scheduler
// use. It routes through the TriggerTask RPC (#1029 PR 3) so the firing runs
// IN the daemon process, not in the TUI: the daemon is the sole task-execution
// host, and RunTask there honors a task's target_session (deliver into it,
// auto-create when missing) and only spawns a fresh per-run session when
// target_session is empty, instead of the old divergent path that
// unconditionally spawned a new session and orphaned the target (#1169). It is a
// package var so the app test suite can stub the trigger without dialing a real
// daemon.
var triggerTaskThroughDaemon = func(taskID string, expect task.ProjectExpectation) error {
	return withDaemonHTTPMutation(func(c *apiclient.Client) error {
		return c.TriggerTask(taskID, expect, task.ActorTUI)
	})
}

// addTaskThroughDaemon / updateTaskThroughDaemon / removeTaskThroughDaemon route
// the TUI's own task CRUD (create in the inline form, edit/toggle/delete in the
// task manager) through the daemon (#1029 PR 6), completing the #960 sole-writer
// invariant for tasks: the daemon is the ONLY process that writes tasks.json
// among clients. Previously these paths wrote the file directly via
// task.AddTask/UpdateTask/RemoveTask and then poked ReloadTasks; now they go
// through the SAME spawning RPC wrappers the CLI uses (api/tasks.go's
// daemonAddTask/…), and because the daemon's CRUD handlers re-arm the scheduler
// and watchers in-process (#1029 PR 3), the separate ReloadTasks poke is gone.
// Persistence happens before that refresh; UpdateTask reports the committed
// outcome explicitly if the refresh fails so the pane advances its baseline.
// Like the tab
// create/close RPCs (createNewTab/handleCloseTab), these are quick daemon writes
// dispatched synchronously on the event loop — not the tens-of-seconds ssh
// teardowns that motivate the async kill/archive cmds — so saveContentPaneState
// keeps its synchronous error-return contract and its callers still gate on it.
//
// Package vars so the app test suite can point them at the direct task writers
// (the existing disk-assertion tests) or at a recorder (the dispatch tests)
// without dialing — or spawning — a real daemon. Read only on the event loop, so
// package globals are race-safe here (no off-loop goroutine reads them, unlike
// the snapshot fetcher / poll-pause seams).
var (
	addTaskThroughDaemon = func(t task.Task) error {
		taskAck = taskMutationAck{}
		return withDaemonHTTPMutation(func(c *apiclient.Client) error {
			return gateHostPick(c, daemon.HostPickOnTask, t.Host, func() error {
				rec, err := c.AddTaskResult(t, task.ActorTUI)
				taskAck.record = rec
				return err
			})
		})
	}
	updateTaskThroughDaemon = func(id string, update task.TaskUpdate, expect task.ProjectExpectation) error {
		taskAck = taskMutationAck{}
		host := ""
		if update.Host != nil {
			host = *update.Host
		}
		return withDaemonHTTPMutation(func(c *apiclient.Client) error {
			return gateHostPick(c, daemon.HostPickOnTask, host, func() error {
				rec, err := c.UpdateTask(id, update, expect, task.ActorTUI)
				if err == nil {
					taskAck.record = &rec
				}
				return err
			})
		})
	}
	removeTaskThroughDaemon = func(id string, expect task.ProjectExpectation) error {
		return withDaemonHTTPMutation(func(c *apiclient.Client) error { return c.RemoveTask(id, expect) })
	}
)

// pauseStatusPollThroughDaemon / resumeStatusPollThroughDaemon route the TUI's
// attach-time poll-pause coordination to the daemon (#1160, Fix A follow-up to
// #1157). While a TUI is attached full-screen to an instance it owns the shared
// tmux server, so having the daemon pause its capture-pane liveness probe for
// that ONE instance removes needless contention with the live attach.
//
// These are the PRODUCTION defaults for home.pauseStatusPoll / .resumeStatusPoll
// — plain functions, NOT swappable package globals. The attach heartbeat reads
// the seam off an off-loop goroutine, so a mutable global would race a test seam
// swap under `go test -parallel -race` (the #964 / #960-PR4 snapshot-fetcher
// race). The seams live per-home instead; tests assign a fake to
// h.pauseStatusPoll / h.resumeStatusPoll directly.
//
// Unlike the other mutations, neither needs uncertain-outcome handling at its
// call site (#4824). Both are idempotent per holder: a repeated pause renews the
// same lease, and a repeated resume releases an already-released one. Neither is
// user-visible — the callers only log a failure. And both self-heal: the attach
// heartbeat re-sends the pause every statusPollRenewInterval, and a resume that
// did not land is covered by the lease expiring.
func pauseStatusPollThroughDaemon(request daemon.PauseStatusPollRequest) error {
	return withDaemonHTTPMutation(func(c *apiclient.Client) error {
		return c.PauseStatusPoll(request)
	})
}

func resumeStatusPollThroughDaemon(request daemon.ResumeStatusPollRequest) error {
	return withDaemonHTTPMutation(func(c *apiclient.Client) error {
		return c.ResumeStatusPoll(request)
	})
}

// createTabThroughDaemon is the TUI's single CreateTab RPC path. Both picker
// choices use it, so VS Code creation sends the same Kind:"vscode" request the
// CLI does rather than growing a TUI-only implementation. It preserves the
// response as a struct so identity and future additive fields cannot be dropped
// between the transport and the local projection.
var createTabThroughDaemon = func(req daemon.CreateTabRequest) (daemon.CreateTabResponse, error) {
	var response daemon.CreateTabResponse
	err := withDaemonHTTPMutation(func(c *apiclient.Client) error {
		var e error
		response, e = c.CreateTab(req)
		return e
	})
	return response, err
}

// closeTabThroughDaemon routes the TUI's `w` (close tab) mutation to the daemon,
// which kills the tab's tmux session and persists the shrunk list. The TUI drops
// the now-dead tab locally via Instance.DropClosedTab.
var closeTabThroughDaemon = func(request daemon.CloseTabRequest) error {
	return withDaemonHTTPMutation(func(c *apiclient.Client) error {
		_, e := c.CloseTab(request)
		return e
	})
}

// reorderTabThroughDaemon routes the TUI's </> tab move to the daemon's
// ReorderTab RPC — the same /v1/ReorderTab route the web's drag reorder calls
// (web/src/api.ts) and `af sessions tab-reorder` reaches over the control
// socket, so all three surfaces permute one roster one way and the daemon's
// agent-tab pinning and rollback rules apply identically. The response carries
// the resolved final index, which the projection applies rather than trusting
// its own arithmetic.
var reorderTabThroughDaemon = func(request daemon.ReorderTabRequest) (daemon.ReorderTabResponse, error) {
	var response daemon.ReorderTabResponse
	err := withDaemonHTTPMutation(func(c *apiclient.Client) error {
		var e error
		response, e = c.ReorderTab(request)
		return e
	})
	return response, err
}

// renameTabThroughDaemon routes the TUI's `R` (rename tab) mutation to the
// daemon's RenameTab RPC — the same /v1/RenameTab the web calls and
// `af sessions tab-rename` reaches over the control socket — and returns the
// RESOLVED name (sanitized, collision-suffixed), which the TUI applies to its
// local projection so the bar reads it before the next snapshot lands.
var renameTabThroughDaemon = func(request daemon.RenameTabRequest) (string, error) {
	var resolved string
	err := withDaemonHTTPMutation(func(c *apiclient.Client) error {
		var e error
		resolved, e = c.RenameTab(request)
		return e
	})
	return resolved, err
}

// snapshotThroughDaemon fetches the daemon's authoritative session list for a
// repo (#960 PR 3). It is the TUI's read path under the single-writer model: the
// sidebar mirrors this projection instead of re-reading instances.json.
//
// This is the PRODUCTION default for home.snapshotFetcher — a plain function, NOT
// a swappable package global. fetchSnapshotCmd reads the fetcher from an off-loop
// goroutine, so a mutable global would race a test seam swap under
// `go test -parallel`; the fetcher lives per-home instead, and tests assign a
// fake to home.snapshotFetcher directly (#960 PR 4 race fix).
//
// ctx bounds the WHOLE chain — the ensure phase as well as the HTTP read — exactly
// like allReposSnapshotFetcher does. The LOCAL unix-socket transport bounds only
// the dial, and the http.Client sets no Timeout, so once the daemon accepts the
// connection a wedged handler (blocked acquiring a session's op lock, deadlocked
// under restore) would park the read forever (#6045). A project switch runs this
// fetch in a tea.Cmd (#7377), so an unbounded read would leave its "Loading…"
// up until the daemon answered, which may be never. The deadline rides the
// transport read via SnapshotWithAlarmsCtx, and its expiry surfaces as a fetch
// failure the switch aborts on, leaving the current project intact (#1788). A ctx with no deadline (the off-loop poll,
// which passes context.Background) preserves the unbounded read the background
// poll has always relied on.
//
// A daemon that answered "starting" is warming, not silent, even when ctx expires
// before the admission retry sees it answer: a slow ensure can use up most of the
// deadline, and the retry it cuts short ends in ctx's error, not the daemon's
// reply. Classify by the reply (#7381) — return the daemon's last "starting"
// answer, so the switch keeps waiting out the warm-up instead of reporting "no
// answer from the daemon".
func snapshotThroughDaemon(ctx context.Context, repoID string) (daemon.SnapshotResponse, error) {
	var resp daemon.SnapshotResponse
	var warming error
	err := withDaemonHTTPCtx(ctx, func(c *apiclient.Client) error {
		var e error
		resp, e = c.SnapshotWithAlarmsCtx(ctx, daemon.SnapshotRequest{RepoID: repoID})
		if daemon.IsDaemonStartingErr(e) {
			warming = e
		}
		return e
	})
	if err != nil && warming != nil && ctx.Err() != nil {
		return resp, warming
	}
	return resp, err
}

// previewThroughDaemon captures a session tab's content through the daemon — the
// sole capturer since #1592 Phase 2 PR6. It backs the TUI's render path for
// content it can't stream live over WS (remote/hook sessions, scroll-mode
// scrollback, the transient preview target). gone=true means the session's tmux
// vanished mid-capture (the caller maps it to the session-gone fallback).
//
// This is the PRODUCTION default for home.previewFetcher — a plain function, NOT a
// swappable package global. TabPane's capture runs on an off-loop goroutine
// (refreshPaneBindingCmd), so a mutable global would race a test seam swap under
// `go test -parallel`; the fetcher lives per-home instead, and tests assign a fake
// to home.previewFetcher directly (the #960 PR4 / snapshot-fetcher race lesson).
func previewThroughDaemon(req daemon.PreviewRequest) (resp daemon.PreviewResponse, err error) {
	err = withDaemonHTTP(func(c *apiclient.Client) error {
		var e error
		resp, e = c.PreviewSnapshot(req)
		return e
	})
	return resp, err
}

// liveTaskArmingFetcher returns the daemon's task list, whose records carry the
// LIVE arming state — whether the running scheduler is actually holding each
// task, and what its armed entry will fire next (#3623).
//
// The TUI reads tasks.json itself every 750ms (#1168) and that read can observe
// nothing about the running scheduler, so the automations rail had to fall back
// to evaluating the cron expression: it rendered a confident "next Mar 04 09:00"
// for a task no daemon was holding, which is exactly how two tasks went dark for
// 18 days while every surface called them healthy. This is the observation the
// rail was missing (#3626).
//
// It deliberately does NOT go through withDaemonHTTP, which is the only seam in
// this file that does not. Two reasons, both about what a 750ms poll is allowed
// to do:
//
//   - withDaemonHTTP ensures a daemon, and EnsureDaemon SPAWNS one when none is
//     running. Starting a background process is not something an observation may
//     do as a side effect — least of all this observation, whose entire subject
//     is whether a daemon is holding these tasks. Snapshot already owns the
//     ensure; the TUI's cold start cannot proceed without it, so by the time this
//     runs the daemon question has been settled by something whose job it is.
//   - withDaemonHTTP also retries a transient failure for up to five seconds,
//     inline. This call shares its goroutine with the session snapshot, so a
//     down daemon would stretch the poll from 750ms to five seconds and stall
//     the sidebar behind a health field.
//
// So it dials whatever is already listening, once. No daemon means no answer,
// which is the case the fallback exists for.
//
// A package var, like allReposSnapshotFetcher above and for the same reasons: it
// holds no per-home state, tests swap it wholesale, and fetchSnapshotCmd reads it
// ON the event loop before handing the value to its goroutine.
//
// Its error is deliberately not surfaced. A daemon that cannot answer this also
// cannot answer Snapshot, which reports the outage once; and the failure mode
// here is benign by construction — no observation leaves every record's arming
// UNKNOWN, which is the honest answer, and never the not-armed that would accuse
// every task on the box of being broken because one poll missed.
// liveArmingTimeout bounds one arming read. ListTasks takes the task-control
// lock, which every task mutation holds across its write AND its scheduler
// reload — a watch edit waits out a SIGTERM-resistant watcher in there — and the
// local socket carries no overall deadline (apiclient.callCtx). Unbounded, a
// blocked read would pin the poll goroutine, and because the next tick is armed
// only after this one's result is handled, it would stall the SESSION snapshot
// behind a health field. Two seconds is long enough that an ordinary read never
// trips it and short enough that the worst case is a couple of stale polls; a
// trip leaves arming UNKNOWN, which the rail already renders honestly (#3626
// review).
const liveArmingTimeout = 2 * time.Second

var liveTaskArmingFetcher = func() ([]task.Task, error) {
	// Not in remote mode. The rail's task DEFINITIONS come from the local
	// tasks.json (LoadTasksForKnownRepo) while NewTargeted would send this to the
	// daemon named by --daemon-url / AF_DAEMON_URL, so the answer would be about a
	// different machine's tasks. Mostly that yields UNKNOWN, which is true and
	// harmless — but two stores that share a task id and a cron expression would
	// copy a remote task's arming onto an unrelated local one, and a fabricated
	// "armed" is exactly the false clean bill #3623 exists to remove. Observation
	// and definition have to come from the same daemon; until the rail reads
	// remote tasks too, the honest answer for a remote target is "nothing
	// reported" (#3626 review).
	if apiclient.IsRemoteTarget() {
		return nil, nil
	}
	c, err := apiclient.NewTargeted()
	if err != nil {
		return nil, err
	}
	defer c.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), liveArmingTimeout)
	defer cancel()
	return c.ListTasks(ctx)
}

// SetLiveTaskArmingFetcherForTest swaps the live arming fetcher and returns a
// restore func. Test-only.
func SetLiveTaskArmingFetcherForTest(f func() ([]task.Task, error)) func() {
	prev := liveTaskArmingFetcher
	liveTaskArmingFetcher = f
	return func() { liveTaskArmingFetcher = prev }
}

// allReposSnapshotFetcher returns the daemon's session list across EVERY repo
// (RepoID:"" = all repos) plus that reply's skipped-repo set (#6986), used to
// build the project-picker's list with a per-project session count (#1461) and
// to keep the retained skipped set honest on the poll. A package var so the
// project-switch tests can inject a fake multi-repo snapshot. It is a plain
// read — the switch itself still re-scopes through
// home.snapshotFetcher(m.repoID).
var allReposSnapshotFetcher = func(ctx context.Context) ([]session.InstanceData, []daemon.SkippedRepo, error) {
	var resp daemon.SnapshotResponse
	err := withDaemonHTTPCtx(ctx, func(c *apiclient.Client) error {
		var e error
		resp, e = c.SnapshotWithAlarmsCtx(ctx, daemon.SnapshotRequest{RepoID: ""})
		return e
	})
	if err != nil {
		return nil, nil, err
	}
	// Rows and the skipped set return from the ONE response (#6986): callers
	// keep them paired, so the TUI never renders rows from one snapshot against
	// the completeness verdict of another.
	return resp.Instances, resp.SkippedRepos, nil
}

// SetAllReposSnapshotFetcherForTest swaps the all-repos discovery fetcher and
// returns a restore func. Test-only. A stub that fakes only rows reports a
// complete (empty) skipped set on a successful fetch — a test exercising the
// skipped-repo path uses SetAllReposSkippedFetcherForTest to inject it.
func SetAllReposSnapshotFetcherForTest(f func(context.Context) ([]session.InstanceData, error)) func() {
	return SetAllReposSkippedFetcherForTest(func(ctx context.Context) ([]session.InstanceData, []daemon.SkippedRepo, error) {
		data, err := f(ctx)
		return data, nil, err
	})
}

// SetAllReposSkippedFetcherForTest is SetAllReposSnapshotFetcherForTest with
// the reply's skipped set too (#6986), and returns a restore func. Test-only.
func SetAllReposSkippedFetcherForTest(f func(context.Context) ([]session.InstanceData, []daemon.SkippedRepo, error)) func() {
	prev := allReposSnapshotFetcher
	allReposSnapshotFetcher = f
	return func() { allReposSnapshotFetcher = prev }
}

// buildInstanceFromSnapshot materializes a live, tab-reconnected *session.Instance
// from a snapshot record — the same restore FromInstanceData performs, reconnecting
// every tab to its persisted tmux session by name so a snapshot-discovered session
// is immediately attachable. A package-level var so reconcile tests can inject a
// fake builder and stay tmux-reattach-free (the #961 flake lesson).
//
// The *RestoreContext is the batch-shared repo/config resolution (#6446): a batch
// passes one to every build, a single-row build passes nil.
var buildInstanceFromSnapshot = session.FromInstanceDataWithContext

func SetSessionStarterForTest(f func(*session.Instance, sessionStartRequest) (*session.Instance, error)) func() {
	prev := startSessionThroughDaemon
	startSessionThroughDaemon = f
	return func() { startSessionThroughDaemon = prev }
}

// SetTaskTriggerForTest swaps the task-trigger seam (#1169) so a test can assert
// which task ID — and which project expectation (#3230) — the TUI "run now"
// routes to the daemon, without a real daemon.
func SetTaskTriggerForTest(f func(taskID string, expect task.ProjectExpectation) error) func() {
	prev := triggerTaskThroughDaemon
	triggerTaskThroughDaemon = f
	return func() { triggerTaskThroughDaemon = prev }
}

// SetTaskAdderForTest / SetTaskUpdaterForTest / SetTaskRemoverForTest swap the
// task-write seams (#1029 PR 6) so tests can assert the TUI routes create/edit/
// remove through the daemon — or point them at the direct task writers — without
// dialing a real daemon.
func SetTaskAdderForTest(f func(task.Task) error) func() {
	prev := addTaskThroughDaemon
	addTaskThroughDaemon = f
	return func() { addTaskThroughDaemon = prev }
}

func SetTaskUpdaterForTest(f func(id string, update task.TaskUpdate, expect task.ProjectExpectation) error) func() {
	prev := updateTaskThroughDaemon
	updateTaskThroughDaemon = f
	return func() { updateTaskThroughDaemon = prev }
}

func SetTaskRemoverForTest(f func(id string, expect task.ProjectExpectation) error) func() {
	prev := removeTaskThroughDaemon
	removeTaskThroughDaemon = f
	return func() { removeTaskThroughDaemon = prev }
}

// SetLimitResumerForTest swaps the usage-limit resume seam (#1146) so a test can
// assert the TUI routes `c` through the daemon — without dialing a real one.
func SetLimitResumerForTest(f func(daemon.ResumeFromLimitRequest) (daemon.ResumeFromLimitResponse, error)) func() {
	prev := resumeFromLimitThroughDaemon
	resumeFromLimitThroughDaemon = f
	return func() { resumeFromLimitThroughDaemon = prev }
}

// SetHandoffDeliveryConfirmerForTest swaps the resolve-picker's confirm seam
// (#4429) so a test can assert the mark-delivered arm routes through the daemon.
func SetHandoffDeliveryConfirmerForTest(f func(daemon.ConfirmHandoffDeliveryRequest) error) func() {
	prev := confirmHandoffDeliveryThroughDaemon
	confirmHandoffDeliveryThroughDaemon = f
	return func() { confirmHandoffDeliveryThroughDaemon = prev }
}

func SetTabCreatorForTest(f func(daemon.CreateTabRequest) (daemon.CreateTabResponse, error)) func() {
	prev := createTabThroughDaemon
	createTabThroughDaemon = f
	return func() { createTabThroughDaemon = prev }
}

func SetTabCloserForTest(f func(daemon.CloseTabRequest) error) func() {
	prev := closeTabThroughDaemon
	closeTabThroughDaemon = f
	return func() { closeTabThroughDaemon = prev }
}

// SetTabReordererForTest swaps the ReorderTab seam so a test can assert the
// TUI routes a </> tab move through the daemon — without dialing a real one.
func SetTabReordererForTest(f func(daemon.ReorderTabRequest) (daemon.ReorderTabResponse, error)) func() {
	prev := reorderTabThroughDaemon
	reorderTabThroughDaemon = f
	return func() { reorderTabThroughDaemon = prev }
}

func SetTabRenamerForTest(f func(daemon.RenameTabRequest) (string, error)) func() {
	prev := renameTabThroughDaemon
	renameTabThroughDaemon = f
	return func() { renameTabThroughDaemon = prev }
}

func SetInstanceBuilderForTest(f func(session.InstanceData) (*session.Instance, error)) func() {
	prev := buildInstanceFromSnapshot
	buildInstanceFromSnapshot = func(d session.InstanceData, _ *session.RestoreContext) (*session.Instance, error) {
		return f(d)
	}
	return func() { buildInstanceFromSnapshot = prev }
}

// SetInstanceBuilderWithContextForTest is SetInstanceBuilderForTest for a test
// that observes the RestoreContext a batch hands to each build.
func SetInstanceBuilderWithContextForTest(f func(session.InstanceData, *session.RestoreContext) (*session.Instance, error)) func() {
	prev := buildInstanceFromSnapshot
	buildInstanceFromSnapshot = f
	return func() { buildInstanceFromSnapshot = prev }
}
