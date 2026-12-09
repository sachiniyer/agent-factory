package session

import (
	"fmt"

	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
)

// RuntimeAction names every operation that can start, replace, or resume a
// session runtime after creation. Backend capability and lifecycle eligibility
// are deliberately separate questions: a backend can know how to perform an
// action while this particular row is Archived, Lost, or pending deletion.
//
// Keep this list exhaustive. Every production runtime-entry chokepoint validates
// one of these actions before delegating to a backend:
//   - RestoreArchivedWorktree / RestoreFromArchive: RuntimeActionRestoreArchived
//   - their *HeldFenced twins: RuntimeActionRestoreArchivedFenced
//   - the daemon's manual Lost/Dead router: RuntimeActionRestoreLostOrDead
//   - Instance.Recover / BeginRecoverFence: RuntimeActionRecoverLost
//   - Instance.RecoverHeldFencedWithLiveBoundary: RuntimeActionRecoverFenced
//   - Instance.Respawn: RuntimeActionResumeLimit
//   - SwapAgentProgram / Instance.SwapAgent: RuntimeActionHandoff
//
// The universal pending-kill veto lives in ValidateRuntimeAction, outside the
// per-action switch, so adding a new action cannot accidentally omit it.
type RuntimeAction int

const (
	RuntimeActionRestoreArchived RuntimeAction = iota
	RuntimeActionRestoreArchivedFenced
	RuntimeActionRestoreLostOrDead
	RuntimeActionRecoverLost
	RuntimeActionRecoverFenced
	RuntimeActionResumeLimit
	RuntimeActionHandoff
	numRuntimeActions
)

// runtimeActionRefusalKind identifies WHICH admission check refused, so a
// predicate caller can ask "may this row do it" without materializing the
// user-facing refusal prose it would only compare to nil (#6845).
type runtimeActionRefusalKind int

const (
	runtimeActionRefusalNone runtimeActionRefusalKind = iota
	runtimeActionPendingKill
	runtimeActionStartupUnknown
	runtimeActionPendingAccountSwap
	runtimeActionNotArchived
	runtimeActionNotRestoreFenced
	runtimeActionNotLostOrDead
	runtimeActionNotLost
	runtimeActionNotStarted
	runtimeActionNotLimitReached
	runtimeActionBusy
	runtimeActionRootHandoff
	runtimeActionPendingHandoffMission
	runtimeActionRebuildTeardownPending
	runtimeActionHandoffNotRunning
	runtimeActionHandoffArchived
	runtimeActionHandoffLostOrDead
	runtimeActionHandoffUnavailable
	runtimeActionUnknownAction
)

// ValidateRuntimeAction checks whether one consistent lifecycle snapshot may
// perform action. It returns user-facing errors because callers must explain why
// retrying cannot work, especially when a durable kill tombstone owns the row.
func (v LifecycleView) ValidateRuntimeAction(action RuntimeAction) error {
	if kind := v.refuseRuntimeAction(action); kind != runtimeActionRefusalNone {
		return runtimeActionRefusal{view: v, action: action, kind: kind}
	}
	return nil
}

// AdmitsRuntimeAction is the boolean half of ValidateRuntimeAction for callers
// that test the verdict and never read the refusal — the lost-restore loop's
// per-tick gate, the snapshot's CanHandoff bit. Both resolve through the one
// refuseRuntimeAction tree, so they can never answer differently, and this
// half never formats the refusal prose the verdict-only caller would discard
// (#6845).
func (v LifecycleView) AdmitsRuntimeAction(action RuntimeAction) bool {
	return v.refuseRuntimeAction(action) == runtimeActionRefusalNone
}

