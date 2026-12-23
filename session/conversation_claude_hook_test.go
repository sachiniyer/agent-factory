package session

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The #8670 follow: af's SessionStart hook in the agent tab's Claude reports
// the conversation Claude is on, and the record follows it.

const (
	hookAgentTmux   = "af_hook_agent"
	hookGeneration  = "gen-1"
	hookOldID       = "92fab16e-1111-4111-8111-111111111111"
	hookNewID       = "995ea19a-2222-4222-8222-222222222222"
	hookNewerID     = "aa11bb22-3333-4333-8333-333333333333"
	hookShellTmuxID = "af_hook_agent_shell"
)

// hookTestInstance is a Claude session whose agent tab is recorded on
// hookOldID, as a launch or a carry left it, and whose pane generation is
// hookGeneration.
func hookTestInstance(t *testing.T) *Instance {
	t.Helper()
	prev := claudeHookPaneGeneration
	claudeHookPaneGeneration = func(ts *tmux.TmuxSession) (string, bool, error) {
		require.Equal(t, hookAgentTmux, ts.SanitizedName(), "only the agent tab's generation is read")
		return hookGeneration, true, nil
	}
	t.Cleanup(func() { claudeHookPaneGeneration = prev })
	inst := &Instance{Title: "hook"}
	inst.Tabs = []*Tab{{
		Name: "agent",
		tmux: tmux.NewTmuxSessionFromSanitizedNameWithDeps(hookAgentTmux, "claude", nil, nil),
		Conversation: AgentConversationData{
			Agent: tmux.ProgramClaude, ID: hookOldID, CaptureKind: ConversationCaptureInjected,
		},
	}}
	return inst
}

func hookReport(id, source string, at time.Time) ClaudeHookReport {
	return ClaudeHookReport{TmuxName: hookAgentTmux, Generation: hookGeneration, ConversationID: id, Source: source, StartedAt: at}
}

func TestClaudeHookFollowsAClearOrResumeInTheAgentTab(t *testing.T) {
	for _, source := range []string{"startup", "resume", "clear"} {
		t.Run(source, func(t *testing.T) {
			inst := hookTestInstance(t)
			at := time.Now()
			recorded, err := inst.FollowClaudeConversationNow(hookReport(hookNewID, source, at))
			require.NoError(t, err)
			require.True(t, recorded)
			conv := inst.AgentConversation()
			require.Equal(t, hookNewID, conv.ID)
			require.Equal(t, tmux.ProgramClaude, conv.Agent)
			require.Equal(t, ConversationCaptureClaudeHook, conv.CaptureKind)
			require.True(t, at.Equal(conv.CapturedAt), "the record is dated by when the hook began")
		})
	}
}

func TestClaudeHookRefusesWhatIsNotTheAgentTabsPane(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name   string
		report ClaudeHookReport
	}{
		{"a shell or process tab is its own tmux session", ClaudeHookReport{TmuxName: hookShellTmuxID, Generation: hookGeneration, ConversationID: hookNewID, Source: "startup", StartedAt: now}},
		{"a report from another pane generation", ClaudeHookReport{TmuxName: hookAgentTmux, Generation: "gen-0", ConversationID: hookNewID, Source: "clear", StartedAt: now}},
		{"a report with no generation", ClaudeHookReport{TmuxName: hookAgentTmux, ConversationID: hookNewID, Source: "clear", StartedAt: now}},
		{"an id that is not a Claude session id", hookReport("../../etc/passwd", "clear", now)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := hookTestInstance(t)
			recorded, err := inst.FollowClaudeConversationNow(tc.report)
			require.Error(t, err)
			require.False(t, errors.Is(err, ErrClaudeHookBusy), "a refusal of the report itself is final, not retried")
			require.False(t, recorded)
			require.Equal(t, hookOldID, inst.AgentConversation().ID)
		})
	}
}

func TestClaudeHookIgnoresCompactAndFork(t *testing.T) {
	for _, source := range []string{"compact", "fork", ""} {
		inst := hookTestInstance(t)
		recorded, err := inst.FollowClaudeConversationNow(hookReport(hookNewID, source, time.Now()))
		require.NoError(t, err, source)
		require.False(t, recorded, source)
		require.Equal(t, hookOldID, inst.AgentConversation().ID, source)
	}
}

