package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Restarting a crashed agent-server (#5571 W1.4).
//
// The agent-server is detached (setsid), so it can die on its own — a crash, an
// OOM kill — while the host, the worktree and the tmux server the agent runs in
// all survive. Reattach used to give up there. It now relaunches the agent-server
// from the launch command the row persisted and adopts the surviving session
// through the ordinary restore path, so the agent is not re-run.
//
// Positive evidence only: the restart is licensed by a probe that proves the
// recorded PID is not this row's agent-server (gone, or reused by another
// program) on a host that answered. A host that did not answer, a probe that
// could not tell, or a live-but-unresponsive server are reported and left
// alone — starting a second agent-server beside a slow one would split the
// workspace between two owners.

const (
	agentServerProvedDead = "__af_agent_server_dead__"
	agentServerAliveMark  = "__af_agent_server_alive__"
	agentServerUnknown    = "__af_agent_server_unknown__"
)

// errAgentServerNotRestartable carries why a restart was not attempted.
var errAgentServerNotRestartable = errors.New("the agent-server was not restarted")

// errAgentServerStillRunning is the host's positive answer that the recorded
// agent-server is this row's and still running. It forbids a restart; it does
// not forbid re-dialing.
var errAgentServerStillRunning = errors.New("its agent-server is still running")

// remotePIDIdentityProbeScript answers, without touching the process, whether
// remotePID is still this row's agent-server. It reuses the identity prelude the
// reap's kill script runs, so the two can never disagree about what "ours" means.
func remotePIDIdentityProbeScript(remotePID, afPath, tokenRef string) string {
	return remotePIDIdentityFuncs(remotePID, afPath, tokenRef) +
		`if ! kill -0 "$pid" 2>/dev/null; then echo ` + agentServerProvedDead + `; exit 0; fi; ` +
		`matches_session; matched=$?; ` +
		`if [ "$matched" -eq 1 ]; then echo ` + agentServerProvedDead + `; ` +
		`elif [ "$matched" -eq 0 ]; then echo ` + agentServerAliveMark + `; ` +
		`else echo ` + agentServerUnknown + `; fi; exit 0`
}

// agentServerPIDName is the host-side record of the newest agent-server PID the
// restart launched. The launch wrapper writes it BEFORE af learns the PID, so a
// daemon that dies between the spawn and its own persist still leaves the host
// naming the server it started; the next proof checks it as well as the PID the
// row recorded.
const agentServerPIDName = "agent-server.pid"

func (p *sandboxProvisioner) agentServerPIDPath() string {
	return p.sessionDir + "/" + agentServerPIDName
}

// probeAgentServerPID returns nil only when the host proves pid is not this
// row's agent-server.
func (p *sandboxProvisioner) probeAgentServerPID(pid string) error {
	out, err := p.Run(sshShortStepTimeout,
		remotePIDIdentityProbeScript(pid, p.sessionDir+"/"+sshAfBinaryName, p.tokenRef), nil, false)
	if err != nil {
		return fmt.Errorf("%w: the host did not answer the identity probe: %v", errAgentServerNotRestartable, err)
	}
	switch got := strings.TrimSpace(string(out)); {
	case strings.HasSuffix(got, agentServerProvedDead):
		return nil
	case strings.HasSuffix(got, agentServerAliveMark):
		return fmt.Errorf("%w: %w (pid %s) but did not answer", errAgentServerNotRestartable, errAgentServerStillRunning, pid)
	default:
		return fmt.Errorf("%w: the host could not tell whether pid %s is still the agent-server", errAgentServerNotRestartable, pid)
	}
}

// agentServerProvenDead reports whether the host proves that NO agent-server of
// this row is running: the PID the row recorded and the PID the host recorded at
// the last launch must each be proved dead. Any other answer is an error.
func (p *sandboxProvisioner) agentServerProvenDead() error {
	if p.remotePID == "" || !positivePID(p.remotePID) {
		return fmt.Errorf("%w: no recorded agent-server PID to prove dead", errAgentServerNotRestartable)
	}
	pids := []string{p.remotePID}
	out, err := p.Run(sshShortStepTimeout, "if [ -r "+shellQuote(p.agentServerPIDPath())+" ]; then cat "+shellQuote(p.agentServerPIDPath())+"; fi", nil, false)
	if err != nil {
		return fmt.Errorf("%w: the host did not answer the launch-record read: %v", errAgentServerNotRestartable, err)
	}
	if hostPID := strings.TrimSpace(string(out)); hostPID != "" {
		if !positivePID(hostPID) {
			return fmt.Errorf("%w: the host's launch record is unreadable", errAgentServerNotRestartable)
		}
		if hostPID != p.remotePID {
			pids = append(pids, hostPID)
		}
	}
	for _, pid := range pids {
		if err := p.probeAgentServerPID(pid); err != nil {
			return err
		}
	}
	return nil
}

// restartAgentServer relaunches the agent-server from the persisted launch
// command after proving the old one dead, and records its new PID and address.
// The token and callback credential travel in the session dir's 0600 env files
// the command sources, so the new process presents the same identity; expectedToken
// is checked against its banner so a restart can never bind to a stranger.
//
// persist makes the row's runtime identity durable. It runs twice: BEFORE the
// spawn, so the debt (adopt_pending) exists on disk before any process does, and
// again once the new PID and address are known. A failed write before the spawn
// aborts without one; a failed write after it stops the (still workspace-free)
// server rather than leave a process the row does not name.
func (p *sandboxProvisioner) restartAgentServer(expectedToken string, persist func() error) error {
	if p.launchScript == "" {
		return fmt.Errorf("%w: this row predates restartable launches", errAgentServerNotRestartable)
	}
	if err := p.agentServerProvenDead(); err != nil {
		return err
	}
	if p.spawnGuard != nil {
		if err := p.spawnGuard(); err != nil {
			return fmt.Errorf("%w: %w", errAgentServerNotRestartable, err)
		}
	}
	wasPending := p.adoptPending
	p.adoptPending = true
	if err := persist(); err != nil {
		p.adoptPending = wasPending
		return fmt.Errorf("%w: the restart could not be recorded before launching: %v", errAgentServerNotRestartable, err)
	}
	// The persisted launch script names the pane-PATH dir provision computed.
	// A ':'-bearing session dir's indirection lives OUTSIDE that dir — under
	// $HOME/.af-path, $XDG_RUNTIME_DIR/.af-path, or a mktemp root (#7770,
	// #7787) — so the recorded link is re-ensured before the replay. Nothing
	// is ensured when the row recorded none: a colon-free dir needs no link,
	// and a launch script that predates the field names no indirection af
	// could repair from here.
	if p.panePathDir != "" {
		w := &sandboxWorkspace{shell: p, SessionDir: p.sessionDir, panePathDir: p.panePathDir}
		if err := w.ensurePanePathDir(sshShortStepTimeout); err != nil {
			return fmt.Errorf("restarting the af agent-server failed: %w", err)
		}
		if w.panePathDir != p.panePathDir {
			// The recorded root could not be verified — squatted, repointed,
			// wrongly owned or moded — so the ensure minted a fresh root and
			// reported a NEW link path (#7787). The persisted launch still
			// spells the recorded one in both PATH= and AF_SESSION_PATH_DIR=
			// (shellQuote produces the same single-quoted word in each), so
			// rebind it: the replayed launch — and the record the next restart
			// reads — must name the link that exists, or the pane would pin a
			// PATH entry another user may control.
			old, fresh := p.panePathDir, w.panePathDir
			patched := strings.ReplaceAll(p.launchScript, shellQuote(old), shellQuote(fresh))
			if patched == p.launchScript {
				return fmt.Errorf("restarting the af agent-server failed: the pane PATH indirection was re-minted at %s after the recorded %s could not be verified, but the persisted launch names neither", fresh, old)
			}
			p.launchScript, p.panePathDir = patched, fresh
			// The relaunch and every process IT spawns pin the minted link, but a
			// pane that outlived the crash keeps the environment it was spawned
			// with — the abandoned spelling stays its first PATH entry. The
			// adoption below must say so rather than report success silently.
			p.panePathRemintFrom = old
		}
	}
	w := &sandboxWorkspace{shell: p, SessionDir: p.sessionDir}
	// The previous run's log is kept for diagnosis, and its banner removed so the
	// poll below cannot read the dead server's address. The wrapper records the
	// new PID on the host before reporting it — and validates it BEFORE the
	// write: a garbage-but-nonempty launch output stored durably would make
	// every later launch-record read (agentServerProvenDead, the recorded-pid
	// kill scripts) fail on the same torn record, permanently refusing both
	// recovery paths.
	script := "mv -f " + shellQuote(w.LogPath()) + " " + shellQuote(w.LogPath()+".prev") + " 2>/dev/null; rm -f " +
		shellQuote(w.BannerPath()) + "; pid=$(" + p.launchScript + ") || exit 1; " +
		"case \"$pid\" in ''|*[!0-9]*|0) exit 1 ;; esac; " +
		"printf '%s\n' \"$pid\" > " + shellQuote(p.agentServerPIDPath()) + "; echo \"$pid\""
	out, err := p.Run(sshShortStepTimeout, script, nil, false)
	if err != nil {
		return fmt.Errorf("restarting the af agent-server failed: %s: %w", strings.TrimSpace(string(out)), err)
	}
	pid := strings.TrimSpace(string(out))
	if !positivePID(pid) {
		return fmt.Errorf("restarting the af agent-server returned invalid background PID %q", pid)
	}
	p.remotePID = pid
	w.RemotePID = pid
	banner, err := w.readBanner(sshBannerPollTimeout, sshBannerPollInterval, sshShortStepTimeout)
	if err == nil && banner.Token != expectedToken {
		err = errors.New("the restarted af agent-server did not report this session's credential")
	}
	if err == nil {
		p.remoteAddr = banner.Addr
		if banner.Version != "" {
			p.agentServerVersion = banner.Version
		}
		if perr := persist(); perr != nil {
			err = fmt.Errorf("the restarted af agent-server's identity could not be recorded: %w", perr)
		}
	}
	if err != nil {
		// Nothing has asked this server to touch the workspace, so stopping it is
		// safe; leaving it would be a process the row does not name.
		p.stopUnadoptedServer()
		return err
	}
	return nil
}

// InPlaceRecovery is what RestartDeadAgentServer did to the session's runtime
// (#8672). Only RecoveryAgentRelaunched replaced the agent; in every other case
// the agent that was prompted is the one still running, so its prompt evidence
// and task-run boundary stand.
type InPlaceRecovery int

const (
	// RecoveryAnswered: the agent-server answered once asked; nothing was rebuilt.
	RecoveryAnswered InPlaceRecovery = iota
	// RecoveryRedialed: af's tunnel was re-dialed to the agent-server that was running.
	RecoveryRedialed
	// RecoveryAgentAdopted: the agent-server was restarted and reattached the
	// agent's surviving tmux session.
	RecoveryAgentAdopted
	// RecoveryAgentRelaunched: the agent-server was restarted and the agent was
	// relaunched on its conversation, or the server could not say it survived.
	RecoveryAgentRelaunched
)

// AgentRuntimeReplaced reports the last launch's verdict on the agent: true when
// it respawned the agent, or reattached a pane it could not prove is the one
// af launched. The agent-server reports it to a restart adoption (#8672).
func (i *Instance) AgentRuntimeReplaced() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.agentRuntimeReplaced
}

