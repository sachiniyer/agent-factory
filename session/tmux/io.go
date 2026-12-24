package tmux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/log"
)

// TapEnter injects a bare Enter into the pane via a clientless `send-keys`
// command (#1592 Phase 2 PR7). It replaces the old write of CR to the attach
// PTY: the tmux-server-mediated attach client is gone, so input now lands
// through a command exactly like the interactive multi-writer path. Used by
// the trust-prompt dismissal in CheckAndHandleTrustPrompt. A missing session
// surfaces ErrSessionGone so
// callers degrade gracefully instead of logging at ERROR (#510).
//
// Bounded by tmuxCommandTimeout (#2105): this runs on the daemon's unsupervised
// per-second poll, which walks instances SEQUENTIALLY, so an unbounded stall here
// freezes every later instance's status exactly like the capture it accompanies.
// On a tripped deadline it returns ErrTmuxTimeout without probing ExistsOrUnknown
// — see tmuxTimeoutContext.
func (t *TmuxSession) TapEnter() error {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	if err := t.runTmuxBounded(ctx, "send-keys", "-t", ExactTarget(t.sanitizedName), "Enter"); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: send-keys Enter after %s", ErrTmuxTimeout, tmuxCommandTimeout)
		}
		if !t.ExistsOrUnknown() {
			return fmt.Errorf("%w: send-keys Enter", ErrSessionGone)
		}
		return fmt.Errorf("error sending enter keystroke: %w", err)
	}
	return nil
}

// TapDAndEnter injects 'D' then Enter (the non-Claude trust/doc-dialog
// dismissal) via a clientless `send-keys` command. "D" is the literal glyph and
// "Enter" the named key — semantically identical to the old ptmx write of
// {0x44, 0x0D}. Bounded by tmuxCommandTimeout for the same reason as TapEnter
// (#2105): it runs on the same unsupervised daemon poll.
func (t *TmuxSession) TapDAndEnter() error {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	if err := t.runTmuxBounded(ctx, "send-keys", "-t", ExactTarget(t.sanitizedName), "D", "Enter"); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: send-keys D Enter after %s", ErrTmuxTimeout, tmuxCommandTimeout)
		}
		if !t.ExistsOrUnknown() {
			return fmt.Errorf("%w: send-keys D Enter", ErrSessionGone)
		}
		return fmt.Errorf("error sending D+enter keystroke: %w", err)
	}
	return nil
}

// HasUpdated checks if the tmux pane content has changed since the last tick. It also returns true if the tmux
// pane has a prompt for aider or claude code, plus the raw captured content so the daemon's usage-limit detector (#1146) can inspect it without a second capture ("" on early return).
func (t *TmuxSession) HasUpdated() (updated bool, hasPrompt bool, content string) {
	updated, hasPrompt, content, _ = t.HasUpdatedWithBaseline()
	return updated, hasPrompt, content
}

// HasUpdatedExpectingTeardown is HasUpdated plus the caller's own
// af-initiated-teardown predicate — the instance's lifecycle state carried
// into the tmux layer. It is consulted at exactly one place: a poll that
// finds the session gone. The generation's teardown mark covers only the
// window after close() lands it; the predicate covers the window before —
// from af recording the teardown (kill tombstone, archiving/killing op,
// cleared started, an owed on_complete) to close() reaching the mark
// (#5138). nil for callers with no instance state to consult.
func (t *TmuxSession) HasUpdatedExpectingTeardown(expectGone func() bool) (updated bool, hasPrompt bool, content string) {
	updated, hasPrompt, content, _ = t.HasUpdatedWithBaselineExpectingTeardown(expectGone)
	return updated, hasPrompt, content
}

// HasUpdatedWithBaseline also reports the first successful capture after a
// reattach. That capture seeds comparison state: it proves neither pane churn
// nor idleness, so daemon observations must preserve the distinction.
func (t *TmuxSession) HasUpdatedWithBaseline() (updated bool, hasPrompt bool, content string, baseline bool) {
	return t.HasUpdatedWithBaselineExpectingTeardown(nil)
}

// HasUpdatedWithBaselineExpectingTeardown is HasUpdatedWithBaseline plus the
// af-initiated-teardown predicate described at HasUpdatedExpectingTeardown.
func (t *TmuxSession) HasUpdatedWithBaselineExpectingTeardown(expectGone func() bool) (updated bool, hasPrompt bool, content string, baseline bool) {
	updated, hasPrompt, content, baseline, _, _ = t.HasUpdatedObserved(expectGone, false)
	return updated, hasPrompt, content, baseline
}

