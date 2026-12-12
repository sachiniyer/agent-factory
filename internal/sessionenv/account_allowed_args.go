package sessionenv

import (
	"slices"
	"strings"
)

// accountAllowedArgument is one user-authored argument that may accompany an
// account-scoped agent because the agent reads it only to decide what to ask
// the user and how to sandbox the commands the model runs (#8382).
//
// The account boundary refuses arguments in general, because an agent's own
// flags can move a session to another identity as effectively as the
// environment can: codex's `-c cli_auth_credentials_store=…`, `--profile` and
// `--remote`, claude's `--settings`. That rule stands. This type is the closed
// exception to it, and an entry earns its place only by being READ in the
// agent's source, never by its name sounding harmless.
type accountAllowedArgument struct {
	// spellings are the exact words the agent accepts for this one flag. Two
	// spellings are one flag: giving both is a repeat.
	spellings []string
	// values is the closed set the flag's value must come from, or nil for a
	// flag that takes none. A value outside it is refused rather than left for
	// the agent to reject: what an unlisted value means was not checked.
	values []string
	// source is the agent version and the file that show what the flag governs.
	source string
}

// accountAllowedArguments is the whole allowlist, one entry per agent and flag.
// An agent that is absent accepts no user argument on an account.
//
// Adding an entry is a credential-boundary change. Read the flag's definition
// AND every consumer of the field it sets, and cite both. These stay out
// whatever their spelling, because each one can select an identity, a
// credential store, a config home, a provider or an endpoint:
//
//   - codex: -c/--config, -p/--profile, --enable/--disable, --oss,
//     --local-provider, --remote, --remote-auth-token-env, --cloud, --env.
//   - claude: --settings, --setting-sources, --bare, --mcp-config, --plugin-dir,
//     and every conversation selector.
//
// A hidden alias (codex's --yolo) and a value af could not find in readable
// source (claude's --permission-mode manual) stay out too.
//
// codex was read at rust-v0.174.0, rust-v0.177.3 and rust-v0.178.0-alpha.3 and
// is identical in all three. None of these fields is read anywhere in its
// login, model-provider, model-provider-info, codex-api, chatgpt or
// backend-client crates, so none reaches the code that picks an identity.
//
// claude ships compiled now; 2.1.112 is the last npm release whose cli.js is
// readable. Its credential lookup never reads the permission mode, and neither
// does the workspace-trust check that guards a project's own apiKeyHelper. The
// 2.1.346 binary still accepts every value listed here.
var accountAllowedArguments = map[string][]accountAllowedArgument{
	"codex": {
		{
			spellings: []string{"--dangerously-bypass-approvals-and-sandbox"},
			source: "codex 0.177.3: defined in codex-rs/utils/cli/src/shared_options.rs; read in " +
				"codex-rs/tui/src/startup_orchestration.rs, only to set approval policy never and sandbox danger-full-access",
		},
		{
			spellings: []string{"--dangerously-bypass-hook-trust"},
			source: "codex 0.177.3: defined in codex-rs/utils/cli/src/shared_options.rs; read in " +
				"codex-rs/hooks/src/engine/discovery.rs, only to run enabled hooks whose hash is not trusted yet",
		},
		{
			spellings: []string{"-a", "--ask-for-approval"},
			values:    []string{"on-request", "never"},
			source: "codex 0.177.3: defined in codex-rs/tui/src/cli.rs with the values of " +
				"codex-rs/utils/cli/src/approval_mode_cli_arg.rs; sets only the approval policy",
		},
		{
			spellings: []string{"-s", "--sandbox"},
			values:    []string{"read-only", "workspace-write", "danger-full-access"},
			source: "codex 0.177.3: defined in codex-rs/utils/cli/src/shared_options.rs with the values of " +
				"codex-rs/utils/cli/src/sandbox_mode_cli_arg.rs; sets only the sandbox for model-run commands",
		},
	},
	"claude": {
		{
			spellings: []string{"--dangerously-skip-permissions"},
			source: "claude 2.1.112 cli.js: option definition, and the permission-mode resolver that is its only " +
				"consumer besides telemetry; af's own built-in claude command already carries it",
		},
		{
			spellings: []string{"--permission-mode"},
			values:    []string{"acceptEdits", "auto", "bypassPermissions", "default", "dontAsk", "plan"},
			source: "claude 2.1.112 cli.js: option definition and its EXTERNAL_PERMISSION_MODES choices; the same " +
				"six are PermissionMode in @anthropic-ai/claude-agent-sdk 0.3.346 sdk.d.ts",
		},
	},
}