// refuseRuntimeAction is the shared admission tree behind ValidateRuntimeAction
// and AdmitsRuntimeAction: the verdict as a kind, with the refusal text
// materialized only when a caller actually returns it.
func (v LifecycleView) refuseRuntimeAction(action RuntimeAction) runtimeActionRefusalKind {
	if v.UserKilled {
		return runtimeActionPendingKill
	}
	if v.StartupStateUnknown {
		return runtimeActionStartupUnknown
	}
	if v.PendingAccountSwap && action != RuntimeActionResumeLimit {
		return runtimeActionPendingAccountSwap
	}

	switch action {
	case RuntimeActionRestoreArchived:
		if v.Liveness != LiveArchived {
			return runtimeActionNotArchived
		}
		if v.InFlightOp != OpNone {
			return runtimeActionBusy
		}
	case RuntimeActionRestoreArchivedFenced:
		// RuntimeActionRestoreArchived with the fence required UP rather than absent:
		// it names the continuation of an archived restore whose OpRestoring the
		// caller already holds. The daemon's LOCAL archived route raises MarkRestoring
		// at the top so the fence covers the relocation claim, the repo-gone guard,
		// the destination derivation and the worktree relocate — every slow step in
		// front of the re-spawn (#3596).
		//
		// Separate rather than a relaxation, for the reason RuntimeActionRestoreArchived
		// still demands OpNone: that action is the PUBLIC "may a restore be started on
		// this row" question, and accepting OpRestoring there would answer yes for a
		// row whose restore is already running. Liveness stays LiveArchived because the
		// fence this names is MarkRestoring, which moves the op axis alone — BeginRestore
		// is still what flips the row live, and still only from OpNone.
		if v.Liveness != LiveArchived {
			return runtimeActionNotArchived
		}
		if v.InFlightOp != OpRestoring {
			return runtimeActionNotRestoreFenced
		}
	case RuntimeActionRestoreLostOrDead:
		if v.Liveness != LiveLost && v.Liveness != LiveDead {
			return runtimeActionNotLostOrDead
		}
		if !v.Started {
			return runtimeActionNotStarted
		}
		if v.InFlightOp != OpNone {
			return runtimeActionBusy
		}
	case RuntimeActionRecoverLost:
		if v.Liveness != LiveLost {
			return runtimeActionNotLost
		}
		if !v.Started {
			return runtimeActionNotStarted
		}
		if v.InFlightOp != OpNone {
			return runtimeActionBusy
		}
	case RuntimeActionRecoverFenced:
		// The SAME precondition as RuntimeActionRecoverLost on every axis but one:
		// the restore fence is required to be UP rather than absent, because this
		// action names the continuation of a recover whose fence the caller already
		// holds (daemon/restore.go raises it for the whole manual restore, so the
		// slow network phases in front of the backend call are covered too — #3586).
		//
		// It is a separate action rather than a relaxation of RuntimeActionRecoverLost
		// for the reason that one still requires OpNone: that action is the PUBLIC
		// "may this row be recovered" question, asked by the daemon's automatic loop
		// (lostSessionWantsRestore) and by callers deciding whether to start one at
		// all. Weakening it to accept OpRestoring would tell every one of them that a
		// restore already in flight is a restore they may start, which is exactly the
		// re-entrancy #3555 closed. Naming the two states separately keeps the
		// admission question strict and makes the continuation explicit.
		if v.Liveness != LiveLost {
			return runtimeActionNotLost
		}
		if !v.Started {
			return runtimeActionNotStarted
		}
		if v.InFlightOp != OpRestoring {
			return runtimeActionNotRestoreFenced
		}
	case RuntimeActionResumeLimit:
		if v.Liveness != LiveLimitReached {
			return runtimeActionNotLimitReached
		}
		if !v.Started {
			return runtimeActionNotStarted
		}
		if v.InFlightOp != OpNone {
			return runtimeActionBusy
		}
	case RuntimeActionHandoff:
		// The reserved root agent is the daemon's own singleton: it is re-ensured
		// when it dies, so swapping its agent out from under the daemon is not a
		// thing that can be committed to. This is checked FIRST, and here rather
		// than at a caller, for two different reasons.
		//
		// First over the others because it is permanent. A busy row says "try again
		// in a moment"; root will never become eligible, and sending the user back
		// to retry a thing that cannot work is the worse of the two answers.
		//
		// Here rather than at a caller because the daemon used to hold this rule
		// alone, next to its own call into this function. The TUI asks this
		// predicate and nothing else before opening the handoff picker, so it
		// believed root was eligible and only surfaced the refusal after the user
		// had picked an agent and confirmed the swap (#2436). A rule each caller has
		// to remember separately is one a caller will forget; this is the question
		// they already share.
		if IsReservedTitle(v.Title) {
			return runtimeActionRootHandoff
		}
		// An unresolved mission from the LAST handoff (#4429). Its replacement
		// fence settles on the incoming runtime's liveness, so the op axis below
		// is OpNone and cannot speak for this obligation — and a second handoff
		// would call SetPendingHandoffMission and overwrite the first mission and
		// its verdict, discarding an obligation nothing else records.
		if v.PendingHandoffMission {
			return runtimeActionPendingHandoffMission
		}
		if v.RebuildTeardownPending {
			// A handoff's replacement binds a NEW runtime inside the worktree
			// while the committed teardown still owes the old one: the next
			// teardown pass snapshots names, not vintages, and would kill the
			// incoming runtime together with the genuinely stale ones (#5371
			// review). The obligation's owner retries through recover/resume —
			// those actions stay admitted above.
			return runtimeActionRebuildTeardownPending
		}
		if v.InFlightOp != OpNone {
			return runtimeActionBusy
		}
		switch v.Liveness {
		case LiveRunning, LiveReady, LiveLimitReached:
			// A live, idle, or limit-parked agent has a runtime to replace.
			if !v.Started {
				return runtimeActionHandoffNotRunning
			}
		case LiveArchived:
			return runtimeActionHandoffArchived
		case LiveLost, LiveDead:
			return runtimeActionHandoffLostOrDead
		default:
			return runtimeActionHandoffUnavailable
		}
	default:
		return runtimeActionUnknownAction
	}
	return runtimeActionRefusalNone
}

