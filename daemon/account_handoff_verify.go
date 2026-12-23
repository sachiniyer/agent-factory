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
)

// Reason codes of a move-failed row the verify pass writes.
const (
	verifyPendingSwap = "verify-pending-swap"
	verifyNotCarried  = "verify-not-carried"
	verifyTranscript  = "verify-transcript"
	verifyNoTurn      = "verify-no-turn"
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
// when they hold, starts the waiting check on its own goroutine.
func (m *Manager) verifyHandoffMove(repoID string, instance *session.Instance, swap *autoAccountSwap, conv session.HandoffConversation) {
	if failure := handoffInstantChecks(instance, swap, conv); failure != nil {
		m.finishHandoffVerify(repoID, instance, swap, failure)
		return
	}
	gen := agentTabGen(instance)
	go func() {
		outcome, failure := m.awaitHandoffTurn(m.advisoryContext(), instance, gen)
		m.settleHandoffWait(repoID, instance, swap, outcome, failure)
	}()
}

// settleHandoffWait records how the waiting check ended. A wait the operator
// or the daemon ended writes no row and touches no rails: it is only logged.
func (m *Manager) settleHandoffWait(repoID string, instance *session.Instance, swap *autoAccountSwap, outcome handoffVerifyOutcome, failure *handoffVerifyError) {
	if outcome == handoffVerifyEnded {
		m.warn().Printf("account-handoff: %q's move was not verified: %s", instance.Title, failure.detail)
		return
	}
	m.finishHandoffVerify(repoID, instance, swap, failure)
}

// handoffInstantChecks are the three checks that need no wait: the pending
// swap is cleared, the agent tab resumed the carried conversation, and the new
// account's copy of it starts with every byte of the old account's.
func handoffInstantChecks(instance *session.Instance, swap *autoAccountSwap, conv session.HandoffConversation) *handoffVerifyError {
	if instance.ToInstanceData().PendingAccountSwap != nil {
		return &handoffVerifyError{verifyPendingSwap, "the account swap is still pending"}
	}
	id := swap.previousConversation.ID
	tabs := instance.TabsData()
	if !conv.Carried || id == "" || len(tabs) == 0 || tabs[0].Conversation == nil ||
		tabs[0].Conversation.ID != id || tabs[0].Conversation.CaptureKind != session.ConversationCaptureCarried {
		return &handoffVerifyError{verifyNotCarried, "the agent tab did not resume the carried conversation"}
	}
	if reason := instance.CarriedTranscriptHolds(swap.previousAccount, swap.to, id); reason != "" {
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

// awaitHandoffTurn waits up to handoffVerifyWait for the moved session to take
// up work: a working sample verifies at once, and a session that stays ready
// for the whole wait verifies at its end. Any other state fails the move. It
// takes no lock; see the file comment.
func (m *Manager) awaitHandoffTurn(ctx context.Context, instance *session.Instance, gen string) (handoffVerifyOutcome, *handoffVerifyError) {
	deadline := time.NewTimer(handoffVerifyWait)
	defer deadline.Stop()
	poll := time.NewTicker(handoffVerifyPoll)
	defer poll.Stop()
	for {
		switch {
		case instance.UserKilled() || instance.IsTearingDown():
			return handoffVerifyEnded, &handoffVerifyError{verifyNoTurn, "the session was killed or archived during verification"}
		case instance.IsArchived():
			return handoffVerifyEnded, &handoffVerifyError{verifyNoTurn, "the session was archived during verification"}
		case agentTabGen(instance) != gen:
			return handoffVerifyEnded, &handoffVerifyError{verifyNoTurn, "the agent was restarted during verification"}
		}
		switch instance.GetLiveness() {
		case session.LiveRunning:
			return handoffVerified, nil
		case session.LiveReady:
		case session.LiveLimitReached:
			return handoffVerifyFailed, &handoffVerifyError{verifyNoTurn, "the session hit a usage limit on the new account"}
		default:
			return handoffVerifyFailed, &handoffVerifyError{verifyNoTurn, "the session's agent is not running on the new account"}
		}
		select {
		case <-ctx.Done():
			return handoffVerifyEnded, &handoffVerifyError{verifyNoTurn, "the daemon stopped during verification"}
		case <-deadline.C:
			return handoffVerified, nil // ready for the whole wait
		case <-poll.C:
		}
	}
}

// finishHandoffVerify writes the move's result rows: moved and goal-not-copied
// when it verified, move-failed otherwise, which also goes to the rails as a
// failure of a started move.
func (m *Manager) finishHandoffVerify(repoID string, instance *session.Instance, swap *autoAccountSwap, failure *handoffVerifyError) {
	row := func(kind handoff.EventKind, reason string) handoff.EventRow {
		return handoff.EventRow{
			TS: nowFunc(), Kind: kind, SessionKey: stableSessionKey(repoID, instance), Agent: swap.agent,
			Title: instance.Title, From: swap.previousAccount, To: swap.to, ReasonCode: reason, Mode: "live",
		}
	}
	rows := []handoff.EventRow{row(handoff.EventMoved, "verified"), row(handoff.EventGoalNotCopied, "goal-copy-unsupported")}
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
