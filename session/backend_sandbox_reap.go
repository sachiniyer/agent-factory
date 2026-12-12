package session

// The sandbox backend's teardown: kill the agent-server by IDENTITY, remove
// the session dir, and prove the far side ran before any answer may latch.
// Split out of backend_sandbox.go (#1145) — the functions all belong to the
// teardown path: reapProvisionFailure wraps a failed provision's cleanup,
// reap is the teardown itself, reapScript builds the remote program, and
// sandboxReapChallenge/sandboxReapNonce/isSandboxAmbiguousExit are its
// proof-of-execution mechanics.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"strings"

	"github.com/sachiniyer/agent-factory/log"
)

func (p *sandboxProvisioner) reapProvisionFailure(provisionErr error) error {
	// Probe BEFORE the reap: removing the partial workspace frees space and
	// could mask the very condition being measured (#5382 item 1). Doing it here
	// — the one failure path sandbox, ssh and hook provisioning all share —
	// keeps the classification identical across them (#5686).
	if evidence := p.remoteCapacityEvidence(provisionErr); evidence != nil {
		provisionErr = errors.Join(provisionErr, evidence)
	}
	reapErr := p.reap()
	if reapErr == nil {
		return provisionErr
	}
	return fmt.Errorf("backend=%s: provisioning failed and cleanup of its partial workspace (dir %q) did not complete; inspect it before retrying: %w",
		p.label(), p.sessionDir, errors.Join(provisionErr, reapErr))
}

// reap stops the tunnel child, kills the remote agent-server, and removes the
// session dir.
//
// TRAP 2 (#2476 handoff): ssh(1) exits 255 for its OWN failures, and a remote
// command that exits 255 is indistinguishable from it. So 255 is reported as
// UNDETERMINED (ErrWorkspaceStateUnknown) rather than as a completed reap — the
// daemon then RETAINS the record and retries, instead of deleting a row whose
// sandbox may still be running. Only a clean exit latches.
//
// Every PRE-FLIGHT failure reports the same way, for the same reason: it says
// something about this host, not about the sandbox. A nonce that cannot be
// generated (#3449) is one of them — the script is never built, so ssh never
// runs and the sandbox is untouched.
func (p *sandboxProvisioner) reap() error {
	// Advertised before the lock: a daemon-exit StopAllSandboxTunnels reads
	// this to leave the tunnel stop to us rather than wait out the remote
	// teardown below, and our own stopTunnel is this body's first act under
	// reapMu, so the claim is never empty.
	p.reaping.Store(true)
	p.reapMu.Lock()
	defer p.reapMu.Unlock()
	if p.reaped {
		return p.reapErr
	}
	p.stopTunnel()
	if p.sessionDir == "" {
		p.reaped = true
		return nil
	}

	if p.remotePID != "" && !positivePID(p.remotePID) {
		reapErr := fmt.Errorf("%w: backend=%s: refusing to reap %q with invalid remote PID %q — the agent-server may still be running; inspect before retrying",
			ErrWorkspaceStateUnknown, p.label(), p.sessionDir, p.remotePID)
		p.logReapFailure(reapErr)
		return reapErr
	}
	// A launch that returned no PID at all is not the pre-launch empty-PID path
	// (a clone or binary-copy failure, where no nohup'd server exists): the
	// nohup ran, and a wrapper that suppressed `echo $!` left the agent-server
	// detached with no PID to reap by. The empty-PID branch of reapScript would
	// `rm -rf` the session dir without a kill and latch a clean reap, leaking the
	// server. Refuse the same way an unverifiable non-empty PID does: no latch, no
	// removal, the record is retained for retry/manual inspection.
	if p.launchAttempted && p.remotePID == "" {
		reapErr := fmt.Errorf("%w: backend=%s: refusing to reap %q after a launch returned no remote PID — the agent-server may still be running; inspect before retrying",
			ErrWorkspaceStateUnknown, p.label(), p.sessionDir)
		p.logReapFailure(reapErr)
		return reapErr
	}

	// W7.3: write the account back and remove it BEFORE the session dir goes, while
	// the agent-server is still reachable. Best-effort — the session-dir removal
	// below is the backstop — so a failure is logged, never a reason to leave the
	// sandbox in place.
	if p.account != nil {
		if aerr := p.account.teardownAccount(sshShortStepTimeout); aerr != nil {
			if note := fmt.Sprintf("sandbox runtime: account teardown for %q: %v", p.sessionDir, aerr); p.reapLogged.first(note) {
				log.WarningLog.Print(note)
			}
		}
	}

	nonce, nonceErr := sandboxReapNonce()
	if nonceErr != nil {
		// PRE-FLIGHT, so nothing remote ran. Without a nonce there is no script to
		// send, ssh is never invoked, and the sandbox is exactly as it was: the
		// agent-server still running, the session dir still there, and this record
		// their only handle. That is the same UNDETERMINED state as ssh's 255 and a
		// missing sentinel below, and it must be reported the same way — a plain
		// error here reads as a teardown that TOLD us something, and
		// deleteSessionRecord retires the row over a sandbox that is still billing
		// (#3449). It also must not latch, so the next poll re-runs the reap once
		// the entropy source recovers.
		reapErr := fmt.Errorf("%w: backend=%s: cannot generate a reap challenge for %q, so its sandbox was never contacted; retry the teardown, and remove the sandbox by hand if it keeps failing: %w",
			ErrWorkspaceStateUnknown, p.label(), p.sessionDir, nonceErr)
		p.logReapFailure(reapErr)
		return reapErr
	}
	script, expect := p.reapScript(nonce)
	out, err := p.Run(sshReapTimeout, script, nil, true)
	// Only the UPPERCASED response proves the far side executed: the script
	// carries the lowercase challenge, so a wrapper logging its argv cannot forge
	// this.
	answered := strings.Contains(string(out), expect)
	if err == nil && answered {
		p.reaped = true
		p.reapErr = nil
		p.reapLogged.reset()
		return nil
	}

	// err can be nil here: the command exited 0 but never returned the challenge,
	// which means the far side did not run. Formatting a nil with %w renders
	// "%!w(<nil>)", so say what actually happened instead.
	reapErr := fmt.Errorf("backend=%s: reaping %q failed: %s: %w",
		p.label(), p.sessionDir, strings.TrimSpace(string(out)), err)
	if err == nil {
		reapErr = fmt.Errorf("backend=%s: reaping %q did not complete — the sandbox never confirmed it ran: %s",
			p.label(), p.sessionDir, strings.TrimSpace(string(out)))
	}

	// A reap may latch ONLY when the remote side demonstrably ran. Three ways it
	// may not have, all of which must retain the record and retry:
	//
	//  1. ssh exit 255 — its own failure ("could not connect", "host key
	//     changed"), indistinguishable from a remote command that exits 255.
	//  2. NO SENTINEL — sandbox_ssh is a free-form shell command, so a wrapper or
	//     a missing prerequisite can fail LOCALLY (127 command-not-found, 126 not
	//     executable, or any status a wrapper picks) before ssh ever runs. Its
	//     status is then a statement about the daemon host, not the sandbox, and
	//     latching it would retire a record whose agent-server is still running.
	//     The sentinel is echoed by the remote shell as the script's last act, so
	//     seeing it is positive proof the far side executed.
	//  3. The deadline expired mid-reap.
	switch {
	case errors.Is(err, context.DeadlineExceeded):
	case isSandboxAmbiguousExit(err):
	case !answered:
	default:
		// The remote side ran and reported a definite status: that is an ANSWER,
		// so it latches and the record may be retired.
		p.reaped = true
		p.reapErr = reapErr
		p.logReapFailure(reapErr)
		return reapErr
	}
	reapErr = fmt.Errorf("%w: %w", ErrWorkspaceStateUnknown, reapErr)
	p.logReapFailure(reapErr)
	return reapErr
}