// HasUpdatedObserved is HasUpdatedWithBaselineExpectingTeardown plus a
// capture-success bit: the pane-evidence contract distinguishes "the pane
// answered and was unchanged/empty" from "no pane was captured at all" — a
// wedged server, a dead monitor, and a failed capture-pane all reach the same
// all-false return the narrower wrappers emit, and observation-streak
// bookkeeping must not count any of them as observed silence (#5221 review).
// reflow marks a changed capture whose only proven cause is a daemon-driven
// window resize — the pane reflowed or repainted under a viewer (#7434): it
// is churn, not work, so the daemon must not let it answer an attention
// request. Liveness still reports the frame as updated; only the
// work-evidence classification changes.
//
// With dismissTrust, the trust/permission dialog check (CheckAndHandleTrustPrompt)
// runs on this same capture, under inputMu exactly as it does on its own, and
// the pane is captured a second time only when that check typed a key — the
// observation must see the screen after a dismissal. Before #6976 the poll ran
// the check first with its own capture, so every agent pane was captured twice
// a tick.
func (t *TmuxSession) HasUpdatedObserved(expectGone func() bool, dismissTrust bool) (updated bool, hasPrompt bool, content string, baseline bool, captured bool, reflow bool) {
	// A nil monitor means Restore never ran for this session: a persisted Dead
	// instance is loaded with started=true but LocalBackend.Start returns before
	// Restore (which is the only place monitor is initialized) so the corpse is
	// not re-spawned (#970). The daemon's refreshInstanceStatus still polls every
	// started instance, so HasUpdated must treat "no live monitor" as
	// nothing-to-report rather than panic on a nil deref and kill the refresh
	// goroutine, zombifying the daemon (#999).
	//
	// Once the underlying tmux session has been confirmed gone, stay silent
	// instead of relogging capture-pane failures every daemon tick (#489).
	//
	// monitorMu guards the monitor pointer (swapped by Restore) and its
	// dead/prevOutputHash fields (mutated here) against the data race #1528
	// fixes. The lock is deliberately NOT held across CapturePaneContent: that
	// runs a `tmux capture-pane` which — even bounded by tmuxCommandTimeout since
	// #2105 — can still take that full deadline against a wedged server, and
	// blocking Restore's setMonitor on it would freeze detach/restore for as long
	// as the bound. So snapshot the live monitor under the lock, release it, run the
	// tmux command lock-free, then re-acquire only to update the monitor's
	// fields. Field writes land on the snapshotted monitor: if Restore swaps in
	// a fresh one meanwhile, the stale monitor is discarded and updating it is a
	// harmless no-op.
	t.monitorMu.Lock()
	mon := t.monitor
	alive := mon != nil && !mon.dead
	if mon != nil {
		// Only this poll's own successful capture may prove the session live.
		mon.captureProvedLive = false
	}
	var gen *tmuxGeneration
	var probeDue bool
	target := ExactTarget(t.sanitizedName)
	if alive {
		gen = mon.generation
		if gen != nil && gen.sessionID != "" {
			target = gen.sessionID
			// Rate-limit the identity probe to generationProbeInterval: it is
			// a second fork/exec per bound session per poll, and it measured
			// as much CPU as the capture it precedes (#4473 review). The
			// stamp is taken here, before the probe runs, so a probe that
			// spends its whole deadline cannot shorten the next interval.
			probeDue = time.Since(mon.lastGenerationProbe) >= generationProbeInterval
			if probeDue {
				mon.lastGenerationProbe = time.Now()
			}
		}
	}
	t.monitorMu.Unlock()
	if !alive {
		return false, false, "", false, false, false
	}

	captureStartedAt := time.Now()
	var err error
	// probeUnanswered records WHERE the error came from: an identity probe
	// that ended the poll without an answer, so capture-pane never ran. The
	// mid-teardown demotion below exists only for failures OF the capture —
	// a pane dead under a session tmux has not finished removing is the
	// expected shape of af's own teardown — while an unanswered probe is an
	// infrastructure fault (exec-level failure, wedge) that request cannot
	// explain: it keeps ERROR under an active mark or predicate, and is
	// logged as the probe failure it is, never as a capture failure (Codex
	// on #5327).
	probeUnanswered := false
	// An id-bound monitor owes its liveness question to the GENERATION, not
	// to whatever session currently answers at the id: tmux ids are
	// per-server counters, so a replacement server can reissue the same $N
	// for an unrelated session — and capture-pane would then read that
	// session forever without ever noticing the polled generation died.
	// The identity probe asks the id's owner for the server pid and creation
	// stamp resolved at bind time; a mismatch IS the bound generation's
	// death. An unanswered probe means a wedged server — unknown, so the
	// poll ends on the probe's own error rather than doubling the budget on
	// a capture the server is just as unlikely to answer.
	//
	// It runs on generationProbeInterval rather than on every poll: a second
	// fork/exec per bound session per second measured as much CPU as the
	// capture it precedes (#4473 review). Skipping it costs only detection
	// LATENCY for a reissued id — a capture that fails still resolves the
	// identity on the spot, inside capturePaneContentTarget.
	if probeDue {
		switch same, known, probeErr := t.generationMatches(gen); {
		case known && !same:
			// Route through the canonical constructor: a hand-built
			// ErrSessionGone would report a bare disappearance even when af
			// answered a trust dialog moments before the pane vanished —
			// the context the error exists to carry (Codex on #4473).
			err = t.sessionGoneError("identity probe", fmt.Errorf("tmux session id %s no longer resolves to the bound generation", gen.sessionID))
		case !known:
			// The probe already spent this poll's tmux command budget
			// without an answer; capture-pane against the same server would
			// spend a SECOND one, and the daemon's sequential status loop
			// cannot afford 2×tmuxCommandTimeout per wedged session (Codex
			// on #4473). The probe's own error stands in for the capture's:
			// generationMatches never reports it as ErrSessionGone, so the
			// monitor stays retryable and the dead latch stays unset.
			err = probeErr
			probeUnanswered = true
		}
	}
	proved := false
	if err == nil {
		if dismissTrust {
			t.inputMu.Lock()
		}
		content, proved, err = t.captureObservedPane(target, gen)
		if dismissTrust {
			if err == nil {
				keysBefore := t.dialogKeysSent()
				t.handleTrustPromptLocked(content)
				if t.dialogKeysSent() != keysBefore {
					content, proved, err = t.captureObservedPane(target, gen)
				}
			}
			t.inputMu.Unlock()
		}
	}
	if err != nil {
		// If the tmux session no longer exists, log once and latch the
		// monitor as dead so the daemon's per-second poll doesn't spam
		// the log (#489). Transient capture-pane failures while the
		// session is still alive are rare and still surface every tick.
		// CapturePaneContent has already probed ExistsOrUnknown on the
		// error path, so use the wrapped sentinel rather than re-probing.
		//
		// Expectedness is decided from af's own state, never from timing
		// or the error text (#5138). Two records count. The generation's
		// teardown mark — this object's close() ran — which the
		// snapshotted monitor reads so a poll in flight across a
		// same-object restart still attributes the OLD session's death to
		// the teardown af asked for (Codex on #4473). And the caller's
		// predicate — the instance's own lifecycle state (kill tombstone,
		// archiving/killing op, cleared started, an owed on_complete) —
		// covering the whole window between af recording the teardown and
		// close() landing the mark. Neither present means the session
		// vanished unexpectedly — the ERROR is what the level exists for.
		expected := expectGone != nil && expectGone()
		gone := errors.Is(err, ErrSessionGone)
		t.monitorMu.Lock()
		initiated := expected || (mon.generation != nil && mon.generation.teardownInitiated)
		if gone {
			mon.dead = true
		}
		t.monitorMu.Unlock()
		switch {
		case gone && initiated:
			log.InfoLog.Printf("tmux session %s is gone; status monitor going silent (capture-pane error: %v)", t.sanitizedName, err)
		case gone:
			log.ErrorLog.Printf("tmux session %s is gone; status monitor going silent (capture-pane error: %v)", t.sanitizedName, err)
		case probeUnanswered:
			log.ErrorLog.Printf("tmux session %s: identity probe failed in status monitor: %v", t.sanitizedName, err)
		case errors.Is(err, errLivenessProbeUnanswered):
			// The capture failed and its own gone-probe could not answer,
			// so "the pane died under a session still being removed" is
			// not the evidence on hand — the infrastructure failure is.
			// Only a capture failure with an AFFIRMATIVE liveness answer
			// may demote (Codex on #5327, second finding).
			log.ErrorLog.Printf("tmux session %s: liveness probe unanswered in status monitor: %v", t.sanitizedName, err)
		case errors.Is(err, errCaptureNotAnswered):
			// The probe may have answered alive, but the capture's own
			// failure carried no answer from tmux — it never ran, or a
			// signal destroyed it — so "the pane died under a session
			// still being removed" is not the evidence on hand (Codex on
			// #5327).
			log.ErrorLog.Printf("tmux session %s: capture-pane did not answer in status monitor: %v", t.sanitizedName, err)
		case initiated && !errors.Is(err, ErrTmuxTimeout):
			// The same attribution covers the failure a step earlier in
			// the teardown: a pane can die under a session object tmux
			// has not finished removing, so capture-pane fails while the
			// gone-probe still answers alive-or-unknown (#5317). A tripped
			// deadline is different evidence — af asking for the teardown
			// does not explain a wedged server — and keeps ERROR.
			log.InfoLog.Printf("tmux session %s: error capturing pane content in status monitor during af-initiated teardown: %v", t.sanitizedName, err)
		default:
			log.ErrorLog.Printf("error capturing pane content in status monitor: %v", err)
		}
		return false, false, "", false, false, false
	}
	t.monitorMu.Lock()
	mon.captureProvedLive = proved
	t.monitorMu.Unlock()

	// A capture that BEGAN after the asking close() returned and still
	// succeeded proves the session outlived the request — the mark is stale,
	// so retire it before a later unrelated vanish is misattributed to a
	// teardown that never happened (Codex on #4473). The capture-start gate
	// is the precise half of the check: a poll that straddled the close —
	// captured pre-kill, resumed post-settle — proves nothing about the
	// request's outcome and must leave the mark for the kill that is about
	// to land.
	t.monitorMu.Lock()
	if gen := mon.generation; gen != nil && !gen.teardownSettledAt.IsZero() && captureStartedAt.After(gen.teardownSettledAt) {
		gen.teardownInitiated = false
		gen.teardownSettledAt = time.Time{}
	}
	t.monitorMu.Unlock()

	// Only set hasPrompt for agents with a known confirmation dialog, keyed
	// off the agent actually running in the pane (a non-agent override or a
	// substring-matching path must not get an agent's prompt heuristic).
	//
	// opencode has no case because it showed no confirmation dialog to detect:
	// on 0.0.0-main-202604230742 its default permission config auto-approves, and
	// it ran a destructive `rm README.md` with no prompt at all. Inventing a
	// matcher for a dialog we have never observed would be the gemini "╰"
	// TODO(#714) mistake — an unverified best guess that reads as verified.
	switch DetectAgentFromCommand(t.programCmd()) {
	case ProgramClaude:
		hasPrompt = strings.Contains(content, "No, and tell Claude what to do differently")
	case ProgramAider:
		hasPrompt = strings.Contains(content, "(Y)es/(N)o/(D)on't ask again")
	case ProgramGemini:
		hasPrompt = strings.Contains(content, "Yes, allow once")
	}

	// hash() is pure (no shared state), so compute it lock-free; only the
	// compare-and-store against prevOutputHash needs the lock.
	newHash := mon.hash(content)
	t.monitorMu.Lock()
	baseline = mon.baselinePending
	changed := !baseline && !bytes.Equal(newHash, mon.prevOutputHash)
	if baseline || changed {
		mon.prevOutputHash = newHash
		mon.baselinePending = false
	}
	// A changed frame is reflow — VIEWING's repaint, not the agent's work —
	// when a size-changing resize interposed between this capture and the
	// last (the epoch moved while the frames were taken), or when it lands
	// inside reflowGrace of the stamp (a SIGWINCH repaint tail that arrived a
	// capture after the one that consumed the mismatch). The epoch syncs on
	// EVERY successful capture, changed or not, so a resize whose grid did
	// not change (an empty pane, unwrapped content) cannot leave a stale
	// mismatch behind to mark the next real output (#7434).
	reflow = changed && (mon.capturedResizeEpoch != mon.resizeEpoch ||
		time.Since(mon.lastAppliedResizeAt) < reflowGrace)
	mon.capturedResizeEpoch = mon.resizeEpoch
	t.monitorMu.Unlock()
	return changed, hasPrompt, content, baseline, true, reflow
}

