package session

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/agentaccount"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/stretchr/testify/require"
)

func accountSwapTestInstance(program string) *Instance {
	return &Instance{
		ID:         "swap-id",
		Title:      "swap",
		Path:       "/repo",
		Program:    program,
		backend:    &LocalBackend{},
		started:    true,
		liveness:   LiveLimitReached,
		inFlightOp: OpRespawning,
		Tabs:       []*Tab{newAgentTab(tmux.NewTmuxSession("swap", program))},
	}
}

func registeredAccountSwapTestInstance(t *testing.T, program, resolved string) *Instance {
	t.Helper()
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	cfg := config.DefaultConfig()
	cfg.ProgramOverrides = map[string]string{program: resolved}
	require.NoError(t, config.SaveConfig(cfg))
	_, err := agentaccount.Register(home, program, "work")
	require.NoError(t, err)
	inst := accountSwapTestInstance(program)
	inst.Path = initTempGitRepo(t)
	return inst
}

func TestValidateAccountSwapRefusesConversationSelectors(t *testing.T) {
	for _, tc := range []struct {
		program string
		arg     string
	}{
		{"claude --continue", "--continue"},
		{"claude --resume old-chat", "--resume old-chat"},
		{"claude -r=old-chat", "-r=old-chat"},
		{"claude --session-id old-chat", "--session-id old-chat"},
		{"codex resume old-chat", "resume old-chat"},
		{"codex --model gpt-5 resume old-chat", "resume old-chat"},
		{"codex exec resume --last --model gpt-5", "resume --last"},
		{"codex exec --model gpt-5 resume old-chat", "resume old-chat"},
	} {
		t.Run(tc.program, func(t *testing.T) {
			err := accountSwapTestInstance(tc.program).ValidateAccountSwap("work")
			require.ErrorContains(t, err, "must choose which conversation the replacement opens")
			require.ErrorContains(t, err, tc.arg, "the refusal must name the user-pinned selector")
		})
	}
}

func TestValidatedAccountSwapFencesLazyVSCodeStartBeforeCommit(t *testing.T) {
	inst := registeredAccountSwapTestInstance(t, tmux.ProgramClaude, "claude")
	require.NoError(t, inst.ValidateAccountSwap("work"))
	require.ErrorContains(t, inst.TabSpawnBlocked(), "account swap",
		"a preflighted swap must fence an existing VS Code tab from lazily starting its old-identity editor")
	require.True(t, inst.EndLimitResume())
	require.NoError(t, inst.TabSpawnBlocked(),
		"an aborted pre-commit swap must not strand the lazy-start fence")
}

func TestSelectAccountAutomaticallyClearsPriorConversationAndCapture(t *testing.T) {
	inst := accountSwapTestInstance("codex")
	prior := AgentConversationData{Agent: tmux.ProgramCodex, ID: "old-rollout"}
	require.True(t, inst.SetAgentConversation(prior))
	oldRuntime := inst.AgentRuntimeToken()

	_, err := inst.SelectAccountAutomatically("ambient", "work")
	require.NoError(t, err)
	require.True(t, inst.AgentConversation().Empty(),
		"the old account's conversation identity must not survive the durable account boundary")
	require.False(t, inst.SetAgentConversationForRuntime(oldRuntime,
		AgentConversationData{Agent: tmux.ProgramCodex, ID: "late-old-rollout"}),
		"an asynchronous capture from the stopped runtime must not restore its conversation")
}

// A process tab's command is not a replacement command: the swap stops the tab
// and never relaunches it (#4479), so an identity assignment in that command —
// direct or wrapped — can no longer run after the account boundary, and must not
// refuse the swap (#4506 review). A relaunched sibling is a shell, whose
// replacement is af's own startup-free command.
func TestValidateAccountSwapAdmitsAProcessTabThatSetsAnIdentity(t *testing.T) {
	for _, command := range []string{"CLAUDE_CONFIG_DIR=/other make", `sh -c 'CLAUDE_CONFIG_DIR=/other claude'`} {
		t.Run(command, func(t *testing.T) {
			inst := registeredAccountSwapTestInstance(t, tmux.ProgramClaude, "claude")
			inst.Tabs = append(inst.Tabs, &Tab{
				ID: "build", Name: "build", Kind: TabKindProcess,
				tmux: tmux.NewTmuxSession("build", command),
			})

			require.NoError(t, inst.ValidateAccountSwap("work"),
				"the swap stops this command; nothing relaunches it under the selected account")
		})
	}
}

// A committed manual swap's retry must resolve the replacement account inside
// the namespace the transaction recorded at commit — not the namespace CURRENT
// configuration derives (#4430 review). Commit under aider→codex records
// AccountAgent=codex; a restart after the override flips to aider→gemini must
// still consult the codex registry, where the drift check then names the real
// mismatch instead of silently binding a gemini-launched pane to a codex
// credential. The un-pinned path would find the decoy "work" in gemini's
// registry and pass the drift check — the exact wrong-namespace recovery the
// durable field exists to prevent.
func TestValidateAccountSwapCommittedRetryUsesRecordedNamespace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	cfg := config.DefaultConfig()
	cfg.ProgramOverrides = map[string]string{tmux.ProgramAider: tmux.ProgramCodex}
	require.NoError(t, config.SaveConfig(cfg))
	_, err := agentaccount.Register(home, tmux.ProgramCodex, "work")
	require.NoError(t, err)

	inst := accountSwapTestInstance(tmux.ProgramAider)
	inst.Path = initTempGitRepo(t)
	gw, err := sessiongit.NewGitWorktreeFromStorage(inst.Path, inst.Path, inst.Title, "main", "", false, true)
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)
	_, err = inst.SelectAccountForHandoff("", "work", tmux.ProgramAider, tmux.ProgramCodex, true,
		HandoffReasonManual, "head", "")
	require.NoError(t, err)
	require.Equal(t, tmux.ProgramCodex, inst.PendingAccountSwapAgent(),
		"the committed transaction must carry the namespace the account was selected in")
	require.Equal(t, tmux.ProgramCodex, inst.ToInstanceData().PendingAccountSwap.AccountAgent,
		"the namespace must survive a daemon restart — it is the only answer a config flip cannot move")

	// The restart's view: the pane runs the committed codex command (the commit
	// replaced it before the checkpoint), the override moved, and a decoy
	// registration now exists in the namespace current config would resolve.
	inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, tmux.ProgramCodex))
	cfg.ProgramOverrides = map[string]string{tmux.ProgramAider: tmux.ProgramGemini}
	require.NoError(t, config.SaveConfig(cfg))
	_, err = agentaccount.Register(home, tmux.ProgramGemini, "work")
	require.NoError(t, err)

	// The retry consults the recorded codex registry AND the committed codex
	// command: the pair is consistent, so the swap proceeds — and the decoy
	// gemini/work the flipped resolution would have found is never consulted.
	require.NoError(t, inst.ValidateAccountSwap("work"),
		"the committed retry keeps the command the checkpoint launched, not the flipped override")
	require.NotNil(t, inst.accountSwapLaunch)
	require.True(t, strings.HasPrefix(inst.accountSwapLaunch.program, tmux.ProgramCodex),
		"the retry must relaunch codex, got %q", inst.accountSwapLaunch.program)

	// If the pane evidence itself has drifted — the checkpoint's replacement
	// ran under the flipped override — the pinned namespace still refuses
	// rather than binding a gemini-launched pane to a codex credential.
	drifted := accountSwapTestInstance(tmux.ProgramAider)
	drifted.Path = initTempGitRepo(t)
	driftedGw, err := sessiongit.NewGitWorktreeFromStorage(drifted.Path, drifted.Path, drifted.Title, "main", "", false, true)
	require.NoError(t, err)
	drifted.SetGitWorktreeForTest(driftedGw)
	_, err = drifted.SelectAccountForHandoff("", "work", tmux.ProgramAider, tmux.ProgramCodex, true,
		HandoffReasonManual, "head", "")
	require.NoError(t, err)
	drifted.SetTmuxSession(tmux.NewTmuxSession(drifted.Title, tmux.ProgramGemini))
	err = drifted.ValidateAccountSwap("work")
	require.ErrorContains(t, err, "belongs to the codex agent",
		"the retry must consult the recorded codex registry, not the flipped resolution's gemini")
	require.ErrorContains(t, err, "runs gemini",
		"the drift refusal names the launch the pane evidence now produces")
}