// runtimeActionRefusal carries a refused admission to its error text: the same
// lifecycle view the verdict was computed from, so the message names the row
// and the axis that actually failed. It materializes the prose only when a
// caller takes ValidateRuntimeAction's error form.
type runtimeActionRefusal struct {
	view   LifecycleView
	action RuntimeAction
	kind   runtimeActionRefusalKind
}

func (r runtimeActionRefusal) Error() string {
	v := r.view
	switch r.kind {
	case runtimeActionPendingKill:
		return fmt.Sprintf("session %q has a pending kill", v.Title)
	case runtimeActionStartupUnknown:
		if v.OffBoxSwapInFlight {
			// The one startup-unknown row whose way out is known (#7799): its
			// recorded swap may still commit on the host, a daemon restart
			// re-asks the host for that swap's verdict, and kill is the only
			// other exit — no operator unfence verb exists until #7797 is
			// decided. A row with no record keeps the generic text below,
			// which promises no reconcile it cannot run.
			return fmt.Sprintf("session %q has an unknown startup state: an account swap it sent has no reconciled verdict and may still commit on the host, so it stays fenced until a daemon restart reconciles that swap or `%s` removes it; no other verb lifts this fence (#7797)",
				v.Title, shellsuggest.PositionalCommand("af", []string{"sessions", "kill"}, v.Title))
		}
		return fmt.Sprintf("session %q has an unknown startup state; inspect its workspace and runtime before explicitly removing it", v.Title)
	case runtimeActionPendingAccountSwap:
		return fmt.Sprintf("session %q has %s awaiting its replacement notice and task; retry it with %s%s before another lifecycle action",
			v.Title, accountSwapSpan(v.PendingAccountSwapFrom, v.PendingAccountSwapTo),
			accountSwapRetryCommand(v.Title, v.PendingAccountSwapTo), accountSwapRedirectHint(v.PendingAccountSwapManual))
	case runtimeActionNotArchived:
		return fmt.Sprintf("session %q is not archived", v.Title)
	case runtimeActionNotRestoreFenced:
		return fmt.Sprintf("session %q is not under a restore fence (in-flight op is %s)", v.Title, opLabel(v.InFlightOp))
	case runtimeActionNotLostOrDead:
		return fmt.Sprintf("session %q is not lost or dead", v.Title)
	case runtimeActionNotLost:
		return fmt.Sprintf("session %q is not lost", v.Title)
	case runtimeActionNotStarted:
		return fmt.Sprintf("session %q is not started", v.Title)
	case runtimeActionNotLimitReached:
		return fmt.Sprintf("session %q is not blocked on a usage limit", v.Title)
	case runtimeActionBusy:
		return fmt.Sprintf("session %q is busy (%v); try again in a moment", v.Title, v.Status)
	case runtimeActionRootHandoff:
		return fmt.Sprintf("session %q is the daemon-managed root agent and cannot be handed off", v.Title)
	case runtimeActionPendingHandoffMission:
		// The remedies come from the same predicates the daemon routes on,
		// shared with the off-box swap refusal (pendingHandoffMissionRemedy),
		// so the two refusals cannot drift. Each remedy is printed as a
		// complete command through the seam: PositionalCommand always emits
		// `--` before the positional, so a flag the user appended after the
		// printed command would land past the terminator and read as a second
		// positional (#7803).
		return fmt.Sprintf("session %q still owes the mission from its last handoff; resolve it first — %s",
			v.Title, pendingHandoffMissionRemedy(v))
	case runtimeActionRebuildTeardownPending:
		return fmt.Sprintf(
			"session %q still owes the teardown of the runtime it replaced; let its recovery finish before handing off",
			v.Title)
	case runtimeActionHandoffNotRunning:
		return fmt.Sprintf("session %q is not running and cannot be handed off", v.Title)
	case runtimeActionHandoffArchived:
		return fmt.Sprintf("session %q is archived and cannot be handed off; restore it first", v.Title)
	case runtimeActionHandoffLostOrDead:
		return fmt.Sprintf("session %q is not running and cannot be handed off; restore it first", v.Title)
	case runtimeActionHandoffUnavailable:
		return fmt.Sprintf("session %q is not available to hand off", v.Title)
	default:
		return fmt.Sprintf("unknown runtime action %d", r.action)
	}
}

