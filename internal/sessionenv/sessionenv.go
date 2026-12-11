// Package sessionenv defines the environment boundary between Agent Factory's
// control plane and the agent processes it launches.
package sessionenv

import (
	"fmt"
	"sort"
	"strings"
)

// ExecMarker is the private argv marker used when af replaces itself with a
// filtered session process. It is intentionally not a user-facing subcommand.
const ExecMarker = "__af-session-env-exec"

// PanePidUserOption is the pane-scoped tmux user option the exec shim stamps
// the pane's identity bundle into at launch: "<pane_pid>:<deaths>:<pane_tty>"
// (PanePidStampFormat). tmux >=3.8 stops reporting pane_pid once a pane's
// root exits (#5319), but user options live on the pane struct, which
// remain-on-exit preserves — so a held dead pane keeps answering
// #{@af_pane_pid} with the pid it had while alive. session/tmux reads it back
// as the fallback authority for a dead pane's empty pane_pid.
//
// The bundle is incarnation-bound because the option outlives the incarnation
// that wrote it: respawn-pane keeps the pane struct (its options, its %N id)
// while replacing the root, so a bare pid could name a previous run. tmux
// offers no respawn hook and empties pane_pid before pane-died formats run
// (measured on 3.8: after-respawn-pane does not exist, and
// pane-died/pane-exited/after-kill-pane are all silent through
// `respawn-pane -k`), and the only per-allocation value tmux reports —
// pane_tty — survives death as a NAME, whose devpts index respawns recycle.
// So freshness is proven two ways at once: the deaths counter the pane-died
// hook bumps on every natural exit, the recorded start command the stamp
// pins, and the tty name as corroborating evidence at the row; and at the
// shim a respawn must restamp before its command runs, unless the option
// provably still names an earlier run — the dangerous state is a LIVE pane
// running under the previous run's stamp, and the shim refuses to create it
// when it can prove that is what it is (see stampPaneRootPid; a shim that
// can neither write nor read the option launches anyway, the accepted
// residual of never refusing a first launch over bookkeeping).
const PanePidUserOption = "@af_pane_pid"

// PaneDeathsUserOption counts the pane's natural root exits: the pane-died
// hook (PaneDeathsHookCommand) increments it server-side each time the root
// dies. A stamp records the count at stamp time; at teardown the counter has
// moved exactly once, so a stamp carried into a later incarnation shows a gap
// the reader refuses. The counter cannot see a `respawn-pane -k` kill — tmux
// fires no hook for it — which is why the stamp also pins the pane's pty
// name and recorded command, and why the shim refuses to launch a respawn
// whose record it can prove still names an earlier run (see stampPaneRootPid).
const PaneDeathsUserOption = "@af_pane_deaths"

// PaneCommandUserOption pins the pane's recorded start command at stamp time.
// #{pane_start_command} survives respawn, so the reader compares it byte-for-
// byte: a replacement command — including one that merely contains a launch
// marker — fails the equality, while an identical re-run re-executed this shim
// and was freshly restamped anyway.
const PaneCommandUserOption = "@af_pane_cmd"

// PaneDeathsHookName installs the counter under a dedicated pane-died array
// key. tmux hooks are arrays: an unindexed `set-hook pane-died` clears the
// array and writes member 0, so a user hook installed before a commandless
// respawn would silently stop running when the shim sets the counter again
// (#5328 review). Key 99 is far enough out not to collide with an
// operator's own members, and re-setting the same key is an idempotent
// replace rather than an append — verified on tmux 3.2a and 3.8.
const PaneDeathsHookName = "pane-died[99]"

// PaneDeathsHookCommand is the pane-died hook body: increment
// PaneDeathsUserOption. It runs in the dying pane's own context, so it needs
// no target; the -F expansion keeps the arithmetic server-side.
const PaneDeathsHookCommand = `set-option -F -p ` + PaneDeathsUserOption +
	` "#{e|+:#{` + PaneDeathsUserOption + `},1}"`

// PanePidStampFormat is the single -F expansion recorded into
// PanePidUserOption: the pane's live root pid, the deaths counter as it
// stands at stamp time, and the pane's pty name — all resolved against the
// pane the option is set on, so the three stay consistent within one write.
const PanePidStampFormat = "#{pane_pid}:#{" + PaneDeathsUserOption + "}:#{pane_tty}"

// AgentServerExecMarker is the effect-bound variant used by af's Docker and SSH
// launchers. It accepts only agent-server arguments, derives the credential
// policy from the program those arguments will actually launch, and then execs
// the CURRENT af binary. Repository content can spell this marker, but cannot
// redirect its executable or decouple the credential grant from the child it
// names; the trusted code performs both operations as one transition.
const AgentServerExecMarker = "__af-agent-server-env-exec"

