package session

import (
	"errors"
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/internal/remoteenv"
	"github.com/sachiniyer/agent-factory/internal/runtimetoken"
	"github.com/sachiniyer/agent-factory/log"
)

// ErrReattachIneligible reports a row reattach does not apply to: not a live
// ssh/sandbox/hook row, archived or tombstoned, already bound, or written before the
// runtime identity (#5571 W1.1) existed. Such rows keep today's inert path.
var ErrReattachIneligible = errors.New("session has no reattachable runtime identity")

// reattachProvisioner returns the provisioner of an ssh/sandbox/hook backend
// that persisted a complete runtime identity, or nil.
func reattachProvisioner(b Backend) *sandboxProvisioner {
	var p *sandboxProvisioner
	switch be := b.(type) {
	case *sandboxBackend:
		p = be.provisioner
	case *sshBackend:
		p = be.provisioner
	case *HookBackend:
		// The provision_cmd lane's transport (#5571 W11): any record that
		// persisted the machine + session dir restores this — account rows
		// and accountless ones alike, the latter so a paused row's resume
		// can re-dial. A launch_cmd or pre-field record answers nil.
		p = be.sandbox
	}
	if p == nil || p.tokenRef == "" || p.remoteAddr == "" || p.sessionDir == "" || p.sshCmd == "" {
		return nil
	}
	return p
}

// ReattachSandbox re-binds a persisted ssh/sandbox row to its still-running
// agent-server after a daemon restart (#5571 W1.5): it re-dials the -L forward
// to the persisted remote address, presents the token re-derived from the
// persisted ref and the daemon's runtime-identity key, and — only if the
// agent-server answers an alive probe — installs the live client and starts
// transport supervision. No provision or launch RPC is sent, so the agent is
// neither restarted nor re-cloned.
//
// On any failure the transport is dropped and the row is left exactly as the
// loader produced it (inert, Lost), so a later attempt or the existing
// restore path still works. ErrReattachIneligible means nothing was tried.
//
// A launch_cmd hook row persisted no transport of af's own, only the URL and
// token its script printed. If that endpoint still answers it is bound again
// (#8339).
func (i *Instance) ReattachSandbox() error {
	if i.MoveOwnsDestination() {
		// The startup reattach, the reconnect sweep and a manual restore all pass
		// here: an uncommitted move's destination is recovery's alone (#8656).
		return ErrReattachIneligible
	}
	i.mu.Lock()
	paused := i.paused != nil || i.pausing || i.resuming
	i.mu.Unlock()
	if paused {
		// A paused row is NOT an unbound one that needs a transport — its
		// transport was cut deliberately, and only an op-driven resume
		// (EnsureRemoteAwake → rebindHookTransport → reattachSandbox) may
		// rebuild it. Letting the restart sweep dial a suspended host would
		// stall on ssh's connect timeout AND could bind a live client over
		// the pause marker if an external actor woke it.
		return ErrReattachIneligible
	}
	if i.hookTransportProvisioner() == nil && i.HookRuntimeUnbound() {
		if err := i.rebindHookTransport(nil); err != nil {
			return fmt.Errorf("reattach %q: %w", i.Title, err)
		}
		return nil
	}
	return i.reattachSandbox()
}

// reattachEligibleLocked reports whether an unbound row may be reattached: it
// holds a cleanup handle, is not killed, archived or of unknown cleanup state,
// and did not start into an unknown state. A startup-unknown row is
// ineligible, except when it carries an in-flight swap record (#7793): the
// record is exactly what reattach exists to reconcile. Caller holds i.mu.
func (i *Instance) reattachEligibleLocked() bool {
	return i.remoteClient == nil && i.runtimeTeardown != nil && !i.userKilled &&
		(!i.startupStateUnknown || i.offBoxSwapInFlight != nil) && !i.runtimeCleanupStateUnknown && i.liveness != LiveArchived
}

// SandboxRuntimeUnbound reports an ssh/sandbox row that recorded a runtime on
// its host and could be reattached, but has no client: typically one whose host
// was down when the daemon started (#5571 W1.6). Nothing about such a row proves
// its workspace gone, so restore must reattach it or refuse, never replace it.
// Hook rows have their own wake path (HookRuntimeUnbound).
func (i *Instance) SandboxRuntimeUnbound() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.sandboxRuntimeUnboundLocked()
}

