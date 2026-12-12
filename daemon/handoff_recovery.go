package daemon

import (
	"errors"
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// A failed readiness capture must not turn the daemon poll into a hot loop.
// Handoff recovery is rare and the pending mission is durable, so a modest
// fixed delay is preferable to hammering a pane whose agent is still starting.
const pendingHandoffRetryDelay = 30 * time.Second

type pendingHandoffEntry struct {
	repoID   string
	key      string
	instance *session.Instance
}

// ResumePendingHandoffs retries takeover briefs only when mission-scoped evidence
// proves the prior attempt did not deliver. Missing and ambiguous evidence stays
// pending for inspection. It is deliberately driven by the ordinary daemon poll.
// A crash-restored OpReplacing row stays hidden from
// status settlement and this path performs the readiness check itself; a legacy
// settled row waits for RefreshStatuses to provide LiveReady first. The same
// target-before-op locks as handoff/send-prompt prevent a recovery paste from
// racing a newer mutation.
//
// Every settlement below persists AND publishes (#2782). The events plane matters
// more here than on the interactive path, not less: no client asked for this work,
// so not even the window that started the handoff has a reason to re-Snapshot
// afterwards — and the status poll is precisely what cannot report it, because it
// skips a fenced row and then takes the settled state as its own baseline. Without
// the publish, a row this loop finishes stays "working" on every open rail until
// something unrelated republishes it.
func (m *Manager) ResumePendingHandoffs() {
	m.mu.Lock()
	entries := make([]pendingHandoffEntry, 0, len(m.instances))
	for key, instance := range m.instances {
		repoID, _ := splitDaemonInstanceKey(key)
		entries = append(entries, pendingHandoffEntry{repoID: repoID, key: key, instance: instance})
	}
	m.mu.Unlock()

	for _, entry := range entries {
		mission := entry.instance.PendingHandoffMission()
		if mission == "" || entry.instance.UserKilled() {
			m.clearPendingHandoffRetry(entry.repoID, entry.instance)
			continue
		}
		// A recorded delivered verdict already proved the mission landed; all a
		// crash could have skipped is the bookkeeping settle (#4429). Retire it
		// without a resend — and without an operator attestation.
		if entry.instance.PendingHandoffMissionSettleable() {
			m.settleDeliveredPendingHandoff(entry, mission)
			continue
		}
		if entry.instance.StartupStateUnknown() || !entry.instance.PendingHandoffMissionAutoRetryable() {
			m.clearPendingHandoffRetry(entry.repoID, entry.instance)
			continue
		}
		if _, err := m.retryPendingHandoff(entry, mission, false); err != nil {
			m.warn().Printf("handoff %q: pending mission retry did not complete: %v", entry.instance.Title, err)
		}
	}
}

// settleDeliveredPendingHandoff retires a pending mission whose recorded
// verdict is PromptDelivered (#4429). The delivery itself was confirmed before
// the crash — the only unfinished business is the bookkeeping: settle the
// reconstructed replacement fence, clear the obligation, persist and publish.
// The same target-before-op locks as retryPendingHandoff keep it from racing a
// kill or a concurrent mutation.
func (m *Manager) settleDeliveredPendingHandoff(entry pendingHandoffEntry, mission string) {
	unlock := m.lockTarget(entry.repoID, entry.instance.Title)
	defer unlock()

	opLock := m.opLockFor(entry.key)
	if !opLock.TryLock() {
		return
	}
	defer opLock.Unlock()

	m.mu.Lock()
	current := m.instances[entry.key]
	_, killing := m.killsInFlight[entry.key]
	m.mu.Unlock()
	if killing || current != entry.instance || entry.instance.IsTearingDown() ||
		entry.instance.PendingHandoffMission() != mission ||
		!entry.instance.PendingHandoffMissionSettleable() {
		return
	}

	// The delivered verdict is a durable fact, so the mission and fence retire
	// even on a Lost/Dead/Archived row. Restore still owns that row's runtime,
	// so nothing here may claim one: ResolveStartupState would restore
	// `started`, and CommitHandoff always lands on Running — saving and
	// publishing a reloaded Lost row as a live agent. Dead rows keep their
	// startup-unknown marker and drop the fence through ClearOp, which leaves
	// liveness alone. The swap itself completed (the mission landed), so this
	// is not AbortHandoff's "the runtime swap did not complete".
	settle := session.CommitHandoff()
	switch entry.instance.GetLiveness() {
	case session.LiveLost, session.LiveDead, session.LiveArchived:
		settle = session.ClearOp()
	default:
		entry.instance.ResolveStartupState()
	}
	if entry.instance.GetInFlightOp() == session.OpReplacing {
		if err := entry.instance.Transition(settle); err != nil {
			m.warn().Printf("handoff %q: delivered pending mission could not settle the replacement fence: %v",
				entry.instance.Title, err)
			return
		}
	}
	if !entry.instance.ClearPendingHandoffMission(mission) {
		m.warn().Printf("handoff %q: delivered pending mission changed before settlement", entry.instance.Title)
		return
	}
	if perr := m.persistSettlement(entry.repoID, entry.key, entry.instance); perr != nil {
		// The mutation committed in memory; only the durable write failed. The
		// record still carries the delivered verdict, so this pass retries it on
		// the next poll — the settle is idempotent.
		m.warn().Printf("handoff %q: delivered pending mission settled but the write did not persist: %v",
			entry.instance.Title, perr)
	}
	m.clearPendingHandoffRetry(entry.repoID, entry.instance)
	m.info().Printf("handoff %q: retired delivered pending mission", entry.instance.Title)
}

// pendingHandoffRetryOutcome is the result of the single submission
// transaction for a pending handoff mission. NotPerformed means nothing
// committed — the row is untouched. Performed means the mission was
// submitted or its obligation settled. Transferred means the mission was
// moved into the stored Prompt — a committed mutation — because the row is
// parked at its usage-limit wall and the scheduled limit retry now owns the
// send; no prompt was delivered and no agent restarted (#6928 review MED:
// reporting the committed transfer as not-performed read as a failure to
// every RPC client and stranded the queued mission).
type pendingHandoffRetryOutcome uint8

const (
	handoffRetryNotPerformed pendingHandoffRetryOutcome = iota
	handoffRetryPerformed
	handoffRetryTransferred
)

// retryPendingHandoff is the single submission transaction for agent-only
// takeover missions. Automatic callers require positive mission-scoped
// non-delivery evidence and observe the retry delay. An explicit caller may
// override an ambiguous verdict after inspecting a known pane, but still uses
// the same pre-submission fence and settlement rules.
func (m *Manager) retryPendingHandoff(entry pendingHandoffEntry, mission string, explicit bool) (pendingHandoffRetryOutcome, error) {
	unlock := m.lockTarget(entry.repoID, entry.instance.Title)
	defer unlock()

	opLock := m.opLockFor(entry.key)
	if !opLock.TryLock() {
		return handoffRetryNotPerformed, nil
	}
	defer opLock.Unlock()

	m.mu.Lock()
	current := m.instances[entry.key]
	_, killing := m.killsInFlight[entry.key]
	m.mu.Unlock()
	op := entry.instance.GetInFlightOp()
	retryable := entry.instance.PendingHandoffMissionAutoRetryable()
	if explicit {
		retryable = entry.instance.CanRetryPendingHandoffMissionDelivery()
	}
	if killing || current != entry.instance || entry.instance.IsTearingDown() ||
		(op != session.OpNone && op != session.OpReplacing) ||
		entry.instance.PendingHandoffMission() != mission || !retryable ||
		entry.instance.UserKilled() ||
		// Automatic recovery still requires a KNOWN startup state — it has no
		// operator inspection behind it. The explicit retry is the supported
		// exit for the unknown wedge (#4429), once the probe below has answered.
		(!explicit && entry.instance.StartupStateUnknown()) {
		return handoffRetryNotPerformed, nil
	}

	// Resume a paused row before the readiness wait or probe reaches its
	// remote (#5571 W11): handoff delivery funnels through EnsureRemoteAwake
	// first, matching the handoff RPC. The idle evaluator excludes a
	// pending-mission row from pausing, but this wake gate is the
	// defense-in-depth that keeps a paused row from burning its readiness
	// budget against the deadRemoteAgentServer sentinel. On an awake row
	// ensureRemoteAwake is a no-op (returns nil immediately).
	if err := m.ensureRemoteAwake(entry.repoID, entry.instance); err != nil {
		return handoffRetryNotPerformed, err
	}

	// A startup-unknown row has `started` down, and the local backend refuses
	// both the readiness capture and the send on such a row — so without this
	// the retry would spend the full readiness timeout under these locks and
	// then fail "instance not started". Probe the pane first, as the confirm
	// verb does: a runtime that answers restores the binding
	// (ResolveStartupState), and anything else refuses the retry with the row
	// untouched. If readiness then fails, the marker goes back up below.
	// The explicit retry is an operator one-shot RPC, so the probe uses
	// probeLivenessForOperator's budget — not the poll loop's 5s tie-break
	// budget. See remoteloss.go.
	wasUnknown := entry.instance.StartupStateUnknown()
	if wasUnknown {
		if probe := probeLivenessForOperator(entry.instance, entry.instance.AgentServer()); probe != probeAlive {
			return handoffRetryNotPerformed, fmt.Errorf(
				"session %q's runtime could not be confirmed live (%s), so its pending mission was not resent; "+
					"if the pane is gone, restore or kill owns this row",
				entry.instance.Title, probe.notAliveReason())
		}
		entry.instance.ResolveStartupState()
	}

	switch entry.instance.GetLiveness() {
	case session.LiveLimitReached:
		// The incoming provider reached its wall before the crash-recovered
		// mission could land. Transfer the exact brief into the established limit
		// retry mechanism; manual/auto resume now owns it.
		entry.instance.SetPrompt(mission)
		if op == session.OpReplacing {
			resetAt, _ := entry.instance.LimitResetAt()
			if err := m.parkHandoffAtLimit(entry.instance, resetAt, entry.instance.LimitResetEvidence(),
				entry.instance.LimitBannerAnchor(), false); err != nil {
				return handoffRetryNotPerformed, err
			}
		}
		if !entry.instance.ClearPendingHandoffMission(mission) {
			return handoffRetryNotPerformed, fmt.Errorf("pending mission changed while transferring it to limit retry")
		}
		perr := m.persistSettlement(entry.repoID, entry.key, entry.instance)
		m.clearPendingHandoffRetry(entry.repoID, entry.instance)
		return handoffRetryTransferred, perr
	case session.LiveReady:
		// Positive readiness is the authorization to paste. LiveRunning is not:
		// startup output and an already-delivered mission both look Running, so
		// guessing from it would either lose the brief or duplicate it.
	default:
		// The replacement fence authorizes the same bypass it always did — the
		// send path's own readiness wait is the real gate. So does the explicit
		// arm: the operator's inspection is the attestation, and #4429 settles
		// the fence on ambiguous verdicts, so the pending mission checked above
		// is what marks the obligation now — including on a startup-unknown row
		// whose probe answered above.
		if op == session.OpReplacing || explicit {
			// That gate is real only when a runtime is bound to poll. A
			// reloaded remote row the startup reattach (#5571 W1.5) has not yet
			// re-bound has no client: AgentServer() returns the stateless
			// deadRemoteAgentServer, whose Preview error the readiness wait
			// treats as transient — so the wait would burn the full readiness
			// budget polling a sentinel and then latch the terminal
			// MarkStartupStateUnknown marker (#5634), wedging a runtime reattach
			// was about to bind moments later. Refuse instead: keep the fence
			// and the pending mission so the reattach (or restore) that owns the
			// row can still reach it. The explicit arm cannot land here today
			// (its admission refuses a Lost row), but the same burn would be
			// nonsensical against an unbound runtime, so it is gated too.
			if entry.instance.RemoteRuntimeUnbound() {
				return handoffRetryNotPerformed, nil
			}
			break
		}
		return handoffRetryNotPerformed, nil
	}

	if !explicit && !m.pendingHandoffRetryAllowed(entry.repoID, entry.instance) {
		return handoffRetryNotPerformed, nil
	}
	delivery := handoffDelivery{
		repoID: entry.repoID, key: entry.key, title: entry.instance.Title,
		mission: mission, instance: entry.instance,
	}
	status, err, beginErr := m.waitAndSubmitHandoffMission(delivery, false)
	if beginErr != nil {
		if wasUnknown {
			// Nothing was sent; the row goes back to what it was before the probe.
			entry.instance.MarkStartupStateUnknown()
		}
		return handoffRetryNotPerformed, beginErr
	}
	if evidenceErr := entry.instance.RecordPendingHandoffMissionDelivery(mission, status); evidenceErr != nil {
		return handoffRetryNotPerformed, errors.Join(err, evidenceErr)
	}
	if err = handoffDeliveryResultError(status, err); err != nil {
		var limitErr *task.LimitReachedError
		if errors.As(err, &limitErr) {
			entry.instance.SetPrompt(mission)
			if op == session.OpReplacing {
				if terr := m.parkHandoffAtLimit(entry.instance, limitErr.ResetAt, limitErr.Evidence, limitBannerOf(limitErr), false); terr != nil {
					return handoffRetryNotPerformed, errors.Join(err, terr)
				}
			} else {
				m.setLimitReached(entry.instance, limitErr.ResetAt, limitErr.Evidence, limitBannerOf(limitErr))
			}
			if !entry.instance.ClearPendingHandoffMission(mission) {
				return handoffRetryNotPerformed, fmt.Errorf("pending mission changed while parking its usage limit")
			}
			perr := m.persistSettlement(entry.repoID, entry.key, entry.instance)
			m.clearPendingHandoffRetry(entry.repoID, entry.instance)
			if perr != nil {
				return handoffRetryNotPerformed, errors.Join(err, perr)
			}
			return handoffRetryTransferred, nil
		}
		// Best-effort, unlike the settlement writes above (#2781): this raises a
		// suppression marker over a mission that was never delivered, so losing it
		// costs another recovery attempt, never a duplicate execution.
		//
		// A startup-unknown row whose probe answered is in the same position: the
		// probe proved only that the pane exists, readiness then failed, so the
		// row goes back to unknown rather than keeping a binding nothing proved.
		// A client-less remote row's burn was against the deadRemoteAgentServer
		// sentinel rather than a real runtime, so the marker would wedge a row
		// reattach can still bind — refuse to latch it and leave the row
		// recoverable. (The bypass above keeps this unreachable for unbound rows
		// today; this is the safety net for any future path that admits one.)
		if (op == session.OpReplacing || wasUnknown) && errors.Is(err, task.ErrAgentReadiness) {
			if !entry.instance.RemoteRuntimeUnbound() {
				entry.instance.MarkStartupStateUnknown()
			}
			m.persistAndPublishInstance(entry.repoID, entry.instance)
			m.clearPendingHandoffRetry(entry.repoID, entry.instance)
		}
		if errors.Is(err, task.ErrPromptDelivery) {
			// An ambiguous verdict settles the replacement fence on the runtime
			// proof readiness already supplied — the swap is complete; only the
			// mission stays pending for the operator's confirm-or-retry (#4429).
			// Positive non-delivery keeps the fence: automatic recovery owns the
			// resend and the row stays inert until that lands or exhausts.
			if op == session.OpReplacing && status != session.PromptNotDelivered {
				if terr := entry.instance.Transition(session.CommitHandoff()); terr != nil {
					return handoffRetryNotPerformed, &mutationCommittedError{err: fmt.Errorf(
						"the pending handoff mission's delivery stayed unconfirmed, but the replacement fence could not be settled: %w",
						errors.Join(err, terr))}
				}
			}
			if evidenceErr := m.persistSettlement(entry.repoID, entry.key, entry.instance); evidenceErr != nil {
				return handoffRetryNotPerformed, errors.Join(err, evidenceErr)
			}
		}
		return handoffRetryNotPerformed, err
	}
	if op == session.OpReplacing {
		if err := entry.instance.Transition(session.CommitHandoff()); err != nil {
			return handoffRetryPerformed, &mutationCommittedError{err: fmt.Errorf(
				"delivered the pending handoff mission, but could not settle the replacement fence: %w", err)}
		}
	}
	if !entry.instance.ClearPendingHandoffMission(mission) {
		return handoffRetryPerformed, &mutationCommittedError{err: fmt.Errorf("delivered the pending handoff mission, but its obligation changed before settlement")}
	}
	perr := m.persistSettlement(entry.repoID, entry.key, entry.instance)
	m.clearPendingHandoffRetry(entry.repoID, entry.instance)
	if perr != nil {
		return handoffRetryPerformed, &mutationCommittedError{err: fmt.Errorf(
			"delivered the pending handoff mission, but could not persist its settlement: %w", perr)}
	}
	m.info().Printf("handoff %q: delivered pending mission", entry.instance.Title)
	return handoffRetryPerformed, nil
}

func (m *Manager) pendingHandoffRetryAllowed(repoID string, instance *session.Instance) bool {
	key := stableSessionKey(repoID, instance)
	now := nowFunc()
	m.mu.Lock()
	defer m.mu.Unlock()
	if due := m.handoffRetryDue[key]; now.Before(due) {
		return false
	}
	m.handoffRetryDue[key] = now.Add(pendingHandoffRetryDelay)
	return true
}

func (m *Manager) clearPendingHandoffRetry(repoID string, instance *session.Instance) {
	m.mu.Lock()
	delete(m.handoffRetryDue, stableSessionKey(repoID, instance))
	m.mu.Unlock()
}
