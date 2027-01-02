package daemon

import (
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/agentaccount"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// Tests pause a request before it acquires the target lock to exercise agent drift.
var testHookHandoffAccountBeforeTargetLock = func() {}

func (m *Manager) handoffAccount(req HandoffSessionRequest, instance *session.Instance, repoID string) (HandoffSessionResponse, error) {
	key := daemonInstanceKey(repoID, instance.Title)
	testHookHandoffAccountBeforeTargetLock()
	unlock := m.lockTarget(repoID, instance.Title)
	defer unlock()
	op := m.opLockFor(key)
	if !op.TryLock() {
		return HandoffSessionResponse{}, fmt.Errorf("session %q is busy with another operation", instance.Title)
	}
	defer op.Unlock()
	// Re-read the slot while both lifecycle locks are held. A kill or archive
	// may have claimed the key while this request waited for the target lock,
	// and the caller's pointer may have been replaced or removed in the meantime.
	m.mu.Lock()
	current := m.instances[key]
	_, killing := m.killsInFlight[key]
	m.mu.Unlock()
	if killing {
		return HandoffSessionResponse{}, fmt.Errorf("session %q is being killed/archived", instance.Title)
	}
	if current != instance {
		return HandoffSessionResponse{}, fmt.Errorf("session %q was replaced or removed", instance.Title)
	}
	instance = current
	// A sandbox session on a listed host rotates its account in place through its
	// agent-server (#5571 W7.6); nothing below applies to it.
	if instance.OffBoxAccountHandoffApplies() {
		return m.handoffAccountOffBox(req, instance, repoID, key)
	}
	// A local account handoff can rebuild a vanished persisted worktree through
	// the shared respawn path, whose caller now takes repository admission only
	// around that rebuild — holding it across the whole request sat it LEFT of
	// the start lock the body's own persists take, the inversion #6198 forbids
	// (#6880). The bounded probe here keeps a different property of the old
	// placement: for a swap that has not committed yet, contention at entry
	// still produces an untouched, retryable refusal rather than a
	// committed-but-incomplete replacement. It releases at once; the
	// authoritative acquisition happens inside the shared body, right before
	// the respawn.
	worktreeAdmission, err := m.lockLocalWorktreeAdmissionWithin(repoID, instance.Title, "hand off", instance)
	if err != nil {
		return HandoffSessionResponse{}, err
	}
	unlockWorktreeAdmission(worktreeAdmission)
	// An account-only request follows the agent selected by the preceding
	// operation, including a handoff that finished while we waited for the lock.
	target := strings.TrimSpace(req.To)
	if target == "" {
		target = instance.CurrentAgentName()
	}
	if !tmux.IsSupportedProgram(target) {
		return HandoffSessionResponse{}, fmt.Errorf("unknown agent %q", target)
	}
	// Refused up front for a sandbox session, before anything stops: moving an
	// account across a sandbox boundary is W7.4/W7.6, and the in-place agent
	// handoff must not be reachable with an account in play.
	if err := instance.RefuseOffBoxAccountHandoff(); err != nil {
		return HandoffSessionResponse{}, err
	}
	if !instance.Capabilities().Handoff {
		return HandoffSessionResponse{}, session.ErrHandoffUnsupported
	}
	outgoing := instance.CurrentAgentName()
	from, _ := instance.AccountSelection()
	var swap *autoAccountSwap
	// The committed-transaction retry recognizes a request that names the
	// identity a committed swap already recorded — the retry the pending-swap
	// refusal advertises (#4393), not a no-op. It compares the request's
	// target to BOTH spellings of the committed target, plus the ledger's:
	// the agent the pane now runs (outgoing) covers the --account-only retry
	// whose target defaulted to it, and i.Program covers a redirected swap
	// whose recorded enum differs — a retry of `--to aider --account work`
	// still says aider while the pane runs codex (#4430 review round 3). The
	// raw-enum spelling is a retry ONLY while its transaction is still
	// pending: once an override edit resolves that enum to another agent, the
	// same request is a new cross-agent handoff, and the enum match must not
	// swallow it into a committed-replay (#4430 review round 4). A retry may
	// also spell the committed target by the enum the transaction was
	// requested under — a same-agent alias records To=aider while Program
	// stays claude and the pane runs codex — so the committed ledger target
	// is the third spelling (#4430 review round 6). Finish the recorded
	// transaction, whose stored mission and durable (from, to) pair a fresh
	// admission would overwrite.
	if from == strings.TrimSpace(req.Account) &&
		(target == outgoing || target == instance.AgentProgram() || target == instance.PendingAccountSwapTarget()) {
		if swap = committedAccountSwap(instance); swap != nil {
			if strings.TrimSpace(req.Brief) != "" {
				// The committed transaction already owns the mission it delivers; a
				// replacement brief cannot amend it, and silently dropping one the
				// operator typed is worse than refusing.
				return HandoffSessionResponse{}, fmt.Errorf("session %q has a committed account swap to %s whose recorded mission is what the retry delivers; retry without --brief", instance.Title, accountSwapIdentity(target, swap.to))
			}
		}
	}
	// No committed transaction matched: a no-op when the account is unchanged
	// and the request named no target (an account-only re-request of the
	// account already in use), OR when the request's RESOLVED target is the
	// running identity — REGARDLESS of how that target is spelled. A fresh
	// alias whose program_overrides resolution is the running agent (e.g.
	// `--to claude` when claude launches codex on a codex pane, with the same
	// account) is the same no-op the raw-spelled `--to codex` refuses: the
	// resolved command would relaunch the identical pane under the identical
	// account, and stopping a healthy agent to do that loses in-flight state
	// and records a handoff that never happened. The sibling off-box path
	// classifies by resolution regardless of spelling for the same reason.
	// An enum that still matches a raw spelling but resolves elsewhere after
	// an override edit is a real cross-agent request and falls through to
	// admission. A target whose resolution is unknown — the project's config
	// could not be read (#7077) — is refused with that error rather than
	// classified either way.
	if from == strings.TrimSpace(req.Account) && swap == nil {
		sameTarget := strings.TrimSpace(req.To) == ""
		if !sameTarget {
			effective, err := session.HandoffEffectiveAgentForPath(instance.Path, target)
			if err != nil {
				return HandoffSessionResponse{}, fmt.Errorf("cannot hand %q off to %s: %w", instance.Title, target, err)
			}
			sameTarget = session.HandoffTargetIsCurrent(outgoing, target, effective, instance.AgentProgram())
		}
		if sameTarget {
			return HandoffSessionResponse{}, fmt.Errorf("session %q already uses %s account %q", instance.Title, target, from)
		}
	}
	if swap == nil {
		reason := session.HandoffReasonManual
		if instance.LimitReached() {
			reason = session.HandoffReasonUsageLimit
		}
		// The transaction carries the enum and its resolved namespace
		// separately: agent stays the requested target because the program
		// side still resolves ITS override — `program_overrides.aider =
		// "/custom/codex --flag"` launches the custom command, which
		// program_overrides.codex does not name (#4430 review round 2) — while
		// accountAgent is the agent the command actually launches, the only
		// namespace its registry can answer Selected in. The committed and
		// scheduler paths derive the same namespace from the command
		// (accountSwapAgent, AgentForCommand). It is resolved inside
		// evaluateManualAccountSwap rather than here: the authoritative pass
		// runs under the project-config lock, so the namespace it consults is
		// recomputed from the same configuration the locked admission freezes
		// (#4430 review round 3).
		swap = &autoAccountSwap{
			manual: true, promptOverride: req.Brief, from: from, to: strings.TrimSpace(req.Account),
			fromAgent: outgoing, agent: target, reason: reason,
			accountOnly: strings.TrimSpace(req.To) == "",
			instance:    instance,
		}
	}
	outcome, conversation, err := m.resumeFromLimitLockedOutcome(repoID, key, instance, instance.Title, swap, true, false)
	response := HandoffSessionResponse{OK: true, From: swap.fromAgent, To: target, FromAccount: swap.from, ToAccount: swap.to, HeadSHA: swap.headSHA, Conversation: conversation}
	if !conversation.Carried && conversation.CarryFailure == "" && swap.crossAgent {
		// A cross-agent account handoff records no carry — there was never one
		// to attempt — but the caller still gets the stated reason (#6768).
		response.Conversation.CarryFailure = crossAgentConversationReason
	}
	if err != nil {
		if outcome == resumePerformed || isMutationCommitted(err) {
			return response, err
		}
		return HandoffSessionResponse{}, err
	}
	if outcome == resumeNotPerformed {
		return HandoffSessionResponse{}, fmt.Errorf("session %q is no longer available to hand off", instance.Title)
	}
	return response, nil
}

// Manual admission uses the same registered and limit evidence sources as the
// scheduler, under its account-limit fence, without requiring rotation policy.
func (m *Manager) admitManualAccountSwap(instance *session.Instance, swap *autoAccountSwap) (*autoAccountSwap, error) {
	return m.evaluateManualAccountSwap(instance, swap, true)
}

// checkManualAccountSwap preserves domain refusals that do not depend on the
// project-config lock, without recording a launch plan or authorizing mutation.
// A successful result is only advisory: admission repeats the whole proof under
// the personal-policy lock immediately before the identity checkpoint.
func (m *Manager) checkManualAccountSwap(instance *session.Instance, swap *autoAccountSwap) error {
	_, err := m.evaluateManualAccountSwap(instance, swap, false)
	return err
}

func (m *Manager) evaluateManualAccountSwap(instance *session.Instance, swap *autoAccountSwap, recordLaunch bool) (*autoAccountSwap, error) {
	home, err := config.GetConfigDir()
	if err != nil {
		return nil, err
	}
	// Re-resolve the account namespace on every pass: this function runs once
	// unlocked (an advisory precheck) and once under the project-config lock
	// (locked admission), and program_overrides may change between them — a
	// namespace resolved at request time would have Selected, limit-ledger
	// checks, and messages consulting a registry the frozen launch command no
	// longer belongs to (#4430 review round 3). The credential-boundary parser
	// answers "" for a command it cannot prove, which no registry can serve —
	// refuse it directly rather than fall back to the requested enum and
	// report the wrong agent.
	//
	// The program selection is decided HERE, once, and handed to both the
	// launch preflight and the identity commit — the swap's target for a
	// cross-agent handoff, the recorded program for a same-agent or
	// account-only one — so the namespace consulted here is the one the frozen
	// launch plan proves, even when overrides point at each other (aider→codex
	// beside codex→aider). ManualAccountSwapProgram documents the rule.
	program, crossAgent, err := instance.ManualAccountSwapProgram(swap.agent, swap.accountOnly)
	if err != nil {
		return nil, fmt.Errorf("cannot hand %q off to %s with account %q: %w", instance.Title, swap.agent, swap.to, err)
	}
	swap.crossAgent = crossAgent
	// Re-apply the no-op refusal to the FROZEN resolution, not only the
	// request-time one in handoffAccount: program_overrides may change between
	// that unlocked resolution and this fenced admission, flipping a
	// same-account request whose alias resolved cross-agent at request time
	// into one whose frozen launch command now resolves to the running
	// identity. The request-time guard permitted it (it looked cross-agent),
	// but stopping the healthy pane to relaunch the identical command under
	// the identical account is the destructive no-op this PR refuses — so the
	// no-op decision must follow the resolution admission actually freezes
	// (#8164 review). accountOnly swaps named no target, so the request-time
	// guard's empty-To branch already caught them; this catches the alias the
	// request-time guard could not. A real cross-agent swap (crossAgent=true)
	// and a same-account rotation whose resolved program differs from the
	// running identity both fall through to admission. Runs on every pass —
	// the unlocked advisory precheck and the authoritative admission — so the
	// probe is skipped for an already-determinable no-op and the fenced pass
	// catches the race.
	if !crossAgent && swap.to == swap.from {
		return nil, fmt.Errorf("session %q already uses %s account %q", instance.Title, swap.agent, swap.from)
	}
	if crossAgent {
		if swap.accountAgent, err = session.HandoffEffectiveAgentForPath(instance.Path, program); err != nil {
			return nil, fmt.Errorf("cannot hand %q off to %s with account %q: %w", instance.Title, swap.agent, swap.to, err)
		}
	} else {
		// Same-agent and account-only swaps keep the RUNNING identity, so the
		// namespace is the established runtime command's agent — a fresh enum
		// resolution would answer what program_overrides says today, which a
		// post-launch edit can set apart from the pane (#4430 review round 6).
		// The credential-boundary parser answers "" for an unproven command;
		// the refusal below is the honest outcome there, not an enum fallback.
		swap.accountAgent = sessionenv.AgentForCommand(instance.RuntimeProgram())
		if swap.accountAgent == "" {
			swap.accountAgent = sessionenv.AgentForCommand(instance.ResolvedPaneProgram())
		}
		if swap.accountAgent == "" {
			if swap.accountAgent, err = session.HandoffEffectiveAgentForPath(instance.Path, program); err != nil {
				return nil, fmt.Errorf("cannot hand %q off to %s with account %q: %w", instance.Title, swap.agent, swap.to, err)
			}
		}
	}
	if swap.accountAgent == "" {
		return nil, fmt.Errorf("cannot hand %q off to %s with account %q: the program it resolves to cannot carry an account scope",
			instance.Title, swap.agent, swap.to)
	}
	if _, err := agentaccount.Selected(home, swap.accountNamespace(), swap.to); err != nil {
		return nil, err
	}
	limited, err := m.limitedAccountsForUserHandoff(swap.accountNamespace(), loadAccountLimitEvidenceForSwap)
	if err != nil {
		return nil, err
	}
	for _, name := range limited {
		if name == swap.to {
			return nil, fmt.Errorf("%s account %q is currently at its usage limit; choose another account or wait for its limit to reset", swap.accountNamespace(), swap.to)
		}
	}
	if instanceHasVSCodeTab(instance) {
		return nil, fmt.Errorf("cannot switch accounts for %q while it has a VS Code tab: %s; close the VS Code tab and retry the handoff", instance.Title, vscodeAccountSwapRefusalReason)
	}
	validate := instance.CheckManualAccountSwap
	if recordLaunch {
		validate = instance.ValidateManualAccountSwap
	}
	if err := validate(swap.to, swap.agent, crossAgent); err != nil {
		return nil, err
	}
	admitted := *swap
	admitted.previousAccount, admitted.previousAuto = instance.AccountSelection()
	admitted.previousAccountAgent = instance.AccountAgent()
	return &admitted, nil
}

// A manual swap can checkpoint a healthy row before its new process starts.
// Its pending transaction, rather than invented quota evidence, makes that row
// recoverable even with automatic rotation disabled.
//
// A row recorded gone under a COMMITTED swap of either kind is admitted too
// (#8498). The Lost loop refuses every pending-swap row by design
// (RuntimeActionRecoverLost), and before this arm nothing else ran it: a
// replacement that died again under the committed retry re-recorded Lost, and
// the row sat there with its mission undelivered until an operator happened to
// restore it. The committed retry re-proves the runtime and relaunches under
// the committed account exactly as the restore door does, and its failures
// draw down a durable budget that ends the swap (failCommittedAccountSwap), so
// the transaction always reaches an outcome. Only a committed record is
// admitted: an uncommitted one cannot say which account a recovery runs under,
// and the scheduler must never mint a fresh swap opportunity for a dead row.
func accountSwapResumeEligible(instance *session.Instance) bool {
	if instance.StartupStateUnknown() {
		return false
	}
	if instance.LimitReached() {
		return true
	}
	live := instance.GetLiveness()
	if live == session.LiveLost || live == session.LiveDead {
		return committedAccountSwap(instance) != nil
	}
	manual, _ := instance.PendingManualAccountSwap()
	return manual && (live == session.LiveRunning || live == session.LiveReady)
}

// accountSwapScheduledResumeEligible applies the delivery contract to automatic
// recovery. An explicit retry remains the operator's override after inspecting
// the pane, but the scheduler may retry only when delivery was not attempted or
// was positively observed absent; could-not-confirm may already have submitted.
// The verdict check covers the automatic swap's own durable notice verdict too
// (#6767): the same ambiguity that holds a manual mission off the scheduler
// holds an automatic notice off it.
//
// A still-owed handoff mission is deliberately NOT a condition here (#7871):
// it withholds only the account-swap opportunity — resumeLimitedSession drops
// the hint before any swap work — while the same-account limit resume runs
// exactly as it did before the mission existed. Holding the whole row off the
// scheduler would starve that resume behind a mission only the operator or
// handoff recovery can move.
func accountSwapScheduledResumeEligible(instance *session.Instance) bool {
	return accountSwapResumeEligible(instance) &&
		!instance.PendingAccountSwapDeliveryUnconfirmed()
}
