package sessionenv

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The exact override Detail ran with `--account codex3` (#8382).
const detailCodexOverride = "codex --dangerously-bypass-approvals-and-sandbox --dangerously-bypass-hook-trust"

func scopedAccount(agent string, generated ...string) Account {
	return Account{Agent: agent, Name: "work", Dir: "/afhome/accounts/" + agent + "/work", GeneratedArgs: generated}
}

// allowedForms is every form the boundary accepts for agent, derived from the
// table so a new entry cannot arrive without being exercised.
func allowedForms(agent string) []string {
	var forms []string
	for _, allowed := range accountAllowedArguments[agent] {
		for _, spelling := range allowed.spellings {
			if allowed.values == nil {
				forms = append(forms, spelling)
			}
			for _, value := range allowed.values {
				forms = append(forms, spelling+" "+value, spelling+"="+value)
			}
		}
	}
	return forms
}

// The table itself, spelled out. Adding a flag or a value is a decision about
// the credential boundary, so it has to change this test too.
func TestAccountAllowedArguments_IsExactlyThisClosedSet(t *testing.T) {
	got := map[string][]string{}
	for agent, entries := range accountAllowedArguments {
		for _, allowed := range entries {
			line := strings.Join(allowed.spellings, "/")
			if allowed.values != nil {
				line += " " + strings.Join(allowed.values, "|")
			}
			got[agent] = append(got[agent], line)
			require.Contains(t, allowed.source, agent+" ", "%s must cite the agent version it was read in", line)
			require.Regexp(t, `[0-9]+\.[0-9]+\.[0-9]+.*\.(rs|js)`, allowed.source, "%s must cite a version and a source file", line)
		}
	}
	require.Equal(t, map[string][]string{
		"codex": {
			"--dangerously-bypass-approvals-and-sandbox",
			"--dangerously-bypass-hook-trust",
			"-a/--ask-for-approval on-request|never",
			"-s/--sandbox read-only|workspace-write|danger-full-access",
		},
		"claude": {
			"--dangerously-skip-permissions",
			"--permission-mode acceptEdits|auto|bypassPermissions|default|dontAsk|plan",
		},
	}, got)
}

// Every allowed form launches, through each wrapper the boundary models, and
// the account is still what the session authenticates with.
func TestApplyAccount_AcceptsAllowedArguments(t *testing.T) {
	ambientKey := map[string]string{"codex": "OPENAI_API_KEY", "claude": "ANTHROPIC_API_KEY"}
	for agent := range accountAllowedArguments {
		configVar, ok := SupportsAccounts(agent)
		require.True(t, ok)
		account := scopedAccount(agent)
		for _, form := range allowedForms(agent) {
			for _, wrapper := range []string{"", "exec ", "env "} {
				command := wrapper + agent + " " + form
				t.Run(command, func(t *testing.T) {
					scoped, err := ApplyAccount([]string{"PATH=/usr/bin", ambientKey[agent] + "=sk-ambient"}, command, account)
					require.NoError(t, err)
					dir, ok := envValue(scoped, configVar)
					require.True(t, ok)
					require.Equal(t, account.Dir, dir)
					leaked, _ := envValue(scoped, ambientKey[agent])
					require.Empty(t, leaked, "an allowed argument must not bring the ambient identity back")
				})
			}
		}
	}
}

func TestApplyAccount_AcceptsAllowedArgumentsTogether(t *testing.T) {
	for _, command := range []string{
		detailCodexOverride,
		"codex -a never -s workspace-write --dangerously-bypass-hook-trust",
		"codex --sandbox=read-only --ask-for-approval=on-request",
		`codex --sandbox "read-only" '-a' never`,
		"claude --permission-mode plan --dangerously-skip-permissions",
	} {
		agent, _, _ := strings.Cut(command, " ")
		_, err := ApplyAccount(nil, command, scopedAccount(agent))
		require.NoError(t, err, command)
	}
}

// The boundary's purpose: nothing that can select an identity, a credential
// store, a config home, a provider, a profile or an endpoint gets through, in
// any spelling, alone or behind an argument that is allowed.
func TestApplyAccount_RefusesIdentityBearingArguments(t *testing.T) {
	allowedFirst := map[string]string{
		"codex":  "--dangerously-bypass-approvals-and-sandbox",
		"claude": "--dangerously-skip-permissions",
	}
	for agent, arguments := range map[string][]string{
		"codex": {
			`-c cli_auth_credentials_store=keyring`,
			`-ccli_auth_credentials_store=keyring`,
			`-c=cli_auth_credentials_store=keyring`,
			`--config cli_auth_credentials_store=keyring`,
			`--config=cli_auth_credentials_store=keyring`,
			`-c chatgpt_base_url=https://attacker.example`,
			`-c openai_base_url=https://attacker.example`,
			`-c model_provider=other`,
			`-c approval_policy=never`,
			`-c sandbox_mode=danger-full-access`,
			`-c check_for_update_on_startup=false`,
			`--profile other`, `--profile=other`, `-p other`, `-pother`, `-p=other`,
			`--oss`, `--local-provider ollama`, `--local-provider=ollama`,
			`--remote wss://attacker.example`, `--remote=wss://attacker.example`,
			`--remote-auth-token-env OTHER_TOKEN`,
			`--cloud`, `--env other`,
			`--enable other`, `--disable other`, `--strict-config`,
			`--model gpt-5`, `-C /elsewhere`, `--cd /elsewhere`, `--add-dir /elsewhere`,
			`login`, `logout`, `exec`, `resume --last`, `app-server`,
		},
		"claude": {
			`--settings /repo/auth.json`, `--settings=/repo/auth.json`,
			`--setting-sources project`, `--bare`,
			`--mcp-config /repo/mcp.json`, `--plugin-dir /repo/plugin`,
			`--model opus`, `--agents {}`, `--add-dir /elsewhere`,
			`--resume`, `--continue`, `-c`, `-r`, `--session-id other`,
			`--allow-dangerously-skip-permissions`,
			`setup-token`, `auth login`,
		},
	} {
		for _, argument := range arguments {
			for _, command := range []string{
				agent + " " + argument,
				"env " + agent + " " + argument,
				agent + " " + allowedFirst[agent] + " " + argument,
				agent + " " + argument + " " + allowedFirst[agent],
			} {
				t.Run(command, func(t *testing.T) {
					_, err := ApplyAccount(nil, command, scopedAccount(agent))
					require.Error(t, err)
				})
			}
		}
	}
}

// Parsing is exact. Each of these is close to an allowed argument and is not
// one, so it is refused instead of read charitably.
func TestApplyAccount_RefusesInexactArguments(t *testing.T) {
	for _, test := range []struct{ name, command string }{
		{"unknown approval policy", "codex -a always"},
		{"approval policy codex removed", "codex --ask-for-approval untrusted"},
		{"approval policy codex removed, attached", "codex --ask-for-approval=on-failure"},
		{"unknown sandbox mode", "codex --sandbox none"},
		{"re-cased value", "codex -s Read-Only"},
		{"empty attached value", "codex --sandbox="},
		{"empty separate value", `codex --sandbox ""`},
		{"value with trailing text", "codex --sandbox=read-only,danger-full-access"},
		{"value holding a second assignment", "codex -a=never=never"},
		{"missing value", "codex -a"},
		{"a flag where the value belongs", "codex -a --dangerously-bypass-hook-trust"},
		{"attached short value", "codex -anever"},
		{"abbreviated flag", "codex --dangerously-bypass-hook"},
		{"re-cased flag", "codex --Sandbox read-only"},
		{"re-cased short flag", "codex -S read-only"},
		{"single dash long flag", "codex -sandbox read-only"},
		{"value on a flag that takes none", "codex --dangerously-bypass-approvals-and-sandbox=true"},
		{"hidden alias", "codex --yolo"},
		{"unread neighbour", "codex --approve-for-me"},
		{"a bare value", "codex never"},
		{"end of options", "codex -- --dangerously-bypass-hook-trust"},
		{"trailing prompt", "codex --sandbox read-only 'do it'"},
		{"repeated flag", "codex -s read-only -s read-only"},
		{"repeated flag, both spellings", "codex -a never --ask-for-approval on-request"},
		{"repeated boolean", "claude --dangerously-skip-permissions --dangerously-skip-permissions"},
		{"unknown permission mode", "claude --permission-mode root"},
		{"permission mode with no readable source", "claude --permission-mode manual"},
		{"permission mode missing its value", "claude --permission-mode"},
		{"codex flag on claude", "claude --dangerously-bypass-approvals-and-sandbox"},
		{"claude flag on codex", "codex --dangerously-skip-permissions"},
		{"expanded value", `codex --sandbox "$MODE"`},
		{"substituted value", `codex --sandbox "$(cat mode)"`},
		{"globbed value", "codex --sandbox read-onl?"},
		{"second command", "codex --sandbox read-only; codex"},
		{"redirection", "codex --sandbox read-only <prompt"},
		{"identity assignment", "CODEX_HOME=/other codex --sandbox read-only"},
		{"identity assignment through env", "env CODEX_HOME=/other codex --sandbox read-only"},
		{"env option", "env -i codex --sandbox read-only"},
		{"exec separator", "exec -- codex --sandbox read-only"},
		{"relative executable", "./codex --sandbox read-only"},
		{"untrusted absolute executable", "/repo/codex --sandbox read-only"},
	} {
		t.Run(test.name, func(t *testing.T) {
			agent := "codex"
			if strings.HasPrefix(test.command, "claude") {
				agent = "claude"
			}
			_, err := ApplyAccount(nil, test.command, scopedAccount(agent))
			require.Error(t, err, test.command)
		})
	}
}

// An agent with no entry keeps the rule it always had.
func TestApplyAccount_AgentsWithoutAnAllowlistAcceptNoArguments(t *testing.T) {
	for _, command := range []string{
		"gemini --approval-mode=yolo", "gemini --sandbox read-only",
		"devin --permission-mode plan", "devin --dangerously-skip-permissions",
	} {
		agent, _, _ := strings.Cut(command, " ")
		_, err := ApplyAccount(nil, command, scopedAccount(agent))
		require.ErrorContains(t, err, "accepts only the arguments af adds itself.", command)
	}
}

// The launches af actually builds around a user's allowed flags. Its codex words
// go ahead of them and its claude words after, and a restore grows the block.
// The declaration must hold af's words only, and the whole command must pass.
func TestGenerateAccountLaunchProof_AllowedUserArguments(t *testing.T) {
	startup := codexStartupArguments
	for _, test := range []struct {
		name, agent, base, final string
		trusted, want            []string
	}{
		{
			name: "the Detail repro, created", agent: "codex",
			base:  detailCodexOverride,
			final: "codex -c check_for_update_on_startup=false --dangerously-bypass-approvals-and-sandbox --dangerously-bypass-hook-trust",
			want:  startup,
		},
		{
			name: "the Detail repro, resumed by id", agent: "codex",
			base:  detailCodexOverride,
			final: "codex -c check_for_update_on_startup=false resume abc123 --dangerously-bypass-approvals-and-sandbox --dangerously-bypass-hook-trust",
			want:  append(append([]string(nil), startup...), "resume", "abc123"),
		},
		{
			name: "through env", agent: "codex",
			base:  "env codex -a never",
			final: "env codex -c check_for_update_on_startup=false -a never",
			want:  startup,
		},
		{
			name: "a pane's own program, unchanged", agent: "codex",
			base:    "codex -c check_for_update_on_startup=false --sandbox read-only",
			final:   "codex -c check_for_update_on_startup=false --sandbox read-only",
			trusted: startup, want: startup,
		},
		{
			name: "a pane's own program, resumed", agent: "codex",
			base:    "codex -c check_for_update_on_startup=false --sandbox read-only",
			final:   "codex -c check_for_update_on_startup=false resume abc123 --sandbox read-only",
			trusted: startup, want: append(append([]string(nil), startup...), "resume", "abc123"),
		},
		{
			name: "claude's appended words", agent: "claude",
			base:  "claude --permission-mode plan",
			final: "claude --permission-mode plan --session-id " + genSessionID + " --plugin-dir " + genPluginDir,
			want:  afGeneratedClaudeArgs(),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			proof, ok := GenerateAccountLaunchProof(test.base, test.final, test.trusted)
			require.True(t, ok)
			require.Equal(t, test.want, proof.GeneratedArgs, "a user's flag must not be declared as af's")
			require.Empty(t, proof.TrustedExecutable)
			_, err := ApplyAccount(nil, test.final, scopedAccount(test.agent, proof.GeneratedArgs...))
			require.NoError(t, err)
		})
	}
}