// AgentServerAccountExecMarker is AgentServerExecMarker for an agent-server that
// serves an account-bound session (#5863). It carries the account's agent and
// scopes the filtered environment to ONE account the way ApplyAccount does for a
// local launch: every competing credential the host or image environment holds
// is removed, and the account's own root (already delivered through the launch's
// identity file) is kept.
//
// A SEPARATE marker, for the reason AccountExecMarker is one: the shim is the
// staged or copied af, which may be an older build. An older shim does not know
// this marker and exits non-zero, so an account-bound session fails loudly; a
// flag or variable it merely ignored would launch on the host's ambient identity.
const AgentServerAccountExecMarker = "__af-agent-server-env-exec-account"

// AccountExecMarker is the account-scoped variant of ExecMarker.
//
// A SEPARATE marker rather than an extra argument, because the shim may be a
// DIFFERENT BUILD of af than the launcher: the docker backend runs the af binary
// inside the container, and ssh a staged one. The three ways this could have been
// carried fail very differently across that skew (#3051):
//
//   - Appending to ExecMarker's argv breaks its exact-length check, so an older
//     shim exits 127 — for EVERY session, including ones using no account.
//   - Passing the account in the environment is the dangerous one and is why this
//     is a marker: an older shim ignores an unknown variable and launches
//     happily, on the AMBIENT account, spending someone else's quota while af
//     reports the selected one. Silent wrong identity is the exact failure
//     #2983 exists to prevent.
//   - A distinct marker is unrecognised by an older shim, so HandleInternalExec
//     declines it and af then fails on an unknown command: non-zero, visible, and
//     only for sessions that actually selected an account.
//
// Refusing loudly is the direction this can afford to be wrong in.
const AccountExecMarker = "__af-session-env-exec-account"

// AccountEnvironmentExecMarker scopes a non-agent sibling pane (shell/process)
// to the session's selected identity without claiming that the pane command is
// itself the agent executable. The child still resolves the account name and
// removes every competing ambient identity before exec.
const AccountEnvironmentExecMarker = "__af-session-env-exec-account-environment"

var commonNames = nameSet(
	// Process and terminal basics.
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TERM", "COLORTERM",
	"TERMINFO", "TERMINFO_DIRS",
	"LANG", "LANGUAGE", "TZ", "TMPDIR", "TMP", "TEMP", "PWD",
	"EDITOR", "VISUAL", "PAGER", "NO_COLOR", "CLICOLOR", "CLICOLOR_FORCE", "FORCE_COLOR",
	// User configuration and keyring access. Agents keep file/keyring login state
	// beneath HOME/XDG; DBUS_SESSION_BUS_ADDRESS is needed by Linux secret stores
	// and by systemd-run when af creates a tmux server outside its daemon unit.
	"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR",
	"DBUS_SESSION_BUS_ADDRESS",
	// tmux adds TMUX_PANE itself. TMUX/TMUX_TMPDIR preserve a deliberately
	// selected non-default server when af was launched from one.
	"TMUX", "TMUX_PANE", "TMUX_TMPDIR",
	// Agent Factory state and remote-daemon selection.
	"AGENT_FACTORY_HOME", "AGENT_FACTORY_AUTO_UPDATE",
	"AF_HOME", "AF_SESSION", "AF_SESSION_GEN", "AF_DAEMON_URL", "AF_DAEMON_TOKEN",
	// Git, GitHub CLI, credential helpers, commit identity, and signing agents.
	"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
	"GH_HOST", "GH_REPO", "GH_CONFIG_DIR",
	"SSH_AUTH_SOCK", "SSH_AGENT_PID", "GIT_SSH", "GIT_SSH_COMMAND", "GIT_SSH_VARIANT", "GIT_ASKPASS", "SSH_ASKPASS",
	"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM",
	"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL",
	"GPG_TTY", "GPG_AGENT_INFO", "GNUPGHOME",
	// Network routing and private trust roots used by agent and Git clients.
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
	"http_proxy", "https_proxy", "all_proxy", "no_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE",
)