// logReapFailure logs a failed reap once per distinct cause. The daemon retries
// a retained kill for as long as it takes, and the row carries the running count
// (#8381). Callers hold reapMu.
func (p *sandboxProvisioner) logReapFailure(reapErr error) {
	if p.reapLogged.first(reapErr.Error()) {
		log.ErrorLog.Printf("sandbox runtime: %v", reapErr)
	}
}

// The reap's proof-of-execution marker.
//
// A fixed string echoed verbatim does NOT work, and the first version of this
// was wrong for exactly that reason: the marker also appears in the SCRIPT handed
// to sandbox_ssh, so a supported wrapper that logs its argv (`set -x`, or any
// wrapper that traces what it runs) reproduces the marker in combined output
// while failing LOCALLY, before ssh ever runs. Matching it then latched a
// wrapper failure as a definite remote answer — the precise bug the sentinel was
// added to prevent.
//
// So the marker is CHALLENGE-RESPONSE, not a password. af generates a lowercase
// hex nonce per reap; the remote shell must return it UPPERCASED. The script text
// contains only the lowercase form, so a wrapper echoing its own argv can never
// produce the uppercase answer — only actually running `tr` on the far side can.
// `tr` is POSIX and present on every shell this backend can reach.
const sandboxReapMarkerPrefix = "af-sandbox-reaped-"

// sandboxReapChallenge returns the lowercase nonce to send and the uppercase
// response that only genuine remote execution can produce.
func sandboxReapChallenge(nonce string) (send, expect string) {
	return sandboxReapMarkerPrefix + strings.ToLower(nonce),
		strings.ToUpper(sandboxReapMarkerPrefix + nonce)
}

