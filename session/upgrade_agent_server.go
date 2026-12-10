package session

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/config"
)

// Upgrading a skewed agent-server in place (#5571 W1.4).
//
// The row's runtime outlives the daemon that provisioned it: `af upgrade`
// restarts the daemon on a new build and the next reattach meets an
// agent-server still running the old one. The wire contract between the two
// is versioned — the provision's own gate refuses to LAUNCH a build that is
// not the daemon's — so a reattach that finds a skewed-but-answering server
// replaces it in place. Skew is `!=`, in BOTH directions: an `af downgrade`
// converges the row's live servers to the daemon's older build exactly the
// same way, which is as destructive to them as an upgrade. The mechanics:
// stage the daemon's binary, record the adoption debt,
// stop the old process the way a crash would (SIGKILL, never SIGTERM — a
// server that has adopted its workspace answers SIGTERM by destroying the
// worktree, the tmux server and the agent's own process), then let the
// ordinary restart path relaunch and re-adopt. The agent's tmux session, its
// pane and its conversation are the surviving side's — they never belonged to
// the process being replaced.

// errAgentServerUpgradeSkipped marks an upgrade that stopped before the
// running server was touched — the row predates restartable launches or
// records no PID, the daemon's build could not be staged, the debt could
// not be recorded, or the stop signal itself was refused before it could
// leave. The caller binds the still-running older build rather than fail
// the reattach over a version it could not change.
var errAgentServerUpgradeSkipped = errors.New("the in-place agent-server upgrade was not attempted")

// agentServerVersionSkewed answers whether the live agent-server is a build
// other than the daemon's. A health call that fails ONLY for a missing route
// is a skew too — the answering server predates /v1/health entirely — and an
// empty version field can never equal a real daemon version. Any other health
// failure, or a daemon without a recorded version, names no skew to act on.
func agentServerVersionSkewed(h agentHealthResp, herr error) bool {
	want := DaemonVersion()
	if want == "" {
		return false
	}
	if herr != nil {
		return errors.Is(herr, errAgentRouteMissing)
	}
	return h.Version != want
}

// stageAgentServerBinaryForUpgrade re-points the session's af link at the
// daemon's own build — the same stageRemoteBinary contract the provision ran
// — so the relaunch that follows execs the new version. A provisioner rebuilt
// from a persisted row lost its binary provenance, which is re-derived the
// way the backend set it: the daemon's own executable for afBin, and the
// global config's sandbox.binary for the operator override. The running
// server keeps its mapped binary — the relink changes only what the next exec
// reads.
func (p *sandboxProvisioner) stageAgentServerBinaryForUpgrade() error {
	if p.afBin == "" {
		afBin, err := sshSelfBinary()
		if err != nil {
			return fmt.Errorf("cannot locate the af binary to stream onto the host: %w", err)
		}
		p.afBin = afBin
	}
	if p.sandboxBinary == "" {
		if cfg, err := config.LoadConfig(); err == nil {
			p.sandboxBinary = strings.TrimSpace(cfg.SandboxBinary)
		}
	}
	w := &sandboxWorkspace{shell: p, SessionDir: p.sessionDir}
	// The stage repoints the session's af link at each candidate BEFORE its
	// verify runs — harmless to a create, whose failure discards the session,
	// but the upgrade's failure binds the still-running older server: a link
	// left on a rejected build would break in-pane `af` and the next crash
	// restart's exec. Capture the target first and put it back on failure —
	// and if the target cannot even be READ, refuse to stage at all: a
	// restore that cannot tell "not a symlink" from "couldn't read it" would
	// rm -f a perfectly good link on a transient transport error.
	before, err := w.sessionBinaryLinkTarget(sshShortStepTimeout)
	if err != nil {
		return fmt.Errorf("the session's af link cannot be snapshotted, so the stage's restore path is not safe: %w", err)
	}
	if err := p.stageRemoteBinary(w); err != nil {
		w.restoreSessionBinaryLink(sshShortStepTimeout, before)
		if p.sandboxBinary != "" {
			return fmt.Errorf("%w — the sandbox.binary pin %s is what was staged; update or unset the pin to let the row converge", err, p.sandboxBinary)
		}
		return err
	}
	return nil
}

