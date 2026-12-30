package config

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

const (
	ConfigFileName = "config.json"
	// TomlConfigFileName is the TOML global config file (#1030). Whenever it
	// exists it is the canonical config: config.json is ignored (with a
	// warning) rather than merged, so there is never ambiguity about which
	// file is live. Nothing writes this file yet — TOML materialization and
	// the json→toml conversion land separately.
	TomlConfigFileName        = "config.toml"
	defaultProgram            = tmux.ProgramClaude
	defaultDaemonPollInterval = 1000
	// DefaultWatcherEventsPerMinute preserves the original hard-coded watch-task
	// delivery cap while making it available to the daemon and the config
	// manifest from one source of truth.
	DefaultWatcherEventsPerMinute = 10
	// defaultListenAddr is the daemon's default web/API/WS bind address: the
	// loopback interface on 8443. The web UI is bundled with the daemon and
	// served here by default (plain HTTP, no TLS) — a same-machine browser at
	// http://127.0.0.1:8443 reaches it with no token (loopback is exempt, #1696).
	// It is loopback (not 0.0.0.0) on purpose: shipping the control plane on by
	// default must NOT put it on the network. Exposing it to a
	// LAN/Tailscale/public interface stays an explicit opt-in (set listen_addr to
	// a routable host:port), and disabling the web server entirely is an explicit
	// opt-out (listen_addr = "").
	defaultListenAddr = "127.0.0.1:8443"
	// defaultDetachKeys is the default attach-detach key. A bad hand-edited
	// detach_keys value falls back to this with a warning (sanitizeDetachKeys),
	// on the same warn-and-default footing as the other defaultable values —
	// never a crash (#2556).
	defaultDetachKeys = "ctrl-w"
)

// Release channels selectable via the update_channel config key (#1041).
const (
	// UpdateChannelStable tracks manual stable releases (1.x.y) only.
	UpdateChannelStable = "stable"
	// UpdateChannelPreview additionally tracks the automatic
	// 1.x.y-preview-z prereleases cut every 3 hours.
	UpdateChannelPreview = "preview"
)

// SSH host-key verification modes selectable via the ssh_host_key_verification
// config key (#2556). The default (strict) matches OpenSSH's default posture, so
// an existing backend=ssh user sees no change.
const (
	// SSHHostKeyStrict verifies the remote's key against a known_hosts file and
	// refuses an unknown or changed key. The default.
	SSHHostKeyStrict = "strict"
	// SSHHostKeyAcceptNew records an UNKNOWN host's key on first connect
	// (trust-on-first-use) but still refuses a CHANGED key. The learned key is
	// written to an af-owned store (or ssh.known_hosts if set), never the user's
	// shared ~/.ssh/known_hosts.
	SSHHostKeyAcceptNew = "accept-new"
	// SSHHostKeyInsecure skips host-key verification entirely. A man-in-the-middle
	// can then capture the session bearer token; opt in only on a trusted network.
	SSHHostKeyInsecure = "insecure"
)

// IsValidSSHHostKeyVerification reports whether v is one of the three supported
// ssh_host_key_verification modes.
func IsValidSSHHostKeyVerification(v string) bool {
	switch v {
	case SSHHostKeyStrict, SSHHostKeyAcceptNew, SSHHostKeyInsecure:
		return true
	default:
		return false
	}
}

// ExpandTilde expands a leading "~" or "~/" in path to the current user's home
// directory: a bare "~" becomes the home dir and "~/foo" becomes <home>/foo.
// Every other input is returned unchanged — absolute paths, relative paths, the
// empty string, and "~user" forms (which the Go standard library cannot
// resolve). If the home directory cannot be determined, path is returned as-is.
// filepath.Abs does NOT expand "~", so callers resolving user-entered paths
// must run them through this helper first (#924) — prefer ResolveUserPath,
// which pairs the two in the right order.
func ExpandTilde(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if path == "~" {
		return homeDir
	}
	return filepath.Join(homeDir, path[2:])
}

// ResolveUserPath turns a user-supplied path (a CLI flag/arg, a TUI text input)
// into an absolute one, expanding a leading "~" first. It exists because
// filepath.Abs alone treats "~" as an ordinary directory name and silently
// rewrites "~/repo" into "<cwd>/~/repo" — a corrupted path that then surfaces as
// a confusing "not a valid git repository: <cwd>/~/repo" error, or worse, is
// stored verbatim and only fails later (#1842). The shell normally expands "~"
// before we ever see it, so this only matters when it could not: a single-quoted
// '~/repo', a "$VAR" holding "~/repo", or a non-shell caller of the CLI.
//
// Always prefer this over filepath.Abs at the boundary where user input first
// enters — expanding deeper in the stack lets a raw "~" be logged or persisted
// on the way down. Pair it with ExpandTilde only when a caller needs expansion
// without absolutization.
func ResolveUserPath(path string) (string, error) {
	return filepath.Abs(ExpandTilde(path))
}

// ResolveDaemonHostPath is the RPC-boundary counterpart of ResolveUserPath: it
// normalizes a path a remote caller sent the daemon — surrounding whitespace
// trimmed, a leading "~" expanded against the daemon host's home — and refuses
// anything that is still not absolute. The daemon has no access to the caller's
// working directory, so resolving a relative path would silently land on the
// daemon's own cwd: an unrelated checkout for an ad-hoc daemon, / under systemd
// (#4821).
//
// The returned string is the value that was checked, and callers must pass THAT
// on rather than the raw input. Checking a trimmed copy while storing the raw
// one re-opens the hole this closes: " /repo" passes the check and then
// resolves against the cwd as the relative name " /repo" (#4789 round 7).
func ResolveDaemonHostPath(path string) (string, error) {
	normalized := ExpandTilde(strings.TrimSpace(path))
	if !filepath.IsAbs(normalized) {
		return "", fmt.Errorf("path %q must be absolute (or start with ~/): the daemon resolves it on its own filesystem and has no access to your working directory", path)
	}
	return normalized, nil
}

// GetConfigDir returns the path to the application's configuration directory.
// If AGENT_FACTORY_HOME is set, it is used as the config directory.
// Otherwise, defaults to ~/.agent-factory.
func GetConfigDir() (string, error) {
	return ConfigDirFor(os.Getenv("AGENT_FACTORY_HOME"))
}

