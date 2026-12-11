package session

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os/exec"
	"path"
	"strings"
)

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
	// A subshell so `exit "$rc"` reports rm's status as this group's status
	// without terminating anything that might follow it.
	removeAndConfirm := "( " + rm + "; rc=$?" + linkRm + "; " + respond + `; exit "$rc" )`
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

func (p *sandboxProvisioner) stopTunnel() {
	// Unregistered even when there was never a child: the entry exists from
	// before the spawn, and StopAllSandboxTunnels must not revisit this
	// provisioner while the kill below is still in flight. stopped latches
	// with it — and stoppedCh closes — so a spawn still in flight kills its
	// own newborn rather than publish to a provisioner the registry no longer
	// names, and the transport supervisor parked on a backoff wakes and exits
	// (#5571 W2 supervision). The latch is checked because a retried reap
	// runs this again and a second close would panic.
	unregisterSandboxTunnel(p)
	if !p.stopped {
		p.stopped = true
		close(p.stoppedChanLocked())
	}
	killTunnel(p.tunnel)
	p.setTunnel(nil)
	// The dead generation's socket file is unlinked here — hygiene inside this
	// daemon's own generation dir only (#7495): the dir itself is swept by the
	// next daemon's startup pass once its lock proves the owner exited.
	p.removeTunnelSocketLocked()
}
