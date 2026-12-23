package session

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/handoff"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// A swap that requires carry never starts fresh after the checkpoint (#6776,
// comment of 11-14 item 2, R8): every path that would demote it to a fresh
// conversation refuses instead, and the session goes back to the account and
// conversation it left.

// requireCarryClaudeSwap is a limit-blocked ambient Claude session whose
// conversation is filed in its home, admitted under require_carry to "work"
// and committed, with a tmux double recording what each launch runs.
func requireCarryClaudeSwap(t *testing.T, name string) (inst *Instance, source string, spawns *[]string) {
	t.Helper()
	log.Initialize(false)
	t.Cleanup(log.Close)
	home := carryAmbientProviderHomes(t)
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	cfg := config.DefaultConfig()
	cfg.ProgramOverrides = map[string]string{tmux.ProgramClaude: "claude"}
	require.NoError(t, config.SaveConfig(cfg))
	registerAccount(t, tmux.ProgramClaude, "work")

	var newSessions int
	spawns = &[]string{}
	inst = lostInstanceForRecover(t, name, name+tmuxTabSeparator+shellTabName,
		recordingExec(map[string]bool{}, &newSessions, spawns))
	processSiblingForSwap(inst)
	inst.Path = initTempGitRepo(t)
	recordOutgoingConversation(t, inst, tmux.ProgramClaude, carryTestID)
	source = writeCarryFile(t, filepath.Join(home, ".claude"), claudeTranscriptRel(inst.GetWorktreePath(), carryTestID), "{}\n")
	inst.SetLimitReached(time.Time{})
	require.NoError(t, inst.BeginLimitResume())
	require.NoError(t, inst.ValidateAccountSwapRequiringCarry("work", false))
	_, err := inst.SelectAccountAutomatically("", "work")
	require.NoError(t, err)
	return inst, source, spawns
}

// A carried launch that died is not abandoned to a fresh start under
// require_carry; the revert puts the session back on its own account with its
// own conversation, and the next ordinary launch resumes that conversation by
// exact id. Before the fix the abandon re-planned with requireCarry=false and
// the record named a fresh conversation.
func TestRequireCarryFailedCarriedLaunchGoesBackToItsOwnConversation(t *testing.T) {
	inst, _, spawns := requireCarryClaudeSwap(t, "af_require_carry_launch_dies")
	inst.markCarriedLaunchStarted("work") // the carried replacement launched, then died

	err := inst.AbandonCarriedConversationAfterFailedLaunch("work")
	var required *CarryRequiredError
	require.ErrorAs(t, err, &required, "a require_carry swap must refuse the fresh start")
	pending := inst.ToInstanceData().PendingAccountSwap
	require.Equal(t, carryTestID, pending.CarriedConversationID, "the refusal plans nothing fresh")
	require.Empty(t, pending.ConversationID)

	reverted, err := inst.RevertRequiredCarry()
	require.NoError(t, err)
	require.True(t, reverted)
	account, _ := inst.AccountSelection()
	require.Equal(t, "", account, "back on the ambient identity it left")
	require.Nil(t, inst.ToInstanceData().PendingAccountSwap, "the swap is over, never half-done")
	require.Nil(t, inst.accountSwapLaunch)
	require.Equal(t, carryTestID, inst.AgentConversation().ID)

	require.NoError(t, inst.Respawn())
	require.Len(t, *spawns, 1, "exactly one agent is launched")
	require.Contains(t, (*spawns)[0], "--resume "+carryTestID, "the old account resumes its own conversation")
	require.NotContains(t, (*spawns)[0], "--session-id")
}

// The copy-time check at the respawn refuses too, before any pane starts,
// where it used to demote the record to a fresh start and launch it.
func TestRequireCarryCopyThatCannotLandAtTheRespawnLaunchesNothing(t *testing.T) {
	inst, source, spawns := requireCarryClaudeSwap(t, "af_require_carry_copy_fails")
	require.NoError(t, os.Remove(source)) // the copy never landed and the source is gone

	_, err := inst.RespawnForAccountSwapWithLiveBoundary(nil)
	var required *CarryRequiredError
	require.ErrorAs(t, err, &required)
	require.Empty(t, *spawns, "no fresh replacement is launched")
	pending := inst.ToInstanceData().PendingAccountSwap
	require.Equal(t, carryTestID, pending.CarriedConversationID)
	require.Empty(t, pending.ConversationID)
	require.Empty(t, pending.CarryFallback)
}

