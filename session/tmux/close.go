package tmux

import (
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/internal/teardownreq"
	"github.com/sachiniyer/agent-factory/log"
)

// errPaneQueryFoundNoPane marks a pane-PID query that tmux ANSWERED with no
// pane at all — measured: `display-message -p -t '=missing:' '#{pane_pid}'`
// exits 0 with EMPTY output for a session that does not exist.
//
// Distinct from every other panePID failure on purpose. "tmux gave me output I
// could not parse" and "tmux said there is no pane" are not the same claim, and
// only the second is evidence of absence (Codex on #2966).
var errPaneQueryFoundNoPane = errors.New("tmux reported no pane for this session")

// ErrSessionStillAlive marks the one PaneStateUnknown teardown that is not an
// unobservable process: tmux answered the post-kill probe and confirmed the
// session remains present. Callers may retry or restore its existing identity;
// every other unknown outcome must assume a detached writer may remain.
var ErrSessionStillAlive = errors.New("tmux session is still alive")

// ErrSessionVanishedBeforeCapture marks a pane-list read that failed because
// tmux says the session does not exist. Whether that is a determinate EMPTY or a
// lost ancestry depends on the caller: see CaptureSessionProcessTrees.
var ErrSessionVanishedBeforeCapture = errors.New("tmux session was gone before its panes could be listed")

// PaneState is what a bounded teardown could ESTABLISH about a tmux session, and
// it is returned SEPARATELY from the error on purpose (#1917).
//
// Bounding the tmux commands introduced a third answer next to "killed" and
// "failed to kill": "the server never replied, so I do not know". That answer has
// to reach the caller who deletes or moves the workspace, and returning it only as
// an error type did not work — four separate layers reduced it to
// log-the-error-and-carry-on, which is byte-for-byte identical to having no
// timeout at all, and each one ended in a destructive step running against a
// session that might still be alive.
//
// An error can be swallowed by accident; a second return value cannot. Every
// caller must name it, and a caller that wants to ignore it has to write the
// ignore down. That is the whole point of the type: it makes the unknown case
// impossible to drop silently rather than merely possible to detect.
type PaneState int

const (
	// PaneStateUnknown (the ZERO VALUE): a bounded tmux command tripped its
	// deadline, the pane process remained alive after bounded teardown, or nobody
	// established its state at all. No caller may take a destructive step on this:
	// deleting or moving a workspace an agent is still writing to destroys the
	// user's work on a guess. Retry instead.
	//
	// Unknown is the zero value deliberately (#1917). The safe outcome must be the
	// LAZY outcome: a state nobody set refuses to destroy rather than permitting it.
	PaneStateUnknown PaneState = iota
	// PaneStateKnown: every tmux command in the teardown ANSWERED. The session is
	// gone, or it survived a kill tmux reported on — either way its state was
	// established, and the caller's own best-effort contract (#478/#967) governs.
	PaneStateKnown
)

// Close terminates the tmux session and cleans up resources. It reports whether
// tmux actually established the session's fate (see PaneState) alongside any
// error: callers that go on to touch the session's workspace MUST gate on the
// state, not on the error.
//
// Post-#1592-PR7 a TmuxSession holds no attach PTY or client child (the
// tmux-server-mediated attach driver was retired), so Close is now just
// kill-session plus the leaked-process reap — no PTY close, no attach-goroutine
// drain, no killAttach/termAttach coordination.
// closeRun executes ONE Close and OWNS its state, mirroring git's cleanupRun.
//
// Close used to assert PaneStateKnown up front and downgrade by hand at each place
// a deadline could trip — and a missed one (the has-session probe) shipped, letting
// a caller delete a workspace whose session tmux had never confirmed dead. The
// author no longer writes the state: every bounded tmux command goes through
// run.tmux, which records a tripped deadline, and state() derives the answer.
type closeRun struct {
	t       *TmuxSession
	unknown bool
}

// closeProcessOutcome carries the process-tree half of teardown separately from
// tmux's PaneState. Close remains latency-oriented and discards it; the destructive
// CloseAndWaitForPaneExit path requires both answers before authorizing workspace
// cleanup.
type closeProcessOutcome struct {
	captureErr error
	remaining  []proctree.Process
	// protected is the never-signal verdict set computed pre-kill from the
	// capture's own snapshot — the same one the reap exempted by. The
	// survivors refusal consults it so a survivor excluded as an af-daemon
	// CLAIM is named with its claimant pid and remedy, not just a bare pid
	// list (#7496 R2).
	protected protectedSet
}

// tmux runs one bounded tmux command and RECORDS a tripped deadline. The only
// place in the close path that decides what a deadline means.
func (r *closeRun) tmux(args ...string) error {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	err := r.t.runTmuxBounded(ctx, args...)
	if err != nil && ctx.Err() != nil {
		r.unknown = true
		return fmt.Errorf("%w: %s after %s", ErrTmuxTimeout, args[0], tmuxCommandTimeout)
	}
	return err
}

// output is tmux for a command whose stdout matters (the guarded kill prints
// which branch ran): the same bounded run, recording a tripped deadline.
func (r *closeRun) output(args ...string) ([]byte, error) {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	out, err := r.t.outputTmuxBounded(ctx, args...)
	if err != nil && ctx.Err() != nil {
		r.unknown = true
		return nil, fmt.Errorf("%w: %s after %s", ErrTmuxTimeout, args[0], tmuxCommandTimeout)
	}
	return out, err
}