// RestartDeadAgentServer is `af sessions restore` for a live hook session whose
// agent-server stopped answering (#8672). It runs resume_cmd when the project
// has one, then restarts the agent-server in the workspace that is there,
// adopting the agent's tmux session when it survived, or relaunching the agent
// on the same conversation when it did not. It never provisions a replacement.
//
// The host is asked over ssh, against the PIDs recorded for this row, before
// the transport is touched, and the answer decides the path:
//   - proven gone: the rebuild's reattach restarts it, the license a startup
//     reattach uses;
//   - proven running: only af's tunnel is broken, so the same rebuild re-dials
//     and binds it. Its reattach can never start a second server beside a
//     running one, and if the re-dial still gets no answer it says so;
//   - no answer, or an unclear one: refused, and the session is left as it was.
//
// A rebuild that fails leaves the row paused with ReconnectOwed, durably, for
// the reconnect sweep, the same as one after resume_cmd. The outcome says
// whether the agent itself was replaced. The caller holds the session's
// operation lock, and held names the operation fence it raised (OpNone for a
// live row, OpRestoring for a Lost one): the rebuild runs, and a restart
// spawns, only while that exact fence is still the row's and the row is not
// killed. A kill or archive that superseded it in the meantime starts nothing.
func (i *Instance) RestartDeadAgentServer(ctx context.Context, persist func(*Instance) error, held InFlightOp) (InPlaceRecovery, error) {
	if i.MoveOwnsDestination() {
		return 0, errMoveOwnsDestination // only the move's recovery wakes it (#8656)
	}
	wakeCtx, wake, release, err := i.claimHostWake(ctx, false)
	if err != nil {
		return 0, err
	}
	defer release()
	if resumeCmd, cerr := i.resumeCommand(); cerr == nil {
		if err := i.runHostResume(wakeCtx, wake, resumeCmd); err != nil {
			return 0, err
		}
	} else {
		close(wake.scriptDone)
	}
	if _, err := i.AgentServer().Alive(); err == nil {
		i.noteWokenHostReconnected()
		return RecoveryAnswered, nil
	}
	p := i.hookTransportProvisioner()
	if p == nil {
		return 0, fmt.Errorf("%w: af holds no ssh transport of its own to this session's host", errAgentServerNotRestartable)
	}
	if err := p.agentServerProvenDead(); err != nil && !errors.Is(err, errAgentServerStillRunning) {
		return 0, err
	}
	i.mu.Lock()
	p.spawnGuard = func() error { return i.heldFenceErr(held) }
	i.mu.Unlock()
	defer func() {
		i.mu.Lock()
		p.spawnGuard = nil
		i.mu.Unlock()
	}()
	if err := i.rebuildWokenTransport(persist, held); err != nil {
		return 0, err
	}
	return p.lastReattach, nil
}

