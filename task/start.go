package task

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// MaxTrustPromptAttempts and trustPromptRetryDelay are THE trust-prompt
// dismissal budget: ~20s, enough for a sequence of dialogs (folder trust, then
// MCP trust) plus the readiness re-wait each one costs.
//
// The budget is exported and the loop below is shared because copying the pair
// is how it broke: the daemon's config agent carried its own 5 × 500ms
// constants under a comment claiming they mirrored these, giving a config-agent
// spawn an eighth of a session's budget and failing it with "trust prompt did
// not dismiss" where a session would have succeeded (#2097). A second copy of
// the numbers cannot drift if there is no second copy — every caller goes
// through DismissTrustPrompt.
const MaxTrustPromptAttempts = 20

var trustPromptRetryDelay = time.Second

// ErrAgentReadiness marks failures that happen before the incoming agent has
// reached a usable composer. ErrPromptDelivery marks the narrower failure after
// readiness was established. Callers that have already crossed an irreversible
// runtime-swap boundary need this distinction: the former must become an inert
// startup-unknown record, while the latter can retain a delivery retry against
// the runtime whose readiness was positively established.
var (
	ErrAgentReadiness = errors.New("agent did not become ready")
	ErrPromptDelivery = errors.New("prompt delivery failed after readiness")
)

// SetTrustPromptTimingForTest compresses the trust-prompt dismissal loop's
// timing — both the backoff between attempts and the readiness poll each retry
// drives — so a test outside this package can exercise the full attempt budget
// without sleeping through ~20s of it. Returns a restore func, matching the
// session.SetBackendFactoryForTest seam. Test-only.
func SetTrustPromptTimingForTest(retryDelay time.Duration) func() {
	oldDelay, oldPoll := trustPromptRetryDelay, waitForReadyPollInterval
	poll := retryDelay
	if poll <= 0 {
		// time.NewTicker panics on a non-positive duration, so the poll floor is
		// the smallest tick rather than the caller's zero.
		poll = time.Nanosecond
	}
	trustPromptRetryDelay, waitForReadyPollInterval = retryDelay, poll
	return func() {
		trustPromptRetryDelay, waitForReadyPollInterval = oldDelay, oldPoll
	}
}

// SetWaitForReadyTimingForTest compresses the readiness wait's timing — its
// overall timeout and, when non-zero, its poll interval — so a test outside this
// package can exercise a readiness burn without sleeping through the full 60s
// budget. Returns a restore func, matching SetTrustPromptTimingForTest. A
// regression that re-admitted a row into a readiness burn would then burn this
// short budget rather than a minute, keeping the assertion that proves the burn
// never started fast. Test-only.
func SetWaitForReadyTimingForTest(timeout, poll time.Duration) func() {
	oldTimeout, oldPoll := waitForReadyTimeout, waitForReadyPollInterval
	waitForReadyTimeout = timeout
	if poll > 0 {
		waitForReadyPollInterval = poll
	}
	return func() {
		waitForReadyTimeout, waitForReadyPollInterval = oldTimeout, oldPoll
	}
}

// TrustPromptTarget is a ReadinessTarget that can also dismiss its own first-run
// trust dialog — the narrow contract DismissTrustPrompt drives, implemented both
// by a full session.Instance and by the daemon's bare tmux config agent.
type TrustPromptTarget interface {
	ReadinessTarget
	// CheckAndHandleTrustPrompt dismisses a visible trust dialog and reports
	// whether one was in the way — i.e. whether another check is owed before the
	// pane may be typed into. False is the loop's permission to let the caller
	// deliver the user's prompt, so it must mean an OBSERVED dialog-free pane: a
	// dialog whose dismissal keystroke failed and a pane that could not be read
	// both report true (#3302).
	CheckAndHandleTrustPrompt() bool
}

// DismissTrustPrompt clears an agent's first-run trust dialogs, bounded by the
// canonical budget above.
//
// Dialogs arrive one at a time (folder trust, then MCP trust), so each dismissal
// is followed by a fresh readiness wait before the next check; the loop ends
// when the pane shows no dialog. A nil ctx is treated as context.Background().
func DismissTrustPrompt(ctx context.Context, target TrustPromptTarget) error {
	return dismissTrustPrompt(ctx, target, true)
}