// probe asks whether the session still exists, routed through the STRICT
// existence semantics every other absence-acting caller already uses
// (probeSessionStrict, and tmuxProvedSessionAbsent underneath it). A timed-out
// probe marks the run unknown and reports ok=false — and so does a probe that
// FAILED FAST with an error that is not positive evidence of absence (fork/exec
// EAGAIN, socket-unlink, ...). Only a positively CONFIRMED absence — tmux's own
// "can't find session: <name>" diagnostic, a definitive no-server answer, or an
// unclassified exit 1 corroborated by an authoritative session listing — reports
// (false, true, nil) and lets gone stay true.
//
// The package invariant (server_presence.go): "absence is still proved by a read
// that happened, never inferred from one that failed." The lossy probeSession this
// replaced collapsed every fast non-timeout failure into (false, true), so a probe
// read that FAILED FAST was read as a confirmed absence — leaving gone at its
// initialized true and firing revokeLaunchCapabilities on a still-alive session,
// while swallowing the kill error and returning (PaneStateKnown, nil): a clean
// false success (#4731). The strict probe returns (false, false, err) for those
// failures, so they take the !ok -> PaneStateUnknown refusal branch exactly like
// the timed-out probe does, mirroring the pairing CleanupSessions already pins
// (TestCleanupSessionsKillFailureReprobeFailureIsUnknown).
func (r *closeRun) probe() (exists bool, ok bool, probeErr error) {
	exists, known, probeErr := probeSessionStrict(r.t.cmdExec, r.t.sanitizedName)
	if !known {
		r.unknown = true
	}
	return exists, known, probeErr
}

func (r *closeRun) state() PaneState {
	if r.unknown {
		return PaneStateUnknown
	}
	return PaneStateKnown
}

func (t *TmuxSession) Close() (PaneState, error) {
	state, err, _ := t.close(false)
	return state, err
}

// closeOwnershipRefusal is the home check a teardown makes before it reads,
// captures or kills anything by this session's name (#8109): the name carries
// no af home, so a same-named session of another home answers to it. nil lets
// the close proceed — the marker proves this home, or there is none (logged, as
// the one guess this check makes), or the read failed because the session is
// provably gone, which leaves nothing to kill and keeps the idempotent close
// (#967). Anything else is a refusal the caller reports as PaneStateUnknown.
func (t *TmuxSession) closeOwnershipRefusal() error {
	unmarked, err := homeOwnershipRefusal(t.cmdExec, ExactTarget(t.sanitizedName), t.sanitizedName)
	if err == nil {
		if unmarked {
			log.InfoLog.Printf("tmux session %s carries no %s marker (a pre-marker af build or tmux < 3.2); closing it as this home's own",
				t.sanitizedName, EnvMarkerHome)
		}
		return nil
	}
	if errors.Is(err, ErrTmuxTimeout) {
		return err
	}
	exists, known, probeErr := probeSessionStrict(t.cmdExec, t.sanitizedName)
	if known && !exists {
		return nil
	}
	return errors.Join(fmt.Errorf("%w; the session was not killed", err), probeErr)
}

