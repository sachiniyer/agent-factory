package session

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// devin's account launch, pinned as code the way TestGeminiLaunch_… pins
// gemini's (#3639). An account-scoped devin runs in-process
// (tmux.EnsureDevinInProcess says why), and each place its launch is built
// carries its own evidence of the scope: the daemon's skill target, the
// container's mounted data home, the sandbox identity file. Each must add the
// flag, an unscoped launch must not, and the account boundary must accept
// exactly what will run — the trust and in-process flags are af's own words,
// declared through the launch proof, never refused as user-authored.
func TestDevinLaunch_InProcessExactlyWhenScopedAndProvable(t *testing.T) {
	// Hermetic: the devin arm writes the af skill under $HOME/.config/devin and
	// consults the af config; neither may touch the operator's real home.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv(AccountScopeAgentEnv, "")
	workDir := t.TempDir()

	const resolved = "devin"
	unscoped := resolveSkillTargetForAccount(resolved, "", "", workDir)
	require.Empty(t, unscoped.root, "af follows no config root for an unscoped devin")
	plain := injectSystemPrompt(resolved, unscoped, fullGuidanceCaps)
	require.Equal(t, "devin --respect-workspace-trust false", plain,
		"an unscoped devin keeps devin's own process model")

	scopedFinal := "devin --respect-workspace-trust false --process-model in-process"
	for _, tc := range []struct {
		name   string
		target func(t *testing.T) skillTarget
	}{
		{"daemon: the skill target is the account", func(*testing.T) skillTarget {
			return newSkillTarget("/afhome/accounts/devin/work", "")
		}},
		{"container: the data home is the mounted account", func(t *testing.T) skillTarget {
			t.Setenv("XDG_DATA_HOME", dockerAccountHome)
			return resolveSkillTargetForAccount(resolved, "", "", workDir)
		}},
		{"sandbox: the identity file names devin's scope", func(t *testing.T) skillTarget {
			t.Setenv(AccountScopeAgentEnv, tmux.ProgramDevin)
			return resolveSkillTargetForAccount(resolved, "", "", workDir)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			program := injectSystemPrompt(resolved, tc.target(t), fullGuidanceCaps)
			require.Equal(t, scopedFinal, program)
			require.Equal(t, 1, strings.Count(program, "--process-model"), "never a second copy")
		})
	}

	// Another agent's scope in the sandbox is not devin's: the flag follows only
	// devin's own evidence.
	t.Setenv(AccountScopeAgentEnv, tmux.ProgramClaude)
	require.Equal(t, plain, injectSystemPrompt(resolved, resolveSkillTargetForAccount(resolved, "", "", workDir), fullGuidanceCaps))

	// The boundary accepts the exact command the scoped create path installs.
	proof := accountLaunchProof(resolved, scopedFinal, false, nil, "")
	require.Equal(t, []string{"--respect-workspace-trust", "false", "--process-model", "in-process"}, proof.GeneratedArgs,
		"af's two appended flags are declared as its own words")
	require.NoError(t, sessionenv.ValidateAccountCommand(scopedFinal, sessionenv.Account{
		Agent:             "devin",
		Name:              "work",
		Dir:               "/afhome/accounts/devin/work",
		TrustedExecutable: proof.TrustedExecutable,
		GeneratedArgs:     proof.GeneratedArgs,
	}), "the account boundary must accept the exact command a scoped devin launch runs")
}