// dismissTrustPrompt is DismissTrustPrompt for a launch that may have nothing
// to deliver. With delivering false, a hold on a screen only the user answers
// (TrustPromptHoldKindReporter, tmux.DialogHoldAwaitsUser) ends the loop
// without error: no prompt will be typed, so the screen stays for the user,
// and spending the budget on it would only fail a create whose pane was fine
// to hand over — codex's hooks review on a repository with project hooks
// (#8341). With delivering true it holds and spends the budget as before.
func dismissTrustPrompt(ctx context.Context, target TrustPromptTarget, delivering bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for attempts := 0; target.CheckAndHandleTrustPrompt(); attempts++ {
		if !delivering {
			if reporter, ok := target.(TrustPromptHoldKindReporter); ok && tmux.DialogHoldAwaitsUser(reporter.TrustPromptHoldKind()) {
				return nil
			}
		}
		if attempts+1 >= MaxTrustPromptAttempts {
			return trustPromptBudgetError(target)
		}
		// Honor cancellation while backing off between trust-prompt retries so an
		// abandoned create doesn't sit here sleeping and re-waiting.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(trustPromptRetryDelay):
		}
		if err := WaitForReadyOn(ctx, target); err != nil {
			return err
		}
	}
	return nil
}

// TrustPromptHoldReporter is a TrustPromptTarget that can say what its trust
// gate is holding: a dialog it will not answer, on a pane unchanged past the
// gate's settle time (#7635), or a hold that raises no notice and so never
// settles, such as an open Claude Code menu (#8808), named from the gate's
// last check. The empty string means the gate holds nothing it can name.
type TrustPromptHoldReporter interface {
	// TrustPromptHold names the held dialog and the pane size, for example "a
	// folder-trust dialog it can't read (pane 60×12)".
	TrustPromptHold() string
}

// TrustPromptHoldKindReporter is a TrustPromptTarget that can say what kind of
// screen its gate held on its last check, settled or not, "" for none.
type TrustPromptHoldKindReporter interface {
	TrustPromptHoldKind() tmux.DialogHoldKind
}

// TrustPromptRepoReporter is a TrustPromptTarget that can name the repository
// its session works in, for a spent budget's advice to name (#8801).
type TrustPromptRepoReporter interface {
	TrustPromptRepoPath() string
}

// trustPromptBudgetError is the error for a spent dismissal budget. When the
// target's gate reports a settled hold, the error names it. The caller tears
// the pane down on this error, so the advice is to retry in a wider pane, or
// for a screen no width clears, the way to start without it — never to answer
// the dialog, which is gone by the time this is read.
func trustPromptBudgetError(target TrustPromptTarget) error {
	if reporter, ok := target.(TrustPromptHoldReporter); ok {
		if held := reporter.TrustPromptHold(); held != "" {
			var kind tmux.DialogHoldKind
			if kinds, ok := target.(TrustPromptHoldKindReporter); ok {
				kind = kinds.TrustPromptHoldKind()
			}
			var repo string
			if repos, ok := target.(TrustPromptRepoReporter); ok {
				repo = repos.TrustPromptRepoPath()
			}
			return fmt.Errorf("trust prompt did not dismiss after %d attempts: af was waiting on %s — %s",
				MaxTrustPromptAttempts, held, tmux.DialogHoldCreateRemedy(kind, repo))
		}
	}
	return fmt.Errorf("trust prompt did not dismiss after %d attempts", MaxTrustPromptAttempts)
}

// instanceTrustTarget adapts a full session.Instance to TrustPromptTarget,
// reusing the readiness adapter so the trust loop polls the same way
// WaitForReady does.
type instanceTrustTarget struct{ instanceReadinessTarget }

func (t instanceTrustTarget) CheckAndHandleTrustPrompt() bool {
	return t.inst.CheckAndHandleTrustPrompt()
}

func (t instanceTrustTarget) TrustPromptHold() string {
	if hold := t.inst.DialogHold(); hold != nil {
		return hold.Subject()
	}
	// A hold that raises no notice (#8808), named from the gate's last check
	// as the config agent's is.
	if kind := t.inst.HeldDialogKind(); kind != "" {
		return tmux.DialogHoldSubject(kind, 0, 0)
	}
	return ""
}

func (t instanceTrustTarget) TrustPromptHoldKind() tmux.DialogHoldKind {
	return t.inst.HeldDialogKind()
}