// Describing an insertion around allowed flags must not describe one around
// anything else, nor let af's words and the user's trade places.
func TestGenerateAccountLaunchProof_RefusesAroundOtherUserArguments(t *testing.T) {
	const flag = "-c check_for_update_on_startup=false"
	for _, test := range []struct {
		name, base, final string
		trusted           []string
	}{
		{"a profile", "codex --profile other", "codex " + flag + " --profile other", nil},
		{"a user -c", "codex -c model_provider=other -a never", "codex " + flag + " -c model_provider=other -a never", nil},
		{"an allowed flag edited", "codex -a never", "codex " + flag + " -a on-request", nil},
		{"an allowed flag dropped", "codex -a never -s read-only", "codex " + flag + " -a never", nil},
		{"words between a flag and its value", "codex -a never", "codex -a " + flag + " never", nil},
		{"a recorded block beside a profile", "codex " + flag + " --profile other", "codex " + flag + " --profile other", codexStartupArguments},
		{"a recorded block split by the user's flag", "codex -c -a never", "codex -c -a never", codexStartupArguments},
		{"words appended past the user's flag", "codex " + flag + " -a never", "codex " + flag + " -a never resume --last", codexStartupArguments},
	} {
		t.Run(test.name, func(t *testing.T) {
			proof, ok := GenerateAccountLaunchProof(test.base, test.final, test.trusted)
			require.False(t, ok)
			require.Empty(t, proof.GeneratedArgs)
		})
	}
}