// accountArgumentsDocsURL is where a refusal sends the reader. It must stay the
// last thing in a message: a terminal's link detector takes fused punctuation as
// part of the address.
const accountArgumentsDocsURL = "https://sachiniyer.github.io/agent-factory/usage-limits/#run-unattended-on-an-account"

// matchAllowedArgument reads the argument at the front of args. It returns the
// table index and how many words the argument spans, or a width of 0 when the
// front of args is not an allowed argument in an exact, complete form.
//
// Only `flag`, `flag value` and `flag=value` are read. An attached short value
// (`-anever`), an abbreviated or re-cased flag, a value on a flag that takes
// none, and a flag whose value is missing are all something else, and something
// else is refused.
func matchAllowedArgument(agent string, args []string) (index, width int) {
	if len(args) == 0 {
		return 0, 0
	}
	name, attached, hasAttached := strings.Cut(args[0], "=")
	for idx, allowed := range accountAllowedArguments[agent] {
		if !slices.Contains(allowed.spellings, name) {
			continue
		}
		switch {
		case allowed.values == nil:
			if !hasAttached {
				return idx, 1
			}
		case hasAttached:
			if slices.Contains(allowed.values, attached) {
				return idx, 1
			}
		case len(args) > 1 && slices.Contains(allowed.values, args[1]):
			return idx, 2
		}
		return 0, 0
	}
	return 0, 0
}

// accountArgumentsAllowed reports whether the given runs of words are, taken
// together, nothing but allowed arguments with no flag given twice. Each run
// must be complete by itself, so af's own words can never land between a flag
// and its value.
//
// A repeat is refused because it is ambiguous: codex rejects it outright and
// claude lets the last one win.
func accountArgumentsAllowed(agent string, runs ...[]string) bool {
	seen := map[int]bool{}
	for _, args := range runs {
		for len(args) > 0 {
			index, width := matchAllowedArgument(agent, args)
			if width == 0 || seen[index] {
				return false
			}
			seen[index] = true
			args = args[width:]
		}
	}
	return true
}

// declaredBlockStarts yields each position in args at which the declared words
// stand as one contiguous block with nothing but allowed arguments around it.
// With no declared words it yields every split of args into two allowed runs.
func declaredBlockStarts(agent string, args, declared []string) []int {
	var starts []int
	for start := 0; start+len(declared) <= len(args); start++ {
		end := start + len(declared)
		if slices.Equal(args[start:end], declared) && accountArgumentsAllowed(agent, args[:start], args[end:]) {
			starts = append(starts, start)
		}
	}
	return starts
}

// accountArgumentsProven is the argument half of the account boundary: args —
// every word after the agent executable — must be exactly the words af declared
// it authored, in one block, plus allowed arguments before or after that block.
//
// The declared words are PROVENANCE, compared whole and in order against the
// values af generated for THIS launch (a specific uuid, a specific plugin
// directory), never recognised by flag name: a repository writing `--session-id`
// into program_overrides does not match, because it cannot know the uuid. The
// allowed arguments are the opposite, user-authored and recognised by exact
// spelling and value. Nothing else may be present, and every declared word must
// be: fewer words than declared means the command is not the one af described.
//
// af's block is not always last. Its claude words are appended, but its codex
// words (`-c check_for_update_on_startup=false`, `resume <id>`) sit directly
// after the executable, ahead of the user's flags (#8382).
func accountArgumentsProven(agent string, args, declared []string) bool {
	return len(declaredBlockStarts(agent, args, declared)) > 0
}

// refusedAccountArguments lists the words of args that are not allowed
// arguments, for a refusal to name. A repeated flag is listed. It never decides
// admission; accountArgumentsProven does.
func refusedAccountArguments(agent string, args []string) []string {
	seen := map[int]bool{}
	var refused []string
	for len(args) > 0 {
		index, width := matchAllowedArgument(agent, args)
		switch {
		case width == 0:
			refused = append(refused, args[0])
			args = args[1:]
			continue
		case seen[index]:
			refused = append(refused, args[:width]...)
		}
		seen[index] = true
		args = args[width:]
	}
	return refused
}

// accountAllowedArgumentsClause finishes "an account-scoped <agent> accepts …"
// with the agent's whole allowlist, so the refusal cannot drift from the table.
func accountAllowedArgumentsClause(agent string) string {
	allowed := accountAllowedArguments[agent]
	if len(allowed) == 0 {
		return "only the arguments af adds itself"
	}
	described := make([]string, len(allowed))
	for idx, argument := range allowed {
		described[idx] = strings.Join(argument.spellings, "/")
		if argument.values != nil {
			described[idx] += " <" + strings.Join(argument.values, "|") + ">"
		}
	}
	return "only the arguments af adds itself and, each at most once, " + strings.Join(described, ", ")
}
