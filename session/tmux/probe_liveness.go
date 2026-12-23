package tmux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"sync"

	"github.com/sachiniyer/agent-factory/cmd"
	"github.com/sachiniyer/agent-factory/internal/execgroup"
	"github.com/sachiniyer/agent-factory/log"
)

// probeKind is the question a has-session caller is asking. It is stated at
// every call site, never inferred, because the SAME tmux answer — ENOENT on the
// socket — means different things to each (#4135, #5766):
//
//   - probeLiveness: is an EXISTING session's agent still alive? A socket a /tmp
//     cleaner unlinked while its server runs is unknown, not gone.
//   - probeRestore: respawn of an EXISTING session. It would REPLACE the session,
//     so "socket gone" read as dead starts a second agent beside a still-running
//     one. It keeps the uncertainty and the caller refuses.
type probeKind int

const (
	probeLiveness probeKind = iota
	probeRestore
)

// keepsSocketGoneUncertain reports whether this kind must treat a missing socket
// that a live server may still hold as unknown.
func (k probeKind) keepsSocketGoneUncertain() bool { return k == probeLiveness || k == probeRestore }

// ErrSessionSocketUnverified marks a restore refused because the session's tmux
// socket is gone but a live server may still be running its agent.
var ErrSessionSocketUnverified = errors.New("tmux socket unverified")

// socketClaimProofAvailable reports whether this platform can tell "a live
// server still holds the unlinked socket" from "none does". NoServerRunning's
// ENOENT disambiguation walks the process table (/proc) and signals servers, so
// it is only conclusive on linux. A package var so tests can pin the darwin shape.
var socketClaimProofAvailable = func() bool { return runtime.GOOS == "linux" }

// probeAnswer is a has-session result. socketGone marks the one unknown that is
// about the socket rather than a deadline, so a restore caller can refuse with a
// specific message instead of the timeout's. notOurs is the other such unknown:
// a session answered at the name that this af home cannot prove is its own
// (#8109) — never alive and never dead to this home. incarnation is the
// "#{session_id} #{pid} #{session_created}" of the session that answered, read
// in the same tmux process as the has-session; empty when tmux printed none.
type probeAnswer struct {
	exists, known, socketGone bool
	notOurs                   error
	incarnation               string
}

// ProbeSessionLiveness is ProbeSession for a caller asking "is the agent behind
// this EXISTING session still alive?" (probeLiveness). A session at the name that
// is not proven this home's reports unknown, with notOurs saying why.
func (t *TmuxSession) ProbeSessionLiveness() (exists bool, known bool, notOurs error) {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	a := t.probeOwnSessionAs(ctx, probeLiveness)
	return a.exists, a.known, a.notOurs
}

// ProbeSessionForRestore is ProbeSession for a caller deciding the fate of an
// EXISTING session during a restore pass (probeRestore): an unlinked socket under
// a possibly-live server is unknown, never absent. It is the probe every restore
// pass read must use, so no tab is classified dead with pre-spawn semantics while
// RestoreWithResult would refuse the same session (#6254).
func (t *TmuxSession) ProbeSessionForRestore() (exists bool, known bool) {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	a := t.probeOwnSessionAs(ctx, probeRestore)
	return a.exists, a.known
}

// probeOwnSessionAs is probeSessionAs for this session: a session that exists
// at the name answers "exists" only once its home marker clears the
// incarnation's cached home verdict; otherwise the answer is unknown (#8109).
func (t *TmuxSession) probeOwnSessionAs(ctx context.Context, kind probeKind) probeAnswer {
	a := probeSessionAs(ctx, t.cmdExec, t.sanitizedName, kind)
	if !a.exists {
		return a
	}
	if err := t.home.refusal(t.cmdExec, t.sanitizedName, a.incarnation); err != nil {
		return probeAnswer{notOurs: err}
	}
	return a
}

// incarnationFormat names one tmux session incarnation: a reused name gets a
// new id, and the server pid and creation stamp pin the id to its server.
const incarnationFormat = "#{session_id} #{pid} #{session_created}"

// homeVerdict caches sessionOwnershipRefusal for one tmux session incarnation
// (#8109). The AF_HOME marker is stamped by new-session and never changes, so
// an idle poll pays no tmux process for it; a session that takes over the name
// is a new incarnation and is read afresh. The read targets the incarnation's
// $id, so the verdict describes exactly the session the probe saw. A read that
// did not answer is not cached, and neither is a probe that printed no
// incarnation: both are asked again next time.
type homeVerdict struct {
	mu          sync.Mutex
	incarnation string
	err         error
}