// Two quick /clears can report out of order: the older report never replaces
// the newer one.
func TestClaudeHookIgnoresAReportOlderThanTheRecordedOne(t *testing.T) {
	inst := hookTestInstance(t)
	first := time.Now()
	second := first.Add(time.Second)
	recorded, err := inst.FollowClaudeConversationNow(hookReport(hookNewerID, "clear", second))
	require.NoError(t, err)
	require.True(t, recorded)
	recorded, err = inst.FollowClaudeConversationNow(hookReport(hookNewID, "clear", first))
	require.NoError(t, err)
	require.False(t, recorded, "the earlier /clear arrived late")
	require.Equal(t, hookNewerID, inst.AgentConversation().ID)
}

// A restore whose resume comes up under a new id: SessionStart fires while the
// restore still owns the record. The daemon answers busy, which the hook
// retries, and the retry after the restore settles records the new id.
func TestClaudeHookReportDuringARestoreIsRetriedNotLost(t *testing.T) {
	inst := hookTestInstance(t)
	inst.SetInFlightOpForTest(OpRestoring)
	report := hookReport(hookNewID, "resume", time.Now())

	recorded, err := inst.FollowClaudeConversationNow(report)
	require.ErrorIs(t, err, ErrClaudeHookBusy)
	require.False(t, recorded)
	require.True(t, ClaudeHookResultOf(recorded, err).Retry, "the hook is told to report again")
	require.Equal(t, hookOldID, inst.AgentConversation().ID)

	inst.SetInFlightOpForTest(OpNone)
	recorded, err = inst.FollowClaudeConversationNow(report)
	require.NoError(t, err)
	require.True(t, recorded)
	require.Equal(t, hookNewID, inst.AgentConversation().ID)
}

// An account swap respawns the agent on the same tmux handle. A report checked
// against the outgoing runtime, then held behind the swap, is refused at commit
// rather than landing on the replacement's record (Codex on #8688).
func TestClaudeHookReportFromAReplacedRuntimeIsRefused(t *testing.T) {
	inst := hookTestInstance(t)
	report := hookReport(hookNewID, "clear", time.Now())
	pane, err := inst.VerifyClaudeHookPane(report)
	require.NoError(t, err)

	inst.noteAgentRuntimeReplaced()
	recorded, err := inst.FollowClaudeConversation(pane, report)
	require.Error(t, err)
	require.False(t, errors.Is(err, ErrClaudeHookBusy), "the old runtime's report is final, not retried")
	require.False(t, recorded)
	require.Equal(t, hookOldID, inst.AgentConversation().ID)

	// Control: the same report checked against the live runtime still lands.
	recorded, err = inst.FollowClaudeConversationNow(report)
	require.NoError(t, err)
	require.True(t, recorded)
}

// A check made while a replacement is under way answers busy, so the token it
// would carry can never name the replacement for the outgoing pane's report.
func TestClaudeHookCheckDuringAnAccountSwapIsBusy(t *testing.T) {
	inst := hookTestInstance(t)
	inst.SetInFlightOpForTest(OpRespawning)
	_, err := inst.VerifyClaudeHookPane(hookReport(hookNewID, "clear", time.Now()))
	require.ErrorIs(t, err, ErrClaudeHookBusy)
}

