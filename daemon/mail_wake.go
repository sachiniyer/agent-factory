package daemon

// Wake-on-mail (#8235): ordinary agent mail wakes its recipient through the
// task-mail pump (mail_pump.go), on by default. The pump already types one
// fixed line covering all of a recipient's unhandled mail, only into an idle
// session whose composer it can read, and marks what it announced. This file
// adds which agent mail counts and when:
//
//   - Direct mail of type message, question, answer, done, failed or blocked
//     to one session. Never status, never a group send, never mail the
//     recipient sent itself, never a message sent with --no-wake.
//   - Only to a session whose composer the pump can read and that can read
//     its mail (mailWakeReachable: this machine, or a sandbox whose
//     agent-server serves composer frames and that has a live af callback),
//     whose agent the pump can provably wake (task.MailNudgeProven). A
//     paused sandbox is never resumed for it. Always under the STRICT composer
//     rule, never the default task mail's cursor-at-start rule: before
//     wake-on-mail agent mail typed nothing, so it must never land in front
//     of a person's draft (Claude's dim suggestion text already reads as
//     empty since #8822). Mail to any other session waits for its check.
//   - A quiet window: nothing until the newest such mail is
//     agentMailQuietWindow old, so a burst becomes one line.
//   - An age limit: mail older than agentMailMaxAge never wakes anyone, so
//     an upgrade or a long daemon outage does not wake every idle session
//     for mail that is days old.
//   - A backlog limit: a recipient with more than agentMailMaxBacklog
//     unhandled messages is never woken for agent mail. It evidently does
//     not read with af mail check (af mail list marks nothing handled), and
//     the line would send it to a check that returns every unread body.
//   - At most one agent-mail nudge per recipient per agentMailNudgeEvery.
//     done, failed and blocked skip that limit, not the quiet window, and
//     only once per recipient per limit, so two sessions answering done to
//     each other cannot loop.
//   - A due nudge that is held (a draft, a busy agent) is tried again after
//     agentMailRetryEvery, so a waiting recipient does not cost a composer
//     read on every tick; the owed check leaves it out until then.
//
// Agent mail raises no needs-you request, and its holds are not logged: only
// task mail does either.

import (
	"time"

	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// agentMailQuietWindow and agentMailNudgeEvery are wake-on-mail's two timers;
// agentMailMaxAge and agentMailMaxBacklog are its two limits.
var (
	agentMailQuietWindow = 60 * time.Second
	agentMailNudgeEvery  = 10 * time.Minute
	agentMailMaxAge      = time.Hour
	agentMailMaxBacklog  = 50
)

// agentMailFresh reports whether mail created at created is young enough to
// wake anyone at now: at most agentMailMaxAge old.
func agentMailFresh(created, now time.Time) bool {
	return !created.Before(now.Add(-agentMailMaxAge))
}

// agentMailWakeTypes are the message types that wake a recipient.
var agentMailWakeTypes = map[mail.Type]bool{
	mail.TypeMessage:  true,
	mail.TypeQuestion: true,
	mail.TypeAnswer:   true,
	mail.TypeDone:     true,
	mail.TypeFailed:   true,
	mail.TypeBlocked:  true,
}

// agentMailUrgentTypes end or stall a piece of work, so they may skip the
// per-recipient limit (not the quiet window) — once per recipient per limit,
// so two sessions answering done to each other cannot loop.
var agentMailUrgentTypes = map[mail.Type]bool{
	mail.TypeDone:    true,
	mail.TypeFailed:  true,
	mail.TypeBlocked: true,
}

// isWakeableAgentMail reports whether msg may wake recipient: agent mail (not
// task mail, which has its own rules) sent straight to it by someone else, of
// a waking type, without --no-wake.
func isWakeableAgentMail(msg *mail.Message, recipient string) bool {
	return !isTaskMail(*msg) && !msg.NoWake && msg.To == recipient &&
		msg.From != recipient && agentMailWakeTypes[msg.Type]
}

// agentMailWakeCandidate is the cheap half of agentMailWakeTarget, for the
// owed check on every tick: a session whose composer af can read (on this
// machine, or a sandbox that advertises composer frames) running an agent
// whose nudge is proven. No network call and no callback lookup.
func agentMailWakeCandidate(inst *session.Instance) bool {
	return inst != nil && mailAddressableTitle(inst.Title) &&
		composerReadable(inst) && task.MailNudgeProven(inst.CurrentAgentName())
}

// agentMailWakeTarget reports whether inst is a session agent mail may wake:
// a candidate that can read its mail (mailWakeReachable) and whose relaunch
// would start the same agent, exactly as the task-mail default resolves it.
func (m *Manager) agentMailWakeTarget(inst *session.Instance) bool {
	return agentMailWakeCandidate(inst) && m.mailWakeReachable(inst) &&
		launchAgent(inst.Path, inst.Program) == inst.CurrentAgentName()
}

// composerReadable reports whether the pump can read inst's composer with its
// cursor: a session on this machine, or a sandbox whose agent-server
// advertises composer frames (#8235). Anything else reads as "cannot tell".
func composerReadable(inst *session.Instance) bool {
	return inst.Capabilities().Workspace != session.WorkspaceRemote || composerFrameAdvertised(inst)
}

// composerFrameAdvertised is Instance.ComposerFrameAdvertised, a var so tests
// can stand in for a sandbox's /v1/health advertisement.
var composerFrameAdvertised = (*session.Instance).ComposerFrameAdvertised

// mailWakeReachable is the one test agent mail and the task-mail default share
// for where af may store mail and nudge: the composer is readable
// (composerReadable) and the session can run af mail check against this
// daemon (taskMailUnreadable). A local session always can.
func (m *Manager) mailWakeReachable(inst *session.Instance) bool {
	return composerReadable(inst) && m.taskMailUnreadable(inst) == ""
}

// agentMailWakeState is one recipient's wake-on-mail timing.
type agentMailWakeState struct {
	nudgedAt time.Time // last nudge that announced agent mail
	urgentAt time.Time // last nudge only an urgent type allowed
	retryAt  time.Time // a due nudge was held; not tried again before this
}

// agentMailRetryEvery is how long a recipient whose due nudge was held (its
// composer, a busy agent, an unprovable agent) waits before the next try, so
// it does not cost a composer read on every tick.
var agentMailRetryEvery = 30 * time.Second

// limitOpen reports whether the per-recipient limit lets an ordinary nudge
// through at now.
func (st agentMailWakeState) limitOpen(now time.Time) bool {
	return st.nudgedAt.IsZero() || now.Sub(st.nudgedAt) >= agentMailNudgeEvery
}

// urgentOpen reports whether an urgent type may still bypass the limit at
// now: at most once per recipient per agentMailNudgeEvery.
func (st agentMailWakeState) urgentOpen(now time.Time) bool {
	return st.urgentAt.IsZero() || now.Sub(st.urgentAt) >= agentMailNudgeEvery
}

// agentMailDueAt reports whether pending, a recipient's un-nudged wakeable
// agent mail, may be nudged at now, and whether only the urgent bypass lets
// it through. The newest message must be past the quiet window, any held
// retry must have come round, and then either the limit is open, or pending
// holds done, failed or blocked and the recipient's urgent bypass is unused.
func agentMailDueAt(pending []mail.Message, st agentMailWakeState, now time.Time) (due, urgentBypass bool) {
	if len(pending) == 0 || now.Before(st.retryAt) {
		return false, false
	}
	urgent := false
	for _, msg := range pending {
		if now.Sub(msg.CreatedAt) < agentMailQuietWindow {
			return false, false
		}
		urgent = urgent || agentMailUrgentTypes[msg.Type]
	}
	if st.limitOpen(now) {
		return true, false
	}
	if urgent && st.urgentOpen(now) {
		return true, true
	}
	return false, false
}

// agentMailState is key's wake-on-mail state.
func (m *Manager) agentMailState(key string) agentMailWakeState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.agentMailWake[key]
}