// CapturePaneContent captures the content of the tmux pane. When the capture
// fails and !ExistsOrUnknown reports the session is definitively gone, the
// returned error wraps ErrSessionGone so non-daemon callers can degrade
// gracefully instead of logging at ERROR (#496). Classifying on the lossy bool
// is the SAFE direction here (#1962): a wedged→"exists" keeps the failure a
// generic error, so a merely-slow server is never misread as ErrSessionGone —
// the same asymmetry every send-keys/capture site in this package relies on.
//
// It passes context.Background(), so before #2105 it had no deadline whatsoever.
// This is the daemon's per-second status-poll capture (via HasUpdated), and the
// daemon polls instances SEQUENTIALLY with no watchdog, so a single wedged server
// silently froze the status of every instance behind it — liveness tracking,
// trust-prompt dismissal, and the usage-limit detector (#1146) all stop.
// CapturePaneContentContext now applies tmuxCommandTimeout regardless of the ctx
// it is handed, which is what bounds this path; a tripped deadline surfaces as
// ErrTmuxTimeout, never ErrSessionGone.
func (t *TmuxSession) CapturePaneContent() (string, error) {
	return t.CapturePaneContentContext(context.Background())
}

// CapturePaneContentContext is CapturePaneContent bound to ctx AND to the
// package's own tmuxCommandTimeout, whichever fires first.
//
// The caller's ctx is honored as before: the readiness poll (task.WaitForReady)
// passes a cancellable one so an abandoned create tears down its in-flight
// capture, and cancellation returns ctx.Err() directly, skipping the
// ExistsOrUnknown probe (which would spawn another tmux subprocess) since the
// failure cause is the cancel, not a dead session.
//
// #2105 added the second, independent bound and moved the command onto
// boundedTmuxCommand. Both halves were needed:
//
//   - A caller-supplied ctx is not a bound at all when the caller supplies
//     context.Background(), which is exactly what CapturePaneContent does on the
//     daemon's per-second status poll. Deriving our own timeout from ctx means
//     that path is bounded no matter what the caller passes, while a caller with
//     a SHORTER deadline still wins.
//   - Plain exec.CommandContext sets no WaitDelay and kills only the direct
//     process, so a child holding the inherited stdout pipe keeps Output()
//     blocked on pipe EOF long after tmux is SIGKILLed — the deadline fires and
//     buys nothing. boundedTmuxCommand's process-group kill plus tmuxWaitDelay is
//     what actually makes a deadline bite.
//
// The two failures are reported distinctly and that distinction matters: a caller
// cancel is a normal abandon (ctx.Err()), while a tripped internal deadline means
// the SERVER is wedged and the session's state is UNKNOWN (ErrTmuxTimeout, never
// ErrSessionGone — callers tear sessions down on "gone"). The parent is checked
// first so a cancel racing the deadline is attributed to the caller.
func (t *TmuxSession) CapturePaneContentContext(ctx context.Context) (string, error) {
	return t.capturePaneContentTarget(ctx, ExactTarget(t.sanitizedName), nil, false)
}

