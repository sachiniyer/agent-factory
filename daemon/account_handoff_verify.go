package daemon

import (
	"context"
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/handoff"
	"github.com/sachiniyer/agent-factory/session"
)

// The verify pass for an engine move (#6776 PR 6): did the session land on the
// new account with its own conversation, and did it take up work there?
//
// Three checks are instant and run at the end of the move, under its locks.
// The fourth waits up to handoffVerifyWait for a turn and runs after the move
// has released every lock: it reads the instance through its own accessors
// only, holding no operation, project or manager lock, so the user's prompt
// and attach are never queued behind it. A kill, an archive, a replaced
// runtime or a daemon shutdown ends that wait at once as not verified, with no
// move-failed row and no backoff, because the operator ended it.

var (
	// handoffVerifyWait bounds the check that waits for a turn.
	handoffVerifyWait = 2 * time.Minute
	// handoffVerifyPoll is how often that check samples the session.
	handoffVerifyPoll = 2 * time.Second
	// handoffVerifyBadFor is how long a bad state must hold, sample after
	// sample, before it fails the move: right after the swap the poll can
	// still see the old wall in the resumed history, or a pane mid-start
	// (#8758 review).
	handoffVerifyBadFor = 30 * time.Second
	// handoffVerifyGrowthEvery spaces the transcript reads of the wait.
	handoffVerifyGrowthEvery = 10 * time.Second
)

// Reason codes of a move-failed row the verify pass writes.
const (
	verifyPendingSwap = "verify-pending-swap"
	verifyNotCarried  = "verify-not-carried"
	verifyTranscript  = "verify-transcript"
	verifyNoTurn      = "verify-no-turn"
	verifyDialog      = "verify-dialog"
)

// handoffVerifyError is a move that did not verify. It classifies like any
// failure of a started move: halt, or backoff under on_failure = "skip".
type handoffVerifyError struct{ code, detail string }

func (e *handoffVerifyError) Error() string {
	return fmt.Sprintf("the move did not verify (%s): %s", e.code, e.detail)
}

// handoffVerifyOutcome is how the waiting check ended.
type handoffVerifyOutcome int

const (
	handoffVerified handoffVerifyOutcome = iota
	handoffVerifyFailed
	handoffVerifyEnded // the operator or the daemon ended the wait
)

// verifyHandoffMove runs the instant checks of a performed engine move and,
// when they hold, starts the waiting check on its own goroutine. The checks
// follow the outcome the move itself stated: a carried conversation, or a
// fresh start the session's policy allows (require_carry = false).
//
// The goroutine is not joined at shutdown: a verdict reached just as the
// drain starts can still write its row and rails record. Both are atomic file
// writes, so the worst case is a record written during shutdown.
func (m *Manager) verifyHandoffMove(repoID string, instance *session.Instance, swap *autoAccountSwap, conv session.HandoffConversation) {
	result := handoffMoveResult{conversation: "carried"}
	if !conv.Carried {
		result = handoffMoveResult{conversation: "fresh", carry: session.CarryFailureCode(conv.CarryFailure)}
	}
	if failure := handoffInstantChecks(instance, swap, conv, m.handoffPolicy(instance).RequireCarry); failure != nil {
		m.finishHandoffVerify(repoID, instance, swap, result, failure)
		return
	}
	probe := handoffTurnProbe{
		gen:  agentTabGen(instance),
		held: func() bool { return handoffDialogHeld(instance) },
	}
	if conv.Carried {
		probe.grew = func() bool {
			_, grew := instance.CarriedTranscriptHolds(swap.previousAccount, swap.to, swap.previousConversation.ID)
			return grew
		}
	}
	go func() {
		outcome, failure := m.awaitHandoffTurn(m.advisoryContext(), instance, probe)
		m.settleHandoffWait(repoID, instance, swap, result, outcome, failure)
	}()
}

// handoffMoveResult is what a move did with its conversation, as the moved
// row reports it: carried, or fresh with the carry failure's code.
type handoffMoveResult struct {
	conversation string
	carry        string
}

// settleHandoffWait records how the waiting check ended. A wait the operator
// or the daemon ended writes no row and touches no rails: it is only logged.
func (m *Manager) settleHandoffWait(repoID string, instance *session.Instance, swap *autoAccountSwap, result handoffMoveResult, outcome handoffVerifyOutcome, failure *handoffVerifyError) {
	if outcome == handoffVerifyEnded {
		m.warn().Printf("account-handoff: %q's move was not verified: %s", instance.Title, failure.detail)
		return
	}
	m.finishHandoffVerify(repoID, instance, swap, result, failure)
}

// handoffInstantChecks are the checks that need no wait: the pending swap is
// cleared and, for a move that says it carried its conversation, the agent tab
// resumed that conversation and the new account's copy of it starts with every
// byte of the old account's. A fresh start passes when the policy allows one
// (require_carry = false) and fails when it requires the carry (#8758 review).
func handoffInstantChecks(instance *session.Instance, swap *autoAccountSwap, conv session.HandoffConversation, requireCarry bool) *handoffVerifyError {
	if instance.ToInstanceData().PendingAccountSwap != nil {
		return &handoffVerifyError{verifyPendingSwap, "the account swap is still pending"}
	}
	if !conv.Carried {
		if requireCarry {
			return &handoffVerifyError{verifyNotCarried, "the move started a fresh conversation where require_carry needs the old one"}
		}
		return nil
	}
	id := swap.previousConversation.ID
	tabs := instance.TabsData()
	if id == "" || len(tabs) == 0 || tabs[0].Conversation == nil ||
		tabs[0].Conversation.ID != id || tabs[0].Conversation.CaptureKind != session.ConversationCaptureCarried {
		return &handoffVerifyError{verifyNotCarried, "the agent tab did not resume the carried conversation"}
	}
	if reason, _ := instance.CarriedTranscriptHolds(swap.previousAccount, swap.to, id); reason != "" {
		return &handoffVerifyError{verifyTranscript, reason}
	}
	return nil
}