// The #8670 case itself: the row was created with an explicit resume, so its
// stored program still says --resume <old id>. After the hook reports the
// conversation the pane moved to, a restart resumes the reported id, never the
// one in the program string — in an af-owned worktree, and in a directory af
// does not own where a sibling's newer conversation also sits.
func TestClaudeHookReportWinsOverAResumeIDInTheStoredProgram(t *testing.T) {
	for _, tc := range []struct {
		name    string
		inPlace bool
	}{
		{name: "an af-owned worktree"},
		{name: "an in-place row beside a sibling's newer conversation", inPlace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configDir := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", configDir)
			workDir, project, _ := claudeRestoreWorktree(t)
			past := time.Now().Add(-time.Hour)
			setModTime(t, writeCarryFile(t, configDir, project+"/"+hookOldID+".jsonl", claudeRecordLine(t, workDir)), past)
			setModTime(t, writeCarryFile(t, configDir, project+"/"+hookNewID+".jsonl", claudeRecordLine(t, workDir)), past.Add(time.Minute))
			if tc.inPlace {
				setModTime(t, writeCarryFile(t, configDir, project+"/"+hookNewerID+".jsonl", claudeRecordLine(t, workDir)), past.Add(2*time.Minute))
			}
			stored := "claude --resume " + hookOldID
			inst := claudeRestoreInstance(t, workDir, hookOldID)
			inst.Program = stored
			inst.runtimeProgram = stored
			inst.inPlace = tc.inPlace
			inst.Tabs[0].tmux = tmux.NewTmuxSessionFromSanitizedNameWithDeps(hookAgentTmux, stored, nil, nil)
			t.Cleanup(SetClaudeHookPaneGenerationForTest(hookGeneration))

			recorded, err := inst.FollowClaudeConversationNow(hookReport(hookNewID, "clear", time.Now()))
			require.NoError(t, err)
			require.True(t, recorded)

			rewritten, ok, decline := prepareExactResumeConversation(inst, stored)
			require.True(t, ok, "%+v", decline)
			require.Equal(t, "claude --resume "+hookNewID, rewritten,
				"the restart resumes the conversation the hook reported, not the id in the stored program")
		})
	}
}

func TestClaudeProgramWithoutConversationSelector(t *testing.T) {
	for program, want := range map[string]string{
		"claude --resume " + hookOldID:                              "claude",
		"claude -r " + hookOldID + " --model opus":                  "claude --model opus",
		"claude --resume=" + hookOldID:                              "claude",
		"claude --session-id " + hookOldID + " --plugin-dir '/a b'": "claude --plugin-dir '/a b'",
		"claude --continue --resume " + hookOldID:                   "claude",
		"ionice -c 3 claude --resume " + hookOldID:                  "ionice -c 3 claude",
		"claude --model opus":                                       "claude --model opus",
		"codex resume " + hookOldID:                                 "codex resume " + hookOldID,
	} {
		require.Equal(t, want, tmux.ClaudeProgramWithoutConversationSelector(program), program)
	}
}

// A /resume back to an older conversation in an af-owned worktree: the one the
// pane left has the newer transcript, but it was last written before Claude
// reported the move, so it is no evidence the pane moved on again. The restore
// resumes what the hook reported, not a fresh start; a write after the report
// still counts.
func TestClaudeHookResumeOfAnOlderConversationSurvivesTheRestoreGuard(t *testing.T) {
	for _, tc := range []struct {
		name       string
		laterWrite bool
	}{
		{name: "the left conversation was last written before the report"},
		{name: "control: a conversation written after the report still counts", laterWrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configDir := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", configDir)
			workDir, project, _ := claudeRestoreWorktree(t)
			past := time.Now().Add(-time.Hour)
			setModTime(t, writeCarryFile(t, configDir, project+"/"+hookOldID+".jsonl", claudeRecordLine(t, workDir)), past)
			setModTime(t, writeCarryFile(t, configDir, project+"/"+hookNewID+".jsonl", claudeRecordLine(t, workDir)), past.Add(time.Minute))
			reportedAt := past.Add(2 * time.Minute)
			if tc.laterWrite {
				setModTime(t, writeCarryFile(t, configDir, project+"/"+hookNewerID+".jsonl", claudeRecordLine(t, workDir)), past.Add(3*time.Minute))
			}
			inst := claudeRestoreInstance(t, workDir, hookNewID)
			inst.Tabs[0].tmux = tmux.NewTmuxSessionFromSanitizedNameWithDeps(hookAgentTmux, "claude", nil, nil)
			t.Cleanup(SetClaudeHookPaneGenerationForTest(hookGeneration))

			recorded, err := inst.FollowClaudeConversationNow(hookReport(hookOldID, "resume", reportedAt))
			require.NoError(t, err)
			require.True(t, recorded)

			rewritten, ok, decline := prepareExactResumeConversation(inst, "claude")
			if tc.laterWrite {
				require.False(t, ok, "a conversation written after the report is still a move")
				require.NotEmpty(t, decline.reason)
				return
			}
			require.True(t, ok, "%+v", decline)
			require.Equal(t, "claude --resume "+hookOldID, rewritten)
		})
	}
}

