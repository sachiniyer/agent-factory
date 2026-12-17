package daemon

import (
	"errors"
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/session"
)

// The refusal/failure vocabulary of the manual restore operations (#1241 sweep
// split). restore.go owns the flows — the operation claim, RestoreSession's
// routing, and the two restore arms; this file owns how those flows phrase a
// "no": the pending-swap refusal and its held-Lost failure, the startup-unknown
// candidate gate and silent-runtime refusal, the sandbox-alive heal outcome,
// the teardown-recovery failure, the detail text a recovery leaves in them,
// and the unlanded-restore error shape that keeps a committed cause beneath
// the failure text.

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