// A committed CROSS-agent swap recovered between its identity checkpoint and
// the replacement's first launch finds pane/runtime evidence describing the
// OUTGOING agent. Freezing that command and checking it against the committed
// AccountAgent namespace refuses every retry and strands the session (#4430
// review round 7). The transaction records the frozen incoming command at
// commit; a record written before that field existed instead re-resolves the
// committed ledger target — but never the predecessor's runtime.
func TestValidateAccountSwapCommittedCrossAgentRetryLaunchesRecordedProgram(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	cfg := config.DefaultConfig()
	cfg.ProgramOverrides = map[string]string{
		tmux.ProgramClaude: tmux.ProgramClaude,
		tmux.ProgramCodex:  tmux.ProgramCodex,
	}
	require.NoError(t, config.SaveConfig(cfg))
	_, err := agentaccount.Register(home, tmux.ProgramCodex, "work")
	require.NoError(t, err)

	newCommittedSession := func(t *testing.T, withFrozenPlan bool) *Instance {
		inst := accountSwapTestInstance(tmux.ProgramClaude)
		inst.Path = initTempGitRepo(t)
		gw, err := sessiongit.NewGitWorktreeFromStorage(inst.Path, inst.Path, inst.Title, "main", "", false, true)
		require.NoError(t, err)
		inst.SetGitWorktreeForTest(gw)
		if withFrozenPlan {
			// The admission-time launch plan is what commit copies into the
			// durable record: base is the resolved incoming command before
			// conversation injection.
			inst.accountSwapLaunch = &accountSwapLaunchPlan{
				account: "work", base: tmux.ProgramCodex, program: tmux.ProgramCodex,
			}
		}
		_, err = inst.SelectAccountForHandoff("", "work", tmux.ProgramCodex, tmux.ProgramCodex, true,
			HandoffReasonManual, "head", "")
		require.NoError(t, err)
		require.Equal(t, tmux.ProgramCodex, inst.PendingAccountSwapAgent())
		return inst
	}

	// The restart's view, identical for both record shapes: the identity
	// checkpoint landed, the replacement never launched, so pane and runtime
	// evidence still describe the outgoing claude.
	t.Run("frozen program survives restart", func(t *testing.T) {
		inst := newCommittedSession(t, true)
		require.Equal(t, tmux.ProgramCodex, inst.ToInstanceData().PendingAccountSwap.Program,
			"the committed incoming command must be durable beside the namespace")
		inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, tmux.ProgramClaude))
		require.NoError(t, inst.ValidateAccountSwap("work"),
			"the retry must launch the committed codex command, not freeze the predecessor's claude")
		require.NotNil(t, inst.accountSwapLaunch)
		require.True(t, strings.HasPrefix(inst.accountSwapLaunch.program, tmux.ProgramCodex),
			"the retry must relaunch codex, got %q", inst.accountSwapLaunch.program)
	})

	t.Run("legacy record re-resolves the committed target", func(t *testing.T) {
		inst := newCommittedSession(t, false)
		require.Empty(t, inst.ToInstanceData().PendingAccountSwap.Program)
		inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, tmux.ProgramClaude))
		require.NoError(t, inst.ValidateAccountSwap("work"),
			"a pre-Program record must recover through the committed ledger target, not the predecessor's pane")
		require.NotNil(t, inst.accountSwapLaunch)
		require.True(t, strings.HasPrefix(inst.accountSwapLaunch.program, tmux.ProgramCodex),
			"the retry must relaunch codex, got %q", inst.accountSwapLaunch.program)
	})
}

func TestValidateAccountSwapPreflightsStartupFreeShellReplacement(t *testing.T) {
	inst := registeredAccountSwapTestInstance(t, tmux.ProgramClaude, "claude")
	inst.Tabs = append(inst.Tabs, &Tab{
		ID: "shell", Name: "shell", Kind: TabKindShell,
		tmux: tmux.NewTmuxSession("shell", "/bin/bash"),
	})

	require.NoError(t, inst.ValidateAccountSwap("work"),
		"an ambient shell is replaced by af's startup-file-free account command; validating the predecessor would make that replacement unreachable")
}

func TestAutomaticAccountSwapFailsClosedForDocker(t *testing.T) {
	inst := accountSwapTestInstance(tmux.ProgramClaude)
	inst.SetBackend(&dockerBackend{})
	require.False(t, inst.SupportsAutomaticAccountSwap(),
		"automatic Docker replacement needs a durable runtime identity and frozen provision plan")
}

func TestValidateAccountSwapMintsAClaudeConversationForEachMove(t *testing.T) {
	inst := registeredAccountSwapTestInstance(t, tmux.ProgramClaude, "claude")
	home, err := config.GetConfigDir()
	require.NoError(t, err)
	_, err = agentaccount.Register(home, tmux.ProgramClaude, "personal")
	require.NoError(t, err)

	require.NoError(t, inst.ValidateAccountSwap("work"))
	first := inst.accountSwapLaunch.conversation.ID
	_, err = inst.SelectAccountAutomatically("", "work")
	require.NoError(t, err)
	require.True(t, inst.ClearPendingAccountSwap("", "work"))
	inst.EndLimitResume()

	inst.SetLimitReached(time.Time{})
	require.NoError(t, inst.BeginLimitResume())
	require.NoError(t, inst.ValidateAccountSwap("personal"))
	second := inst.accountSwapLaunch.conversation.ID
	require.NotEmpty(t, first)
	require.NotEmpty(t, second)
	require.NotEqual(t, first, second,
		"returning to an account-local store must never reuse an earlier Claude session id")
}

func TestValidateAccountSwapPreflightsResolvedScopedLaunch(t *testing.T) {
	inst := registeredAccountSwapTestInstance(t, tmux.ProgramClaude, "claude --model sonnet")
	// The pane runs the command the override resolved to — an account swap
	// validates THAT command, not the bare enum.
	inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, "claude --model sonnet"))

	err := inst.ValidateAccountSwap("work")
	require.Error(t, err, "the scoped command must be validated before any old pane is stopped")
	require.ErrorContains(t, err, "--model")
	require.ErrorContains(t, err, "sonnet")
}

func TestValidateManualAccountSwapPreflightsMissingUnchangedBinary(t *testing.T) {
	t.Setenv("PATH", t.TempDir()+":/usr/bin:/bin")
	inst := registeredAccountSwapTestInstance(t, tmux.ProgramClaude, "claude")
	inst.Account = "ambient"
	inst.preResolvedProgram = "claude"
	gw, err := sessiongit.NewGitWorktreeFromStorage(inst.Path, inst.Path, inst.Title, "main", "", false, true)
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)
	err = inst.ValidateManualAccountSwap("work", tmux.ProgramClaude, false)
	require.ErrorContains(t, err, "launch preflight")
	require.Equal(t, tmux.ProgramClaude, inst.AgentProgram(), "admission must leave the outgoing runtime untouched")
	require.Nil(t, inst.ToInstanceData().PendingAccountSwap)
}

// A process tab whose binary has since disappeared cannot block a manual swap:
// the swap only stops its pane (#4506 review).
func TestValidateManualAccountSwapAdmitsAProcessTabWhoseBinaryIsGone(t *testing.T) {
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, tmux.ProgramClaude), []byte("#!/bin/sh\nexit 0\n"), 0700))
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	inst := registeredAccountSwapTestInstance(t, tmux.ProgramClaude, tmux.ProgramClaude)
	inst.liveness = LiveRunning
	gw, err := sessiongit.NewGitWorktreeFromStorage(inst.Path, inst.Path, inst.Title, "main", "", false, true)
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)
	missing := filepath.Join(t.TempDir(), "missing-worker")
	inst.Tabs = append(inst.Tabs, &Tab{
		ID: "worker", Name: "worker", Kind: TabKindProcess, Command: missing,
		tmux: tmux.NewTmuxSession("worker", missing),
	})

	require.NoError(t, inst.ValidateManualAccountSwap("work", tmux.ProgramClaude, false),
		"a command the swap never relaunches needs no launch preflight")
	require.Equal(t, tmux.ProgramClaude, inst.AgentProgram())
	require.Nil(t, inst.ToInstanceData().PendingAccountSwap)
}

func TestValidateManualAccountSwapAcceptsHealthySiblingBinary(t *testing.T) {
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, tmux.ProgramClaude), []byte("#!/bin/sh\nexit 0\n"), 0700))
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	inst := registeredAccountSwapTestInstance(t, tmux.ProgramClaude, tmux.ProgramClaude)
	inst.liveness = LiveRunning
	gw, err := sessiongit.NewGitWorktreeFromStorage(inst.Path, inst.Path, inst.Title, "main", "", false, true)
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)
	inst.Tabs = append(inst.Tabs, &Tab{
		ID: "worker", Name: "worker", Kind: TabKindProcess, Command: "/usr/bin/true",
		tmux: tmux.NewTmuxSession("worker", "/usr/bin/true"),
	})

	require.NoError(t, inst.ValidateManualAccountSwap("work", tmux.ProgramClaude, false))
	require.Equal(t, tmux.ProgramClaude, inst.AgentProgram())
	require.Nil(t, inst.ToInstanceData().PendingAccountSwap)
}

func TestValidateManualCrossAgentAccountSwapWritesSkillToIncomingAccount(t *testing.T) {
	for _, tc := range []struct {
		agent     string
		skillPath func(string) string
	}{
		{agent: tmux.ProgramCodex, skillPath: codexSkillPathUnder},
		{agent: tmux.ProgramGemini, skillPath: geminiSkillPathUnder},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			bin := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(bin, tc.agent), []byte("#!/bin/sh\nexit 0\n"), 0o700))
			t.Setenv("PATH", bin+":/usr/bin:/bin")
			agentHome(t)
			grantGlobalAgentSkills(t)

			cfg, err := config.LoadConfig()
			require.NoError(t, err)
			cfg.ProgramOverrides = map[string]string{tc.agent: tc.agent}
			require.NoError(t, config.SaveConfig(cfg))
			accountDir := registerAccount(t, tc.agent, "work")

			inst := accountSwapTestInstance(tmux.ProgramClaude)
			inst.Path = initTempGitRepo(t)
			gw, err := sessiongit.NewGitWorktreeFromStorage(inst.Path, inst.Path, inst.Title, "main", "", false, true)
			require.NoError(t, err)
			inst.SetGitWorktreeForTest(gw)

			require.NoError(t, inst.ValidateManualAccountSwap("work", tc.agent, true))
			require.Equal(t, tmux.ProgramClaude, inst.AgentProgram(),
				"validation must not rewrite the outgoing runtime identity")
			require.FileExists(t, tc.skillPath(accountDir),
				"the incoming agent must find the af skill in its selected account root")
		})
	}
}

