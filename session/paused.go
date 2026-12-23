package session

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/remoteenv"
	"github.com/sachiniyer/agent-factory/log"
)

// Pause on idle for hook-provisioned sandboxes (#5571 W11).
//
// A hook-provisioned sandbox keeps billing while it sits unused, and the
// provider's own auto-pause never fires once the sandbox joins a VPN — the
// guest's keepalive traffic counts as "use". So af decides idleness itself
// (the daemon's evaluator requires every idle condition to hold continuously
// for remote_hooks.pause_after), then SUSPENDS the transport and runs the
// operator's pause_cmd. While a row is paused it is NEVER probed and NEVER
// reported lost: its remoteClient is nil and its runtimeTeardown survives, so
// kill still reaches delete_cmd through the dead-remote shape.
//
// Resume is lazy and op-driven: any operation that needs the remote —
// attach, preview, send-prompt, tab ops, task/mail delivery, handoff,
// restore, archive — funnels through EnsureRemoteAwake first. It runs
// resume_cmd, re-establishes the transport (the provision_cmd path re-dials
// its ssh tunnel through the ordinary reattach; the launch_cmd path rebinds
// the endpoint launch_cmd printed), and only then lets the operation
// proceed. Concurrent resumes coalesce on one transition through the
// pauseGate singleflight; a suspend and a resume never overlap.
//
// The marker is DURABLE (InstanceData.Paused, kept by ForStorage — unlike
// Unreachable which is scrubbed): a daemon that restarts under a paused row
// must reload it paused, because only the marker separates a suspended host
// from a dead one. pausing/resuming are transition flags: in-memory only,
// they exist so the sweep and the surfaces can see a suspend/resume that is
// in flight without reading it as settled.

// PausedData is the durable record of a deliberately suspended remote
// session (#5571 W11): af quiesced this session's transport and ran its
// remote_hooks pause_cmd at Since. Reason is the one-line cause surfaces
// render (e.g. "idle for 15m").
type PausedData struct {
	Since  time.Time `json:"since"`
	Reason string    `json:"reason,omitempty"`
	// ReconnectOwed records that this marker was NOT left by a deliberate
	// idle suspend: a recovery ran resume_cmd (or an ssh probe) and proved
	// the host awake, and the transport rebind that followed failed — so the
	// durable marker stays over a REACHABLE host whose client is nil. The two
	// write sites are the failed-pause_cmd recovery in SuspendForIdlePause and
	// the woken-host rebuild in rebuildWokenTransport. The host is awake (or was
	// just proven so) but remoteClient is nil, so no status probe ever visits
	// the row to retrigger recovery, and an idle session never self-generates
	// the "next operation" those leave-the-marker branches once assumed. The
	// daemon's reconnect sweep must therefore drive the retry. Durable so a
	// daemon restart re-arms the sweep: the in-memory reconnectOwed the daemon
	// arms for the external-pause flavor is lost on restart, the failed-pause
	// flavor is never armed in-memory at all, and the startup reattach refuses
	// paused rows — so nothing else could re-derive the obligation from disk.
	// False for an ordinary idle pause (the feature must keep parking idle
	// rows, not wake every persisted-paused one at boot); cleared alongside the
	// marker when an op-driven resume succeeds.
	ReconnectOwed bool `json:"reconnect_owed,omitempty"`
}

// clonePausedData copies a pause marker — the projections copy out, so a
// snapshot can never alias the instance's live value.
func clonePausedData(p *PausedData) *PausedData {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

// The bounds on the operator's pause/resume scripts. Vars (not consts) so a
// test can shrink them, matching hookLaunchTimeout/hookDeleteTimeout above.
//
//   - hookPauseTimeout is tight: pause_cmd must be quick — it only tells the
//     provider to suspend, and a script that has not answered in two minutes
//     is wedged, not thinking.
//   - hookResumeTimeout is deliberately generous: the contract measures a
//     resume at ~1.2s on a warm worker but 4–5 minutes on a cold one, and a
//     resume that timed out just under the host's wake would fail an
//     operation the host was about to serve. resume_cmd's contract is to
//     exit 0 only once the host is reachable again, so the bound exists to
//     catch a genuinely wedged provider, not to hurry a cold start.
var (
	hookPauseTimeout  = 2 * time.Minute
	hookResumeTimeout = 10 * time.Minute
)

// --- live-state accessors ------------------------------------------------

// IsPaused reports whether this session is durably recorded as suspended by
// its remote_hooks pause_cmd.
func (i *Instance) IsPaused() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.paused != nil
}

// PausedSnapshot returns a detached copy of the pause marker, or nil.
func (i *Instance) PausedSnapshot() *PausedData {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.paused == nil {
		return nil
	}
	cp := *i.paused
	return &cp
}

// IsResuming reports whether a resume transition is in flight — the state
// surfaces render while an operation waits out a cold worker.
func (i *Instance) IsResuming() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.resuming
}