// The restore half (#8670 PR 2 over #8675): in a directory af does not own, a
// newer conversation there makes a resume of the record "unattributed" — unless
// the pane's own Claude reported the record, which says which conversation is
// the pane's. A sibling writing after the report changes nothing.
func TestClaudeHookRecordResumesWithoutTheUnattributedNoticeInPlace(t *testing.T) {
	for _, tc := range []struct {
		name   string
		hook   bool
		notice string
	}{
		{name: "a hook-confirmed record", hook: true},
		{name: "control: an injected record still says so", notice: newerUnattributedClaudeReason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configDir := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", configDir)
			workDir, project, _ := claudeRestoreWorktree(t)
			past := time.Now().Add(-time.Hour)
			reportedAt := past.Add(time.Minute)
			setModTime(t, writeCarryFile(t, configDir, project+"/"+hookNewID+".jsonl", claudeRecordLine(t, workDir)), past)
			// A sibling's conversation, written after the report.
			setModTime(t, writeCarryFile(t, configDir, project+"/"+hookNewerID+".jsonl", claudeRecordLine(t, workDir)), past.Add(2*time.Minute))
			inst := claudeRestoreInstance(t, workDir, hookNewID)
			inst.inPlace = true
			if tc.hook {
				inst.Tabs[0].Conversation = AgentConversationData{
					Agent: tmux.ProgramClaude, ID: hookNewID, CapturedAt: reportedAt, CaptureKind: ConversationCaptureClaudeHook,
				}
			}

			rewritten, ok, decline := prepareExactResumeConversation(inst, "claude")
			require.True(t, ok, "%+v", decline)
			require.Equal(t, "claude --resume "+hookNewID, rewritten)
			require.Equal(t, tc.notice, decline.notice)
		})
	}
}

// The account-swap carry asks the same question as the restore (Codex on
// #8688): after a /resume back to an older conversation, the one the pane left
// was last written before the report, so the carry takes the reported
// conversation. Without the report, or after a later write, it is still stale.
func TestClaudeHookResumeOfAnOlderConversationSurvivesTheCarryGuard(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	reportedAt := past.Add(2 * time.Minute)
	hookRecord := AgentConversationData{Agent: tmux.ProgramClaude, ID: hookOldID, CapturedAt: reportedAt, CaptureKind: ConversationCaptureClaudeHook}
	for _, tc := range []struct {
		name       string
		outgoing   AgentConversationData
		laterWrite bool
		want       string
	}{
		{name: "the hook reported the move", outgoing: hookRecord},
		{name: "control: no report", outgoing: AgentConversationData{Agent: tmux.ProgramClaude, ID: hookOldID, CaptureKind: ConversationCaptureInjected}, want: staleCarryReason},
		{name: "control: a write after the report", outgoing: hookRecord, laterWrite: true, want: staleCarryReason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configDir := t.TempDir()
			workDir, project, _ := claudeRestoreWorktree(t)
			setModTime(t, writeCarryFile(t, configDir, project+"/"+hookOldID+".jsonl", claudeRecordLine(t, workDir)), past)
			setModTime(t, writeCarryFile(t, configDir, project+"/"+hookNewID+".jsonl", claudeRecordLine(t, workDir)), past.Add(time.Minute))
			if tc.laterWrite {
				setModTime(t, writeCarryFile(t, configDir, project+"/"+hookNewerID+".jsonl", claudeRecordLine(t, workDir)), past.Add(3*time.Minute))
			}
			carry := &conversationCarry{
				agent: tmux.ProgramClaude, id: hookOldID, srcHome: configDir,
				transcript: project + "/" + hookOldID + ".jsonl", claudeProjects: claudeProjectCandidates(workDir), claudeLaunchDir: workDir,
			}
			require.Equal(t, tc.want, carry.staleReason("claude", workDir, tc.outgoing))
		})
	}
}