// agentTabGen names the agent tab's runtime incarnation.
func agentTabGen(instance *session.Instance) string {
	if tabs := instance.TabsData(); len(tabs) > 0 {
		return tabs[0].Gen
	}
	return ""
}

// handoffDialogHeld reports that the pane waits on a screen af will not
// answer: a settled hold of the launch-dialog gate (a login, theme or trust
// screen, an MCP or hooks review), or the dialog-hold attention request the
// daemon raised for a gate that runs elsewhere.
func handoffDialogHeld(instance *session.Instance) bool {
	if instance.DialogHold() != nil {
		return true
	}
	a := instance.Attention()
	return a != nil && a.Origin == session.AttentionOriginDialogHold
}

// handoffTurnProbe is what the waiting check reads besides liveness: the
// agent tab's incarnation, whether a dialog holds the pane, and whether the
// new account's copy of the carried conversation grew. grew is nil for a
// fresh start, which has no carried copy: a working sample is its turn.
type handoffTurnProbe struct {
	gen  string
	held func() bool
	grew func() bool
}

// awaitHandoffTurn waits up to handoffVerifyWait for evidence that the moved
// session works on the new account: a working or ready pane, held by no
// dialog, whose copy of the conversation grew past the carried bytes. Every
// resume delivers a prompt, so a session that worked has written its turn;
// a pane that only reads as ready (a login screen af cannot read) has not.
// A dialog hold fails the move at once, since the gate reports one only once
// it has settled. A limit or a missing agent fails it only once it has held
// for handoffVerifyBadFor. It takes no lock; see the file comment.
func (m *Manager) awaitHandoffTurn(ctx context.Context, instance *session.Instance, probe handoffTurnProbe) (handoffVerifyOutcome, *handoffVerifyError) {
	deadline := time.NewTimer(handoffVerifyWait)
	defer deadline.Stop()
	poll := time.NewTicker(handoffVerifyPoll)
	defer poll.Stop()
	var badSince, lastGrowth time.Time
	var bad *handoffVerifyError
	for {
		switch {
		case instance.UserKilled() || instance.IsTearingDown():
			return handoffVerifyEnded, &handoffVerifyError{verifyNoTurn, "the session was killed or archived during verification"}
		case instance.IsArchived():
			return handoffVerifyEnded, &handoffVerifyError{verifyNoTurn, "the session was archived during verification"}
		case agentTabGen(instance) != probe.gen:
			return handoffVerifyEnded, &handoffVerifyError{verifyNoTurn, "the agent was restarted during verification"}
		case probe.held():
			return handoffVerifyFailed, &handoffVerifyError{verifyDialog, "the new account's agent waits on a login, setup or trust screen"}
		}
		now := time.Now()
		switch instance.GetLiveness() {
		case session.LiveRunning, session.LiveReady:
			badSince, bad = time.Time{}, nil
			if probe.grew == nil {
				if instance.GetLiveness() == session.LiveRunning {
					return handoffVerified, nil
				}
			} else if now.Sub(lastGrowth) >= handoffVerifyGrowthEvery {
				lastGrowth = now
				if probe.grew() {
					return handoffVerified, nil
				}
			}
		case session.LiveLimitReached:
			bad = &handoffVerifyError{verifyNoTurn, "the session hit a usage limit on the new account"}
		default:
			bad = &handoffVerifyError{verifyNoTurn, "the session's agent is not running on the new account"}
		}
		if bad != nil {
			if badSince.IsZero() {
				badSince = now
			}
			if now.Sub(badSince) >= handoffVerifyBadFor {
				return handoffVerifyFailed, bad
			}
		}
		select {
		case <-ctx.Done():
			return handoffVerifyEnded, &handoffVerifyError{verifyNoTurn, "the daemon stopped during verification"}
		case <-deadline.C:
			if bad == nil && probe.grew != nil && probe.grew() {
				return handoffVerified, nil
			}
			if bad == nil {
				bad = &handoffVerifyError{verifyNoTurn, "the new account ran no turn in the carried conversation"}
			}
			return handoffVerifyFailed, bad
		case <-poll.C:
		}
	}
}

// finishHandoffVerify writes the move's result rows: moved and goal-not-copied
// when it verified, move-failed otherwise, which also goes to the rails as a
// failure of a started move.
func (m *Manager) finishHandoffVerify(repoID string, instance *session.Instance, swap *autoAccountSwap, result handoffMoveResult, failure *handoffVerifyError) {
	row := func(kind handoff.EventKind, reason string) handoff.EventRow {
		return handoff.EventRow{
			TS: nowFunc(), Kind: kind, SessionKey: stableSessionKey(repoID, instance), Agent: swap.agent,
			Title: instance.Title, From: swap.previousAccount, To: swap.to, ReasonCode: reason, Mode: "live",
		}
	}
	moved := row(handoff.EventMoved, "verified")
	moved.Params = map[string]string{"conversation": result.conversation}
	if result.carry != "" {
		moved.Params["carry"] = result.carry
	}
	rows := []handoff.EventRow{moved, row(handoff.EventGoalNotCopied, "goal-copy-unsupported")}
	if failure != nil {
		rows = []handoff.EventRow{row(handoff.EventMoveFailed, failure.code)}
		m.recordHandoffMoveOutcome(repoID, instance, failure, true)
	}
	log, err := handoff.DefaultEventLog()
	if err == nil {
		err = log.Append(rows)
	}
	if err != nil {
		m.warn().Printf("account-handoff: write the result of %q's move: %v", instance.Title, err)
	}
}
