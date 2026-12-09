package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/session"
)

// beforeRestoreOperationLock fires immediately before either manual restore path
// waits for the session's per-session operation lock. No-op in production; the
// #3600 tests substitute a blocking stand-in so they can assert what the daemon
// advertises and admits while a restore is parked in front of that lock.
var beforeRestoreOperationLock = func() {}

// afterRestoreLivenessSnapshot fires after manual Lost/Dead restore has taken
// the lifecycle snapshot it will act on. No-op in production; the #4249 test
// uses it to land a poll observation at this exact boundary without timing.
var afterRestoreLivenessSnapshot = func() {}

// beforeStartupUnknownHealTransition fires in the startup-unknown restore arm
// after it read from the resolved row whether a teardown holds it Lost, and
// before the in-place heal's transition. No-op in production; the #8073 test
// arms a teardown here to prove the heal gates on the transition's outcome
// rather than on that read.
var beforeStartupUnknownHealTransition = func() {}

// claimRestoreOperation makes restore admission atomic with DeleteProject's
// per-repo lifecycle fence. If restore wins, killsInFlight makes deletion see
// the session even while an archived row has not yet entered OpRestoring. If
// deletion wins, projectDeletes refuses the restore before any state/worktree
// mutation. The legacy killsInFlight name covers all exclusive lifecycle ops.
//
// Both callers hold the session's operation lock by the time they get here
// (#3600), which is what makes the claim adjacent to the fence raise that
// follows it. The atomicity above is unchanged — this still runs under m.mu and
// still reads projectDeletes there — but it is now decided at the END of a wait
// that may have taken up to opLockTimeout, so `waited` is folded into the
// refusals. A delay that says nothing about itself reads as a hang.
//
// That wait is also why sinceDeleteSeq exists, and it is load-bearing rather
// than defensive. projectDeletes answers "is a delete running RIGHT NOW", and a
// delete that STARTED and FINISHED inside the wait lowers that fence before this
// line reads it. The instance re-read the callers do next cannot see it either:
// DeleteProject deliberately LEAVES archived rows in m.instances — they are the
// restorable state it preserves — so for the archived route the pointer, the
// liveness and every other guard are bit-for-bit what they were, and the queued
// restore would reactivate a session whose project was just deregistered. That
// is the live-orphan shape #2549 exists to prevent, and pre-#3600 it was
// unreachable only because the claim ran first and made the delete refuse.
//
// The generation counter #2947 added for exactly this question is the fix: the
// caller samples it BEFORE the wait, and a strictly-greater value here means the
// repo's delete fence transitioned while this restore was queued. Strictly
// greater, so an equal value — a delete that completed before the sample — stays
// ordinary history and a project that is deleted and later re-created is not
// stranded.
func (m *Manager) claimRestoreOperation(repoID, key, title string, waited time.Duration, sinceDeleteSeq uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, deleting := m.projectDeletes[repoID]; deleting {
		return fmt.Errorf("cannot restore session %q%s: project %s is being deleted; retry after deletion finishes", title, afterOpLockWait(waited), repoID)
	}
	if m.projectDeleteMovedLocked(repoID, sinceDeleteSeq) {
		return fmt.Errorf("cannot restore session %q%s: project %s was deleted while this restore was waiting to start; nothing was restored — retry if the project still exists", title, afterOpLockWait(waited), repoID)
	}
	if _, busy := m.killsInFlight[key]; busy {
		return fmt.Errorf("an operation is already in progress for session %q%s", title, afterOpLockWait(waited))
	}
	if m.restoresInFlight == nil {
		m.restoresInFlight = make(map[string]struct{})
	}
	m.killsInFlight[key] = struct{}{}
	m.restoresInFlight[key] = struct{}{}
	return nil
}

// afterOpLockWait renders the operation-lock wait a restore refusal was decided
// after. Empty when the lock was uncontended, so the ordinary refusal keeps the
// wording it has always had — lockWithin reports zero only for an acquisition
// nobody was ahead of, never for a rounded-down real wait.
func afterOpLockWait(waited time.Duration) string {
	if waited <= 0 {
		return ""
	}
	return fmt.Sprintf(" after waiting %s for another operation on it to finish", waited.Round(time.Millisecond))
}

func (m *Manager) releaseRestoreOperation(key string) {
	m.mu.Lock()
	delete(m.killsInFlight, key)
	delete(m.restoresInFlight, key)
	m.mu.Unlock()
}

// RestoreSession restores a user-restorable session regardless of how it became
// unavailable: archived rows use the archive restore path, while Lost/Dead rows
// run the same Recover path the daemon's automatic Lost loop uses. It returns the
// canonical stable identity that the operation resolved for event publication.
// It returns the canonical identity resolved for the operation so the lifecycle
// event cannot be reconstructed from stale request display fields. A non-empty
// stable ID is authoritative: a stale queued action fails instead of falling
// through to a same-title row.
func (m *Manager) RestoreSession(req RestoreSessionRequest) (string, session.InstanceData, error) {
	instance, repoID, title, resolvedID, _, err := m.resolveActionSession(req.ID, req.Title, req.RepoID)
	if err != nil {
		return "", session.InstanceData{}, err
	}
	resolved := session.InstanceData{ID: resolvedID, Title: title}
	if instance == nil {
		return "", session.InstanceData{}, fmt.Errorf("cannot restore session %q: no such session", title)
	}

	switch instance.GetLiveness() {
	case session.LiveArchived:
		path, restoreErr := m.restoreArchivedInstance(instance, repoID, title)
		return path, resolved, restoreErr
	case session.LiveLost, session.LiveDead:
		// A row recorded gone under a pending account swap does not take the
		// ordinary restore: the durable transaction, not the liveness record,
		// owns which account a recovery runs under (#8022).
		if _, _, pending := instance.PendingAccountSwap(); pending {
			path, restoreErr := m.restorePendingSwapLostSession(repoID, title, instance)
			return path, resolved, restoreErr
		}
		path, restoreErr := m.restoreLostOrDeadSession(repoID, title, instance, req.ForceReap)
		return path, resolved, restoreErr
	default:
		// A flagged live row is the case the plain refusal misdiagnoses: the
		// session may be perfectly healthy and af simply cannot reach it, so
		// restore is neither needed nor able to verify that. Name the outage and
		// the remedy rather than implying a state problem (#5571 W1.3).
		if u := instance.UnreachableSnapshot(); u != nil {
			return "", session.InstanceData{}, fmt.Errorf(
				"cannot restore session %q: its sandbox has been unreachable for %s (%s) — the session is still marked live, and af retries the connection automatically. "+
					"Retry when the row recovers; if its work is expendable, kill and recreate it instead",
				title, unreachableAge(u), u.Error)
		}
		return "", session.InstanceData{}, fmt.Errorf("session %q is not archived, lost, or dead", title)
	}
}

