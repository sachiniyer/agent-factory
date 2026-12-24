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
//   - Only to a session on this machine whose agent the pump can provably
//     wake (task.MailNudgeProven), under the default composer rule of #8685.
//     Mail to any other session waits for its af mail check, as before.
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
//     done, failed and blocked skip that limit, not the quiet window.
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

// agentMailUrgentTypes end or stall a piece of work, so they skip the
// per-recipient limit (not the quiet window).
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
// owed check on every tick: on this machine and running an agent whose nudge
// is proven.
func agentMailWakeCandidate(inst *session.Instance) bool {
	return inst != nil && mailAddressableTitle(inst.Title) &&
		inst.Capabilities().Workspace != session.WorkspaceRemote &&
		task.MailNudgeProven(inst.CurrentAgentName())
}

// agentMailWakeTarget reports whether inst is a session agent mail may wake:
// a candidate whose relaunch would start the same agent, exactly as the
// task-mail default resolves it.
func agentMailWakeTarget(inst *session.Instance) bool {
	return agentMailWakeCandidate(inst) && launchAgent(inst.Path, inst.Program) == inst.CurrentAgentName()
}

// agentMailDue reports whether pending, the recipient's un-nudged wakeable
// agent mail, may be nudged now: its newest message is past the quiet window,
// and the recipient's last agent-mail nudge is past the limit unless pending
// holds done, failed or blocked.
func (m *Manager) agentMailDue(key string, pending []mail.Message, now time.Time) bool {
	if len(pending) == 0 {
		return false
	}
	urgent := false
	for _, msg := range pending {
		if now.Sub(msg.CreatedAt) < agentMailQuietWindow {
			return false
		}
		urgent = urgent || agentMailUrgentTypes[msg.Type]
	}
	if urgent {
		return true
	}
	m.mu.Lock()
	last := m.agentMailNudgedAt[key]
	m.mu.Unlock()
	return last.IsZero() || now.Sub(last) >= agentMailNudgeEvery
}

// noteAgentMailNudge records a nudge that announced agent mail to key.
func (m *Manager) noteAgentMailNudge(key string, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.agentMailNudgedAt == nil {
		m.agentMailNudgedAt = map[string]time.Time{}
	}
	m.agentMailNudgedAt[key] = at
}

// agentMailWakeOwed reports whether some session agent mail may wake holds
// un-nudged wakeable mail inside the age limit, with no more than the backlog
// limit unhandled, so a pump pass is owed. Mail the pass would not nudge never
// makes one owed: it would only rescan every tick.
func (m *Manager) agentMailWakeOwed(boxes map[string]*mailBox, now time.Time) bool {
	type target struct {
		repoID string
		inst   *session.Instance
	}
	var insts []target
	m.mu.Lock()
	for key, inst := range m.instances {
		repoID, _ := splitDaemonInstanceKey(key)
		insts = append(insts, target{repoID, inst})
	}
	m.mu.Unlock()
	targets := map[string]map[string]bool{}
	for _, tg := range insts {
		if !agentMailWakeCandidate(tg.inst) {
			continue
		}
		if targets[tg.repoID] == nil {
			targets[tg.repoID] = map[string]bool{}
		}
		targets[tg.repoID][tg.inst.Title] = true
	}
	for repoID, titles := range targets {
		box := boxes[repoID]
		if box == nil {
			continue
		}
		if box.store.AnyUnnudgedDirect(titles, now.Add(-agentMailMaxAge), agentMailMaxBacklog, func(msg *mail.Message) bool {
			return isWakeableAgentMail(msg, msg.To)
		}) {
			return true
		}
	}
	return false
}
