package sessionenv

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// devin's account root is its DATA home (account_devin.go): the scoped
// environment points XDG_DATA_HOME at the account directory — devin finds
// devin/credentials.toml under it — and removes WINDSURF_API_KEY, the identity
// devin's ACP server takes in place of that file.
func TestApplyAccount_ScopesDevinThroughItsDataHome(t *testing.T) {
	ambient := []string{
		"WINDSURF_API_KEY=ambient-key",
		"XDG_DATA_HOME=/home/op/.local/share",
		"XDG_CONFIG_HOME=/home/op/.config",
		"PATH=/usr/bin",
	}
	out, err := ApplyAccount(ambient, "devin", Account{
		Agent: "devin", Name: "work", Dir: "/afhome/accounts/devin/work",
	})
	require.NoError(t, err)

	dir, ok := envValue(out, "XDG_DATA_HOME")
	require.True(t, ok, "the account must be injected through devin's data home")
	require.Equal(t, "/afhome/accounts/devin/work", dir)
	require.Equal(t, 1, strings.Count(strings.Join(out, "\n")+"\n", "XDG_DATA_HOME="),
		"the ambient data home must be REPLACED, not shadowed")

	_, keptKey := envValue(out, "WINDSURF_API_KEY")
	require.False(t, keptKey, "an ambient WINDSURF_API_KEY would authenticate devin's ACP server as someone else")

	config, ok := envValue(out, "XDG_CONFIG_HOME")
	require.True(t, ok)
	require.Equal(t, "/home/op/.config", config,
		"devin's settings and skills live in its config home, which an account does not move")
	_, keptPath := envValue(out, "PATH")
	require.True(t, keptPath, "scoping must not strip unrelated environment")
}

// Every devin identity name reaches the provisioners' shared lists, so the
// docker and sandbox paths blank exactly what the local shim removes.
func TestAccountIdentityNames_CoverDevinsRootAndKey(t *testing.T) {
	names := AccountIdentityNames("devin")
	require.Contains(t, names, "XDG_DATA_HOME")
	require.Contains(t, names, "WINDSURF_API_KEY")
	require.Empty(t, AgentAuthSelectors("devin"), "devin has no cloud-mode selector to neutralize")
}

// af's devin launch is `devin` plus words af appends at the tail — the trust
// flag always, the in-process flag for an account-scoped launch, and
// `--continue` on a resume — and the account boundary must PROVE each shape
// from the launch's own declaration rather than refuse af's own output (the
// #3083 failure for claude). The proof is GenerateAccountLaunchProof's, the
// one session's accountLaunchProof calls.
func TestDevinAccountLaunchIsProvable(t *testing.T) {
	account := Account{Agent: "devin", Name: "work", Dir: "/afhome/accounts/devin/work"}
	for final, wantArgs := range map[string][]string{
		"devin --respect-workspace-trust false --process-model in-process": {
			"--respect-workspace-trust", "false", "--process-model", "in-process"},
		"devin --continue --respect-workspace-trust false --process-model in-process": {
			"--continue", "--respect-workspace-trust", "false", "--process-model", "in-process"},
	} {
		proof, ok := GenerateAccountLaunchProof("devin", final, nil)
		require.True(t, ok, "af's rewrite of a bare devin must be describable: %q", final)
		require.Equal(t, wantArgs, proof.GeneratedArgs, "every word af appended is declared: %q", final)
		scoped := account
		scoped.GeneratedArgs = proof.GeneratedArgs
		require.NoError(t, ValidateAccountCommand(final, scoped), "af's own devin launch must pass: %q", final)
		_, err := ApplyAccount(nil, final, scoped)
		require.NoError(t, err, "and scope: %q", final)
	}

	// A restore resumes from the pane's recorded launch: --continue lands after
	// af's two flags, and the recorded declaration carries them forward.
	recorded := "devin --respect-workspace-trust false --process-model in-process"
	resumed := recorded + " --continue"
	proof, ok := GenerateAccountLaunchProof(recorded, resumed,
		[]string{"--respect-workspace-trust", "false", "--process-model", "in-process"})
	require.True(t, ok)
	scoped := account
	scoped.GeneratedArgs = proof.GeneratedArgs
	require.NoError(t, ValidateAccountCommand(resumed, scoped), "a restored scoped devin must pass")

	// Without the declaration the same words are user-authored and refused —
	// the proof is what admits them, not their spelling.
	require.Error(t, ValidateAccountCommand("devin --process-model daemon", account),
		"an undeclared argument stays refused")
	require.Error(t, ValidateAccountCommand("XDG_DATA_HOME=/elsewhere devin", account),
		"a command-local data home would move devin off the account")
	require.Error(t, ValidateAccountCommand("WINDSURF_API_KEY=other devin", account),
		"a command-local key would replace the account's identity")
	require.NoError(t, ValidateAccountCommand("devin", account), "the bare agent is provable as is")
}

// The login pane runs devin's own sign-in under the environment-only boundary:
// it must be admitted, and land the login in the account's data home.
func TestApplyAccountEnvironment_AdmitsDevinsLoginCommand(t *testing.T) {
	account := Account{Agent: "devin", Name: "work", Dir: "/afhome/accounts/devin/work"}
	out, err := ApplyAccountEnvironment([]string{"PATH=/usr/bin", "WINDSURF_API_KEY=x"},
		"devin auth login --force-manual-token-flow", account)
	require.NoError(t, err)
	dir, ok := envValue(out, "XDG_DATA_HOME")
	require.True(t, ok)
	require.Equal(t, account.Dir, dir, "devin writes credentials.toml under the data home it is given")
	_, keptKey := envValue(out, "WINDSURF_API_KEY")
	require.False(t, keptKey)
}

// The names-only discard notice (#7668) reports exactly devin's env credential.
// Forwarding does not take it out of the set — the account replaces it whatever
// the operator claimed — and the account root is injected, never discarded.
func TestAccountDiscardedEnvNames_DevinIsItsKeyOnly(t *testing.T) {
	require.Equal(t, []string{"WINDSURF_API_KEY"}, AccountDiscardedEnvNames("devin", nil))
	require.Equal(t, []string{"WINDSURF_API_KEY"}, AccountDiscardedEnvNames("devin", []string{"WINDSURF_API_KEY"}),
		"a forwarded identity name is still replaced by the account")
	require.NotContains(t, AccountDiscardedEnvNames("devin", []string{"XDG_DATA_HOME"}), "XDG_DATA_HOME")
}