func (v *homeVerdict) refusal(cmdExec cmd.Executor, name, incarnation string) error {
	id, _, _ := strings.Cut(incarnation, " ")
	if !strings.HasPrefix(id, "$") || len(strings.Fields(incarnation)) != 3 {
		_, err := homeOwnershipRefusal(cmdExec, ExactTarget(name), name)
		return err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.incarnation == incarnation {
		return v.err
	}
	_, err := homeOwnershipRefusal(cmdExec, id, name)
	if !errors.Is(err, errOwnershipUnanswered) {
		v.incarnation, v.err = incarnation, err
	}
	return err
}

// probeSessionAs is the name-only has-session probe for an explicit caller kind.
// The same tmux process also prints the answering session's incarnation; if
// that chained command fails, only a plain has-session may say the session is
// gone, so a display-message an older tmux rejects never reads as a dead agent.
func probeSessionAs(ctx context.Context, cmdExec cmd.Executor, name string, kind probeKind) probeAnswer {
	incarnation, stderr, err := runHasSession(ctx, cmdExec, name, true)
	if err != nil && ctx.Err() == nil {
		incarnation, stderr, err = runHasSession(ctx, cmdExec, name, false)
	}
	if err == nil {
		return probeAnswer{exists: true, known: true, incarnation: incarnation}
	}
	if ctx.Err() != nil {
		return probeAnswer{}
	}
	// Liveness falls back to the legacy answer where the platform cannot prove a
	// socket unclaimed (darwin), so it is not held unknown forever. Restore does
	// NOT: where the live-server check is inconclusive it refuses, because the
	// alternative is a second agent beside a running one.
	if !kind.keepsSocketGoneUncertain() || (kind == probeLiveness && !socketClaimProofAvailable()) {
		return probeAnswer{known: true}
	}
	if exitErr := (*exec.ExitError)(nil); errors.As(err, &exitErr) && len(exitErr.Stderr) == 0 && stderr.Len() > 0 {
		exitErr.Stderr = stderr.Bytes()
	}
	if diagnostic, exitOne := tmuxExitOneDiagnostic(err); exitOne &&
		classifyNoServerDiagnostic(diagnostic) == socketAbsent && !NoServerRunning(err) {
		return probeAnswer{socketGone: true}
	}
	return probeAnswer{known: true}
}

// runHasSession runs one bounded has-session, chained with the incarnation's
// display-message when withIncarnation is set. stderr is the only place tmux's
// reason lives; a Run-based probe otherwise sees a bare "exit status 1".
func runHasSession(ctx context.Context, cmdExec cmd.Executor, name string, withIncarnation bool) (string, *bytes.Buffer, error) {
	args := []string{"has-session", fmt.Sprintf("-t=%s", name)}
	if withIncarnation {
		args = append(args, ";", "display-message", "-p", "-t", ExactTarget(name), incarnationFormat)
	}
	c := boundedTmuxCommand(ctx, args...)
	var stdout, stderr bytes.Buffer
	if c.Stdout == nil {
		c.Stdout = &stdout
	}
	if c.Stderr == nil {
		c.Stderr = &stderr
	}
	err := cmdExec.Run(c)
	execgroup.Reap(c)
	return strings.TrimSpace(stdout.String()), &stderr, normalizeWaitDelay(err)
}

// restoreExistence is restoreWithResult's existence read, as probeRestore. It
// returns the (existsOrUnknown, answered) pair sessionExistsReportingAnswer
// does, plus an error when the socket is gone under a possibly-live server:
// restore must not respawn beside it.
func (t *TmuxSession) restoreExistence() (existsOrUnknown, answered bool, err error) {
	// A session present in the primed restore-pass listing (#6423) exists: skip its
	// own has-session. Absent from the listing is NOT "gone" (it may postdate the
	// listing), so that case still asks tmux below.
	// It still pays the home check: the listing names sessions, not homes (#8109).
	if gen, ok := currentSnapshot().generation(t.sanitizedName); ok {
		incarnation := gen.sessionID + " " + gen.serverPID + " " + gen.created
		if err := t.home.refusal(t.cmdExec, t.sanitizedName, incarnation); err != nil {
			return true, false, restoreRefusedNotOurs(err)
		}
		return true, true, nil
	}
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	a := t.probeOwnSessionAs(ctx, probeRestore)
	if a.notOurs != nil {
		return true, false, restoreRefusedNotOurs(a.notOurs)
	}
	if a.socketGone {
		return true, false, fmt.Errorf("restore deferred: %w — not respawning session %q beside a possibly-running agent; "+
			"the session is kept as it was. Find the tmux server (tmux ls, or af doctor) and retry "+
			"once its socket is reachable or the server is stopped",
			ErrSessionSocketUnverified, t.sanitizedName)
	}
	if !a.known {
		log.WarningLog.Printf("tmux has-session for %s timed out after %s; the server is wedged, so "+
			"reporting the session as still present rather than risk a false teardown", t.sanitizedName, tmuxCommandTimeout)
		return true, false, nil
	}
	return a.exists, true, nil
}

// restoreRefusedNotOurs is restore's refusal for a session at the name that this
// home cannot prove is its own: neither reattached to nor respawned over.
func restoreRefusedNotOurs(err error) error {
	return fmt.Errorf("restore refused: %w — af neither attaches to nor respawns over it; the session is kept as it was", err)
}
