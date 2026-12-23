package session

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"

	"github.com/sachiniyer/agent-factory/handoff"
	"github.com/sachiniyer/agent-factory/internal/ptrutil"
)

// CarryRequiredError is ValidateAccountSwapRequiringCarry's refusal: the swap's
// own plan would start the replacement on a fresh conversation, which
// require_carry refuses ("refuses a move when the conversation cannot be
// carried to the new account, rather than falling back to a fresh start").
// Reason is the plan's refusal prose; Code is its carry refusal code, the only
// part fit for an event row.
type CarryRequiredError struct {
	Reason string
}

func (e *CarryRequiredError) Error() string {
	return "require_carry refuses a swap that would start a fresh conversation: " + e.Reason
}

// Code is the carry refusal code (handoff.Carry*) naming Reason.
func (e *CarryRequiredError) Code() string {
	return carryRefusalCode(e.Reason)
}

// ValidateAccountSwapRequiringCarry is ValidateAccountSwap for a move made
// under require_carry: when the swap's own plan for a new carry would fall back
// to a fresh conversation, it refuses with a *CarryRequiredError before
// anything is recorded or the runtime is touched, so the caller defers the move
// instead (#7282). The engine's checks run against store snapshots that can
// lag (carryAheadStores); this is the plan against the live stores, so a state
// the snapshot missed — a rollout the target filed since, reviewer's probe P4
// — is still refused rather than started fresh.
//
// It is the live mover's entry point (#6776); the limit watcher's swaps never
// consult require_carry and keep ValidateAccountSwap. A committed swap is not
// refused here: its conversation was decided at the identity checkpoint, after
// the outgoing runtime had stopped.
//
// consumePin admits a session pinned to its account: the mover passes it only
// when that session's project resolves include_pinned = true, so the move
// consumes the pin (the row lands auto-selected) and is refused only for carry
// reasons. Every other caller's pin still holds.
func (i *Instance) ValidateAccountSwapRequiringCarry(name string, consumePin bool) error {
	return i.validateAccountSwapPlan(name, "", false, false, consumePin, true, "", true)
}

// requiredCarryRefusal is require_carry's verdict on a swap plan: a refusal
// when the plan carries nothing for a new carry, nil otherwise.
func requiredCarryRefusal(requireCarry, committed bool, carry *conversationCarry, fallback string) error {
	if !requireCarry || committed || carry != nil {
		return nil
	}
	if fallback == "" {
		fallback = carryNothingAppliesReason
	}
	return &CarryRequiredError{Reason: fallback}
}

// AccountSwapOrigin is the identity and conversation a require_carry swap
// left (AccountSwapData.RequireCarry): the selection to restore, as
// RestoreAccountSelectionUnderResumeFence takes it, and the source
// conversation the session resumes there by exact id.
type AccountSwapOrigin struct {
	Account      string                `json:"account,omitempty"`
	AccountAgent string                `json:"account_agent,omitempty"`
	Auto         bool                  `json:"auto,omitempty"`
	Conversation AgentConversationData `json:"conversation"`
}

// RevertRequiredCarry returns a committed require_carry swap to its origin
// (#6776): the old account in its old selection mode, the pending swap and its
// launch plan retired, and the source conversation back on the agent tab, so
// the next ordinary launch resumes the session's own conversation on the
// account it came from. It reports false, and changes nothing, when no
// pending swap recorded require_carry. The caller holds the limit-resume
// fence and persists the result before launching anything.
func (i *Instance) RevertRequiredCarry() (bool, error) {
	i.mu.RLock()
	var origin *AccountSwapOrigin
	if i.pendingAccountSwap != nil {
		origin = ptrutil.Clone(i.pendingAccountSwap.RequireCarry)
	}
	i.mu.RUnlock()
	if origin == nil {
		return false, nil
	}
	return true, i.RestoreAccountSelectionUnderResumeFence(origin.Account, origin.AccountAgent, origin.Auto, origin.Conversation, nil)
}

