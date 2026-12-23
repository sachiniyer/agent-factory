package commands

import (
	"fmt"
	"os"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/log"

	"github.com/spf13/cobra"
)

// `af agent-server` (#1592 Phase 4 PR1) runs a headless, single-workspace
// agent-server over the HTTP/WS+token protocol — the process that runs inside
// each docker/SSH/hook workspace and is driven by a remote daemon over an authed
// URL. It is the standalone, out-of-process form of the daemon's
// in-process local agent-server: one session's workspace (worktree + tmux),
// exposed over the exact wire the daemon already speaks, behind a bearer token on
// a plain-HTTP listener.
//
// Docker, SSH, and hook runtimes provision it; it can also be run directly for
// testing.

var (
	agentServerListen          string
	agentServerRepo            string
	agentServerTitle           string
	agentServerBranch          string
	agentServerAdoptWorktree   string
	agentServerSeedWorktree    string
	agentServerPolicyFile      string
	agentServerProgram         string
	agentServerProgramResolved bool
	agentServerSessionEnv      []string
	agentServerSessionEnvEmpty []string
	agentServerNoTmuxConfig    bool
)

var agentServerCmd = &cobra.Command{
	Use:   "agent-server",
	Short: "Run a headless single-workspace backend (not the web UI — that is 'af daemon')",
	Long: `Run a headless agent-server for exactly one session's workspace, served over
the same REST + WebSocket protocol the daemon speaks, behind a plain-HTTP
listener that requires a bearer token on every request.

This does not start the web UI, and serves no frontend at all — opening its port
in a browser returns a 404 saying so. If you want the browser app, run the
daemon — any 'af' command starts it — and open http://localhost:8443. The web UI
is bundled into the daemon and served from its network.listen_addr; agent-server is only
the headless per-workspace backend that a daemon drives, and it exists to be
consumed by a daemon rather than opened by a person.

This is the process that runs inside a docker container or on an ssh remote
(#1592 Phase 4): a remote daemon dials the authed URL it exposes and drives the
workspace exactly as it drives a local in-process session. Run it directly only
to host one workspace as a backend for a daemon on another machine.

The listener always requires the token and serves plain HTTP (no TLS) — reach it
over a private network or a tunnel (the docker/ssh runtimes forward a loopback
port). Its token is mandatory for every peer, whatever the global network.require_token
key says: that key governs only the daemon's own web listener. On startup
it prints one JSON line to stdout carrying the bound address and the bearer
token. On SIGINT/SIGTERM it stops the agent and its tabs and keeps the
workspace: the worktree, its uncommitted work and its branch stay on disk for
the daemon's restart to adopt. Only the daemon's explicit kill request deletes
the workspace.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()

		// The container env carries the credential-mount trust pins
		// defined-and-empty (-e SSL_CERT_FILE=) because `docker run` cannot
		// unset an image ENV — but this process is the parent of every
		// non-pane child af starts inside (post-worktree hooks, helpers),
		// and an OpenSSL/rustls reader among them would load the empty
		// value as a path and drop every root. Neutralize before anything
		// spawns: re-point to a real bundle, drop when the image has none,
		// or keep the pin where a forwarded sibling claims the other slot
		// (#7889 R1). Only the names this invocation actually received as
		// --session-env-empty are touched — a session with no credential
		// pins emits none, and every other env name stays byte-identical
		// to master (#7895).
		sessionenv.NeutralizeTrustPathPins(agentServerSessionEnvEmpty)

		repo, err := resolveAgentServerRepo(agentServerRepo)
		if err != nil {
			return err
		}

		return daemon.RunAgentServer(daemon.AgentServerOptions{
			ListenAddr:            agentServerListen,
			RepoPath:              repo,
			Title:                 agentServerTitle,
			Branch:                agentServerBranch,
			AdoptWorktree:         agentServerAdoptWorktree,
			SeedWorktree:          agentServerSeedWorktree,
			PolicyFile:            agentServerPolicyFile,
			Program:               agentServerProgram,
			ProgramResolved:       agentServerProgramResolved,
			SessionEnvPassthrough: agentServerSessionEnv,
			SessionEnvEmpty:       agentServerSessionEnvEmpty,
			NoTmuxConfig:          agentServerNoTmuxConfig,
			// Self-reported so the banner carries it — the provisioning daemon
			// persists it as the session's agent-server generation (#5571 W1.1).
			Version: version,
		}, cmd.OutOrStdout())
	},
}

// resolveAgentServerRepo resolves the --repo flag to the absolute repository
// path the workspace runs against, defaulting to the current directory when the
// flag is unset. A "~/repo" the shell did not expand (single-quoted, or via a
// variable) would otherwise reach NewInstance verbatim and be absolutized into
// "<cwd>/~/repo": the server still binds and prints its token, and the corrupted
// path only surfaces later when the worktree is set up (#1842).
func resolveAgentServerRepo(repoFlag string) (string, error) {
	if repoFlag == "" {
		// os.Getwd is already absolute and cannot contain a leading "~".
		return os.Getwd()
	}
	abs, err := config.ResolveUserPath(repoFlag)
	if err != nil {
		return "", fmt.Errorf("failed to resolve --repo path %q: %w", repoFlag, err)
	}
	return abs, nil
}

func init() {
	agentServerCmd.SetFlagErrorFunc(removedAutoYesFlagError)
	agentServerCmd.Flags().StringVar(&agentServerListen, "listen", "127.0.0.1:0",
		"HTTP TCP bind address (host:port); :0 lets the kernel pick a free port")
	agentServerCmd.Flags().StringVar(&agentServerRepo, "repo", "",
		"Repository path the workspace runs against (default: current directory)")
	agentServerCmd.Flags().StringVar(&agentServerTitle, "title", "",
		"Session title for the workspace (required)")
	agentServerCmd.Flags().StringVar(&agentServerBranch, "branch", "",
		"Exact git branch for the workspace's worktree (default: derived from branch_prefix and the title)")
	agentServerCmd.Flags().StringVar(&agentServerAdoptWorktree, "adopt-worktree", "",
		"Bind this existing linked worktree instead of creating one (set by the provisioning daemon when it reattaches an archived workspace)")
	agentServerCmd.Flags().StringVar(&agentServerSeedWorktree, "seed-worktree", "",
		"Bind this pre-seeded checkout as the workspace instead of adding a worktree (set by the provisioning daemon when provision_cmd returned workspace_seed)")
	agentServerCmd.Flags().StringVar(&agentServerPolicyFile, "policy-file", "",
		"Operator policy file written by the provisioning daemon; when set, this server reads no config from the host's af home")
	agentServerCmd.Flags().StringVar(&agentServerProgram, "program", "",
		"Agent program to run (default: the configured default_program)")
	agentServerCmd.Flags().BoolVar(&agentServerProgramResolved, "program-resolved", false,
		"Treat --program as an already-resolved runtime command")
	agentServerCmd.Flags().StringSliceVar(&agentServerSessionEnv, "session-env", nil,
		"Additional exact environment variable name an agent may inherit (repeatable)")
	agentServerCmd.Flags().StringSliceVar(&agentServerSessionEnvEmpty, "session-env-empty", nil,
		"Environment variable name the pane's exec shim re-asserts defined immediately before the agent execs — defined-and-empty, or a resolved platform trust path for SSL_CERT_FILE/SSL_CERT_DIR (#7889) (repeatable; set by the provisioning daemon's credential-mount env pins)")
	agentServerCmd.Flags().BoolVar(&agentServerNoTmuxConfig, "no-tmux-config", false,
		"Run every tmux invocation with -f /dev/null so the image's /etc/tmux.conf or a ~/.tmux.conf cannot pick programs or write session environment between af's env pins and the agent's exec")
	_ = agentServerCmd.MarkFlagRequired("title")
}