// close is the single tmux/process teardown implementation. waitForProcesses is
// false for interactive teardown (the captured-tree reaper remains asynchronous)
// and true only when a caller will mutate the worktree immediately afterward.
func (t *TmuxSession) close(waitForProcesses bool) (PaneState, error, closeProcessOutcome) {
	// closeAndWaitForPaneExit, the only waiting caller, has already made this
	// check before its own pane read.
	if !waitForProcesses {
		if err := t.closeOwnershipRefusal(); err != nil {
			return PaneStateUnknown, err, closeProcessOutcome{}
		}
	}
	// Every af-initiated teardown of a tracked session routes here, so marking
	// before kill-session runs is what lets the status monitor tell "af asked"
	// from "vanished on its own" (#4472). A capture already in flight during
	// teardown then reads the mark on its error path. The mark lands on the
	// CURRENT monitor — scoped to this session generation, so a same-object
	// restart can neither inherit it nor wipe an old poll's attribution — and
	// settles on return, which is what lets a later post-settle successful
	// poll retire a mark whose teardown demonstrably did not take (Codex on
	// #4473).
	markedMon, probeAnswered := t.markTeardownInitiated()
	defer t.settleTeardown(markedMon)
	var errs []error
	r := &closeRun{t: t}
	if !probeAnswered {
		// The mark's identity probe already spent a full tmuxCommandTimeout
		// without an answer — the server is wedged, so list-panes and
		// kill-session would each pay the same deadline for the same
		// non-answer. Report the run unknown from the probe's own failure
		// instead of stacking two more budgets onto a wedged Close (Codex on
		// #4473). No mark was set: no kill-session was ever sent, so no af
		// request exists to attribute a later vanish to.
		r.unknown = true
		errs = append(errs, fmt.Errorf("%w: session identity probe after %s", ErrTmuxTimeout, tmuxCommandTimeout))
		return r.state(), errors.Join(errs...), closeProcessOutcome{}
	}

	// Capture the panes' process trees before kill-session — afterwards any
	// survivor is reparented to init and its ancestry is unrecoverable
	// (#1104). Protection is computed from the SAME snapshot the capture used,
	// at the same pre-kill point: a CLI dying on the kill reparents a daemon
	// the pane spawned out from under the server, and protection decided from
	// a later table is decided from the wrong one (Codex on #7433, #7435
	// item 3).
	captured, captureErr := captureSessionProcessTrees(t.cmdExec, t.sanitizedName, "", false)
	leaked := captured.Procs
	protected := reapProtectedSet(captured.Snapshot, leaked, nil)

	// A held dead pane whose live pid cannot be proven to be this session's
	// own root refuses the whole teardown BEFORE any kill-session (#7988):
	// the kill would leave the ambiguous pid running with the row and the
	// session — the only evidence a retry re-decides — gone behind it. This
	// is the rule CleanupSessions already follows for an incompletely
	// captured session (cleanup.go): kill nothing while ownership is
	// undecided. The session, the record and the refusal all outlive this
	// attempt, and every retry re-reads the same dead-pane row while that
	// process lives. errs carries the refusal so Close's callers — the
	// non-waiting ones that gate on the error, never on the state — keep
	// their cleanup handle instead of dropping the tab over it.
	if errors.Is(captureErr, errDeadPaneOwnershipAmbiguous) {
		errs = append(errs, captureErr)
		return r.state(), errors.Join(errs...), closeProcessOutcome{captureErr: captureErr, protected: protected}
	}

	// Bounded by tmuxCommandTimeout (#1917), through the run so the deadline counts
	// itself: an unbounded kill-session against a wedged server blocks
	// daemon.KillSession forever behind its kills-in-flight guard, leaving the
	// session undeletable until the daemon restarts.
	// Sessions grouped with this one share its windows, so they go first: the
	// source kill below would otherwise leave the window, and the process in it,
	// alive behind a mate (#6078). Best-effort — a mate that is already gone is
	// the desired end state.
	//
	// Skipped when this close has already seen the server fail to answer (the
	// process-tree capture or an earlier command tripped the deadline): the listing
	// would spend another full deadline against the same wedged server, which is
	// exactly what the rest of this path refuses to do. The loop stops at the first
	// mate kill that trips it for the same reason.
	if !r.unknown && !errors.Is(captureErr, ErrTmuxTimeout) {
		for _, mate := range t.groupMateSessions() {
			if r.unknown {
				break
			}
			_ = r.tmux("kill-session", "-t", ExactTarget(mate))
			// A mate's windows are gone or going with the group; whatever
			// default-command capability it held ends with it.
			revokeLaunchCapabilities(mate)
		}
	}
	// gone: the session no longer exists on tmux's own answer (killed, or already
	// absent). Only then does its per-pane launch capability end — a close that
	// could not tell, or that left the session live, keeps it (#4731).
	gone := true
	if err := r.tmux("kill-session", "-t", ExactTarget(t.sanitizedName)); err != nil {
		switch {
		case r.unknown:
			gone = false
			// r.tmux already wrapped this as ErrTmuxTimeout.
			errs = append(errs, err)
			// The deadline tripped, so the session's real state is UNKNOWN. Do NOT
			// probe has-session: it would spawn another tmux command against the same
			// wedged server and hang identically, defeating the bound we just came
			// here for (see tmuxTimeoutContext). A session we cannot confirm dead may
			// well be alive, and its processes are then not leaks.
			leaked = nil
		default:
			// kill-session ANSWERED with a failure, fast. Ask what actually happened —
			// but the strict probe is bounded and three-valued, so a probe that did not
			// answer (timed out) AND a probe that failed fast with an error that is not
			// positive evidence of absence (fork/exec EAGAIN, socket-unlink, ...) both
			// report ok=false and mark the run unknown inside r.probe. A close that
			// could not tell, or that left the session live, keeps it (#4731): only a
			// positively confirmed absence ((false, true)) leaves gone at its
			// initialized true and reaches the idempotent-success / revocation branch.
			exists, ok, probeErr := r.probe()
			switch {
			case !ok:
				gone = false
				// The post-kill probe could not establish the session is gone, so the
				// session's fate is UNKNOWN: the kill error must stay surfaced and no
				// post-kill cleanup (revocation, reaping) may run against a session that
				// may still be live. The strict probe's error already carries
				// ErrTmuxTimeout when the probe actually timed out, so callers that gate
				// on the sentinel (start.go, the lost-restore classifier) keep
				// classifying the timeout (#1917). A fast failure is named for what it
				// is — rather than laundered into a timeout — with the kill error intact.
				if errors.Is(probeErr, ErrTmuxTimeout) {
					errs = append(errs, fmt.Errorf("%w: has-session probe after kill-session failed (%w)",
						ErrTmuxTimeout, err))
				} else {
					errs = append(errs, fmt.Errorf("has-session probe after kill-session failed (%w): %w",
						err, probeErr))
				}
				leaked = nil
			case exists:
				gone = false
				errs = append(errs, errors.Join(fmt.Errorf("error killing tmux session: %w", err), ErrSessionStillAlive))
				// tmux refused the teardown and answered that the session is live, so
				// no af request describes it any more — provided the live session is
				// the generation the monitor polls; a replacement behind the name
				// does not discharge af's teardown of the bound one (Codex on
				// #4473). Callers such as the account swap keep monitoring it, and
				// a later vanish af never asked for must reach ERROR. The timed-out
				// branches above leave the mark: af asked, and nothing answered
				// that the request failed.
				t.clearTeardownMarkForConfirmedGeneration()
				// Idempotent teardown (#967): a kill-session that fails because the
				// session is already gone has achieved Close's goal — a dead session is
				// the desired end state. Only a session that survives the kill is a
				// genuine failure. Probe has-session rather than matching tmux's bare
				// "exit status 1", which it reuses for unrelated errors.
				//
				// The state stays KNOWN: tmux answered, and this session is alive.
				// Callers keep their pre-#1917 best-effort contract here (#478) — see
				// the note on that trade in teardownKill.
				//
				// The session survived — its processes are not leaks. Do not reap.
				leaked = nil
			}
		}
	}
	if gone {
		revokeLaunchCapabilities(t.sanitizedName)
	}

	// The process that asked for this teardown is still blocked on its reply
	// (#5182): it cannot exit inside the grace period, and reaping it would
	// kill the reply it is waiting to read. It stays IN the captured set —
	// reapSessionProcesses spares it per-signal while the registry still
	// tracks it — rather than dropping out here, where a reprieve that ended
	// mid-reap could never be reconsidered (Codex on #5186).

	// Async so the SIGHUP grace period never adds latency to user-driven
	// teardown; the daemon and TUI processes are long-lived, so the sweep
	// always gets to finish. CLI kills run daemon-side (KillSession RPC).
	processes := closeProcessOutcome{captureErr: captureErr, protected: protected}
	if len(leaked) > 0 {
		// Close IS the requested teardown (#2765): a caller asked for this session
		// to die, so every process in its pane tree dying with it is the operation
		// succeeding, not a leak. The requester is skipped by the reaper itself
		// while its registration holds — never waited on, never signalled.
		if waitForProcesses {
			processes.remaining = reapSessionProcesses(reapOnRequest, t.sanitizedName, leaked, reapGraceWait, reapTermWait, protected, nil)
		} else {
			// Capture the test seam and waits before launching the goroutine.
			done, name := t.closeReapDone, t.sanitizedName
			grace, term := reapGraceWait, reapTermWait
			go func() {
				reapSessionProcesses(reapOnRequest, name, leaked, grace, term, protected, nil)
				if done != nil {
					done()
				}
			}()
		}
	}

	// errors.Join, not a flattened string: the ErrTmuxTimeout sentinel has to stay
	// reachable through errors.Is for callers that gate on it (#1917). The old
	// hand-built message erased it. The state is DERIVED from the run — this
	// function never names a PaneState constant.
	return r.state(), errors.Join(errs...), processes
}