// restorePendingSwapLostSession is the Lost/Dead arm of a pending account swap
// (#8022): the runtime is recorded gone while the durable transaction still
// owns the row, and the transaction — not the liveness record — decides which
// account a recovery runs under.
//
// A COMMITTED swap has already moved the session's account to the incoming
// one, so it converges through the committed transaction's own retry:
// resumeFromLimitLockedOutcome re-proves the runtime and repairs or re-spawns
// the replacement under the COMMITTED account — never the swapped-away one the
// pending record's From names. That is also why this forks BEFORE
// restoreLostOrDeadSession's recover fence and worktree admission: an ordinary
// Lost restore would respawn under whatever account the row last had without
// the transaction's panes, verdict, or durable obligation, and the committed
// retry's own machinery already owns every lock the recovery needs.
//
// The fork is around the RECOVER fence, not the delete fence: like its sibling
// arms this samples the delete generation before the op-lock wait and calls
// claimRestoreOperation once it holds that lock, so a DeleteProject that
// installs its fence while this restore is queued (the row sits at
// {LiveLost, OpNone} with restoresInFlight empty, so the delete's fail-closed
// gate cannot see it) refuses the restore before any state/worktree mutation,
// and holds killsInFlight across the resume so a concurrent delete cannot
// archive the row out from under the recovery (#3600).
//
// A record the committed-swap test does not recognize splits two ways. An
// UNCOMMITTED one (its To never became the session's Account) cannot say
// which side owns recovery — the identity checkpoint never landed — so the
// refusal names only the exits THIS row admits: the --delivered attestation
// when its verdict is still confirmable, and kill. A record whose To DID land
// as the account is committed — the refusal says so — but the swap's own
// recovery cannot drive it (an unsupported backend, or a record that no
// longer matches the selection), so the same exits apply.
func (m *Manager) restorePendingSwapLostSession(repoID, title string, instance *session.Instance) (string, error) {
	key := daemonInstanceKey(repoID, title)
	unlock := m.lockTarget(repoID, title)
	defer unlock()
	// Op-lock BEFORE the claim, the #3600 order shared with restoreLostOrDeadSession
	// (see its decision comment): claiming first held killsInFlight across the
	// wait while the row sat at {LiveLost, OpNone}, advertising a Kill the
	// admission gate would only refuse with "an operation is already in
	// progress". The delete generation is sampled here, in front of the wait,
	// because the claim's projectDeletes read can only see a delete that is still
	// running — see claimRestoreOperation for why the instance re-read below does
	// not cover a delete that completed during the wait.
	deleteSeq := m.projectDeleteSeqNow()
	beforeRestoreOperationLock()
	opLock, waited, err := m.lockSessionOperationWithin(key, "restore", title)
	if err != nil {
		return "", err
	}
	defer opLock.Unlock()
	m.mu.Lock()
	current := m.instances[key]
	m.mu.Unlock()
	if current != instance {
		return "", fmt.Errorf("session %q changed state before restore could start", title)
	}
	if err := m.claimRestoreOperation(repoID, key, title, waited, deleteSeq); err != nil {
		return "", err
	}
	defer m.releaseRestoreOperation(key)
	swap := committedAccountSwap(instance)
	if swap == nil {
		from, to, stillPending := instance.PendingAccountSwap()
		if !stillPending {
			return "", fmt.Errorf("session %q's pending account swap retired before restore could start; retry the restore", title)
		}
		return "", pendingSwapRestoreRefusal(title, instance, from, to)
	}
	outcome, _, err := m.resumeFromLimitLockedOutcome(repoID, key, instance, title, swap, true, true)
	if outcome == resumePerformed {
		// Performed is not landed: the restore answers for the row, not for
		// the retry, and a row still recorded gone is a restore that did not
		// land (#8073 R1). A teardown owed before the retry fails it earlier:
		// the session layer refuses the notice while one is owed
		// (refuseInputWhileRebuildTeardownPending). One armed after that
		// fence lets the retry deliver and perform, then holds its own
		// ObserveLiveness(LiveRunning) at LiveLost (#5371).
		if lv := instance.GetLiveness(); lv == session.LiveLost || lv == session.LiveDead {
			return "", swapRetryHeldLostFailure(title, instance, err)
		}
		if err != nil {
			// The retry landed: its runtime is up, and what failed after it
			// annotates a restore that happened.
			return restoredArchiveResult(instance, instance.GetWorktreePath(), err)
		}
		return restoredArchiveResult(instance, instance.GetWorktreePath())
	}
	if err != nil {
		if isMutationCommitted(err) {
			// It did not land, though durable state changed on the way: a
			// failure the commit annotates, never a committed success (#8073
			// R1) — the same rule ResumeFromLimit's handler applies to resp.OK.
			return "", unlandedRestoreFailure(fmt.Sprintf("restore of session %q did not complete, so it stays Lost", title), err)
		}
		return "", err
	}
	return "", fmt.Errorf("cannot restore session %q: its committed account swap declined the retry", title)
}

// swapRetryHeldLostFailure is the pending-swap restore's failure when the
// committed swap's retry reported performed but left the row recorded gone.
// Performed means the notice was delivered and the swap record retired, so
// the next restore takes the ordinary recovery, which owns any teardown still
// owed (#8073 R1).
func swapRetryHeldLostFailure(title string, instance *session.Instance, err error) error {
	restore := shellsuggest.PositionalCommand("af", []string{"sessions", "restore"}, title)
	held := "the session is still recorded as gone"
	next := fmt.Sprintf("`%s` retries it", restore)
	if instance.RebuildTeardownPending() {
		held = "a pending worktree-rebuild teardown holds it Lost"
		next = fmt.Sprintf("`%s` runs the recovery that discharges that teardown before re-spawning", restore)
	}
	msg := fmt.Sprintf("restore of session %q did not complete, so it stays Lost: its committed account swap's retry delivered the notice and retired the swap, but %s; %s",
		title, held, next)
	if err != nil {
		return unlandedRestoreFailure(msg, err)
	}
	return errors.New(msg)
}

