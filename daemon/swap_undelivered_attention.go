package daemon

import (
	"fmt"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/session"
)

// The undelivered-handoff notice (#8999). A committed account swap whose new
// agent has not taken its continue message can sit on a row that reads ready
// with nothing telling the user: the scheduler may have stopped retrying (an
// ambiguous verdict, or a readiness failure that fenced the row), and on a
// live row no retry budget ends in a visible failure. This raises one owned
// attention request for it, on the poll, through the same write path the
// held-dialog notice uses.
//
// What keeps it to one notice is on the swap record itself
// (UndeliveredNoticeRaised), so it is durable across a daemon restart and goes
// away with the swap. A dismissed notice is therefore never raised again for
// the same swap. The request carries AttentionOriginSwapUndelivered, and only a
// request with that marker is ever cleared here.

// swapUndeliveredNoticeAfter is the least time after the new agent started
// that a committed swap may go without delivering its message before the
// notice goes up. It is a floor, not a deadline: af's own delivery attempt
// holds the session's op lock, which the notice only ever TryLocks, so the
// notice goes up at least this long after the start and only once that
// attempt has ended. A slow but healthy handoff is never flagged mid-attempt.
const swapUndeliveredNoticeAfter = 90 * time.Second

type swapUndeliveredAction int

const (
	swapUndeliveredNone swapUndeliveredAction = iota
	swapUndeliveredRaise
	swapUndeliveredClear
)

// swapUndeliveredDecide is the whole decision as a pure function. swap and
// pending are the row's committed, undelivered swap (pending false for none),
// limited whether the row waits at a usage limit, live whether the row can
// take attention at all (Ready or Running), attention the request on the row.
func swapUndeliveredDecide(swap session.UndeliveredAccountSwap, pending, limited, live bool, attention *session.Attention, now time.Time) swapUndeliveredAction {
	if !live {
		// Lost, Dead, Archived or at a wall: attention is refused there, and a
		// stopped row drops any request it had. Nothing to do.
		return swapUndeliveredNone
	}
	owned := attention != nil && attention.Origin == session.AttentionOriginSwapUndelivered
	// The swap ended (delivered, retired, replaced by another) or it waits at a
	// usage limit, which the row already shows: a notice of ours comes down.
	// A new swap carries no raised mark, so a notice left from an earlier one
	// is stale too.
	if !pending || limited || (owned && !swap.NoticeRaised) {
		if owned {
			return swapUndeliveredClear
		}
		return swapUndeliveredNone
	}
	if swap.NoticeRaised || attention != nil || now.Sub(swap.StartedAt) < swapUndeliveredNoticeAfter {
		// Raised once already (and maybe dismissed), someone else's request on
		// the row — it goes up once the row is free — or not yet due.
		return swapUndeliveredNone
	}
	return swapUndeliveredRaise
}

// swapUndeliveredReason is the notice's text: what is wrong and what to do,
// naming both accounts. Marking the message delivered is offered only for an
// ambiguous verdict, the only one af accepts that attestation for: with no
// attempt recorded, or the message seen absent, the resend is the way out.
func swapUndeliveredReason(title, agent string, swap session.UndeliveredAccountSwap) string {
	retry := shellsuggest.PositionalCommand("af", []string{"sessions", "handoff", "--account", swap.To}, title)
	head := fmt.Sprintf("The switch from %s to %s has not finished: the new agent started but af could not give it the message to continue.",
		accountSwapIdentity(agent, swap.From), accountSwapIdentity(agent, swap.To))
	if swap.DeliveryAmbiguous() {
		delivered := shellsuggest.PositionalCommand("af", []string{"sessions", "retry-limit", "--delivered"}, title)
		return fmt.Sprintf("%s Look at the session's screen. If the agent has already picked up, run `%s`; if not, run `%s` to finish the switch.", head, delivered, retry)
	}
	return fmt.Sprintf("%s Look at the session's screen, then run `%s` to finish the switch.", head, retry)
}