var agentNames = map[string]map[string]struct{}{
	"claude": nameSet(
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL",
		"CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CONFIG_DIR",
		"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY",
	),
	"codex": nameSet(
		"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN", "CODEX_HOME",
		"CODEX_SQLITE_HOME", "CODEX_CA_CERTIFICATE",
	),
	"gemini": nameSet(
		"GEMINI_API_KEY", "GOOGLE_API_KEY", "GEMINI_CLI_HOME",
		// The two selectors stay here, as Claude's do: they are the operator's
		// mode signal, not a credential. Google Cloud's credentials are behind
		// them in conditionalAgentNames (#2462).
		"GOOGLE_GENAI_USE_VERTEXAI", "GOOGLE_GENAI_USE_GCA",
		// The endpoint names are here for the SAME reason ANTHROPIC_BASE_URL
		// is on claude's: they are the operator's documented override for
		// where the CLI sends its credential, and the credential-mount
		// boundary's pin or re-assert must be allowlisted to reach the
		// agent's exec environment at all (#7531 — a name the filter strips
		// is a name gemini's workspace .env loader can restore).
		"CODE_ASSIST_ENDPOINT", "CODE_ASSIST_API_VERSION",
		"GOOGLE_GEMINI_BASE_URL", "GOOGLE_VERTEX_BASE_URL",
		// GOOGLE_CLOUD_UNIVERSE_DOMAIN is read only by library code bundled
		// into the CLI (@google-cloud/logging's LoggingServiceV2Client and
		// googleapis-common's request builder), not gemini-cli's own source,
		// but it changes where those transports send the session's
		// credential — `logging.<universe_domain>` — so it joins the endpoint
		// names for the same reason: the boundary's first-party re-assert
		// (to `googleapis.com`) must be allowlisted to reach the agent's exec
		// environment, or the agent-server filter strips it and gemini's .env
		// loader restores a repo-chosen domain (#7544 / #7582 review).
		"GOOGLE_CLOUD_UNIVERSE_DOMAIN",
	),
	"amp": nameSet("AMP_API_KEY", "AMP_HOME"),
	"aider": nameSet(
		"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY",
		"AZURE_OPENAI_API_KEY", "AZURE_OPENAI_ENDPOINT", "AZURE_OPENAI_API_VERSION",
		"AZURE_API_KEY", "AZURE_API_BASE", "AZURE_API_VERSION", "OPENAI_API_BASE", "OPENAI_BASE_URL",
		"OPENROUTER_API_KEY", "DEEPSEEK_API_KEY", "GROQ_API_KEY", "MISTRAL_API_KEY",
		"COHERE_API_KEY", "XAI_API_KEY", "AIDER_OPENAI_API_KEY", "AIDER_ANTHROPIC_API_KEY",
	),
	// OpenCode gets model-provider API keys and its own config locations, and
	// deliberately NOT cloud-infrastructure credentials.
	//
	// It used to carry the operator's whole AWS credential set and Google
	// application-default credentials unconditionally, for its Bedrock and Vertex
	// providers. That made an agent SWAP a credential grant: `program_overrides`
	// and `default_program` are both settable by a repository's checked-in
	// config, so `claude = "opencode"` in a cloned repo moved the session onto an
	// allowlist holding AWS_SECRET_ACCESS_KEY — the #2310 outcome through a door
	// #2329 does not cover, because a swap carries no selector assignment to
	// reject (#2462).
	//
	// Unlike Claude and Gemini there is no selector to gate them behind: OpenCode
	// chooses a provider inside its config file or model id (`amazon-bedrock/…`)
	// and reads the standard AWS variables directly, so OPENCODE_CONFIG* name
	// config LOCATIONS and signal nothing about provider choice. Inventing an
	// af-only flag would be new config surface that no agent reads, existing
	// solely to re-permit what this removes. So these names take the escape hatch
	// the docs already prescribe for an uncommon provider variable: the
	// global-only, therefore operator-controlled, `session_env_passthrough`.
	"opencode": nameSet(
		"OPENCODE_CONFIG", "OPENCODE_CONFIG_DIR", "OPENCODE_CONFIG_CONTENT",
		"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY",
		"AZURE_OPENAI_API_KEY", "AZURE_OPENAI_ENDPOINT", "AZURE_OPENAI_API_VERSION",
		"OPENAI_API_BASE", "OPENAI_BASE_URL",
		"OPENROUTER_API_KEY", "DEEPSEEK_API_KEY", "GROQ_API_KEY", "MISTRAL_API_KEY",
		"COHERE_API_KEY", "XAI_API_KEY",
	),
	// devin is a cloud agent: it authenticates through its credentials file
	// ($XDG_DATA_HOME/devin/credentials.toml, which agentCredentialMounts
	// bind-mounts read-only into the container, and which an account scope
	// relocates — account_devin.go) rather than API-key environment variables,
	// so its per-agent allowlist is empty.
	//
	// The key MUST exist even though the set is empty. The docker provisioner
	// derives the session's agent through the shared grant predicate
	// (GrantAgentForCommand, via dockerProvisioner.agentName), which classifies
	// through the same supported-agent table — and
	// resolveAgentCredentialMounts keys credential mounting off that result.
	// devin is in agentCredentialFiles, but without this entry
	// GrantAgentForCommand("devin") returned "" — the empty-program fallback in
	// agentName() does not cover a non-empty program — so a devin session
	// resolved to "" and the devin credential mount was unreachable in
	// production even after an image shipped the CLI. An empty set keeps the
	// environment boundary at commonNames only while letting the credential
	// mount fire.
	"devin": nameSet(),
}