func TestCheckManualAccountSwapDoesNotRecordLaunchPlan(t *testing.T) {
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, tmux.ProgramClaude), []byte("#!/bin/sh\nexit 0\n"), 0o700))
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	inst := registeredAccountSwapTestInstance(t, tmux.ProgramClaude, tmux.ProgramClaude)
	inst.liveness = LiveRunning
	gw, err := sessiongit.NewGitWorktreeFromStorage(inst.Path, inst.Path, inst.Title, "main", "", false, true)
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)

	require.NoError(t, inst.CheckManualAccountSwap("work", tmux.ProgramClaude, false))
	require.Nil(t, inst.accountSwapLaunch, "the unlocked check must not leave mutation authority behind")
	require.NoError(t, inst.ValidateManualAccountSwap("work", tmux.ProgramClaude, false))
	require.NotNil(t, inst.accountSwapLaunch, "locked admission still records the launch plan")
}

func TestValidateAccountSwapPreflightsCloudAuthenticationMode(t *testing.T) {
	inst := registeredAccountSwapTestInstance(t, tmux.ProgramClaude, "claude")
	t.Setenv("CLAUDE_CODE_USE_BEDROCK", "1")

	err := inst.ValidateAccountSwap("work")
	require.ErrorContains(t, err, "cloud mode")
	require.ErrorContains(t, err, "CLAUDE_CODE_USE_BEDROCK")
}

func TestValidateAccountSwapAdmitsAProcessTabWithAConversationSelector(t *testing.T) {
	inst := registeredAccountSwapTestInstance(t, tmux.ProgramClaude, "claude")
	inst.Tabs = append(inst.Tabs, &Tab{
		ID: "worker", Name: "worker", Kind: TabKindProcess,
		tmux: tmux.NewTmuxSession("worker", "claude --resume sibling-chat"),
	})

	require.NoError(t, inst.ValidateAccountSwap("work"),
		"the swap stops this tab and never relaunches it, so its conversation pins nothing (#4506 review)")
}

func TestValidateAccountSwapRefusesRestoredTmuxTabWithoutBinding(t *testing.T) {
	inst := registeredAccountSwapTestInstance(t, tmux.ProgramClaude, "claude")
	inst.Tabs = append(inst.Tabs, &Tab{
		ID: "worker", Name: "worker", Kind: TabKindProcess, Command: "git status --short",
	})

	err := inst.ValidateAccountSwap("work")
	require.ErrorContains(t, err, `tab "worker"`)
	require.ErrorContains(t, err, "no tmux binding",
		"preflight must reject an unrestorable sibling before the old runtime is stopped")
}

type failAccountSwapProcessPty struct {
	t       *testing.T
	cmdExec cmd_test.MockCmdExec
	name    string
}

func (p failAccountSwapProcessPty) Start(cmd *exec.Cmd) (*os.File, error) {
	if strings.Contains(cmd.String(), "new-session") && strings.Contains(cmd.String(), p.name) {
		return nil, fmt.Errorf("process restart refused")
	}
	f, err := os.CreateTemp(p.t.TempDir(), "pty-")
	if err == nil {
		_ = p.cmdExec.Run(cmd)
	}
	return f, err
}

func shortLivedProcessExec(processName string) cmd_test.MockCmdExec {
	var newSessions int
	inner := countingExec(map[string]bool{}, &newSessions)
	spawned := false
	probesAfterSpawn := 0
	return cmd_test.MockCmdExec{
		RunFunc: func(cmd *exec.Cmd) error {
			command := cmd.String()
			if strings.Contains(command, processName) {
				switch {
				case strings.Contains(command, "new-session"):
					spawned = true
				case strings.Contains(command, "has-session") && spawned:
					probesAfterSpawn++
					if probesAfterSpawn > 2 {
						return assertNoSession
					}
				}
			}
			return inner.Run(cmd)
		},
		OutputFunc: inner.Output,
	}
}

func TestRespawnForAccountSwapAcceptsProcessThatExitsAfterSuccessfulRestart(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	cfg := config.DefaultConfig()
	cfg.ProgramOverrides = map[string]string{tmux.ProgramClaude: "claude"}
	require.NoError(t, config.SaveConfig(cfg))
	_, err := agentaccount.Register(home, tmux.ProgramClaude, "work")
	require.NoError(t, err)

	const agentName = "af_swap_short_process"
	processName := agentName + tmuxTabSeparator + shellTabName
	executor := shortLivedProcessExec(processName)
	inst := lostInstanceForRecover(t, agentName, processName, executor)
	inst.mu.Lock()
	inst.Tabs[1].Kind = TabKindProcess
	inst.Tabs[1].Command = "true"
	inst.Tabs[1].tmux.SetProgram("true")
	inst.mu.Unlock()
	inst.Path = initTempGitRepo(t)
	inst.SetLimitReached(time.Time{})
	require.NoError(t, inst.BeginLimitResume())
	require.NoError(t, inst.ValidateAccountSwap("work"))
	_, err = inst.SelectAccountAutomatically("", "work")
	require.NoError(t, err)

	require.NoError(t, inst.RespawnForAccountSwap(),
		"a process that started under the selected account may complete before the replacement is validated")
	require.NoError(t, inst.ValidateAccountSwapReplacementPanes())
	stored := inst.ToInstanceData()
	require.True(t, stored.PendingAccountSwap.ReplacementPanesStarted,
		"successful pane starts must be durable proof for crash recovery")
	restored, err := FromInstanceData(stored)
	require.NoError(t, err)
	require.NoError(t, restored.ValidateAccountSwapReplacementPanes(),
		"a restart must not reinterpret a completed process as a failed launch")
}

func TestRespawnForAccountSwapPropagatesSiblingRestartFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	cfg := config.DefaultConfig()
	cfg.ProgramOverrides = map[string]string{tmux.ProgramClaude: "claude"}
	require.NoError(t, config.SaveConfig(cfg))
	_, err := agentaccount.Register(home, tmux.ProgramClaude, "work")
	require.NoError(t, err)
	const agentName = "af_swap_restart"
	const processName = agentName + "__build"
	var newSessions int
	executor := countingExec(map[string]bool{}, &newSessions)
	inst := lostInstanceForRecover(t, agentName, agentName+tmuxTabSeparator+shellTabName, executor)
	inst.mu.Lock()
	inst.Tabs[1].Kind = TabKindProcess
	inst.Tabs[1].Command = "git status --short"
	inst.Tabs[1].tmux.SetProgram("git status --short")
	inst.Tabs = append(inst.Tabs, &Tab{
		ID: "build", Name: "build", Kind: TabKindShell, Command: "/bin/sh",
		tmux: tmux.NewTmuxSessionFromSanitizedNameWithDeps(processName, "/bin/sh",
			failAccountSwapProcessPty{t: t, cmdExec: executor, name: processName}, executor),
	})
	inst.mu.Unlock()
	inst.Path = initTempGitRepo(t)
	inst.SetLimitReached(time.Time{})
	require.NoError(t, inst.BeginLimitResume())
	require.NoError(t, inst.ValidateAccountSwap("work"))
	_, err = inst.SelectAccountAutomatically("", "work")
	require.NoError(t, err)

	err = inst.RespawnForAccountSwap()
	require.ErrorContains(t, err, `tab "build"`)
	require.False(t, inst.TabAlive(0),
		"a partially restored account boundary must not leave its new agent running")
}

func TestRespawnForAccountSwapUsesThePreflightedProgramSnapshot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	cfg := config.DefaultConfig()
	cfg.ProgramOverrides = map[string]string{tmux.ProgramClaude: "claude"}
	require.NoError(t, config.SaveConfig(cfg))
	_, err := agentaccount.Register(home, tmux.ProgramClaude, "work")
	require.NoError(t, err)

	const agentName = "af_swap_frozen_launch"
	var newSessions int
	var spawns []string
	inst := lostInstanceForRecover(t, agentName, agentName+tmuxTabSeparator+shellTabName,
		recordingExec(map[string]bool{}, &newSessions, &spawns))
	inst.mu.Lock()
	inst.Tabs[1].Kind = TabKindProcess
	inst.Tabs[1].Command = "git status --short"
	inst.Tabs[1].tmux.SetProgram("git status --short")
	inst.mu.Unlock()
	inst.Path = initTempGitRepo(t)
	inst.SetLimitReached(time.Time{})
	require.NoError(t, inst.BeginLimitResume())
	require.NoError(t, inst.ValidateAccountSwap("work"))

	cfg.ProgramOverrides[tmux.ProgramClaude] = "claude --model changed-after-preflight"
	require.NoError(t, config.SaveConfig(cfg))
	_, err = inst.SelectAccountAutomatically("", "work")
	require.NoError(t, err)
	require.NoError(t, inst.RespawnForAccountSwap())
	require.NotEmpty(t, spawns)
	require.NotContains(t, spawns[0], "changed-after-preflight",
		"the stopped runtime must be replaced with the exact command admitted by preflight")
}