// swapUndeliveredLive reports whether the row can take attention.
func swapUndeliveredLive(instance *session.Instance) bool {
	live := instance.GetLiveness()
	return live == session.LiveReady || live == session.LiveRunning
}

// noteSwapUndelivered runs on every poll of a row. It is cheap when the row
// has no pending swap and no request of ours. Writes take the op lock and the
// repo start lock with TryLock, as every poll-side attention write does, so a
// handoff in flight defers it to a later poll.
func (m *Manager) noteSwapUndelivered(repoID string, instance *session.Instance) {
	attention := instance.Attention()
	_, _, pending := instance.PendingAccountSwap()
	if !pending && (attention == nil || attention.Origin != session.AttentionOriginSwapUndelivered) {
		return
	}
	now := nowFunc()
	swap, undelivered := instance.PendingUndeliveredAccountSwap(now)
	action := swapUndeliveredDecide(swap, undelivered, instance.LimitReached(), swapUndeliveredLive(instance), attention, now)
	if action == swapUndeliveredNone {
		return
	}
	opLock := m.opLockFor(daemonInstanceKey(repoID, instance.Title))
	if !opLock.TryLock() {
		return
	}
	defer opLock.Unlock()
	repoStartLock := m.startLockForRepo(repoID)
	if !repoStartLock.TryLock() {
		return
	}
	defer repoStartLock.Unlock()
	if cur, err := m.trackedUnderOpLock(repoID, instance); err != nil || cur != instance {
		return
	}
	// Decide again under the locks: a handoff or a dismissal may have landed.
	now = nowFunc()
	attention = instance.Attention()
	swap, undelivered = instance.PendingUndeliveredAccountSwap(now)
	switch swapUndeliveredDecide(swap, undelivered, instance.LimitReached(), swapUndeliveredLive(instance), attention, now) {
	case swapUndeliveredRaise:
		m.raiseSwapUndeliveredLocked(repoID, instance, swap)
	case swapUndeliveredClear:
		m.clearSwapUndeliveredLocked(repoID, instance, attention.SetAt)
	}
}

func (m *Manager) raiseSwapUndeliveredLocked(repoID string, instance *session.Instance, swap session.UndeliveredAccountSwap) {
	agent := strings.TrimSpace(swap.AccountAgent)
	if agent == "" {
		agent = instance.ResolvedAgent()
	}
	undo, err := instance.SetOwnedAttention(swapUndeliveredReason(instance.Title, agent, swap), session.AttentionOriginSwapUndelivered, nowFunc())
	if err != nil {
		return // not a live, attention-eligible row; a later poll looks again
	}
	instance.SetAccountSwapUndeliveredNoticeRaised(swap.From, swap.To, true)
	if !m.persistSwapUndelivered(repoID, instance) {
		instance.RestoreAttention(undo)
		instance.SetAccountSwapUndeliveredNoticeRaised(swap.From, swap.To, false)
		return
	}
	m.warn().Printf("session %q: account switch to %s has not delivered its message %s after its new agent started; raised a notice",
		instance.Title, accountSwapIdentity(agent, swap.To), swapUndeliveredNoticeAfter)
}

func (m *Manager) clearSwapUndeliveredLocked(repoID string, instance *session.Instance, setAt time.Time) {
	undo, cleared := instance.ClearAttention(setAt)
	if !cleared {
		return
	}
	if !m.persistSwapUndelivered(repoID, instance) {
		instance.RestoreAttention(undo)
	}
}

// persistSwapUndelivered writes the row and publishes it, under the repo
// row-write lock as the held-dialog notice does (#5571 W11).
func (m *Manager) persistSwapUndelivered(repoID string, instance *session.Instance) bool {
	rowLock := m.rowWriteLockForRepo(repoID)
	rowLock.Lock()
	data := instance.ToInstanceData()
	err := persistInstanceData(repoID, data)
	rowLock.Unlock()
	if err != nil {
		m.warn().Printf("session %q: could not persist the undelivered-handoff notice: %v", instance.Title, err)
		return false
	}
	m.publishEvent(agentproto.EventSessionUpdated, data)
	return true
}
