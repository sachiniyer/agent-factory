package daemon

// The daemon's configuration control plane: the config walkthrough-agent
// spawn/reap pair and the config read/write/apply RPCs behind the editor
// surfaces (the web form, the TUI editor, `af config`).
//
// Split out of control_types.go, which had reached the 1000-line production
// limit (#1145). Config is a self-contained surface — none of these types are
// referenced by the session, tab, or lifecycle RPCs — so it is the natural
// seam rather than an arbitrary cut.

import "github.com/sachiniyer/agent-factory/config"

// SpawnConfigAgentRequest asks the daemon to start a config agent in a bare tmux
// session at AF home — no Instance, no worktree, no branch, and no row in the
// session list.
//
// Every field is a PLAIN VALUE, deliberately. The control socket is net/rpc gob,
// which elides zero-value fields, so a *bool false or a *string "" would arrive
// as nil (#1700): optional-pointer fields on this plane need a JSON-backed codec
// to survive. Nothing here is optional, so the hazard cannot apply.
type SpawnConfigAgentRequest struct {
	// Program is the fully resolved command to run (program_overrides already
	// applied by the caller, which is also what preflighted it).
	Program string `json:"program"`
	// Prompt is the briefing, delivered over a tmux paste buffer after the agent
	// is ready. Unbounded: it is streamed via stdin, not passed as an argument.
	Prompt string `json:"prompt"`
}

// SpawnConfigAgentResponse returns the tmux session name AND the absolute socket
// path the client attaches to.
//
// SocketPath is a PLAIN STRING, deliberately, and for the same reason the
// request's fields are: the control socket is net/rpc gob, which elides
// zero-value fields, so a *string would arrive as nil when empty (#1700). A
// missing socket path is a legitimate value here — the daemon returns it empty
// when it could not resolve the socket, and the attach then falls back to its
// default socket — so it must transmit as "" rather than be laundered into nil.
type SpawnConfigAgentResponse struct {
	SessionName string `json:"session_name"`
	// SocketPath is the absolute tmux server socket the session lives on, so the
	// client can pin it with `tmux -S <path> attach-session` (#2019). Empty when
	// the daemon could not resolve it; the attach falls back to the default socket.
	SocketPath string `json:"socket_path"`
}

// ReapConfigAgentRequest tears down a config-agent session once the client is
// done with it.
type ReapConfigAgentRequest struct {
	SessionName string `json:"session_name"`
}

// ReapConfigAgentResponse is empty: reaping either succeeded or errored.
type ReapConfigAgentResponse struct{}

// -- Config (the web config editor's read/write pair) --
//
// config.toml is NOT daemon-owned state. Unlike instances.json (the #960
// single-writer model), it is a file the README tells users to hand-edit, read
// by af and the daemon at startup and guarded by a file lock rather than by
// daemon ownership. These RPCs originally existed for REACH, not arbitration:
// the web UI is a browser and cannot touch the user's disk, so it asks the
// daemon to run the config.SetGlobalConfigValue call other clients ran in their
// own process. Since #3231 the TUI and `af config set` route through the same
// RPC while a daemon is running — not for ownership, but so the lifecycle
// admission gate answers identically for every surface — and write locally only
// when no daemon answers the socket. There is still no daemon-side copy of
// config, no cache to invalidate, and no writer to serialize against beyond the
// lock every writer already takes.

// GetConfigRequest asks for the config manifest zipped with the user's live
// values — every user-facing global key, whether it is settable, and what it is
// set to now. There is no key filter: the manifest is ~20 entries and the editor
// renders all of them.
type GetConfigRequest struct {
	// RepoPath optionally names a project on the daemon's host (absolute, or
	// ~/-relative) whose EFFECTIVE values the rows should show (#7009) — what
	// `af config get --repo` reports. It exists because the daemon cannot learn
	// the web's or a remote TUI's active project any other way. Empty is today's
	// global read, byte for byte.
	RepoPath string `json:"repo_path,omitempty"`
}
type GetConfigResponse struct {
	Entries []config.ConfigEntry `json:"entries"`
	// Path is the config.toml the values were read from, so the UI can tell the
	// user which file it is editing (a user with AF_HOME set is otherwise left
	// guessing). It stays the global file under a project read: edits always
	// write it.
	Path string `json:"path"`
	// ProjectRoot is the canonical repository root a RepoPath read resolved — the
	// scope the entries were actually read in, which can differ from the path
	// sent (a linked worktree resolves to its main checkout).
	ProjectRoot string `json:"project_root,omitempty"`
	// ProjectError says why a RepoPath read fell back to global entries. It names
	// only the requested path (config.ProjectScopeError): this string reaches
	// remote clients, and the resolver's own error can name host paths they did
	// not send.
	ProjectError string `json:"project_error,omitempty"`
}

// ExplainConfigRequest asks for one global config key's layer-by-layer
// provenance — the explain half of the config read surface (#4803, the UI half
// of #2216). The TUI and web editors render the effective value; this is how
// they answer which layer supplied it, through the identical resolver
// `af config get <key> --explain` prints rather than a second precedence
// implementation.
type ExplainConfigRequest struct {
	// Key is the manifest key to explain — a top-level key or a dotted leaf
	// (root_agent resolves through its specialized four-layer trace).
	Key string `json:"key"`
	// RepoPath optionally explains Key in a project on the daemon's host, the
	// same path GetConfigRequest.RepoPath takes (#7009), so an editor showing
	// project rows explains them in that project. Empty is the global explain.
	RepoPath string `json:"repo_path,omitempty"`
}
type ExplainConfigResponse struct {
	// Explanation is config.ResolvedValue verbatim: effective value, default,
	// merge policy, precedence, every source candidate with its result and
	// reason, and per-leaf origins for composite values.
	Explanation config.ResolvedValue `json:"explanation"`
	// Scope names the scope the explanation describes: "global", or "project"
	// when the request named a RepoPath the daemon resolved.
	Scope string `json:"scope"`
	// RunningValueChecked is always false: the trace resolves on-disk sources
	// fresh per call, never the running daemon's in-memory config — the same
	// contract `af config get --explain` prints. Carried so a client surfaces
	// the distinction rather than leaving a reader to assume it.
	RunningValueChecked bool `json:"running_value_checked"`
}