// The copy before the checkpoint refuses rather than re-plan a fresh start, so
// the caller can drop the target's plan with no identity selected.
func TestRequireCarryCopyBeforeTheCheckpointRefusesAFreshPlan(t *testing.T) {
	home := carryAmbientProviderHomes(t)
	inst, _ := carrySwapInstance(t, tmux.ProgramClaude)
	recordOutgoingConversation(t, inst, tmux.ProgramClaude, carryTestID)
	source := writeCarryFile(t, filepath.Join(home, ".claude"), claudeTranscriptRel(inst.GetWorktreePath(), carryTestID), "{}\n")
	require.NoError(t, inst.ValidateAccountSwapRequiringCarry("work", false))
	require.NoError(t, os.Remove(source))

	err := inst.CarryAccountSwapConversation()
	var required *CarryRequiredError
	require.ErrorAs(t, err, &required)
	require.NotNil(t, inst.accountSwapLaunch.carry, "no fresh plan replaced the carry")

	// Without require_carry the same failure keeps today's stated fresh start.
	writeCarryFile(t, filepath.Join(home, ".claude"), claudeTranscriptRel(inst.GetWorktreePath(), carryTestID), "{}\n")
	require.NoError(t, inst.ValidateAccountSwap("work"))
	require.NoError(t, os.Remove(source))
	require.NoError(t, inst.CarryAccountSwapConversation())
	require.Nil(t, inst.accountSwapLaunch.carry)
}

