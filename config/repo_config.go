package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const RepoConfigFileName = "config.json"

// RemoteHooks configures user-provided shell scripts for the bring-your-own-
// provisioner remote backend. When present in a repo config, sessions for that
// repo run on infrastructure the hooks provision instead of local tmux+git
// worktrees.
//
// As of #1592 Phase 4 PR7 the hook contract is provision-and-expose, identical
// downstream to the docker/ssh runtimes (BREAKING change):
//   - launch_cmd clones repo@branch on the user's infra, starts an
//     `af agent-server --listen :PORT` there, and echoes that server's authed
//     endpoint as JSON: {"url":"http://…","token":"…"}.
//     The daemon then drives the session over that ws:// stream exactly as it
//     drives a docker/ssh session — no terminal/attach/preview scripting.
//   - delete_cmd tears the provisioned sandbox back down (the runtime teardown).
//
// See docs/remote-hooks.md for the copy-pasteable launch_cmd recipe.
type RemoteHooks struct {
	// LaunchCmd provisions the remote workspace and echoes the af agent-server
	// endpoint JSON (see the type doc). Invoked with --name/--title/--repo,
	// plus --branch on restore, --program/--program-resolved when the resolved
	// program is set, and one --session-env per session_env_passthrough name
	// (see docs/remote-hooks.md).
	LaunchCmd string `json:"launch_cmd" toml:"launch_cmd"`
	// ProvisionCmd is the ssh-host alternative to LaunchCmd (#2847): it makes a
	// machine and prints {host, host_key, [user], [port]} — no agent-server, no
	// bearer token, no tunnel. af reaches it with the sandbox transport and runs
	// the workspace itself. Exactly one of provision_cmd / launch_cmd is set;
	// Validate rejects both, since they answer the same question differently.
	ProvisionCmd string `json:"provision_cmd,omitempty" toml:"provision_cmd,omitempty"`
	// DeleteCmd reaps the provisioned sandbox. Invoked with --name <slug>.
	DeleteCmd string `json:"delete_cmd" toml:"delete_cmd"`

	// PauseCmd suspends the provisioned sandbox after the session has been
	// continuously idle for pause_after (#5571 W11). Optional: without it the
	// session is never paused and behavior is unchanged. Invoked with the same
	// arguments as delete_cmd (--name <slug> …); progress goes to stderr. af
	// pauses only a genuinely idle session — agent awaiting input, no client
	// attached, no operation in flight, quiet remote process tree — and decides
	// idleness itself because provider-side auto-pause cannot see through VPN
	// keepalive traffic.
	PauseCmd string `json:"pause_cmd,omitempty" toml:"pause_cmd,omitempty"`
	// ResumeCmd wakes a paused sandbox, invoked with the same arguments as
	// delete_cmd. It must exit 0 only once the host is reachable again — af
	// runs it lazily, before the first operation that needs the remote, and a
	// paused sandbox cannot be woken over its own network.
	ResumeCmd string `json:"resume_cmd,omitempty" toml:"resume_cmd,omitempty"`
	// PauseAfter is the continuous-idle window before pause_cmd runs, in Go
	// duration syntax ("15m", "1h30m"). Empty defaults to DefaultHookPauseAfter
	// when pause_cmd is set; "0" disables pausing.
	PauseAfter string `json:"pause_after,omitempty" toml:"pause_after,omitempty"`

	// The keys below were REMOVED in #1592 Phase 4 PR7 when the hook backend
	// migrated to provision-and-expose. They are retained ONLY as tripwire
	// fields so a stale config fails loudly with an actionable migration message
	// (Validate) instead of silently ignoring a key the user still depends on.
	// The terminal/attach/preview contract they configured is now served by the
	// in-sandbox `af agent-server` over the ws:// stream.
	RemovedListCmd     string `json:"list_cmd,omitempty" toml:"list_cmd,omitempty"`
	RemovedAttachCmd   string `json:"attach_cmd,omitempty" toml:"attach_cmd,omitempty"`
	RemovedTerminalCmd string `json:"terminal_cmd,omitempty" toml:"terminal_cmd,omitempty"`
}