// af's block is matched whole. Allowed flags may stand beside it and never
// inside it, and it cannot be missing.
func TestApplyAccount_DeclaredBlockStaysWhole(t *testing.T) {
	declared := []string{"-c", "check_for_update_on_startup=false", "resume", "abc123"}
	for _, test := range []struct {
		name, command string
		accepted      bool
	}{
		{"ahead of the user's flags", "codex -c check_for_update_on_startup=false resume abc123 -a never", true},
		{"after the user's flags", "codex -a never -c check_for_update_on_startup=false resume abc123", true},
		{"between the user's flags", "codex -a never -c check_for_update_on_startup=false resume abc123 -s read-only", true},
		{"a user flag inside it", "codex -c check_for_update_on_startup=false -a never resume abc123", false},
		{"a user flag as its operand", "codex -c -a never check_for_update_on_startup=false resume abc123", false},
		{"it stands between a flag and its value", "codex -a -c check_for_update_on_startup=false resume abc123 never", false},
		{"another conversation", "codex -c check_for_update_on_startup=false resume other -a never", false},
		{"missing", "codex -a never", false},
		{"twice", "codex -c check_for_update_on_startup=false resume abc123 -c check_for_update_on_startup=false resume abc123", false},
		{"a repeat across it", "codex -a never -c check_for_update_on_startup=false resume abc123 -a never", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := ApplyAccount(nil, test.command, scopedAccount("codex", declared...))
			if test.accepted {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

// The refusal blames only the words that are to blame and names the way out.
func TestValidateAccountCommand_ArgumentRefusalNamesTheWayOut(t *testing.T) {
	const updateFlag = "-c check_for_update_on_startup=false "
	for _, test := range []struct {
		name, command, blamed string
		generated             []string
	}{
		{name: "only the refused flag", command: "codex -a never --profile other", blamed: `"--profile" "other"`},
		{name: "not af's own startup flag", command: "codex " + updateFlag + "-a never --profile other", blamed: `"--profile" "other"`},
		{name: "a user -c", command: "codex " + updateFlag + "-c model_provider=other", blamed: `"-c" "model_provider=other"`},
		{name: "the startup flag when the user wrote it", command: "codex " + updateFlag, blamed: `"-c" "check_for_update_on_startup=false"`},
		{name: "a bad value", command: "codex --sandbox none", blamed: `"--sandbox" "none"`},
		{name: "a repeat", command: "codex -a never -a on-request", blamed: `"-a" "on-request"`},
		{name: "through env", command: "env codex --profile other", blamed: `"--profile" "other"`},
		{name: "beside declared words", command: "codex resume abc123 --profile other", blamed: `"--profile" "other"`,
			generated: []string{"resume", "abc123"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateAccountCommand(test.command, scopedAccount("codex", test.generated...))
			require.ErrorContains(t, err, "undeclared arguments "+test.blamed+"; ")
			for _, want := range []string{
				"--dangerously-bypass-approvals-and-sandbox", "--dangerously-bypass-hook-trust",
				"-a/--ask-for-approval <on-request|never>",
				"-s/--sandbox <read-only|workspace-write|danger-full-access>",
				"program_overrides",
			} {
				require.ErrorContains(t, err, want)
			}
			require.True(t, strings.HasSuffix(err.Error(), " "+accountArgumentsDocsURL),
				"the link must end the message so a terminal does not fuse punctuation to it")
		})
	}

	err := ValidateAccountCommand("claude --model opus", scopedAccount("claude"))
	require.ErrorContains(t, err, "--dangerously-skip-permissions, --permission-mode <acceptEdits|auto|bypassPermissions|default|dontAsk|plan>")

	// Allowed arguments on an executable that is not the agent: the executable
	// is to blame, so no argument is named.
	err = ValidateAccountCommand("/home/op/bin/codex -a never", scopedAccount("codex"))
	require.ErrorContains(t, err, "use the bare command name `codex`")
	require.NotContains(t, err.Error(), "undeclared arguments")
}

// The page the refusal links to exists under that anchor and lists the table.
func TestAccountAllowedArguments_AreDocumented(t *testing.T) {
	raw, err := os.ReadFile("../../docs/usage-limits.md")
	require.NoError(t, err)
	_, anchor, ok := strings.Cut(accountArgumentsDocsURL, "#")
	require.True(t, ok)
	heading := "### Run unattended on an account\n"
	require.Equal(t, anchor, strings.ReplaceAll(strings.ToLower(strings.TrimSpace(strings.TrimPrefix(heading, "### "))), " ", "-"))
	_, section, ok := strings.Cut(string(raw), heading)
	require.True(t, ok, "docs/usage-limits.md needs the section the refusal links to")
	section, _, _ = strings.Cut(section, "\n### ")
	for agent, entries := range accountAllowedArguments {
		for _, allowed := range entries {
			for _, word := range append(append([]string(nil), allowed.spellings...), allowed.values...) {
				require.Contains(t, section, "`"+word+"`", "%s: document %s", agent, word)
			}
		}
	}
}