// RuntimeProgram records the clean base the swap actually launched, frozen at
// preflight and carried in the launch plan. A program_overrides edit between
// preflight and RespawnForAccountSwap must not leak into it: recording the
// re-resolved command would claim a command that never ran, and the next
// same-agent swap would trust that false evidence (#6049 review).
func TestRespawnForAccountSwapRecordsThePreflightedBaseNotTheReresolvedOne(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	cfg := config.DefaultConfig()
	cfg.ProgramOverrides = map[string]string{tmux.ProgramClaude: "claude"}
	require.NoError(t, config.SaveConfig(cfg))
	_, err := agentaccount.Register(home, tmux.ProgramClaude, "work")
	require.NoError(t, err)

	const agentName = "af_swap_runtime_base"
	var newSessions int
	var spawns []string
	inst := lostInstanceForRecover(t, agentName, agentName+tmuxTabSeparator+shellTabName,
		recordingExec(map[string]bool{}, &newSessions, &spawns))
	inst.mu.Lock()
	inst.Tabs[1].Kind = TabKindProcess
	inst.Tabs[1].Command = "git status --short"
	inst.Tabs[1].tmux.SetProgram("git status --short")
	inst.mu.Unlock()
	inst.Path = initTempGitRepo(t)
	inst.SetLimitReached(time.Time{})
	require.NoError(t, inst.BeginLimitResume())
	require.NoError(t, inst.ValidateAccountSwap("work"))

	cfg.ProgramOverrides[tmux.ProgramClaude] = "claude --model changed-after-preflight"
	require.NoError(t, config.SaveConfig(cfg))
	_, err = inst.SelectAccountAutomatically("", "work")
	require.NoError(t, err)
	require.NoError(t, inst.RespawnForAccountSwap())
	require.NotEmpty(t, spawns)

	recorded := inst.RuntimeProgram()
	require.NotEmpty(t, recorded, "the launched base must be recorded")
	require.NotContains(t, recorded, "changed-after-preflight",
		"RuntimeProgram must not be re-resolved from configuration at the respawn boundary")
	require.Equal(t, "claude", recorded, "RuntimeProgram records the base frozen at preflight, which is what launched")
	require.NotContains(t, spawns[0], "changed-after-preflight")
}

// In the pane-fallback state the launch base is the pane's frozen, flagged
// command. A current override that differs from it (changed BEFORE preflight)
// is not that command, so the recorded base must be DERIVED from the launched
// command — the frozen program minus af's declared flags — and never taken from
// the fresh resolution, which would leave false RuntimeProgram evidence the next
// same-agent swap refuses as an undeclared argument (#6049 review).
func TestValidateAccountSwapDerivesTheRuntimeBaseFromTheLaunchedPaneCommand(t *testing.T) {
	inst, _ := flaggedPaneSwapInstance(t)
	cfg := config.DefaultConfig()
	cfg.ProgramOverrides = map[string]string{tmux.ProgramCodex: "codex --model other"}
	require.NoError(t, config.SaveConfig(cfg))

	require.NoError(t, inst.ValidateAccountSwap("work"))
	plan := cloneAccountSwapLaunchPlan(inst.accountSwapLaunch)
	require.NotNil(t, plan)
	require.Equal(t, "codex -c check_for_update_on_startup=false", plan.base,
		"the launch base is the frozen pane command, not the current override")
	require.Equal(t, "codex", plan.runtimeBase,
		"the recorded base is the launched command minus af's declared flag, not the re-resolved override")
}

func TestStopForAccountSwapStopsEveryCredentialBearingPane(t *testing.T) {
	var mu sync.Mutex
	var killed []string
	inner := nameKeyedExec(map[string]bool{
		"af_swap":        true,
		"af_swap__shell": true,
		"af_swap__build": true,
	})
	cmdExec := cmd_test.MockCmdExec{
		RunFunc: func(cmd *exec.Cmd) error {
			if strings.Contains(cmd.String(), "kill-session") {
				mu.Lock()
				killed = append(killed, strings.Join(cmd.Args, " "))
				mu.Unlock()
			}
			return inner.Run(cmd)
		},
		OutputFunc: inner.Output,
	}
	inst := lostInstanceForRecover(t, "af_swap", "af_swap__shell", cmdExec)
	inst.mu.Lock()
	inst.Tabs = append(inst.Tabs, &Tab{
		ID: "build", Name: "build", Kind: TabKindProcess, Command: "make",
		tmux: tmux.NewTmuxSessionFromSanitizedNameWithDeps("af_swap__build", "make", nil, cmdExec),
	})
	inst.mu.Unlock()
	inst.SetLimitReached(time.Time{})
	require.NoError(t, inst.BeginLimitResume())

	require.NoError(t, inst.StopForAccountSwap())
	mu.Lock()
	joined := strings.Join(killed, "\n")
	mu.Unlock()
	for _, name := range []string{"af_swap", "af_swap__shell", "af_swap__build"} {
		require.Contains(t, joined, name, "every credential-bearing pane must be stopped before identity commit")
	}
}

func TestStopForAccountSwapDoesNotStopSiblingsAfterAgentTeardownFails(t *testing.T) {
	var mu sync.Mutex
	var killed []string
	inner := nameKeyedExec(map[string]bool{
		"af_swap":        true,
		"af_swap__shell": true,
	})
	cmdExec := cmd_test.MockCmdExec{
		RunFunc: func(cmd *exec.Cmd) error {
			if strings.Contains(cmd.String(), "kill-session") {
				joined := strings.Join(cmd.Args, " ")
				mu.Lock()
				killed = append(killed, joined)
				mu.Unlock()
				if strings.Contains(joined, "af_swap") && !strings.Contains(joined, "af_swap__shell") {
					return fmt.Errorf("agent teardown could not be confirmed")
				}
			}
			return inner.Run(cmd)
		},
		OutputFunc: inner.Output,
	}
	inst := lostInstanceForRecover(t, "af_swap", "af_swap__shell", cmdExec)
	inst.SetLimitReached(time.Time{})
	require.NoError(t, inst.BeginLimitResume())

	err := inst.StopForAccountSwap()
	require.ErrorContains(t, err, "agent")
	mu.Lock()
	joined := strings.Join(killed, "\n")
	mu.Unlock()
	require.Contains(t, joined, "af_swap", "the agent teardown must be attempted first")
	require.NotContains(t, joined, "af_swap__shell",
		"an ordinary-resume fallback needs the untouched sibling when the agent teardown is unconfirmed")
}

func TestPendingAccountSwapFencesArchiveAndHandoffButAllowsDelivery(t *testing.T) {
	newPending := func() *Instance {
		inst := accountSwapTestInstance("claude")
		_, err := inst.SelectAccountAutomatically("ambient", "work")
		require.NoError(t, err)
		inst.inFlightOp = OpNone
		return inst
	}

	archive := newPending()
	require.Equal(t, LifecycleActionNone, archive.LifecycleAction())
	require.ErrorContains(t, archive.Transition(BeginArchive()), "account swap")

	handoff := newPending()
	require.ErrorContains(t, handoff.ValidateRuntimeAction(RuntimeActionHandoff), "account swap")
	require.NoError(t, handoff.ValidateRuntimeAction(RuntimeActionResumeLimit),
		"the pending notice must remain deliverable")

	tabSpawn := newPending()
	require.ErrorContains(t, tabSpawn.TabSpawnBlocked(), "account swap",
		"a durable identity change must fence new credential-bearing panes until replacement completes")
}