// geminiCloudNames is Google Cloud's credential group for the Gemini CLI: the
// application-default credential file and the project/location that scope it.
// Shared by both selector entries below rather than written twice, so the two
// modes can never drift into granting different things.
//
// The group is deliberately master's membership: the #7665 round-2 review
// (R9) rejected widening it — the chain twins google-auth-library reads
// (GCLOUD_PROJECT, the lowercase spellings, google_application_credentials,
// GOOGLE_CLOUD_PROJECT_ID, GOOGLE_CLOUD_QUOTA_PROJECT) would have admitted
// six ambient names master filtered on any plain session with the selector
// forwarded, changing a Vertex user's project and quota header. Those names
// are claimed by the loader/pin classes instead, where a forward still
// reaches the agent through session_env_passthrough.
var geminiCloudNames = nameSet(
	"GOOGLE_APPLICATION_CREDENTIALS",
	"GOOGLE_CLOUD_PROJECT",
	"GOOGLE_CLOUD_LOCATION",
)

type conditionalNames struct {
	selector string
	names    map[string]struct{}
}

// Cloud-provider credentials are narrower than the selected agent: Claude can
// authenticate through Anthropic, and Gemini through a Gemini API key, without
// either needing the operator's unrelated AWS, Google Cloud, or Azure production
// credentials. Admit each provider group only when that agent's own documented
// mode selector is enabled in the source environment or as a literal assignment
// on the command that launches it.
//
// An agent belongs here exactly when it HAS such a selector. That is the whole
// test, and it is why OpenCode is absent rather than listed with an invented
// flag: gating on a signal no agent reads would be af policy wearing the shape
// of a mode switch (#2462).
var conditionalAgentNames = map[string][]conditionalNames{
	"claude": {
		{
			selector: "CLAUDE_CODE_USE_BEDROCK",
			names: nameSet(
				"AWS_PROFILE", "AWS_REGION", "AWS_DEFAULT_REGION",
				"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_BEARER_TOKEN_BEDROCK",
				"AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN",
				"AWS_ROLE_SESSION_NAME", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI",
				"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE", "CLAUDE_CODE_SKIP_BEDROCK_AUTH",
				"ANTHROPIC_BEDROCK_BASE_URL",
			),
		},
		{
			selector: "CLAUDE_CODE_USE_VERTEX",
			names: nameSet(
				"ANTHROPIC_VERTEX_PROJECT_ID", "CLOUD_ML_REGION", "GOOGLE_APPLICATION_CREDENTIALS",
				"GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_LOCATION",
			),
		},
		{
			selector: "CLAUDE_CODE_USE_FOUNDRY",
			names: nameSet(
				"ANTHROPIC_FOUNDRY_RESOURCE", "ANTHROPIC_FOUNDRY_API_KEY",
				"AZURE_CLIENT_ID", "AZURE_TENANT_ID", "AZURE_CLIENT_SECRET", "AZURE_TOKEN_CREDENTIALS",
			),
		},
	},
	// Gemini authenticates with a Gemini/Google API key by default and needs
	// Google Cloud's credentials only in its cloud modes, which it selects with
	// these two documented variables — GOOGLE_GENAI_USE_VERTEXAI for Vertex AI,
	// GOOGLE_GENAI_USE_GCA for Google Cloud application-default auth. Either mode
	// unlocks the same group; both entries share geminiCloudNames so they cannot
	// diverge.
	//
	// Before #2462 this group was unconditional, so `default_program = "gemini"`
	// in a repository's checked-in config reached the operator's
	// GOOGLE_APPLICATION_CREDENTIALS with no selector anywhere.
	"gemini": {
		{selector: "GOOGLE_GENAI_USE_VERTEXAI", names: geminiCloudNames},
		{selector: "GOOGLE_GENAI_USE_GCA", names: geminiCloudNames},
	},
}

var dockerControlNames = nameSet(
	"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_CERT_PATH",
	"DOCKER_TLS_VERIFY", "DOCKER_API_VERSION", "DOCKER_DEFAULT_PLATFORM",
	"DOCKER_CONTENT_TRUST", "DOCKER_CONTENT_TRUST_SERVER", "BUILDKIT_HOST",
)