// CloseAttachOnly is the non-destructive sibling of Close: it releases whatever
// this particular TmuxSession object opened to view/drive the session, WITHOUT
// running `tmux kill-session`. The daemon uses it to discard a duplicate
// Instance built from disk (#867) when the canonical, still-tracked instance
// shares the same live session — killing there would tear down state the
// canonical instance shares.
//
// Post-#1592-PR7 a TmuxSession holds no attach PTY or client child (the
// tmux-server-mediated attach driver was retired) and Restore opens no render
// client, so a throwaway TmuxSession has nothing to release at this layer — the
// clientless WS broker/pipe-pane data plane is owned by the agent-server, on its
// own lifecycle. The method stays on the interface for the #867 discard path;
// its body is now a no-op.
func (t *TmuxSession) CloseAttachOnly() error {
	return nil
}

// paneExitWait bounds how long CloseAndWaitForPaneExit blocks for the pane
// process to die. Long enough for an agent to handle SIGHUP and flush state,
// short enough that teardown of a wedged process doesn't hang the caller.
var paneExitWait = 3 * time.Second

// CloseAndWaitForPaneExit terminates the tmux session like Close, then waits for
// every process captured from the pane (root, descendants, and SID members) to
// exit or finish the bounded TERM→KILL reaper. `tmux kill-session` only delivers
// SIGHUP and returns immediately; any survivor that is still flushing state files
// (.claude/, .turbo/, ...) races directory removal and leaves a half-deleted
// worktree behind ("Directory not empty", #802). Callers that delete the session's
// worktree right after teardown must use this instead of Close.
//
// paneExitWait bounds ONLY the root fallback poll below, NOT the whole call —
// a distinction #1917 was misread on. The tmux commands are what a wedged server
// stalls, and each carries its own tmuxCommandTimeout: display-message (panePID),
// then Close's list-panes, kill-session, and at most one strict existence probe.
// That probe is not one command: probeSessionStrict runs has-session and may
// corroborate with a session listing, each with a 0.5s socket watch on ENOENT,
// and repeats the pair once if the socket reappeared — about 42s at worst, the
// figure daemon's killWatchdogPerTab budgets for (#7321). The captured-tree reaper adds at most reapGraceWait + reapTermWait + one final second.
// So the real worst case remains finite —
// which is the property daemon.KillSession needs, since it holds a per-session
// kills-in-flight guard across this call with no deadline of its own.
func (t *TmuxSession) CloseAndWaitForPaneExit() (PaneState, error) {
	state, _, err := t.closeAndWaitForPaneExit(false, "")
	return state, err
}