// captureIdentityFormat is the line captureObservedPane has tmux print ahead of
// the pane, in the same process as the capture (#6976): the server pid and
// creation stamp (the generation, as generationMatches reads it), pane_dead,
// and the name last, so a name with spaces cannot shift the fields before it.
const captureIdentityPrefix = "af-capture-identity "
const captureIdentityFormat = captureIdentityPrefix + "#{pid} #{session_created} #{pane_dead} #{session_name}"

// captureObservedPane is the status poll's capture. A monitor bound to a
// generation captures by $id and, in the same tmux process, reads who answered
// at that id. proved reports that the capture came from the bound generation,
// at this session's exact name, with a live pane, and that the liveness probe
// already cleared that incarnation as this home's (#8109): everything the idle
// poll's has-session would answer, so the daemon need not fork one (#6976).
// An identity naming another server lifetime is the reissued id
// generationMatches exists for, reported the way it reports it. Anything else
// captures as before and proves nothing.
func (t *TmuxSession) captureObservedPane(target string, gen *tmuxGeneration) (content string, proved bool, err error) {
	if gen == nil || gen.sessionID == "" {
		content, err = t.capturePaneContentTarget(context.Background(), target, gen, false)
		return content, false, err
	}
	out, err := t.capturePaneContentTarget(context.Background(), target, gen, true)
	if err != nil {
		return "", false, err
	}
	head, rest, ok := strings.Cut(out, "\n")
	if !ok || !strings.HasPrefix(head, captureIdentityPrefix) {
		return out, false, nil
	}
	f := strings.SplitN(strings.TrimPrefix(head, captureIdentityPrefix), " ", 4)
	if len(f) != 4 {
		return rest, false, nil
	}
	if f[0] != gen.serverPID || f[1] != gen.created {
		return "", false, t.sessionGoneError("identity probe", fmt.Errorf("tmux session id %s no longer resolves to the bound generation", gen.sessionID))
	}
	incarnation := gen.sessionID + " " + f[0] + " " + f[1]
	return rest, f[2] == "0" && f[3] == t.sanitizedName && t.home.cleared(incarnation), nil
}

// cleared reports that the cached verdict is for exactly incarnation and found
// it this home's. No verdict yet is not cleared.
func (v *homeVerdict) cleared(incarnation string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.incarnation == incarnation && v.err == nil
}