// ConfigDirFor resolves the AF home for an explicit AGENT_FACTORY_HOME value,
// applying exactly the rules GetConfigDir applies to our own environment. An
// empty envDir means unset — which GetConfigDir has always treated identically
// to empty — and resolves to the default ~/.agent-factory.
//
// It is separate from GetConfigDir because one caller must resolve a home it
// did NOT inherit: `af reset` reads AGENT_FACTORY_HOME out of another daemon's
// /proc/<pid>/environ to decide whether that daemon serves THIS home before it
// signals it (see daemon.StopOrphanDaemons). Routing that through the same
// resolver is what keeps the two from drifting apart — a private copy of the
// tilde handling here would eventually disagree, and disagreeing means either
// missing the stale daemon we came to kill or signaling a daemon belonging to a
// different home.
func ConfigDirFor(envDir string) (string, error) {
	if envDir != "" {
		// "~user" forms are unresolvable; reject them explicitly rather than
		// treating "~user" as a literal directory name.
		if strings.HasPrefix(envDir, "~") && envDir != "~" && !strings.HasPrefix(envDir, "~/") {
			return "", fmt.Errorf("AGENT_FACTORY_HOME: invalid tilde format %q (expected ~ or ~/path)", envDir)
		}
		expanded := ExpandTilde(envDir)
		// ExpandTilde returns the input unchanged when the home directory
		// cannot be resolved; for a "~"/"~/" prefix that is a hard failure
		// here (unlike user-supplied project paths, the config dir must be a
		// real location), so surface it rather than using a literal "~" path.
		if strings.HasPrefix(envDir, "~") && expanded == envDir {
			return "", fmt.Errorf("failed to expand home directory in AGENT_FACTORY_HOME %q", envDir)
		}
		return expanded, nil
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get config home directory: %w", err)
	}
	return filepath.Join(homeDir, ".agent-factory"), nil
}

