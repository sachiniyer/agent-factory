package daemon

import (
	"context"
	"regexp"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/sachiniyer/agent-factory/task"
)

// A Claude session at its wall may resume by itself: newer Claude Code prints
// "set to continue automatically at 1pm" and "Continuing automatically at 1pm
// · esc to cancel", and at that time sends the turn again (#8753). af's own
// resume at the reset would then be a second turn — and a stored prompt is the
// whole mission, not "continue". The rule is decided at due time from a fresh
// screen, never from a stored flag: the promise belongs to that Claude process,
// and a flag would outlive a process that died before keeping it.
//
//   - The agent is working, or the wall is gone: it resumed by itself. Settle
//     the park and send nothing.
//   - The wall and its "continuing automatically" clause are still there:
//     look again one grace period later, a bounded number of times, then send
//     as before. Esc removes the clause, so a cancelled self-resume is resumed
//     by af as it always was.
//   - Anything else — another agent, a dead process, a screen that cannot be
//     read, a plain banner — sends as before.

// selfResumeLooks bounds how often af waits on a clause that is still there.
const selfResumeLooks = 3

// selfResumeCaptureTimeout bounds the fresh screen read at due time.
const selfResumeCaptureTimeout = 10 * time.Second

// claudeSelfResume matches Claude's promise to resume by itself.
var claudeSelfResume = regexp.MustCompile(`(?i)(?:set to continue|continuing) automatically at`)

type selfResumeVerdict int

const (
	selfResumeSend   selfResumeVerdict = iota // resume as before
	selfResumeSettle                          // it resumed by itself
	selfResumeWait                            // the promise still stands: look again
)

// limitResumeScreen reads the agent's pane for the due-time check; a var so
// tests answer without a pane.
var limitResumeScreen = func(inst *session.Instance) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), selfResumeCaptureTimeout)
	defer cancel()
	return task.CaptureAgentPane(ctx, inst)
}

// limitResumeAgentAlive is whether the parked agent's process still runs; a
// var for tests.
var limitResumeAgentAlive = func(inst *session.Instance) bool {
	alive, err := inst.AgentServer().Alive()
	return err == nil && alive
}

// selfResumeCheck decides, from a fresh screen, whether a Claude session due
// for af's resume resumed (or will resume) by itself. st's look count is
// guarded by m.mu, like the rest of st.
func (m *Manager) selfResumeCheck(inst *session.Instance, st *limitResumeState, now time.Time) selfResumeVerdict {
	agent := inst.ResolvedAgent()
	if agent != tmux.ProgramClaude || !limitResumeAgentAlive(inst) {
		return selfResumeSend
	}
	screen, err := limitResumeScreen(inst)
	if err != nil {
		return selfResumeSend
	}
	if task.IsWorkingContent(screen, agent) {
		return selfResumeSettle
	}
	s := m.limitDetector.Load().Sight(screen, agent, now)
	if !s.Hit {
		return selfResumeSettle
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if claudeSelfResume.MatchString(screen[len(s.BannerPrefix):]) && st.selfResumeLooks < selfResumeLooks {
		st.selfResumeLooks++
		st.nextAttempt = now.Add(limitResumeGrace)
		return selfResumeWait
	}
	return selfResumeSend
}
