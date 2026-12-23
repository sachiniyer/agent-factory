package config

import (
	"fmt"
	"slices"
	"strings"
)

// Backend selection (#1592 Phase 4 PR3). A repo declares which runtime its
// sessions run on via the in-repo `backend` key, alongside the docker/ssh
// sections that parameterize the sandboxed runtimes. The canonical values
// are the five registered runtimes; validation of the VALUE lives at
// backend-resolution time in the session package (mirroring how RemoteHooks are
// validated when a backend is resolved, not at config load), so the config
// layer only carries the raw strings and structs.
//
// The five canonical `backend` values. `local` (or empty) is the default —
// today's in-process tmux+worktree runtime, unchanged. `hook` is the existing
// remote-hook backend. `docker`, `ssh`, and `sandbox` are the off-box
// sandboxed runtimes.
const (
	BackendLocal   = "local"
	BackendDocker  = "docker"
	BackendSSH     = "ssh"
	BackendSandbox = "sandbox"
	BackendHook    = "hook"
)

// SupportedBackends is the canonical, ordered list of the backend values a user
// may select — the backend analogue of tmux.SupportedPrograms, and the SINGLE
// SOURCE OF TRUTH every surface renders from: the `--backend` flag help, the
// ListBackends RPC (and through it the web's create form), and ParseBackend's
// validation. Order is presentation order: local (the default) first, then the
// sandboxed runtimes, then the BYO-provisioner escape hatch.
//
// Adding a backend means adding it here and registering its runtime; a drift
// guard test in the session package proves this list and the runtime registry
// hold the same set, so a backend can never be constructible-but-unofferable (or
// offered-but-unconstructible). Every client reads the list off the daemon at
// run time rather than hard-coding it, so a new backend reaches the web without
// a web change (#1933).
var SupportedBackends = []string{BackendLocal, BackendDocker, BackendSSH, BackendSandbox, BackendHook}

// defaultInRepoConfig is the built-in schema for repo-only configuration.
// Keep non-zero defaults here rather than relying on InRepoConfig's zero value:
// the provenance resolver reads this exact object when no checked-in key is
// present, and the manifest default parity test covers every scalar field.
func defaultInRepoConfig() *InRepoConfig {
	return &InRepoConfig{Backend: BackendLocal}
}

// SupportedBackendsString returns the canonical user-facing backend enum list,
// comma-separated — the string CLI help and error messages interpolate.
func SupportedBackendsString() string {
	return strings.Join(SupportedBackends, ", ")
}

// DockerConfig parameterizes the docker runtime (#1592 Phase 4; consumed by
// session/backend_docker.go). A session with
// `backend = "docker"` runs its workspace + agent in a container started from
// Image, with RunArgs appended to the `docker run` invocation.
type DockerConfig struct {
	// Image is the container image the session's sandbox is started from. It
	// must carry git + the agent CLIs + the `af` binary (or have `af` copied in
	// per the BYO-image recipe). Required when the docker runtime is selected;
	// the requirement is enforced by the runtime, not at config load.
	Image string `json:"image,omitempty" toml:"image,omitempty"`
	// RunArgs are extra arguments appended verbatim to `docker run` (e.g. extra
	// mounts, env, or resource limits). Optional.
	//
	// NOTE: mounting agent credentials into the container is NOT a docker key.
	// It is the global-only `docker_mount_agent_credentials` operator grant
	// (config.Config), deliberately kept out of this repo-owned table so a cloned
	// repo cannot grant itself the operator's credentials (#2194). See that field.
	RunArgs []string `json:"run_args,omitempty" toml:"run_args,omitempty"`
}

// SSHConfig parameterizes the ssh runtime (#1592 Phase 4; consumed by the
// session package's ssh_*.go provisioning). A session with `backend = "ssh"` runs
// its workspace + agent on Host over an ssh connection, with the agent-server
// reached through a local-forward tunnel.
type SSHConfig struct {
	// Host is the ssh target (`host` or `host:port`) the session is provisioned
	// on. Required when the ssh runtime is selected; enforced by the runtime.
	Host string `json:"host,omitempty" toml:"host,omitempty"`
	// User is the ssh login user. Optional — empty means the daemon's own user
	// (os/user.Current, else $USER).
	//
	// NOT an ssh_config lookup. The runtime runs the ssh binary (#3052), but with
	// -F none, so neither ~/.ssh/config nor /etc/ssh/ssh_config is read — no Match
	// block, Host alias, or per-host User applies here. Every connection parameter
	// af uses is a field of this struct, which is the point: this backend's
	// contract is that af enforces the posture in code.
	User string `json:"user,omitempty" toml:"user,omitempty"`
	// Port is the ssh port. Optional — 0 means the default (22).
	Port int `json:"port,omitempty" toml:"port,omitempty"`
	// IdentityFile is the path to the private key used for auth. Optional —
	// empty falls back to ~/.ssh/id_ed25519, ~/.ssh/id_ecdsa, ~/.ssh/id_rsa and
	// any keys a running ssh-agent holds. Also not an ssh_config IdentityFile
	// directive, for the reason above.
	IdentityFile string `json:"identity_file,omitempty" toml:"identity_file,omitempty"`
	// KnownHosts is the path to the OpenSSH known_hosts file the runtime verifies
	// the remote's host key against (#1592 Phase 4 PR5). Optional — empty defers
	// to the user's ~/.ssh/known_hosts. Host-key verification is always on
	// (secure by default, matching the agent-server's own token requirement); an
	// unknown or changed host key fails the connection with an actionable error.
	// Point this at a dedicated file for ephemeral/CI hosts whose keys you seed
	// out of band.
	KnownHosts string `json:"known_hosts,omitempty" toml:"known_hosts,omitempty"`
}

// ValidateDefaultBackend accepts the empty default_backend (unset: local, as
// before the key existed) and every name in SupportedBackends. Whether the
// project can USE the named backend is a create-time question
// (session.resolveBackendKind), like ssh.host and sandbox.ssh.
func ValidateDefaultBackend(v string) error {
	if v == "" || slices.Contains(SupportedBackends, v) {
		return nil
	}
	return fmt.Errorf("default_backend must be one of [%s] or empty, got %q", SupportedBackendsString(), v)
}
