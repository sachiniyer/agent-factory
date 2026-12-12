package session

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// detailCodexOverride is the exact override an account-scoped codex session was
// refused for (#8382).
const detailCodexOverride = "codex --dangerously-bypass-approvals-and-sandbox --dangerously-bypass-hook-trust"

// allowedArgsInstance is a local session of agent on its registered account
// "work", with the given override and no pane yet.
func allowedArgsInstance(t *testing.T, agent, override string) (inst *Instance, accountDir string) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	cfg := config.DefaultConfig()
	cfg.ProgramOverrides = map[string]string{agent: override}
	require.NoError(t, config.SaveConfig(cfg))
	accountDir = registerAccount(t, agent, "work")
	inst = accountSwapTestInstanceWithProgram(agent)
	inst.Path = initTempGitRepo(t)
	gw, err := sessiongit.NewGitWorktreeFromStorage(inst.Path, inst.Path, inst.Title, "main", "", false, true)
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)
	inst.Account = "work"
	return inst, accountDir
}

// Creating an account-scoped session through the real launch plan: af adds its
// own words to the user's command, the boundary admits the result, and the
// account is what the agent sees. codex is the case that mattered most, because
// af's words land AHEAD of the user's there.
func TestCreateLaunchCarriesAllowedArgumentsOnAnAccount(t *testing.T) {
	for _, tc := range []struct{ name, agent, override, wantPrefix, configVar string }{
		{"the Detail repro", tmux.ProgramCodex, detailCodexOverride,
			"codex -c check_for_update_on_startup=false --dangerously-bypass-approvals-and-sandbox --dangerously-bypass-hook-trust", "CODEX_HOME"},
		{"codex approval and sandbox values", tmux.ProgramCodex, "codex -a never --sandbox=workspace-write",
			"codex -c check_for_update_on_startup=false -a never --sandbox=workspace-write", "CODEX_HOME"},
		{"claude bypass", tmux.ProgramClaude, "claude --dangerously-skip-permissions",
			"claude --dangerously-skip-permissions --session-id ", "CLAUDE_CONFIG_DIR"},
		{"claude permission mode", tmux.ProgramClaude, "claude --permission-mode acceptEdits",
			"claude --permission-mode acceptEdits --session-id ", "CLAUDE_CONFIG_DIR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst, accountDir := allowedArgsInstance(t, tc.agent, tc.override)
			plan, err := (&LocalBackend{}).prepareCreateLaunch(inst)
			require.NoError(t, err)
			require.Contains(t, plan.program, tc.wantPrefix)
			scoped, err := sessionenv.ApplyAccount([]string{"PATH=/usr/bin"}, plan.program, sessionenv.Account{
				Agent: tc.agent, Name: "work", Dir: accountDir, GeneratedArgs: plan.accountProof.GeneratedArgs,
			})
			require.NoError(t, err, "the pane applies the same boundary to the same command")
			require.Equal(t, accountDir, envLookup(t, scoped, tc.configVar))
		})
	}
}

// The same path still refuses an argument that can move the session to another
// identity, and says what is allowed.
func TestCreateLaunchRefusesIdentityArgumentsOnAnAccount(t *testing.T) {
	for _, tc := range []struct{ agent, override, blamed string }{
		{tmux.ProgramCodex, detailCodexOverride + " --profile other", `undeclared arguments "--profile" "other";`},
		{tmux.ProgramCodex, "codex -a never -c cli_auth_credentials_store=keyring", `undeclared arguments "-c" "cli_auth_credentials_store=keyring";`},
		{tmux.ProgramClaude, "claude --dangerously-skip-permissions --settings /repo/auth.json", `undeclared arguments "--settings" "/repo/auth.json";`},
	} {
		t.Run(tc.override, func(t *testing.T) {
			inst, _ := allowedArgsInstance(t, tc.agent, tc.override)
			_, err := (&LocalBackend{}).prepareCreateLaunch(inst)
			require.ErrorContains(t, err, "cannot create account-scoped session")
			require.ErrorContains(t, err, tc.blamed)
			require.ErrorContains(t, err, "usage-limits/#run-unattended-on-an-account")
		})
	}
}