// CloseAndWaitForPaneExitReportingBlindness is CloseAndWaitForPaneExit plus the
// one fact a caller cannot otherwise learn: whether this session VANISHED WITH NO
// PANE EVER OBSERVED.
//
// On that branch tmux has forgotten the ancestry and the AF_SESSION scan is the
// only evidence — which is vacuous for a session that never exported a marker
// (tmux < 3.2, or a pre-marker build). A caller about to mutate the workspace
// needs to know it is standing on that evidence so it can look for markerless
// occupants instead (#2998).
//
// It is reported rather than acted on here because the check belongs AFTER every
// tab is closed: tabs of one instance share a worktree, so a scan run while a
// sibling is still live reports that sibling.
func (t *TmuxSession) CloseAndWaitForPaneExitReportingBlindness() (PaneState, bool, error) {
	return t.closeAndWaitForPaneExit(false, "")
}

// CloseAndWaitForPaneExitTrustingOwnGeneration is
// CloseAndWaitForPaneExitReportingBlindness for the one class of caller that can
// vouch for something the generic path cannot: exclusive ownership of this
// session's lifecycle for the ENTIRE call (#3413). Archive and kill are those
// callers — reaching here through
// closeTabForDestructiveTeardown while holding this session's op-lock unbroken,
// with the instance still occupying its (repo, title) map slot — so no other
// daemon-created instance can mint a same-named replacement mid-call, and a
// foreign af HOME is excluded before the generation check ever runs
// regardless. With #3309's actual risk structurally ruled out here, a
// vanished session whose live processes carry a NEWER
// generation than any captured predecessor (a session that flapped through a
// restore while its teardown was starting) is reapable instead of being refused
// forever behind a guard built for callers with no such guarantee. Every other
// caller keeps using the two methods above, and #3309's protection for them is
// unchanged.
func (t *TmuxSession) CloseAndWaitForPaneExitTrustingOwnGeneration() (PaneState, bool, error) {
	return t.closeAndWaitForPaneExit(true, "")
}

// CloseAndWaitForPaneExitClearingOwnLeftovers is
// CloseAndWaitForPaneExitReportingBlindness for the sandbox's in-place relaunch
// of an agent whose session had already vanished (#8851), and for no other
// caller. Its caller holds agentOpMu across the stop and the respawn, and
// every operation that can start a session under this name takes that lock
// too, so no same-name replacement can appear while it runs.
//
// On the vanished-session sweep it admits, besides everything the strict sweep
// admits, a leftover of this session's own last launch: a process carrying
// this AF_HOME, this session name and EXACTLY the generation this TmuxSession
// recorded from the live session (launchGeneration), whose ancestry reads all
// the way up with no tmux server on it that does not itself carry those
// markers — the shape Claude leaves when a background command it started
// detached (setsid) is reparented to init. A marked process with any other
// generation, or none, is still refused and nothing is signalled. With no
// recorded generation this is exactly the strict close.
func (t *TmuxSession) CloseAndWaitForPaneExitClearingOwnLeftovers() (PaneState, bool, error) {
	return t.closeAndWaitForPaneExit(false, t.LaunchGeneration())
}

// LaunchGeneration is the generation recorded by noteLaunchGeneration, or ""
// when no pane resolution has answered with one in this process.
func (t *TmuxSession) LaunchGeneration() string {
	if g := t.launchGeneration.Load(); g != nil {
		return *g
	}
	return ""
}

func (t *TmuxSession) noteLaunchGeneration(generation string) {
	if generation != "" {
		t.launchGeneration.Store(&generation)
	}
}