// sandboxRuntimeUnboundLocked is SandboxRuntimeUnbound. Caller holds i.mu. A row
// that still owes a preserved workspace (a failed adoption, rollbackAdoption) is
// not unbound: its restore retries the adoption, which keeps that workspace.
func (i *Instance) sandboxRuntimeUnboundLocked() bool {
	if _, hook := i.backend.(*HookBackend); hook || i.paused != nil {
		return false
	}
	if w := i.archivedWorkspace; w != nil && !w.Pushed && w.Dir != "" {
		return false
	}
	return i.reattachEligibleLocked() && reattachProvisioner(i.backend) != nil
}

// SetReattachTunnelForTest replaces the ssh tunnel a reattach opens for a row
// with a persisted runtime identity, so a test outside this package can stand in
// for a host without spawning ssh. A no-op for a row with no such identity.
func SetReattachTunnelForTest(i *Instance, open func(remoteAddr string) (*AgentServerEndpoint, error)) {
	if p := reattachProvisioner(i.currentBackend()); p != nil {
		p.startTunnelFn = open
	}
}

// AdmitUnboundForRestore marks an unbound ssh/sandbox row started, so a manual
// restore can take it through the ordinary fenced Lost path: the loader leaves
// such a row unstarted, and every recover action refuses that. It reports
// whether the row was admitted; the caller retracts the admission with
// RetractUnboundAdmission when the restore leaves the row unbound.
func (i *Instance) AdmitUnboundForRestore() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.started || !i.sandboxRuntimeUnboundLocked() {
		return false
	}
	i.started = true
	return true
}

// RetractUnboundAdmission undoes AdmitUnboundForRestore for a restore that
// replaced nothing: a row still unbound goes back to the unstarted shape the
// loader gave it, which keeps the automatic Lost loop away from it. A row the
// restore reaped or rebound is no longer unbound and is left as it is.
func (i *Instance) RetractUnboundAdmission() {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.sandboxRuntimeUnboundLocked() {
		i.started = false
	}
}

