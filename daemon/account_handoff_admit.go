package daemon

import (
	"errors"
	"fmt"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// admitHandoffSwap is the admission gate for a move the account-handoff engine
// decided (#6776). It runs where admitAccountSwap runs — under the
// limit-resume fence, immediately before teardown — and rebuilds every fact
// rather than trusting the engine's tick-old view:
//
//   - one move at a time: refused while any session, this one included, holds
//     a pending account swap or another session is mid-respawn;
//   - candidates are the engine's order filtered to what this session's
//     project resolves in limit_account_candidates and to what the registry
//     and the limit evidence still allow: admission can drop a candidate but
//     never add one, and never reorders the engine's choice;
//   - a pin is consumed only when the project resolves include_pinned = true;
//   - every candidate's plan must carry the conversation against the live
//     stores (ValidateAccountSwapRequiringCarry); a target-side refusal skips
//     that candidate, and if all refuse nothing is touched.
//
// It never requires limit_auto_resume: the engine, not the limit scheduler,
// is the mover for the sessions it governs. Every refusal is a
// *handoffAdmissionError, so the rails can tell a refused move from one
// that never started.
func (m *Manager) admitHandoffSwap(instance *session.Instance, global *config.Config, order []string) (admitted *autoAccountSwap, err error) {
	defer func() {
		var typed *handoffAdmissionError
		if err != nil && !errors.As(err, &typed) {
			err = &handoffAdmissionError{err: err}
		}
	}()
	if instance == nil || !accountSwapResumeEligible(instance) || !instance.SupportsAutomaticAccountSwap() {
		return nil, errors.New("the session is not at a limit an automatic account move can replace")
	}
	if committedAccountSwap(instance) != nil {
		return nil, errors.New("identity selection is already committed; new-swap admission cannot authorize recovery")
	}
	if busy := m.accountMoveInFlight(instance); busy != "" {
		return nil, fmt.Errorf("an account move for %q is still in flight; automatic moves run one at a time", busy)
	}
	agent := accountSwapAgent(instance)
	if agent == "" {
		return nil, errors.New("the session's running agent cannot hold an account")
	}
	if instanceHasVSCodeTab(instance) {
		return nil, fmt.Errorf("cannot switch accounts for %q while it has a VS Code tab: %s; close the VS Code tab so the swap can proceed", instance.Title, vscodeAccountSwapRefusalReason)
	}
	root := instance.GetRepoPath()
	if root == "" {
		root = instance.Path
	}
	resolved, err := config.ResolveConfigForIdentityDecisionFromGlobal(root, global)
	if err != nil {
		return nil, fmt.Errorf("resolve account handoff policy for %q: %w", instance.Title, err)
	}
	allowed := make(map[string]bool, len(resolved.LimitAccountCandidates))
	for _, name := range resolved.LimitAccountCandidates {
		allowed[name] = true
	}
	var ordered []string
	for _, name := range order {
		if allowed[name] {
			ordered = append(ordered, name)
		}
	}
	current, currentAuto := instance.AccountSelection()
	consumePin := current != "" && !currentAuto && resolved.AccountHandoff.IncludePinned
	candidates, err := m.selectSwapCandidates(instance.Title, agent, current, currentAuto || consumePin, ordered, loadAccountLimitEvidenceForSwap)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, &handoffAdmissionError{refused: true,
			err: errors.New("no account the engine chose is still configured, registered and without current limit evidence")}
	}
	limitedAccount, _ := instance.LimitAccount()
	admitted, err = preflightAccountSwapCandidates(&autoAccountSwap{
		engine:               true,
		from:                 limitedAccount,
		previousAccount:      current,
		previousAccountAgent: instance.AccountAgent(),
		previousAuto:         currentAuto,
		to:                   candidates[0],
		candidates:           candidates,
		agent:                agent,
		instance:             instance,
	}, func(name string) error {
		return instance.ValidateAccountSwapRequiringCarry(name, consumePin)
	})
	if err != nil {
		// Every candidate refused to carry the conversation.
		return nil, &handoffAdmissionError{err: err, refused: true}
	}
	return admitted, nil
}

// accountMoveInFlight names a session whose account move is unfinished — a
// pending automatic or manual swap on any session, or another session holding
// the respawn fence — or "" when none is. self's own respawn fence is the one
// its caller holds for this admission, so it does not count.
func (m *Manager) accountMoveInFlight(self *session.Instance) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, inst := range m.instances {
		if inst == nil {
			continue
		}
		_, _, pending := inst.PendingAccountSwap()
		manual, _ := inst.PendingManualAccountSwap()
		if pending || manual || (inst != self && inst.GetInFlightOp() == session.OpRespawning) {
			return inst.Title
		}
	}
	return ""
}