// PauseTransitioning reports whether the row is in ANY pause state — paused,
// mid-suspend, or mid-resume. The status sweep leaves all three alone: a
// paused row must never be probed (a suspended host answers nothing, and a
// failed probe would read a deliberate pause as an outage), and a row
// mid-transition must not be judged on a transport that is being rebuilt.
func (i *Instance) PauseTransitioning() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.paused != nil || i.pausing || i.resuming
}

// ReconcilePaused installs the loader's persisted pause marker (or clears
// it). Returns true when the live value changed.
func (i *Instance) ReconcilePaused(p *PausedData) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	same := (i.paused == nil && p == nil) ||
		(i.paused != nil && p != nil && i.paused.Since.Equal(p.Since) && i.paused.Reason == p.Reason && i.paused.ReconnectOwed == p.ReconnectOwed)
	if same {
		return false
	}
	if p == nil {
		i.paused = nil
	} else {
		cp := *p
		i.paused = &cp
	}
	return true
}

// ReconcileResuming installs the loader's resuming flag. It exists for
// parity with the reconcile surface; resuming is transition state that is
// never persisted, so the only live writer is resumeRemote.
func (i *Instance) ReconcileResuming(v bool) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.resuming == v {
		return false
	}
	i.resuming = v
	return true
}

// NoteExternalContact stamps that an operation or a client attach targeted
// this session. The idle evaluator requires no such contact for the whole
// pause_after window, and EnsureRemoteAwake stamps every gated op — so a
// session anything touched is never inside its quiet window.
func (i *Instance) NoteExternalContact() {
	i.mu.Lock()
	i.lastExternalContact = time.Now()
	i.mu.Unlock()
}

// LastExternalContact returns the last stamped op/client contact, zero when
// none has landed since the row was (re)built. A zero stamp reads as "long
// ago" for the idle window — a freshly loaded row whose idle conditions
// already hold should not have to wait for a first op to start aging.
func (i *Instance) LastExternalContact() time.Time {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.lastExternalContact
}

// remoteStreamsActive counts the live client streams this session's remote
// agent-server is fanning out — PTY subscribers on every broker plane plus
// open loopback relays. 0 for a local session, a row whose server was never
// built, or a paused row (whose server was dropped at suspend).
func (i *Instance) remoteStreamsActive() int {
	i.mu.RLock()
	srv, ok := i.agentSrv.(*remoteAgentServer)
	i.mu.RUnlock()
	if !ok {
		return 0
	}
	return srv.activeStreams()
}

// RemoteStreamsActive is the evaluator's exported read of remoteStreamsActive:
// the "no client is attached or streaming" leg of the idle verdict.
func (i *Instance) RemoteStreamsActive() int { return i.remoteStreamsActive() }

// IsHookRemote reports whether this session runs on the remote-hooks backend —
// the only kind the idle-pause evaluator ever suspends (#5571 W11 is scoped to
// hook-provisioned sandboxes; docker/ssh keep their own lifecycle story).
func (i *Instance) IsHookRemote() bool {
	_, ok := i.currentBackend().(*HookBackend)
	return ok
}

// --- the pause gate -------------------------------------------------------

// pauseTransition is one in-flight suspend or resume: done is the release
// broadcast every waiter parks on, and err is the transition's result —
// written before done closes, so a waiter that joined the transition shares
// its outcome instead of re-running it. A failed resume in particular must
// reach every parked waiter directly: without it each wakes, sees the row
// still paused, and queues its own full resume — sequential ten-minute
// attempts behind one provider outage. An operation arriving after the gate
// released still claims a fresh attempt, which is what makes a transient
// failure retryable.
type pauseTransition struct {
	done chan struct{}
	err  error
}

// pauseGate serializes suspend and resume and coalesces concurrent resumes:
// it is non-nil exactly while a transition holds the session, and closing its
// done channel is the release broadcast every waiter parks on — a waiter that
// wakes re-evaluates the row (or takes a failed resume's shared error), which
// is how a resume arriving during an in-flight resume joins the finished
// transition, and a suspend never starts over one (SuspendForIdlePause
// refuses a busy gate). Guarded by its own pauseGateMu, separate from i.mu,
// because waiters block on the channel for minutes and i.mu is the session's
// hot lock.