// pendingSwapRestoreRefusal renders the dead-row pending-swap refusal: the
// reason the swap's own recovery could not drive this row, then ONLY the
// exits the row actually admits. "Never committed" is stated only when the
// record's To never landed as the session's Account — To == Account is sound
// proof of commitment, and calling that record uncommitted would misdirect
// the operator. --delivered is named only while CanConfirmPendingAccountSwapDelivery
// admits it; kill is always the destructive exit.
func pendingSwapRestoreRefusal(title string, instance *session.Instance, from, to string) error {
	current, currentAuto := instance.AccountSelection()
	manual, _ := instance.PendingManualAccountSwap()
	var reason string
	switch {
	case strings.TrimSpace(to) == "" || current != to:
		reason = fmt.Sprintf("its account swap from %q to %q never committed — the identity checkpoint never landed — so af cannot prove which account a recovery would run under", from, to)
	case !instance.SupportsAutomaticAccountSwap():
		reason = fmt.Sprintf("its account swap committed to %q, but this session's backend cannot run the swap's own recovery", to)
	case !currentAuto && !manual:
		reason = fmt.Sprintf("its account swap committed to %q, but the recorded transaction no longer matches the session's account selection", to)
	default:
		reason = fmt.Sprintf("its account swap committed to %q, but af cannot prove the recorded transaction still owns recovery", to)
	}
	var exits []string
	if instance.CanConfirmPendingAccountSwapDelivery() {
		delivered := shellsuggest.PositionalCommand("af", []string{"sessions", "retry-limit", "--delivered"}, title)
		exits = append(exits, fmt.Sprintf("if the replacement's notice already landed, `%s` retires the pending record and hands the row to ordinary restore", delivered))
	}
	kill := shellsuggest.PositionalCommand("af", []string{"sessions", "kill"}, title)
	exits = append(exits, fmt.Sprintf("`%s` removes the row", kill))
	return fmt.Errorf("cannot restore session %q: %s. %s", title, reason, strings.Join(exits, "; "))
}

// startupUnknownRestoreCandidate reports whether the runtime-action refusal a
// row just produced is the one restore may still overrule: startup-unknown
// and not user-killed (a killed row's refusal is pending-kill and never lifts).
// The locked arm of restoreLostOrDeadSession owns the probe-backed door.
func startupUnknownRestoreCandidate(v session.LifecycleView) bool {
	return v.StartupStateUnknown && !v.UserKilled
}

// startupUnknownSilentRefusal is the startup-unknown restore's refusal when the
// recorded binding did not answer alive. It names the two exits the row keeps,
// as commands (#8073): a later restore, once the runtime answers under its
// recorded name, and kill, which closes every tmux session still bound to the
// row and drops it while leaving the unproven workspace on disk
// (teardownKill.keepWorkspace). A row that also owes a worktree-rebuild
// teardown is told that both exits discharge it.
func startupUnknownSilentRefusal(title string, view session.LifecycleView) error {
	restore := shellsuggest.PositionalCommand("af", []string{"sessions", "restore"}, title)
	kill := shellsuggest.PositionalCommand("af", []string{"sessions", "kill"}, title)
	msg := fmt.Sprintf(
		"cannot restore session %q: its startup state was never proven and its recorded binding did not answer alive — the runtime may still exist under a name af cannot address; inspect its workspace and runtime before explicitly removing it. Once the runtime answers under its recorded name, `%s` recovers it; `%s` closes what is still bound to the row and removes it, leaving the workspace on disk",
		title, restore, kill)
	if view.RebuildTeardownPending {
		msg += ". Either one discharges its pending worktree-rebuild teardown: the restore tears the stale runtime down before re-spawning, and the kill stops it with the row"
	}
	return errors.New(msg)
}

// sandboxAliveHealOutcome checks the in-place heal of a sandbox that answered
// alive. A refused transition, or one the session layer held at LiveLost (a
// pending worktree-rebuild teardown coerces every live observation, #5371), is
// not a restore: the caller returns this error before clearing any loss
// bookkeeping (#8073). Only a local respawn arms that teardown today, so the
// held-Lost arm is a backstop for this remote-only path.
func sandboxAliveHealOutcome(title string, instance *session.Instance, transitionErr error) error {
	if transitionErr != nil {
		return fmt.Errorf("cannot restore session %q: its sandbox answers as alive, but af could not mark it running: %w", title, transitionErr)
	}
	if instance.GetLiveness() != session.LiveLost {
		return nil
	}
	if instance.RebuildTeardownPending() {
		return fmt.Errorf("cannot restore session %q: its sandbox answers as alive, but a pending worktree-rebuild teardown holds it Lost; nothing was cleared", title)
	}
	return fmt.Errorf("cannot restore session %q: its sandbox answers as alive, but the session stayed Lost; nothing was cleared", title)
}

// teardownRecoveryFailure is the error a startup-unknown restore returns when
// its binding answered alive, the marker resolved, and the recovery it was
// routed into — the one that owns the worktree-rebuild teardown — then
// failed. The row is still Lost, and the message says what retries it
// (#8073): the automatic loop while it has not given up, and always the exact
// restore command. Call it after recordLostRestoreFailure, which is what can
// mark the give-up.
func teardownRecoveryFailure(title string, instance *session.Instance, err error) error {
	restore := shellsuggest.PositionalCommand("af", []string{"sessions", "restore"}, title)
	next := fmt.Sprintf("automatic recovery retries it, or `%s` retries it now", restore)
	if instance.LifecycleView().LostRestoreGaveUp {
		next = fmt.Sprintf("automatic recovery has given up on it, so `%s` is the retry", restore)
	}
	return fmt.Errorf(
		"restore of session %q resolved its unproven startup state — its recorded binding answered alive — but the recovery that owns its worktree-rebuild teardown failed, so it stays Lost; %s: %w",
		title, next, err)
}

// recoveryCommitDetail says what a failed recovery had already changed on
// disk (#3236), for the failure text of a restore or resume that did not land.
// LocalBackend.respawn runs a teardown it owes before any rebuild in the same
// attempt, and discharges it before rebuilding, so a teardown still owed after
// the failure means this attempt rebuilt nothing: what is durable is the
// obligation an earlier rebuild armed, and the text must not claim a rebuild
// (#8073 R1).
func recoveryCommitDetail(instance *session.Instance, persistErr error) string {
	teardownOwed := instance.RebuildTeardownPending()
	detail := fmt.Sprintf("the worktree at %s was rebuilt before the failure", instance.GetWorktreePath())
	if teardownOwed {
		detail = "recovery stopped before the worktree-rebuild teardown the session owes could finish, so that teardown stays owed"
	}
	if persistErr != nil {
		return fmt.Sprintf("%s, and the session's state could not be written to disk (%v)", detail, persistErr)
	}
	if !teardownOwed {
		detail += "; the rebuilt state is recorded"
	}
	return detail
}