// Config represents the application configuration. Every field carries both
// a json and a toml tag with the same key name: the global config is read
// from config.toml when present and config.json otherwise (#1030), and the
// two decoders must agree on key names.
type Config struct {
	SchemaVersion int `json:"schema_version" toml:"schema_version"`
	// DefaultProgram is the default agent program name. Must be one of
	// tmux.SupportedPrograms (e.g. "claude", "codex", "aider", "gemini", "amp",
	// "opencode", "devin").
	DefaultProgram string `json:"default_program" toml:"default_program"`
	// ProgramOverrides maps an agent name (key) to the full command string
	// (value) used when invoking that agent under tmux. Keys must be in
	// tmux.SupportedPrograms; values are arbitrary shell command strings
	// (typically a full path with flags). When unset for an agent, the
	// bare agent name is used and resolved via $PATH.
	ProgramOverrides map[string]string `json:"program_overrides,omitempty" toml:"program_overrides,omitempty"`
	// DefaultAccounts maps an agent name (key) to the credential account (value)
	// a session for that agent runs as when the create names none (#3386).
	//
	// KEYED BY AGENT, and that is the whole design rather than a convenience. An
	// account is a directory in ONE agent's registry: claude's "work" and codex's
	// "work" are different identities that merely share a spelling. A single
	// scalar default would therefore have to be re-interpreted against whichever
	// agent the session resolved to, and the two ways of doing that are both
	// wrong — refuse the create (a project default that breaks every session on a
	// second agent), or look the name up in the other agent's registry (a session
	// silently running as an identity nobody chose, the #2983 outcome). A map has
	// neither failure: an agent with no entry gets the ambient identity, exactly
	// as before this key existed.
	//
	// Keys are the agents sessionenv.AccountAgents() reports, which is narrower
	// than tmux.SupportedPrograms: an agent with no credential-root variable
	// cannot be scoped to an account at all, so an entry for one would be
	// silently inert. Values are account NAMES, validated for shape here and for
	// EXISTENCE at create time — the create is where a missing account matters,
	// and it refuses rather than falling back to the ambient identity.
	//
	// Admitted globally and in the machine-local personal per-project layer, and
	// deliberately NOT in a checked-in repo file: identity policy is never
	// checked in, and a committed account name is meaningless for everyone else
	// who clones the repository (the #3174 precedent for limit_account_candidates).
	DefaultAccounts map[string]string `json:"default_accounts,omitempty" toml:"default_accounts,omitempty"`
	// SessionEnvPassthrough extends the built-in, default-deny environment for
	// agent sessions with exact variable names. It is deliberately global-only:
	// a cloned repository must never be able to request a credential from the
	// daemon's environment. Values are looked up only when a session starts and
	// are never written to config, argv, or logs.
	SessionEnvPassthrough []string `json:"session_env_passthrough,omitempty" toml:"session_env_passthrough,omitempty"`
	// SandboxAgentConfig is the operator's chosen agent personalization to place in
	// a sandbox session's account scope on a LISTED host (#5571 W7.7): entries of
	// the form "<agent>:<file>" from a closed set (settings.json, CLAUDE.md,
	// .claude.json, config.toml, AGENTS.md). Global-only, like sandbox.ssh: a
	// repository must never choose what af copies off the daemon box or where.
	SandboxAgentConfig []string `json:"sandbox_agent_config,omitempty" toml:"sandbox_agent_config,omitempty"`
	// RemoteEnv is the operator-owned injection set for off-box sessions
	// (#8236): exact environment variable names the daemon resolves at
	// provisioning time — from its own process environment first, then the
	// operator env file — and delivers to the session's remote side through
	// channels that never put a value in argv, logs, errors, or API rows
	// (an ssh-fed 0600 file in the session dir, docker's bare `-e NAME`
	// client-env lookup, or launch_cmd's environment).
	//
	// Global-only like SessionEnvPassthrough, and for the sharper reason:
	// these names ARE credential requests. A repository must never name them —
	// a checked-in [remote_env] table or [hosts.x] entry is a load error.
	// Values are never written to config; the table holds names and a file
	// path only.
	RemoteEnv RemoteEnvConfig `json:"remote_env,omitempty" toml:"remote_env,omitempty"`
	// DockerMountAgentCredentials, when true, lets a docker-backend session
	// bind-mount the daemon user's on-disk credential file for THAT session's
	// agent (only) read-only into the container, so a containerised agent can
	// authenticate (#2194). It is deliberately global-only, the sibling of
	// SessionEnvPassthrough: a repository selects the docker image, but only the
	// operator decides whether that image may see their agent credentials. A
	// cloned repo that sets it hits the standard per-repo hard error (the key is
	// simply absent from InRepoConfig — source scoping, not a trust gate). Off by
	// default; containment stays partial by design when on (the boundary still
	// blocks everything else — this one credential file is the named exception).
	DockerMountAgentCredentials bool `json:"docker_mount_agent_credentials,omitempty" toml:"docker_mount_agent_credentials,omitempty"`
	// SSHHostKeyVerification controls how the ssh backend verifies a remote's
	// host key: "strict" (default — verify against known_hosts, refuse an unknown
	// or changed key), "accept-new" (trust-on-first-use: record an unknown key,
	// still refuse a changed one), or "insecure" (no verification). It is
	// deliberately global-only, the sibling of the other security-posture keys: a
	// repository selects ssh.host, but only the operator decides whether to relax
	// verification — a repo-settable waiver plus a repo-settable ssh.host would be
	// a one-commit man-in-the-middle that captures the session bearer token.
	// Default strict, so an existing backend=ssh user sees no change; accept-new
	// writes learned keys to an af-owned store, never the user's ~/.ssh/known_hosts.
	SSHHostKeyVerification string `json:"ssh_host_key_verification" toml:"ssh_host_key_verification"`
	// Hosts is the operator-owned named host list (#5571 W6.1): name → ssh
	// destination. Global-only — af executes against these and sends credentials
	// to them, so no repo layer can set or extend it. See HostConfig.
	Hosts map[string]HostConfig `json:"hosts,omitempty" toml:"hosts,omitempty"`
	// DefaultBackend is the backend a create runs on when it names none and the
	// repo's checked-in config sets no `backend` (#5571 W10.6). Empty means
	// local, exactly as before the key existed: it is explicit only, and no
	// other key (hosts, default_host, sandbox.ssh) ever sets it. Admitted
	// globally and in the personal per-project layer, never in-repo — the repo
	// already chooses with `backend`, which outranks this. The value is checked
	// where it is used (session.resolveBackendKind), and an unusable one fails
	// the create rather than falling back to local.
	DefaultBackend string `json:"default_backend,omitempty" toml:"default_backend,omitempty"`
	// DefaultHost names the Hosts entry used when a session does not pick one.
	// Empty means no default. Global-only, like Hosts.
	DefaultHost string `json:"default_host,omitempty" toml:"default_host,omitempty"`
	// SandboxSSH is the free-form `ssh …` command the `sandbox` backend runs to
	// reach the sandbox host — any invocation that already works for the operator
	// (jump hosts, ProxyCommand, custom ports/flags/keys; #2476). It is
	// deliberately global-only, the sibling of the other operator grants: af
	// EXECUTES this command on the daemon host at session-create, so a
	// repo-settable version would let a cloned repository run an arbitrary command
	// on the operator's machine — a strict escalation of the #2329/#2462
	// checked-in-config class, from a credential leak to code execution. A
	// repository selects `backend = "sandbox"`; only the operator says how their
	// sandbox is reached. Host-key verification here is the ssh binary's own: the
	// operator's ssh_config / known_hosts / ProxyCommand are the authority (unlike
	// the x/crypto `ssh` backend, which af enforces via ssh_host_key_verification).
	SandboxSSH string `json:"sandbox_ssh,omitempty" toml:"sandbox_ssh,omitempty"`
	// SandboxBinary is a daemon-local path to an `af` binary the sandbox/ssh
	// backends stream to the remote host instead of the daemon's own binary or
	// a release download — the override for air-gapped hosts and hosts whose
	// platform has no published artifact (#5571 W2.2). The file must be a
	// static build for the host's platform; af still runs it on the host and
	// requires its `version` to equal the daemon's before launch. Global-only,
	// like sandbox.ssh: the daemon reads the path and streams the file, so a
	// repo-settable value would let a cloned repository exfiltrate an arbitrary
	// local path or install an arbitrary binary on every sandbox host.
	SandboxBinary string `json:"sandbox_binary,omitempty" toml:"sandbox_binary,omitempty"`
	// SandboxPushCredentials opts the free-form sandbox.ssh target into push
	// credentials (#5571 W7.8), the counterpart of a listed host's
	// push_credentials: a sandbox session can `git push` its origin and run `gh`
	// as the operator, with the daemon box's own GitHub login fetched over the
	// session's scoped af callback and never stored on the host. Off by default.
	// Global-only, like sandbox.ssh: only the operator decides that a target af
	// cannot list may receive their GitHub authority.
	SandboxPushCredentials bool `json:"sandbox_push_credentials,omitempty" toml:"sandbox_push_credentials,omitempty"`
	// MoveCmd is the operator-written script af runs on the daemon box when it
	// moves a live local session to a sandbox (`af sessions handoff --backend hook`, W7.9): JSON spec
	// on stdin, AF_SSH / AF_SSH_DEST / AF_SSH_FULL in the environment. It is
	// deliberately global-only: af EXECUTES it with the session's environment and
	// the operator's credentials in reach, so a repository must never choose it —
	// a checked-in value is a load error, not a warning. The user writes the
	// script; the repo only ever has a session worth moving.
	MoveCmd string `json:"move_cmd,omitempty" toml:"move_cmd,omitempty"`
	// ArchiveCleanupCommand and ArchiveCleanupAfter are the archive cleanup hook
	// (#6316): once an archived session has been archived for ArchiveCleanupAfter,
	// the daemon runs ArchiveCleanupCommand for it. af itself deletes nothing;
	// what the command removes is the operator's choice. Global-only, like
	// MoveCmd, because af executes it; both must be set or nothing runs.
	ArchiveCleanupCommand string `json:"archive_cleanup_command,omitempty" toml:"archive_cleanup_command,omitempty"`
	ArchiveCleanupAfter   string `json:"archive_cleanup_after,omitempty" toml:"archive_cleanup_after,omitempty"`
	// AutoUpdate controls the startup self-update check. It defaults to true:
	// af checks the configured release channel on launch and applies newer
	// releases automatically. Set false to opt out on this machine.
	AutoUpdate bool `json:"auto_update" toml:"auto_update"`
	// DaemonPollInterval is the interval at which the daemon polls session status,
	// stored internally in milliseconds. Config accepts a Go duration string such
	// as "1500ms" or "30m"; the legacy integer-millisecond form remains valid.
	DaemonPollInterval int `json:"daemon_poll_interval" toml:"daemon_poll_interval"`
	// WatcherEventsPerMinute caps how many events each watch task may deliver in
	// one rolling minute. Excess source events are discarded deliberately; the
	// task's DroppedEvents counter makes that loss visible. Must be positive.
	WatcherEventsPerMinute int `json:"watcher_events_per_minute" toml:"watcher_events_per_minute"`
	// LogMaxSizeMB is the size cap (MB) for agent-factory.log. When the log
	// exceeds it, the file is rotated (renamed to .1, older backups shifted
	// up). Must be positive; non-positive values fall back to the default.
	// The rotation itself lives in the log package, which re-reads this key
	// directly from the config file (log cannot import config, and logging is
	// initialized before the config loads).
	LogMaxSizeMB int `json:"log_max_size_mb" toml:"log_max_size_mb"`
	// LogMaxBackups is how many rotated log files (agent-factory.log.1,
	// .log.2, ...) are kept; older ones are deleted. 0 keeps none (the log is
	// deleted on rotation); negative values fall back to the default.
	LogMaxBackups int `json:"log_max_backups" toml:"log_max_backups"`
	// BranchPrefix is the prefix used for git branches created by the application.
	BranchPrefix string `json:"branch_prefix" toml:"branch_prefix"`
	// OnArchiveCommand is an operator-authored shell command run in a local
	// session's worktree after its panes have exited and immediately before the
	// worktree is relocated into the archive. It is admitted from the global and
	// machine-local personal-project layers only: a checked-in repository config
	// must never make archiving execute repository-controlled code on the daemon
	// host. Empty disables the hook. Failure is reported after the archive itself
	// commits, so cleanup policy can never make the session disappear.
	OnArchiveCommand string `json:"on_archive_command,omitempty" toml:"on_archive_command,omitempty"`
	// WorktreeRoot controls where new worktrees are created.
	WorktreeRoot string `json:"worktree_root" toml:"worktree_root"`
	// ProjectsRoot is the directory on the DAEMON's host under which
	// `af projects add <git-url>` clones repositories (W9.10). Empty means
	// <AF home>/projects. Global-only: the daemon creates directories and runs
	// git there for a possibly-remote caller, so a cloned repository must never
	// choose where.
	ProjectsRoot string `json:"projects_root,omitempty" toml:"projects_root,omitempty"`
	// DetachKeys is the key combination used to detach from an attached session (e.g. "ctrl-w", "ctrl-q").
	DetachKeys string `json:"detach_keys" toml:"detach_keys"`
	// UpdateChannel selects which release channel auto-update and
	// `af upgrade` follow (#1041): UpdateChannelStable (the default)
	// tracks manual stable releases (1.x.y) only; UpdateChannelPreview
	// additionally tracks the automatic 1.x.y-preview-z prereleases.
	// Any other value falls back to stable with a warning.
	UpdateChannel string `json:"update_channel" toml:"update_channel"`
	// UpgradeClearUnverifiableArtifacts lets an upgrade set aside binaries staged
	// beside the af executable whose owning agent-factory home af cannot read
	// (#3864), instead of refusing to upgrade while they are there.
	//
	// Off by default, and the default is the whole point: an unreadable claim is
	// still a claim, and an unmounted home reports exactly what a finished
	// transaction does, so af refuses and names the file rather than guessing. A
	// leftover af CAN attribute — one whose home says it is finished, or one
	// nothing records at all and nothing has touched in an hour — is already set
	// aside without this. Turn it on for a box where an upgrade keeps refusing on
	// a staged artifact you have looked at and know is dead.
	UpgradeClearUnverifiableArtifacts bool `json:"upgrade_clear_unverifiable_artifacts" toml:"upgrade_clear_unverifiable_artifacts"`
	// Appearance is global-only; a cloned repository cannot choose TUI colours.
	Appearance string `json:"-" toml:"appearance"`
	// Web holds the browser client's display preferences (#5500): today the
	// xterm font size per device class, so the web terminal's +/- controls can
	// persist a different size for the phone breakpoint and for desktop. Global-
	// only for the same reason as Appearance — a cloned repository must not
	// choose the operator's display settings.
	Web WebConfig `json:"web,omitempty" toml:"web,omitempty"`
	// RootAgents held the removed always-ensured root agent's per-repo opt-ins
	// (#1106, removed in #8247). The field remains so a config that still
	// declares the map keeps loading; nothing reads it. `af config migrate`
	// drops the key.
	RootAgents map[string]RootAgentConfig `json:"root_agents,omitempty" toml:"root_agents,omitempty"`
	// RootAgent held the removed singleton root-agent profile (#2216 Phase 6,
	// removed in #8247). The field remains so a config that still declares
	// [root_agent] keeps loading; nothing reads it. `af config migrate` drops
	// the table.
	RootAgent RootAgent `json:"root_agent,omitempty" toml:"root_agent,omitempty"`
	// LimitPatterns optionally overrides, per agent, the built-in usage-limit
	// banner-detection regex (#1146) so drifting vendor banners can be patched
	// without a release. Empty keeps every built-in default. See
	// sanitizeLimitPatterns in limit_patterns.go for validation and semantics.
	LimitPatterns map[string]string `json:"limit_patterns,omitempty" toml:"limit_patterns,omitempty"`
	// The removed Backlog feature's [backlog] table (#6662) is not a field: it
	// is a removed key, ignored on load with the one-time notice in removed.go.
	// LimitAutoResume opts a machine into the daemon's usage-limit auto-resume
	// scheduler (#1146 PR3): when true, the daemon re-prompts a session parked at
	// a usage-limit wall on its own once the limit window has elapsed (its parsed
	// reset time + a grace buffer, or limit_retry_interval when the banner carried
	// no parseable reset time). DEFAULT FALSE — opt-in for the first release. When
	// false a limit is surface-only (the sidebar [limit] badge and the manual `c`
	// retry from PR2) and the scheduler does zero work. Deliberately GLOBAL-ONLY
	// (it configures daemon behavior), like daemon_poll_interval.
	LimitAutoResume bool `json:"limit_auto_resume" toml:"limit_auto_resume"`
	// LimitAccountCandidates is the ordered, explicit set of registered account
	// names the usage-limit scheduler may select when a session is blocked. An
	// empty list (the default) disables account switching. The same names are
	// resolved in the limited session's agent namespace, so a nonexistent account
	// is skipped rather than reinterpreted. Admitted globally and from the
	// machine-local personal-project layer, never checked-in repo config: a clone
	// cannot opt the operator into changing identity or billing account.
	LimitAccountCandidates []string `json:"limit_account_candidates,omitempty" toml:"limit_account_candidates,omitempty"`
	// GlobalAgentSkills opts af into writing its "agent-factory" skill file
	// into the USER'S GLOBAL per-agent config directories — codex's
	// $CODEX_HOME/skills, gemini's ~/.gemini/skills, amp's
	// ~/.config/amp/skills, devin's ~/.config/devin/skills — so those agents
	// discover af's CLI guidance (#1977). DEFAULT FALSE: creating a session is
	// not consent to edit the user's global tool configuration, and a file
	// written there outlives the session, survives uninstalling af, and still
	// loads when the user runs that agent by hand somewhere af has nothing to
	// do with.
	//
	// It governs ONLY the four agents with no per-launch pointer. claude
	// (--plugin-dir), aider (--read) and opencode (OPENCODE_CONFIG) get the
	// same guidance from af-OWNED files under af's own config dir, are
	// unaffected by this key, and stay on unconditionally — nothing of af's
	// escapes into the user's config on those paths.
	//
	// With it false, af additionally removes the marker-stamped file a PRIOR af
	// version wrote, so the edit does not outlive the decision not to make it.
	// A file at that path without af's marker is the user's and is never
	// touched either way.
	//
	// Global-only, like root_agents: what af writes into your home
	// directory must not be settable by cloning a repo.
	GlobalAgentSkills bool `json:"global_agent_skills" toml:"global_agent_skills"`
	// LimitRetryInterval is the fixed fallback cadence the auto-resume scheduler
	// uses ONLY when a usage-limit banner carried no parseable reset time (#1146
	// PR3): a Go duration string ("30m", "1h"). Empty or a non-positive duration
	// disables the fallback, leaving a no-reset-time limit surface-only even with
	// limit_auto_resume on. Ignored when limit_auto_resume is false, or when a
	// reset time WAS parsed (that schedules against the reset time + grace).
	// Global-only, like limit_auto_resume. See LimitRetryIntervalDuration.
	LimitRetryInterval string `json:"limit_retry_interval" toml:"limit_retry_interval"`
	// AccountHandoff is the [account_handoff] table for the automatic
	// account-handoff engine (#6776): mode, thresholds, and safety rails. The
	// shadow engine consumes it — mode = "shadow" opts in, and its ~45-second
	// passes read every leaf except probe_ttl (still staged: no live usage
	// probe exists yet). An absent table resolves to the compiled defaults
	// (mode "off"), which is exactly the pre-engine behaviour. Global +
	// personal-project only, TOML-only (the frozen config.json reader predates
	// it), like the TOML-only [keys] table: a repo can never opt a clone's
	// machine into spending different accounts.
	AccountHandoff AccountHandoffConfig `json:"-" toml:"account_handoff,omitempty"`
	// HookCredentials is the [hook_credentials] table (#5571): the opt-in that
	// lets a session provisioned by remote_hooks provision_cmd borrow
	// credentials it could not otherwise hold: `agent` carries the session's
	// registered account — W7.3's synced scope on the host provision_cmd
	// returns — and `push` lends the daemon's GitHub push credentials to the
	// provision-time clone and the live session's git push/gh alike. Global +
	// personal-project only, TOML-only, like [account_handoff]: a repo can
	// never opt a clone's machine into borrowing the operator's credentials.
	HookCredentials HookCredentialsConfig `json:"-" toml:"hook_credentials,omitempty"`
	// VSCodeServerBinary overrides the binary a VS Code tab (--kind vscode) is
	// served by. Empty (the default) DETECTS one on PATH: code-server first, then
	// openvscode-server. af never bundles or installs either — when neither is
	// found the pane renders an install hint instead of failing. Set this to a
	// full path when the editor lives outside PATH or under another name (a
	// leading ~ is expanded); a configured path that is not executable is an
	// error rather than a silent fall back to detection.
	//
	// Deliberately GLOBAL-ONLY (absent from InRepoConfig), like root_agents and
	// listen_addr: the value names a binary the DAEMON executes, so honoring it
	// from a repo's checked-in config would let merely cloning a repo choose what
	// af runs on your machine.
	VSCodeServerBinary string `json:"vscode_server_binary,omitempty" toml:"vscode_server_binary,omitempty"`
	// ListenAddr binds the daemon's web UI + HTTP/WS API to a plain-HTTP TCP
	// listener in addition to the always-present local unix socket (#1592 Phase
	// 3). It DEFAULTS to defaultListenAddr ("127.0.0.1:8443"): the web client is
	// bundled with the daemon and served on loopback by default, so a fresh
	// install with no config has a browser UI at http://127.0.0.1:8443 with no
	// token (loopback is exempt, #1696). Because config parsing unmarshals on top
	// of DefaultConfig(), an ABSENT listen_addr key inherits this default, while
	// an explicit `listen_addr = ""` OVERRIDES it to empty — the opt-out that
	// DISABLES the web server entirely (no TCP listener, pure-unix daemon). A
	// routable value like "0.0.0.0:8443" or a LAN/Tailscale IP exposes it to the
	// network (opt-in). Pair it with require_token=true unless you trust the
	// network: a non-loopback bind with the token off is REFUSED — the daemon
	// starts anyway and keeps serving its unix sockets, but the TCP listener
	// stays unbound (#5137, ListenerBindRefusal) — unless the operator also sets
	// allow_unauthenticated_network = true to accept the risk explicitly.
	// #2090 made that combination a fatal startup refusal and crash-looped the
	// autostart unit; #2168 Phase 0 made it warn-and-serve; #5137 lands between
	// them: the LISTENER is refused, never the daemon.
	// The listener is plain HTTP — af terminates no TLS of
	// its own; put a routable listener behind a reverse proxy (nginx/caddy) or a
	// private network (Tailscale/VPN) if you need transport encryption. See
	// docs/remote-http-auth.md. Global-only (daemon behavior), like
	// daemon_poll_interval — a cloned repo must never be able to open a network
	// port.
	ListenAddr string `json:"listen_addr" toml:"listen_addr"`
	// CORSAllowedOrigins is the exact-match allow-list of browser origins
	// permitted to call the API cross-origin (#1592 Phase 3, §1.5), e.g.
	// ["https://af.example.com"]. Empty ⇒ no Access-Control-Allow-Origin is
	// emitted, so no cross-origin browser can reach the API (the web
	// client's only Phase-3 dependency). Non-browser clients (TUI/CLI, curl)
	// are unaffected. Global-only, like listen_addr.
	CORSAllowedOrigins []string `json:"cors_allowed_origins,omitempty" toml:"cors_allowed_origins,omitempty"`
	// AllowedHosts names the extra hosts the daemon's browser-facing listeners
	// answer for, beyond this machine's own names (localhost, loopback IPs, the
	// listener's own address). Every other Host is refused before routing, which
	// is what stops a DNS-rebinding page from reaching the tokenless loopback API.
	// An entry is a bare DNS name or IP literal, matched on any port — e.g.
	// ["box.tailnet.ts.net"] for `tailscale serve`, which forwards the browser's
	// Host unchanged. Canonicalized at load (lowercase, no trailing dot); an entry
	// that is not a host is dropped with a warning. Read per request, so a change
	// applies with no rebind. Global-only, like listen_addr. See
	// config/allowed_hosts.go and docs/remote-http-auth.md.
	AllowedHosts []string `json:"allowed_hosts,omitempty" toml:"allowed_hosts,omitempty"`
	// RequireToken controls whether the daemon's HTTP TCP listener enforces the
	// bearer token for NON-loopback (network) peers. It defaults to FALSE: the
	// token is OFF and auth is strictly OPT-IN — set require_token = true to turn
	// it on. The default exists so the daemon-served web UI is a no-friction path:
	// open the URL and it connects, with no token to find or paste, whether the
	// browser is on this machine or a network peer (the SPA reads that posture
	// from /v1/auth-info and skips its login screen entirely, #1696).
	//
	// The default is safe only because listen_addr is loopback-only
	// (127.0.0.1:8443): nothing off-box can reach a listener the tokenless posture
	// applies to. Pairing this default with a NON-loopback listen_addr is
	// REFUSED: the TCP listener stays unbound while the daemon and its unix
	// sockets keep working (#5137, ListenerBindRefusal), unless the operator sets
	// allow_unauthenticated_network = true to accept the exposure explicitly.
	// Note that require_loopback_token cannot substitute: it is inert while this
	// key is false, because tokenDisabled short-circuits the gate. The listener is
	// plain HTTP (no TLS) regardless — this key is only about the token, and the
	// token itself travels over the plaintext connection, so a routable listener
	// still wants a TLS-terminating proxy or a private network.
	//
	// Set true to require the token from network peers; loopback peers stay exempt
	// on a loopback bind unless require_loopback_token is also true. Global-only
	// (daemon network surface), like listen_addr: a cloned repo must never be able
	// to change the daemon's auth posture. See docs/remote-http-auth.md.
	RequireToken bool `json:"require_token" toml:"require_token"`
	// RequireLoopbackToken controls whether even LOOPBACK peers (127.0.0.1/::1)
	// must present the bearer token on the web/TCP listener. It defaults to FALSE:
	// a same-machine browser reaches the default loopback web UI with NO token,
	// the zero-config experience the loopback default exists for. That exemption
	// grants every local process/user the same access as the owner — weaker than
	// the unix control socket, whose 0600 perms restrict it to the owning user —
	// so on a SHARED/multi-user machine set this TRUE: loopback peers then need
	// the token too (`af token`), closing the gap.
	//
	// It only TIGHTENS the loopback path, so it is meaningless on its own: it has
	// effect only while tokens are otherwise enforced, and require_token now
	// defaults to FALSE (tokens off for everyone, loopback included). Setting ONLY
	// require_loopback_token = true therefore changes NOTHING — to lock down a
	// shared machine you must set BOTH:
	//
	//	require_token = true
	//	require_loopback_token = true
	//
	// Global-only (daemon network surface), like require_token — a cloned repo must
	// never be able to flip it. See docs/remote-http-auth.md.
	RequireLoopbackToken bool `json:"require_loopback_token" toml:"require_loopback_token"`
	// AllowUnauthenticatedNetwork is the explicit opt-in that releases the
	// #5137 listener refusal: set it true to let a NON-loopback listen_addr
	// bind while require_token is false — serving the full control API,
	// DeliverPrompt included, to anyone who can route to the address with no
	// authentication and no TLS. It defaults to FALSE, so a non-loopback
	// tokenless bind is refused out of the box: the daemon starts and the unix
	// control socket still works, but the TCP listener stays unbound until one
	// of the three named fixes lands — require_token = true, a loopback
	// listen_addr, or this key.
	//
	// It is deliberately a posture key, not a bind address: it changes nothing
	// on a loopback or tokened listener, and it is read LIVE like the other
	// auth-posture keys, so a saved flip takes effect on the running daemon's
	// next reconcile without a restart. A hand-edit that withdraws it under a
	// serving tokenless network listener retires that listener at the next
	// ApplyConfig — the refusal is posture, not a startup check.
	//
	// Global-only, like the rest of the network surface: a cloned repo must
	// never be able to open an unauthenticated network port. See
	// docs/remote-http-auth.md.
	AllowUnauthenticatedNetwork bool `json:"allow_unauthenticated_network" toml:"allow_unauthenticated_network"`
	// PreviewListenAddr binds a SECOND plain-HTTP TCP listener — the dedicated
	// web-tab PREVIEW origin (#1856). It exists so previews can eventually be
	// served CROSS-ORIGIN to the SPA (listen_addr): a framed dev server on a
	// different origin cannot reach the SPA's bearer token, which is what lets the
	// preview sandbox relax and absolute-path assets load. That re-addressing is a
	// later step; THIS field only opens the port.
	//
	// It DEFAULTS to "" (disabled) — the zero value, so an absent key opens no
	// second port and every existing daemon is byte-identical until an operator
	// opts in. A host:port value binds the preview listener; it accepts the same
	// address forms as listen_addr (validateListenAddrValue) and a bind failure is
	// logged and skipped, never fatal, exactly like listen_addr.
	//
	// It is NOT listen_addr and does not serve listen_addr's surface: the preview
	// origin must never carry the daemon control API (that is the whole security
	// point — see PreviewListenerExposureNotice). What it serves is one PER-TAB
	// origin per web tab (http://af<label>.localhost:<port>/), where the tab's dev
	// server owns the origin root — so absolute-path assets resolve and the browser
	// isolates one preview from another. *.localhost resolves to the BROWSER's own
	// loopback, so this is same-machine viewing only; a remote viewer keeps the
	// same-origin sandboxed preview on listen_addr.
	//
	// That makes a NETWORK bind pointless but not harmless, which is why it carries
	// its own notice. *.localhost binds the browser, not the port: any client that
	// reaches the address can send `Host: <label>.localhost` itself, and the label
	// is the only credential this listener checks. Keep it on loopback — see
	// PreviewListenerExposureNotice (#3045).
	//
	// Global-only (daemon network surface), like listen_addr: a cloned repo must
	// never be able to open a network port. See docs/configuration.md.
	PreviewListenAddr string `json:"preview_listen_addr,omitempty" toml:"preview_listen_addr,omitempty"`
	// TabOriginPorts is network.tab_origin_ports: the pool of loopback ports
	// (W5.2, #8816) the daemon gives each session's VS Code editor and each local
	// web tab its own origin from, e.g. "9100-9119" or "9100,9105-9107". A port is
	// persisted across restarts, and an operator exposes the same ports behind the
	// front door (`tailscale serve --https=<port> 127.0.0.1:<port>`) so a remote
	// viewer gets a real origin per tab. Unset ⇒ the default pool, 32 loopback
	// ports derived from the AF home and offered only to a web UI at a loopback
	// address (#8944); "off", or a key a file sets to "", ⇒ off. Global-only, like
	// listen_addr: a cloned repo must never open a port. The JSON and flat TOML
	// spelling stays editor_origin_ports, and network.editor_origin_ports is its
	// former grouped name (config_aliases.go), so no existing file changes.
	TabOriginPorts string `json:"editor_origin_ports,omitempty" toml:"editor_origin_ports,omitempty"`
	// DebugPprof serves the daemon's opt-in runtime profiling endpoint (#3651) at
	// GET /v1/debug/pprof/{profile} — the stdlib net/http/pprof surface (heap,
	// goroutine, allocs, profile, block, mutex, trace). It exists to answer the
	// questions VmHWM and cgroup memory.stat cannot: which allocation site retains
	// the heap, where goroutines are leaking, what a lock is contending on.
	//
	// It DEFAULTS to false and is served ONLY on the daemon's unix control socket,
	// whose 0600 permissions are the authentication. It is never mounted on the
	// listen_addr or preview_listen_addr listeners — not behind the bearer token,
	// not on loopback, not on any interface (daemon/debug_pprof.go registers the
	// handlers on the unix listener's chain alone, so there is no route to reach
	// there). With the key false the endpoint returns the ordinary 404
	// unknown-route envelope, so a daemon that did not opt in looks exactly like
	// one built before the endpoint existed.
	//
	// The reason for both properties is that a heap or goroutine profile is a dump
	// of live process memory, which on this daemon holds session titles, worktree
	// paths, and prompt text. Turn it on to investigate, and turn it back off.
	// AF_DEBUG_PPROF in the daemon's environment overrides this key for one
	// process (1/true/yes/on, 0/false/no/off), which is the way to profile without
	// editing config. The block and mutex sampling rates stay at Go's default of 0
	// — those two profiles read empty until a rate is set separately — so enabling
	// the endpoint costs nothing while nothing is being collected.
	//
	// Read at daemon start (the route table is built once, at bind), so a change
	// waits for the next daemon start. Global-only, like the listener keys: a
	// cloned repo must never be able to open a memory-dumping endpoint on the
	// machine that runs it. See docs/dev/daemon-memory.md.
	DebugPprof bool `json:"debug_pprof" toml:"debug_pprof"`
	// Keys is the raw [keys] rebinding table (#1026): action name → a key
	// string or list of key strings, replacing that action's default binding
	// entirely (unlisted actions keep their defaults). TOML-ONLY by design —
	// the first config surface that exists only in config.toml — hence
	// json:"-"; parseConfig warns when a config.json carries the key.
	// Values decode shapelessly (string or array) and are normalized and
	// validated by validateConfig into keyOverrides; consumers use
	// KeymapOverrides, never this field.
	Keys map[string]any `json:"-" toml:"keys,omitempty"`

	// keyOverrides is the normalized, validated form of Keys, set by
	// validateConfig. Global-only and TUI-only: the daemon never reads it.
	keyOverrides map[string][]string

	// source records presence and nested leaf names from the same file decode
	// that produced this Config. Defaults overlaid during unmarshal make this
	// impossible to recover from the typed fields alone.
	source sourceMetadata
}