// Validate checks that the command strings required to operate the remote hook
// backend are non-empty, and rejects a config still carrying the removed
// pre-PR7 keys. It is called at backend-resolution time rather than at config
// load so that reading or rewriting a partially-configured repo config never
// fails; the error only surfaces when agent-factory actually needs the hooks.
//
// Without the non-empty guard, an empty command string defers to
// exec.Command(""), which fails at operation time with Go's cryptic "exec: no
// command" (#738). launch_cmd (provision + expose) and delete_cmd (teardown)
// are both required — they are the whole provision-and-expose contract.
//
// The removed-key guard makes the BREAKING #1592 Phase 4 PR7 migration
// self-diagnosing: list_cmd/attach_cmd/terminal_cmd no longer exist, so instead
// of silently ignoring them (encoding/json drops unknown nested keys) we surface
// exactly which stale key is present and point at the migration recipe.
//
// Callers receive hooks whose relative paths were already rewritten by
// resolveCommandPaths, but resolution leaves empty values empty, so these
// errors always reflect the value the user wrote in the config file.
func (h RemoteHooks) Validate() error {
	if removed := h.removedKeyInUse(); removed != "" {
		return fmt.Errorf("remote_hooks.%s was removed in the provision-and-expose migration (#1592 Phase 4): "+
			"the remote hook backend no longer uses terminal/attach/preview/enumeration scripts. "+
			"Your launch_cmd must now start an `af agent-server` in the remote workspace and echo its "+
			"{\"url\",\"token\"}, and delete_cmd reaps it. "+
			"Delete list_cmd/attach_cmd/terminal_cmd and follow the migration recipe in docs/remote-hooks.md", removed)
	}
	launch := strings.TrimSpace(h.LaunchCmd) != ""
	provision := strings.TrimSpace(h.ProvisionCmd) != ""
	switch {
	case launch && provision:
		// Both answer "how does this session get a workspace", differently. Picking
		// one silently would make the other's absence look like a config that
		// works, so refuse and make the operator say which contract they are on.
		return fmt.Errorf("remote_hooks.provision_cmd and remote_hooks.launch_cmd are alternatives, not layers — " +
			"provision_cmd returns an ssh host and af runs the agent-server itself, launch_cmd returns an " +
			"{\"url\",\"token\"} endpoint the script stands up. Set exactly one (see docs/remote-hooks.md)")
	case !launch && !provision:
		// Dotted paths, matching the delete_cmd error below and every other config
		// message: the key is what the reader has to go edit, so it must be
		// greppable and unambiguous. Naming BOTH keys is the point — a message that
		// named only launch_cmd would send a provision_cmd user to fix the wrong one.
		return fmt.Errorf("remote_hooks.provision_cmd or remote_hooks.launch_cmd is required — " +
			"provision_cmd returns an ssh host and af runs the agent-server itself; launch_cmd returns an " +
			"{\"url\",\"token\"} endpoint you stood up yourself (see docs/remote-hooks.md)")
	}
	if strings.TrimSpace(h.DeleteCmd) == "" {
		return fmt.Errorf("remote_hooks.delete_cmd is required")
	}
	pause := strings.TrimSpace(h.PauseCmd) != ""
	resume := strings.TrimSpace(h.ResumeCmd) != ""
	switch {
	case pause && !resume:
		// A paused sandbox cannot be woken over its own network — ssh just
		// hangs — so without the provider-API resume path a pause would wedge
		// the session permanently. Refuse the config rather than let the first
		// pause discover that.
		return fmt.Errorf("remote_hooks.resume_cmd is required when remote_hooks.pause_cmd is set — " +
			"a paused sandbox cannot be reached over its own network, so af needs the provider-API " +
			"resume path before it may pause anything (see docs/remote-hooks.md)")
	case !pause && resume:
		return fmt.Errorf("remote_hooks.resume_cmd is set without remote_hooks.pause_cmd — " +
			"nothing would ever pause; set pause_cmd or remove resume_cmd")
	}
	if _, err := h.PauseAfterDuration(); err != nil {
		return err
	}
	if !pause && strings.TrimSpace(h.PauseAfter) != "" {
		return fmt.Errorf("remote_hooks.pause_after is set without remote_hooks.pause_cmd — " +
			"nothing would ever pause; set pause_cmd or remove pause_after")
	}
	return nil
}

