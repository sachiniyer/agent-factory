package session

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// A session moved or restored into a sandbox reaches the in-sandbox agent-server
// as an adopted workspace whose tab holds no record; its conversation arrives
// as a pin, and the adopted relaunch resumes it. The resume must leave the
// conversation recorded on the agent tab, which is what the agent-server hands
// back on a move to local (PlanMoveCarry) and reports in its snapshots. Before
// this, only Claude's own SessionStart hook could record it, so a sandbox
// where that report never arrives answered "af had no recorded claude
// conversation id" for a conversation its agent was running.
func TestAnAdoptedRelaunchRecordsTheConversationItResumed(t *testing.T) {
	log.Initialize(false)
	defer log.Close()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	configDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	var newSessions int
	var spawns []string
	useRecordingTmux(t, recordingExec(map[string]bool{}, &newSessions, &spawns))

	const agentName = "af_moved_claude"
	data := deadInstanceData(t, Lost, agentName, agentName+tmuxTabSeparator+shellTabName)
	project := claudeProjectCandidates(data.Worktree.WorktreePath)[0]
	setModTime(t, writeCarryFile(t, configDir, filepath.Join(project, carryTestID+".jsonl"),
		claudeRecordLine(t, data.Worktree.WorktreePath)), time.Now().Add(-time.Hour))
	inst, err := FromInstanceData(data)
	require.NoError(t, err)
	inst.SetRebuildTeardownNotify(func(*Instance) error { return nil })
	inst.SetRebuildTeardownRuntimesStop(func(*Instance) error { return nil })
	require.False(t, inst.AgentConversation().HasID(), "the moved row's tab arrives with no record")

	pin := AgentConversationData{Agent: tmux.ProgramClaude, ID: carryTestID, CaptureKind: ConversationCaptureInjected}
	require.NoError(t, inst.launchAdoptedWith(&pin, inst.Recover))
	require.Contains(t, agentSpawnOf(spawns, agentName), "--resume "+carryTestID)
	require.Equal(t, carryTestID, inst.LaunchResumedConversation())

	require.Equal(t, carryTestID, inst.AgentConversation().ID, "the resumed conversation is the tab's record")
	mc, reason := inst.PlanMoveCarry()
	require.NotNil(t, mc, "the move back can carry it: %s", reason)
}