// TestPendingAccountSwapHandoffAdmitsRetryAndRedirect is the #4393 deadlock
// regression and its #8145 sibling: a session whose committed account swap
// never delivered must not be bricked — every lifecycle action refuses on the
// pending marker, and the refusal's own remedy ("retry that account swap") is
// itself a refused lifecycle action. A handoff naming the swap's committed
// account (agent explicit or inherited) IS that retry: the pending-swap axis
// cannot refuse it. A handoff naming a DIFFERENT agent or account is the
// abandon #8145 admits — the stranded transaction is superseded by one the
// operator chose instead, and its commit's conclusive teardown is what proves
// the failed replacement ended before the pending record is released. Every
// other axis still applies.
func TestPendingAccountSwapHandoffAdmitsRetryAndRedirect(t *testing.T) {
	newPending := func() *Instance {
		inst := accountSwapTestInstance("claude")
		_, err := inst.SelectAccountForHandoff("ambient", "work", "claude", "claude", false, HandoffReasonManual, "", "continue the mission")
		require.NoError(t, err)
		inst.inFlightOp = OpNone
		return inst
	}

	retry := newPending()
	require.ErrorContains(t, retry.ValidateRuntimeAction(RuntimeActionHandoff), "account swap",
		"the unqualified handoff check keeps the blanket pending-swap refusal")
	require.NoError(t, retry.ValidateHandoffRuntimeAction("", "work"),
		"retrying the committed account is the remedy the refusal advertises")
	require.NoError(t, retry.ValidateHandoffRuntimeAction("claude", "work"),
		"an explicit agent equal to the recorded one is the same retry")

	// A different account, a different agent, or both is the #8145 redirect:
	// the stranded swap admits it as the honest abandon — the new
	// transaction's own committed teardown is what proves the failed
	// replacement ended before the pending record is released. A request
	// naming NO account is still a refused lifecycle action.
	require.NoError(t, newPending().ValidateHandoffRuntimeAction("", "personal"),
		"a handoff to a different account is the abandon #8145 admits")
	require.NoError(t, newPending().ValidateHandoffRuntimeAction("codex", "work"),
		"a different agent under the committed account is still a different transaction")
	require.ErrorContains(t, newPending().ValidateHandoffRuntimeAction("", ""), "account swap",
		"a handoff naming no account carries no retry or abandon")

	// A redirected swap (`--to aider` resolving to codex) commits a codex
	// pane while Program records the requested aider enum. The retry the
	// refusal advertises may spell the committed target EITHER way — the
	// requested enum or the resolved agent — because both name the same
	// committed transaction (#4430 review round 3).
	redirected := accountSwapTestInstance(tmux.ProgramAider)
	redirected.Tabs = []*Tab{newAgentTab(tmux.NewTmuxSession("swap", tmux.ProgramCodex))}
	_, selectErr := redirected.SelectAccountForHandoff("ambient", "work", tmux.ProgramAider, tmux.ProgramCodex, false, HandoffReasonManual, "", "continue the mission")
	require.NoError(t, selectErr)
	redirected.inFlightOp = OpNone
	require.NoError(t, redirected.ValidateHandoffRuntimeAction(tmux.ProgramAider, "work"),
		"the retry may name the requested enum even though the committed pane runs codex")
	require.NoError(t, redirected.ValidateHandoffRuntimeAction(tmux.ProgramCodex, "work"),
		"or the resolved agent the pane actually runs")
	require.NoError(t, redirected.ValidateHandoffRuntimeAction(tmux.ProgramGemini, "work"),
		"a third agent names a new transaction — the #8145 redirect the stranded swap admits")

	// An automatic swap has no ledger entry to retire as failed, so the
	// abandon stays manual-only: its committed target is retryable, and only
	// that target.
	auto := accountSwapTestInstance("claude")
	_, err := auto.SelectAccountAutomatically("ambient", "work")
	require.NoError(t, err)
	auto.inFlightOp = OpNone
	require.NoError(t, auto.ValidateHandoffRuntimeAction("", "work"))
	require.ErrorContains(t, auto.ValidateHandoffRuntimeAction("", "personal"), "account swap")

	// A pending marker whose target was never committed is no retry either —
	// the identity the request names has not moved, so the row stays fenced.
	stale := newPending()
	stale.Account = "ambient"
	require.ErrorContains(t, stale.ValidateHandoffRuntimeAction("", "work"), "account swap")

	// The exemption clears only the pending-swap axis, and it also owns the
	// liveness axis for a committed retry: a swap whose runtime provably died
	// under the pending record converges through this same retry (#8022) —
	// the recorded death is normalized into the handoff admission shape so
	// the committed transaction's own recovery can re-spawn under the
	// committed account. A NON-committed pending marker on a lost row keeps
	// the liveness refusal, and an in-flight operation still refuses on the
	// op fence.
	lost := newPending()
	lost.liveness = LiveLost
	require.NoError(t, lost.ValidateHandoffRuntimeAction("", "work"),
		"the committed swap's retry is the recorded-death recovery path (#8022)")

	lostUncommitted := newPending()
	lostUncommitted.liveness = LiveLost
	lostUncommitted.Account = "ambient"
	require.ErrorContains(t, lostUncommitted.ValidateHandoffRuntimeAction("", "work"), "account swap",
		"an uncommitted record still cannot decide which side owns the row")

	busy := newPending()
	busy.inFlightOp = OpReplacing
	require.ErrorContains(t, busy.ValidateHandoffRuntimeAction("", "work"), "busy")
}

// TestPendingAccountSwapHandoffAdmitsRedirectAfterFailedReplacementStart is the
// #8145 regression in its reported shape: a committed manual account swap whose
// replacement never delivered its mission — the replacement agent exited at
// start and the mission send returned no positive verdict — must not strand the
// session behind the pending-swap fence where `retry-limit --delivered` is the
// only way out. A handoff naming a DIFFERENT agent or account is the honest
// abandon the stranded swap admits; the new transaction's committed teardown —
// which runs before its identity checkpoint replaces the pending record — is
// what proves the failed replacement ended, so no second lifecycle action ever
// overlaps a replacement that may still be starting.
func TestPendingAccountSwapHandoffAdmitsRedirectAfterFailedReplacementStart(t *testing.T) {
	newStranded := func() *Instance {
		inst := accountSwapTestInstance("claude")
		_, err := inst.SelectAccountForHandoff("ambient", "work", "claude", "claude", false, HandoffReasonManual, "", "continue the mission")
		require.NoError(t, err)
		inst.inFlightOp = OpNone
		// The reported strand: the replacement's panes were spawned, so the
		// send's could-not-confirm verdict is the last durable word — the
		// agent exited on its own error before the mission could land.
		inst.pendingAccountSwap.ReplacementPanesStarted = true
		inst.pendingAccountSwap.MissionDeliveryStatus = PromptCouldNotConfirm
		return inst
	}

	// The retry arm is unchanged by the verdict: naming the committed account
	// — agent explicit or inherited — still admits the transaction's own
	// recovery.
	retry := newStranded()
	require.NoError(t, retry.ValidateHandoffRuntimeAction("", "work"))
	require.NoError(t, retry.ValidateHandoffRuntimeAction("claude", "work"))

	// The abandon arm: a different account, a different agent, or both is a
	// new transaction the stranded swap now admits.
	require.NoError(t, newStranded().ValidateHandoffRuntimeAction("", "personal"),
		"a different account is the redirect #8145 admits")
	require.NoError(t, newStranded().ValidateHandoffRuntimeAction("codex", "work"),
		"a different agent under the committed account is still a different transaction")
	require.NoError(t, newStranded().ValidateHandoffRuntimeAction("codex", "personal"),
		"a different agent under a different account is the same abandon")
	require.ErrorContains(t, newStranded().ValidateHandoffRuntimeAction("", ""), "account swap",
		"a handoff naming no account carries no retry or abandon")

	// A delivered verdict belongs to the confirm path, never the abandon: the
	// replacement already received its mission, so the transaction may only
	// retire delivered — a redirect must not overwrite that answer with
	// "failed".
	delivered := newStranded()
	delivered.pendingAccountSwap.MissionDeliveryStatus = PromptDelivered
	require.ErrorContains(t, delivered.ValidateHandoffRuntimeAction("", "personal"), "account swap")
	require.ErrorContains(t, delivered.ValidateHandoffRuntimeAction("codex", "work"), "account swap")
	require.NoError(t, delivered.ValidateHandoffRuntimeAction("", "work"),
		"the committed retry remains admitted regardless of the verdict")

	// The pre-spawn wedge — the blind-teardown strand where no replacement
	// ever started — is the same abandon: ReplacementPanesStarted stays
	// false and no mission was ever attempted.
	preSpawn := accountSwapTestInstance("claude")
	_, err := preSpawn.SelectAccountForHandoff("ambient", "work", "claude", "claude", false, HandoffReasonManual, "", "continue the mission")
	require.NoError(t, err)
	preSpawn.inFlightOp = OpNone
	require.NoError(t, preSpawn.ValidateHandoffRuntimeAction("", "personal"))
	require.NoError(t, preSpawn.ValidateHandoffRuntimeAction("codex", "work"))
}

// TestPendingAccountSwapHandoffRedirectMarksSupersededSwapFailed is the record
// half of #8145: the redirect's identity commit retires the stranded swap's
// ledger entry as FAILED — never delivered — carrying the conversation
// outcome its pending record still held, and installs the redirect's own
// pending transaction in its place. `retry-limit --delivered` can never
// answer the superseded swap delivered: the pending record it would confirm
// no longer exists, and the ledger entry says the transaction failed.
func TestPendingAccountSwapHandoffRedirectMarksSupersededSwapFailed(t *testing.T) {
	inst := accountSwapTestInstance("claude")
	_, err := inst.SelectAccountForHandoff("ambient", "work", "claude", "claude", false, HandoffReasonManual, "", "continue the mission")
	require.NoError(t, err)
	inst.inFlightOp = OpNone
	inst.pendingAccountSwap.ReplacementPanesStarted = true
	inst.pendingAccountSwap.MissionDeliveryStatus = PromptCouldNotConfirm
	inst.pendingAccountSwap.CarriedConversationID = "carried-id"
	inst.pendingAccountSwap.CarrySourceAccount = "ambient"

	// The redirect's commit, fenced the way handoffAccount's swap is.
	inst.inFlightOp = OpRespawning
	_, err = inst.SelectAccountForHandoff("work", "personal", "codex", "codex", true, HandoffReasonManual, "", "continue the mission")
	require.NoError(t, err)

	h := inst.Tabs[0].Handoffs
	require.Len(t, h, 2)
	require.Equal(t, "work", h[0].ToAccount)
	require.NotEmpty(t, h[0].Failed,
		"the superseded swap must retire failed, never delivered")
	require.Contains(t, h[0].Failed, `"personal"`,
		"the failed verdict names the handoff that superseded it")
	require.True(t, h[0].Conversation.Carried,
		"the superseded entry keeps the conversation outcome its record held")
	require.Empty(t, h[1].Failed, "the redirect's own entry is not failed")
	require.Equal(t, "personal", h[1].ToAccount)

	_, to, pending := inst.PendingAccountSwap()
	require.True(t, pending)
	require.Equal(t, "personal", to,
		"the pending record is the redirect's own transaction, not the abandoned one")
}