// DefaultHookPauseAfter is the continuous-idle window pause_after defaults to
// when pause_cmd is configured without it (#5571 W11).
const DefaultHookPauseAfter = 15 * time.Minute

// PauseAfterDuration parses pause_after. An empty value means the default when
// pause_cmd is set and "disabled" when it is not; "0" disables explicitly.
func (h RemoteHooks) PauseAfterDuration() (time.Duration, error) {
	raw := strings.TrimSpace(h.PauseAfter)
	if raw == "" {
		if strings.TrimSpace(h.PauseCmd) == "" {
			return 0, nil
		}
		return DefaultHookPauseAfter, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("remote_hooks.pause_after %q is not a duration af understands "+
			"(try \"15m\", \"1h30m\", or \"0\" to disable): %w", h.PauseAfter, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("remote_hooks.pause_after must be >= 0, got %q", h.PauseAfter)
	}
	return d, nil
}

// IdlePause reports the idle window pausing should use and whether it is
// enabled: pause_cmd configured, pause_after valid and nonzero.
func (h RemoteHooks) IdlePause() (window time.Duration, ok bool) {
	if strings.TrimSpace(h.PauseCmd) == "" {
		return 0, false
	}
	d, err := h.PauseAfterDuration()
	if err != nil || d <= 0 {
		return 0, false
	}
	return d, true
}

// UsesProvisionCmd reports whether this repo is on the ssh-host contract (#2847)
// rather than the endpoint contract. Validate guarantees exactly one is set, so
// this is the discriminator the runtime switches on.
func (h RemoteHooks) UsesProvisionCmd() bool {
	return strings.TrimSpace(h.ProvisionCmd) != ""
}

// removedKeyInUse returns the name of the first removed pre-PR7 hook key present
// in the config, or "" if none are. Backs the actionable migration error in
// Validate.
func (h RemoteHooks) removedKeyInUse() string {
	switch {
	case strings.TrimSpace(h.RemovedListCmd) != "":
		return "list_cmd"
	case strings.TrimSpace(h.RemovedAttachCmd) != "":
		return "attach_cmd"
	case strings.TrimSpace(h.RemovedTerminalCmd) != "":
		return "terminal_cmd"
	}
	return ""
}

// resolveCommandPaths returns a copy of h with every command value that is a
// relative filesystem path rewritten to an absolute path under repoRoot, so
// the hooks execute correctly no matter what the process cwd is — the daemon
// in particular runs hook commands with a cwd unrelated to the repo (#834).
// The value receiver makes the copy: the loaded config struct is never
// mutated.
func (h RemoteHooks) resolveCommandPaths(repoRoot string) *RemoteHooks {
	h.LaunchCmd = resolveHookCommandPath(repoRoot, h.LaunchCmd)
	h.ProvisionCmd = resolveHookCommandPath(repoRoot, h.ProvisionCmd)
	h.DeleteCmd = resolveHookCommandPath(repoRoot, h.DeleteCmd)
	h.PauseCmd = resolveHookCommandPath(repoRoot, h.PauseCmd)
	h.ResumeCmd = resolveHookCommandPath(repoRoot, h.ResumeCmd)
	return &h
}

// resolveHookCommandPath rewrites a single hook command value that is a
// relative filesystem path ("./infra/launch.sh", "infra/launch.sh",
// "../shared/hooks/launch.sh") into an absolute path under repoRoot.
//
// Two kinds of values pass through unchanged, mirroring how exec.Command
// treats its first argument (the whole string is the executable path; hook
// commands are never shell-parsed):
//   - absolute paths, which need no base directory;
//   - bare names without any path separator ("bash", "coder-launch.sh"),
//     which keep exec's $PATH lookup semantics — a separator is exactly what
//     makes exec skip $PATH, so it is also what opts a value into repo-root
//     resolution.
//
// Empty stays empty so RemoteHooks.Validate reports the missing field, not a
// phantom path.
//
// Surrounding whitespace is trimmed first so the IsAbs/separator decision and
// the value handed to exec.Command both see the path the user intended:
// without this, "   /bin/launch.sh" looks relative (IsAbs is false) and gets
// joined onto repoRoot, while "/bin/launch.sh   " is returned untrimmed and
// fails exec with "no such file or directory" (#933). Only the surrounding
// whitespace of the command token is trimmed; a command's arguments are not
// touched because hook commands are never shell-parsed (the whole string is
// the executable path).
func resolveHookCommandPath(repoRoot, cmd string) string {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" || filepath.IsAbs(cmd) || !strings.ContainsRune(cmd, filepath.Separator) {
		return cmd
	}
	return filepath.Join(repoRoot, cmd)
}