// unlandedRestoreError restates a committed failure from a Lost or Dead
// restore whose recovery did not land as the failure it is (#8073 R1): what
// committed annotates the failure and never turns it into a success. The text
// keeps the whole message. The chain keeps the cause beneath the committed
// marker, so errno and deadline classification still reach the wire, but not
// the marker itself. Both of its probes would turn the outcome into ok:true:
// MutationOutcome.record answers ok for MutationCommitted, and writeHTTPError
// sends APIErrorCode's code, which apiclient rebuilds into the same marker.
type unlandedRestoreError struct {
	msg   string
	cause error
}

func (e *unlandedRestoreError) Error() string { return e.msg }
func (e *unlandedRestoreError) Unwrap() error { return e.cause }

// unlandedRestoreFailure prefixes err's text with msg and keeps the cause
// beneath any committed marker in err.
func unlandedRestoreFailure(msg string, err error) error {
	cause := err
	var committed *mutationCommittedError
	if errors.As(err, &committed) {
		cause = committed.err
	}
	return &unlandedRestoreError{msg: fmt.Sprintf("%s: %v", msg, err), cause: cause}
}

func (m *Manager) restoreLostOrDeadSession(repoID, title string, instance *session.Instance, force bool) (string, error) {
	if err := instance.ValidateRuntimeAction(session.RuntimeActionRestoreLostOrDead); err != nil {
		// The startup-unknown refusal is not decided by this cheap pre-check:
		// the locked validation below owns that row's probe-backed door
		// (#8022) — the marker waits for an inspection only a probe supplies.
		if !startupUnknownRestoreCandidate(instance.LifecycleView()) {
			return "", fmt.Errorf("cannot restore: %w", err)
		}
	}
	if session.IsReservedTitle(instance.Title) {
		return "", fmt.Errorf("cannot manually restore reserved session %q", title)
	}
	if !instance.Capabilities().Recover {
		return "", fmt.Errorf("cannot restore remote session %q: reconnect is not supported", title)
	}

	key := daemonInstanceKey(repoID, title)

	// Registered BEFORE both the lock and the claim so LIFO runs it LAST — after
	// releaseRestoreOperation and after opLock.Unlock (Codex on #3597).
	//
	// Order matters because the claim is what actually refuses Kill. Lowering the
	// fence while killsInFlight is still set publishes a row saying can_kill=true to
	// every client while the admission gate would still answer "an operation is
	// already in progress" — the same false affordance this change exists to remove,
	// just narrower. Released last, the busy projection covers exactly the claim's
	// interval, and the one event that says the row is killable is published when it
	// genuinely is.
	//
	// fenceRaised is ownership, not bookkeeping: the early returns above the raise
	// include a claim that FAILED because another restore holds it, and that restore
	// may well have OpRestoring up. Releasing on the bare op value would lower a
	// fence belonging to someone else's operation.
	fenceRaised := false
	defer func() {
		if !fenceRaised {
			return
		}
		if instance.EndRecoverFence() {
			m.publishEvent(agentproto.EventSessionUpdated, instance.ToInstanceData())
		}
	}()

	// The op-lock is taken BEFORE the claim, and that order is the whole of #3600.
	//
	// Claiming first put killsInFlight up for the length of this wait — up to
	// opLockTimeout (30s), and the holder in front is routinely the automatic
	// Lost-restore loop, which owns this same lock across its own UNFENCED
	// probe/preserve phase (lostrestore.go, bounded at sandboxPushTimeout). From
	// the claim onward a Kill is refused at the admission gate with "kill already
	// in progress" — about an operation the user never started — while the row sat
	// at {LiveLost, OpNone} and canKillFor, which reads the op axis alone, went on
	// advertising that Kill. #3597 made the fence coextensive with the claim from
	// this line onward; the wait in FRONT of it was the remainder.
	//
	// Raising the fence earlier is the fix that cannot be taken: BeginRecoverFence
	// validates RuntimeActionRecoverLost, which requires OpNone, so a manual
	// restore that fenced ahead of the wait would make the automatic loop's own
	// raise REFUSE — charging a failure against that session's #1108 backoff
	// episode for a session that was not failing. Projecting a second "claimed but
	// not yet fenced" axis is the other rejected direction: the TUI rebuilds an
	// Instance through session.FromInstanceData and recomputes CanKill from the op
	// axis, so a projection-side fix either leaves TUI and web disagreeing or
	// requires making the derived InstanceData.CanKill authoritative on rebuild —
	// which storage.go's scrub exists to forbid.
	//
	// Taking the lock first removes the window instead of hiding it: the claim and
	// the raise become adjacent, so the row genuinely reaches OpRestoring before
	// any observer can see it claimed-but-unfenced, and during the wait itself it
	// is honestly unclaimed — the Kill it advertises is admitted, and bounded by
	// whoever really holds the lock.
	//
	// Nothing about that inverts a lock order. The canonical one is
	// target-before-op (#2006), and no restore path takes a target lock at all;
	// m.mu is never held across an op-lock acquisition, and holding the op-lock
	// while briefly taking m.mu is what every re-verify below this line already
	// does. The claim's atomicity with DeleteProject's projectDeletes fence is
	// preserved because the claim still reads that fence under m.mu — it just
	// reads it after the wait. What changed is which side of a delete race
	// refuses: a delete that STARTS during the wait now proceeds and this restore
	// refuses (naming the wait), where before the delete was the one turned away.
	//
	// The delete generation is sampled HERE, in front of the wait, because the
	// claim's projectDeletes read can only see a delete that is still running: one
	// that starts and finishes inside the wait lowers that fence again before the
	// claim looks. See claimRestoreOperation for why the instance re-read below
	// does not cover that case on the archived route.
	deleteSeq := m.projectDeleteSeqNow()
	beforeRestoreOperationLock()
	opLock, waited, err := m.lockSessionOperationWithin(key, "restore", title)
	if err != nil {
		return "", err
	}
	defer opLock.Unlock()
	// A local Recover may rebuild a vanished worktree. Serialize that registration
	// with create, and do the bounded wait before this restore claims or fences the
	// row so a stalled peer cannot leave the session busy indefinitely.
	worktreeAdmission, err := m.lockLocalWorktreeAdmissionWithin(repoID, title, "restore", instance)
	if err != nil {
		return "", err
	}
	// Held only through the respawn's rebuild choke point, then released (see
	// releaseAdmission below): everything after it persists through the start lock,
	// which sits to the LEFT of admission in the documented order (#6197).
	releaseAdmission := admissionReleaser(worktreeAdmission)
	defer releaseAdmission()

	if err := m.claimRestoreOperation(repoID, key, title, waited, deleteSeq); err != nil {
		return "", err
	}
	defer m.releaseRestoreOperation(key)

	m.mu.Lock()
	current := m.instances[key]
	m.mu.Unlock()
	if current != instance {
		return "", fmt.Errorf("session %q changed state before restore could start", title)
	}
	view := instance.LifecycleView()
	afterRestoreLivenessSnapshot()
	// Set when the startup-unknown arm below routes a teardown-pending row into
	// the ordinary recovery, so a failure there can say what happens next.
	teardownRecovery := false
	if err := view.ValidateRuntimeAction(session.RuntimeActionRestoreLostOrDead); err != nil {
		if !startupUnknownRestoreCandidate(view) {
			return "", fmt.Errorf("cannot restore: %w", err)
		}
		// The startup-unknown refusal is the one this verb may still overrule.
		// The marker suppresses AUTOMATIC recovery because a probe under the
		// recorded spelling cannot prove the runtime absent (#2207) — and an
		// explicit restore is the inspection the marker exists to wait for, so
		// its operator-budget probe is the proof: a live answer re-establishes
		// the binding — resolve the marker and heal the row in place. Any other
		// answer leaves kill as the honest exit: silence under the recorded
		// name does not prove the runtime is gone under its true one.
		//
		// This is also the door a Lost/Dead row keeps when --delivered retires
		// its pending swap under this marker (#8022 review): the committed
		// retry dies with the record, so this probe-backed heal is the
		// recovery that remains — explicit, and never an automatic loop's.
		if probe := probeLivenessForOperator(instance, instance.AgentServer()); probe != probeAlive {
			// Refused before anything is written: the marker, the loss
			// bookkeeping and any pending teardown all stand (#8073).
			return "", startupUnknownSilentRefusal(title, view)
		}
		// Ask the admission tree whether the row the resolution would leave
		// behind is one this restore can carry, BEFORE resolving: a refusal
		// after the marker drops would erase startup history on a restore
		// that did nothing (#8073 property 4).
		resolved := view
		resolved.StartupStateUnknown = false
		resolved.Started = true
		if err := resolved.ValidateRuntimeAction(session.RuntimeActionRestoreLostOrDead); err != nil {
			return "", fmt.Errorf("cannot restore: %w", err)
		}
		m.info().Printf("restore of %q: its startup state was unproven, but the recorded binding answers as alive — resolving the marker", title)
		instance.ResolveStartupState()
		// The resolution is a no-op under an in-flight off-box swap record
		// (#7793), so re-ask rather than assume it took: that row keeps its
		// own fence and refusal, and nothing above it was cleared.
		view = instance.LifecycleView()
		if err := view.ValidateRuntimeAction(session.RuntimeActionRestoreLostOrDead); err != nil {
			return "", fmt.Errorf("cannot restore: %w", err)
		}
		// The live answer settles the marker's question, and only that one.
		// The marker holds until a probe proves the recorded binding: a probe
		// under the recorded spelling cannot prove the runtime absent (#2207),
		// and the blind-teardown marker this row usually carries waits for
		// "a recovery's own probe" to prove it (session/account_swap_confirm.go).
		// This is that probe, and a live answer under the recorded name is
		// that proof. RebuildTeardownPending asks something else: whether the
		// pane that answered is the FRESH one or a survivor bound to the
		// deleted inode a worktree rebuild replaced. The session layer lets
		// no live answer settle that and holds the row Lost
		// (session/transition.go, #5371). So the answer resolves the marker
		// but cannot heal a teardown-pending row in place.
		//
		// Such a row goes to the fenced Recover below instead, which owns
		// the teardown: LocalBackend.respawn closes every bound name and
		// waits for its pane to exit, checks the worktree's occupancy after a
		// blind close, checkpoints the discharge, and only then spawns. The
		// respawn therefore lands on a name this probe confirmed and the
		// teardown vacated. The occupancy check runs only after a blind
		// close, so a detached writer outside tmux is not looked for when the
		// answering pane closes observably — the same reach master's
		// heal-then-automatic-recovery had. A failure leaves the row Lost
		// with the marker resolved, in reach of the automatic loop and of a
		// repeat restore (#8073 property 2).
		heldLost := view.RebuildTeardownPending
		beforeStartupUnknownHealTransition()
		if !heldLost {
			if err := instance.Transition(session.ObserveLiveness(session.LiveRunning)); err != nil {
				return "", fmt.Errorf("cannot restore session %q: %w", title, err)
			}
			// Gate on the UNSAFE outcome, not on the flag read above: an
			// obligation armed since then still coerces this observation to
			// LiveLost, silently, with a nil error (#5371). Not on an exact
			// LiveRunning either — a status poll admitted after the
			// transition can legitimately advance the now-pollable row to
			// LiveReady or LiveLimitReached first (#8087 review).
			heldLost = instance.GetLiveness() == session.LiveLost
		}
		if !heldLost {
			instance.ClearLostRestoreFailure()
			instance.ClearLostRestoreWait()
			// The probe answered: transport evidence, so the outage flag retires too.
			instance.ClearUnreachable()
			stateKey := stableSessionKey(repoID, instance)
			m.clearRemoteLoss(stateKey)
			m.clearLostRestoreEpisode(stateKey)
			// The heal rebuilds no worktree, so admission's span ends here —
			// persistSettlement takes the repo start lock, and holding admission
			// across it inverts CreateSession's start->admission order (#6197).
			releaseAdmission()
			if settleErr := m.persistSettlement(repoID, key, instance); settleErr != nil {
				failure := fmt.Errorf(
					"session %q was confirmed alive, but its healed state could not be written to disk: %w",
					title, settleErr)
				return restoredArchiveResult(instance, instance.GetWorktreePath(), failure)
			}
			return restoredArchiveResult(instance, instance.GetWorktreePath())
		}
		m.info().Printf("restore of %q: a pending worktree-rebuild teardown holds it Lost despite the live answer — recovering it, which discharges the teardown before re-spawning", title)
		// Nothing about the loss is cleared on this route: the recovery below
		// settles its own bookkeeping on success and records its failure.
		view = instance.LifecycleView()
		teardownRecovery = true
	}
	switch view.Liveness {
	case session.LiveLost:
	case session.LiveDead:
		// Dead is legacy input that recovery normalizes to Lost. The decision comes
		// from view, so scope it to the epoch captured in that same snapshot: a poll
		// that has since found the runtime alive is newer truth. Preserve the default
		// refusal above when that newer observation wins.
		_ = instance.Transition(session.ObserveLiveness(session.LiveLost).AtEpoch(view.StateEpoch))
		if instance.GetLiveness() != session.LiveLost {
			return "", fmt.Errorf("session %q changed state before restore could start", title)
		}
	default:
		return "", fmt.Errorf("session %q changed state before restore could start", title)
	}

	// Raise the restore fence HERE, not around the backend call at the bottom, so
	// it is COEXTENSIVE with the claim above (#3586).
	//
	// claimRestoreOperation already made Kill fail: from that line on, a Kill is
	// rejected at the daemon's ADMISSION gate with "kill already in progress for
	// session X" — a message about an operation the user never started. canKillFor
	// is what hides the affordance, and it reads the op axis alone, so raising the
	// fence inside the backend call — where RecoverFencedWithLiveBoundary raised it
	// before this change — left the row at {LiveLost, OpNone} through both network
	// phases below: a 5s liveness probe and a pre-reap push bounded at 3m30s. For up
	// to ~3m35s the TUI and the web UI advertised a Kill that could only fail
	// (#3533, whose fenced suffix #3534 fixed). The claim's interval and the fence's
	// interval are now the same one.
	//
	// It is raised AFTER the LiveDead -> LiveLost normalization above because the
	// fence's own precondition is LiveLost: raising it first would refuse every Dead
	// row. And it is the recover fence itself, validated and raised under one lock
	// (#3555) — not a second, weaker overlay that the backend call would then have
	// to re-validate around.
	if err := instance.BeginRecoverFence(); err != nil {
		return "", fmt.Errorf("cannot restore: %w", err)
	}
	// ANNOUNCE the raise, the same contract #2997 gave the limit resume next door.
	// Clients gate their controls on the projected op and perform no optimistic
	// update for a CLI- or web-initiated restore, so a fence nobody is told about
	// leaves an already-connected client offering Kill for the whole operation —
	// which is the bug, seen from the client rather than from the row. The TUI's
	// snapshot tick would repair it eventually; the events plane is what makes it
	// immediate, and it is the only repair a web client gets.
	m.publishEvent(agentproto.EventSessionUpdated, instance.ToInstanceData())
	// The release registered above now owns this fence. A DEFER rather than a
	// statement on each arm, because every exit below has to lower it and a missed
	// one is worse than the bug: the poll skips any session with an op in flight and
	// every runtime action and lifecycle control refuses it, so the row would be
	// permanently busy. The arms are the probe-alive heal (settled and
	// settle-failed), the indeterminate refusal, the two durable-branch refusals,
	// the failed pre-reap push, the two failed-Recover exits, and the successful
	// restore — and the defer covers whatever is added next to that list, which an
	// enumeration would not.
	//
	// A no-op on the success path, where ConfirmLive has already cleared the op, and
	// it never disturbs an op another owner raised.
	//
	// Nothing between here and there lowers the fence early, deliberately. Every
	// snapshot published while the claim is held — preserveSandboxBeforeReap's
	// settlement, the heal arm's — therefore reports the row as busy, which is what
	// it is: Kill would be refused at the admission gate. The release announces the
	// settled, killable row once, at the end, when that is true.
	fenceRaised = true

	// The same live recheck the automatic loop runs before re-provisioning
	// (lostrestore.go), for the same reason: a remote Recover is not a reconnect
	// but a fresh sandbox cloned from origin, and this row's Lost mark may be
	// minutes stale — the automatic loop backs off to 5 minutes, and the user can
	// hit restore at any moment, including while the transport is healing.
	//
	// Being user-initiated makes the recheck MORE important, not less. "Restore"
	// asks for a working session; it does not ask to discard a running sandbox and
	// everything it never pushed. If the sandbox answers, the session was never
	// really lost and healing the row delivers exactly what was asked for, without
	// the destruction. A user who genuinely wants a new sandbox kills and
	// recreates (#1794).
	switch m.remoteSandboxLivenessForOperator(instance) {
	case probeAlive:
		m.info().Printf("not re-provisioning session %q: its sandbox answers as alive, so it was never lost — clearing the Lost mark instead (re-provisioning would orphan it and discard unpushed work)", title)
		// The same outcome gate as the startup-unknown heal above (#8073): a
		// heal the session layer refused, or held Lost, is not a restore, and
		// nothing about the loss is cleared for it.
		if err := sandboxAliveHealOutcome(title, instance, instance.Transition(session.ObserveLiveness(session.LiveRunning))); err != nil {
			return "", err
		}
		instance.ClearLostRestoreFailure()
		instance.ClearLostRestoreWait()
		// The probe answered: transport evidence, so the outage flag retires too.
		instance.ClearUnreachable()
		// Both of these are per-runtime state and both are filed under the session's
		// stable identity, never under the repo/title `key` above (#2868).
		stateKey := stableSessionKey(repoID, instance)
		m.clearRemoteLoss(stateKey)
		// The manual off-ramp clears the whole in-memory episode on EVERY
		// successful manual path: this probe-alive heal returns before the
		// armRestoreConfirmation call that would reset it for the spawn path,
		// so a stale window cannot outlive the operator's intervention and trip
		// the bound on the next automatic cycle (#5238 review), and a pending
		// automatic arm cannot charge the healed runtime's answers to the old
		// episode (#5436).
		m.clearLostRestoreEpisode(stateKey)
		if settleErr := m.persistSettlement(repoID, key, instance); settleErr != nil {
			failure := fmt.Errorf(
				"session %q was confirmed alive, but its healed state could not be written to disk: %w",
				title, settleErr)
			return restoredArchiveResult(instance, instance.GetWorktreePath(), failure)
		}
		return restoredArchiveResult(instance, instance.GetWorktreePath())
	case probeUnknown:
		// Unreachable is not gone. Refuse, and NAME the release — a guard that blocks
		// without saying how to get past it is #2917. Which means honoring that
		// release HERE: a refusal whose advertised retry lands on the same branch and
		// refuses again is the same defect wearing a helpful message.
		if !force {
			return "", refuseIndeterminateReap(repoID, instance)
		}
		// Forced past an unanswerable probe: the sandbox may well be alive behind a
		// broken path, so a replacement still must not land on the default branch and
		// strand work it had already PUSHED — which is not what the flag offered to
		// discard. Unlike probeAbsent below, "gone" was never established here.
		if err := requireDurableSandboxBranch(repoID, instance); err != nil {
			return "", err
		}
		m.warn().Printf("restore of %q: --force-reap given past an indeterminate probe; af could not reach the sandbox to push it, so anything it holds unpushed is discarded", title)
		// The episode resets — the push-failure budget and the Recover-flap budget
		// alike — are registered as a one-shot hook that reprovisionRemote fires
		// only after reapRemoteRuntimeForReplacement returns without error — the
		// point where the old sandbox is provably gone and the new episode genuinely
		// begins.
		//
		// A Recover failure BEFORE that point belongs to the surviving sandbox's
		// episode, so it is deliberately NOT shielded from recordLostRestoreFailure's
		// restart seed: with no in-memory entry the failure continues the persisted
		// count (terminal stays terminal), exactly the verdict an existing entry
		// produces. Pre-seeding an empty entry here would make the same failure log
		// "retrying in" after a daemon restart — a promise the durable
		// LostRestoreGaveUp gate refuses to keep — so the same input would take a
		// different verdict depending on whether the daemon had restarted.
		//
		// If reprovisionRemote fails before the reap (e.g. unresolvable account,
		// invalid runtime config, agent-account drift), the hook is cleared without
		// firing and the budgets stay charged, so the surviving sandbox's preserve
		// episode continues instead of restarting, and repeated pre-reap failures
		// cannot reset either budget indefinitely.
		instance.SetOnSandboxRetired(func() {
			m.resetPreserveBudget(repoID, instance)
			m.resetRecoverBudget(repoID, instance)
		})
	case probeAbsent:
		// af's own not-provisioned sentinel: nothing to preserve, so replacement is
		// unconditional. The only arm that licenses that.
		// It is also an ANSWER — definitive, not silence — so any outage flag a
		// prior transport failure left behind retires here.
		instance.ClearUnreachable()
	case probeAnsweredDead:
		// The probe answered: the transport works, so the outage flag retires
		// regardless of what the answer says about the agent (#5571 W1.3).
		instance.ClearUnreachable()
		// It ANSWERED: the agent is gone, the sandbox is not. Push its work to origin
		// before anything replaces it, and refuse outright if that push does not
		// land — the same order and the same refusal ArchiveSandbox uses.
		//
		// --force-reap skips that push entirely: it asks for the sandbox replaced
		// WITHOUT publishing what it holds, and the push would upload exactly the
		// unpushed material being discarded. The push is also the only thing that
		// learns this session's branch from the sandbox, so the arm below requires
		// the branch be durable already — a guess would clone the default branch
		// and strand work the operator had already pushed, which the flag never
		// offered to discard.
		if force {
			// Do NOT push. The flag's promise is that the sandbox is replaced without
			// publishing what it holds, and archive does not merely push commits — it
			// snapshots uncommitted files into one first. Pushing here would upload
			// exactly the material the operator chose to discard, which is worse than
			// the data loss the default path prevents.
			//
			// The branch therefore has to be known already, and the guard below is what
			// makes that a refusal rather than a default-branch clone.
			if err := requireDurableSandboxBranch(repoID, instance); err != nil {
				return "", err
			}
			m.warn().Printf("restore of %q: --force-reap given, replacing its reachable sandbox without pushing; anything it has not pushed is discarded", title)
			// Gate the push-failure and Recover-budget resets on sandbox retirement,
			// using the same hook pattern as the probeUnknown arm above. A direct
			// reset here would zero the budget even if reprovisionRemote then fails
			// before reapRemoteRuntimeForReplacement retires the old sandbox —
			// letting repeated pre-reap failures restart the budgets indefinitely,
			// and for the preserve budget restarting a surviving sandbox's push
			// episode as if it were fresh. A pre-reap failure belongs to the
			// surviving sandbox's episode and keeps charging its existing count —
			// seeded from the persisted terminal failure after a restart, so the
			// verdict is identical whether or not the daemon restarted. The hook
			// fires only after the sandbox is provably gone, ending its preserve
			// episode and starting the replacement's Recover budget fresh.
			instance.SetOnSandboxRetired(func() {
				m.resetPreserveBudget(repoID, instance)
				m.resetRecoverBudget(repoID, instance)
			})
			break
		}
		// The shared selector keeps the refusal's off-ramp executable even when
		// this session's branch is not durable and --force-reap cannot proceed (#4195).
		if err := m.preserveUnlessRelaunchable(repoID, key, instance); err != nil {
			// The failure is the session's newest evidence even though it is an
			// operator's, not the episode's. A structural one — rejected auth, an
			// empty branch — means the row must stop claiming the environment,
			// the same clear the automatic arm applies when its own failure goes
			// structural; an environmental one leaves the armed wait's claim
			// intact. Same call-site deadline rule as the automatic arm: the
			// only deadline this push produces is the remote transport's
			// (#5295 review).
			class := lostRestoreEnvironmentalClass(err)
			if class == lostRestoreEnvNone && errors.Is(err, context.DeadlineExceeded) {
				class = lostRestoreEnvDeadline
			}
			if class == lostRestoreEnvNone {
				m.clearLostRestoreWaitDurable(repoID, instance)
			}
			return "", err
		}
		// The push landed: reset the push-failure episode budget so that a later
		// blip earns a fresh counter rather than inheriting this episode's
		// escalation — the same reset the automatic probeAnsweredDead path applies.
		m.resetPreserveBudget(repoID, instance)
	}

	// Settle predecessor evidence at the exact ConfirmLive edge: late enough that
	// a failed recovery leaves its evidence intact, but before the backend can
	// lower the restore fence and expose the replacement. A failed write remains
	// owed and does not veto a replacement that is already running (#2883).
	// The fence this runs under was raised at the top of the operation, so it has
	// been hiding Kill since before the probe (#3586). The held variant re-checks
	// that precondition through the shared ledger (RuntimeActionRecoverFenced)
	// instead of re-entering RuntimeActionRecoverLost, which still requires OpNone
	// and would now refuse its own operation's fence. ConfirmLive clears the fence
	// on success; the deferred EndRecoverFence above lowers it on failure.
	// Same settle-persist contract as the automatic loop: a respawn that
	// settles a relocation record persists the cleared state before the spawn
	// proceeds, so a daemon exit cannot strand the recovery on a stale
	// record (#5295 review).
	// Runs inside Recover, under worktree admission: no start lock (#6197).
	instance.SetRelocationSettleNotify(func(i *session.Instance) error {
		return m.persistUnderAdmission(repoID, i)
	})
	// A rebuild teardown obligation must be durable when it is set and again
	// when it is discharged — before any replacement launches (#5371 review).
	instance.SetRebuildTeardownNotify(m.rebuildTeardownNotify(repoID))
	// A fresh rebuild arms branch ownership durably before its unbounded
	// `worktree add` — the same whole-row persist the teardown arming uses — so
	// a SIGKILL/OOM in that window cannot strand an af-created branch beside a
	// persisted `false` (#8066 crash window).
	instance.SetBranchOwnershipNotify(m.rebuildTeardownNotify(repoID))
	instance.SetRebuildTeardownRuntimesStop(func(i *session.Instance) error {
		return m.stopVSCodeForInstance(key, i.ID)
	})
	// --force-reap asks for the sandbox to be REPLACED; the in-place relaunch
	// would keep the work it asked to discard (W7.1).
	instance.SetForceSandboxReplacement(force)
	defer instance.SetForceSandboxReplacement(false)
	recoverErr := instance.RecoverHeldFencedWithLiveBoundary(func() {
		if perr := m.prepareRuntimeReplacement(repoID, key, instance); perr != nil {
			m.warn().Printf("restore of %q reached its live boundary before predecessor evidence was durable: %v", title, perr)
		}
	})
	// Recover is LocalBackend's only missing-worktree rebuild choke point, so
	// admission has done its job; the bookkeeping below persists through the start
	// lock and must not do so from under admission (#6197).
	releaseAdmission()
	if err := recoverErr; err != nil {
		// The fence stays up through the bookkeeping below and comes down in the
		// deferred release, which is what announces it. Nothing here is distorted by
		// that ordering — persistInstanceData scrubs the in-flight op before it
		// writes, and recordLostRestoreFailure touches only the retry state.
		//
		// A retirement hook registered by a force-reap arm above must not outlive
		// this attempt: if Recover returned before reprovisionRemote reached the
		// reap (e.g. the recover-fence validation refused a superseded op), the
		// hook is still armed and would fire at the NEXT call's retirement,
		// resetting a budget that belongs to a different episode. A hook that did
		// fire, or that reprovisionRemote's defer already cleared, reads nil here
		// — so clearing unconditionally costs nothing.
		instance.SetOnSandboxRetired(nil)
		// Error-returning, not the logging wrapper: the rebuilt arm below must
		// not claim "recorded" for a write that failed (#3353 review), so the
		// outcome of this persist is part of the message. The plain arm keeps the
		// prior best-effort behavior, logged with persistInstance's own wording.
		persistErr := m.persistInstanceErr(repoID, instance)
		if persistErr != nil {
			m.warn().Printf("failed to persist instance %q: %v", instance.Title, persistErr)
		}
		m.recordLostRestoreFailure(key, repoID, instance, err, lostRestoreManual)
		// A recovery that changed durable workspace state before failing — a
		// rebuilt worktree (and possibly a recreated branch), or a teardown an
		// earlier rebuild left owed — must say so: a bare error would read as
		// failed-nothing-committed about a change that landed (#3236). It is
		// still a FAILURE: the session is Lost, so the change annotates the
		// error and never becomes a committed success, which both transports
		// report as ok:true and the CLI as exit 0 (#8073 R1). No marker is
		// built here, and Recover's error carries none. A pre-mutation failure
		// stays the plain error below.
		var rebuilt *session.RecoverRebuiltWorkspaceError
		if errors.As(err, &rebuilt) {
			detail := recoveryCommitDetail(instance, persistErr)
			if teardownRecovery {
				// A teardown that a prior attempt armed fails as a committed
				// mutation, so the routed recovery usually lands here.
				return "", teardownRecoveryFailure(title, instance, fmt.Errorf("%s: %w", detail, err))
			}
			return "", fmt.Errorf("restore of session %q did not complete, so it stays Lost: %s — retry the restore: %w",
				title, detail, err)
		}
		if teardownRecovery {
			return "", teardownRecoveryFailure(title, instance, err)
		}
		return "", err
	}
	// Reset FIRST, before the persist below: recovery replaced the runtime the
	// debounce's failures were about, and the poll goroutine can probe the fresh
	// sandbox the moment Recover clears the restore fence — while this call is
	// still writing to disk. A blip in that window would be judged against the
	// dead sandbox's count. A manual restore is the same lifecycle event as an
	// automatic one; only the trigger differs (#1794).
	// The live-boundary retirement above made the fence drop crash safe. This reset is
	// still required for transport observations accumulated while Recover ran.
	m.noteRuntimeReplaced(repoID, instance)
	// A SETTLEMENT, not a checkpoint (#2883). Recover can have rebuilt the
	// worktree and recreated the branch, flipping branchCreatedByUs — the flag
	// that authorizes deleting it later. No poll rewrites it (the row is already
	// LiveRunning, so persistPollChange sees no change), so a lost write reverts
	// the flag on the next start and the branch is orphaned for good.
	//
	// Unlike the automatic loop, this path HAS a caller, so the failure is
	// RETURNED rather than logged. The retry set is a backstop, not a reason to
	// stay quiet: it only helps if the daemon lives long enough to drain it, and
	// the user is the one who can free the disk. The session really is restored,
	// so the message has to say both things — arming the confirm-alive gate below
	// first, because the runtime is live either way and the restore-state
	// bookkeeping must not depend on whether the write landed.
	settleErr := m.persistSettlement(repoID, key, instance)
	// A manual restore is the same lifecycle event as an automatic one; only the
	// trigger differs (#1794) — so it must arm the SAME confirm-alive gate #1923 put
	// on the auto path, NOT clear the retry state on spawn success. The unconditional
	// delete that used to be here reset the exponential backoff, so manually restoring
	// a flapping session (whose agent exits on startup) re-opened the very hot-loop the
	// auto path now prevents (#1976). consecutiveFailures is CARRIED; RestoreLostSessions
	// clears the state once a poll observes the runtime alive, and the auto loop charges
	// an immediate re-loss against the same episode.
	m.armRestoreConfirmation(repoID, instance, lostRestoreManual)
	if settleErr != nil {
		failure := fmt.Errorf(
			"session %q was restored and its agent is running, but its recovered state could not be written to disk: %w",
			title, settleErr)
		return restoredArchiveResult(instance, instance.GetWorktreePath(), failure)
	}
	return restoredArchiveResult(instance, instance.GetWorktreePath())
}
