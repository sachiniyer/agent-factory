package daemon

import (
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// traceIdleEdge logs why a working session is about to settle Ready from a
// still pane, for the agents whose idle verdict rests on reading their own
// in-turn chrome (#8317). A remote claude session read Ready mid-tool-call
// while its pane showed a spinner row and "esc to interrupt", and nothing on
// record said which part of the frame the classifier failed to recognise.
//
// It logs only the Running → Ready edge, once per idle spell rather than every
// tick, and only the trace's structural facts. It never logs pane text (see
// task.WorkingVerdictTrace). Agents with no working indicator are skipped:
// their idle verdict is churn alone, and a frame trace would explain nothing.
func traceIdleEdge(instance *session.Instance, agent, content string) {
	if !task.PublishesWorkingContent(agent) || instance.GetLiveness() != session.LiveRunning {
		return
	}
	log.InfoLog.Printf("session %q settles Ready from a still pane: remote=%t %s",
		instance.Title, isRemoteWorkspace(instance), task.WorkingVerdictTrace(content, agent))
}