// require_carry is durable: a daemon restart between the checkpoint and the
// failed carried launch still refuses the fresh start and returns the session
// to the pin it came from, with its own conversation.
func TestRequireCarrySurvivesARestartMidSwap(t *testing.T) {
	inst, _ := requireCarryInstance(t)
	inst.accountAutoSelected = false // "old" is a pin the move consumes under include_pinned
	require.NoError(t, inst.ValidateAccountSwapRequiringCarry("work", true))
	require.NoError(t, inst.CarryAccountSwapConversation())
	outgoing := inst.AgentConversation()
	_, err := inst.SelectAccountAutomatically("old", "work")
	require.NoError(t, err)
	require.Equal(t, &AccountSwapOrigin{Account: "old", AccountAgent: tmux.ProgramCodex, Auto: false, Conversation: outgoing},
		inst.ToInstanceData().PendingAccountSwap.RequireCarry)
	inst.markCarriedLaunchStarted("work")
	require.True(t, inst.EndLimitResume())

	stored := inst.ToInstanceData().ForStorage()
	stored.Worktree = GitWorktreeData{
		RepoPath: inst.Path, WorktreePath: inst.Path,
		SessionName: inst.Title, BranchName: "main", ExternalWorktree: true,
	}
	encoded, err := json.Marshal(stored)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"require_carry":{`)
	var decoded InstanceData
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	restored, err := FromInstanceData(decoded)
	require.NoError(t, err)
	restored.SetGitWorktreeForTest(inst.gitWorktree)
	require.NoError(t, restored.BeginLimitResume())

	err = restored.AbandonCarriedConversationAfterFailedLaunch("work")
	var required *CarryRequiredError
	require.ErrorAs(t, err, &required, "the restarted daemon still honours require_carry")
	reverted, err := restored.RevertRequiredCarry()
	require.NoError(t, err)
	require.True(t, reverted)
	account, auto := restored.AccountSelection()
	require.Equal(t, "old", account)
	require.False(t, auto, "the consumed pin is restored with the account")
	require.Equal(t, tmux.ProgramCodex, restored.AccountAgent())
	require.Equal(t, carryTestID, restored.AgentConversation().ID)
	require.Nil(t, restored.ToInstanceData().PendingAccountSwap)
}

// A swap without require_carry records no origin and reverts nothing, so old
// records and the limit watcher's swaps keep today's fresh start.
func TestRevertRequiredCarryLeavesOtherSwapsAlone(t *testing.T) {
	inst, _ := requireCarryInstance(t)
	require.NoError(t, inst.ValidateAccountSwap("work"))
	_, err := inst.SelectAccountAutomatically("old", "work")
	require.NoError(t, err)
	require.Nil(t, inst.ToInstanceData().PendingAccountSwap.RequireCarry)
	reverted, err := inst.RevertRequiredCarry()
	require.NoError(t, err)
	require.False(t, reverted)
	account, _ := inst.AccountSelection()
	require.Equal(t, "work", account)
}

// requireCarryCommittedAcrossARestart is a Codex session on "old" that a
// require_carry swap carried into "work" and committed; its carried launch
// started, then the daemon restarted. grow, when set, runs on the carried copy
// in the target home before the restart. It returns the restarted instance and
// the copy's path.
func requireCarryCommittedAcrossARestart(t *testing.T, grow func(copyPath string)) (*Instance, string) {
	t.Helper()
	inst, target := requireCarryInstance(t)
	require.NoError(t, inst.ValidateAccountSwapRequiringCarry("work", false))
	require.NoError(t, inst.CarryAccountSwapConversation())
	_, err := inst.SelectAccountAutomatically("old", "work")
	require.NoError(t, err)
	inst.markCarriedLaunchStarted("work")
	require.True(t, inst.EndLimitResume())
	copyPath := filepath.Join(target, codexRolloutRel(carryTestID))
	require.FileExists(t, copyPath)
	if grow != nil {
		grow(copyPath)
	}

	stored := inst.ToInstanceData().ForStorage()
	stored.Worktree = GitWorktreeData{
		RepoPath: inst.Path, WorktreePath: inst.Path,
		SessionName: inst.Title, BranchName: "main", ExternalWorktree: true,
	}
	encoded, err := json.Marshal(stored)
	require.NoError(t, err)
	var decoded InstanceData
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	restored, err := FromInstanceData(decoded)
	require.NoError(t, err)
	restored.SetGitWorktreeForTest(inst.gitWorktree)
	require.NoError(t, restored.BeginLimitResume())
	return restored, copyPath
}

const carriedTurn = `{"type":"response_item","payload":{"type":"message","role":"assistant"}}` + "\n"

func appendCarriedTurn(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString(carriedTurn)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

// A carried launch that did work on the new account, then lost its runtime
// across a restart, keeps the swap and resumes that conversation there by
// exact id with its new turn (#8714 review): the source lacks the turn, so
// going back would lose it.
func TestRequireCarryLaunchThatDidWorkResumesOnTheNewAccountAcrossARestart(t *testing.T) {
	restored, copyPath := requireCarryCommittedAcrossARestart(t, func(path string) { appendCarriedTurn(t, path) })

	err := restored.AbandonCarriedConversationAfterFailedLaunch("work")
	var grew *CarriedConversationGrewError
	require.ErrorAs(t, err, &grew, "a copy that grew must not be reverted")
	var required *CarryRequiredError
	require.False(t, errors.As(err, &required))
	account, _ := restored.AccountSelection()
	require.Equal(t, "work", account, "the swap stays committed")
	require.Equal(t, carryTestID, restored.ToInstanceData().PendingAccountSwap.CarriedConversationID)

	require.NoError(t, restored.ValidateAccountSwap("work"))
	plan := restored.accountSwapLaunch
	require.NotNil(t, plan.carry)
	require.True(t, plan.carry.committed)
	require.Contains(t, plan.program, "resume "+carryTestID, "the new account resumes the conversation by exact id")
	require.Contains(t, readCarryFile(t, copyPath), carriedTurn, "with the turn it took there")
}

// When af cannot tell whether the carried launch did work — here the
// carried-prefix record is gone — it neither resumes on the new account nor
// goes back: it launches nothing and says why.
func TestRequireCarryLaunchWhoseWorkCannotBeToldLaunchesNothing(t *testing.T) {
	restored, _ := requireCarryCommittedAcrossARestart(t, func(path string) {
		appendCarriedTurn(t, path)
		home, err := config.GetConfigDir()
		require.NoError(t, err)
		require.NoError(t, os.Remove(filepath.Join(home, "instances", handoff.StateFileName)))
	})

	err := restored.AbandonCarriedConversationAfterFailedLaunch("work")
	require.ErrorContains(t, err, "cannot tell whether it did work there")
	var required *CarryRequiredError
	require.False(t, errors.As(err, &required), "never a revert")
	var grew *CarriedConversationGrewError
	require.False(t, errors.As(err, &grew), "never a resume")
	account, _ := restored.AccountSelection()
	require.Equal(t, "work", account)
	require.Equal(t, carryTestID, restored.ToInstanceData().PendingAccountSwap.CarriedConversationID)
}

// A carried launch whose copy did not grow goes back across a restart.
func TestRequireCarryLaunchThatDidNoWorkGoesBackAcrossARestart(t *testing.T) {
	restored, _ := requireCarryCommittedAcrossARestart(t, nil)
	err := restored.AbandonCarriedConversationAfterFailedLaunch("work")
	var required *CarryRequiredError
	require.ErrorAs(t, err, &required)
}

// requireCarryCommitted is a session on "old" that a require_carry swap
// carried into "work" and committed, whose carried launch started. It returns
// the carried copy's path in the target home.
func requireCarryCommitted(t *testing.T, agent string) (*Instance, string) {
	t.Helper()
	var inst *Instance
	if agent == tmux.ProgramCodex {
		inst, _ = requireCarryInstance(t)
	} else {
		carryAmbientProviderHomes(t)
		inst, _ = carrySwapInstance(t, agent)
		source := registerAccount(t, agent, "old")
		inst.Account, inst.accountAutoSelected = "old", true
		recordOutgoingConversation(t, inst, agent, carryTestID)
		writeCarryFile(t, source, claudeTranscriptRel(inst.GetWorktreePath(), carryTestID), "{}\n")
	}
	require.NoError(t, inst.ValidateAccountSwapRequiringCarry("work", false))
	require.NoError(t, inst.CarryAccountSwapConversation())
	copyPath := inst.accountSwapLaunch.carry.carriedTranscriptPath()
	_, err := inst.SelectAccountAutomatically("old", "work")
	require.NoError(t, err)
	inst.markCarriedLaunchStarted("work")
	require.FileExists(t, copyPath)
	return inst, copyPath
}

func appendRecords(t *testing.T, path string, records ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	for _, r := range records {
		_, err = f.WriteString(r + "\n")
		require.NoError(t, err)
	}
	require.NoError(t, f.Close())
}

// "Did work" means the agent's own records past the carried prefix, not bytes
// (#8714 review): headers, settings, token counts, a usage-limit refusal and
// af's notice with no reply go back to the old account; one agent record, or a
// record af does not know or cannot read, keeps the swap where the turns are.
func TestRequireCarryDidWorkCountsAgentRecordsNotBytes(t *testing.T) {
	const notice = "[Agent Factory] This session switched accounts. Continue the same task."
	cases := map[string]map[string]struct {
		records []string
		keeps   bool
	}{
		tmux.ProgramClaude: {
			"header only": {records: []string{
				`{"type":"summary","summary":"Resumed","leafUuid":"u1"}`,
				`{"type":"system","content":"resumed","timestamp":"2026-12-23T03:00:00Z"}`}},
			"notice without a reply": {records: []string{
				`{"type":"user","timestamp":"2026-12-23T03:00:00Z","message":{"role":"user","content":"` + notice + `"}}`}},
			"usage-limit refusal": {records: []string{
				`{"type":"user","timestamp":"2026-12-23T03:00:00Z","message":{"role":"user","content":"` + notice + `"}}`,
				`{"type":"assistant","timestamp":"2026-12-23T03:00:01Z","apiError":"usage_limit_reached","isApiErrorMessage":true,"apiErrorParams":{"rate_limit_info":{"resetsAt":1798000000}},"message":{"role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"limit reached"}]}}`}},
			"one assistant record": {keeps: true, records: []string{
				`{"type":"user","timestamp":"2026-12-23T03:00:00Z","message":{"role":"user","content":"` + notice + `"}}`,
				`{"type":"assistant","timestamp":"2026-12-23T03:00:05Z","message":{"role":"assistant","model":"claude-opus-5-5","content":[]}}`}},
			"authentication failure alone": {records: []string{
				`{"type":"assistant","timestamp":"2026-12-23T03:00:01Z","apiError":"authentication_failed","isApiErrorMessage":true,"message":{"role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"Please run /login"}]}}`}},
			"bookkeeping with af's notice": {records: []string{
				`{"type":"file-history-snapshot","messageId":"m1","snapshot":{}}`,
				`{"type":"queue-operation","operation":"enqueue","timestamp":"2026-12-23T03:00:00Z"}`,
				`{"type":"mode","mode":"default"}`,
				`{"type":"last-prompt","prompt":"` + notice + `"}`,
				`{"type":"attachment","timestamp":"2026-12-23T03:00:00Z"}`,
				`{"type":"user","timestamp":"2026-12-23T03:00:00Z","message":{"role":"user","content":"` + notice + `"}}`,
				`{"type":"api-request-start","timestamp":"2026-12-23T03:00:00Z"}`}},
			"unknown type with an assistant message": {keeps: true, records: []string{
				`{"type":"mystery","timestamp":"2026-12-23T03:00:05Z","message":{"role":"assistant","content":[]}}`}},
			"unreadable record": {keeps: true, records: []string{`not json`}},
		},
		tmux.ProgramCodex: {
			"header only": {records: []string{
				`{"timestamp":"2026-12-23T03:00:00Z","type":"session_meta","payload":{"id":"` + carryTestID + `"}}`,
				`{"timestamp":"2026-12-23T03:00:00Z","type":"turn_context","payload":{"model":"gpt-5.5","approval_policy":"never"}}`,
				`{"timestamp":"2026-12-23T03:00:00Z","type":"event_msg","payload":{"type":"token_count","info":null}}`}},
			"notice without a reply": {records: []string{
				`{"timestamp":"2026-12-23T03:00:00Z","type":"event_msg","payload":{"type":"user_message","message":"` + notice + `"}}`,
				`{"timestamp":"2026-12-23T03:00:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + notice + `"}]}}`}},
			"one assistant record": {keeps: true, records: []string{
				`{"timestamp":"2026-12-23T03:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[]}}`}},
			"one tool call": {keeps: true, records: []string{
				`{"timestamp":"2026-12-23T03:00:05Z","type":"response_item","payload":{"type":"function_call","name":"shell","arguments":"{}"}}`}},
			"unknown record": {keeps: true, records: []string{`{"timestamp":"2026-12-23T03:00:00Z","type":"mystery","payload":{}}`}},
		},
	}
	for agent, byName := range cases {
		for name, tc := range byName {
			t.Run(agent+"/"+name, func(t *testing.T) {
				inst, copyPath := requireCarryCommitted(t, agent)
				appendRecords(t, copyPath, tc.records...)
				err := inst.AbandonCarriedConversationAfterFailedLaunch("work")
				var grew *CarriedConversationGrewError
				var required *CarryRequiredError
				if tc.keeps {
					require.ErrorAs(t, err, &grew, "the turns stay where they are")
					require.False(t, errors.As(err, &required))
				} else {
					require.ErrorAs(t, err, &required, "nothing the source lacks: go back")
					require.False(t, errors.As(err, &grew))
				}
			})
		}
	}
}

// A fork of a fork cannot be placed (#8714 review): the carried thread S
// forked into F1 on the new account, where the agent did work, and F1 into a
// paginated F2 with no turns yet. F2's history_base names F1, not S, so F1's
// turns lie outside the rollout capture follows, and the swap is kept.
func TestRequireCarryForkOfAForkKeepsTheSwap(t *testing.T) {
	const f1, f2 = "6c2e3d4f-5061-4b7c-9d8e-0f1a2b3c4d5e", "7d3f4e50-6172-4c8d-ae9f-1a2b3c4d5e6f"
	inst, copyPath := requireCarryCommitted(t, tmux.ProgramCodex)
	dir, cwd := filepath.Dir(copyPath), inst.GetWorktreePath()
	f1Path := filepath.Join(dir, filepath.Base(codexRolloutRel(f1)))
	require.NoError(t, os.WriteFile(f1Path, []byte(codexForkRollout(cwd, f1, carryTestID, true)), 0o600))
	appendRecords(t, f1Path, `{"timestamp":"2026-12-23T03:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[]}}`)
	require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.Base(codexRolloutRel(f2))),
		[]byte(codexForkRollout(cwd, f2, f1, true)), 0o600)) // paginated on F1, no turns yet
	inst.mu.Lock()
	inst.pendingAccountSwap.CarriedConversationID = f2
	inst.mu.Unlock()

	err := inst.AbandonCarriedConversationAfterFailedLaunch("work")
	var grew *CarriedConversationGrewError
	require.ErrorAs(t, err, &grew, "F1's turns must not be left behind")
}