// stopUnadoptedServer stops the restarted agent-server before it has been asked
// to adopt anything (best effort; the identity check keeps it off a reused PID).
// It must NOT be used once Provision has been sent: a server that holds the
// workspace tears it down on SIGTERM, and a half-adopted workspace is kept (and
// finished by the next reattach) rather than stopped.
func (p *sandboxProvisioner) stopUnadoptedServer() {
	_, _ = p.Run(sshShortStepTimeout, remotePIDIdentityKillScript(p.remotePID, p.sessionDir+"/"+sshAfBinaryName, p.tokenRef), nil, true)
}

// SetRuntimeIdentityPersist installs the durable write a W1.4 restart uses to
// record its runtime identity (see sandboxProvisioner.persistIdentity). A row
// without a restartable provisioner ignores it.
func (i *Instance) SetRuntimeIdentityPersist(persist func(*Instance) error) {
	if p := reattachProvisioner(i.currentBackend()); p != nil {
		i.mu.Lock()
		p.persistIdentity = persist
		i.mu.Unlock()
	}
}

// persistRuntimeIdentity copies the provisioner's live identity onto the row's
// cleanup handle and, when the daemon installed one, writes the row durably.
// Without a callback (tests, a build without a store) the in-memory handle is
// all there is, so an absent callback is not an error.
func (i *Instance) persistRuntimeIdentity(b Backend, p *sandboxProvisioner) error {
	i.mu.Lock()
	refreshRuntimeIdentity(b, p)
	persist := p.persistIdentity
	i.mu.Unlock()
	if persist == nil {
		return nil
	}
	return persist(i)
}

