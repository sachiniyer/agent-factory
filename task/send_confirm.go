package task

import (
	"context"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The confirmation window for an unverified send (#6474). A send whose pane
// evidence was ambiguous — the conservative path withheld its remedy Enter —
// returns sent-unverified, and nothing ever revisited it: deliveries that
// demonstrably landed read as unconfirmed forever. SendConfirmation is the
// revisit. It promotes ONLY on positive evidence bound to this send, and a miss
// claims nothing, so the verdict stays sent-unverified.

var (
	// sendConfirmBudget bounds the re-check and sendConfirmPoll is its interval.
	// Claude, devin and codex need two captures a tick apart to show a turn
	// running, so the budget covers several polls. Package vars so tests can
	// compress them.
	sendConfirmBudget = 6 * time.Second
	sendConfirmPoll   = 500 * time.Millisecond
)

// SendConfirmation is the evidence watch for one send. Begin it BEFORE the
// send; call Confirm after the send reports sent-unverified.
//
// The evidence is the agent's own in-turn chrome appearing after the send began
// (TurnWatch), and it is bound to this send two ways. The pre-send frame seeds
// the watch, so a turn already running when the send started — an agent that
// was busy before our Enter — is excluded: the pane's own clock for it exceeds
// the send's age, and for the agents whose chrome carries no clock the watch
// must see the chrome ABSENT before a present frame counts. And a pane that was
// already showing in-turn chrome, or could not be read, makes the send
// ineligible outright rather than guessed at.
//
// What is deliberately NOT evidence: an empty composer (it is cleared by Esc,
// a user, or a dismissed picker as readily as by a submit), a pane that merely
// changed, and a pane that could not be read.
type SendConfirmation struct {
	target   ReadinessTarget
	agent    string
	sentAt   time.Time
	watch    *TurnWatch
	eligible bool
	// preAt is when the pre-send frame was requested; clockless is set for
	// agents whose chrome carries no elapsed clock to bound a turn's start.
	// Codex keeps it because its older hint generation still needs the armed
	// edge, even though its 0.163.0 Working row carries a clock (#6879).
	preAt     time.Time
	clockless bool
	// seedStale is set when the pre-send frame is too old to arm a clockless
	// watch — the same miss that drops eligibility. Its ARMED state must not
	// leak into the asynchronous re-verification either: a turn beginning
	// between the stale capture and the attempt would pass as this send's
	// (#6592 review). ReverifyWatch rebuilds instead.
	seedStale bool
}

// clocklessSeedSlack bounds how long before the send's attempt instant the
// pre-send frame may have been requested for an agent whose chrome has no
// clock (codex's untimed hint, amp, opencode). Their watch is armed by "chrome
// absent" in that frame, so a turn starting between the frame and the attempt
// would otherwise read as this prompt's; a longer gap (a delayed remote
// preview) makes the send ineligible instead. Var so tests can pin it.
var clocklessSeedSlack = 2 * time.Second

// BeginSendConfirmation captures the pre-send frame. An agent
// with no in-turn signature, an unreadable pane, or a pane already mid-turn
// yields a confirmation that never promotes.
func BeginSendConfirmation(ctx context.Context, target ReadinessTarget) *SendConfirmation {
	sentAt := time.Now()
	c := &SendConfirmation{target: target, sentAt: sentAt}
	agent := target.ResolvedAgent()
	c.agent = agent
	if !turnSignaturedAgent(agent) {
		return c
	}
	before, err := target.PreviewContent(ctx)
	if err != nil || submittedTurnContent(before, agent) {
		return c
	}
	c.watch = NewTurnWatch(agent, sentAt)
	c.watch.Observe(before, sentAt)
	c.eligible = true
	c.preAt = sentAt
	c.clockless = agent != tmux.ProgramClaude && agent != tmux.ProgramDevin
	return c
}

// BindAttempt rebinds the evidence boundary to the send's ACTUAL attempt
// instant, the one the session records. The pre-send capture can lag it (a
// remote preview), and a turn that began in that gap is not this prompt's.
func (c *SendConfirmation) BindAttempt(attemptedAt time.Time) {
	if c == nil || attemptedAt.IsZero() {
		return
	}
	// sentAt tracks the attempt even when no watch was built — the busy-pane and
	// unreadable-pane paths produce one lazily via ReverifyWatch, bound to this
	// same instant (#6590).
	c.sentAt = attemptedAt
	if c.watch == nil {
		return
	}
	if c.clockless && attemptedAt.Sub(c.preAt) > clocklessSeedSlack {
		c.eligible = false
		c.seedStale = true
	}
	c.watch.boundary = attemptedAt
}

// Confirm polls for the bound evidence for up to the confirmation budget and
// reports whether this send's turn began. It returns false on any miss.
func (c *SendConfirmation) Confirm(ctx context.Context) bool {
	if c == nil || !c.eligible {
		return false
	}
	deadline := time.Now().Add(sendConfirmBudget)
	for {
		if ctx.Err() != nil {
			return false
		}
		at := time.Now()
		if content, err := c.target.PreviewContent(ctx); err == nil && c.watch.Observe(content, at) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(sendConfirmPoll):
		}
	}
}

// ReverifyWatch exposes the bound chrome watcher for the daemon's asynchronous
// re-verification feed (#6590): a send that stays unproven past the bounded
// Confirm window — sent-unverified because the pane was already mid-turn at
// the send or the turn simply started after the budget, or could-not-confirm
// because the pane was never observable at all (#6819) — keeps its evidence
// contract alive.
// The daemon feeds the status poll's pane captures into this watch; it fires
// only on the same evidence Confirm applies: for the timed agents a status row
// ticking with its own elapsed inside the send's age, for the others scoped
// chrome seen absent before it is present. A turn that was already running at
// the send can never satisfy either contract, so nothing weaker is promoted.
// Nil for an agent with no in-turn signature — there is nothing to prove.
func (c *SendConfirmation) ReverifyWatch() *TurnWatch {
	if c == nil || !turnSignaturedAgent(c.agent) {
		return nil
	}
	if c.watch != nil && !c.seedStale {
		return c.watch
	}
	// No pre-send frame seeded a watch (the pane was busy or unreadable at the
	// send), or its seed went stale inside the clockless slack: build one bound
	// to the attempt instant anyway. Its empty baseline needs no seed — a
	// pre-boundary turn fails the timed agents' own clock and the scoped
	// agents' absent-before-present contract on its own.
	return NewTurnWatch(c.agent, c.sentAt)
}

// BeginInstanceSendConfirmation is BeginSendConfirmation for a live session.
func BeginInstanceSendConfirmation(ctx context.Context, inst *session.Instance) *SendConfirmation {
	return BeginSendConfirmation(ctx, instanceReadinessTarget{inst: inst})
}

// TurnChromeShown reports whether one captured frame shows the resolved agent
// mid-turn by its own chrome, and whether the agent draws any such chrome at all
// (known). It is the busy answer the pre-send eligibility check uses, exported
// for the daemon's post-reconnect settlement (#8417): a prompt may be judged
// "its turn never began" only from frames of an agent whose turns are visible,
// and only while none of them shows one. A frame that quotes the chrome in prose
// reads busy here, which only ever withholds that judgement.
func TurnChromeShown(content, agent string) (shown, known bool) {
	if !turnSignaturedAgent(agent) {
		return false, false
	}
	return submittedTurnContent(content, agent), true
}
