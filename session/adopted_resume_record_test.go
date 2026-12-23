package session

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

const movedAgentName = "af_moved_claude"

// adoptedClaudeRow is a session moved or restored into a sandbox as the
// in-sandbox agent-server sees it: an adopted workspace whose agent tab holds
// no record, with a Claude transcript for each of ids in its store. alive says
// whether the agent's tmux session still runs; failSpawn, when it returns
// true, makes the agent's new-session fail. spawns collects every new-session;
// file writes the transcript of one more conversation, newer than the rest.
func adoptedClaudeRow(t *testing.T, alive bool, failSpawn func() bool, ids ...string) (inst *Instance, spawns *[]string, file func(id string)) {
	t.Helper()
	log.Initialize(false)
	t.Cleanup(log.Close)
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	configDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	var newSessions int
	spawns = &[]string{}
	rec := recordingExec(map[string]bool{movedAgentName: alive}, &newSessions, spawns)
	inner := rec.RunFunc
	rec.RunFunc = func(cmd *exec.Cmd) error {
		if failSpawn != nil && failSpawn() && strings.Contains(cmd.String(), "new-session") && strings.Contains(cmd.String(), movedAgentName) && !strings.Contains(cmd.String(), shellTabName) {
			return errors.New("tmux: spawn failed")
		}
		return inner(cmd)
	}
	useRecordingTmux(t, cmd_test.MockCmdExec(rec))

	data := deadInstanceData(t, Lost, movedAgentName, movedAgentName+tmuxTabSeparator+shellTabName)
	project := claudeProjectCandidates(data.Worktree.WorktreePath)[0]
	age := -time.Hour
	file = func(id string) {
		setModTime(t, writeCarryFile(t, configDir, filepath.Join(project, id+".jsonl"),
			claudeRecordLine(t, data.Worktree.WorktreePath)), time.Now().Add(age))
		age += time.Minute
	}
	for _, id := range ids {
		file(id)
	}
	inst, err := FromInstanceData(data)
	require.NoError(t, err)
	inst.SetRebuildTeardownNotify(func(*Instance) error { return nil })
	inst.SetRebuildTeardownRuntimesStop(func(*Instance) error { return nil })
	require.False(t, inst.AgentConversation().HasID(), "the adopted row's tab arrives with no record")
	return inst, spawns, file
}

func claudePin(id string) *AgentConversationData {
	return &AgentConversationData{Agent: tmux.ProgramClaude, ID: id, CaptureKind: ConversationCaptureInjected}
}

// An adopted relaunch that respawns the agent on its pin leaves that
// conversation recorded on the agent tab, which is what the agent-server hands
// back on a move to local (PlanMoveCarry) and reports in its snapshots. Before,
// only Claude's own SessionStart report could record it, so a sandbox where
// that report never arrived answered "af had no recorded claude conversation
// id" for a conversation its agent was running.
func TestAnAdoptedRelaunchRecordsTheConversationItResumed(t *testing.T) {
	inst, spawns, _ := adoptedClaudeRow(t, false, nil, carryTestID)

	require.NoError(t, inst.launchAdoptedWith(claudePin(carryTestID), inst.Recover))
	require.Contains(t, agentSpawnOf(*spawns, movedAgentName), "--resume "+carryTestID)
	require.Equal(t, carryTestID, inst.LaunchResumedConversation())

	require.Equal(t, carryTestID, inst.AgentConversation().ID, "the resumed conversation is the tab's record")
	mc, reason := inst.PlanMoveCarry()
	require.NotNil(t, mc, "the move back can carry it: %s", reason)
}

// A reattach to a live agent pane resumed nothing: that pane runs whatever
// conversation it is on now, which may no longer be the pin (a /clear or a
// /resume since). The tab stays unrecorded and nothing claims a resume, so a
// move back says af has no record rather than carry the wrong conversation.
func TestAnAdoptedReattachRecordsNothing(t *testing.T) {
	inst, spawns, _ := adoptedClaudeRow(t, true, nil, carryTestID)

	require.NoError(t, inst.launchAdoptedWith(claudePin(carryTestID), inst.Recover))
	require.Empty(t, agentSpawnOf(*spawns, movedAgentName), "the live agent pane is reattached, not respawned")

	require.False(t, inst.AgentConversation().HasID(), "a reattach records no conversation: %+v", inst.AgentConversation())
	require.Empty(t, inst.LaunchResumedConversation(), "a reattach resumed nothing")
}

// A spawn that fails records nothing, so a pin handed over later is what the
// next relaunch resumes: a record left by the failure would outrank it.
func TestAFailedAdoptedRespawnRecordsNothing(t *testing.T) {
	const laterID = "6c2e3d4f-5061-4b7c-9d8e-0f1a2b3c4d5e"
	failing := true
	inst, spawns, file := adoptedClaudeRow(t, false, func() bool { return failing }, carryTestID)

	err := inst.launchAdoptedWith(claudePin(carryTestID), inst.Recover)
	require.ErrorContains(t, err, "--resume "+carryTestID, "the spawn that failed was the pin's resume")
	require.False(t, inst.AgentConversation().HasID(), "a failed spawn records no conversation: %+v", inst.AgentConversation())
	require.Empty(t, inst.LaunchResumedConversation(), "a failed spawn resumed nothing")

	// The host hands over a later conversation, the one its pane went on to.
	file(laterID)
	failing = false
	*spawns = nil
	require.NoError(t, inst.launchAdoptedWith(claudePin(laterID), inst.Recover))
	require.Contains(t, agentSpawnOf(*spawns, movedAgentName), "--resume "+laterID, "the later pin wins")
	require.Equal(t, laterID, inst.AgentConversation().ID)
	require.Equal(t, laterID, inst.LaunchResumedConversation())
}