// reattachSandbox is the shared reattach body: the startup sweep reaches it
// through ReattachSandbox's eligibility check, and the idle-pause resume
// reaches it directly — a paused row is BY DEFINITION unbound with its
// teardown retained, which is what the eligibility check below requires.
func (i *Instance) reattachSandbox() error {
	i.mu.Lock()
	b := i.backend
	eligible := i.reattachEligibleLocked()
	i.mu.Unlock()
	p := reattachProvisioner(b)
	if !eligible || p == nil {
		return ErrReattachIneligible
	}

	key, err := runtimetoken.LoadKey()
	if err != nil {
		return fmt.Errorf("reattach %q: runtime-identity key unavailable: %w", i.Title, err)
	}
	token, err := runtimetoken.DeriveAgentServerToken(key, p.tokenRef)
	if err != nil {
		return fmt.Errorf("reattach %q: %w", i.Title, err)
	}

	// The callback (#5571 W3.6): re-register the credential the sandbox already
	// holds, then reopen the transport WITH its persisted -R. Neither needs the
	// sandbox's env file rewritten — the credential is re-derived, not reissued.
	callbackLost := i.restoreCallbackForReattach(p)

	// dial opens the transport to the recorded address and asks the agent-server
	// whether it is alive. aliveErr separates "the server did not answer over a
	// working transport" (restartable) from a transport that never opened.
	callbackConfirmed := false
	dial := func() (endpoint *AgentServerEndpoint, rc *remoteAgentClient, aliveErr, err error) {
		if p.startTunnelFn != nil {
			endpoint, err = p.startTunnelFn(p.remoteAddr)
			// The test seam has no -R to confirm: it stands in for a confirmed one.
			callbackConfirmed = true
		} else {
			// The old connection died with the daemon; a socket its sshd left behind
			// would fail the -R bind (ExitOnForwardFailure) for good.
			if p.callbackForwardPersisted() {
				p.clearStaleCallbackSocket()
			}
			var note string
			var withCallback bool
			endpoint, withCallback, note, err = p.openTunnelForReattach()
			if err == nil && note != "" && callbackLost == "" {
				callbackLost = note
			}
			callbackConfirmed = withCallback
		}
		if err == nil && endpoint == nil {
			err = errors.New("the tunnel transport returned no endpoint")
		}
		if err != nil {
			p.abandonUnadoptedTunnel()
			return nil, nil, nil, err
		}
		// The derived token is what proves identity — bound onto the endpoint
		// HERE, by the daemon that derived it: it is never adopted from a value
		// the remote reported (#5571 W1.1), and it is written only after the
		// endpoint's acceptor proves to be af's own ssh child (#7495).
		endpoint.Token = token
		rc, err = newRemoteAgentClient(*endpoint, i.Title)
		if err != nil {
			p.abandonUnadoptedTunnel()
			return nil, nil, nil, err
		}
		// The derived token is what proves identity: only the agent-server
		// launched with this session's file-supplied token accepts it.
		if _, aerr := (&remoteAgentServer{rc: rc}).Alive(); aerr != nil {
			p.abandonUnadoptedTunnel()
			return nil, nil, aerr, nil
		}
		return endpoint, rc, nil, nil
	}
	endpoint, rc, aliveErr, err := dial()
	if err != nil {
		return fmt.Errorf("reattach %q: %w", i.Title, err)
	}
	// A row carrying an in-flight swap record is reconciled for THAT swap id
	// before anything else on this transport (#7793): the request the previous
	// daemon sent may still commit on the host, and until the host answers for
	// it no agent-server may be restarted, provisioned, adopted, or bound —
	// and no agent may launch — on a row whose account identity is unproven.
	// A dead server can produce no verdict, so a record row whose server did
	// not answer fails here with its fence intact rather than restarting one.
	if i.InFlightOffBoxSwap() != nil {
		if aliveErr != nil {
			p.abandonUnadoptedTunnel()
			return fmt.Errorf("reattach %q: the agent-server did not answer, so the recorded swap cannot be reconciled: %w — the row stays fenced until a daemon restart reaches a live agent-server or `af sessions kill` removes it; no other verb lifts this fence (#7797)", i.Title, aliveErr)
		}
		settled, rerr := i.reconcileInFlightOffBoxSwap(&remoteAgentServer{rc: rc, inst: i}, p)
		switch {
		case rerr == nil:
		case settled:
			// The verdict landed but its checkpoint did not: the settle
			// stands in memory and the settlement retry owns the write, so
			// the row binds normally.
			log.WarningLog.Printf("reattach %q: the reconciled swap's checkpoint did not land (the settlement poll retries): %v", i.Title, rerr)
		default:
			p.abandonUnadoptedTunnel()
			return fmt.Errorf("reattach %q: %w", i.Title, rerr)
		}
	}
	// persistIdentity writes the provisioner's live identity (PID, address,
	// adoption debt) onto the row's cleanup handle. Every exit past a spawn goes
	// through it: a process af started must be durably recorded or a daemon
	// restart would launch another beside it.
	persistIdentity := func() error { return i.persistRuntimeIdentity(b, p) }
	adopt := p.adoptPending // a restarted server a previous attempt left unadopted
	p.lastReattach = RecoveryRedialed
	if aliveErr != nil {
		// The host answered over a working transport but the agent-server did not:
		// relaunch it if — and only if — the host proves it dead (W1.4).
		rerr := p.restartAgentServer(token, persistIdentity)
		if p.adoptPending {
			_ = persistIdentity() // a process was spawned, whether or not the restart completed
		}
		if rerr != nil {
			return fmt.Errorf("reattach %q: the agent-server did not answer: %w (not restarted: %v)", i.Title, aliveErr, rerr)
		}
		log.InfoLog.Printf("sandbox runtime: session %q: restarted its crashed agent-server (pid %s, %s)", i.Title, p.remotePID, p.remoteAddr)
		// Nothing has asked this server to touch the workspace yet, so one this
		// attempt cannot even reach is stopped rather than left to answer a
		// later probe.
		if endpoint, rc, aliveErr, err = dial(); err != nil || aliveErr != nil {
			p.stopUnadoptedServer()
			_ = persistIdentity()
			return fmt.Errorf("reattach %q: the restarted agent-server did not answer: %w", i.Title, errors.Join(err, aliveErr))
		}
		adopt = true
	}
	// The agent-server that answered may still be an OLDER build than the
	// daemon: the row's runtime outlives the daemon that provisioned it, so an
	// `af upgrade` leaves a skew the version gate would never have launched.
	// The same restart path replaces it in place (#5571 W1.4) — the workspace,
	// the tmux server and the agent's own process are the surviving side's,
	// not the process's being swapped.
	if aliveErr == nil {
		if h, herr := rc.health(); agentServerVersionSkewed(h, herr) {
			uerr := p.upgradeAgentServer(token, persistIdentity)
			if p.adoptPending {
				_ = persistIdentity() // a process may have been spawned, whether or not the upgrade completed
			}
			switch {
			case uerr == nil:
				log.InfoLog.Printf("sandbox runtime: session %q: upgraded its agent-server in place to %s (pid %s, %s)", i.Title, DaemonVersion(), p.remotePID, p.remoteAddr)
				// The probe's tunnel forwards to the killed server's port —
				// dead. dial() opens a fresh generation, which overwrites
				// p.tunnel without stopping it, so the old ssh child is dropped
				// here rather than leaked for the daemon's remaining lifetime.
				p.abandonUnadoptedTunnel()
				// Nothing has asked the fresh server to touch the workspace yet,
				// so one this attempt cannot even reach is stopped rather than
				// left to answer a later probe.
				if endpoint, rc, aliveErr, err = dial(); err != nil || aliveErr != nil {
					p.stopUnadoptedServer()
					_ = persistIdentity()
					return fmt.Errorf("reattach %q: the upgraded agent-server did not answer: %w", i.Title, errors.Join(err, aliveErr))
				}
				adopt = true
			case errors.Is(uerr, errAgentServerUpgradeSkipped):
				// The old server was never stopped, so the row binds the build
				// it already runs — a working agent on an older build beats a
				// dead one, and the next reattach retries the upgrade.
				log.WarningLog.Printf("sandbox runtime: session %q: the agent-server stays on its older build: %v", i.Title, uerr)
			default:
				// The live server was stopped and the replacement did not take:
				// bind nothing — the next probe's crash path owns the recovery.
				p.abandonUnadoptedTunnel()
				return fmt.Errorf("reattach %q: the in-place agent-server upgrade failed: %w", i.Title, uerr)
			}
		}
	}
	// Staged shell/process rows (a daemon restart leaves only these) join the
	// roster the restarted server is handed; idempotent, so a retry is a no-op.
	i.materializeRestorableTabs()
	if adopt {
		// The surviving workspace is adopted through the ordinary restore path
		// (firstTimeSetup=false): Provision re-derives and proves the worktree
		// handle before Launch reattaches a live tmux session or re-spawns one
		// that is gone, so a pane that outlived the crash keeps its agent.
		//
		// From here the server may hold the workspace, so a failure NEVER stops
		// it: an ordinary agent-server destroys its worktree on SIGTERM. It stays
		// running and recorded (adoptPending), and the next reattach finishes the
		// adoption.
		// inst is set so Launch sends the EXACT recorded conversation id: a bare
		// server would omit it and the host could resume onto another one (#4797).
		srv := &remoteAgentServer{rc: rc, inst: i, restartAdoption: true}
		if aerr := errors.Join(srv.Provision(false), srv.Launch(false)); aerr != nil {
			p.abandonUnadoptedTunnel()
			return fmt.Errorf("reattach %q: adopting the restarted agent-server failed (it is left running with its workspace; the next reattach retries): %w", i.Title, aerr)
		}
		// The agent may have been respawned rather than reattached: settle that
		// before the endpoint is bound, so no observation precedes it. Only the
		// server's own answer that it reattached the surviving tmux session keeps
		// the agent's evidence; no answer is the conservative respawn (#8672).
		if srv.agentKept {
			p.lastReattach = RecoveryAgentAdopted
		} else {
			p.lastReattach = RecoveryAgentRelaunched
			i.noteAdoptedRestart()
		}
		p.adoptPending = false
		if perr := persistIdentity(); perr != nil {
			log.WarningLog.Printf("sandbox runtime: session %q adopted its restarted agent-server but could not record that: %v", i.Title, perr)
		}
	}
	// A reminted indirection cannot migrate a pane that outlived the crash: its
	// environment still names the abandoned root as its first PATH entry, so
	// in-pane af stays broken — or resolves through a directory another uid
	// controls — until the agent is relaunched. The restarted server and any
	// pane it spawns pin the fresh root, but the row must not report the
	// restart clean when a surviving pane keeps the abandoned spelling (#7787).
	var panePathNote string
	if p.panePathRemintFrom != "" {
		panePathNote = fmt.Sprintf("the recorded pane PATH root %s could not be re-verified during the agent-server restart, so a fresh root %s was minted; an agent pane that survived the crash still uses the abandoned PATH entry — restart or relaunch this session so in-pane af picks up the new root", p.panePathRemintFrom, p.panePathDir)
		log.WarningLog.Printf("sandbox runtime: session %q: %s", i.Title, panePathNote)
	}

	// Re-verify under i.mu that the row is still the one this attempt probed: a
	// restore or Lost recovery that ran while the probe was in flight has already
	// installed its own runtime, and binding the old one over it would strand
	// the replacement and point the row at a reaped runtime.
	stillCurrentLocked := func() bool {
		return i.remoteClient == nil && i.backend == b && !i.userKilled && i.liveness != LiveArchived
	}
	i.mu.RLock()
	current := stillCurrentLocked()
	i.mu.RUnlock()
	if !current {
		p.abandonUnadoptedTunnel()
		return ErrReattachIneligible
	}
	// The row is still this attempt's and rc is the final client: the server
	// that answered the first dial, or the one restarted and re-dialed above.
	// It carries no unresolved record — that settled before anything else on
	// this transport, or never existed — so no request this row ever sent can
	// still be in flight, and a stage no record names is an orphan (#7799):
	// left by a daemon that died between staging and its record, or by a skew
	// path. Either server serializes the discard through agentOpMu, and a
	// restarted one cannot hold a queued request at all — a process restart
	// empties its queue — so both arms sweep here, at one point, before the
	// row binds. The sweep crosses the host, so the binding check below runs
	// again after it rather than trusting this one across that round trip.
	i.sweepOrphanedAccountStages(&remoteAgentServer{rc: rc, inst: i}, p)
	i.mu.Lock()
	stillCurrent := stillCurrentLocked()
	// Adopting the same runtime provisions nothing, so the recorded callback
	// state travels with it (#5974): bindProvisionResult installs the result's
	// reason verbatim, and an empty one would read as a healthy reprovision.
	// The skipped agent-config list is the same class of provision evidence
	// (#6337): nothing re-staged the account scope, so the recorded skips are
	// still true of it. The setup-hook failure note is the same class too
	// (#6667): no new hook ran, so the prior note is still the truth.
	priorCallbackReason := i.callbackUnavailable
	priorAgentConfigSkipped := append([]string(nil), i.agentConfigSkipped...)
	priorSetupHookFailed := i.setupHookFailed
	loaderTeardown := i.runtimeTeardown
	priorRemoteEnv := append([]remoteenv.Entry(nil), i.remoteEnvEntries...)
	i.mu.Unlock()
	if !stillCurrent {
		p.abandonUnadoptedTunnel()
		return ErrReattachIneligible
	}
	teardown := p.reap
	if _, isHook := b.(*HookBackend); isHook && loaderTeardown != nil {
		// A hook row's teardown is the COMPOSITE the loader installed — the
		// workspace reaper first, then delete_cmd and the known-hosts pin
		// removal. Binding p.reap alone would drop the machine teardown: a
		// reattached session killed later would reap its scope and leak the
		// provisioned machine forever.
		teardown = loaderTeardown
	}
	if err := i.bindProvisionResult(ProvisionResult{Backend: b, Endpoint: endpoint, Teardown: teardown, CallbackUnavailable: priorCallbackReason, AgentConfigSkipped: priorAgentConfigSkipped, SetupHookFailed: priorSetupHookFailed, RemoteEnv: priorRemoteEnv}); err != nil {
		p.abandonUnadoptedTunnel()
		return fmt.Errorf("reattach %q: %w", i.Title, err)
	}
	if p.startTunnelFn == nil {
		p.startSupervisor()
	}
	i.mu.Lock()
	if !i.started {
		i.started = true
	}
	i.seedRemoteAgentTabLocked()
	i.appendPendingMetadataTabsLocked()
	// The loader rewrote a live row to Lost because nothing was bound. The
	// runtime answered, which proves reachability and nothing about what the
	// agent is doing: a daemon that restarted under a working agent must not
	// publish it as idle (ClassifyActivity and `af sessions watch` read this).
	// Running is the conservative claim; the agent-server's status sweep settles
	// it to the observed state — its first post-reattach capture is a Baseline
	// that preserves this value, and idle needs observed silence (#5973).
	i.liveness = LiveRunning
	// The callback state is preserved until positive evidence says otherwise
	// (the W3.6 health rule, #5974): a reason recorded at create or on an
	// earlier reattach stays unless THIS reattach restored the credential and
	// confirmed the forward; a callback that could not be brought back is said
	// out loud rather than left as an agent whose af verbs fail silently.
	switch {
	case callbackConfirmed && callbackLost == "" && p.callbackForwardPersisted():
		i.callbackUnavailable = ""
	case callbackLost != "" && i.callbackUnavailable == "":
		i.callbackUnavailable = callbackLost
	}
	if panePathNote != "" {
		p.panePathRemintFrom = ""
		if i.callbackUnavailable == "" {
			i.callbackUnavailable = panePathNote
		} else {
			i.callbackUnavailable += "; " + panePathNote
		}
	}
	i.touchLocked()
	i.mu.Unlock()
	localDesc := endpoint.SocketPath
	if localDesc == "" {
		localDesc = endpoint.URL
	}
	log.InfoLog.Printf("sandbox runtime: session %q reattached to its agent-server at %s", i.Title, localDesc)
	return nil
}

