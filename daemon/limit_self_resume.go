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

// selfResumeCheck decides, from a fresh screen, whether a Claude session about
// to get af's resume resumed (or will resume) by itself. The look budget lives
// in the session's resume state: it starts again when the recorded wall
// changes, and after any look that does not wait (the park then ends).
func (m *Manager) selfResumeCheck(repoID string, inst *session.Instance, now time.Time) selfResumeVerdict {
	agent := inst.ResolvedAgent()
	if agent != tmux.ProgramClaude || !limitResumeAgentAlive(inst) {
		return selfResumeSend
	}
	screen, err := limitResumeScreen(inst)
	if err != nil {
		return selfResumeSend
	}
	verdict := selfResumeSend
	s := withClaudeTranscript(m.limitDetector.Load().Sight(screen, agent, now), inst, now)
	switch {
	case task.IsWorkingContent(screen, agent) || !s.Hit:
		verdict = selfResumeSettle
	case claudeSelfResume.MatchString(screen[len(s.BannerPrefix):]):
		verdict = selfResumeWait
	}
	resetAt, _ := inst.LimitResetAt()
	wall := inst.LimitResetEvidence() + "@" + resetAt.UTC().Format(time.RFC3339)
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.limitResumeStates[stableSessionKey(repoID, inst)]
	if st == nil {
		return verdict
	}
	if st.selfResumeWall != wall {
		st.selfResumeWall, st.selfResumeLooks = wall, 0
	}
	if verdict == selfResumeWait && st.selfResumeLooks < selfResumeLooks {
		st.selfResumeLooks++
		return selfResumeWait
	}
	st.selfResumeLooks = 0
	if verdict == selfResumeWait {
		return selfResumeSend // the promise was not kept within the looks
	}
	return verdict
}

// wallBehindLaterTurn reports whether a codex or claude row's own screen, read
// now, shows its wall behind a later submitted prompt (task.LimitSighting.
// Superseded, #8887, #8890): the agent served a turn after the message, so the
// wall is over. A row parked on such a screen — by an older af that read the
// message as current — must settle without the resume prompt, or a swap to
// another account, reaching a session that has finished. Only that positive
// evidence counts: another agent, a dead process, an unreadable screen, a
// standing banner, or a claude transcript that shows a standing refusal for
// this run (withClaudeTranscript) answer false and the resume runs as before.
//
// A claude row is read here only when a swap is planned (swapPlanned): on a
// plain resume selfResumeCheck reads the screen once, with the same overrule,
// and settles on the same miss, so a second capture would add nothing.
func (m *Manager) wallBehindLaterTurn(inst *session.Instance, swapPlanned bool, now time.Time) bool {
	agent := inst.ResolvedAgent()
	if agent != tmux.ProgramCodex && (agent != tmux.ProgramClaude || !swapPlanned) {
		return false
	}
	screen, err := limitResumeScreen(inst)
	if err != nil || !limitResumeAgentAlive(inst) {
		return false
	}
	return withClaudeTranscript(m.limitDetector.Load().Sight(screen, agent, now), inst, now).Superseded
}

// withClaudeTranscript lets the session's own claude transcript overrule a
// screen that reads its limit message as history (#8890): when the transcript
// is readable for this run and account and shows a standing refusal — the
// newest refusal in the session's own file, reset ahead, no turn served after
// it — the sighting is the one the screen gave without the history rule.
// Anything else, an unreadable transcript included, leaves the screen's
// reading. The transcript never makes a message history on its own: a refusal
// can be on screen before it is written.
func withClaudeTranscript(s task.LimitSighting, inst *session.Instance, now time.Time) task.LimitSighting {
	if standing, ok := s.Standing(); ok && inst.ClaudeTranscriptWall(now).Confirmed {
		return standing
	}
	return s
}