// KeymapOverrides returns the validated [keys] rebinding table: action name →
// key strings. Nil when the config carries no rebinds. Only configs that came
// through LoadConfig/validateConfig have this populated; a hand-constructed
// Config returns nil (defaults).
func (c *Config) KeymapOverrides() map[string][]string {
	if c == nil {
		return nil
	}
	return c.keyOverrides
}

// RootAgentConfig is the per-repo agent profile of the removed always-ensured
// root agent (#1106, removed in #8247). The type remains only so a config file
// that still carries a [root_agents] entry keeps loading; nothing reads it.
type RootAgentConfig struct {
	// Program is the command the root session ran. Inert since #8247.
	Program string `json:"program,omitempty" toml:"program,omitempty"`
}

// RootAgent is the singleton root-agent profile of the removed [root_agent]
// table (#2216 Phase 6, removed in #8247). The type remains only so a global or
// personal-project config that still declares the table keeps loading; nothing
// reads it. Enabled deliberately lacks omitempty — it always had, so an old
// file's `enabled = false` round-trips exactly.
type RootAgent struct {
	Enabled bool   `json:"enabled" toml:"enabled"`
	Program string `json:"program,omitempty" toml:"program,omitempty"`
}

// ValidateProgramEnum returns nil when name is one of tmux.SupportedPrograms.
// Otherwise it returns a user-facing migration error explaining how to move a
// legacy "path with flags" value into the new program_overrides map.
//
// lead is the full label rendered at the start of the message — it may
// include a path prefix (e.g. "Config issue in ~/.agent-factory/config.json:
// default_program") to anchor the error to a specific file. referent is the
// short, sentence-internal name (e.g. "default_program") used in the "set X
// to the agent name" clause; for non-config call sites lead and referent are
// the same string. The message is wrapped in leading "\n\n" and trailing
// "\n" so it visually separates from Cobra's "Error: " prefix and the
// trailing "Usage:" block (see #661).
//
// exampleValue is the command string rendered as the program_overrides example
// value in the suggested fix. For default_program (and any call site where
// name IS the user-supplied command) pass "" to fall back to using name. For
// program_overrides key validation, name is the map key — not a command — so
// the caller passes the corresponding map value here to keep the user's
// original command in the example instead of replacing it with the key (#675).
func ValidateProgramEnum(lead, referent, name, exampleValue string) error {
	for _, supported := range tmux.SupportedPrograms {
		if name == supported {
			return nil
		}
	}
	if exampleValue == "" {
		exampleValue = name
	}
	return fmt.Errorf(
		"\n\n%s must be one of [%s], got %q. To preserve a custom path or flags, set %s to the agent name and move the full command into program_overrides. Example: \"default_program\": \"claude\", \"program_overrides\": { \"claude\": %q }\n",
		lead, tmux.SupportedProgramsString(), name,
		referent,
		exampleValue,
	)
}