// reapScript kills the agent-server by IDENTITY, not by bare PID, then removes
// the session dir and prints the sentinel.
//
// The identity check is shared with the ssh runtime (remotePIDIdentityKillScript):
// a numeric PID can be recycled between provision and teardown, and a blind
// `kill` would then signal an unrelated process on the operator's own host. It
// verifies argv[0] is this session's unique af path before either signal.
//
// The kill's status is deliberately NOT discarded — an earlier draft wrote
// `kill …; rm …`, which let a FAILED signal still report a clean reap while the
// server kept running. The rm is chained so the directory is only removed once
// the process it belongs to is gone.
//
// THE PROOF IS NOT CHAINED TO THE RM, and that distinction is what makes the
// definite-failure latch reachable. `rm && respond` looks right and is not: the
// sentinel means "the far side executed", while rm's status means "and here is
// what happened". Chaining them collapses the two, so an ANSWERED failure — an rm
// that returns a real permission or filesystem status — arrives with no sentinel
// and is read as "we never reached the sandbox". reap then reports
// ErrWorkspaceStateUnknown and retries forever, for a cause that will answer the
// same way every time. The old x/crypto reaper latched exactly this case, so the
// convergence would have regressed it. Emitting the proof unconditionally after
// the kill succeeds, and re-exporting rm's status as the script's own, keeps both
// facts and lets reap's `default:` branch latch.
func (p *sandboxProvisioner) reapScript(nonce string) (script, expect string) {
	send, expect := sandboxReapChallenge(nonce)
	rm := "rm -rf " + shellQuote(p.sessionDir)
	// The remote shell must TRANSFORM the challenge, so the answer never appears
	// in the text a logging wrapper would echo.
	respond := "printf '%s' " + shellQuote(send) + " | tr 'a-z' 'A-Z'"
	// A ':'-bearing session dir could not lead the pane PATH itself, so the
	// provision staged a colon-free indirection outside the dir this rm reaps
	// (#7770) — under $HOME/.af-path, $XDG_RUNTIME_DIR/.af-path, or a mktemp
	// root. The path is the persisted panePathDir — or, for the orphan sweep
	// (#7787), the link the dir's own marker recorded: no derivation could
	// name a mktemp-built one. The removal still PROVES the object is af's
	// before deleting — a symlink whose readlink equals this session dir —
	// because a repointed or planted leaf is not af's to delete. Its status is
	// deliberately discarded: the session dir's rm remains the group's answer,
	// and a leftover link can only dangle into a dir that no longer exists.
	// rmdir drops the link's parent only when af left it empty.
	linkRm := ""
	if p.panePathDir != "" {
		linkRm = "; l=" + shellQuote(p.panePathDir) + "; if [ -L \"$l\" ] && [ \"$(readlink \"$l\")\" = " + shellQuote(p.sessionDir) + " ]; then rm -f -- \"$l\"; fi" +
			"; rmdir -- " + shellQuote(path.Dir(p.panePathDir)) + " 2>/dev/null"
	}
	seedRelease := p.seedLeaseReleaseScript()
	// A subshell so `exit "$rc"` reports rm's status as this group's status
	// without terminating anything that might follow it.
	removeAndConfirm := "( " + rm + "; rc=$?" + linkRm + seedRelease + "; " + respond + `; exit "$rc" )`
	afPath := p.sessionDir + "/" + sshAfBinaryName
	// A restart records the PID it launched on the HOST before af learns it, so a
	// daemon that exited in between leaves a row naming the dead server while the
	// restarted one runs. Reaping removes the session directory under whatever
	// still runs there, so the host's record is consulted too and a live match is
	// stopped (or the reap refused) first.
	hostKill := "( " + remoteRecordedPIDKillScript(p.agentServerPIDPath(), p.remotePID, afPath, p.tokenRef) + " )"
	if p.remotePID == "" {
		return hostKill + " && " + removeAndConfirm, expect
	}
	kill := remotePIDIdentityKillScript(p.remotePID, afPath, p.tokenRef)
	// A SUBSHELL, not a { } group. The identity-kill script ends in `exit 0` when
	// the process is already gone — the common case after a clean shutdown — and a
	// group command runs in the CURRENT shell, so that exit terminated the whole
	// remote script before `rm -rf` or the confirmation could run. The reap then
	// looked like "exited 0, never confirmed": the directory survived and the
	// record was retained forever. A subshell contains the exit and yields it as
	// the group's status, which is what `&&` needs.
	return hostKill + " && ( " + kill + " ) && " + removeAndConfirm, expect
}

// sandboxReapNonce makes each reap's challenge unique, so a marker captured from
// an earlier run's log cannot satisfy a later one.
//
// It is a var so the pre-flight failure path has a test: crypto/rand cannot be
// made to fail from a test on any platform af runs on, and that path decides
// whether a still-running sandbox keeps its record (#3449).
var sandboxReapNonce = func() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// isSandboxAmbiguousExit reports ssh(1)'s own 255, which cannot be told apart
// from a remote command exiting 255.
func isSandboxAmbiguousExit(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == sshBinaryExitAmbiguous
}

// unlatchReap drops the memoized delete answer: the latch records "the
// sandbox was torn down as of that call", and a wake that just brought the
// host back (resume_cmd for pause, or a failed pause's own recovery)
// invalidates it — a teardown that runs now must reach the provider again,
// not read the pre-revive answer. The pause/resume compensation paths call
// this the moment the host is proven or attempted up, which is exactly when
// the kill-during-wake path can face a resurrected runtime an earlier reap
// already reported gone (#5571 W11). reapMu serializes the drop against a
// reap in flight.
func (p *sandboxProvisioner) unlatchReap() {
	p.reapMu.Lock()
	p.reaped = false
	p.reapErr = nil
	p.reapMu.Unlock()
}
