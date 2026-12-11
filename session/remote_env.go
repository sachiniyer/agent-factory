package session

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/remoteenv"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
)

// The operator's injected environment for off-box sessions (#8236).
//
// remote_env.names (global) and hosts.<name>.remote_env (additive, ssh's
// listed hosts only) carry NAMES the daemon resolves at provisioning — from
// its own process environment first, then the operator env file — into
// spec.InjectedEnv. The merged NAME LIST also joins
// spec.SessionEnvPassthrough, which is what admits the values at every layer
// that filters them: the agent-server wrap's `extras`, its `--session-env`
// flags, docker's `-e NAME` forwarder, and the hook launch_cmd's filtered
// environment.
//
// A value never appears on any command line, log line, error string, `af
// debug` output, bug report, or API/JSON response (property 3). Values ride
// in the ProvisionSpec's memory only; every transport keeps them out of argv:
//
//   - ssh / sandbox: writeRemoteEnv streams `NAME=<shell-quoted>` over ssh
//     stdin into a 0600 file in the session dir under `umask 077` — the same
//     channel writeCallbackEnv uses — and the launch sources it before af's
//     own env files, so an injected name overrides the remote account's
//     ambient value (property 8) while af's identity/account scope still
//     wins any collision.
//   - docker: containerEnvironmentNames emits `-e NAME` and the value
//     resolves in the docker client's own environment, which the injected
//     pairs are overlaid onto — never `-e NAME=value` in argv.
//   - hook: the pairs ride launch_cmd's filtered environment (documented as
//     the script's job to forward).
//
// Local sessions are unchanged: no local runtime reads spec.InjectedEnv.

// RemoteEnvFileName is the session-dir file the ssh/sandbox transport writes
// and the launch sources. Its name is deliberately visible — the file is the
// documented delivery contract.
const RemoteEnvFileName = "af-remote.env"

// injectRemoteEnv resolves the operator's configured injection set for one
// provision and mounts it on the spec: spec.InjectedEnv carries the resolved
// name+value+source triples, and every injected name joins
// spec.SessionEnvPassthrough so the existing filter passes it by name.
//
// The error precedence matches the runtime's own: a repo-config resolution
// failure stays the first error a create sees. A denied name (af's own
// AF_*/AGENT_FACTORY_* session markers, tmux's pane stamps, and the _af*/__af*
// in-container shell scratch space), a backend-specific denial from denyExtra
// (backend=docker refuses the names af's own docker client reads for engine
// selection — remoteenv.DockerSelectorDenial), a missing source value, and an
// unsafe env file are all create-time errors named by label — and none ever
// echoes a value.
func injectRemoteEnv(spec *ProvisionSpec, cfg *config.ResolvedConfig, perHost []string, label string, denyExtra func(name string) string) ([]remoteenv.Entry, error) {
	re := cfg.RemoteEnv
	names, err := remoteenv.MergeNames(re.Names, perHost)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	if !config.RemoteEnvConfigured(re) && len(names) == 0 {
		return nil, nil
	}
	for _, name := range names {
		if remoteenv.DeniedName(name) {
			return nil, fmt.Errorf(
				"%s: remote_env name %q is reserved — AF_* and AGENT_FACTORY_* are af's own session markers, TMUX/TMUX_PANE are tmux's pane identity, and _af*/__af* are af's in-container shell scratch; pick another name",
				label, name)
		}
		if denyExtra != nil {
			if reason := denyExtra(name); reason != "" {
				return nil, fmt.Errorf("%s: remote_env name %q is reserved on this backend — %s", label, name, reason)
			}
		}
	}
	vars, err := remoteenv.Resolve(names, remoteEnvFilePath(re), os.Environ())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	spec.InjectedEnv = vars
	merged, err := sessionenv.NormalizeExtraNames(append(
		append([]string(nil), spec.SessionEnvPassthrough...), names...))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	spec.SessionEnvPassthrough = merged
	return remoteenv.Entries(vars), nil
}

// remoteEnvFilePath resolves the configured env-file path: a leading ~ expands
// to the daemon user's home, and a relative path resolves against the daemon's
// working directory the same way every other daemon-local path in config does
// (the caller documents it as daemon-local — the file is read on THIS machine,
// never on the session's remote host). Doctor resolves the same spelling.
func remoteEnvFilePath(re config.RemoteEnvConfig) string {
	return config.ExpandTilde(strings.TrimSpace(re.File))
}

// hostRemoteEnv returns a listed host's additive name set for injection, or
// nil when the provision targets the repo's own [ssh] settings rather than a
// host-list entry — only a listed host carries a per-host injection set
// (#8236's additive rule).
func hostRemoteEnv(listed *config.HostConfig) []string {
	if listed == nil {
		return nil
	}
	return listed.RemoteEnv
}

// RemoteEnvPath is the absolute session-dir path the env file is written to.
func (w *sandboxWorkspace) RemoteEnvPath() string {
	return w.SessionDir + "/" + RemoteEnvFileName
}

// diagOut renders remote subprocess output for an error or log line —
// trimmed and scrubbed of the session's injected values (#8236). The
// failed-call half is handled inside sandboxProvisioner.Run itself; this is
// for the inverse: a successful call whose answer was not understood gets
// embedded in the refusal.
func (w *sandboxWorkspace) diagOut(out []byte) string {
	return string(remoteenv.ScrubInjectedValues(bytes.TrimSpace(out), w.spec.InjectedEnv))
}

// remoteEnvScriptBody renders the file's contents: one shell-quoted
// `NAME='value'` assignment per injected variable, so `set -a && . <file>`
// installs exactly the operator's values. Quoting is unconditional —
// injected values are arbitrary operator material (spaces, quotes, '#',
// newlines), and a sourced file is one place where an unquoted metacharacter
// would run, not merely mis-set.
func remoteEnvScriptBody(vars []remoteenv.Var) string {
	var body strings.Builder
	for _, v := range vars {
		body.WriteString(v.Name)
		body.WriteByte('=')
		body.WriteString(shellQuote(v.Value))
		body.WriteByte('\n')
	}
	return body.String()
}

// remoteEnvWriteScript is the whole argv the write step runs remotely. It
// names the destination path and nothing else — the values are never in it,
// which property 3's test pins.
func remoteEnvWriteScript(path string) string {
	return "umask 077 && cat > " + shellQuote(path)
}

// writeRemoteEnv streams the session's injected variables into the env file
// under the session dir — stdin-fed under `umask 077`, the identical channel
// writeCallbackEnv uses, so a value crosses ssh but never an argv or a log
// line. Called only when the spec carries injected variables, and BEFORE the
// launch so the file exists for the source prefix startAgentServer composes.
func (w *sandboxWorkspace) writeRemoteEnv(timeout time.Duration) error {
	if len(w.spec.InjectedEnv) == 0 {
		return nil
	}
	out, err := w.shell.Run(timeout, remoteEnvWriteScript(w.RemoteEnvPath()), strings.NewReader(remoteEnvScriptBody(w.spec.InjectedEnv)), false)
	if err != nil {
		// The values are NOT in this message: the script names the path, not
		// the values, and they only ever travelled on stdin.
		return fmt.Errorf("writing the session env file failed: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}