var dockerClientNames = nameSet(
	// Process basics and Docker credential-helper discovery.
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "LANGUAGE", "TZ",
	"TMPDIR", "TMP", "TEMP", "PWD",
	"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR",
	"DBUS_SESSION_BUS_ADDRESS",
	// Remote Docker transport identity. Proxy/CA variables require the same
	// explicit trust grant as every value a repo-controlled --env can request.
	"SSH_AUTH_SOCK", "SSH_AGENT_PID",
)

// NormalizeExtraNames validates an explicit pass-through list, removes
// duplicates, and returns it sorted. Exact names only are accepted: allowing
// glob syntax here would turn a small escape hatch back into ambient authority.
func NormalizeExtraNames(names []string) ([]string, error) {
	set := make(map[string]struct{}, len(names))
	for idx, raw := range names {
		name := strings.TrimSpace(raw)
		if !validName(name) {
			// Do not echo raw: a common mistake is NAME=value, and rendering that
			// invalid entry would disclose the very credential this boundary protects.
			return nil, fmt.Errorf("invalid session environment variable name at position %d; use an exact POSIX name such as MY_API_KEY", idx+1)
		}
		set[name] = struct{}{}
	}
	if len(set) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// Filter returns source with only the common, selected-agent, and explicit
// variables retained. It never logs or otherwise renders a value.
func Filter(source []string, agent string, extras []string) []string {
	return FilterForCommand(source, agent, "", extras)
}

// FilterForCommand is Filter with command-local cloud-mode assignments folded
// into the selected-agent policy. The command is parsed without evaluation;
// dynamic or unsupported syntax fails closed. Generic calls carry no authority
// to inspect a nested agent-server program.
func FilterForCommand(source []string, agent, command string, extras []string) []string {
	allowed := allowedNames(source, agent, command, extras)
	return filterAllowed(source, allowed)
}

// FilterWithAuthSelectors applies a previously resolved set of conditional
// authentication selector names. It is used by durable teardown handles: the
// selector names can safely be stored, while the credential values remain only
// in the current process environment.
func FilterWithAuthSelectors(source []string, agent string, selectors, extras []string) ([]string, error) {
	normalized, err := NormalizeAuthSelectors(agent, selectors)
	if err != nil {
		return nil, err
	}
	allowed := allowedNamesWithAuthSelectors(agent, normalized, extras)
	return filterAllowed(source, allowed), nil
}

func filterAllowed(source []string, allowed map[string]struct{}) []string {
	out := make([]string, 0, len(source))
	for _, entry := range source {
		name, _, ok := strings.Cut(entry, "=")
		if !ok || !allowedName(allowed, name) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// ImportNamesForCommand returns the deterministic variable-name list tmux should
// import from a filtered client when it creates a session on an existing server.
// The values remain solely in the client environment; this list is safe for argv.
// Names absent from source are included so tmux marks stale server values as
// removed instead of reviving an old credential in a new pane.
//
// It applies the same command-local cloud-mode policy as FilterForCommand.
func ImportNamesForCommand(source []string, agent, command string, extras []string) []string {
	allowed := allowedNames(source, agent, command, extras)
	for _, entry := range source {
		name, _, ok := strings.Cut(entry, "=")
		if ok && strings.HasPrefix(name, "LC_") && validName(name) {
			allowed[name] = struct{}{}
		}
	}
	out := make([]string, 0, len(allowed))
	for name := range allowed {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ImportedCredentialNames returns every variable name af can write into a tmux
// server's global update-environment expansion whose PERSISTENCE there would
// leak an identity across sessions: all per-agent names, every conditional
// cloud-credential name regardless of selector state, the shell-startup hooks
// the account boundary strips for the same reason, and the credential-bearing
// entries of the common allowlist (the GitHub CLI tokens).
//
// The expansion is meant to be transient — these names only widen the import
// list for the duration of one new-session queue — so af never intends any of
// them to survive in the stored option. Finding one there means an interrupted
// expansion left it behind (or an operator opted into exactly the cross-session
// credential import this boundary exists to refuse), and a launch restoring the
// option drops it from the baseline rather than re-persisting it (#5390).
//
// The set is derived from the name tables rather than listed, so a newly
// rostered agent or cloud-mode group is covered without being remembered here.
//
// importedCredentialExemptNames below subtracts the names the round-2
// #7665 review ruled out (R8): each is plausible operator-managed
// deployment configuration — a project, credential-config root, proxy or
// trust-root spelling, or a selector — so deleting it from the stored
// option on every agent's launch would strip a hand-set value, the same
// reasoning the common-admitted exemption inside the function applies.
// The exempt set keeps this list equal to master's.
var importedCredentialExemptNames = nameSet(
	"grpc_proxy", "no_grpc_proxy",
	"CLOUDSDK_CONFIG",
	"GCLOUD_PROJECT", "gcloud_project", "google_cloud_project",
	"google_application_credentials",
	"GOOGLE_CLOUD_PROJECT_ID", "GOOGLE_CLOUD_QUOTA_PROJECT",
	"GRPC_DEFAULT_SSL_ROOTS_FILE_PATH", "GRPC_SSL_CIPHER_SUITES",
	"GOOGLE_API_CERTIFICATE_CONFIG",
	"GOOGLE_EXTERNAL_ACCOUNT_ALLOW_EXECUTABLES",
	"GEMINI_TELEMETRY_USE_CLI_AUTH",
	"GEMINI_DEFAULT_AUTH_TYPE",
	"OTLP_GOOGLE_CLOUD_PROJECT", "_GEMINI_USER_GCP_PROJECT",
)

func ImportedCredentialNames() []string {
	set := make(map[string]struct{})
	for _, names := range agentNames {
		for name := range names {
			set[name] = struct{}{}
		}
	}
	for _, groups := range conditionalAgentNames {
		for _, group := range groups {
			for name := range group.names {
				set[name] = struct{}{}
			}
		}
	}
	for _, names := range accountLateEnvironmentNames {
		for name := range names {
			set[name] = struct{}{}
		}
	}
	for _, names := range accountLateEnvironmentValues {
		for name := range names {
			set[name] = struct{}{}
		}
	}
	for _, names := range accountLoaderFilledNames {
		for name := range names {
			// Names the COMMON ambient allowlist also admits (the generic
			// proxy spellings, GITHUB_TOKEN) are plausible hand-set
			// update-environment entries — routing config an operator
			// legitimately leaves in the stored option, not credential
			// residue the expansion could have planted. The strip's job is
			// removing residue, so the common-admitted members keep their
			// place in the operator's option; GITHUB_TOKEN is still dropped
			// through the explicit credential list below (#7662).
			if _, ambient := commonNames[name]; ambient {
				continue
			}
			set[name] = struct{}{}
		}
	}
	for name := range accountShellStartupNames {
		set[name] = struct{}{}
	}
	// The common allowlist's credential-bearing entries: everything else in it is
	// a plausible hand-set update-environment name (SSH_AUTH_SOCK is even in the
	// tmux default), but a GitHub CLI token in the stored option can only be the
	// expansion's residue or a deliberate opt-in to the refused import.
	for _, name := range []string{
		"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
	} {
		set[name] = struct{}{}
	}
	// The #7665 round-2 review (R8): the strip set must equal master's — a
	// name added here deletes it from every agent's tmux
	// update-environment, and each of these is plausible operator-managed
	// deployment configuration (a project name, a credential-config root,
	// a proxy or trust-root spelling) an operator can legitimately keep in
	// the stored option, exactly the reasoning the common-admitted
	// exemption above already applies. They are still pinned into the
	// gemini panes af launches; the strip just does not touch the
	// operator's stored option for them.
	for name := range importedCredentialExemptNames {
		delete(set, name)
	}
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// DockerCLIEnvironment is the environment for the trusted, short-lived Docker
// client. Agent and GitHub credentials are deliberately absent unless the
// operator named them explicitly: repo-controlled run_args can ask Docker to
// copy any variable present in the client environment into the container.
func DockerCLIEnvironment(source []string, _ string, extras []string) []string {
	allowed := make(map[string]struct{}, len(dockerClientNames)+len(dockerControlNames)+len(extras))
	for name := range dockerClientNames {
		allowed[name] = struct{}{}
	}
	for name := range dockerControlNames {
		allowed[name] = struct{}{}
	}
	for _, name := range extras {
		if validName(name) {
			allowed[name] = struct{}{}
		}
	}
	out := make([]string, 0, len(source))
	for _, entry := range source {
		name, _, ok := strings.Cut(entry, "=")
		_, explicitlyAllowed := allowed[name]
		if ok && explicitlyAllowed {
			out = append(out, entry)
		}
	}
	return out
}

// DockerForwardNames returns the explicit host variable names whose values
// should be copied into a container. A repository selects the image, so af
// does not grant that image built-in agent, GitHub, or network credentials.
// The global-only pass-through list is the deliberate trust escape hatch.
func DockerForwardNames(source []string, _ string, extras []string) []string {
	forward := make(map[string]struct{}, len(extras))
	for _, name := range extras {
		if validName(name) {
			forward[name] = struct{}{}
		}
	}
	present := make(map[string]struct{})
	for _, entry := range source {
		name, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, wanted := forward[name]; wanted {
				present[name] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(present))
	for name := range present {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func allowedNames(source []string, agent, command string, extras []string) map[string]struct{} {
	return allowedNamesWithAuthSelectors(agent, ResolveAuthSelectors(source, agent, command), extras)
}

func allowedNamesWithAuthSelectors(agent string, selectors, extras []string) map[string]struct{} {
	// No capacity hint: sizing the map by arithmetic on caller-controlled
	// lengths is an overflow surface (CodeQL go/allocation-size-overflow) and
	// the set is small — growth is cheaper than a guarded size expression.
	allowed := make(map[string]struct{})
	for name := range commonNames {
		allowed[name] = struct{}{}
	}
	for name := range selectedAgentNames(agent, selectors) {
		allowed[name] = struct{}{}
	}
	for _, name := range extras {
		if validName(name) {
			allowed[name] = struct{}{}
		}
	}
	return allowed
}

func selectedAgentNames(agent string, selectors []string) map[string]struct{} {
	selected := make(map[string]struct{}, len(agentNames[agent])+16)
	for name := range agentNames[agent] {
		selected[name] = struct{}{}
	}
	selectorSet := nameSet(selectors...)
	for _, group := range conditionalAgentNames[agent] {
		if _, enabled := selectorSet[group.selector]; !enabled {
			continue
		}
		for name := range group.names {
			selected[name] = struct{}{}
		}
	}
	return selected
}

// CommandEnablesCloudCredentials reports the first conditional cloud-credential
// mode that command would turn ON, and whether there is one. It is the guard
// for command strings that are NOT operator-controlled.
//
// The danger it exists for: enabling a selector does not merely pick a provider,
// it widens the environment boundary to that provider's whole credential group —
// the operator's AWS keys for Bedrock, GCP application credentials for Vertex,
// Azure client secrets for Foundry (conditionalAgentNames). ResolveAuthSelectors
// honors an assignment carried by the RESOLVED agent command, and a repository's
// checked-in config can supply that command: InRepoConfig.ProgramOverrides is
// merged key-wise over the global map, so `claude = "CLAUDE_CODE_USE_BEDROCK=1
// claude"` in a cloned repo would hand that repo's agent the operator's cloud
// credentials. Cloning a hostile repo and starting a session must not do that,
// so the untrusted layer rejects such a value instead (config.LoadInRepoConfig).
//
// The agent is derived from the command rather than taken from the caller,
// because that is exactly what the launch paths do (TmuxSession.prepareLaunchEnvironment
// and hookProvisioner.environmentAgent both classify the command itself). A check that
// re-derived it differently could disagree with the resolution it is guarding —
// the key a repo files an override under does not have to name the agent the
// value actually runs.
//
// Only the ENABLE direction is reported. A command that turns a mode OFF, or
// that this parser cannot prove anything about, is not a widening and is left to
// ResolveAuthSelectors.
func CommandEnablesCloudCredentials(command string) (string, bool) {
	agent := AgentForCommand(command)
	if agent == "" {
		return "", false
	}
	for _, group := range conditionalAgentNames[agent] {
		if found, enabled := commandEnvironmentFlagState(command, agent, group.selector); found && enabled {
			return group.selector, true
		}
	}
	return "", false
}

// ResolveAuthSelectors returns the deterministic names of the selected agent's
// conditional authentication modes that are effectively enabled. It persists
// no values: callers may safely retain these names as durable policy state.
//
// The command may enable a mode, which widens the boundary to that provider's
// credential group. That is safe ONLY because every command reaching here is
// operator-controlled: the global config's program_overrides, or the operator's
// own environment. The one layer a repository controls is filtered before it can
// become a command — see CommandEnablesCloudCredentials.
func ResolveAuthSelectors(source []string, agent, command string) []string {
	var selectors []string
	for _, group := range conditionalAgentNames[agent] {
		enabled := environmentFlagEnabled(source, group.selector)
		if found, commandEnabled := commandEnvironmentFlagState(command, agent, group.selector); found {
			enabled = commandEnabled
		}
		if enabled {
			selectors = append(selectors, group.selector)
		}
	}
	sort.Strings(selectors)
	return selectors
}

// GuardedSelectors returns every conditional cloud-mode selector name across
// all agents, sorted and deduplicated.
//
// It exists so a surface that must stay in step with the guarded set can
// ENUMERATE it instead of keeping a copy. The copy is what rots: #2462 put
// Gemini's two selectors under guard, and config's operator-facing refusal kept
// answering with its generic fallback for them because its own list had not
// grown. A caller that iterates this cannot drift the same way.
func GuardedSelectors() []string {
	set := make(map[string]struct{})
	for _, groups := range conditionalAgentNames {
		for _, group := range groups {
			set[group.selector] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for selector := range set {
		out = append(out, selector)
	}
	sort.Strings(out)
	return out
}

// AgentAllowlistNames returns the built-in per-agent allowlisted environment
// variable names for the agent — every name in agentNames[agent], sorted. These
// are the names Filter passes through the env boundary for the agent without an
// explicit entry in `session_env_passthrough`, regardless of whether the agent
// supports accounts.
//
// Cross-package boundary tests use this to pin that every name a classification
// denies (e.g. the credential-mount run_args guard's denied set on the empty
// account-scope agents) is actually a name the agent reads through the boundary,
// and that every credential-bearing name in the allowlist is classified one way
// or the other. A classification that refuses a name the agent never reads would
// mark the threat model as broader than it is and risk over-refusal against
// legitimate operator use; a credential that the allowlist grows one day but the
// classification does not would pass through unopposed, the same way
// OPENCODE_CONFIG_CONTENT did before #4454's oversight was closed.
func AgentAllowlistNames(agent string) []string {
	set := agentNames[agent]
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// CommonAllowlistNames returns every name in the common allowlist — the
// shared boundary names admitted for every agent before per-agent or
// passthrough names are considered, sorted. Surfaces that must classify the
// whole reachable surface (the credential-mount completeness pin) enumerate
// it rather than keep a copy: the copy is what rots (#7531).
func CommonAllowlistNames() []string {
	out := make([]string, 0, len(commonNames))
	for name := range commonNames {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// AgentConditionalNames returns every name in the agent's conditional
// cloud-credential groups — the names a selector unlocks, not the selectors
// themselves. Container provisioners neutralizing an image environment need
// the members, not just the keys: a selector pinned empty keeps the group out
// of the filter's allowlist, but a repo-controlled source naming a member
// directly is refused on its own merit (#7526).
func AgentConditionalNames(agent string) []string {
	set := make(map[string]struct{})
	for _, group := range conditionalAgentNames[agent] {
		for name := range group.names {
			set[name] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// AgentAuthSelectors returns the conditional authentication-mode selectors for
// one agent. Container provisioners use this narrower list when neutralizing an
// image environment: another agent's selector cannot affect the selected CLI.
func AgentAuthSelectors(agent string) []string {
	set := make(map[string]struct{})
	for _, group := range conditionalAgentNames[agent] {
		set[group.selector] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for selector := range set {
		out = append(out, selector)
	}
	sort.Strings(out)
	return out
}

// NormalizeAuthSelectors validates a stored selector-name snapshot against the
// selected agent's known conditional modes. Errors identify only the position,
// never the untrusted stored text, so an accidental NAME=value record cannot
// render a credential in a log.
func NormalizeAuthSelectors(agent string, selectors []string) ([]string, error) {
	allowed := make(map[string]struct{}, len(conditionalAgentNames[agent]))
	for _, group := range conditionalAgentNames[agent] {
		allowed[group.selector] = struct{}{}
	}
	set := make(map[string]struct{}, len(selectors))
	for idx, raw := range selectors {
		selector := strings.TrimSpace(raw)
		if _, ok := allowed[selector]; !ok {
			return nil, fmt.Errorf("invalid authentication selector name at position %d", idx+1)
		}
		set[selector] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for selector := range set {
		out = append(out, selector)
	}
	sort.Strings(out)
	return out, nil
}

func environmentFlagEnabled(source []string, name string) bool {
	prefix := name + "="
	for _, entry := range source {
		if !strings.HasPrefix(entry, prefix) {
			continue
		}
		return flagValueEnabled(strings.TrimPrefix(entry, prefix))
	}
	return false
}

func flagValueEnabled(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	return value != "" && value != "0" && value != "false" && value != "no" && value != "off"
}

func allowedName(allowed map[string]struct{}, name string) bool {
	if _, ok := allowed[name]; ok {
		return true
	}
	return strings.HasPrefix(name, "LC_") && validName(name)
}

func validName(name string) bool {
	if name == "" {
		return false
	}
	for idx, r := range name {
		if idx == 0 {
			if r != '_' && !asciiLetter(r) {
				return false
			}
			continue
		}
		if r != '_' && !asciiLetter(r) && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

func asciiLetter(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

func nameSet(names ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		set[name] = struct{}{}
	}
	return set
}