// abandonUnadoptedTunnel drops a tunnel generation reattach opened but did not
// adopt. Unlike stopTunnel it does not latch the provisioner stopped, so the
// row can be reattached again later and its eventual reap still works.
func (p *sandboxProvisioner) abandonUnadoptedTunnel() {
	unregisterSandboxTunnel(p)
	p.reapMu.Lock()
	t := p.tunnel
	p.setTunnel(nil)
	p.reapMu.Unlock()
	killTunnel(t)
	p.reapMu.Lock()
	p.removeTunnelSocketLocked()
	p.reapMu.Unlock()
}

// callbackReverse is the persisted form of the provisioner's -R spec: the one
// forward the callback credential rides (W3.4 sets at most one), or "".
func (p *sandboxProvisioner) callbackReverse() string {
	p.reapMu.Lock()
	defer p.reapMu.Unlock()
	if len(p.reverseFwds) == 1 && p.callbackRef != "" {
		return p.reverseFwds[0]
	}
	return ""
}

// restoreCallbackIdentity re-binds the persisted callback identity into a
// provisioner rebuilt from a cleanup handle, so the first tunnel it opens
// (reattach) and every supervised re-dial after it carry the same -R. Both
// halves are required: a ref without its forward, or a forward without its ref,
// is not a callback worth restoring.
func (p *sandboxProvisioner) restoreCallbackIdentity(ref, reverse string) {
	if ref == "" || reverse == "" {
		return
	}
	p.reapMu.Lock()
	p.callbackRef, p.reverseFwds = ref, []string{reverse}
	// The carrier is a socket inside the session's own directory; remembering it
	// lets the first dial and every re-dial clear one a killed sshd left behind.
	if p.sessionDir != "" {
		p.callbackSocket = p.sessionDir + "/" + sandboxCallbackSocketName
	}
	p.publishCarrierLocked()
	p.reapMu.Unlock()
}