// noteAdoptedRestart settles what a restart-adoption means for the session's
// agent. Launch(false) either reattached the surviving agent or respawned it
// (tmux gone), and the launch response does not say which; survival cannot be
// proved, so the conservative verdict is used: the agent runtime counts as
// replaced, its idle evidence is cleared, and an in-flight task run ends
// interrupted. That only stops a replacement's first idle tick from completing
// the old run and firing on_complete. It runs BEFORE the endpoint is bound, so
// no observation of the new agent precedes it. The daemon stamps the owning
// task's status from ConsumeTaskRunInterrupted.
func (i *Instance) noteAdoptedRestart() {
	i.ClearIdleEvidence()
	i.markLoadRuntimeReplaced()
	i.markAgentRuntimeReplaced(true)
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.taskRunActive {
		i.endTaskRunInterruptedLocked()
		i.taskRunInterruptedStamp = true
	}
}

// retireLaunchScript forgets the stored launch command after the session's agent
// was swapped: the script still names the ORIGINAL agent, and restarting from it
// would attach a different program to the surviving tmux handle. A row without a
// script is reported as not restartable rather than restarted wrongly.
func (i *Instance) retireLaunchScript() {
	b := i.currentBackend()
	i.mu.Lock()
	defer i.mu.Unlock()
	switch be := b.(type) {
	case *sandboxBackend:
		if be.cleanup != nil {
			be.cleanup.LaunchScript = ""
		}
		if be.provisioner != nil {
			be.provisioner.launchScript = ""
		}
	case *sshBackend:
		if be.cleanup != nil {
			be.cleanup.LaunchScript = ""
		}
		if be.provisioner != nil {
			be.provisioner.launchScript = ""
		}
	case *HookBackend:
		if be.cleanup != nil {
			be.cleanup.LaunchScript = ""
		}
		if be.sandbox != nil {
			be.sandbox.launchScript = ""
		}
	}
}