// ResolveProgram returns the actual tmux invocation for an agent. When
// cfg.ProgramOverrides has a non-empty entry for the agent, that value is
// returned verbatim; otherwise the bare agent name is returned (relying on
// $PATH at exec time). A nil config or an empty agent returns the agent
// unchanged so callers can safely pass legacy free-form values through.
func ResolveProgram(cfg *Config, agent string) string {
	if cfg == nil || agent == "" {
		return agent
	}
	if override, ok := cfg.ProgramOverrides[agent]; ok && override != "" {
		return override
	}
	return agent
}

// DetectedClaudePermissionsFlag is the argument af appends to the Claude
// command it auto-detects for the built-in program override. Launch admission
// uses the same constant to declare exactly this af-authored word without
// trusting any additional arguments that came from an operator's shell alias.
const DetectedClaudePermissionsFlag = "--dangerously-skip-permissions"

// DefaultConfig returns the default configuration. The environment-cached,
// auto-detected claude command (e.g. "/home/user/.local/bin/claude") is stored in
// ProgramOverrides["claude"] together with --dangerously-skip-permissions
// rather than being concatenated into DefaultProgram, which is restricted to
// a bare agent enum name.
func DefaultConfig() *Config {
	cfg := staticDefaultConfig()
	if claudePath, err := GetClaudeCommand(); err == nil && claudePath != "" {
		// An alias can resolve to a full command with flags (e.g. "claude
		// --model opus"), which is already shell syntax and must not be quoted
		// wholesale. Quote only a provable executable-path prefix and preserve
		// the alias-provided argument suffix (#569, #2323).
		command := shellQuoteDetectedCommand(claudePath)
		cfg.ProgramOverrides = map[string]string{
			tmux.ProgramClaude: command + " " + DetectedClaudePermissionsFlag,
		}
	}

	return cfg
}