// callbackForwardPersisted reports whether this provisioner carries a callback
// forward (restored from the row or set at provision).
func (p *sandboxProvisioner) callbackForwardPersisted() bool {
	p.reapMu.Lock()
	defer p.reapMu.Unlock()
	return len(p.reverseFwds) > 0 && p.callbackRef != ""
}

// restoreCallbackForReattach re-registers the callback credential this row's
// sandbox already holds (W3.6). It returns the reason the callback is down, or
// "" when it is restored or the row never had one. The credential is
// re-derived from the persisted ref and the daemon's key, so nothing is written
// to the sandbox.
func (i *Instance) restoreCallbackForReattach(p *sandboxProvisioner) string {
	if !p.callbackForwardPersisted() {
		return ""
	}
	i.mu.RLock()
	creds := i.sandboxCreds
	i.mu.RUnlock()
	restorer, ok := creds.(CallbackRestorer)
	if !ok {
		return "the daemon attached no callback credential minter to this session, so its callback was not restored after the restart"
	}
	p.reapMu.Lock()
	ref := p.callbackRef
	p.reapMu.Unlock()
	if err := restorer.RestoreCallback(ref); err != nil {
		log.WarningLog.Printf("sandbox runtime: session %q: callback not restored on reattach: %v", i.Title, err)
		return "the callback credential could not be restored after the restart: " + err.Error()
	}
	// A kill marks the row and then revokes. One that did both before the restore
	// above would leave a killed session holding a live credential; one that marks
	// the row after this check revokes after it too.
	if i.UserKilled() {
		creds.Revoke()
		return "the session was killed while its callback credential was being restored"
	}
	return ""
}