// CarriedConversationGrewError is AbandonCarriedConversationAfterFailedLaunch's
// answer for a require_carry swap whose carried launch did work on the new
// account before its runtime was lost (#8714 review): the records past the
// carried prefix include the agent's own, so the source conversation lacks
// those turns and going back would lose them. The swap stays committed and
// resumes that conversation on the new account by exact id. Why says what
// counted as work (carriedTailWork).
type CarriedConversationGrewError struct{ ID, Account, Why string }

func (e *CarriedConversationGrewError) Error() string {
	return fmt.Sprintf("carried conversation %s did work under account %q (%s), so it resumes there", e.ID, e.Account, e.Why)
}

// requiredCarryAbandonVerdict decides what a require_carry swap whose carried
// launch started and whose runtime is gone does next, from what the agent
// recorded past the prefix af carried: nothing that is work — no copy at all,
// a copy that did not grow, or only headers, settings and af's own notice —
// is require_carry's refusal, and the caller goes back to the origin; work, or
// a record af cannot place, is *CarriedConversationGrewError; a prefix af holds
// no record of is a plain error, and the caller launches nothing.
func (i *Instance) requiredCarryAbandonVerdict(account, carriedID string, origin *AccountSwapOrigin) error {
	cannotTell := func(why string) error {
		return &CarriedLaunchUnverifiableError{msg: fmt.Sprintf("account swap for %q launched carried conversation %s under account %q and lost its runtime, and af cannot tell whether it did work there (%s), so it launches nothing — neither resuming it there nor going back to the conversation it left; inspect the session before restoring it",
			i.Title, carriedID, account, why)}
	}
	notWork := &CarryRequiredError{Reason: abandonedCarryReason}
	if err := i.validateAccountSwapPlan(account, "", false, false, false, true, "", false); err != nil {
		return cannotTell(err.Error())
	}
	i.mu.RLock()
	plan := cloneAccountSwapLaunchPlan(i.accountSwapLaunch)
	i.mu.RUnlock()
	if plan.carry == nil {
		if plan.carryFallback == carryTranscriptMissingReason || plan.carryFallback == carryRolloutMissingReason {
			return notWork // no copy in either home: nothing ran there to lose
		}
		return cannotTell(plan.carryFallback)
	}
	path := plan.carry.carriedTranscriptPath()
	if path == "" || plan.carry.dstRoot.base == "" {
		return cannotTell("af keeps no carried-prefix record for " + plan.carry.agent)
	}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return notWork
	} else if err != nil {
		return cannotTell(err.Error())
	}
	var offset int64
	if carriedID != origin.Conversation.ID {
		// Capture followed a Codex fork. A paginated fork of the carried thread
		// holds only what came after the fork point. A fork written whole also
		// holds the parent's turns, and a fork of another fork continues turns
		// this rollout does not hold: af cannot place either fork point.
		if base, err := codexForkBaseThread(path); err != nil || base != origin.Conversation.ID {
			return &CarriedConversationGrewError{ID: carriedID, Account: account, Why: "it forked, and af cannot place the fork point"}
		}
	} else {
		instances := filepath.Join(plan.carry.dstRoot.base, "instances")
		statePath := filepath.Join(instances, handoff.StateFileName)
		snap, stateErr, railsErr := handoff.LoadSnapshot(handoff.NewStore(statePath),
			handoff.NewRailsStore(filepath.Join(instances, handoff.RailsFileName), statePath))
		if err := errors.Join(stateErr, railsErr); err != nil {
			return cannotTell(err.Error())
		}
		boundary, recorded := snap.CarriedBoundary(path)
		if !recorded || boundary == math.MaxInt64 || info.Size() < boundary {
			return cannotTell("the carried prefix of " + path + " is not on record")
		}
		offset = boundary
	}
	if why := carriedTailWork(plan.carry.agent, path, offset); why != "" {
		return &CarriedConversationGrewError{ID: carriedID, Account: account, Why: why}
	}
	return notWork
}