// CaptureProvedLive reports whether the last status-poll capture proved this
// session live, as captureObservedPane defines it.
func (t *TmuxSession) CaptureProvedLive() bool {
	t.monitorMu.Lock()
	defer t.monitorMu.Unlock()
	return t.monitor != nil && !t.monitor.dead && t.monitor.captureProvedLive
}

// capturePaneContentTarget is CapturePaneContentContext addressed to an
// explicit tmux target. The status poll passes the monitor's confirmed
// session id ($N): a poll that straddles a same-object restart must not land
// on the replacement that reused the name and consult the old generation's
// teardown mark against ITS death — the name alone cannot tell them apart
// (#4473 review). The gone-probe is bound to the same generation for the
// same reason: neither the name answering "live" nor the bare id answering
// proves the POLLED generation stands behind it, because tmux reissues ids
// per server lifetime — so a bound generation's probe verifies the server
// pid and creation stamp, not just the id.
func (t *TmuxSession) capturePaneContentTarget(ctx context.Context, target string, gen *tmuxGeneration, withIdentity bool) (string, error) {
	// Add -e flag to preserve escape sequences (ANSI color codes). `=` forces
	// an exact session match: without it tmux would prefix-match a surviving
	// sibling session (e.g. the `__shell` tab) when the agent session has
	// died, capturing the wrong pane and masking the dead agent (#1006).
	bctx, cancel := context.WithTimeout(ctx, tmuxCommandTimeout)
	defer cancel()
	args := []string{"capture-pane", "-p", "-e", "-J", "-t", target}
	if withIdentity {
		// display-message prints even for a target that no longer resolves
		// (server fields only, exit 0); the capture after it then fails, and
		// so does the whole command (tmux 3.5a).
		args = append([]string{"display-message", "-p", "-t", target, captureIdentityFormat, ";"}, args...)
	}
	output, err := t.outputTmuxBounded(bctx, args...)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if bctx.Err() != nil {
			return "", fmt.Errorf("%w: capture-pane after %s", ErrTmuxTimeout, tmuxCommandTimeout)
		}
		alive, known, probeErr := t.captureTargetLiveness(gen)
		switch {
		case !known:
			// The capture failed and the probe that could call the pane
			// expectedly dead never answered — an exec-level fault or a
			// wedge that af's teardown request cannot explain. The bare
			// capture error alone would read as demotable; carry the
			// probe's non-answer so the poll keeps the failure at ERROR
			// (Codex on #5327, second finding).
			return "", fmt.Errorf("error capturing pane content: %v; %w: %w",
				err, errLivenessProbeUnanswered, probeErr)
		case !alive:
			return "", t.sessionGoneError("capture-pane", t.withServerFate(err, gen))
		default:
			// Only tmux's own failure answer may read as "the pane died
			// under a session still being removed": a nonzero EXIT means
			// capture-pane ran and reported. An exec-level fault (fork/
			// exec refused, transport failure) or a process destroyed by
			// a signal carries no answer about the pane — infrastructure
			// the teardown request cannot explain even with an
			// affirmative liveness answer (Codex on #5327).
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || !exitErr.Exited() {
				return "", fmt.Errorf("%w: %w", errCaptureNotAnswered, err)
			}
			return "", fmt.Errorf("error capturing pane content: %v", err)
		}
	}
	return string(output), nil
}

// errLivenessProbeUnanswered marks a capture-pane failure whose gone-probe
// could not answer: unlike a capture failure tmux answered "still alive" for
// — the mid-teardown shape af's own teardown request explains — this is an
// infrastructure failure that must keep ERROR under any teardown attribution
// (#5327 review).
var errLivenessProbeUnanswered = errors.New("liveness probe did not answer")

// errCaptureNotAnswered marks a capture-pane failure that carries no answer
// from tmux itself — the command could not be executed, or the process was
// destroyed by a signal instead of exiting with a status. Either way the
// failure holds no evidence about the pane's fate: the mid-teardown
// demotion exists only for failures tmux itself reported, and an
// affirmative liveness probe does not turn an infrastructure fault into
// expected teardown noise (#5327 review).
var errCaptureNotAnswered = errors.New("capture-pane did not answer")

// captureTargetLiveness is the gone-probe for a possibly id-bound capture:
// a bound generation needs the identity answer for THAT generation, not the
// reused name, or a replacement's liveness — whether it took the name or
// reissued the id on a new server — would mask the polled generation's
// death. Unlike the bool it replaces, it does not launder "unknown" into
// "alive": known reports whether the probe answered, and probeErr carries
// its failure — the affirmative-vs-unanswerable distinction the status
// monitor's teardown demotion needs (#5327 review).
func (t *TmuxSession) captureTargetLiveness(gen *tmuxGeneration) (alive, known bool, probeErr error) {
	if gen == nil || gen.sessionID == "" {
		existsOrUnknown, answered := sessionExistsReportingAnswer(t.cmdExec, t.sanitizedName)
		if !answered {
			// probeSession only reports !known on a tripped deadline.
			return true, false, fmt.Errorf("%w: has-session for %s after %s",
				ErrTmuxTimeout, t.sanitizedName, tmuxCommandTimeout)
		}
		return existsOrUnknown, true, nil
	}
	return t.generationMatches(gen)
}