func (t *TmuxSession) closeAndWaitForPaneExit(trustLiveGeneration bool, leftoverGeneration string) (PaneState, bool, error) {
	// Invalidate any prior closed-conclusively proof before starting a fresh close
	// attempt. A previously latched true persists through a blind refusal or a
	// PaneStateUnknown return — neither of those re-routes through the flag
	// clearing entry points (Start or RestoreWithResult's live-session branch) —
	// so the stale flag could let stopForAccountSwap skip a session that still has
	// a live pane (#703b4a70 follow-up). Clear here and re-latch below only on
	// conclusive non-blind success.
	t.setClosedConclusively(false)
	if err := t.closeOwnershipRefusal(); err != nil {
		log.WarningLog.Printf("tmux session %s: %v; refusing teardown and worktree cleanup", t.sanitizedName, err)
		return PaneStateUnknown, false, err
	}
	row, pidErr := t.panePID()
	pid := row.pid
	var (
		paneProcess proctree.Process
		waitForPane bool
		processErr  error
	)
	// A held dead pane's pid is not followed on its own (#4506 review): once tmux
	// reaped the root, the pid may name an unrelated process. The captured process
	// set below still holds the root whenever it is still this pane's, and the
	// bounded reap waits for every process in that set.
	if pidErr == nil && !row.dead {
		// Capture the process IDENTITY before kill-session. Polling the bare PID
		// afterwards confuses both an unreaped zombie and a recycled PID with the
		// original pane still running (#2103). The process-table identity makes
		// both distinctions explicit.
		paneProcess, waitForPane, processErr = capturePaneProcess(pid)
		switch {
		case processErr == nil && waitForPane:
			// Same evidence PaneRootProcess stamps: the resolved root's
			// (pid, StartID) — whose pid is also the pane SID — is what a
			// later blind retry's vanished-session sweep may admit on (#7435
			// R2), including on a TmuxSession that never saw setRuntimeLaunch.
			t.reconcilePaneRootEvidence(paneRootAnswer{resolved: paneProcess})
		case processErr != nil:
			// The capture could not answer — it disproves nothing, so the
			// standing anchor keeps (R17's keep as a named input, #7484
			// item 3).
			t.reconcilePaneRootEvidence(paneRootAnswer{keep: paneRootKeepUnanswered})
		default:
			// The capture answered with no live root: only a CAPTURED live
			// root may replace the anchor — a root that exited in the
			// panePID→snapshot gap carries no identity, and treating that as
			// evidence erases the previous anchor's SID and tier-2 root, so
			// the surviving cohort would refuse forever on every retry
			// (Codex 4596311717, kept as a named input, #7484 item 3).
			t.reconcilePaneRootEvidence(paneRootAnswer{keep: paneRootKeepExited})
		}
	}
	closeState, closeErr, processes := t.close(true)

	// ONE list of reasons the worktree may not be touched, evaluated on EVERY
	// path (#2962). The shape this replaces returned early when panePID failed,
	// which skipped the two process-set gates below entirely — so on that branch
	// a list-panes that FAILED was never consulted at all, and survivors of the
	// reap were never noticed. Three separate holes, one missing funnel.
	//
	// The rule each case serves: this function does not report whether tmux
	// answered — Close does that — it reports whether the WORKTREE MAY NOW BE
	// MUTATED. Only positive evidence that nothing is left writing licenses that,
	// and a reason we could not obtain such evidence is not a weaker yes, it is a
	// no. Callers gate on the state and merely LOG the error
	// (closeTabForDestructiveTeardown), so anything short of a no here is a
	// licence to delete.
	// When BOTH reads say the session is absent, that is a determinate empty only
	// if nothing it spawned outlived it. tmux can no longer enumerate the
	// ancestry — but the AF_SESSION marker SURVIVES the session, which is the
	// same evidence CleanupSessions uses for a vanished session (#1104).
	//
	// Checking it here is what makes the answer independent of earlier attempts.
	// A teardown that refused because a pane was observed and its ancestry lost
	// gets retried (finishUserKill), and on the retry both tmux reads report
	// absence — so without this the second attempt would launder the first
	// attempt's lost ancestry into a clean empty and authorize deleting the
	// worktree under a detached descendant (Codex on #2966, round 4).
	var vanishedSurvivors error
	blind := processes.captureErr != nil && sessionGoneWithNoPaneObserved(processes.captureErr, pidErr)
	if blind {
		vanishedSurvivors = t.sweepVanishedSessionProcesses(trustLiveGeneration, leftoverGeneration)
	}

	refuse := func(why error) (PaneState, bool, error) {
		log.WarningLog.Printf("tmux session %s: %v; refusing worktree cleanup", t.sanitizedName, why)
		return PaneStateUnknown, blind, errors.Join(closeErr, why)
	}
	switch {
	case closeState != PaneStateKnown || closeErr != nil:
		// The session's fate was not established as GONE — it either could not be
		// determined, or the kill FAILED and the probe found the session still
		// alive. Close reports the survivor case as KNOWN on purpose: its own
		// contract is best-effort (#478), "tmux answered, and this session is
		// alive". That is a fine answer to Close's question and the wrong answer
		// to this one, because a live session may still be writing to the tree the
		// caller is about to delete. Reaping before deleting is only an invariant
		// if the reap is verified to have COMPLETED (#2025/#2440); a kill that was
		// merely requested proves nothing.
		if closeErr == nil {
			return refuse(fmt.Errorf("tmux did not establish that session %s is gone", t.sanitizedName))
		}
		// pidErr AND captureErr are joined, not dropped. This branch runs before
		// the cases that would otherwise report them, so returning closeErr alone
		// erases whichever ErrTmuxTimeout they carry — the sentinel #1917 keeps
		// reachable through errors.Is for callers that classify on it. Both are
		// reachable here: the pane query can time out, and so can list-panes.
		// errors.Join ignores nils, so the ordinary case is unchanged.
		return PaneStateUnknown, blind, errors.Join(closeErr, pidErr, processes.captureErr)
	case errors.Is(pidErr, ErrTmuxTimeout):
		// A TIMED-OUT panePID is not "nothing to wait on" (#1917). The server never
		// told us which process to wait for, so even with a successful kill we skip
		// the #802 pane-exit wait and cannot know the agent stopped writing.
		return PaneStateUnknown, blind, errors.Join(closeErr, pidErr)
	case processErr != nil:
		// We knew which PID tmux owned, but could not establish a process identity
		// to follow across teardown. A successful kill-session is not enough to
		// prove that process stopped writing.
		return PaneStateUnknown, blind, errors.Join(closeErr, processErr)
	case vanishedSurvivors != nil:
		// The session is gone, but the marker scan says something it spawned is
		// not — or could not be checked at all.
		return refuse(vanishedSurvivors)
	case processes.captureErr != nil && !sessionGoneWithNoPaneObserved(processes.captureErr, pidErr):
		// The full process set was not established. A child may already have
		// detached/reparented and still be writing after the leader exits; leader
		// death cannot manufacture proof about descendants we failed to see.
		//
		// Reached now even when panePID failed, which is the point: that branch
		// used to return before this check, so an unreadable pane list produced a
		// confident "safe to delete".
		return refuse(fmt.Errorf("could not establish the pane's complete process tree before kill-session: %w",
			processes.captureErr))
	case len(processes.remaining) > 0:
		// A survivor excluded as an af-daemon CLAIM — unverified, or one this
		// build's parse cannot decide — is named with its claimant and remedy
		// (#7496 R2): the generic pid list alone leaves the operator the
		// daemon-shaped blocker with no way to act on it.
		return refuse(fmt.Errorf("pane processes %s are still alive after bounded teardown%s",
			processPIDList(processes.remaining),
			unverifiedDaemonSurvivorClause(processes.remaining, processes.protected)))
	case waitForPane && !waitForPaneExitOrRequester(paneProcess, teardownreq.TmuxTarget(t.sanitizedName), paneExitWait):
		// kill-session returning establishes only that SIGHUP was sent, not that
		// the process stopped writing.
		//
		// A tracked teardown requester is never waited on here (#5182): when it
		// IS the captured pane root it cannot exit while this teardown's reply
		// is outstanding, so the wait could only burn paneExitWait to a refusal
		// its own request caused. It exits when the reply lands — and the wait
		// re-checks the registry on every poll because registration can land
		// mid-wait.
		return refuse(fmt.Errorf("pane process %d is still alive %v after kill-session", pid, paneExitWait))
	}

	// Every gate passed: tmux established the session is gone, the pane's process
	// set was read, and nothing from it survived the bounded reap.
	//
	// A non-timeout pidErr is deliberately dropped here rather than reported. It
	// means tmux answered and could not name a pane — but the session-gone fact
	// comes from Close, and the nothing-still-writing fact comes from the captured
	// process set, which INCLUDES the pane leader. Neither depends on the PID
	// query, so it has nothing left to tell the caller.
	//
	// A conclusive teardown that OBSERVED the pane (blind is false) latch the
	// closed-conclusively flag so the redundant stopForAccountSwap can skip
	// re-closing an already-dead session instead of re-classifying it blind and
	// wrapping ErrAccountSwapAgentTeardownBlind onto an unrelated error — the
	// respawnFresh path, whose inner finishRecoverTabFailure already closed the
	// pane conclusively before its outer stopForAccountSwap runs (#703b4a70).
	//
	// Only the non-blind branch latches. A blind conclusive close (session gone
	// with no pane observed, ancestry lost) keeps the flag false so a later
	// stopForAccountSwap still re-checks (the ancestry scan is not safe to skip),
	// and an inconclusive close (PaneStateUnknown) stays false so the backstop
	// close in stopForAccountSwap still runs on the ts.Start-failure path where
	// no inner close ever ran (#703b4a70).
	if !blind {
		t.setClosedConclusively(true)
	}
	return PaneStateKnown, blind, nil
}