// Bounds for confirming the callback -R after a reattach dial. Vars so tests
// can shrink them.
var (
	callbackForwardConfirmTimeout = 6 * time.Second
	callbackForwardConfirmPoll    = 250 * time.Millisecond
)

// confirmCallbackForward is positive evidence the -R was accepted (#5896). The
// local -L listener answers before ssh has processed the remote-forward
// replies, so a dial proves nothing about the -R: sshd's acceptance shows only
// as the callback socket existing on the sandbox host (the stale one was
// removed before the dial, so a socket now is the fresh one), and a rejection
// as the ExitOnForwardFailure exit of the ssh child. Polled because the reply
// is asynchronous. A var so tests can stand in for the sandbox host.
var confirmCallbackForward = func(p *sandboxProvisioner) error {
	p.reapMu.Lock()
	sock, child := p.callbackSocket, p.tunnel
	p.reapMu.Unlock()
	if sock == "" {
		return errors.New("the callback socket path on the sandbox host is unknown")
	}
	deadline := time.Now().Add(callbackForwardConfirmTimeout)
	var last error
	for {
		if child != nil {
			select {
			case <-child.done:
				return errors.New("ssh exited after the remote forward was rejected")
			default:
			}
		}
		if _, err := p.Run(sshShortStepTimeout, "test -S "+shellQuote(sock), nil, true); err == nil {
			return nil
		} else {
			last = err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the sandbox host never bound %s: %w", sock, last)
		}
		time.Sleep(callbackForwardConfirmPoll)
	}
}