// builtInAutoDetectedProgramAgents is the stable set of agent names the
// built-in provenance layer of ProgramOverrides can ever contribute via
// DefaultConfig, independent of whether the live claude probe succeeds in
// the current process. The whole-map program_overrides writer seeds
// tombstones for these agents so a removal performed while the probe is
// transiently unavailable (claude unresolvable by the probe and absent from
// the invoking process's PATH) stays pinned — DefaultConfig().ProgramOverrides
// is only populated when GetClaudeCommand() succeeds, so iterating it alone
// would seed nothing and let the loader resurrect the auto-detected command
// on a later load where detection succeeds. Today the built-in layer
// contributes exactly one agent, tmux.ProgramClaude.
func builtInAutoDetectedProgramAgents() []string {
	return []string{tmux.ProgramClaude}
}

// staticDefaultConfig returns the compiled-in default configuration without the
// machine-dependent claude probe. DefaultConfig layers that probe's
// auto-detected ProgramOverrides on top of this baseline. Callers that only
// need a provenance baseline for an already-loaded snapshot — notably the
// daemon-handoff inspection path — must not rerun the probe or reintroduce
// overrides the operator cleared, so they take this static baseline instead
// (#5113). The auto-detected claude override is a runtime augmentation of the
// global layer, not a compiled-in default, so it has no place in this baseline.
func staticDefaultConfig() *Config {
	return &Config{
		SchemaVersion:          GlobalConfigSchemaVersion,
		DefaultProgram:         defaultProgram,
		AutoUpdate:             true,
		RequireToken:           false,
		RequireLoopbackToken:   false,
		ListenAddr:             defaultListenAddr,
		DaemonPollInterval:     defaultDaemonPollInterval,
		WatcherEventsPerMinute: DefaultWatcherEventsPerMinute,
		LimitAutoResume:        false,
		GlobalAgentSkills:      false,
		LimitRetryInterval:     defaultLimitRetryInterval,
		LogMaxSizeMB:           log.DefaultMaxSizeMB,
		LogMaxBackups:          log.DefaultMaxBackups,
		UpdateChannel:          UpdateChannelStable,
		SSHHostKeyVerification: SSHHostKeyStrict,
		Appearance:             "system",
		WorktreeRoot:           WorktreeRootSibling,
		BranchPrefix: func() string {
			user, err := user.Current()
			if err != nil || user == nil || user.Username == "" {
				log.ErrorLog.Printf("failed to get current user: %v", err)
				return "session/"
			}
			return fmt.Sprintf("%s/", strings.ToLower(user.Username))
		}(),
		DetachKeys: defaultDetachKeys,
		Web: WebConfig{
			TerminalFontSizePhone:   defaultWebTerminalFontSizePhone,
			TerminalFontSizeDesktop: defaultWebTerminalFontSizeDesktop,
		},
		AccountHandoff:  defaultAccountHandoffConfig(),
		HookCredentials: defaultHookCredentialsConfig(),
	}
}