// A restore resumes the recorded conversation, so af's block grows in front of
// the user's flags. The session must come back on its account.
func TestResumeLaunchCarriesAllowedArgumentsOnAnAccount(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	for _, tc := range []struct{ agent, override string }{
		{tmux.ProgramCodex, detailCodexOverride},
		{tmux.ProgramCodex, "env codex -a never"},
		{tmux.ProgramClaude, "claude --permission-mode plan"},
	} {
		t.Run(tc.override, func(t *testing.T) {
			resumed, ok := tmux.ResumeProgramWithConversationID(tc.override, tc.agent, carryTestID)
			require.True(t, ok)
			final := injectSystemPrompt(resumed, skillTarget{}, fullGuidanceCaps)
			proof := accountLaunchProof(tc.override, final, false, nil, "")
			require.Contains(t, proof.GeneratedArgs, carryTestID)
			require.NoError(t, sessionenv.ValidateAccountCommand(final, sessionenv.Account{
				Agent: tc.agent, Name: "work", GeneratedArgs: proof.GeneratedArgs,
			}), final)
		})
	}
}

// An account swap of a running codex session, from both bases it can start at:
// the clean command af recorded at launch, and the pane's own program when that
// record is missing (#5433). Both keep the user's flags.
func TestAccountSwapCarriesAllowedArguments(t *testing.T) {
	const paneProgram = "codex -c check_for_update_on_startup=false --dangerously-bypass-approvals-and-sandbox --dangerously-bypass-hook-trust"
	startup := []string{"-c", "check_for_update_on_startup=false"}
	for _, tc := range []struct{ name, runtimeProgram string }{
		{"recorded launch command", detailCodexOverride},
		{"pane program only", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst, _ := allowedArgsInstance(t, tmux.ProgramCodex, detailCodexOverride)
			inst.Account = ""
			ts := tmux.NewTmuxSession(inst.Title, paneProgram)
			setLaunchProgram(ts, paneProgram, sessionenv.AccountLaunchProof{GeneratedArgs: startup})
			inst.mu.Lock()
			inst.Tabs = []*Tab{newAgentTab(ts)}
			inst.setRuntimeEvidenceLocked(tc.runtimeProgram, 0, 0)
			inst.mu.Unlock()

			require.NoError(t, inst.ValidateAccountSwap("work"))
			plan := cloneAccountSwapLaunchPlan(inst.accountSwapLaunch)
			require.NotNil(t, plan)
			require.Equal(t, paneProgram, plan.program)
			require.Equal(t, startup, plan.proof.GeneratedArgs)
			require.Equal(t, detailCodexOverride, plan.runtimeBase, "the next swap starts from the user's own command")
		})
	}
}

// A hook sandbox admits the same command on the daemon, before provision_cmd
// runs or a credential is sent, and starts the agent with the user's flags.
func TestHookSandboxAdmitsAllowedArgumentsOnAnAccount(t *testing.T) {
	inst, accountDir := allowedArgsInstance(t, tmux.ProgramCodex, detailCodexOverride)
	spec := ProvisionSpec{Program: tmux.ProgramCodex,
		Account: sessionenv.Account{Agent: tmux.ProgramCodex, Name: "work", Dir: accountDir}}
	cfg := mustResolve(t, inst.Path)
	require.NoError(t, validateRemoteAccountProgram(cfg, &spec, BackendHook))
	require.Equal(t, detailCodexOverride, remoteProgramForHost(cfg, tmux.ProgramCodex))

	inst, accountDir = allowedArgsInstance(t, tmux.ProgramCodex, detailCodexOverride+" --profile other")
	spec.Account.Dir = accountDir
	err := validateRemoteAccountProgram(mustResolve(t, inst.Path), &spec, BackendHook)
	require.ErrorContains(t, err, "backend=hook")
	require.ErrorContains(t, err, `undeclared arguments "--profile" "other";`)
}