// TestPendingAccountSwapHandoffRedirectRollbackRestoresSupersededSwap pins the
// unwind half of #8145: a redirect whose identity checkpoint fails to persist
// rolls back through RevertHandoff + RestoreAccountSelectionUnderResumeFence —
// and the stranded swap it superseded must come back WHOLE: its ledger entry
// unmarked, because the handoff the mark named no longer exists, and its
// pending record restored, because the abandoned transaction's delivery
// obligation was never the redirect's to lose.
func TestPendingAccountSwapHandoffRedirectRollbackRestoresSupersededSwap(t *testing.T) {
	inst := accountSwapTestInstance("claude")
	_, err := inst.SelectAccountForHandoff("ambient", "work", "claude", "claude", false, HandoffReasonManual, "", "continue the mission")
	require.NoError(t, err)
	inst.inFlightOp = OpNone
	inst.pendingAccountSwap.ReplacementPanesStarted = true
	inst.pendingAccountSwap.MissionDeliveryStatus = PromptCouldNotConfirm

	// The redirect's commit, fenced the way handoffAccount's swap is.
	inst.inFlightOp = OpRespawning
	swap, err := inst.SelectAccountForHandoff("work", "personal", "codex", "codex", true, HandoffReasonManual, "", "continue the mission")
	require.NoError(t, err)

	// The checkpoint's persist then failed: the rollback pair the daemon's
	// settle closure runs, in its order.
	previousConversation := swap.From
	require.NoError(t, inst.RevertHandoff(swap))
	require.NoError(t, inst.RestoreAccountSelectionUnderResumeFence(
		"work", "claude", false, previousConversation, swap.SupersededPending()))

	h := inst.Tabs[0].Handoffs
	require.Len(t, h, 1,
		"the rolled-back redirect's own entry is gone with its transaction")
	require.Empty(t, h[0].Failed,
		"the stranded swap's entry is unmarked — the superseding handoff never committed")
	_, to, pending := inst.PendingAccountSwap()
	require.True(t, pending,
		"the stranded swap's own obligation returns with the rollback")
	require.Equal(t, "work", to)
	require.True(t, inst.pendingAccountSwap.Manual)
	require.Equal(t, PromptCouldNotConfirm, inst.pendingAccountSwap.MissionDeliveryStatus,
		"the restored record keeps the verdict its delivery attempt reached")
	require.True(t, inst.pendingAccountSwap.ReplacementPanesStarted)
}

// TestValidateManualAccountSwapSameLabelRedirectUsesIncomingNamespace pins the
// namespace discriminator of #8145 (Codex review): a redirect to a DIFFERENT
// agent may reuse the superseded manual swap's account label
// (pending.To == name). Before the fix, launch preflight forced the superseded
// record's namespace over the incoming launch's whenever the labels matched,
// and refuseAccountAgentDrift refused the new agent's launch — re-wedging the
// exact escape the redirect arm admits. The committed retry, which revalidates
// with manual=false, must keep consulting the recorded namespace
// (TestValidateAccountSwapCommittedRetryUsesRecordedNamespace above).
func TestValidateManualAccountSwapSameLabelRedirectUsesIncomingNamespace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	cfg := config.DefaultConfig()
	cfg.ProgramOverrides = map[string]string{tmux.ProgramCodex: "codex"}
	require.NoError(t, config.SaveConfig(cfg))
	_, err := agentaccount.Register(home, tmux.ProgramClaude, "work")
	require.NoError(t, err)
	_, err = agentaccount.Register(home, tmux.ProgramCodex, "work")
	require.NoError(t, err)

	inst := accountSwapTestInstance(tmux.ProgramClaude)
	inst.Path = initTempGitRepo(t)
	gw, err := sessiongit.NewGitWorktreeFromStorage(inst.Path, inst.Path, inst.Title, "main", "", false, true)
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)
	// The stranded committed swap: claude -> account work, never delivered.
	_, err = inst.SelectAccountForHandoff("", "work", tmux.ProgramClaude, tmux.ProgramClaude, false,
		HandoffReasonManual, "head", "")
	require.NoError(t, err)
	require.Equal(t, tmux.ProgramClaude, inst.PendingAccountSwapAgent())

	// codex binary shim for the launch preflight.
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, tmux.ProgramCodex), []byte("#!/bin/sh\nexit 0\n"), 0o700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	// The redirect: --to codex --account work — same label, different agent.
	require.NoError(t, inst.ValidateManualAccountSwap("work", tmux.ProgramCodex, true),
		"a same-label cross-agent redirect must resolve in the incoming agent's registry")
	require.NotNil(t, inst.accountSwapLaunch)
	require.True(t, strings.HasPrefix(inst.accountSwapLaunch.program, tmux.ProgramCodex),
		"the redirect launches the incoming agent, got %q", inst.accountSwapLaunch.program)
}

// TestPendingAccountSwapRecoveryAdmitsTheCommittedRetryOnAGoneRuntime is the
// #8022 convergence: a session recorded Lost/Dead under a committed pending
// swap is no longer verb-less — the lifecycle projection offers Restore, and
// the transaction's own recovery enters through the same begins the healthy
// wedge uses: the --account retry's handoff admission, BeginManualAccountSwap
// (the manual committed retry), and BeginLimitResume (the resume-limit-axis
// retry). Each normalizes the recorded death into the admission shape its
// action requires rather than refusing on a liveness the recovery's own probe
// is about to re-decide.
func TestPendingAccountSwapRecoveryAdmitsTheCommittedRetryOnAGoneRuntime(t *testing.T) {
	newPending := func() *Instance {
		inst := accountSwapTestInstance("claude")
		_, err := inst.SelectAccountForHandoff("ambient", "work", "claude", "claude", false, HandoffReasonManual, "", "continue the mission")
		require.NoError(t, err)
		inst.inFlightOp = OpNone
		return inst
	}

	for _, dead := range []Liveness{LiveLost, LiveDead} {
		lost := newPending()
		lost.liveness = dead
		// The verb a recorded-dead pending row projects is Restore — routing
		// to the committed swap's recovery — on BOTH halves of the shared
		// predicate (the domain read and the serialized projection).
		require.Equal(t, LifecycleActionRestore, lost.LifecycleAction())
		require.Equal(t, LifecycleActionRestore, lost.ToInstanceData().LifecycleAction)

		require.NoError(t, lost.ValidateHandoffRuntimeAction("", "work"))
		require.NoError(t, lost.BeginManualAccountSwap())
		lost.inFlightOp = OpNone
		require.NoError(t, lost.BeginLimitResume())
		lost.inFlightOp = OpNone
	}

	// Live rows behave exactly as before the fix: the pending fence still
	// hides every lifecycle verb while the committed retry alone is admitted.
	live := newPending()
	require.Equal(t, LifecycleActionNone, live.LifecycleAction())
	require.Equal(t, LifecycleActionNone, live.ToInstanceData().LifecycleAction)

	// An UNCOMMITTED pending marker on a dead row projects no restore verb at
	// all — the restore fork always refuses on a record that cannot prove
	// commitment, so projecting Restore would offer a door that cannot open —
	// and the begins keep their ordinary refusals.
	uncommitted := newPending()
	uncommitted.liveness = LiveLost
	uncommitted.Account = "ambient"
	require.Equal(t, LifecycleActionNone, uncommitted.LifecycleAction(),
		"restore always refuses an uncommitted record — the verb must not be projected")
	require.Equal(t, LifecycleActionNone, uncommitted.ToInstanceData().LifecycleAction)
	require.ErrorContains(t, uncommitted.ValidateHandoffRuntimeAction("", "work"), "account swap")
	require.ErrorContains(t, uncommitted.BeginManualAccountSwap(), "account swap")
	require.ErrorContains(t, uncommitted.BeginLimitResume(), "not blocked on a usage limit")
}

// TestPendingAccountSwapRefusalsNameAccountsAndRetry is the #6773 property for
// the committed-swap fence: every refusal on the same condition must say why
// AND what to do next. The next step is the one request the fence admits — a
// handoff naming the swap's committed account
// (TestPendingAccountSwapHandoffAdmitsOnlySameTargetRetry) — so each refusal
// names that retry with the accounts it commits between, instead of "retry
// that account swap" with neither spelled out.
func TestPendingAccountSwapRefusalsNameAccountsAndRetry(t *testing.T) {
	newPending := func() *Instance {
		inst := accountSwapTestInstance("claude")
		_, err := inst.SelectAccountForHandoff("work", "personal", "claude", "claude", false, HandoffReasonManual, "", "continue the mission")
		require.NoError(t, err)
		inst.inFlightOp = OpNone
		return inst
	}

	for _, tc := range []struct {
		name   string
		refuse func(*Instance) error
	}{
		{"archive", func(i *Instance) error { return i.Transition(BeginArchive()) }},
		{"lifecycle action", func(i *Instance) error { return i.ValidateRuntimeAction(RuntimeActionHandoff) }},
		{"tab spawn", func(i *Instance) error { return i.TabSpawnBlocked() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.refuse(newPending())
			require.Error(t, err)
			require.Contains(t, err.Error(), `"work"`,
				"the refusal must name the committed swap's outgoing account")
			require.Contains(t, err.Error(), `"personal"`,
				"the refusal must name the committed swap's target account")
			require.Contains(t, err.Error(), "af sessions handoff --account personal -- swap",
				"the refusal must name the one request that discharges the committed swap")
		})
	}
}

