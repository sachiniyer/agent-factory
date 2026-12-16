package daemon

import (
	"errors"
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/session"
)

// committedSwapRecoveryBudget is how many retries of a committed account swap
// may fail from a recorded death before the swap fails terminally (#8498).
// Every retry relaunches a replacement, and the scheduler backs them off
// exponentially (limitResumeBackoffFor), so the budget spends about a minute
// before naming the failure on the row.
const committedSwapRecoveryBudget = 3

// settleDeadOriginSwapRetry runs, deferred from resumeFromLimitLockedOutcome
// while its resume fence is still held, after every committed-swap retry.
// It first applies the #8022 N2 strand-guard (unstrandDeadOriginSwapRetry),
// then charges a failed retry from a recorded death against the swap's durable
// budget (#8498).
//
// The charge covers only one shape: a retry that proved the runtime gone,
// set out to relaunch the replacement (goneProven), failed before a
// replacement was confirmed live, and left the row still recorded gone. A
// parked incoming wall, a live runtime, a blind teardown (startup-unknown, so
// inspection is owed first) and an ambiguous delivery verdict each have their
// own owner, so none of them draws down the budget. Below the budget the
// count is persisted and the scheduler, which admits a committed swap's
// recorded-gone row (accountSwapResumeEligible), retries with backoff. At the
// budget the swap fails terminally (failCommittedAccountSwap).
func (m *Manager) settleDeadOriginSwapRetry(
	repoID, key string, instance *session.Instance, requestedTitle string,
	accountSwap *autoAccountSwap, originalLiveness session.Liveness, goneProven bool, resultErr *error,
) {
	m.unstrandDeadOriginSwapRetry(repoID, key, instance, requestedTitle, accountSwap, originalLiveness, *resultErr)
	if *resultErr == nil || accountSwap == nil || !goneProven ||
		(originalLiveness != session.LiveLost && originalLiveness != session.LiveDead) {
		return
	}
	if lv := instance.GetLiveness(); lv != session.LiveLost && lv != session.LiveDead {
		return
	}
	if errors.Is(*resultErr, session.ErrAccountSwapAgentTeardownBlind) {
		// A teardown that could not be observed conclusively launched no
		// replacement, and a detached writer may still hold the worktree.
		// That is not a failed relaunch: fence the row for the operator's
		// inspection, as the respawn arm's blind teardown does, and charge
		// nothing. Some early returns before the respawn skip that arm, so
		// the fence is applied here.
		if !instance.StartupStateUnknown() {
			instance.MarkStartupStateUnknown()
			if err := m.persistSettlement(repoID, key, instance); err != nil {
				m.warn().Printf("committed account swap for %q could not persist its blind-teardown fence: %v", requestedTitle, err)
			}
		}
		return
	}
	if instance.StartupStateUnknown() || instance.PendingAccountSwapDeliveryUnconfirmed() {
		return
	}
	failures, ok := instance.NoteCommittedAccountSwapRecoveryFailure(accountSwap.from, accountSwap.to)
	if !ok {
		return
	}
	target := accountSwapIdentity(accountSwap.accountNamespace(), accountSwap.to)
	if failures < committedSwapRecoveryBudget {
		m.warn().Printf("committed account swap for %q to %s failed to relaunch its replacement after the runtime was lost (failure %d of %d); af retries it automatically: %v",
			requestedTitle, target, failures, committedSwapRecoveryBudget, *resultErr)
		if err := m.persistSettlement(repoID, key, instance); err != nil {
			m.warn().Printf("committed account swap for %q could not persist its failed retry: %v", requestedTitle, err)
		}
		return
	}
	m.failCommittedAccountSwap(repoID, key, instance, requestedTitle, accountSwap, failures, resultErr)
}

// failCommittedAccountSwap is the terminal outcome of a committed account
// swap whose replacement kept dying (#8498). The swap retires without its
// mission delivered, and the row stays Lost with a durable
// account-swap-did-not-finish failure that names why. The failure also fences
// the automatic Lost loop, the same fence a requested archive that did not
// finish installs (fenceRequestedArchiveRestore), so af does not silently
// restart the agent without the mission the swap was meant to deliver. With
// the pending record gone, `af sessions restore` takes the ordinary restore
// under the committed account, and a new handoff can deliver a mission again.
// The caller's error carries the same outcome, so a scheduler log line or an
// operator's restore reports it.
func (m *Manager) failCommittedAccountSwap(
	repoID, key string, instance *session.Instance, requestedTitle string,
	accountSwap *autoAccountSwap, failures int, resultErr *error,
) {
	fromAgent := accountSwap.fromAgent
	if strings.TrimSpace(fromAgent) == "" {
		fromAgent = accountSwap.agent
	}
	to := accountSwapIdentity(accountSwap.accountNamespace(), accountSwap.to)
	restore := shellsuggest.PositionalCommand("af", []string{"sessions", "restore"}, requestedTitle)
	outcome := fmt.Sprintf("account swap from %s to %s did not finish — its replacement failed %d times after the runtime was lost, so af retired the swap without delivering its handoff notice; `%s` resumes the session under %s",
		accountSwapIdentity(fromAgent, accountSwap.from), to, failures, restore, to)
	ledger := fmt.Sprintf("its replacement failed %d times after the runtime was lost, so af retired it before its mission was delivered", failures)
	if !instance.FailCommittedAccountSwap(accountSwap.from, accountSwap.to, ledger) {
		return
	}
	instance.SetLostRestoreFailureKind(failures, fmt.Errorf("%s: %w", outcome, *resultErr), session.LostRestoreFailureAccountSwapDidNotFinish)
	m.warn().Printf("session %q: %s: %v", requestedTitle, outcome, *resultErr)
	*resultErr = fmt.Errorf("%w; %s", *resultErr, outcome)
	if err := m.persistSettlement(repoID, key, instance); err != nil {
		m.warn().Printf("committed account swap for %q failed terminally but could not persist that outcome: %v", requestedTitle, err)
		*resultErr = fmt.Errorf("%w; recording that outcome failed: %v", *resultErr, err)
	}
}
