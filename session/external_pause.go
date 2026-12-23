package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/log"
)

// resume_cmd on a host af holds no pause marker for (#8339).
//
// EnsureRemoteAwake wakes a host AF paused: the durable marker is what tells it
// to. A host an operator or the provider paused leaves no marker, so nothing
// ever ran resume_cmd for it: the transport supervisor re-dialed a sleeping
// machine forever, and a kill could reach neither the sandbox nor its
// credentials. resume_cmd is the one tool af holds that answers "is this host
// merely asleep?", so these paths run it speculatively. Its contract makes that
// safe: it is idempotent, so on a host that was awake all along it is a no-op.
//
// A wake is never evidence about the sandbox. A resume_cmd that fails leaves the
// row, its transport and its cleanup handle exactly as they were: unreachable is
// still not gone, so nothing here may close or re-provision anything.

// ErrNoResumeCmd reports that this session has no resume_cmd to try: it is not a
// remote-hook session, its project configures none, or that config is unreadable.
var ErrNoResumeCmd = errors.New("no remote_hooks.resume_cmd is configured for this session")

// ErrHostWakeNotRun reports a wake that was not attempted, or was abandoned
// before it could answer: another pause transition holds the session, the row
// changed hands, or a teardown took over. It says nothing about the host.
var ErrHostWakeNotRun = errors.New("resume_cmd was not run to an answer")

// HostWakeError is a resume_cmd that af ran for an unreachable host and that did
// not succeed. Its text leads with what that usually means, because it is shown
// ahead of the transport's own ssh diagnostics.
type HostWakeError struct{ cause string }

func (e *HostWakeError) Error() string {
	return "the host may be paused or stopped; resume_cmd failed: " + e.cause
}

var (
	// hostWakeAnswerWait is how long a woken host gets to answer over the
	// transport it already has before af rebuilds that transport. The supervisor
	// may be mid-re-dial, and a network that just came back takes a moment.
	hostWakeAnswerWait = 15 * time.Second
	hostWakeAnswerPoll = 500 * time.Millisecond
)

// hostWake is one speculative resume_cmd in flight. scriptDone closes when the
// script and its process group are gone, which is what a teardown waits for.
type hostWake struct {
	cancel     context.CancelFunc
	scriptDone chan struct{}
	forKill    bool
}

// resumeCommand resolves the resume_cmd the session's project configures now.
func (i *Instance) resumeCommand() (string, error) {
	if !i.IsHookRemote() {
		return "", ErrNoResumeCmd
	}
	hooks, err := i.pauseHooks()
	if err != nil {
		return "", fmt.Errorf("%w: its remote_hooks could not be resolved: %v", ErrNoResumeCmd, err)
	}
	if hooks == nil || strings.TrimSpace(hooks.ResumeCmd) == "" {
		return "", ErrNoResumeCmd
	}
	return hooks.ResumeCmd, nil
}

// HookRuntimeUnbound reports a hook session that still owns a remote runtime but
// has no client bound to it: the shape a daemon restart leaves when the host did
// not answer the reattach. AgentServer answers "not provisioned" for such a row,
// which is true of the CLIENT and says nothing about the sandbox, so a recovery
// must not read it as absence (#8339). A row af paused is excluded: its marker
// already routes it through EnsureRemoteAwake.
func (i *Instance) HookRuntimeUnbound() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	be, ok := i.backend.(*HookBackend)
	if !ok || i.remoteClient != nil || i.runtimeTeardown == nil || i.userKilled ||
		i.paused != nil || i.liveness == LiveArchived {
		return false
	}
	// The two states a reattach refuses: a teardown whose outcome is unknown, and
	// a create that never proved what it started. Neither is a sleeping session.
	if i.runtimeCleanupStateUnknown || (i.startupStateUnknown && i.offBoxSwapInFlight == nil) {
		return false
	}
	return reattachProvisioner(be) != nil || (be.provisioner != nil && be.provisioner.endpoint != nil)
}