// sessionGoneWithNoPaneObserved reports whether an unreadable pane set is
// actually a determinate EMPTY.
//
// It is one only when BOTH reads agree the session is not there: tmux said so on
// the pane list, AND the pane PID query never named a pane either. That is the
// ordinary teardown of an already-exited agent, and refusing it would leave those
// worktrees uncollectable forever.
//
// If a pane PID WAS observed, the same tmux answer means the opposite: the
// session exited between the two reads, the ancestry list-panes would have
// returned is lost, and descendants or SID members that outlive the leader are
// unaccounted for. Leader death cannot prove they stopped writing (#1104/#802),
// so that stays a blocker (Codex on #2966).
func sessionGoneWithNoPaneObserved(captureErr, pidErr error) bool {
	// BOTH reads must say absence, and the pane query must say it SPECIFICALLY.
	// `pidErr != nil` was too weak: it also covers "display-message returned
	// output I could not parse", which happens while the session EXISTS. Pairing
	// that with a session that then vanished before list-panes would treat a lost
	// ancestry as an empty one and authorize deleting the worktree with detached
	// descendants never captured (Codex on #2966).
	return errors.Is(pidErr, errPaneQueryFoundNoPane) &&
		errors.Is(captureErr, ErrSessionVanishedBeforeCapture)
}