// SetConfigValueRequest sets one key, exactly as `af config set key value` does.
// Value is the raw string form; the daemon hands it to the same validator, so an
// invalid value is rejected here with the identical message rather than being
// written and discovered at the next startup.
type SetConfigValueRequest struct {
	Key   string `json:"key"`
	Value string `json:"value"`
	// HostsEdit, with Key "hosts", asks the daemon to apply ONE per-entry edit to
	// the host table (add or remove) as a single read-modify-write under the config
	// file lock, instead of replacing the whole table from a copy the client read
	// earlier (#5855). Value is ignored then. Nil (omitted) is the ordinary write.
	// A daemon that predates it would ignore the field and write the (empty) Value,
	// so a client must read PingResponse.ConfigHostsEdit first.
	HostsEdit *config.HostsEdit `json:"hosts_edit,omitempty"`
}
type SetConfigValueResponse struct {
	// Result is config.SetResult verbatim — key, canonical value, path, and
	// RequiresRestart — so the web UI echoes what was actually written rather
	// than what it believes it sent.
	Result *config.SetResult `json:"result"`
	// RestartNotice is the per-key effect notice (config.EffectNotice, #2480): the
	// one sentence a save surface shows the user, stating whether this key is live
	// now, waits for the next daemon start, or is a client-side key af picks up on
	// its next launch. The web form renders it verbatim. Named RestartNotice for
	// wire/back-compat; it is no longer a single canned "restart to apply" string.
	RestartNotice string `json:"restart_notice"`
	// Applied and Pending report the ApplyConfig outcome (#2480): the daemon
	// applies the write to itself in place, so a save surface can say what took
	// effect rather than telling the user to restart. Applied keys are live now;
	// Pending keys (root_agents/root_agent until #2216, branch_prefix) take effect
	// on the next daemon start.
	Applied []string `json:"applied"`
	Pending []string `json:"pending"`
	// Warnings carries apply-time notices: tokenless-network exposure, listener
	// rebind failures, and failed/unconfirmed live-apply details. On a failed or
	// unconfirmed apply it also retains Result.Warnings, since ApplyConfig did not
	// return its normal warning set. The web form renders this complete set.
	Warnings []string `json:"warnings,omitempty"`
	// ListenerAddr is where the daemon is ACCEPTING right now for a listener key
	// (network.listen_addr / network.preview_listen_addr) — "" for every other key,
	// and for a listener that is not bound. It exists because moving a listener is
	// the one config write that can cost the caller the connection it is talking
	// over (#3722): the reply has to name the address the operator must re-target
	// to, or they are left rediscovering it by hand — and, after a rebind that
	// FAILED, it names the address still serving rather than the one config now
	// asks for, which is what the deferred notice beside it is about.
	ListenerAddr string `json:"listener_addr,omitempty"`
	// ApplyOutcome is appended to preserve every established response member's
	// wire order. It lets automation distinguish applied, deferred, no-daemon,
	// failed, and unconfirmed saves without parsing RestartNotice or Warnings.
	ApplyOutcome config.ApplyStatus `json:"apply_outcome,omitempty"`
}

// UnsetConfigValueRequest clears one globally unsettable migrated setting.
// It is a separate RPC from SetConfigValue so an older daemon cannot mistake
// an additive "unset" bit for a request to set an empty value.
type UnsetConfigValueRequest struct {
	Key string `json:"key"`
}

type UnsetConfigValueResponse struct {
	Result        *config.UnsetResult `json:"result"`
	RestartNotice string              `json:"restart_notice"`
	Applied       []string            `json:"applied"`
	Pending       []string            `json:"pending"`
	Warnings      []string            `json:"warnings,omitempty"`
	// ListenerAddr as in SetConfigValueResponse. Unsetting a listener key restores
	// its DEFAULT address, which rebinds the socket exactly as a set does — so the
	// two verbs report it identically or one of them is the surface that quietly
	// does not (#3397 is that lesson, on this same pair of handlers).
	ListenerAddr string `json:"listener_addr,omitempty"`
	// Keep this additive field last for the same wire-order contract as set.
	ApplyOutcome config.ApplyStatus `json:"apply_outcome,omitempty"`
}

// ApplyConfigRequest asks the running daemon to apply the on-disk global config
// to itself in place (#2480). The config was already written (by `af config set`,
// the web form's SetConfigValue, or a hand-edit); this only makes the running
// daemon reflect it without a restart or session loss.
type ApplyConfigRequest struct{}

// ApplyConfigResponse reports which changed keys took effect live versus which
// are still pending a restart, plus save-time warnings (#2480 PR2).
type ApplyConfigResponse struct {
	Applied []string `json:"applied"`
	Pending []string `json:"pending"`
	// Warnings carries the tokenless-network exposure notice and any listener rebind
	// failure so a pre-#3231 `af config set` (which applies via the ApplyConfig poke)
	// can print them.
	Warnings []string `json:"warnings,omitempty"`
	// FailedListenerKeys names the socket keys (listen_addr / preview_listen_addr)
	// whose live rebind failed, so the CLI can report THAT key's change as deferred
	// rather than falsely applied.
	FailedListenerKeys []string `json:"failed_listener_keys,omitempty"`
}