// sessionBinaryLinkTarget reads what the session's af path currently names.
// "" with a nil error means it is definitively NOT a symlink (the restore
// then removes nothing); an error means the host could not say — callers must
// not treat that as "no link stood here" and rm the real thing.
func (w *sandboxWorkspace) sessionBinaryLinkTarget(timeout time.Duration) (string, error) {
	out, err := w.shell.Run(timeout, "if [ -L "+shellQuote(w.AfPath())+" ]; then readlink "+shellQuote(w.AfPath())+"; fi", nil, false)
	if err != nil {
		return "", fmt.Errorf("%s: %w", strings.TrimSpace(string(out)), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// restoreSessionBinaryLink puts back the af link target captured before a
// failed upgrade stage, so the still-running older server's launch path — and
// the exec a later crash restart replays — keep working. An empty before
// means the path was not a symlink, so it is removed rather than pointed
// anywhere.
func (w *sandboxWorkspace) restoreSessionBinaryLink(timeout time.Duration, before string) {
	script := "rm -f " + shellQuote(w.AfPath())
	if before != "" {
		script = fmt.Sprintf("ln -sfn %s %s", shellQuote(before), shellQuote(w.AfPath()))
	}
	_, _ = w.shell.Run(timeout, script, nil, true)
}

// forceKillAgentServer stops the live agent-server the upgrade replaces — the
// crash-side counterpart of stopUnadoptedServer: identical identity proof,
// SIGKILL only, because this server HAS adopted its workspace and a SIGTERM
// would take the worktree, the tmux server and the agent with it. The host's
// own launch record is killed under the same check too: an agent-server the
// row's pid field missed still owns the workspace either way.
//
// stopped reports whether the row's server was already signalled: once the
// remotePID script succeeds the old server is gone, and a LATER failure —
// the host record refusing to prove a pid — must not be read as "still
// alive, safe to bind".
func (p *sandboxProvisioner) forceKillAgentServer() (stopped bool, err error) {
	afPath := p.sessionDir + "/" + sshAfBinaryName
	if p.remotePID != "" {
		out, err := p.Run(sshShortStepTimeout, remotePIDIdentityForceKillScript(p.remotePID, afPath, p.tokenRef), nil, true)
		if err != nil {
			return false, fmt.Errorf("the running agent-server could not be stopped for the upgrade: %s: %w", strings.TrimSpace(string(out)), err)
		}
		stopped = true
	}
	out, err := p.Run(sshShortStepTimeout, remoteRecordedPIDForceKillScript(p.agentServerPIDPath(), p.remotePID, afPath, p.tokenRef), nil, true)
	if err != nil {
		return stopped, fmt.Errorf("the host's recorded agent-server could not be stopped for the upgrade: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return stopped, nil
}

// upgradeAgentServer replaces the live-but-skewed agent-server with the
// daemon's own build, in place. The ordering is load-bearing: the binary is
// staged and the adoption debt is recorded BEFORE the live server is stopped,
// so a failure that early degrades (the row binds the build it already runs)
// rather than stranding a dead one. Everything after the stop is the ordinary
// crash restart: prove the old process gone, replay the persisted launch —
// which now execs the staged build — and verify the new banner's token.
//
// A relaunch that cannot prove its own success leaves the row errored and the
// fresh server recorded: the next probe's crash path owns the recovery.
func (p *sandboxProvisioner) upgradeAgentServer(expectedToken string, persist func() error) error {
	if p.launchScript == "" {
		return fmt.Errorf("%w: this row predates restartable launches", errAgentServerUpgradeSkipped)
	}
	if !positivePID(p.remotePID) {
		return fmt.Errorf("%w: this row records no agent-server PID to replace", errAgentServerUpgradeSkipped)
	}
	if err := p.stageAgentServerBinaryForUpgrade(); err != nil {
		return fmt.Errorf("%w: %v", errAgentServerUpgradeSkipped, err)
	}
	wasPending := p.adoptPending
	p.adoptPending = true
	if err := persist(); err != nil {
		p.adoptPending = wasPending
		return fmt.Errorf("%w: the upgrade could not be recorded before the live server was stopped: %v", errAgentServerUpgradeSkipped, err)
	}
	stopped, err := p.forceKillAgentServer()
	if err != nil {
		// 75 (identity unprovable — kill refused) and 77 (the kill call
		// itself failed) mean the signal never left — but only when NO stop
		// landed at all is the old server still alive to bind. Then this is
		// the same pre-stop posture as the skips above, including restoring
		// the adoption debt just persisted: nothing was spawned or stopped,
		// so the row owes no adoption — leaving it recorded would make the
		// next reattach run restart-adoption against the unchanged server
		// and interrupt a task run for a runtime never replaced. 78 stays
		// hard in either case: the signal DID leave and the process
		// survived it, which is a different thing entirely.
		var ee *exec.ExitError
		if errors.As(err, &ee) && (ee.ExitCode() == 75 || ee.ExitCode() == 77) && !stopped {
			p.adoptPending = wasPending
			_ = persist() // best-effort: the in-memory restore above is the half that must hold
			return fmt.Errorf("%w: the running server refused or could not take the stop signal (exit %d) — it is still alive", errAgentServerUpgradeSkipped, ee.ExitCode())
		}
		return err
	}
	return p.restartAgentServer(expectedToken, persist)
}
