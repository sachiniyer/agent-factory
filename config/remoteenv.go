package config

import (
	"fmt"

	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/log"
)

// The operator's injected environment for off-box sessions (#8236):
//
//	[remote_env]
//	names = ["CLERK_SECRET_KEY", "NPM_TOKEN"]
//	file  = "~/.config/agent-factory/remote.env"
//
//	[hosts.box1]
//	host = "box1.tailnet.ts.net"
//	remote_env = ["KARGO_API_TOKEN"]   # additive over remote_env.names
//
// remote_env.names are exact variable names the daemon resolves at session
// provisioning — first from its own process environment, then from
// remote_env.file (a daemon-local KEY=value file that must be a regular file
// owned by the daemon's user and mode 0600 or stricter; a symlink is
// refused). The resolved values travel to the remote side by a channel that
// keeps them out of argv, logs, errors and every API row: an ssh-fed 0600
// file in the session directory for ssh/sandbox, docker's bare `-e NAME`
// client-env lookup for docker, and launch_cmd's own environment for the
// hook backend. A host entry's remote_env list merges additively over the
// global names for sessions placed on that listed host.
//
// Global-only, like session_env_passthrough and for the sharper reason: these
// names are credential requests whose values the daemon holds. A checked-in
// `[remote_env]` table or `[hosts.x]` entry is therefore a load error — the
// manifest carries the key as sourceGlobalOnly and the in-repo loader's
// global-only check names it.
type RemoteEnvConfig struct {
	// Names are exact POSIX environment variable names to inject into every
	// off-box session. Values are NEVER part of config — they are resolved
	// from the daemon environment or the File at provision time.
	Names []string `json:"names,omitempty" toml:"names,omitempty"`
	// File is a daemon-local path to the operator env file consulted when a
	// named variable is absent from the daemon environment. "~" expands to
	// the daemon user's home. See the package comment for its contents and
	// safety posture.
	File string `json:"file,omitempty" toml:"file,omitempty"`
}

// ValidateRemoteEnvNames reports why a list cannot be a remote_env names
// list: exact POSIX names only, duplicates folded (the same admission rule
// session_env_passthrough has always enforced — and the same deliberate
// refusal to echo a rejected element, which could be a pasted NAME=value).
func ValidateRemoteEnvNames(key string, names []string) error {
	if _, err := sessionenv.NormalizeExtraNames(names); err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	return nil
}

// ValidateRemoteEnvNamesValue is the `af config set` leaf validator for
// remote_env.names: the comma-split CLI list runs the same admission rule a
// hand-edit meets at load.
func validateRemoteEnvNamesValue(_, value string) error {
	return ValidateRemoteEnvNames("remote_env.names", splitListValue(value))
}

// RemoteEnvConfigured reports whether the resolved config carries an
// injection request at all — either names to resolve or a file to consult.
// An empty [remote_env] table is the not-configured state.
func RemoteEnvConfigured(re RemoteEnvConfig) bool {
	return len(re.Names) > 0 || re.File != ""
}

// sanitizeRemoteEnv drops invalid names at load — warn-and-drop, like
// sanitizeHosts, so a bad optional entry cannot block the whole TUI/CLI on a
// hand-edited file. The writer path (af config set) validates eagerly instead.
func sanitizeRemoteEnv(config *Config) {
	names, err := sessionenv.NormalizeExtraNames(config.RemoteEnv.Names)
	if err != nil {
		log.WarningLog.Printf("ignoring remote_env.names: %v", err)
		config.RemoteEnv.Names = nil
	} else {
		config.RemoteEnv.Names = names
	}
}