func (t instanceTrustTarget) TrustPromptRepoPath() string {
	return t.inst.GetRepoPath()
}

// StartAndSendPromptWithConversationCapture is the canonical way to start an
// instance, wait for readiness, handle trust prompts, and optionally send a
// prompt. It is the daemon create path, and separates provisioning from launch
// so a local backend can snapshot the exact command-specific provider store
// after the final cwd exists in the model but before the agent process can
// create a transcript there. Everything after launch — the readiness wait, the
// trust-dialog loop, and prompt delivery — is WaitForReadyAndSendPrompt's
// contract, documented there.
//
// It does NOT mark the instance live; callers must settle liveness themselves
// when appropriate, and the two live callers settle at different moments. The
// daemon create path settles synchronously on return, in finishCreateStart
// (daemon/limit.go), which also translates a usage-limit wall at startup into a
// parked row rather than a live one. The TUI never calls this directly — the
// daemon has been the sole session writer since #960 — so its create settles
// asynchronously instead, in the instanceStartedMsg handler (app/home_update.go),
// once the started row is in the store. Both go through session.ConfirmLive(),
// the #1195 Phase 2d chokepoint. A caller that assumes this function already
// settled liveness leaves the session stuck in its creating state.
//
// ctx bounds the readiness wait it delegates; a nil ctx is treated as
// context.Background().
func StartAndSendPromptWithConversationCapture(
	ctx context.Context,
	instance *session.Instance,
	prompt string,
) (session.ConversationCaptureSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	plan, err := instance.PrepareCreateLaunch()
	if err != nil {
		return session.ConversationCaptureSnapshot{}, err
	}
	capture := plan.ConversationCapture()
	if err := instance.LaunchPreparedCreate(plan); err != nil {
		return capture, err
	}
	return capture, WaitForReadyAndSendPrompt(ctx, instance, prompt)
}

// WaitForReadyAndSendPrompt is the post-launch half of
// StartAndSendPromptWithConversationCapture. A handoff has already launched its
// incoming pane, but it owes the same readiness and trust-dialog contract as a
// fresh create before any mission text is typed. Keeping that contract here
// prevents the two launch paths from drifting.
//
// It always waits for the program to become ready. If prompt is non-empty, it
// sends the prompt after readiness (and after the trust dialog is cleared),
// never before — a prompt typed into a pane that is not yet at its composer is
// lost or mangled.
//
// ctx bounds the readiness wait: an abandoned or cancelled create tears down the
// pane-poll instead of spinning to the timeout (see WaitForReady). A nil ctx is
// treated as context.Background().
func WaitForReadyAndSendPrompt(ctx context.Context, instance *session.Instance, prompt string) error {
	// The launch path always waits against a pane it just spawned: a
	// lookalike limit banner there is the fresh runtime's own wall, never
	// the residue of a wall a prior runtime recorded (#6972).
	_, err := WaitForReadyAndSendPromptWithStatus(ctx, instance, prompt, true)
	return err
}

// WaitForReadyAndSendPromptWithStatus is the status-bearing form of
// WaitForReadyAndSendPrompt. Callers with a durable delivery obligation must
// inspect the returned verdict: a nil error says the submission call completed,
// while only PromptDelivered proves the prompt landed.
func WaitForReadyAndSendPromptWithStatus(
	ctx context.Context,
	instance *session.Instance,
	prompt string,
	freshRuntime bool,
) (session.PromptDeliveryStatus, error) {
	return WaitForReadyAndSubmitPrompt(ctx, instance, prompt, nil, freshRuntime)
}