// refreshRuntimeIdentity copies the provisioner's live identity onto the
// backend's persisted cleanup handle after a restart changed it. The caller
// holds i.mu, the lock ToInstanceData reads the handle under.
func refreshRuntimeIdentity(b Backend, p *sandboxProvisioner) {
	switch be := b.(type) {
	case *sandboxBackend:
		if be.cleanup != nil {
			be.cleanup.RemotePID, be.cleanup.RemoteAddr, be.cleanup.AgentServerVersion = p.remotePID, p.remoteAddr, p.agentServerVersion
			be.cleanup.AdoptPending = p.adoptPending
			// A restart can re-mint the pane-PATH indirection (#7787), and the
			// launch script it relaunches from names the new path — both must
			// follow the live provisioner or the next restart re-ensures a link
			// the record no longer owns.
			be.cleanup.PanePathDir, be.cleanup.LaunchScript = p.panePathDir, p.launchScript
		}
	case *sshBackend:
		if be.cleanup != nil {
			be.cleanup.RemotePID, be.cleanup.RemoteAddr, be.cleanup.AgentServerVersion = p.remotePID, p.remoteAddr, p.agentServerVersion
			be.cleanup.AdoptPending = p.adoptPending
			be.cleanup.PanePathDir, be.cleanup.LaunchScript = p.panePathDir, p.launchScript
		}
	case *HookBackend:
		if be.cleanup != nil {
			be.cleanup.RemotePID, be.cleanup.RemoteAddr, be.cleanup.AgentServerVersion = p.remotePID, p.remoteAddr, p.agentServerVersion
			be.cleanup.AdoptPending = p.adoptPending
			be.cleanup.PanePathDir, be.cleanup.LaunchScript = p.panePathDir, p.launchScript
		}
	}
}

// nonAgentTabCount is how many shell and process tabs this (daemon-side) row
// records. The restarted agent-server cannot enumerate them, so the count travels
// with the adoption's Provision.
func (i *Instance) nonAgentTabCount() int {
	i.mu.RLock()
	defer i.mu.RUnlock()
	n := 0
	for idx, tab := range i.Tabs {
		if idx > 0 && tab != nil && tab.Kind != TabKindAgent {
			n++
		}
	}
	return n
}

// SetPersistedSiblingTabs records, on the agent-server's fresh instance, how many
// non-agent tabs the daemon's row says the session has (see adoptExistingWorktree).
func (i *Instance) SetPersistedSiblingTabs(n int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.persistedSiblingTabs = n
}