// TestPendingAccountSwapRefusalNamesAmbientSource covers the same refusal when
// the committed swap leaves the ambient identity: From is empty there, and the
// message must still say where the identity is coming FROM rather than quoting
// an empty string.
func TestPendingAccountSwapRefusalNamesAmbientSource(t *testing.T) {
	inst := accountSwapTestInstance("claude")
	_, err := inst.SelectAccountAutomatically("", "work")
	require.NoError(t, err)
	inst.inFlightOp = OpNone

	err = inst.ValidateRuntimeAction(RuntimeActionHandoff)
	require.Error(t, err)
	require.Contains(t, err.Error(), "ambient",
		"a swap out of the ambient identity must still name its source")
	require.Contains(t, err.Error(), "af sessions handoff --account work -- swap")
}

type captureAccountSwapEnvironmentPty struct {
	cmd *exec.Cmd
}

func (p *captureAccountSwapEnvironmentPty) Start(command *exec.Cmd) (*os.File, error) {
	p.cmd = command
	return nil, fmt.Errorf("stop after capturing recovered launch environment")
}

func TestSynchronizeAccountSwapRuntimeMetadataRestoresSessionEnvPassthrough(t *testing.T) {
	const passthrough = "AF_TEST_ACCOUNT_SWAP_RECOVERY_TOKEN"
	t.Setenv(passthrough, "recovered-value")
	inst := registeredAccountSwapTestInstance(t, tmux.ProgramClaude, "claude")
	cfg, err := config.LoadConfig()
	require.NoError(t, err)
	cfg.SessionEnvPassthrough = []string{passthrough}
	require.NoError(t, config.SaveConfig(cfg))

	require.NoError(t, inst.ValidateAccountSwap("work"))
	_, err = inst.SelectAccountAutomatically("", "work")
	require.NoError(t, err)
	inst.EndLimitResume()
	stored := inst.ToInstanceData().ForStorage()
	stored.Worktree = GitWorktreeData{
		RepoPath: inst.Path, WorktreePath: inst.Path,
		SessionName: inst.Title, BranchName: "main", ExternalWorktree: true,
	}
	restored, err := FromInstanceData(stored)
	require.NoError(t, err)

	pty := &captureAccountSwapEnvironmentPty{}
	execu := cmd_test.MockCmdExec{
		RunFunc: func(*exec.Cmd) error { return fmt.Errorf("session not found") },
		OutputFunc: func(*exec.Cmd) ([]byte, error) {
			return nil, nil
		},
	}
	recoveredTmux := tmux.NewTmuxSessionWithDeps("recovered-account-swap", "claude", pty, execu)
	restored.mu.Lock()
	restored.Tabs[0].tmux = recoveredTmux
	restored.mu.Unlock()

	require.NoError(t, restored.SynchronizeAccountSwapRuntimeMetadata())
	require.Error(t, recoveredTmux.Start(t.TempDir()))
	require.NotNil(t, pty.cmd, "the recovered pane never reached its launch environment")
	require.Contains(t, pty.cmd.Env, passthrough+"=recovered-value",
		"retiring the recovery marker must not make later tabs forget configured passthrough variables")
}

// #7087 review, P3: a row restored with a pending swap never runs Provision, so
// the environment the swap's settle applies is the only resolution its agent
// handle and worktree get. It is recorded as one: the first tab after the swap
// settles builds from it and reads no config, rather than being refused while
// the box is loaded.
func TestSettledSwapMarksTheEnvironmentItRestoredAsResolved(t *testing.T) {
	const passthrough = "AF_TEST_SETTLED_SWAP_RESOLVED"
	inst := registeredAccountSwapTestInstance(t, tmux.ProgramClaude, "claude")
	cfg, err := config.LoadConfig()
	require.NoError(t, err)
	cfg.SessionEnvPassthrough = []string{passthrough}
	require.NoError(t, config.SaveConfig(cfg))
	require.NoError(t, inst.ValidateAccountSwap("work"))
	_, err = inst.SelectAccountAutomatically("", "work")
	require.NoError(t, err)
	inst.EndLimitResume()
	stored := inst.ToInstanceData().ForStorage()
	stored.Worktree = GitWorktreeData{
		RepoPath: inst.Path, WorktreePath: inst.Path,
		SessionName: inst.Title, BranchName: "main", ExternalWorktree: true,
	}
	restored, err := FromInstanceData(stored)
	require.NoError(t, err)
	agentTmux := tmux.NewTmuxSessionWithDeps("settled-account-swap", "claude", &captureAccountSwapEnvironmentPty{},
		cmd_test.MockCmdExec{RunFunc: func(*exec.Cmd) error { return fmt.Errorf("session not found") }})
	restored.mu.Lock()
	restored.Tabs[0].tmux = agentTmux
	gw := restored.gitWorktree
	restored.mu.Unlock()
	require.NotNil(t, gw, "precondition: the row carries its worktree")

	require.NoError(t, restored.SynchronizeAccountSwapRuntimeMetadata())

	require.Same(t, agentTmux, restored.envResolvedTmux.Load(), "the settled agent handle is resolved")
	require.Same(t, gw, restored.envResolvedWorktree.Load(), "the worktree is resolved")
	require.Contains(t, gw.HookEnvironment(), passthrough, "with the list the settle applied")
}

// flaggedPaneSwapInstance is a limit-blocked, automatic-swap session whose agent
// pane already carries af's own injected codex startup-update-check flag — the
// post-#5433 shape — recorded with its generatedArgs declaration, and whose
// durable runtime-program evidence is empty (the pane-fallback state after an
// unverified reattach, a launch whose pane query failed, or a record predating
// runtime-program evidence). Returns the instance and the registered "work"
// account directory.
func flaggedPaneSwapInstance(t *testing.T) (*Instance, string) {
	t.Helper()
	return flaggedPaneSwapOsInstance(t, false)
}

func flaggedPaneSwapOsInstance(t *testing.T, ambientProviderHome bool) (*Instance, string) {
	t.Helper()
	if ambientProviderHome {
		carryAmbientProviderHomes(t)
	} else {
		t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	}
	cfg := config.DefaultConfig()
	cfg.ProgramOverrides = map[string]string{tmux.ProgramCodex: tmux.ProgramCodex}
	require.NoError(t, config.SaveConfig(cfg))
	target := registerAccount(t, tmux.ProgramCodex, "work")
	inst := accountSwapTestInstanceWithProgram(tmux.ProgramCodex)
	inst.Path = initTempGitRepo(t)
	gw, err := sessiongit.NewGitWorktreeFromStorage(inst.Path, inst.Path, inst.Title, "main", "", false, true)
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)

	const flagged = "codex -c check_for_update_on_startup=false"
	ts := tmux.NewTmuxSession(inst.Title, flagged)
	setLaunchProgram(ts, flagged, sessionenv.AccountLaunchProof{
		GeneratedArgs: []string{"-c", "check_for_update_on_startup=false"},
	})
	inst.mu.Lock()
	inst.Tabs = []*Tab{newAgentTab(ts)}
	inst.runtimeProgram = ""
	if inst.runtimePID != 0 || inst.runtimeStartID != 0 {
		inst.runtimeEvidenceGeneration.Add(1)
		inst.runtimePID = 0
		inst.runtimeStartID = 0
	}
	inst.mu.Unlock()
	require.Empty(t, inst.RuntimeProgram(), "the pane-fallback state has no runtime-program evidence")
	require.Equal(t, flagged, inst.ResolvedPaneProgram(),
		"the pane's frozen command carries af's injected flag")
	require.Equal(t, []string{"-c", "check_for_update_on_startup=false"}, inst.ResolvedPaneGeneratedArgs(),
		"the pane still records the declaration af authored for the injected flag")
	return inst, target
}

// accountSwapTestInstanceWithProgram returns an accountSwapTestInstance for
// the given agent program, isolating the session's agent tab from any sessions
// already pinned in shared test state.
func accountSwapTestInstanceWithProgram(program string) *Instance {
	inst := accountSwapTestInstance(program)
	inst.Tabs = []*Tab{newAgentTab(tmux.NewTmuxSession("swap", program))}
	return inst
}

// TestValidateAccountSwapAdmitsCodexPaneFallbackFreshPan is the #5433
// regression: when the swap base falls back to the pane's frozen program
// (RuntimeProgram evidence empty) and that program already carries af's own
// injected update-check flag, the fresh plan leaves base == final and a
// recomputed proof declares nothing — so ApplyAccount named af's flag as an
// undeclared user argument and the swap was refused. Seeding the proof from the
// pane's recorded declaration vouches for af's own word and admits the swap.
func TestValidateAccountSwapAdmitsCodexPaneFallbackFreshPlan(t *testing.T) {
	inst, _ := flaggedPaneSwapInstance(t)

	require.NoError(t, inst.ValidateAccountSwap("work"),
		"a fresh swap whose base is af's flagged pane program proceeds after declaring af's flag")
	plan := cloneAccountSwapLaunchPlan(inst.accountSwapLaunch)
	require.NotNil(t, plan)
	require.Equal(t, "codex -c check_for_update_on_startup=false", plan.base,
		"the swap base is the flagged pane program the fallback selected")
	require.Equal(t, "codex -c check_for_update_on_startup=false", plan.program,
		"a fresh plan with the flag already present re-injects nothing")
	require.Equal(t, []string{"-c", "check_for_update_on_startup=false"}, plan.proof.GeneratedArgs,
		"the proof declares af's flag from the pane's recording the extension case cannot produce itself")
}