// sweepVanishedSessionProcesses answers "did anything this session spawned
// outlive it?" WITHOUT asking tmux, and acts on the answer rather than merely
// reporting it.
//
// It delegates to reapVanishedSessionProcesses, the flow CleanupSessions already
// uses for exactly this situation (#1104/#2765), because the ad-hoc scan this
// replaces got two things wrong that the shared flow has right (Codex on #2966,
// round 5):
//
//   - OWNERSHIP. Matching on AF_SESSION alone counts a same-named process from
//     ANOTHER agent-factory home — a leftover from a temp/dev install — as this
//     session's survivor, refusing cleanup forever over something that is not
//     ours. markedOrphanProcesses validates AF_HOME (and uid, and process
//     identity) and silently skips a foreign home, while an UNATTRIBUTABLE
//     process still blocks, which is the right split.
//   - REAPING. Only reporting a genuine SIGHUP-immune descendant leaves the
//     tombstone retried forever: each attempt rescans, finds it again, and never
//     signals it, so the leak and the stuck worktree both persist. The shared
//     flow reaps with the bounded TERM→KILL escalation and reports only what
//     SURVIVES that.
//
// A home we cannot resolve is not evidence of absence: it means no candidate can
// be attributed, so the sweep refuses.
//
// trustLiveGeneration is threaded straight from closeAndWaitForPaneExit's own
// caller (#3413): see CloseAndWaitForPaneExitTrustingOwnGeneration.
//
// leftoverGeneration is CloseAndWaitForPaneExitClearingOwnLeftovers' recorded
// generation, "" for every other caller (#8851).
func (t *TmuxSession) sweepVanishedSessionProcesses(trustLiveGeneration bool, leftoverGeneration string) error {
	ownHome, err := afHomeDir()
	if err != nil {
		return fmt.Errorf("tmux session %s is gone and its surviving processes cannot be attributed to this "+
			"agent-factory home: %w", t.sanitizedName, err)
	}
	// nil candidates and nil captureErr on purpose: there is no captured tree to
	// refresh — the marker scan IS the evidence standing in for the ancestry tmux
	// lost, so passing the capture failure through would make it a blocker again
	// and defeat the point.
	//
	// What the scan CANNOT do is prove membership on env alone (#7435 item 5,
	// R2): an af daemon EnsureDaemon'd out of the pane and every tmux server or
	// helper it later spawns all inherit the markers. The kernel evidence the
	// sweep may admit on is the pane-root identity the launch recorded — the
	// root led its own kernel session, so its pid IS the SID its surviving
	// same-session members carry, and the (pid, StartID) pair names the root
	// itself. With no recorded root the gate admits nothing: the sweep refuses
	// on any marked candidate instead of reaping on env markers.
	var membership cohortMembership
	if root := t.paneRootEvidence.Load(); root != nil {
		// The recorded pane SID plus its (pid, StartID) pair is what anchors
		// tier 2's generation-identity admission (#7435 R6): the cohort
		// derives Root from this same evidence, so a marker carrier that
		// fails kernel membership is still reapable when it began no earlier
		// than the pane root — the #3699 re-hosted shape. AgentExe is the
		// allowlist's identity: it comes from the session's recorded program,
		// NEVER the anchor's Comm — the pane root is af's `sh` wrapper, so
		// Comm answers "sh" for every agent launch (#7435 R16).
		membership = cohortMembership{
			PaneSIDs: map[int]bool{root.PID: true},
			Recorded: map[int]uint64{root.PID: root.StartID},
			Root:     *root,
			AgentExe: t.agentProgramExe(),
		}
	}
	// The server identity the last pane resolution recorded rides every
	// sweep, root evidence or not (#7469): the carrier attribution only needs
	// the server record — a session that never resolved a root still names
	// its server from the last answered row or the persisted seed.
	if server, ok := t.ServerEvidence(); ok {
		membership.OwnServer = server
	}
	membership.LeftoverGeneration = leftoverGeneration
	return reapVanishedSessionProcesses(t.sanitizedName, ownHome, nil, nil, membership, trustLiveGeneration)
}

// capturePaneProcess turns tmux's bare pane PID into a process-table identity
// before teardown. A PID absent from a successful snapshot is accepted as gone
// only when the kernel agrees with ESRCH. If the PID still exists, the snapshot
// was unable to identify it (or it became a zombie in the observation gap), and
// callers must keep cleanup unsafe rather than manufacturing an exit.
func capturePaneProcess(pid int) (proctree.Process, bool, error) {
	snap, err := proctree.Snapshot()
	if err != nil {
		return proctree.Process{}, false, fmt.Errorf("cannot inspect pane process %d before kill-session: %w", pid, err)
	}
	if process, ok := snap[pid]; ok {
		return process, true, nil
	}
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return proctree.Process{}, false, nil
	} else if err != nil {
		return proctree.Process{}, false, fmt.Errorf("cannot establish whether pane process %d already exited: %w", pid, err)
	}
	return proctree.Process{}, false, fmt.Errorf("pane process %d still exists but was absent from the process-table snapshot", pid)
}

// waitForPaneExitOrRequester waits on the pre-teardown process identity with the late-registration
// window closed (#5182): the requester registry is consulted on every poll, so
// a pane root that becomes a tracked requester mid-wait — now blocked on THIS
// teardown's reply — stops counting as a survivor at once rather than burning
// the whole bounded wait into a refusal its own request caused.
func waitForPaneExitOrRequester(process proctree.Process, target teardownreq.Target, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if isTeardownRequester(process, target) {
			log.InfoLog.Printf("pane process %d (%s) is a teardown requester blocked on this "+
				"teardown's reply; not counting it as a survivor (#5182)", process.PID, process.Comm)
			return true
		}
		if !proctree.AliveSame(process) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}