// claimHostWake takes the pause gate for one speculative resume_cmd, so it can
// never overlap a suspend, an ordinary resume or another wake.
func (i *Instance) claimHostWake(ctx context.Context, forKill bool) (context.Context, *hostWake, func(), error) {
	i.pauseGateMu.Lock()
	defer i.pauseGateMu.Unlock()
	if i.pauseGate != nil {
		return nil, nil, nil, fmt.Errorf("%w: a pause or resume is already in flight", ErrHostWakeNotRun)
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	// A killed row may carry the pause marker: its delete_cmd had its chance to
	// close the paused host and did not. Every other marked row belongs to
	// EnsureRemoteAwake.
	if i.userKilled != forKill || (!forKill && (i.paused != nil || i.liveness == LiveArchived)) {
		return nil, nil, nil, fmt.Errorf("%w: the session changed state first", ErrHostWakeNotRun)
	}
	wakeCtx, cancel := context.WithCancel(ctx)
	wake := &hostWake{cancel: cancel, scriptDone: make(chan struct{}), forKill: forKill}
	transition := &pauseTransition{done: make(chan struct{})}
	i.pauseGate, i.hostWake = transition, wake
	// The surfaces' "resuming", and the status sweep's skip. A killed row keeps
	// reading as killed.
	i.resuming = !forKill
	i.touchLocked()
	release := func() {
		cancel()
		i.mu.Lock()
		i.resuming = false
		if i.hostWake == wake {
			i.hostWake = nil
		}
		i.touchLocked()
		i.mu.Unlock()
		i.pauseGateMu.Lock()
		// transition.err stays nil whatever happened. This wake was a guess, so an
		// operation that waited on it goes on to ask the transport itself.
		close(transition.done)
		i.pauseGate = nil
		i.pauseGateMu.Unlock()
	}
	return wakeCtx, wake, release, nil
}

// runHostResume runs resume_cmd for a claimed wake and records the outcome for
// the transport's diagnostics.
func (i *Instance) runHostResume(ctx context.Context, wake *hostWake, resumeCmd string) error {
	defer close(wake.scriptDone)
	agent, selectors, passthrough, injected, slug := i.hookRunFacts()
	out, proc, err := runHookScriptUnder(ctx, hookResumeTimeout, true, resumeCmd,
		agent, selectors, passthrough, injected, "--name", slug)
	if err == nil {
		i.setHostWakeFailure("")
		return nil
	}
	// The script is dead, but a provider CLI it spawned survives in its group and
	// could finish the wake after a teardown deleted the host.
	killHookScriptGroup(proc)
	if ctx.Err() != nil {
		return fmt.Errorf("%w: it was stopped before it finished", ErrHostWakeNotRun)
	}
	// One bounded line: it is quoted in log lines, refusals and the row itself.
	failure := &HostWakeError{cause: sanitizeLostRestoreError(err.Error() + hookOutputSuffix(out.CombinedDiagnostic(), out.injected))}
	i.setHostWakeFailure(failure.Error())
	return failure
}

// WakeUnreachableHost runs resume_cmd for a hook session whose host stopped
// answering without af having paused it, then reconnects (#8339). A row with no
// client bound is only woken: its caller owns the reattach.
//
// On any failure the session is left as it was found. The one exception is a
// host that answers over ssh while its agent-server does not: rebuilding that
// transport drops the client first, so the row carries the durable pause marker
// until the rebuild succeeds. The marker is what keeps a half-rebuilt row from
// reading as "never provisioned", and the next operation retries from it.
//
// exclusive, when set, runs that rebuild as the session's only operation, or
// refuses to: a kill or a swap must not commit halfway through it. It is called
// with the pause gate held, so it must not wait for an operation that may itself
// be waiting on the gate.
func (i *Instance) WakeUnreachableHost(ctx context.Context, persist func(*Instance) error, exclusive func(rebuild func() error) error) error {
	resumeCmd, err := i.resumeCommand()
	if err != nil {
		return err
	}
	wakeCtx, wake, release, err := i.claimHostWake(ctx, false)
	if err != nil {
		return err
	}
	defer release()
	log.InfoLog.Printf("session %q: its host is unreachable and af did not pause it; running resume_cmd in case it was paused or stopped outside af", i.Title)
	if err := i.runHostResume(wakeCtx, wake, resumeCmd); err != nil {
		return err
	}
	i.mu.RLock()
	killed, bound := i.userKilled, i.remoteClient != nil
	i.mu.RUnlock()
	switch {
	case killed:
		return fmt.Errorf("%w: the session was killed while it ran", ErrHostWakeNotRun)
	case !bound:
		return nil
	}
	return i.reconnectWokenHost(wakeCtx, persist, exclusive)
}

// reconnectWokenHost proves a bound session's agent-server answers again after
// resume_cmd, rebuilding the transport only when the host itself is reachable
// and the agent-server on it is not.
func (i *Instance) reconnectWokenHost(ctx context.Context, persist func(*Instance) error, exclusive func(rebuild func() error) error) error {
	if i.wokenHostAnswers(ctx) {
		i.noteWokenHostReconnected()
		return nil
	}
	p := i.hookTransportProvisioner()
	if p == nil {
		// launch_cmd: the recorded URL is the whole transport, so there is
		// nothing to rebuild. The status sweep keeps asking it.
		return errors.New("resume_cmd succeeded, but the session's agent-server still does not answer")
	}
	if _, err := p.Run(sshShortStepTimeout, "true", nil, true); err != nil {
		// The network, not the sandbox. The supervisor recovers this by itself the
		// moment the path heals, so its transport must not be touched.
		return fmt.Errorf("resume_cmd succeeded, but the host still does not answer over ssh: %w; af keeps re-dialing it", err)
	}
	rebuild := func() error { return i.rebuildWokenTransport(persist, OpNone) }
	if exclusive == nil {
		return rebuild()
	}
	return exclusive(rebuild)
}

// rebuildWokenTransport replaces the transport of a host that answers ssh but
// whose agent-server does not, behind the durable pause marker. It is reached
// after resume_cmd and from a restore that ran none, so its errors claim
// neither. held is the operation fence the caller raised itself, if any.
func (i *Instance) rebuildWokenTransport(persist func(*Instance) error, held InFlightOp) error {
	i.mu.Lock()
	if err := i.heldFenceErrLocked(held); err != nil {
		i.mu.Unlock()
		return err
	}
	i.paused = &PausedData{Since: time.Now(), Reason: "reconnecting to a host that was paused or stopped outside af"}
	i.touchLocked()
	i.mu.Unlock()
	if persist != nil {
		if err := persist(i); err != nil {
			i.clearPausedMarker()
			return fmt.Errorf("the host answers over ssh, but its transport was not rebuilt: the pause marker could not be persisted: %w", err)
		}
	}
	i.quiesceRemoteTransport()
	if err := i.rebindHookTransport(persist); err != nil {
		if i.UserKilled() {
			return fmt.Errorf("%w: the session was killed while it reconnected", ErrHostWakeNotRun)
		}
		// The host answered ssh, so it is awake; the rebind failed over a
		// reachable host this durable marker now covers. The daemon's
		// in-memory reconnectOwed arms on this path's failure (settleHostWake's
		// stillPaused), but it is lost on a daemon restart and the startup
		// reattach refuses paused rows — so nothing would re-derive the
		// obligation from disk. Stamp ReconnectOwed so a restart re-arms the
		// sweep, the same durable shape as the failed-pause_cmd recovery.
		i.mu.Lock()
		if i.paused != nil {
			i.paused.ReconnectOwed = true
			i.touchLocked()
		}
		i.mu.Unlock()
		if persist != nil {
			if perr := persist(i); perr != nil {
				log.WarningLog.Printf("session %q: the reconnect-owed flag could not be persisted after the failed woken-host rebind: %v — a daemon restart may not re-arm the sweep", i.Title, perr)
			}
		}
		return fmt.Errorf("the host answers over ssh, but the session could not be reconnected: %w; it stays paused and the reconnect sweep retries", err)
	}
	i.unlatchHookReap()
	i.clearPausedMarker()
	if persist != nil {
		if err := persist(i); err != nil {
			log.WarningLog.Printf("session %q: reconnected, but the marker clear could not be persisted: %v", i.Title, err)
		}
	}
	i.noteWokenHostReconnected()
	return nil
}

// heldFenceErr reports whether the session is still the one an operation holding
// fence held owns: not killed, and with exactly that fence in flight. Anything
// else means another operation took the row, and its transport is not touched.
func (i *Instance) heldFenceErr(held InFlightOp) error {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.heldFenceErrLocked(held)
}

func (i *Instance) heldFenceErrLocked(held InFlightOp) error {
	if i.userKilled {
		return fmt.Errorf("%w: the session was killed while it reconnected", ErrHostWakeNotRun)
	}
	if i.inFlightOp != held {
		return errors.New("the host answers over ssh, but another operation is using the session's transport, so it was not rebuilt")
	}
	return nil
}

// noteWokenHostReconnected settles what an answered reconnect proves, and sends
// the host the account token it slept through.
func (i *Instance) noteWokenHostReconnected() {
	i.ClearUnreachable()
	log.InfoLog.Printf("session %q: reconnected to its host after resume_cmd", i.Title)
	i.pushSyncedAccountOnWake()
}

func (i *Instance) clearPausedMarker() {
	i.mu.Lock()
	i.paused = nil
	i.touchLocked()
	i.mu.Unlock()
}

// wokenHostAnswers asks the bound agent-server whether it answers at all, for up
// to hostWakeAnswerWait. Any answer counts: what the agent is doing is the
// status sweep's question.
func (i *Instance) wokenHostAnswers(ctx context.Context) bool {
	deadline := time.Now().Add(hostWakeAnswerWait)
	for {
		if _, err := i.AgentServer().Alive(); err == nil {
			return true
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(hostWakeAnswerPoll)
	}
}

// ReconnectWokenRuntime binds an unbound hook runtime (HookRuntimeUnbound) after
// its host was woken, for either hook contract. The caller holds the session's
// operation lock.
func (i *Instance) ReconnectWokenRuntime(persist func(*Instance) error) error {
	if !i.HookRuntimeUnbound() {
		return ErrReattachIneligible
	}
	if err := i.rebindHookTransport(persist); err != nil {
		return err
	}
	i.pushSyncedAccountOnWake()
	return nil
}

// WakeForTeardown runs resume_cmd for a killed session whose teardown could not
// reach its host, and lets the next teardown attempt ask the provider again: a
// delete_cmd answer recorded while the host slept describes the sleeping host
// (#8339). It never rebinds the session; a killed row has nothing to reconnect.
func (i *Instance) WakeForTeardown(ctx context.Context) error {
	resumeCmd, err := i.resumeCommand()
	if err != nil {
		return err
	}
	wakeCtx, wake, release, err := i.claimHostWake(ctx, true)
	if err != nil {
		return err
	}
	defer release()
	log.InfoLog.Printf("session %q: its kill could not reach the host; running resume_cmd in case it is paused or stopped", i.Title)
	if err := i.runHostResume(wakeCtx, wake, resumeCmd); err != nil {
		return err
	}
	i.unlatchHookReap()
	return nil
}

// settleHostWakeBeforeTeardown keeps a teardown from racing a resume_cmd that
// could revive the host after delete_cmd closed it. A wake that was meant to
// reconnect the session is pointless now and is stopped; a wake that serves this
// kill is waited for.
func (i *Instance) settleHostWakeBeforeTeardown() {
	i.mu.RLock()
	wake := i.hostWake
	i.mu.RUnlock()
	if wake == nil {
		return
	}
	if !wake.forKill {
		wake.cancel()
	}
	<-wake.scriptDone
}

// cancelHostWake stops a speculative resume_cmd, whatever it serves, and waits
// for its script to be gone.
func (i *Instance) cancelHostWake() {
	i.mu.RLock()
	wake := i.hostWake
	i.mu.RUnlock()
	if wake == nil {
		return
	}
	wake.cancel()
	<-wake.scriptDone
}

// WakingUnreachableHost reports a speculative resume_cmd in flight. The outage it
// answers is still unexplained, so the status sweep keeps the unreachable flag,
// and with it how long the outage has lasted.
func (i *Instance) WakingUnreachableHost() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.hostWake != nil
}

// HostWakeFailure returns why the last resume_cmd af ran for this unreachable
// host failed, or "" when none did or the host has answered since.
func (i *Instance) HostWakeFailure() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.hostWakeFailure
}

func (i *Instance) setHostWakeFailure(text string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.setHostWakeFailureLocked(text)
}

// setHostWakeFailureLocked mirrors the failure onto the transport, whose own
// "never started listening" diagnostic leads with it. Callers hold i.mu.
func (i *Instance) setHostWakeFailureLocked(text string) {
	i.hostWakeFailure = text
	if be, ok := i.backend.(*HookBackend); ok && be.sandbox != nil {
		be.sandbox.hostWakeNote.Store(&text)
	}
}

// ExplainUnreachable puts a failed resume_cmd ahead of a probe's transport
// error, so the row names the likely cause and not only its symptom.
func (i *Instance) ExplainUnreachable(probeErr error) error {
	note := i.HostWakeFailure()
	if probeErr == nil || note == "" {
		return probeErr
	}
	return fmt.Errorf("%s; last probe: %w", note, probeErr)
}

// hostWakeFailureNote is the transport's copy of HostWakeFailure.
func (p *sandboxProvisioner) hostWakeFailureNote() string {
	if note := p.hostWakeNote.Load(); note != nil {
		return *note
	}
	return ""
}