// confirmedGeneration resolves the concrete tmux session currently standing
// behind the session name — the identity a reused name cannot provide. The
// tuple beyond the id matters: #{session_id} is a per-server counter a
// replacement server reissues, while #{pid} and #{session_created} pin the
// server lifetime and the session within it. nil on any failure or malformed
// answer: callers fall back to the name target, the pre-binding behavior.
// confirmedGeneration resolves the generation answering at the session name.
// answered reports whether the probe got a reply at all: a nil generation
// WITH an answer means the name resolves to nothing provable (absent or an
// empty session context), while a nil generation WITHOUT an answer is a
// wedged server — the distinction close() needs, because every tmux command
// after an unanswered one pays the same full timeout for the same outcome
// (Codex on #4473).
func (t *TmuxSession) confirmedGeneration() (*tmuxGeneration, bool) {
	// A restore pass primes one server-wide listing (#6423) that carries the same
	// "#{session_id} #{pid} #{session_created}" for every session it contains.
	if gen, ok := currentSnapshot().generation(t.sanitizedName); ok {
		return gen, true
	}
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	out, err := t.outputTmuxBounded(ctx, "display-message", "-p",
		"-t", ExactTarget(t.sanitizedName),
		"#{session_id} #{pid} #{session_created}")
	if err != nil {
		return nil, ctx.Err() == nil
	}
	f := strings.Fields(strings.TrimSpace(string(out)))
	if len(f) < 3 || !strings.HasPrefix(f[0], "$") {
		return nil, true
	}
	return &tmuxGeneration{sessionID: f[0], serverPID: f[1], created: f[2]}, true
}

// generationMatches reports whether the session answering at gen's id is
// still gen itself: the id is asked for the server pid and creation stamp
// resolved when the generation was confirmed, and any mismatch means the id
// was reissued — the bound generation is gone even though a session answers.
//
// Three answers, like the name probes, with the error carried so the caller
// can spend its budget instead of a second command: (false, false, err) when
// the probe never got an answer — timeout, exec-level failure, or any error
// that is not tmux's own absence report — because a read that did not happen
// is no evidence of the generation's fate (Codex on #4473). Only two outcomes
// are determinate GONE: tmux PROVING the id resolves to nothing
// (provedGenerationAbsent, which includes a definitively dead server), and a
// successful answer with no session_created. display-message -t resolves a
// missing target to an EMPTY session context rather than erroring — server
// fields still print while session fields come back blank (measured on tmux
// 3.4: a dead $id and an empty live server both answer "975304 " for this
// format) — so a short field list IS tmux's "no session there" for this
// probe, not a parse hiccup.
func (t *TmuxSession) generationMatches(gen *tmuxGeneration) (same bool, known bool, err error) {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	out, runErr := t.outputTmuxBounded(ctx, "display-message", "-p",
		"-t", gen.sessionID,
		"#{pid} #{session_created}")
	if runErr != nil {
		if ctx.Err() != nil {
			return false, false, fmt.Errorf("%w: display-message after %s", ErrTmuxTimeout, tmuxCommandTimeout)
		}
		if t.provedGenerationAbsent(gen, runErr) {
			return false, true, nil
		}
		return false, false, fmt.Errorf("generation probe for %s did not return a usable answer%s: %w",
			gen.sessionID, tmuxDiagnosticSuffix(runErr), runErr)
	}
	f := strings.Fields(strings.TrimSpace(string(out)))
	if len(f) < 2 {
		return false, true, nil
	}
	return f[0] == gen.serverPID && f[1] == gen.created, true, nil
}

// provedGenerationAbsent is tmuxProvedSessionAbsent's contract applied to an
// ID target: a failed identity probe counts as determinate death only when
// tmux itself answered "can't find session: $id" or proved the server gone —
// and, for an exit-1 diagnostic that names neither, when the server's own
// session-id listing corroborates the id is unregistered. A listing that
// still contains the id — or cannot answer — leaves the failure unknown and
// retryable: the bound generation may be alive behind a probe that merely
// could not run (Codex on #4473).
func (t *TmuxSession) provedGenerationAbsent(gen *tmuxGeneration, runErr error) bool {
	return sessionIDProvedAbsent(t.cmdExec, runErr, gen.sessionID)
}

// CaptureVisiblePaneGrid captures the visible pane as a GRID — one output line per
// PHYSICAL pane row (capture-pane WITHOUT -J), escapes preserved (-e). Unlike
// CapturePaneContent, which -J-joins wrapped logical lines (right for prompt
// detection / preview, where the logical text matters), this keeps the row
// structure so output line index i is exactly pane row i. The WS-broker repaint
// relies on that 1:1 mapping to place each row at its true grid position and land
// the restored cursor (a 0-based pane cursor_y) on the correct line REGARDLESS of
// the client emulator's width (#1688): -J-joined lines re-wrap by the client's
// width, so a client wider or narrower than the pane shifts the rows out from under
// the absolute cursor move. Wraps ErrSessionGone when the session has vanished,
// mirroring CapturePaneContent (#496, #1006).
//
// Bounded by tmuxCommandTimeout (#1787): this runs on the WS subscribe path
// BEFORE the 101 upgrade, so an unbounded stall here means the client never
// receives a socket at all. On a tripped deadline it returns ErrTmuxTimeout
// without probing ExistsOrUnknown — see tmuxTimeoutContext.
func (t *TmuxSession) CaptureVisiblePaneGrid() (string, error) {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	output, err := t.outputTmuxBounded(ctx, "capture-pane", "-p", "-e", "-t", ExactTarget(t.sanitizedName))
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("%w: capture-pane grid after %s", ErrTmuxTimeout, tmuxCommandTimeout)
		}
		if !t.ExistsOrUnknown() {
			return "", t.sessionGoneError("capture-pane", err)
		}
		return "", fmt.Errorf("error capturing pane grid: %v", err)
	}
	return string(output), nil
}