// WaitForReadyAndSubmitPrompt is WaitForReadyAndSendPromptWithStatus with a
// pre-submission boundary, for callers that owe a durable record of the attempt
// (#4429). beforeSubmit runs once readiness and the trust dialog have proved
// the runtime, and before the composer is touched. That is the one point where
// a could-not-confirm attempt marker is both needed (a crash after it may have
// submitted) and true about the runtime; a crash inside the readiness wait
// then reloads the verdict that admitted the attempt.
//
// If beforeSubmit fails, nothing is sent: the result is PromptNotDelivered with
// beforeSubmit's own error, wrapped by neither ErrAgentReadiness nor
// ErrPromptDelivery. A nil beforeSubmit, or an empty prompt, skips it.
//
// freshRuntime is the caller's knowledge that the wait is running against a
// pane it just launched: a just-launched pane can never prove limit residue,
// so a lookalike banner there stays a wall rather than being sent past
// (#6972).
func WaitForReadyAndSubmitPrompt(
	ctx context.Context,
	instance *session.Instance,
	prompt string,
	beforeSubmit func() error,
	freshRuntime bool,
) (session.PromptDeliveryStatus, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	boundary := func() error {
		if prompt == "" || beforeSubmit == nil {
			return nil
		}
		return beforeSubmit()
	}

	// Readiness polling, trust-prompt dismissal and prompt delivery below all
	// drive the agent's PTY locally; a backend without interactive input (remote
	// hook) handles readiness and prompts on its own host, so skip them.
	if !instance.Capabilities().InteractiveInput {
		if err := boundary(); err != nil {
			return session.PromptNotDelivered, err
		}
		return session.PromptDelivered, nil
	}

	if err := waitForReadyOn(ctx, instanceReadinessTarget{inst: instance}, wallReadinessClock, freshRuntime); err != nil {
		return session.PromptCouldNotConfirm, fmt.Errorf("%w: %w", ErrAgentReadiness, err)
	}

	if err := dismissTrustPrompt(ctx, instanceTrustTarget{instanceReadinessTarget{inst: instance}}, prompt != ""); err != nil {
		return session.PromptCouldNotConfirm, fmt.Errorf("%w: %w", ErrAgentReadiness, err)
	}

	if err := boundary(); err != nil {
		return session.PromptNotDelivered, err
	}

	if prompt != "" {
		// The pane the prompt goes into, for the error of a create whose
		// agent exits on it before af can look again (#8801). A failed
		// capture leaves it empty, and the send goes ahead as before.
		before, _ := instanceReadinessTarget{inst: instance}.PreviewContent(ctx)
		var attemptedAt time.Time
		status, err := instance.SendPromptWithEvidence(prompt, func() time.Time {
			attemptedAt = time.Now()
			return attemptedAt
		})
		if err != nil {
			return status, fmt.Errorf("%w: %w", ErrPromptDelivery, err)
		}
		// The agent's own mid-turn chrome serves two verdicts here (#4429,
		// #5219): for an unproven send it is the one positive delivery proof
		// left, and for delivered on a TASK RUN it is the run's turn boundary
		// when the scoped indicator can appear before the daemon's first poll
		// — a daemon watcher's first sight of it already present can never be
		// attributed, so the turn would wait for the quiet fallback. An
		// ordinary prompted create has no run boundary to record, so a
		// delivered send there skips the watch rather than burn its budget
		// (#5221 review). Readiness proved the composer idle before the send,
		// so chrome in this window is this submission's work starting. A miss
		// claims nothing; signatureless agents have no chrome to find, so
		// they skip the watch as well.
		//
		// Unproven covers could-not-confirm as well as sent-unverified (#8318).
		// A remote runtime reports its in-sandbox observation over the wire, and
		// a send whose pane observation was unavailable there still starts the
		// agent's turn: the turn chrome is the same proof whichever of the two
		// the observation fell short with, exactly as the task re-verification
		// already treats them (#6819). The promotion is also written onto the
		// session's own record, bound to this send's attempt instant, because
		// that record — not this return value — is what `af sessions create`
		// warns from and `whoami` reports.
		unproven := status == session.PromptSentUnverified || status == session.PromptCouldNotConfirm
		if turnSignaturedAgent(instance.ResolvedAgent()) &&
			(unproven || (status == session.PromptDelivered && instance.RunGateActive())) {
			turn := watchSubmittedTurn(ctx, instanceReadinessTarget{inst: instance})
			if turn.visible {
				instance.RecordTaskRunTurn(time.Now())
				if unproven {
					instance.PromoteRecordedPromptDelivered(attemptedAt)
					return session.PromptDelivered, nil
				}
			}
			// The agent exited as its prompt was sent: no turn to wait for,
			// and nothing to warn about a create that has no agent. It is a
			// failed start, with the agent's last lines — on 2.1.353 the
			// prompt's Enter answered a folder-trust dialog af did not know
			// with its preselected "No, exit" (#8801).
			if unproven && turn.gone {
				return status, fmt.Errorf("%w: %w", ErrAgentReadiness, agentExitedAfterPromptError(turn.last, before))
			}
		}
		return status, nil
	}

	return session.PromptDelivered, nil
}