// A Codex fork gets the same test: a paginated fork's rollout holds only what
// came after the fork point, so a fork with no agent record has nothing to
// lose, and one agent record keeps it.
func TestRequireCarryForkWithoutAgentRecordsGoesBack(t *testing.T) {
	for _, keeps := range []bool{false, true} {
		t.Run(map[bool]string{false: "header only", true: "one assistant record"}[keeps], func(t *testing.T) {
			inst, copyPath := requireCarryCommitted(t, tmux.ProgramCodex)
			forkPath := filepath.Join(filepath.Dir(copyPath), filepath.Base(codexRolloutRel(carryOtherThreadID)))
			require.NoError(t, os.WriteFile(forkPath,
				[]byte(codexForkRollout(inst.GetWorktreePath(), carryOtherThreadID, carryTestID, true)), 0o600))
			if keeps {
				appendRecords(t, forkPath, `{"timestamp":"2026-12-23T03:00:05Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[]}}`)
			}
			inst.mu.Lock()
			inst.pendingAccountSwap.CarriedConversationID = carryOtherThreadID // capture followed the fork
			inst.mu.Unlock()

			err := inst.AbandonCarriedConversationAfterFailedLaunch("work")
			var grew *CarriedConversationGrewError
			if keeps {
				require.ErrorAs(t, err, &grew)
			} else {
				var required *CarryRequiredError
				require.ErrorAs(t, err, &required)
			}
		})
	}
}