// ValidateRuntimeAction is the locking form for live instances.
func (i *Instance) ValidateRuntimeAction(action RuntimeAction) error {
	return i.LifecycleView().ValidateRuntimeAction(action)
}

// AdmitsRuntimeAction is the locking form for live instances.
func (i *Instance) AdmitsRuntimeAction(action RuntimeAction) bool {
	return i.LifecycleView().AdmitsRuntimeAction(action)
}

// accountSwapSpan describes a committed swap's endpoints for refusal copy. The
// ambient identity has no account name, so a swap out of it names its source as
// such rather than quoting an empty string (#6773).
func accountSwapSpan(from, to string) string {
	source := "the ambient identity"
	if from != "" {
		source = fmt.Sprintf("account %q", from)
	}
	return fmt.Sprintf("a committed account swap from %s to account %q", source, to)
}

// accountSwapRetryCommand names the one request the pending-swap fences admit:
// a handoff naming the committed target is the recorded transaction's retry
// rather than a new one (#4393), so it is the remedy every committed-swap
// refusal points at (#6773). The title rides the positional slot through
// PositionalCommand: quoting alone does not save a dash-leading title from
// pflag, and a spaced one still needs its quotes (#6773 review).
func accountSwapRetryCommand(title, to string) string {
	return "`" + shellsuggest.PositionalCommand("af", []string{"sessions", "handoff", "--account", to}, title) + "`"
}

// accountSwapRedirectHint names the second door a stranded committed MANUAL
// swap admits (#8145): a handoff to a different agent or account is the
// abandon the pending record still accepts. It is conditional on the swap's
// kind because an automatic swap's record owns its own recovery — and has no
// ledger entry to retire as failed — so the hint is printed only where the
// redirect arm actually admits it.
func accountSwapRedirectHint(manual bool) string {
	if !manual {
		return ""
	}
	return ", or hand off to a different agent or account to abandon it"
}