// updateAgentMailState applies change to key's wake-on-mail state.
func (m *Manager) updateAgentMailState(key string, change func(*agentMailWakeState)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.agentMailWake == nil {
		m.agentMailWake = map[string]agentMailWakeState{}
	}
	st := m.agentMailWake[key]
	change(&st)
	m.agentMailWake[key] = st
}

// noteAgentMailNudge records a nudge that announced agent mail to key;
// urgentBypass says only the urgent bypass let it through.
func (m *Manager) noteAgentMailNudge(key string, at time.Time, urgentBypass bool) {
	m.updateAgentMailState(key, func(st *agentMailWakeState) {
		st.nudgedAt, st.retryAt = at, time.Time{}
		if urgentBypass {
			st.urgentAt = at
		}
	})
}

// holdAgentMailNudge defers key's next try of a due nudge that was held.
func (m *Manager) holdAgentMailNudge(key string, now time.Time) {
	m.updateAgentMailState(key, func(st *agentMailWakeState) { st.retryAt = now.Add(agentMailRetryEvery) })
}

// agentMailWakeOwed reports whether a pump pass is owed for agent mail: some
// session agent mail may wake holds un-nudged wakeable mail that the pass
// would nudge now. That is mail inside the age limit, to a recipient within
// the backlog limit, whose newest such message is past the quiet window,
// whose held retry has come round, and whose limit is open (or the mail is
// urgent and its bypass unused). Anything else would only cost a pass on
// every tick for mail the pass leaves alone. The timing state is copied
// under m.mu before any store lock is taken, so the two never nest.
func (m *Manager) agentMailWakeOwed(boxes map[string]*mailBox, now time.Time) bool {
	type target struct {
		repoID string
		inst   *session.Instance
		state  agentMailWakeState
	}
	var insts []target
	m.mu.Lock()
	for key, inst := range m.instances {
		repoID, _ := splitDaemonInstanceKey(key)
		insts = append(insts, target{repoID, inst, m.agentMailWake[key]})
	}
	m.mu.Unlock()
	targets := map[string]map[string]bool{}
	states := map[string]map[string]agentMailWakeState{}
	for _, tg := range insts {
		if !agentMailWakeCandidate(tg.inst) || now.Before(tg.state.retryAt) {
			continue
		}
		if targets[tg.repoID] == nil {
			targets[tg.repoID] = map[string]bool{}
			states[tg.repoID] = map[string]agentMailWakeState{}
		}
		targets[tg.repoID][tg.inst.Title] = true
		states[tg.repoID][tg.inst.Title] = tg.state
	}
	for repoID, titles := range targets {
		box := boxes[repoID]
		if box == nil {
			continue
		}
		// The walk runs newest first, so a recipient's first wakeable
		// message is its newest: inside the quiet window, the recipient
		// waits whatever older mail it holds.
		seen, quiet := map[string]bool{}, map[string]bool{}
		st := states[repoID]
		if box.store.AnyUnnudgedDirect(titles, now.Add(-agentMailMaxAge), agentMailMaxBacklog, func(msg *mail.Message) bool {
			r := msg.To
			if quiet[r] || !isWakeableAgentMail(msg, r) {
				return false
			}
			if !seen[r] {
				seen[r] = true
				if now.Sub(msg.CreatedAt) < agentMailQuietWindow {
					quiet[r] = true
					return false
				}
			}
			return st[r].limitOpen(now) || (agentMailUrgentTypes[msg.Type] && st[r].urgentOpen(now))
		}) {
			return true
		}
	}
	return false
}