// TestValidateAccountSwapAdmitsCodexPaneFallbackCarryPlan is the carry variant
// of the #5433 regression: the same pane-fallback base, but the swap resumes the
// outgoing codex conversation — ResumeProgramWithConversationID splices
// `resume <id>` after the global -c option (the position codex's grammar
// requires), so the splice is a positional extension of the flagged base. The
// proof must still seed the pane's recorded flag declaration, because the
// recompute alone describes only the appended resume words and leaves af's own
// flag undeclared.
func TestValidateAccountSwapAdmitsCodexPaneFallbackCarryPlan(t *testing.T) {
	inst, target := flaggedPaneSwapOsInstance(t, true)
	source := registerAccount(t, tmux.ProgramCodex, "old")
	inst.Account, inst.accountAutoSelected = "old", true
	recordOutgoingConversation(t, inst, tmux.ProgramCodex, carryTestID)
	rel := codexRolloutRel(carryTestID)
	writeCarryFile(t, source, rel, codexRollout(inst.GetWorktreePath()))

	require.NoError(t, inst.ValidateAccountSwap("work"),
		"a carried swap that resumes the outgoing codex conversation must still be provable")
	plan := cloneAccountSwapLaunchPlan(inst.accountSwapLaunch)
	require.NotNil(t, plan)
	require.NotNil(t, plan.carry, "a same-agent swap with a recorded codex conversation must carry it")
	// ResumeProgramWithConversationID skips the global -c option and splices
	// `resume <id>` after it — `codex -c k=v resume <id>` — so the flag stays
	// before the subcommand (the placement codex's grammar requires) and the
	// resume words append after it. injectSystemPrompt leaves the flag in place
	// because it is already present.
	require.Equal(t, "codex -c check_for_update_on_startup=false resume "+carryTestID, plan.program,
		"the resume splice lands after the global option, keeping the flag before the subcommand")
	require.Equal(t,
		[]string{"-c", "check_for_update_on_startup=false", "resume", carryTestID},
		plan.proof.GeneratedArgs,
		"the proof declares the recorded flag and the appended resume words")
	// The recorded runtime base is the launched BASE minus af's declared flag —
	// never the carry's `resume <id>`, which is added on top at launch. Recording
	// the resumed command would make the next same-agent swap refuse it as pinning
	// an existing conversation, and recording nothing would leave that fallback
	// (#6049 review).
	require.Equal(t, tmux.ProgramCodex, plan.runtimeBase,
		"a carried pane-fallback swap still records a reusable, selector-free base")
	require.Empty(t, tmux.ConversationSelectorArgs(plan.runtimeBase))

	// The proof must satisfy the account boundary, the same check the
	// ApplyAccount step inside validateAccountSwapPlan just passed.
	scope := sessionenv.Account{Agent: tmux.ProgramCodex, Name: "work", Dir: target, GeneratedArgs: plan.proof.GeneratedArgs}
	_, err := sessionenv.ApplyAccount(nil, plan.program, scope)
	require.NoError(t, err, "the declared flag and resume words must satisfy the account boundary")

	// Without the seeding the swap is still refused — proving the fix is what
	// admits it, not a coincidental accept. GeneratedArgsBetween describes only
	// the appended resume words, leaving the pane's recorded flag undeclared,
	// so ApplyAccount refuses the flag as a user argument the proof did not
	// vouch for.
	unproof := sessionenv.AccountLaunchProof{}
	if p, ok := sessionenv.GenerateAccountLaunchProof(plan.base, plan.program, nil); ok {
		unproof = p
	}
	require.Equal(t, []string{"resume", carryTestID}, unproof.GeneratedArgs,
		"a recompute with no trusted base args describes the appended resume words but not af's flag")
	unscoped := sessionenv.Account{Agent: tmux.ProgramCodex, Name: "work", Dir: target, GeneratedArgs: unproof.GeneratedArgs}
	_, err = sessionenv.ApplyAccount(nil, plan.program, unscoped)
	require.Error(t, err, "the recompute omits the flag, so the account boundary refuses it as undeclared")
}

// TestValidateAccountSwapAdmitsCodexPaneFallbackControlRuntimeBase confirms the
// pane-fallback fix does not regress the contrasting case the bug report names
// as the control: identical flagged pane program, but runtime-program evidence
// points at the clean base. The swap must keep succeeding exactly as before,
// the fresh and carry shapes alike — the fix is scoped to the pane-fallback
// base and must not seed the recorded decl when RuntimeProgram evidence is set.
func TestValidateAccountSwapAdmitsCodexPaneFallbackControlRuntimeBase(t *testing.T) {
	carryAmbientProviderHomes(t)
	cfg := config.DefaultConfig()
	cfg.ProgramOverrides = map[string]string{tmux.ProgramCodex: tmux.ProgramCodex}
	require.NoError(t, config.SaveConfig(cfg))
	target := registerAccount(t, tmux.ProgramCodex, "work")
	inst := accountSwapTestInstanceWithProgram(tmux.ProgramCodex)
	inst.Path = initTempGitRepo(t)
	gw, err := sessiongit.NewGitWorktreeFromStorage(inst.Path, inst.Path, inst.Title, "main", "", false, true)
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)

	const flagged = "codex -c check_for_update_on_startup=false"
	ts := tmux.NewTmuxSession(inst.Title, flagged)
	setLaunchProgram(ts, flagged, sessionenv.AccountLaunchProof{
		GeneratedArgs: []string{"-c", "check_for_update_on_startup=false"},
	})
	inst.mu.Lock()
	inst.Tabs = []*Tab{newAgentTab(ts)}
	inst.setRuntimeEvidenceLocked(tmux.ProgramCodex, 0, 0)
	inst.mu.Unlock()
	require.Equal(t, tmux.ProgramCodex, inst.RuntimeProgram(),
		"the control base is the clean runtime program, evidence present")

	require.NoError(t, inst.ValidateAccountSwap("work"),
		"runtime evidence routes the proof off the flagged pane and the swap proceeds exactly as before")
	plan := cloneAccountSwapLaunchPlan(inst.accountSwapLaunch)
	require.NotNil(t, plan)
	require.Equal(t, tmux.ProgramCodex, plan.base,
		"the swap base is the clean runtime program, not the flagged pane")
	require.Equal(t, []string{"-c", "check_for_update_on_startup=false"}, plan.proof.GeneratedArgs,
		"a clean base describes the injected flag as an ordinary trailing extension")
	_ = target
}

// TestAccountLaunchProofSeedsRecordedTrustedExecutableNotInferred is the
// #5479 review's executable-provenance finding: an untrusted absolute override
// (e.g. a repository-controlled /worktree/tools/codex) records an empty
// TrustedExecutable deliberately, because the path is not af's built-in
// detection. Generating the launch proof from the pane's recorded declaration
// must carry that empty provenance, not infer the base's first word as trusted
// — otherwise the account boundary accepts the repository-controlled
// executable and exposes the selected credential directory to it. The recorded
// detected path is kept the same way.
func TestAccountLaunchProofSeedsRecordedTrustedExecutableNotInferred(t *testing.T) {
	declared := []string{"-c", "check_for_update_on_startup=false"}

	// An untrusted absolute override: the pane recorded the injected flag but
	// deliberately left TrustedExecutable empty. The proof must carry that
	// empty provenance so the account boundary refuses the path-qualified
	// executable, exactly as a fresh launch would.
	untrustedBase := "/worktree/tools/codex -c check_for_update_on_startup=false"
	untrustedProof := accountLaunchProof(untrustedBase, untrustedBase, false, declared, "")
	require.Empty(t, untrustedProof.TrustedExecutable,
		"an untrusted absolute override records an empty TrustedExecutable; the proof must not infer the base's first word")
	require.Equal(t, declared, untrustedProof.GeneratedArgs,
		"the recorded declaration is the proof regardless of executable provenance")
	err := sessionenv.ValidateAccountCommand(untrustedBase, sessionenv.Account{
		Agent: tmux.ProgramCodex, Name: "work", Dir: "/afhome/accounts/codex/work",
		TrustedExecutable: untrustedProof.TrustedExecutable, GeneratedArgs: untrustedProof.GeneratedArgs,
	})
	require.Error(t, err,
		"the account boundary refuses a path-qualified executable whose exact path did not come from af's built-in detection")

	// A built-in detected absolute path records that path as the TrustedExecutable;
	// the proof carries it so the boundary trusts exactly what af detected.
	const detected = "/opt/af-detected/codex"
	trustedBase := detected + " -c check_for_update_on_startup=false"
	trustedProof := accountLaunchProof(trustedBase, trustedBase, false, declared, detected)
	require.Equal(t, detected, trustedProof.TrustedExecutable,
		"a built-in detected path is the provenance the proof carries, not a re-derivation from the base string")
	require.Equal(t, declared, trustedProof.GeneratedArgs)
	require.NoError(t, sessionenv.ValidateAccountCommand(trustedBase, sessionenv.Account{
		Agent: tmux.ProgramCodex, Name: "work", Dir: "/afhome/accounts/codex/work",
		TrustedExecutable: trustedProof.TrustedExecutable, GeneratedArgs: trustedProof.GeneratedArgs,
	}), "the detected path is exactly what the boundary trusts")
}