// RepoConfig holds per-repository configuration.
type RepoConfig struct {
	// PostWorktreeCommands are shell commands run asynchronously in the worktree
	// directory after a new worktree is created.
	PostWorktreeCommands []string `json:"post_worktree_commands,omitempty"`
	// RemoteHooks, when set, causes all sessions for this repo to use the
	// remote hook backend.
	RemoteHooks *RemoteHooks `json:"remote_hooks,omitempty"`

	// source preserves explicit empty values and the legacy file path for the
	// compatibility layer's provenance. It is never serialized.
	source sourceMetadata
}

// repoStateDir validates repoID and returns the per-repo state directory
// (~/.agent-factory/repos/<id>). Mirrors the validation + containment guard
// from repoInstancesPath so the "repos/" tree is held to the same boundary as
// "instances/".
func repoStateDir(repoID string) (string, error) {
	if err := ValidateRepoID(repoID); err != nil {
		return "", err
	}
	configDir, err := GetConfigDir()
	if err != nil {
		return "", fmt.Errorf("failed to get config dir: %w", err)
	}
	parent := filepath.Join(configDir, "repos")
	dir := filepath.Join(parent, repoID)
	cleanParent := filepath.Clean(parent) + string(filepath.Separator)
	if !strings.HasPrefix(filepath.Clean(dir)+string(filepath.Separator), cleanParent) {
		return "", fmt.Errorf("invalid repo id: resolved path escapes repos directory")
	}
	return dir, nil
}

// repoConfigPath validates repoID and returns the per-repo config file path.
func repoConfigPath(repoID string) (string, string, error) {
	dir, err := repoStateDir(repoID)
	if err != nil {
		return "", "", err
	}
	return dir, filepath.Join(dir, RepoConfigFileName), nil
}

// LoadRepoConfig loads the per-repo config for the given repo ID.
// Returns an empty config (not an error) if none exists.
//
// Legacy location: ~/.agent-factory/repos/<id>/config.json is superseded by
// the in-repo .agent-factory/config.json (#800) and is read for one more
// release as a fallback. Consumers must use ResolveConfig (or its inspection
// variant), which applies the in-repo file over this one; do not read this
// directly.
func LoadRepoConfig(repoID string) (*RepoConfig, error) {
	_, path, err := repoConfigPath(repoID)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &RepoConfig{source: sourceMetadata{path: path, format: FormatJSON}}, nil
		}
		return nil, fmt.Errorf("failed to read repo config %s: %w", prettyHomePath(path), err)
	}
	var cfg RepoConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse repo config %s: %w", prettyHomePath(path), err)
	}
	metadata, err := metadataForSource(data, path, FormatJSON)
	if err != nil {
		return nil, fmt.Errorf("failed to record repo config presence: %w", err)
	}
	cfg.source = metadata
	return &cfg, nil
}

// ResolveCommandPathsForTest exposes resolveCommandPaths to tests in other
// packages, which need to assert that every hook command — including
// provision_cmd — is made absolute against the repo root before exec sees it.
func (h RemoteHooks) ResolveCommandPathsForTest(repoRoot string) *RemoteHooks {
	return h.resolveCommandPaths(repoRoot)
}
