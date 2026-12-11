package session

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/internal/runtimetoken"
)

// The sandboxWorkspace path accessors — every file af places under the remote
// session dir, kept beside the provision steps that write them. WorkspacePath
// lives in sandbox_seed.go: an adopted seed overrides the fixed clone subdir
// with the seed's own path.

func (w *sandboxWorkspace) AfPath() string     { return w.SessionDir + "/" + sshAfBinaryName }
func (w *sandboxWorkspace) BannerPath() string { return w.SessionDir + "/" + sshBannerName }

// launchPIDPath is the scratch file the detached launch's systemd-scope child
// publishes its own pid through (tmp+mv): systemd-run --scope forks the
// command itself, so `$!` names systemd-run, never the agent-server (#5571
// W1.4). It is launch scaffolding, read and removed by the launching script —
// distinct from agentServerPIDName, the host's durable record of the newest
// server pid a restart must be able to prove dead.
func (w *sandboxWorkspace) launchPIDPath() string { return w.SessionDir + "/agent-server.launch-pid" }

// systemdUnitPart renders the session-dir basename into something a systemd
// unit name accepts (ASCII letters, digits and ./_-), so `systemctl --user
// list-units` names which session a scope belongs to.
func systemdUnitPart(sessionDir string) string {
	base := strings.Trim(filepath.Base(sessionDir), ".-")
	var b strings.Builder
	for _, r := range base {
		switch {
		case r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	name := "af-agent-server-" + b.String()
	if len(name) > 200 {
		name = name[:200]
	}
	return name
}

// CallbackEnvPath is the 0600 file holding AF_DAEMON_URL/AF_DAEMON_TOKEN. It sits
// under SessionDir so the existing one-`rm -rf` teardown reaps the credential
// with the rest of the session.
func (w *sandboxWorkspace) CallbackEnvPath() string { return w.SessionDir + "/" + sshCallbackEnvName }

const sshCallbackEnvName = "af-callback.env"

// PolicyPath is the 0600 file holding the daemon-resolved operator policy the
// agent-server reads instead of this host's config (#5571 W2.5).
func (w *sandboxWorkspace) PolicyPath() string { return w.SessionDir + "/" + sshPolicyName }

const sshPolicyName = "af-policy.json"

// IdentityEnvPath is the 0600 env file holding only AF_TOKEN_REF — the launch
// sources it unconditionally so the token reference lands in the agent-server's
// exec-time environment (#5571 W1.1).
func (w *sandboxWorkspace) IdentityEnvPath() string { return w.SessionDir + "/" + sshIdentityEnvName }

// warnDiscardedAccountEnvNames reads the names-only report the identity
// file's detection block wrote from the remote login environment and names
// each remotely-set name the account boundary discarded, once, with the
// same remedy the credential-mount path prints (#7668). The report lives
// where the sandbox can write, so the read-back is bounded (4 KB cap) and
// only a name in the set af computed for THIS launch may reach the log —
// a planted file can echo nothing else; the env file's `rm -f` already
// made the report reflect this launch alone.
func (w *sandboxWorkspace) warnDiscardedAccountEnvNames(timeout time.Duration) {
	agent := w.spec.Account.Agent
	discarded := discardSetForWarning(agent, w.spec.SessionEnvPassthrough)
	if _, _, ok := w.accountEnv(); !ok || len(discarded) == 0 {
		return
	}
	out, err := w.shell.Run(timeout,
		"head -c 4096 "+shellQuote(w.DiscardedEnvReportPath())+" 2>/dev/null", nil, false)
	if err != nil {
		return
	}
	var names []string
	for _, name := range strings.Fields(string(out)) {
		if _, member := discarded[name]; member {
			names = append(names, name)
		}
	}
	logDiscardedAccountEnvNames("sandbox", agent, "the remote login environment", names)
}

// DiscardedEnvReportPath is the names-only report accountScrubEnv's
// detection block writes from the remote shell — the once-per-session
// record of remotely-set names the account boundary discarded (#7668).
func (w *sandboxWorkspace) DiscardedEnvReportPath() string {
	return w.SessionDir + "/" + discardedEnvReportName
}

const discardedEnvReportName = "af-discarded-env.names"

const sshIdentityEnvName = "af-identity.env"

// ServerTokenPath is the 0600 file `af agent-server` reads its expected bearer
// token from: it sits beside the streamed binary because the remote process
// locates it as <dirname(os.Executable)>/<TokenFileName> (#5571 W1.1).
func (w *sandboxWorkspace) ServerTokenPath() string {
	return w.SessionDir + "/" + runtimetoken.TokenFileName
}

func (w *sandboxWorkspace) LogPath() string { return w.SessionDir + "/" + sshLogName }