// CapturePaneBuffer captures the pane's WHOLE buffer — scrollback plus the
// visible grid — in the same GRID form CaptureVisiblePaneGrid returns
// (capture-pane -p -e without -J): one line per stored row, so a caller can
// slice it by pane rows. The dead-pane repaint uses it to bottom-anchor the
// tail (#5330): the visible grid alone is what a live repaint wants, but a
// held dead pane's content extends into history and its last rows are the
// only ones worth showing.
//
// Bounded by tmuxCommandTimeout (#1787) like its visible-grid sibling, which
// it can replace on the subscribe path; wraps ErrSessionGone the same way.
func (t *TmuxSession) CapturePaneBuffer() (string, error) {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	output, err := t.outputTmuxBounded(ctx, "capture-pane", "-p", "-e", "-S", "-", "-t", ExactTarget(t.sanitizedName))
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("%w: capture-pane buffer after %s", ErrTmuxTimeout, tmuxCommandTimeout)
		}
		if !t.ExistsOrUnknown() {
			return "", t.sessionGoneError("capture-pane buffer", err)
		}
		return "", fmt.Errorf("error capturing pane buffer: %v", err)
	}
	return string(output), nil
}

type paneCursorState struct {
	Row     int
	Col     int
	Visible bool
	// PaneWidth is tmux's own #{pane_width}, asked for in the same
	// display-message as the cursor so the width and the position describe
	// one instant (#7901). Zero means the answer carried no usable width —
	// an older producer's 3-field shape, an unparseable field, or a
	// non-positive value — and consumers must read it as "width unknown",
	// never as a 0-column pane.
	PaneWidth int
}

const paneCursorStateFormat = "#{cursor_y} #{cursor_x} #{?cursor_flag,1,0} #{pane_width}"

// parsePaneCursorState parses one cursor-state answer line. The first three
// fields must all parse or the answer is unreadable; the fourth — the pane
// width #7901 added — is optional: an older producer's 3-field answer still
// parses with PaneWidth 0 ("width unknown"). A fourth field that is not a
// positive decimal integer — garbage, a partial number, zero or negative —
// also leaves the width unknown rather than failing the read or trusting it,
// since the only consumer of the width — the exact-fill remedy check —
// withholds on unknown.
func parsePaneCursorState(line string) (paneCursorState, error) {
	var state paneCursorState
	var visible int
	if _, err := fmt.Sscanf(line, "%d %d %d", &state.Row, &state.Col, &visible); err != nil {
		return paneCursorState{}, fmt.Errorf("want at least 3 fields in %q: %v", line, err)
	}
	state.Visible = visible != 0
	if fields := strings.Fields(line); len(fields) >= 4 {
		if w, err := strconv.Atoi(fields[3]); err == nil && w > 0 {
			state.PaneWidth = w
		}
	}
	return state, nil
}

// readPaneCursorState reports cursor position and whether the pane application
// exposes that cursor. Keeping this focused query separate from the
// terminal-mode snapshot means a diagnostic cannot silently change the shared
// snapshot wire shape (#2225 review).
func (t *TmuxSession) readPaneCursorState() (paneCursorState, error) {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	output, err := t.outputTmuxBounded(ctx, "display-message", "-p", "-t", ExactTarget(t.sanitizedName), paneCursorStateFormat)
	if err != nil {
		if ctx.Err() != nil {
			return paneCursorState{}, fmt.Errorf("%w: display-message after %s", ErrTmuxTimeout, tmuxCommandTimeout)
		}
		return paneCursorState{}, fmt.Errorf("failed to read tmux cursor state: %v", err)
	}
	state, err := parsePaneCursorState(strings.TrimSpace(string(output)))
	if err != nil {
		return paneCursorState{}, fmt.Errorf("failed to parse tmux cursor state %q: %v", string(output), err)
	}
	return state, nil
}

// CursorPosition reports the pane cursor position as 0-based (row, col) via
// display-message (`#{cursor_y} #{cursor_x}`, both 0-based in tmux). The broker's
// repaint uses it to restore the emulator cursor to where the pane program's
// cursor actually is, so a fresh subscriber's redraw does not orphan a stale copy
// of the line at the top (the duplicated-prompt artifact). `=` forces an exact
// session match, mirroring CapturePaneContent (#1006).
//
// Bounded by tmuxCommandTimeout (#1787): like CaptureVisiblePaneGrid it runs on
// the WS subscribe path before the 101 upgrade. The broker already treats a
// cursor-read failure as best-effort (degrading to a screen-only repaint), so a
// wedged server costs the cursor restore rather than the whole subscription.
func (t *TmuxSession) CursorPosition() (row, col int, err error) {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	output, err := t.outputTmuxBounded(ctx, "display-message", "-p", "-t", ExactTarget(t.sanitizedName), "#{cursor_y} #{cursor_x}")
	if err != nil {
		if ctx.Err() != nil {
			return 0, 0, fmt.Errorf("%w: display-message after %s", ErrTmuxTimeout, tmuxCommandTimeout)
		}
		return 0, 0, fmt.Errorf("failed to read tmux cursor position: %v", err)
	}
	if _, err := fmt.Sscanf(strings.TrimSpace(string(output)), "%d %d", &row, &col); err != nil {
		return 0, 0, fmt.Errorf("failed to parse tmux cursor position %q: %v", string(output), err)
	}
	return row, col, nil
}

// CapturePaneContentWithOptions captures the pane content with additional options
// start and end specify the starting and ending line numbers (use "-" for the start/end of history).
// Wraps ErrSessionGone when the session has vanished, mirroring CapturePaneContent.
//
// Bounded by tmuxCommandTimeout (#2099): it was the last capture-pane read in the
// package running on bare exec.Command. On a tripped deadline it returns
// ErrTmuxTimeout without probing ExistsOrUnknown — see tmuxTimeoutContext.
func (t *TmuxSession) CapturePaneContentWithOptions(start, end string) (string, error) {
	return t.capturePaneWithOptions(start, end, joinWrappedRows)
}