// EnsureRemoteAwake is the op-level resume gate (#5571 W11): every operation
// that needs this session's remote — attach/stream/preview/send-prompt, tab
// ops, task or mail delivery, handoff, restore, archive — calls it first and
// proceeds only when it returns nil. It stamps the op's contact (which is
// also what keeps the session out of the idle window), waits out any
// transition already in flight, and runs resume_cmd + the transport rebind
// when the row is paused — once, with concurrent callers coalescing on the
// same transition.
//
// Kill and the status sweep deliberately do NOT call it: kill's delete_cmd
// closes a paused host without waking it, and a probe must never be what
// wakes a session af paused. A host af did NOT pause has no marker to act on
// here; external_pause.go covers it.
//
// ctx bounds only the WAIT for an in-flight transition — resume_cmd itself
// runs on hookResumeTimeout so an operation's abandoned client cannot
// SIGKILL a provider resume mid-flight.
func (i *Instance) EnsureRemoteAwake(ctx context.Context, persist func(*Instance) error) error {
	i.NoteExternalContact()
	for {
		i.pauseGateMu.Lock()
		gate := i.pauseGate
		if gate == nil {
			i.mu.Lock()
			paused := i.paused
			i.mu.Unlock()
			if paused == nil {
				i.pauseGateMu.Unlock()
				return nil // awake, no transition in flight
			}
			// Claim the resume: one transition, every other caller joins on it.
			transition := &pauseTransition{done: make(chan struct{})}
			i.pauseGate = transition
			i.pauseGateMu.Unlock()
			err := i.resumeRemote(persist)
			i.pauseGateMu.Lock()
			transition.err = err
			close(transition.done)
			i.pauseGate = nil
			i.pauseGateMu.Unlock()
			return err
		}
		i.pauseGateMu.Unlock()
		// A transition is in flight — resume or suspend. Wait for its release
		// and loop: after a suspend the row is paused and this op becomes the
		// resume owner; after a successful resume it is awake and the loop
		// returns; a FAILED resume hands its error to every parked waiter so a
		// provider outage does not become sequential ten-minute attempts — the
		// next operation after that still claims a fresh transition, which is
		// what keeps a transient failure retryable.
		select {
		case <-gate.done:
			if gate.err != nil {
				return gate.err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// --- quiesce + suspend ----------------------------------------------------

// hookProvisioner returns the provisioner of a remote-hook session, or nil.
func (i *Instance) hookProvisioner() *hookProvisioner {
	if be, ok := i.currentBackend().(*HookBackend); ok {
		return be.provisioner
	}
	return nil
}

// hookTransportProvisioner returns the sandboxProvisioner driving a
// provision_cmd hook session's ssh tunnel — the transport suspend/resume
// target. nil for launch_cmd (whose endpoint is a direct URL, rebound at
// resume from the recorded value) and for non-hook backends.
func (i *Instance) hookTransportProvisioner() *sandboxProvisioner {
	if be, ok := i.currentBackend().(*HookBackend); ok {
		return be.sandbox
	}
	return nil
}

// unlatchHookReap drops the memoized "the host was deleted" answer on every
// provisioner this session owns — the launch_cmd provisioner and, for
// provision_cmd, the transport provisioner on the backend. A wake that just
// brought the host back invalidates every such answer an earlier teardown
// recorded: the next reap must reach the provider again, not replay it.
func (i *Instance) unlatchHookReap() {
	if hp := i.hookProvisioner(); hp != nil {
		hp.unlatchReap()
	}
	if sp := i.hookTransportProvisioner(); sp != nil {
		sp.unlatchReap()
	}
}

// hookRunFacts assembles the environment and slug a hook script runs under —
// the same facts delete_cmd's reap composes, so pause_cmd/resume_cmd get the
// contract's "same arguments as delete_cmd".
func (i *Instance) hookRunFacts() (agent string, selectors, passthrough []string, injected []remoteenv.Var, slug string) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	be, ok := i.backend.(*HookBackend)
	if !ok || be.provisioner == nil {
		return "", nil, nil, nil, Slugify(i.Title)
	}
	p := be.provisioner
	// resolveAuthSelectors lazily materializes the selector list; the reap
	// serializes the same call under reapMu, so take it here too.
	p.reapMu.Lock()
	p.resolveAuthSelectors()
	agent, selectors, passthrough, injected, slug = p.environmentAgent(),
		append([]string(nil), p.authSelectors...),
		append([]string(nil), p.spec.SessionEnvPassthrough...),
		p.injectedEnvForScript(), p.slug
	p.reapMu.Unlock()
	if slug == "" {
		slug = Slugify(i.Title)
	}
	return agent, selectors, passthrough, injected, slug
}

// pauseHooks re-resolves this session's repo config so pause/resume read the
// CURRENT hooks — not the copy provision ran under — matching how the
// account-swap and reprovision paths reach the same config.
func (i *Instance) pauseHooks() (*config.RemoteHooks, error) {
	i.mu.RLock()
	path := i.Path
	i.mu.RUnlock()
	rc, err := resolveRepoConfig(path)
	if err != nil {
		return nil, err
	}
	if rc == nil {
		return nil, nil
	}
	return rc.RemoteHooks, nil
}

// quiesceRemoteTransport performs the contract's suspend steps 1–2: stop
// af's own probes, keepalives and port-forwards to the session — drop the
// fanned-out remote server (closing every relay conn and stopping every
// capture's WS upstream), idle-close the REST client's pooled connections —
// then close the ssh tunnel generation. Called only by the idle-pause path,
// under the pause gate, so nothing inside races an op through the transport
// it is cutting.
//
// remoteClient is nilled with agentSrv so a kill racing the suspend builds
// the dead-remote shape — whose Kill runs the surviving runtimeTeardown —
// instead of a client to a transport being torn down.
func (i *Instance) quiesceRemoteTransport() {
	i.mu.Lock()
	srv := i.agentSrv
	rc := i.remoteClient
	// Preserve the advertised tab capability across the suspension (#5571
	// W11): the advertisement cache rides agentSrv, which is about to be
	// dropped — without the projection the tab-kind gate would refuse
	// shell/process tabs before the op could reach the resume gate that
	// wakes the host.
	if i.offBoxTabAPILocked() {
		i.projectedTabManagement = true
	}
	i.agentSrv = nil
	i.remoteClient = nil
	i.mu.Unlock()
	if rs, ok := srv.(*remoteAgentServer); ok {
		rs.quiesce()
	}
	if rc != nil {
		rc.closeIdleConnections()
	}
	if p := i.hookTransportProvisioner(); p != nil {
		p.suspendTransport()
	}
}

// SuspendForIdlePause runs the idle pause (#5571 W11): verify the row is
// still pause-eligible inside the gate, persist the durable marker FIRST —
// a suspend that cannot be recorded is refused outright, because a daemon
// death after quiesce would otherwise reload an unmarked row over a
// suspended host, probe it absent, and let automatic recovery destroy it —
// then quiesce the transport and run pause_cmd. persist is the daemon's
// instances.json checkpoint writer; nil leaves the marker in memory (tests).
//
// The eligibility re-check is what keeps an operation from being paused out
// from under itself: the evaluator's continuous-idle verdict can be seconds
// stale by the time the gate is taken, and EnsureRemoteAwake stamps every
// gated op's contact — so a fresh lastExternalContact, a live stream, or a
// kill that raced in all abort the suspend BEFORE the transport is cut.
//
// On a pause_cmd failure the recovery runs resume_cmd, rebuilds the
// transport, and only then clears the durable marker — af cannot tell
// whether the provider heard the script at all, so the intent stays durable
// until the host is provably reachable again. Returns (paused, err).
func (i *Instance) SuspendForIdlePause(hooks *config.RemoteHooks, window time.Duration, persist func(*Instance) error) (bool, error) {
	if hooks == nil || hooks.PauseCmd == "" {
		return false, nil
	}
	i.pauseGateMu.Lock()
	if i.pauseGate != nil {
		// A transition is in flight; the next sweep re-evaluates.
		i.pauseGateMu.Unlock()
		return false, nil
	}
	i.mu.Lock()
	eligible := i.paused == nil && !i.userKilled && i.remoteClient != nil
	i.mu.Unlock()
	if !eligible {
		i.pauseGateMu.Unlock()
		return false, nil
	}
	transition := &pauseTransition{done: make(chan struct{})}
	i.pauseGate = transition
	i.pauseGateMu.Unlock()
	defer func() {
		i.pauseGateMu.Lock()
		// A suspend carries no shared failure: its waiters re-evaluate the row
		// (paused → they become resume owners; unpaused → they proceed) — the
		// failed-transition result is the resume's alone.
		close(transition.done)
		i.pauseGate = nil
		i.pauseGateMu.Unlock()
		i.mu.Lock()
		i.pausing = false
		i.mu.Unlock()
	}()
	i.mu.Lock()
	i.pausing = true
	i.mu.Unlock()

	// Still-eligible check inside the gate: the window between the
	// evaluator's verdict and this point admits a landing op, a subscribing
	// client, a kill, or a turn the agent started since — a pause taken over
	// any of them either parks a live client behind a dead transport, papers
	// over a teardown, or suspends a host whose work is still outstanding.
	i.mu.RLock()
	userKilled := i.userKilled
	freshContact := time.Since(i.lastExternalContact) < window
	stillIdle := i.liveness == LiveReady
	i.mu.RUnlock()
	if userKilled || freshContact || i.remoteStreamsActive() > 0 || !stillIdle {
		return false, nil
	}

	// Durable intent BEFORE the destructive steps (#5571 W11): the marker is
	// persisted while the transport is still up, so a daemon that dies
	// anywhere in quiesce or pause_cmd — including the whole pause_cmd
	// runtime — reloads a PAUSED row over its host. A paused row is never
	// probed (the sweep short-circuits on it), so the suspended host can
	// never read as never-provisioned and license the automatic reap that
	// destroys user work; the next op's resume gate runs resume_cmd, which
	// is a no-op on a still-running host. Without the write the window is
	// fatal: the row reloads unpaused over a suspended host, the probe
	// answers "not provisioned," and recovery reaps it.
	i.mu.Lock()
	if i.userKilled {
		i.mu.Unlock()
		return false, nil
	}
	i.paused = &PausedData{Since: time.Now(), Reason: "idle for " + pauseWindowText(window)}
	i.touchLocked()
	i.mu.Unlock()
	if persist != nil {
		if perr := persist(i); perr != nil {
			// The intent could not be made durable — refuse the suspend rather
			// than recreate the unmarked-suspended-host hole. Nothing has been
			// cut or run yet, so the refusal is a plain clear of the marker.
			i.mu.Lock()
			i.paused = nil
			i.touchLocked()
			i.mu.Unlock()
			return false, fmt.Errorf("session %q: the pause marker could not be persisted (%v) — the suspension was refused, not run", i.Title, perr)
		}
	}

	// Steps 1–2 of the contract: quiesce, then close the tunnel.
	i.quiesceRemoteTransport()

	// Step 3: pause_cmd, same --name <slug> argument shape delete_cmd gets.
	agent, selectors, passthrough, injected, slug := i.hookRunFacts()
	out, pauseCmd, err := runHookScriptWithResolvedEnvironment(hookPauseTimeout, true, hooks.PauseCmd,
		agent, selectors, passthrough, injected, "--name", slug)
	if err != nil {
		// A failed pause_cmd is killed only at the SCRIPT — its provider CLI
		// child survives in the group the script led (Setpgid in the runner),
		// and left running it can still suspend the host AFTER this recovery
		// clears the marker — the unmarked-suspended-host hole all over
		// again.
		killHookScriptGroup(pauseCmd)
		// The provider may have suspended anyway — a script that fails AFTER
		// its suspend call leaves a host this row can never reach. Run
		// resume_cmd first to wake a possibly-suspended host (it is the
		// provider's own API, not the dead transport), THEN rebuild the
		// transport, and only then clear the durable intent — in that order,
		// because the marker is the only thing keeping an unreached host
		// resumable across a daemon death anywhere in this recovery.
		if hooks.ResumeCmd != "" {
			if rout, rcmd, rerr := runHookScriptWithResolvedEnvironment(hookResumeTimeout, true, hooks.ResumeCmd,
				agent, selectors, passthrough, injected, "--name", slug); rerr != nil {
				killHookScriptGroup(rcmd)
				log.WarningLog.Printf("session %q: pause_cmd failed (%v) AND resume_cmd could not confirm the host: %v%s — the sandbox may be left suspended", i.Title, err, rerr, hookOutputSuffix(rout.CombinedDiagnostic(), rout.injected))
			}
		}
		rebindErr := i.rebindHookTransport(persist)
		if rebindErr != nil {
			// resume_cmd just proved the host awake, but the transport rebind
			// failed and this durable marker now sits over a REACHABLE host
			// nothing will revisit: the status sweep skips paused rows, and an
			// idle session never generates "the next operation" the marker was
			// left for — so without an armed driver the row strands indefinitely
			// over a billing host. Stamp ReconnectOwed so the daemon's reconnect
			// sweep drives the retry, and make it durable so a daemon restart
			// re-arms it: the in-memory reconnectOwed the external-pause path
			// arms is never armed for this flavor and is lost on restart anyway.
			i.mu.Lock()
			if i.paused != nil {
				i.paused.ReconnectOwed = true
				i.touchLocked()
			}
			i.mu.Unlock()
			if persist != nil {
				if perr := persist(i); perr != nil {
					log.WarningLog.Printf("session %q: the reconnect-owed flag could not be persisted after the failed-pause rebind: %v — a daemon restart may not re-arm the sweep", i.Title, perr)
				}
			}
			log.WarningLog.Printf("session %q: pause_cmd failed (%v) AND the transport could not be rebuilt: %v — the pause marker stays durable; the reconnect sweep will retry", i.Title, err, rebindErr)
		}
		// A kill that landed anywhere in this recovery owns the row now — and
		// its teardown may have fired while the host was still suspended,
		// BEFORE this arm's wake could bring it back. The same compensation
		// resumeRemote applies to a mid-resume kill runs here too, and it runs
		// whether or not the rebind landed (delete_cmd is the host's own
		// contract — it needs no transport): drop the reap latch first so the
		// delete really reaches the provider instead of replaying a pre-wake
		// answer, then tear the recovered host down.
		i.unlatchHookReap()
		i.mu.Lock()
		if i.userKilled {
			td := i.runtimeTeardown
			i.mu.Unlock()
			if td != nil {
				if terr := td(); terr != nil {
					log.WarningLog.Printf("session %q: teardown of a host recovered under a kill failed: %v", i.Title, terr)
				}
			}
			return false, fmt.Errorf("session %q was killed while a failed pause_cmd's recovery ran — the recovered host was torn back down", i.Title)
		}
		i.mu.Unlock()
		if rebindErr == nil {
			i.mu.Lock()
			i.paused = nil
			i.touchLocked()
			i.mu.Unlock()
			if persist != nil {
				if cerr := persist(i); cerr != nil {
					log.WarningLog.Printf("session %q: the failed pause's marker-clear could not be persisted: %v — a restart will resume a live host once", i.Title, cerr)
				}
			}
			log.WarningLog.Printf("session %q: pause_cmd failed; reconnected and left running: %v", i.Title, err)
		}
		return false, fmt.Errorf("pause_cmd failed for session %q: %w%s", i.Title, err, hookOutputSuffix(out.CombinedDiagnostic(), out.injected))
	}

	// A kill that landed while the script ran owns the row now — its
	// teardown already deletes the host — so the pause is not reported over
	// a tombstone. The marker's durability is already the kill's own
	// overwrite's problem, not ours.
	i.mu.Lock()
	if i.userKilled {
		i.mu.Unlock()
		return false, nil
	}
	i.touchLocked()
	i.mu.Unlock()
	// A paused row is deliberately silent, not an outage — drop any live
	// unreachable observation the flag so surfaces and the debounce agree.
	i.ClearUnreachable()
	log.InfoLog.Printf("session %q: paused idle remote sandbox via pause_cmd (%s)", i.Title, i.paused.Reason)
	return true, nil
}

// pauseWindowText renders the idle window for the reason line: whole hours
// and minutes read like the config value ("15m", "1h"), anything else falls
// back to the duration string.
func pauseWindowText(window time.Duration) string {
	switch {
	case window >= time.Hour && window%time.Hour == 0:
		return strconv.Itoa(int(window/time.Hour)) + "h"
	case window >= time.Minute && window%time.Minute == 0:
		return strconv.Itoa(int(window/time.Minute)) + "m"
	default:
		return window.String()
	}
}

// --- resume ---------------------------------------------------------------

// resumeRemote is the single transition every EnsureRemoteAwake coalesces
// on: run resume_cmd (whose contract is to exit 0 only once the host is
// reachable), rebuild the transport, then clear the durable marker. The
// marker is cleared only after the transport answers — a resume whose rebind
// fails keeps the row paused so the next op retries the whole transition,
// which is what makes a cold worker's mid-resume failure self-healing.
func (i *Instance) resumeRemote(persist func(*Instance) error) error {
	i.mu.Lock()
	i.resuming = true
	i.mu.Unlock()
	defer func() {
		i.mu.Lock()
		i.resuming = false
		i.mu.Unlock()
	}()

	hooks, err := i.pauseHooks()
	if err != nil {
		return fmt.Errorf("session %q is paused but its remote_hooks could not be re-resolved: %w", i.Title, err)
	}
	var resumeCmd string
	if hooks != nil {
		resumeCmd = hooks.ResumeCmd
	}
	// A ReconnectOwed marker is not a suspended host: it records one that was
	// proven awake and whose transport rebind failed, so a project with no
	// resume_cmd (a provision_cmd host af never pauses, #8672) retries the
	// rebind alone. Any other marker still needs resume_cmd to wake its host.
	i.mu.Lock()
	reconnectOnly := resumeCmd == "" && i.paused != nil && i.paused.ReconnectOwed
	i.mu.Unlock()
	if resumeCmd == "" && !reconnectOnly {
		return fmt.Errorf("session %q is paused but remote_hooks.resume_cmd is no longer configured — restore the key (or run delete_cmd and re-provision the session)", i.Title)
	}
	if !reconnectOnly {
		agent, selectors, passthrough, injected, slug := i.hookRunFacts()
		out, resumeProc, err := runHookScriptWithResolvedEnvironment(hookResumeTimeout, true, resumeCmd,
			agent, selectors, passthrough, injected, "--name", slug)
		if err != nil {
			// Same hole the failed pause_cmd quiesce closes: the script is dead
			// but a provider CLI it spawned survives in its group, able to keep
			// acting on the host — overlapping a retry's resume or finishing a
			// wake after a kill deleted this row. Stop the group before the
			// transition is released.
			killHookScriptGroup(resumeProc)
			return fmt.Errorf("session %q: resume_cmd failed: %w%s — the session stays paused; fix resume_cmd or the provider and retry", i.Title, err, hookOutputSuffix(out.CombinedDiagnostic(), out.injected))
		}
	}
	if err := i.rebindHookTransport(persist); err != nil {
		// Reattachment fails on a killed row by construction — the reattach
		// refuses userKilled — so the kill compensation cannot ride only the
		// success path: a provider wake that finished after the kill's
		// delete_cmd would leave the revived sandbox running unowned.
		if i.compensateKilledResume() {
			return fmt.Errorf("session %q was killed while it resumed — the revived host was torn back down", i.Title)
		}
		if reconnectOnly {
			return fmt.Errorf("session %q is still unreachable: %w — it stays paused; the reconnect sweep and the next operation retry", i.Title, err)
		}
		return fmt.Errorf("session %q: resume_cmd succeeded but the session is still unreachable: %w — it stays paused; the next operation retries", i.Title, err)
	}
	// The host is provably alive again, so any earlier delete_cmd answer no
	// longer describes it: unlatch the reap so a teardown that runs now —
	// the kill-during-resume compensation below, or an ordinary later kill —
	// actually reaches the provider instead of replaying the pre-revive
	// answer.
	i.unlatchHookReap()
	if i.compensateKilledResume() {
		return fmt.Errorf("session %q was killed while it resumed — the resumed host was torn back down", i.Title)
	}
	i.mu.Lock()
	i.paused = nil
	i.touchLocked()
	i.mu.Unlock()
	if persist != nil {
		if perr := persist(i); perr != nil {
			log.WarningLog.Printf("session %q: resumed but the marker clear could not be persisted: %v", i.Title, perr)
		}
	}
	if reconnectOnly {
		log.InfoLog.Printf("session %q: reconnected to its remote sandbox", i.Title)
	} else {
		log.InfoLog.Printf("session %q: resumed remote sandbox via resume_cmd", i.Title)
	}
	// A paused scope takes no reconcile while the daemon's broker keeps
	// refreshing its account, and it holds no refresh token of its own: the
	// operation that woke it must find the current access token there, so the
	// push lands before this gate releases it (#8340).
	i.pushSyncedAccountOnWake()
	return nil
}

// compensateKilledResume runs the row's teardown once more when a kill landed
// while resume_cmd ran: the kill already owns this row's teardown — which may
// have fired BEFORE this resume brought the host back up — and a provider
// wake that completed after delete_cmd would otherwise leave the sandbox
// running with no owning row. The reap is unlatched first so the re-run
// reaches the provider instead of replaying the earlier delete answer —
// delete_cmd is the host's own delete contract, and re-running it against an
// already-deleted host is the provider's no-op. The killed row takes no
// marker-clear and no checkpoint. Returns true when the row is userKilled,
// so the resume reports the kill rather than a reachability failure or a
// success.
func (i *Instance) compensateKilledResume() bool {
	i.mu.Lock()
	killed := i.userKilled
	td := i.runtimeTeardown
	i.mu.Unlock()
	if !killed {
		return false
	}
	i.unlatchHookReap()
	if td != nil {
		if terr := td(); terr != nil {
			log.WarningLog.Printf("session %q: teardown of a host resumed under a kill failed: %v", i.Title, terr)
		}
	}
	return true
}

// --- the process-tree CPU evidence -----------------------------------------

// TreeCPUFeature is the /v1/health feature token an in-sandbox agent-server
// advertises when it serves /v1/agent/cpu (#5571 W11). The evaluator does not
// gate on it — a route-missing answer is already "CPU unknown" — the token is
// for operators and diagnostics reading the advertisement.
const TreeCPUFeature = "tree-cpu"

// RemoteResumeBudget returns the upper bound the resume contract grants a
// provider — the same number hookResumeTimeout enforces inside the session.
// Exported for the apiclient floor: a request that lands on a paused sandbox
// waits out the wake inside its RPC, so that call's REST budget must clear
// this plus the op's own delivery slack — otherwise the client reports a
// failure for work the daemon still completes, and a retry duplicates it.
func RemoteResumeBudget() time.Duration { return hookResumeTimeout }

// TreeCPUReading is one sample of the remote process tree's CPU clock for the
// idle-pause evaluator: cumulative user+system seconds, the remote wall clock
// the sample was taken at, the tree's process count, and the per-member
// breakdown the evaluator's debug log uses to name what kept a rate up. A
// rate falls out of two samples — cumulative counters survive tree churn
// that a per-process percentage would smear.
type TreeCPUReading struct {
	CPUSeconds float64
	At         time.Time
	Processes  int
	Members    []TreeCPUMemberSample
}

// TreeCPUMemberSample is one pane process's share of a TreeCPUReading —
// identity plus its cumulative CPU seconds, for diagnostics only.
type TreeCPUMemberSample struct {
	PID        int
	Comm       string
	CPUSeconds float64
}

// RemoteTreeCPU samples this session's remote process tree through the
// agent-server. A nil client (local session, paused row, dead remote) and a
// transport failure are both errors — the evaluator treats every one as
// "CPU unknown" and never pauses on it.
func (i *Instance) RemoteTreeCPU() (TreeCPUReading, error) {
	i.mu.RLock()
	rc := i.remoteClient
	i.mu.RUnlock()
	if rc == nil {
		return TreeCPUReading{}, fmt.Errorf("session %q has no remote agent-server to measure", i.Title)
	}
	resp, err := rc.treeCPU()
	if err != nil {
		return TreeCPUReading{}, err
	}
	reading := TreeCPUReading{CPUSeconds: resp.CPUSeconds, At: time.Unix(resp.AtUnix, 0), Processes: resp.Processes}
	for _, m := range resp.Members {
		reading.Members = append(reading.Members, TreeCPUMemberSample{PID: m.PID, Comm: m.Comm, CPUSeconds: m.CPUSeconds})
	}
	return reading, nil
}

// killHookScriptGroup SIGKILLs the process group a failed hook script led
// (Setpgid in the runner): the script itself just returned, but a provider
// CLI it spawned survives in that group and can keep acting on the host
// after the caller releases the transition. The pgid is fresh — the script
// just exited — so signalling its group is the same safe signal
// quiesceLaunchGroup makes for launch_cmd: an empty group answers ESRCH,
// which is the common case and not a failure.
func killHookScriptGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// rebindHookTransport re-establishes the transport a suspend (or a failed
// pause_cmd) cut. For provision_cmd that is the ordinary sandbox reattach —
// the spawn gate is lifted first so the re-dial may spawn. For launch_cmd
// there is no tunnel to reattach: the endpoint the script printed at launch
// is re-proven with an alive check and rebound, the same bound the reattach
// performs for every other runtime.
func (i *Instance) rebindHookTransport(persist func(*Instance) error) error {
	if p := i.hookTransportProvisioner(); p != nil {
		// A W1.4 restart checkpoints the provisioner's live identity durably
		// BEFORE it spawns — but only daemon-startup reattach installs that
		// writer, so a provision_cmd row created since startup would restart
		// a crashed agent-server with checkpoints that silently write
		// nothing: a daemon that exits mid-resume then reloads a row naming
		// the OLD server, which the next resume can neither reach nor
		// replace (the pid file names the live replacement). Seed the writer
		// from the transition's own persist when none was installed.
		if persist != nil {
			i.mu.Lock()
			if p.persistIdentity == nil {
				p.persistIdentity = persist
			}
			i.mu.Unlock()
		}
		p.resumeTransport()
		if err := i.reattachSandbox(); err != nil {
			return err
		}
		i.warmBoundServerFeatures()
		return nil
	}
	hp := i.hookProvisioner()
	if hp == nil {
		return errors.New("no hook provisioner is bound")
	}
	if hp.endpoint == nil {
		return errors.New("no agent-server endpoint was recorded for this session")
	}
	endpoint := *hp.endpoint
	rc, err := newRemoteAgentClient(endpoint, i.Title)
	if err != nil {
		return err
	}
	// The probe client exists only to prove reachability — bindProvisionResult
	// builds the one the row keeps. Drop its pooled conns rather than let them
	// idle to GC.
	defer rc.closeIdleConnections()
	if _, aerr := (&remoteAgentServer{rc: rc}).Alive(); aerr != nil {
		return fmt.Errorf("the agent-server did not answer: %w", aerr)
	}
	i.mu.RLock()
	res := ProvisionResult{
		Backend:             i.backend,
		Endpoint:            &endpoint,
		Teardown:            i.runtimeTeardown,
		CallbackUnavailable: i.callbackUnavailable,
		AgentConfigSkipped:  append([]string(nil), i.agentConfigSkipped...),
		SetupHookFailed:     i.setupHookFailed,
		// Nothing re-injects remote_env on a resume — the recorded entries
		// are still the truth of what the sandbox runs with, the same class
		// of carried provision evidence as the rows above (#8241).
		RemoteEnv: append([]remoteenv.Entry(nil), i.remoteEnvEntries...),
	}
	i.mu.RUnlock()
	if err := i.bindProvisionResult(res); err != nil {
		return err
	}
	// Restore the roster the way reattachSandbox does on a positive answer:
	// a reloaded row stages its surviving tabs in pendingMetadataTabs and
	// starts empty — materialize them, seed the agent tab when nothing
	// survived, and mark the row started so the sweep owns it again
	// (a paused row reloads inert; the sweep skips started=false). Running
	// is the conservative liveness until the first observation settles.
	i.materializeRestorableTabs()
	i.mu.Lock()
	i.started = true
	if len(i.Tabs) == 0 {
		i.Tabs = []*Tab{newRemoteAgentTab()}
		if i.reportedConversation.HasID() && i.setAgentConversationLocked(i.reportedConversation) {
			i.conversationUnpersisted = true
		}
	}
	i.appendPendingMetadataTabsLocked()
	i.liveness = LiveRunning
	i.touchLocked()
	i.mu.Unlock()
	i.warmBoundServerFeatures()
	return nil
}

// warmBoundServerFeatures resolves the freshly bound server's feature
// advertisement before a rebind returns: bindProvisionResult replaced
// remoteClient and cleared agentSrv, so a lazily-built remoteAgentServer
// answers offBoxTabAPI()'s dispatch "unknown" and sends a shell/process tab
// create down the local-spawn path — which fails its missing-tmux
// precondition — while the preserved projectedTabManagement admitted the op
// at preflight. One health fetch lands the bound server's real verdict in
// the cached server the spawn dispatch consults. The provision_cmd arm
// needs it as much as launch_cmd: its roster restore only warms the verdict
// when surviving tabs provoke it.
func (i *Instance) warmBoundServerFeatures() {
	if rs, ok := i.AgentServer().(*remoteAgentServer); ok {
		rs.featureVerdict(tabAPIFeature)
	}
}
