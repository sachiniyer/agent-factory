package config

import (
	"sort"
	"strings"

	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The config manifest: the single source of truth describing the union of every
// user-facing configuration key — its shape, supported locations and formats,
// precedence and merge policy, and editor-facing description.
//
// It exists to be READ BY AN AGENT. A config agent gets RenderBriefing(cfg) as
// its briefing document (manifest_briefing.go), so every Purpose here is written
// for someone who has never seen this codebase: one plain-language line, no
// internal vocabulary, no issue numbers. The struct's own doc comments stay the
// contributor-facing reference — they are multi-line prose about rationale and
// history, which is the wrong shape for a briefing.
//
// WHY A CURATED TABLE, not struct tags plus codegen: Go does not expose doc
// comments at runtime, so deriving this from config_types.go would need a
// build-time go/ast generator, and it would still emit the multi-line prose a
// briefing cannot use. The anti-drift guarantee that generation would buy is
// bought instead by TestManifestCoversEveryConfigKey, which reflects over both
// Config and InRepoConfig and fails when a decoded field has no correctly
// sourced entry here (and when an entry names no field). Adding a config key or
// admitting it at another source without touching this file is therefore a test
// failure, not a silent omission — the same guarantee, a fraction of the
// machinery.
//
// Two further locks keep the table honest: TestManifestAgreesWithSettableKeys
// pins Settable against the real `af config set` allowlist (settableKeySpecs),
// and TestManifestDefaultsMatchDefaultConfig pins Default against
// DefaultConfig() for every key whose default is deterministic.

// ConfigTier ranks a config key by how likely a user is to need it, so an agent
// briefing (and any future `af config` surface) can lead with what matters
// instead of listing every key flat.
type ConfigTier int

const (
	// TierCore is the onboarding core: the handful of keys a new user is
	// likely to want to set, and the ones a config agent should offer first.
	TierCore ConfigTier = 1
	// TierCommon is the occasional-but-normal tier: real preferences a user
	// reaches for deliberately rather than on day one.
	TierCommon ConfigTier = 2
	// TierAdvanced is everything else user-facing: tuning knobs, opt-in
	// behaviors, and structural tables that are correct by default and rarely
	// touched.
	TierAdvanced ConfigTier = 3
)

// ManifestEntry describes one user-facing config key across every location in
// which that key is supported. A key shared by Config and InRepoConfig has one
// entry with multiple Sources, never one entry per struct.
type ManifestEntry struct {
	// Key is the toml key as written in config.toml (e.g. "default_program").
	// It must match a decoded field in at least one supported schema —
	// TestManifestCoversEveryConfigKey rejects a key that names no field.
	Key string
	// Type is the value's config shape: "string", "bool", "int", "duration",
	// "table", or "list". It describes what a user writes, which can be more
	// specific than the Go field used for the normalized in-memory value.
	Type string
	// Default is the default value rendered for a human. For a key whose default
	// is deterministic, TestManifestDefaultsMatchDefaultConfig pins this against
	// DefaultConfig(); the rest (a username-derived prefix, a detected binary
	// path) are described rather than quoted.
	Default string
	// Purpose is ONE plain-language line for a non-expert. It is briefing copy:
	// sentence case, no CAPS for emphasis, "…" not "...", " · " joining
	// fragments (the repo copy conventions in CLAUDE.md).
	Purpose string
	// Tier ranks the key for ordering and for what an agent surfaces first.
	Tier ConfigTier
	// Settable reports whether the current global `af config set` accepts this
	// whole key. Dynamic families (program_overrides, limit_patterns) and selected
	// structured tables additionally retain leaf forms, e.g. `af config set
	// program_overrides.claude …` and `af config set web.terminal_font_size_desktop …`.
	// It is pinned against the real allowlist by TestManifestAgreesWithSettableKeys,
	// so it can never become a claim the CLI does not honor. Global entries are
	// uniformly true; false is reserved for repo-only keys outside these panes.
	Settable bool
	// Enum is the allowed values, when they are enumerated. Nil when the value
	// is free-form (a path, a duration, an address) or a plain bool.
	Enum []string
	// Sources is the set of supported user-facing locations that may declare
	// this key. Built-in and read-only compatibility candidates belong only in
	// Precedence. Zero is invalid.
	Sources SourceSet
	// Precedence lists this key's resolver candidates from lowest to highest.
	// It always starts with SourceBuiltIn and may include a compatibility source
	// that is deliberately not an allowed write target. Zero/empty is invalid.
	Precedence []ConfigSource
	// Merge says how present values from successive sources combine. Zero is
	// invalid, including for keys that currently have only one configured source.
	Merge MergePolicy
	// Formats lists the encodings recognized across this key's supported
	// Sources. Zero is invalid.
	Formats FormatSet
}

// manifestSkippedKeys are the toml-tagged Config fields deliberately absent
// from the manifest. Every entry carries a reason: this is the ONLY escape
// hatch from the reflective coverage check, so an unexplained addition is how
// drift starts. Unexported fields (keyOverrides) are skipped structurally by
// the test, not listed here — they carry no toml tag and are not config keys at
// all, just the validated in-memory form of one.
//
// This mirrors configEntriesInternalKeys in commands/configcmd_test.go, which
// makes the same schema_version exclusion for the same reason on the read path.
var manifestSkippedKeys = map[string]string{
	// Written by config_save.go and configset.go and read by the migration
	// machinery — never by a user. There is nothing a user can usefully do with
	// the number, and briefing an agent on it would invite setting a field that
	// must only ever be moved by a migration.
	"schema_version": "machine-managed migration bookkeeping, never user-set",
	// The removed root agent's fields (#8247). They stay decodable so stale
	// configs keep loading, but they set nothing: `af config set` refuses them
	// and `af config migrate` removes them, so no editor or config agent should
	// ever write them.
	"root_agents": "removed feature kept decode-only for stale configs (#8247); refuse, never brief",
	"root_agent":  "removed feature kept decode-only for stale configs (#8247); refuse, never brief",
}

// configManifest is the curated union table, in tier order (and, within a tier,
// in the order a user meets the keys). AllManifest returns the whole table;
// Manifest preserves its historical global-only view for the config agent and
// editors. Nothing outside the manifest implementation should touch this slice
// directly.
var configManifest = []ManifestEntry{
	// ---- Tier 1: the onboarding core ----
	{
		Key:        "default_program",
		Type:       "string",
		Default:    "claude",
		Purpose:    "The coding agent a new session starts.",
		Tier:       TierCore,
		Settable:   true,
		Enum:       tmux.SupportedPrograms,
		Sources:    sourceGlobalRepoPersonal,
		Precedence: precedenceGlobalRepoPersonal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "network.listen_addr",
		Type:       "string",
		Default:    "127.0.0.1:8443",
		Purpose:    "Address the browser interface and HTTP API are served on · set it to \"\" to turn the web server off entirely.",
		Tier:       TierCore,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "network.require_token",
		Type:       "bool",
		Default:    "false",
		Purpose:    "Require an access token from other machines on the network · off by default, so the browser interface opens with no login.",
		Tier:       TierCore,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "network.require_loopback_token",
		Type:       "bool",
		Default:    "false",
		Purpose:    "Also require the token from browsers on this same machine · has no effect on its own, since it only tightens a token that network.require_token must first turn on.",
		Tier:       TierCore,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "update_channel",
		Type:       "string",
		Default:    "stable",
		Purpose:    "Which releases updates come from · stable, or preview for early builds cut every few hours.",
		Tier:       TierCore,
		Settable:   true,
		Enum:       []string{UpdateChannelStable, UpdateChannelPreview},
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "auto_update",
		Type:       "bool",
		Default:    "true",
		Purpose:    "Check for a newer version on launch and install it automatically.",
		Tier:       TierCore,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},

	{
		Key: "appearance", Type: "string", Default: "system",
		Purpose: "TUI appearance · Light, Dark or System (terminal background); applies on next TUI launch.",
		Tier:    TierCore, Settable: true, Enum: []string{"light", "dark", "system"},
		Sources: sourceGlobalOnly, Precedence: precedenceGlobal, Merge: MergeReplace, Formats: formatTOMLOnly,
	},

	// ---- Tier 2 ----
	{
		Key:        "vscode_server_binary",
		Type:       "string",
		Default:    `""`,
		Purpose:    "Which editor program a VS Code tab runs · empty finds code-server or openvscode-server on your PATH.",
		Tier:       TierCommon,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},

	// ---- Tier 3: everything else user-facing ----
	{
		Key:        "network.preview_listen_addr",
		Type:       "string",
		Default:    `""`,
		Purpose:    "Address for a separate per-session VS Code editor origin, kept apart from the main interface · off by default; it hosts VS Code tabs only and never the control API, and it works for same-machine viewing only. Web tabs use network.tab_origin_ports.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "network.tab_origin_ports",
		Type:       "string",
		Default:    `""`,
		Purpose:    "Pool of loopback ports (for example 9100-9119) the daemon gives each session's VS Code editor and each local web tab its own origin from, so a remote viewer gets separate responses and storage per tab (cookies stay shared by host name, as on localhost) and a previewed site's own requests and storage work · unset means the default pool (32 loopback ports in 20000-24799, derived from the AF home, for a web UI opened at localhost or 127.0.0.1) and off turns the pool off; for a remote viewer set a pool and expose the same ports behind your front door, for example with tailscale serve. network.editor_origin_ports is its former name and still works.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "network.allow_unauthenticated_network",
		Type:       "bool",
		Default:    "false",
		Purpose:    "Explicitly permit a non-loopback network.listen_addr to serve the full control API with no token · off by default, so that combination is refused rather than bound.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "daemon_poll_interval",
		Type:       "duration",
		Default:    "1000",
		Purpose:    "How often the background service checks sessions for new output · use a duration such as 1500ms or 30m; legacy integer milliseconds remain accepted.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "watcher_events_per_minute",
		Type:       "int",
		Default:    "10",
		Purpose:    "Maximum events each watch task may deliver per rolling minute · excess source events are discarded and counted on the task record.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "debug_pprof",
		Type:       "bool",
		Default:    "false",
		Purpose:    "Serve Go runtime profiles from the background service, for diagnosing a memory or goroutine problem · off by default, reachable only over the local control socket, and never on the web address · a profile contains live process memory, so turn it off again afterwards.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "log_max_size_mb",
		Type:       "int",
		Default:    "50",
		Purpose:    "How large the log may grow, in MB, before it is rotated into a backup file.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "log_max_backups",
		Type:       "int",
		Default:    "2",
		Purpose:    "How many rotated log files to keep before the oldest is deleted · 0 keeps none.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:      "branch_prefix",
		Type:     "string",
		Default:  "your username, followed by a slash",
		Purpose:  "Prefix for the git branch each new session creates · global-only for now — a per-project value is accepted and stored but ignored.",
		Tier:     TierAdvanced,
		Settable: true,
		// Sources still admits the personal layer so a project-scoped value
		// remains writable and existing personal files keep loading, but
		// Precedence is global-only: the daemon names branches from its frozen
		// startup prefix, so a personal value can never win until #4539 lands
		// the real feature. annotateProjectBranchPrefix relabels the stored
		// candidate in the trace, and the set/load warnings say the same.
		Sources:    sourceGlobalPersonal,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "on_archive_command",
		Type:       "string",
		Default:    `""`,
		Purpose:    "Operator command run in a session worktree after its panes exit and before it moves into the archive · empty disables it; failures warn but do not cancel the archive.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalPersonal,
		Precedence: precedenceGlobalPersonal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "move_cmd",
		Type:       "string",
		Default:    `""`,
		Purpose:    "Script af runs on the daemon host when moving a live local session to a sandbox (`af sessions handoff <title> --backend hook`): spec as JSON on stdin, AF_SSH / AF_SSH_DEST / AF_SSH_FULL in the environment · empty means no script · global-only: af executes it with the session's environment in reach, so a repository must never choose it — a checked-in value is rejected at load.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "archive_cleanup_after",
		Type:       "string",
		Default:    `""`,
		Purpose:    "How long a session stays archived before the daemon runs archive_cleanup_command for it · a duration such as 30d, 2w or 720h · empty disables the hook · global-only.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "archive_cleanup_command",
		Type:       "string",
		Default:    `""`,
		Purpose:    "Command the daemon runs once for each session archived longer than archive_cleanup_after, with AF_SESSION_ID and the session's paths in the environment · af deletes nothing itself · failures are retried up to 3 times · global-only: af executes it, so a repository must never choose it.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "projects_root",
		Type:       "string",
		Default:    `""`,
		Purpose:    "Directory on the daemon host where `af projects add <git-url>` clones repositories · empty means <af home>/projects · global-only: the daemon creates it and runs git there for any caller, so a repository must not choose where.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "worktree_root",
		Type:       "string",
		Default:    WorktreeRootSibling,
		Purpose:    "Where a session's copy of the repository is created · sibling puts it next to the repository, subdirectory puts it under the agent-factory home.",
		Tier:       TierAdvanced,
		Settable:   true,
		Enum:       []string{WorktreeRootSubdirectory, WorktreeRootSibling},
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "detach_keys",
		Type:       "string",
		Default:    "ctrl-w",
		Purpose:    "The key that leaves a session you are attached to and returns you to the session list.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "program_overrides",
		Type:       "table",
		Default:    "claude, pointed at the claude command found when af first ran",
		Purpose:    "The full command to run for an agent, when it needs a specific path or extra flags · one entry per agent.",
		Tier:       TierAdvanced,
		Settable:   true,
		Enum:       tmux.SupportedPrograms,
		Sources:    sourceGlobalRepoPersonal,
		Precedence: precedenceGlobalRepoPersonal,
		Merge:      MergeMapByKey,
		Formats:    formatTOMLJSON,
	},
	{
		Key:  "default_accounts",
		Type: "table",
		// Deliberately no Default value to quote: the built-in state is "no entry
		// for any agent", which is the ambient identity every session had before
		// this key existed.
		Default:  "none · sessions run on the agent's own ambient login",
		Purpose:  "Which of an agent's logged-in accounts a new session runs as · one entry per agent, most useful set per project so one project runs as your work identity and another as your personal one.",
		Tier:     TierAdvanced,
		Settable: true,
		// The KEYS are enumerated, not the values: only an agent whose credential
		// root af can relocate may be scoped to an account at all, and that set is
		// narrower than tmux.SupportedPrograms. An account NAME is free-form.
		Enum: sessionenv.AccountAgents(),
		// Global and personal-per-project, never in-repo. Identity policy is never
		// checked in: a committed account name is meaningless for everyone else who
		// clones the repository, and af must not let a repo choose whose quota its
		// sessions spend (the #3174 precedent for limit_account_candidates).
		Sources:    sourceGlobalPersonal,
		Precedence: precedenceGlobalPersonal,
		Merge:      MergeMapByKey,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "session_env_passthrough",
		Type:       "list",
		Default:    "none",
		Purpose:    "Extra environment variable names an agent session may inherit · exact names only, values stay out of config, and each name explicitly trusts a repo-selected Docker image.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "sandbox_agent_config",
		Type:       "list",
		Default:    "none",
		Purpose:    "Agent personalization af places in a sandbox session's own account scope · entries are agent:file from a closed set (claude:settings.json, claude:CLAUDE.md, claude:.claude.json, codex:config.toml, codex:AGENTS.md) · applies only on a host in the global host list, only to an account-scoped session · global-only: a repository must never choose what af copies off the daemon box.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "remote_env",
		Type:       "table",
		Default:    "no table · nothing is injected",
		Purpose:    "Environment variables the daemon injects into every off-box (ssh/sandbox/docker/hook) session: names are exact POSIX names in the [remote_env] names list — plus a per-host additive remote_env list on a [hosts.<name>] entry — resolved at provisioning from the daemon's environment or the operator env file named by file · values never live in config, argv, logs or API rows; the file must be a regular file owned by the daemon's user, mode 0600 or stricter, and is refused as a symlink · a named variable found in neither source fails the create by name · global-only: a repository must never name a credential the daemon holds, so a checked-in table or host leaf is a load error.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "limit_patterns",
		Type:       "table",
		Default:    "none · the built-in patterns are used",
		Purpose:    "A custom regular expression for recognizing an agent's usage-limit message, replacing the built-in one · one entry per agent.",
		Tier:       TierAdvanced,
		Settable:   true,
		Enum:       tmux.SupportedPrograms,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeMapByKey,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "limit_auto_resume",
		Type:       "bool",
		Default:    "false",
		Purpose:    "Let a session that hit its usage limit resume on its own once the limit resets.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "limit_account_candidates",
		Type:       "list",
		Default:    "none",
		Purpose:    "Registered account names a usage-limited session may switch to, in order · empty keeps waiting on the current identity; set globally or as a personal per-project override.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalPersonal,
		Precedence: precedenceGlobalPersonal,
		Merge:      MergeListReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "account_handoff",
		Type:       "table",
		Default:    "no table · handoff stays off",
		Purpose:    "Automatic account handoff policy (#6776): mode, thresholds, and safety rails · mode = \"shadow\" runs the observe-only decision engine, \"live\" is rejected until live moves ship, and an absent table ≡ off ≡ no machinery · set the whole table with compact JSON, or set one leaf (mode, wall_percent, …) directly · global or personal per-project, never checked in: whose accounts a machine may spend is identity policy, the #3174 boundary.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalPersonal,
		Precedence: precedenceGlobalPersonal,
		Merge:      MergeTableByField,
		Formats:    formatTOMLOnly,
	},
	{
		Key:        "global_agent_skills",
		Type:       "bool",
		Default:    "false",
		Purpose:    "Let af add its af-usage skill to your own codex/gemini/amp/devin config folders · off means those agents are not told about af.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "docker.mount_agent_credentials",
		Type:       "bool",
		Default:    "false",
		Purpose:    "Let a docker-backend session mount the operator's on-disk credential file for that session's own agent, read-only, so it can authenticate · global-only: a repo selects the image but only the operator grants it credential access.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "ssh.host_key_verification",
		Type:       "string",
		Default:    "strict",
		Purpose:    "How the ssh backend verifies a remote host key · strict (default) refuses an unknown or changed key; accept-new trusts an unknown key on first connect (still refuses a changed one); insecure skips verification · global-only: a repo selects ssh.host but only the operator relaxes verification.",
		Tier:       TierAdvanced,
		Settable:   true,
		Enum:       []string{SSHHostKeyStrict, SSHHostKeyAcceptNew, SSHHostKeyInsecure},
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "sandbox.ssh",
		Type:       "string",
		Default:    `""`,
		Purpose:    "The free-form ssh command the `sandbox` backend runs to reach the sandbox host (jump hosts, ProxyCommand, custom flags) · global-only: af executes it on the daemon host, so a repo selecting backend=sandbox cannot dictate what command runs — only the operator can.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "sandbox.binary",
		Type:       "string",
		Default:    `""`,
		Purpose:    "A daemon-local path to an `af` binary the sandbox/ssh backends stream to remote hosts instead of the daemon's own binary or a release download — the override for air-gapped hosts · global-only: the daemon reads and streams the path, so a repo-settable value could install an arbitrary binary on every host.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "sandbox.push_credentials",
		Type:       "bool",
		Default:    "false",
		Purpose:    "Let sessions on the free-form sandbox.ssh target `git push` their origin and run gh as you, with the daemon box's GitHub login fetched over the session's own af callback each time and never stored on the host (a listed host opts in with its own push_credentials) · global-only: only the operator decides that a target af cannot list may receive their GitHub authority.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "hook_credentials",
		Type:       "table",
		Default:    "no table · nothing is lent",
		Purpose:    "Credential opt-ins for remote_hooks provision_cmd sandboxes (#5571): agent syncs the session's registered account into the per-session scope on the host provision_cmd returns — the same W7.3 write-back/reconcile/teardown mechanism a listed host gets; push lets them clone a private https origin at provision, git push and run gh as you, each fetched over the session's scoped callback and never stored on the machine; push_token_file (an absolute path, mode 0600) or push_token_command (run with sh -c) names the one token push lends to every sandbox of the project instead of the daemon box's GitHub login — read at each request, and a source that can't be read refuses rather than falling back — one per file, and a project's source replaces the global one whole · global or personal per-project, never checked in: whose credentials a machine may borrow is identity policy, the #3174 boundary.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalPersonal,
		Precedence: precedenceGlobalPersonal,
		Merge:      MergeTableByField,
		Formats:    formatTOMLOnly,
	},
	{
		Key:        "hosts",
		Type:       "table",
		Default:    "none",
		Purpose:    "Named hosts sessions can run on · one entry per name with host (the ssh destination), and optional user, port, identity_file, workspace_root, host_key_verification, use_ssh_config (opt that host into your ssh_config), remote_env (this host's additive set of injected environment names, #8236) and push_credentials (let its sessions push and run gh as you, off by default) · set the whole table with compact JSON · global-only: af executes against these hosts and sends credentials to them, so no repo can set or extend the list.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "default_host",
		Type:       "string",
		Default:    `""`,
		Purpose:    "The listed host a session runs on when it does not pick one · must name an entry of hosts · empty means no default · global-only, like hosts.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "default_backend",
		Type:       "string",
		Default:    `""`,
		Purpose:    "The backend a session runs on when the create names none and the repo's checked-in config sets no backend (one of: local, docker, ssh, sandbox, hook) · empty means local · explicit only: adding hosts or sandbox.ssh never sets it · a value the project cannot use fails the create, never falls back to local · scheduled and watch tasks do not follow it · global, or per project with --project.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalPersonal,
		Precedence: precedenceGlobalPersonal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "limit_retry_interval",
		Type:       "string",
		Default:    "30m",
		Purpose:    "How long to wait before retrying a usage-limited session whose message gave no reset time · empty or 0 means never retry it.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "network.cors_allowed_origins",
		Type:       "list",
		Default:    "none",
		Purpose:    "Other websites allowed to call this machine's API from a browser · empty blocks every one of them.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeListReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "network.allowed_hosts",
		Type:       "list",
		Default:    "none",
		Purpose:    "Extra host names the web UI and API answer to, such as the name a reverse proxy like tailscale serve forwards · localhost and this listener's own address always work; any other name is refused.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeListReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "web",
		Type:       "table",
		Default:    `{"terminal_font_size_desktop":13,"terminal_font_size_phone":6.5}`,
		Purpose:    "Terminal text size in the browser client · one size for the phone-width breakpoint and one for desktop · the terminal's A−/A+ controls step and save the class in use.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "keys",
		Type:       "table",
		Default:    "none · the built-in bindings are used",
		Purpose:    "Which key triggers each action in the terminal interface · one entry per action, replacing that action's default.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeMapByKey,
		Formats:    formatTOMLOnly,
	},
	{
		Key:        "backend",
		Type:       "string",
		Default:    BackendLocal,
		Purpose:    "The runtime used for this repository's sessions.",
		Tier:       TierAdvanced,
		Settable:   false,
		Enum:       SupportedBackends,
		Sources:    sourceRepoOnly,
		Precedence: precedenceRepo,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "docker",
		Type:       "table",
		Default:    "none",
		Purpose:    "Container image and run arguments for repositories that use the docker backend.",
		Tier:       TierAdvanced,
		Settable:   false,
		Sources:    sourceRepoOnly,
		Precedence: precedenceRepo,
		Merge:      MergeTableByField,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "post_worktree_commands",
		Type:       "list",
		Default:    "none",
		Purpose:    "Commands run after af creates a worktree for this repository.",
		Tier:       TierAdvanced,
		Settable:   false,
		Sources:    sourceRepoOnly,
		Precedence: precedenceLegacyRepo,
		Merge:      MergeListReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "setup_commands",
		Type:       "list",
		Default:    "none",
		Purpose:    "Commands run on the daemon's machine after a session's workspace is provisioned and before its agent starts.",
		Tier:       TierAdvanced,
		Settable:   false,
		Sources:    sourceRepoOnly,
		Precedence: precedenceRepo,
		Merge:      MergeListReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "remote_hooks",
		Type:       "table",
		Default:    "none",
		Purpose:    "Commands that provision and tear down this repository's hook-backed remote workspace.",
		Tier:       TierAdvanced,
		Settable:   false,
		Sources:    sourceRepoOnly,
		Precedence: precedenceLegacyRepo,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "ssh",
		Type:       "table",
		Default:    "none",
		Purpose:    "Connection details for repositories that run sessions through the SSH backend.",
		Tier:       TierAdvanced,
		Settable:   false,
		Sources:    sourceRepoOnly,
		Precedence: precedenceRepo,
		Merge:      MergeTableByField,
		Formats:    formatTOMLJSON,
	},
	{
		Key:        "upgrade_clear_unverifiable_artifacts",
		Type:       "bool",
		Default:    "false",
		Purpose:    "Let an upgrade set aside a binary staged beside af whose owning agent-factory home af cannot read · only for a leftover you have checked yourself; af already clears the ones it can attribute.",
		Tier:       TierAdvanced,
		Settable:   true,
		Sources:    sourceGlobalOnly,
		Precedence: precedenceGlobal,
		Merge:      MergeReplace,
		Formats:    formatTOMLJSON,
	},
}

// Manifest returns every user-facing GLOBAL config key in tier order. It keeps
// the historical global-only contract used by the config agent and editors;
// callers that need the schema union use AllManifest.
//
// The result is DEEP-copied, including Enum and Precedence slices. A shallow
// copy would let an ordinary consumer sort corrupt the process-wide agent list
// or the manifest's resolution policy.
func Manifest() []ManifestEntry {
	return manifestForSource(SourceGlobal)
}

// AllManifest returns the union of user-facing keys across every supported
// config schema, in tier order. Like Manifest, its result is deep-copied.
func AllManifest() []ManifestEntry {
	return cloneManifest(configManifest)
}

func manifestForSource(source ConfigSource) []ManifestEntry {
	entries := make([]ManifestEntry, 0, len(configManifest))
	for _, entry := range configManifest {
		if entry.Sources.Has(source) {
			entries = append(entries, entry)
		}
	}
	return cloneManifest(entries)
}

func cloneManifest(entries []ManifestEntry) []ManifestEntry {
	out := make([]ManifestEntry, len(entries))
	copy(out, entries)
	for i := range out {
		if out[i].Enum != nil {
			enum := make([]string, len(out[i].Enum))
			copy(enum, out[i].Enum)
			out[i].Enum = enum
		}
		if out[i].Precedence != nil {
			precedence := make([]ConfigSource, len(out[i].Precedence))
			copy(precedence, out[i].Precedence)
			out[i].Precedence = precedence
		}
	}
	return out
}

func (e ManifestEntry) acceptedTypes() []string {
	return []string{e.Type}
}

func (e ManifestEntry) typeLabel() string {
	return strings.Join(e.acceptedTypes(), " or ")
}

// manifestKeysForSource is the sorted key projection used by source-specific
// decoders. Sorting here keeps errors deterministic even though table order is
// presentation order rather than alphabetical order.
func manifestKeysForSource(source ConfigSource) []string {
	var keys []string
	for _, entry := range configManifest {
		if entry.Sources.Has(source) {
			keys = append(keys, entry.Key)
		}
	}
	sort.Strings(keys)
	return keys
}

func manifestGlobalOnlyKeySet() map[string]bool {
	keys := make(map[string]bool)
	for _, entry := range configManifest {
		if entry.Sources.Has(SourceGlobal) && !entry.Sources.Has(SourceRepoShared) {
			keys[entry.Key] = true
			if alias, ok := configAliasForCanonical(entry.Key); ok {
				keys[alias.legacy] = true
			}
		}
	}
	return keys
}

// ManifestTiers is the tier order a briefing (and any future `af config`
// surface) walks.
var ManifestTiers = []ConfigTier{TierCore, TierCommon, TierAdvanced}

// TierName is the short one-word label for a tier ("core", "common",
// "advanced"), for a UI section heading and the config editor's wire payload
// (ConfigEntry.TierName).
//
// It is deliberately NOT the briefing's tierHeading ("Core settings"), which is
// full-sentence prose for an agent to read. An editor wants a compact section
// label; the two surfaces legitimately want different words for the same tier,
// which is why this is its own accessor rather than a reuse.
func TierName(t ConfigTier) string {
	switch t {
	case TierCore:
		return "core"
	case TierCommon:
		return "common"
	case TierAdvanced:
		return "advanced"
	default:
		return "other"
	}
}