// CapturePaneRowsWithOptions is CapturePaneContentWithOptions without -J, for a
// renderer: see CaptureVisibleRowsWithScrollback (#7406).
func (t *TmuxSession) CapturePaneRowsWithOptions(start, end string) (string, error) {
	return t.capturePaneWithOptions(start, end, keepRowsAsDrawn)
}

func (t *TmuxSession) capturePaneWithOptions(start, end string, join bool) (string, error) {
	// Add -e flag to preserve escape sequences (ANSI color codes). `=` forces
	// an exact session match, mirroring CapturePaneContent (#1006).
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	args := append([]string{"capture-pane"}, captureFlags(join)...)
	output, err := t.outputTmuxBounded(ctx, append(args, "-S", start, "-E", end, "-t", ExactTarget(t.sanitizedName))...)
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("%w: capture-pane options after %s", ErrTmuxTimeout, tmuxCommandTimeout)
		}
		if !t.ExistsOrUnknown() {
			return "", t.sessionGoneError("capture-pane", err)
		}
		return "", fmt.Errorf("failed to capture tmux pane content with options: %v", err)
	}
	return string(output), nil
}

// CaptureVisibleWithScrollback captures the visible screen AND the scrollback size
// in ONE tmux invocation, so the two describe the same instant (#3169).
//
// Atomicity is the whole point, and two separate commands could not provide it.
// A pre-read/post-read bracket around the capture still reports an incomplete
// capture as complete: zero at the pre-read, history gained through output or a
// shorter resize before capture-pane, then lost through clear-history or a taller
// resize before the post-read — both endpoints read zero while the returned content
// really did omit lines. Narrowing a check-then-act window is not closing it, and
// this is the one place where a wrong answer means an operator trusts a partial
// capture (#3169 review).
//
// tmux runs both commands in ONE command queue, so no client can interleave a
// clear-history between them. The count is asked for FIRST and is a single line of
// digits, so the split is unambiguous even though pane content is arbitrary — a
// delimiter after arbitrary content would not be.
//
// Verified against real tmux while designing this: a 10-row pane holding 61 lines
// answered "51" followed by the visible screen, and a separate full capture returned
// 61 lines — 51 + 10 = 61, so history_size is exactly the lines above the region
// this returns.
//
// The capture flags match CapturePaneContent exactly (-p -e -J), so the content is
// byte-identical to what the non-atomic path returned.
// ErrScrollbackCaptureUnparseable marks an answer this cannot split — a producer
// that does not implement the combined command shape. It is deliberately NOT the
// same class as ErrSessionGone or ErrTmuxTimeout: those are real failures a caller
// must surface, while this one means "no count available here", which a caller may
// degrade to a plain capture with an unknown count (#3169 review).
var ErrScrollbackCaptureUnparseable = errors.New("tmux answer carries no capture after the history size")

func (t *TmuxSession) CaptureVisibleWithScrollback() (string, int, error) {
	return t.captureVisibleWithScrollback(joinWrappedRows)
}

// CaptureVisibleRowsWithScrollback is CaptureVisibleWithScrollback without -J:
// the visible screen as the rows the pane draws, for a renderer (#7406). -J
// joins every row tmux flagged as soft-wrapped onto the next one, and readline
// flags a row it filled exactly to the pane width before printing the command's
// output on the row below. Joined, "$ echo hi" and "hi" read as one line. The
// count is unchanged: history_size counts rows, so rows are what it describes.
func (t *TmuxSession) CaptureVisibleRowsWithScrollback() (string, int, error) {
	return t.captureVisibleWithScrollback(keepRowsAsDrawn)
}

// joinWrappedRows and keepRowsAsDrawn name capture-pane's -J choice at the call
// sites that make it: detectors match text across a wrap, renderers draw rows.
const (
	joinWrappedRows = true
	keepRowsAsDrawn = false
)

// captureFlags returns capture-pane's flags for a capture that joins wrapped rows
// or keeps them as drawn.
func captureFlags(join bool) []string {
	if join {
		return []string{"-p", "-e", "-J"}
	}
	return []string{"-p", "-e"}
}

func (t *TmuxSession) captureVisibleWithScrollback(join bool) (string, int, error) {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	target := ExactTarget(t.sanitizedName)
	args := append([]string{"display-message", "-p", "-t", target, "#{history_size}", ";", "capture-pane"}, captureFlags(join)...)
	output, err := t.outputTmuxBounded(ctx, append(args, "-t", target)...)
	if err != nil {
		if ctx.Err() != nil {
			return "", 0, fmt.Errorf("%w: capture-pane with scrollback after %s", ErrTmuxTimeout, tmuxCommandTimeout)
		}
		if !t.ExistsOrUnknown() {
			return "", 0, t.sessionGoneError("capture-pane with scrollback", err)
		}
		return "", 0, fmt.Errorf("failed to capture tmux pane with scrollback: %v", err)
	}
	// The first line is the count; everything after it is the capture. A missing
	// newline means tmux answered the count and nothing else, which is not a capture
	// this can split — reported rather than guessed at.
	head, content, found := strings.Cut(string(output), "\n")
	if !found {
		return "", 0, fmt.Errorf("%w: %q", ErrScrollbackCaptureUnparseable, string(output))
	}
	size, convErr := strconv.Atoi(strings.TrimSpace(head))
	if convErr != nil {
		return "", 0, fmt.Errorf("%w: history size %q: %v", ErrScrollbackCaptureUnparseable, head, convErr)
	}
	return content, size, nil
}