// openTunnelForReattach opens the first transport generation with the persisted
// callback -R and only reports the callback as up (withCallback) once
// confirmCallbackForward saw sshd accept it (#5896). The data plane is the
// point of a reattach, and ssh's ExitOnForwardFailure makes a -R the sandbox
// host rejects fatal to the whole generation. So when the -R is rejected, or
// cannot be confirmed, it retries once WITHOUT it, returns why in note, and
// leaves the forward in place for the supervisor to re-establish on its next
// re-dial. The original error is the one returned when the data plane cannot
// open either way.
func (p *sandboxProvisioner) openTunnelForReattach() (endpoint *AgentServerEndpoint, withCallback bool, note string, err error) {
	_, err = p.openTunnel(p.remoteAddr)
	if err == nil {
		endpoint = p.tunnelEndpoint("")
		if !p.callbackForwardPersisted() {
			return endpoint, false, "", nil
		}
		if cerr := confirmCallbackForward(p); cerr == nil {
			return endpoint, true, "", nil
		} else {
			err = cerr
		}
	}
	if !p.callbackForwardPersisted() {
		return nil, false, "", err
	}
	note = "the callback forward could not be confirmed on reattach (" + err.Error() + "); it is retried each time the connection is re-dialed"
	p.abandonUnadoptedTunnel()
	p.reapMu.Lock()
	saved := p.reverseFwds
	p.reverseFwds = nil
	p.publishCarrierLocked()
	p.reapMu.Unlock()
	_, retryErr := p.openTunnel(p.remoteAddr)
	p.reapMu.Lock()
	p.reverseFwds = saved
	p.publishCarrierLocked()
	p.reapMu.Unlock()
	if retryErr != nil {
		return nil, false, "", err
	}
	return p.tunnelEndpoint(""), false, note, nil
}
