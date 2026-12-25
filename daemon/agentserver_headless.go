package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/internal/runtimetoken"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/sachiniyer/agent-factory/terminal"
)

// The headless single-workspace agent-server (#1592 Phase 4 PR1) — the process
// that runs inside each docker/SSH/hook workspace. It is the mirror
// image of the daemon's in-process localAgentServer: where the daemon drives a
// local session through session.AgentServer directly, this exposes ONE session's
// AgentServer over the exact HTTP/WS+token wire the daemon already speaks, so
// a remote daemon's remoteAgentServer can drive it across the process
// boundary exactly like the in-process one.
//
// It is deliberately NOT the orchestrator (§1.1): no task scheduler, no watch
// supervisor, no multi-session Manager, no disk-state ownership. It owns exactly
// one live session.AgentServer and exposes it. Docker, SSH, and hook runtimes
// provision this process; it can also be run directly for testing.
//
// Reuse, not reimplementation: the HTTP+token listener (startTCPListener), the
// auth+CORS gate (withAuth), the WS PTY broker fan-out (servePTYStream), the
// events plane (serveEvents), the REST envelope dispatch (rpcHandler), and the
// agentproto wire frames are all the Phase-1–3 seams, unchanged. This file is
// only the single-workspace glue that binds one AgentServer to those routes.

// headlessServer hosts exactly one session.AgentServer over the daemon's HTTP/WS
// surface. It is the single-workspace analogue of controlServer: where
// controlServer resolves an AgentServer out of the multi-session Manager,
// headlessServer holds the one it owns directly.
type headlessServer struct {
	// moveSnaps holds the one move bundle this server took (#8656).
	moveSnaps session.MoveSnapshotServer
	moveConvs session.MoveSnapshotServer // the conversation archive (#8656 PR 6)
	// adopted is set when this server was started over a preserved worktree
	// (#5571 W8.6); its non-first-time launch respawns the agent there.
	adopted bool
	// repoPath is the repository this workspace runs against; with the title it
	// names the workspace across an agent-server restart (see editorNamespace).
	repoPath string
	// as is the single workspace's agent-server — the local in-process
	// implementation over tmux (same runtime as the daemon's local sessions),
	// exposed here over the wire.
	as session.AgentServer
	// inst is the workspace's session.Instance itself — the tab roster the
	// /v1/agent/tab-* routes bind to (through the tabs narrowing below) and the
	// resolving arm bindTab falls back to when the AgentServer lacks the
	// id-native plane. hs.as never does (it is inst.AgentServer()), so in
	// production the fallback is dead code; the field exists so the route has
	// the same bind surface the daemon's streamHandler does.
	inst *session.Instance
	// program is the host-resolved agent command, for conversation resume and
	// capture decisions (#5571 W7.2).
	program string
	// tabs is the roster the /v1/agent/tab-* routes create, close, and read —
	// in production the SAME Instance inst points at, narrowed to the five
	// methods the routes need so a wire-shape test can substitute a small fake.
	tabs tabKeeper
	// title is the workspace's session title, echoed in the startup banner so a
	// driver knows which id to name on the /v1/sessions/{id}/stream path.
	title string
	// events is a private events hub so the /v1/events route upgrades and stays
	// alive for surface parity with the daemon. A single-workspace server has no
	// orchestrator mutations to publish, so the plane is deliberately quiet — the
	// session lifecycle events belong to the daemon that drives this server, not
	// to the server itself (§1.1: not the orchestrator).
	events *eventsHub
	// archive collapses concurrent /v1/agent/archive requests onto one in-flight
	// archive (#2997 finding 2). See singleFlightArchive.
	archive singleFlightArchive
	// cpuLedger retains the cross-sample evidence a single /v1/agent/cpu snapshot
	// cannot carry: SIDs verified as workspace sessions (a build orphaned to init
	// by its pane's exit keeps counting) and the last CPU read for every member
	// (a retired pane's contribution cannot cancel a sibling's accumulating work).
	// cpuLedgerPID/cpuLedgerStart pin it to the server it was accumulated under:
	// a recycled tmux server invalidates the old evidence, so it resets on a
	// mismatch. cpuLedgerMu serializes the probe across concurrent calls.
	cpuLedgerMu    sync.Mutex
	cpuLedger      *proctree.TreeLedger
	cpuLedgerPID   int
	cpuLedgerStart uint64
	// editor is the workspace's code-server supervisor (W5.4), created on first use.
	editor agentEditor
	// captureStop ends the re-arming Codex conversation captures (#8341) on
	// shutdown; nil on a server a test built by hand.
	captureStop     chan struct{}
	captureStopOnce sync.Once
}

// tabKeeper is the tab-roster surface the /v1/agent/tab-* routes bind to
// (#5571 W4.3). It is *session.Instance narrowed to exactly the methods the
// routes call — the routes never touch tmux, the worktree, or persistence
// themselves — so the wire contract can be exercised without a started session.
// Every method is the Instance admission path (AddShellTabWithID keeps the
// started/archived/account fences; CloseTabByID is the same close the daemon's
// own route issues) — a remote caller gets no looser path than a local one.
type tabKeeper interface {
	// TabsData projects the roster (agent tab first) plus each tab's exit
	// evidence — the /v1/agent/tabs payload.
	TabsData() []session.TabData
	// RecordTabExits probes un-recorded PTY tabs (process, and shell since
	// #7944) before a roster read so a tab whose command already finished does
	// not report a stale absence — the read side of stampTabExit's restore
	// path.
	RecordTabExits()
	// AddShellTabWithID spawns a shell tab, assigning the daemon-supplied id
	// verbatim (idempotency key for the replayed create).
	AddShellTabWithID(id string) (*session.Tab, error)
	// AddProcessTabWithID spawns a process tab under the supplied id; command
	// and name are the request's own fields.
	AddProcessTabWithID(id, command, requestedName string) (*session.Tab, error)
	// CloseTabByID closes the tab a stable id names — ErrTabGone when it names
	// nothing, which the shared envelope maps to 404.
	CloseTabByID(tabID string) error
}

// AgentServerOptions configures a headless agent-server process.
type AgentServerOptions struct {
	// ListenAddr is the HTTP TCP bind address (host:port). "127.0.0.1:0" — the
	// loopback zero-config default — lets the kernel pick a free port, reported
	// back in the startup banner.
	ListenAddr string
	// RepoPath is the git repository the single workspace runs against.
	RepoPath string
	// Title is the session title for the single workspace (required).
	Title string
	// Program is the agent program to run (empty ⇒ the config default).
	Program string
	// ProgramResolved means Program is the final command selected by the outer
	// runtime and must not be offered to program_overrides a second time.
	ProgramResolved bool
	// SessionEnvPassthrough carries exact operator-approved variable names from
	// the outer runtime. Values remain in this host's environment.
	SessionEnvPassthrough []string
	// SessionEnvEmpty carries the credential-mount pins: names the pane's exec
	// shim re-asserts defined-and-empty at the last boundary before the agent
	// execs, so nothing between the container's env and that exec can re-set
	// them (#7529 R1).
	SessionEnvEmpty []string
	// NoTmuxConfig makes every tmux invocation this server runs skip the system
	// and user config files (-f /dev/null): inside a container the image's
	// /etc/tmux.conf or a ~/.tmux.conf could otherwise pick default-shell or
	// write session environment before the agent's exec (#7529 R1).
	NoTmuxConfig bool
	// Branch is the exact branch the daemon named for this session (#5571 W2.4).
	// Empty derives it from this host's own branch_prefix, as before.
	Branch string
	// AdoptWorktree is an existing linked worktree this server binds instead of
	// creating one (#5571 W8.6). The provisioning daemon proved it present and on
	// Branch before starting this process.
	AdoptWorktree string
	// SeedWorktree is a pre-seeded checkout the provisioning daemon adopted as
	// the session's workspace (provision_cmd's "workspace_seed", #5571 W11):
	// already verified, fetched, and checked out on Branch. The in-sandbox
	// backend binds it as the session's worktree — running post_worktree_commands
	// in it like any fresh workspace — rather than `git worktree add`-ing a
	// second checkout empty of the build outputs the seed exists to keep.
	SeedWorktree string
	// PolicyFile is the daemon-resolved operator policy (config.AgentPolicy).
	// When set, this process answers every config read from it and never reads
	// or creates anything under its own host's af home (#5571 W2.5); a file it
	// cannot read or parse fails the start rather than falling back to the host.
	PolicyFile string
	// Version is this binary's own build stamp, echoed in the startup banner so
	// the provisioning daemon can persist which agent-server generation the
	// session runs (#5571 W1.1 — reattach keys off it). Empty means the banner
	// omits it, which a persisted row reads as "pre-W1.1".
	Version string
}

// AgentServerInfo is the machine-readable startup banner the process prints to
// stdout as one JSON line the instant the listener binds. A driver reads it to
// learn the concrete bound address (port filled in for :0) and the bearer token
// to present — the same facts the daemon's tcpListenerInfo carries, surfaced on
// stdout because the agent-server has no daemon log the operator watches. The
// listener is plain HTTP (no TLS), so there is no cert path or fingerprint to
// carry; the token authenticates and the driver reaches it over a private
// network / tunnel (the docker runtime publishes a loopback port, ssh forwards
// one).
type AgentServerInfo struct {
	Addr  string `json:"addr"`
	Token string `json:"token"`
	Title string `json:"title"`
	// Version is the server binary's self-reported build stamp (#5571 W1.1).
	// omitempty keeps the wire byte-identical for a server that has none.
	Version string `json:"version,omitempty"`
	// Program is the command this host resolved and bound — the daemon sent
	// the configured name and flags; the executable's absolute path only
	// exists after the login-shell probe here (#5571 W2.1). The driver records
	// it as the runtime's launch evidence.
	Program string `json:"program,omitempty"`
}

// RunAgentServer builds the single workspace's agent-server, binds the HTTP+token
// listener, prints the startup banner to stdout, and blocks until SIGINT/SIGTERM,
// at which point it tears the workspace down. It is the process body behind
// `af agent-server`.
//
// The listener always requires the token here (unlike the daemon, where the TCP
// listener's token is loopback-exempt): the agent-server exists to be reached
// over the network by a remote daemon. The transport is plain HTTP (no TLS) — the
// token travels over it, so a driver reaches the agent-server over a private
// network or tunnel controlled by the off-box runtime. It reuses
// startTCPListener verbatim — the same token/gate wiring the daemon's
// `listen_addr` opt-in uses.
func RunAgentServer(opts AgentServerOptions, stdout io.Writer) error {
	if opts.Title == "" {
		return fmt.Errorf("agent-server requires a session title (--title)")
	}
	if opts.RepoPath == "" {
		return fmt.Errorf("agent-server requires a repository path (--repo)")
	}

	if opts.PolicyFile != "" {
		policy, perr := config.LoadAgentPolicyFile(opts.PolicyFile)
		if perr != nil {
			return fmt.Errorf("af agent-server: %w", perr)
		}
		config.InstallAgentPolicy(policy)
	}

	// Set before any session work: from here on every tmux invocation this
	// process runs skips the repo/image's config files (#7529 R1).
	if opts.NoTmuxConfig {
		tmux.SetNoConfigFiles(true)
	}

	// LoadConfig honors cors_allowed_origins/default_program for a configured
	// host; a sandbox with no config file falls back to defaults.
	cfg, err := config.LoadConfig()
	if err != nil {
		cfg = config.DefaultConfig()
	}
	cfg.ListenAddr = opts.ListenAddr

	program := opts.Program
	if program == "" {
		program = cfg.DefaultProgram
	}
	branchPrefix := cfg.BranchPrefix

	// An unresolved program is an agent KEY (the internal transports send
	// --program-resolved for an already-configured command). Configured
	// program_overrides must apply while the key is still the key —
	// resolving "claude" to an absolute path first would make
	// program_overrides.claude unreachable (#5578 review).
	//
	// A launch-class resolve: when the project's config cannot be read in time
	// it fails the create with an actionable error instead of resolving the key
	// through the global program_overrides (#7077).
	if !opts.ProgramResolved {
		resolved, rerr := session.ResolveProgramForPath(opts.RepoPath, program)
		if rerr != nil {
			return fmt.Errorf("af agent-server: %w", rerr)
		}
		program = resolved
	}
	// The daemon sends the configured program name and flags, never its own
	// auto-detected path — this host's filesystem is where the executable must
	// exist (#5571 W2.1). Resolve it against the login-shell PATH (the spawn
	// environment — sshd's default PATH or a hook's env — is not the operator's
	// login PATH) and adopt that PATH so the agent pane inherits it. A program
	// the host cannot resolve fails the create now rather than producing a
	// live session whose agent pane exits 127.
	resolvedProgram, loginPATH, rerr := session.ResolveProgramOnHost(context.Background(), program)
	if rerr != nil {
		return fmt.Errorf("af agent-server: %w", rerr)
	}
	if loginPATH != "" {
		// The directory holding the staged af keeps PATH precedence over
		// whatever the login profile put first (#5877). The launch exports it
		// — the session dir's colon-free spelling, or the af-owned indirection
		// when the session dir contains ':' (#7770) — so the pin lands on the
		// entry the launch actually put on PATH; a hand-run server with no
		// export keeps pinning the staged binary's own dir.
		pinDir, perr := session.PanePathDir(os.Args[0], os.Getenv(session.SessionPathDirEnv))
		if perr != nil {
			return fmt.Errorf("af agent-server: %w", perr)
		}
		loginPATH = session.PinPATHDir(loginPATH, pinDir)
		if err := os.Setenv("PATH", loginPATH); err != nil {
			log.WarningLog.Printf("agent-server: could not adopt login-shell PATH for the agent pane: %v", err)
		}
	}

	// An account-scoped sandbox proves executable attribution BEFORE any pane can
	// receive the scope: the resolved command must name an absolute executable, not
	// a bare name a workspace-relative PATH entry could answer (#5571 W7.4).
	if agent := os.Getenv(session.AccountScopeAgentEnv); agent != "" {
		if err := session.RequireAttributedAccountProgram(resolvedProgram, agent); err != nil {
			return fmt.Errorf("af agent-server: %w", err)
		}
	}

	instance, err := session.NewInstance(session.InstanceOptions{
		Title:   opts.Title,
		Path:    opts.RepoPath,
		Program: resolvedProgram,
		// Host resolution above produced the final command; ProgramResolved
		// keeps its contract — only a caller that flagged --program-resolved
		// pins it against the sandbox's own program_overrides.
		ProgramResolved:       opts.ProgramResolved && resolvedProgram != "",
		SessionEnvPassthrough: opts.SessionEnvPassthrough,
		SessionEnvEmpty:       opts.SessionEnvEmpty,
		// The outer daemon hands the callback pair to this process's environment
		// through the provisioner's env file; a sandbox provisioned WITHOUT one
		// (mint refused, or remote forwarding off) can never serve an af verb —
		// say so on the instance so the injected guidance stops teaching them
		// (#5571 W3.1).
		CallbackUnavailable: os.Getenv("AF_DAEMON_URL") == "" || os.Getenv("AF_DAEMON_TOKEN") == "",
		// The daemon holds this session as a remote workspace and admits its tabs
		// accordingly; the injected guidance must match (#5571 W3.3).
		HostedRemotely: true,
		// What /v1/health tells the daemon this server speaks; the guidance
		// follows it rather than a static floor (#5878).
		AdvertisedFeatures: agentServerWireFeatures,
		// This process's startup config is its frozen branch-naming snapshot, just
		// like the host daemon's. NewGitWorktree must not reload a later save.
		BranchPrefix: &branchPrefix,
		BranchName:   opts.Branch,
		// A seeded provision binds the checkout the daemon adopted rather than
		// deriving a fresh worktree placement (#5571 W11).
		SeedWorktree: opts.SeedWorktree,
		// The in-sandbox agent-server ALWAYS runs the local runtime (tmux + git
		// worktree against RepoPath) — it IS the sandbox (§1.2). Force it explicitly
		// so a workspace whose repo config declares backend=docker/ssh/hook does
		// not recursively provision another sandbox inside itself.
		Backend: session.BackendLocal,
	})
	if err != nil {
		return fmt.Errorf("failed to build workspace instance: %w", err)
	}

	// The relaunch (W7.1) and agent swap respawn through the local runtime, and a
	// respawn that rebuilds a deleted worktree must make its stale-pane teardown
	// obligation durable first. The driving daemon installs those callbacks on ITS
	// instances; this one needs its own, backed by a marker in the session dir (#5824).
	sessionDir, sdErr := runtimetoken.SessionDir()
	if sdErr != nil {
		return fmt.Errorf("agent-server: %w", sdErr)
	}
	if err := installAgentServerRebuildCallbacks(instance, sessionDir, opts.RepoPath, opts.Title); err != nil {
		return fmt.Errorf("agent-server: %w", err)
	}
	// The swap recorder's terminal record + discard tombstone survive an
	// agent-server restart in the same session dir (#7793): without this, a
	// restarted server answers anonymous "none" for a swap it already settled,
	// a settled host probes scopeUnknown, and the durable in-flight record's
	// restart reconcile fences the row forever. Rehydrate before AgentServer()
	// builds the localAgentServer whose recorder it backs. The install probes
	// the session dir first (#7907): a dir this server's uid cannot write is
	// surfaced loudly at startup rather than discovered at the first swap —
	// where master's checkpoint still unlinks the old record or refuses the
	// rotation exactly as it always did.
	if err := instance.InstallDurableAccountSwapRecord(sessionDir, session.RebuildTeardownKey(opts.RepoPath, opts.Title)); err != nil {
		return fmt.Errorf("agent-server: %w", err)
	}

	if opts.AdoptWorktree != "" {
		if err := instance.AdoptExistingWorktree(opts.AdoptWorktree); err != nil {
			return fmt.Errorf("agent-server: %w", err)
		}
	}

	hs := &headlessServer{
		adopted: opts.AdoptWorktree != "",
		as:      instance.AgentServer(),
		inst:    instance,
		program: resolvedProgram,
		tabs:    instance,
		title:   opts.Title,
		events:  newEventsHub(),
		// The workspace's crash-stable editor identity (#6092): repo + title.
		repoPath:    opts.RepoPath,
		captureStop: make(chan struct{}),
	}

	// A previous agent-server for this workspace may have been killed hard and left
	// its editor running (#6092); end it now rather than when someone next opens one.
	if err := hs.acquireEditorNamespace(); err != nil && !errors.Is(err, errEditorWorkspaceBusy) {
		log.WarningLog.Printf("agent-server: sweeping a previous server's editor: %v", err)
	}

	// The bearer token this server expects comes from a 0600 file beside this
	// binary when the provisioning daemon placed one there (#5571 W1.1): a
	// per-session credential derived from the daemon's runtime-identity key,
	// replacing this host's shared daemon-token. It is read from the FILE —
	// never argv or the environment — so neither the token nor its path can
	// reach anything this server spawns. When the file is absent the listener
	// keeps the file-backed daemon-token of the AF home it runs under, the
	// pre-W1.1 shape.
	suppliedToken, err := runtimetoken.SuppliedAgentServerToken()
	if err != nil {
		return fmt.Errorf("agent-server: %w", err)
	}
	var listenerAuth *tcpListenerAuth
	if suppliedToken != "" {
		expected := suppliedToken
		listenerAuth = &tcpListenerAuth{
			expectedForRequest: func(*http.Request) (string, error) { return expected, nil },
		}
	}

	// The agent-server's token is MANDATORY for every peer — it exists to be
	// reached over the network by a remote daemon, so the token must never be
	// optional and loopback is NOT exempt (unlike the daemon web listener, #1696).
	// The zero-value policy is exactly that strict posture; pass it explicitly so
	// the intent is on the page and a future require_token=false in the host
	// config can never weaken this listener.
	closeTCP, tcpInfo, err := startTCPListener(hs.newMux(), cfg.ListenAddr, cfg, tokenGatePolicy{}, withoutWebShell, listenerAuth, nil)
	if err != nil {
		return fmt.Errorf("failed to start agent-server listener on %q: %w", opts.ListenAddr, err)
	}

	info := AgentServerInfo{
		Addr:    tcpInfo.Addr,
		Token:   tcpInfo.Token,
		Title:   opts.Title,
		Version: opts.Version,
		Program: resolvedProgram,
	}
	if suppliedToken != "" {
		// An auth override leaves tcpInfo.Token empty — the listener has no
		// single credential to advertise — so the banner names the supplied one
		// directly. The provisioning daemon verifies it matches what it derived.
		info.Token = suppliedToken
	}
	// The startup banner is a single JSON line on stdout — the agent-server's only
	// channel to hand a driver the address+token, since it runs headless with
	// no daemon log to read (mirrors tcpListenerInfo's role for the daemon).
	if data, mErr := json.Marshal(info); mErr == nil {
		fmt.Fprintln(stdout, string(data))
	}
	log.InfoLog.Printf("af agent-server listening on %s (plain HTTP) for workspace %q", info.Addr, info.Title)

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan

	// Stop accepting connections, then stop the agent and tabs. The workspace
	// stays (#8737): a signal is as often a reboot or an OOM stop as a teardown,
	// and only the explicit Kill RPC deletes.
	_ = closeTCP.close()
	hs.stopConversationCaptures()
	if err := hs.stopEditor(); err != nil {
		log.WarningLog.Printf("agent-server: workspace editor teardown on shutdown: %v", err)
	}
	if err := hs.shutdownWorkspace(); err != nil {
		log.WarningLog.Printf("agent-server: workspace teardown on shutdown: %v", err)
	}
	return nil
}

// installAgentServerRebuildCallbacks arms the durable callbacks a rebuilding
// respawn requires on the in-sandbox agent-server — and states the one it
// deliberately does NOT arm.
//
// The teardown obligation gets a marker file in the session dir (#5824):
// durable state THIS process can write. The sibling durable callback — the
// branch-ownership arm — gets an explicit nil waiver instead of an install:
// it is a whole-row persist, and this process owns no session row — the row
// lives in the driving daemon's store, which installs its own writer on the
// respawn whose rebuilds reach this host. Nil keeps the pre-add arm
// in-memory only — the same posture every create path carries, since no
// create path installs a writer either — and it must keep firing nothing
// rather than refusing: a refusal would break agent-server relaunch.
func installAgentServerRebuildCallbacks(instance *session.Instance, sessionDir, repoPath, title string) error {
	if err := instance.InstallDurableRebuildTeardown(sessionDir, session.RebuildTeardownKey(repoPath, title)); err != nil {
		return err
	}
	instance.SetBranchOwnershipNotify(nil)
	return nil
}

// newMux builds the single-workspace route table. The control plane mirrors the
// session.AgentServer interface 1:1 under /v1/agent/* (the contract PR2's
// remoteAgentServer speaks), and the WS PTY + events planes are served at the
// SAME paths the daemon serves so a driver reuses the identical client
// (apiclient.DialStream dials /v1/sessions/{id}/stream). Every route is wrapped
// in the token gate by startTCPListener, exactly like the daemon mux.
func (hs *headlessServer) newMux() *http.ServeMux {
	mux := http.NewServeMux()

	// Liveness alias, matching the daemon's GET /v1/health.
	mux.HandleFunc("GET /v1/health", hs.healthHandler)

	// Control REST — the session.AgentServer interface over the shared envelope
	// dispatch (rpcHandler: POST-only, {data,error} envelope, 400/413/500 mapping).
	mux.HandleFunc("/v1/agent/provision", rpcHandler(hs.Provision))
	// rpcHandlerCtx: a launch whose caller has gone starts nothing (#8853).
	mux.HandleFunc("/v1/agent/launch", rpcHandlerCtx(hs.Launch))
	mux.HandleFunc("/v1/agent/restore-tabs", rpcHandler(hs.RestoreTabs))
	mux.HandleFunc("/v1/agent/expose", rpcHandler(hs.Expose))
	mux.HandleFunc("/v1/agent/snapshot", rpcHandler(hs.Snapshot))
	mux.HandleFunc(session.AgentSetupStatusPath, rpcHandler(hs.SetupStatus))
	mux.HandleFunc("/v1/agent/preview", rpcHandler(hs.Preview))
	mux.HandleFunc("/v1/agent/composer-frame", rpcHandler(hs.ComposerFrame)) // "composer-frame" (#8235)
	mux.HandleFunc("/v1/agent/alive", rpcHandler(hs.Alive))
	mux.HandleFunc(session.AgentFollowConversationPath, rpcHandler(hs.FollowConversation))
	// Internal like the rest of /v1/agent/* — the daemon's idle-pause evaluator
	// samples it twice over pause_after (#5571 W11).
	mux.HandleFunc("/v1/agent/cpu", rpcHandler(hs.TreeCPU))
	mux.HandleFunc("/v1/agent/send-prompt", rpcHandler(hs.SendPrompt))
	// The #7545 staged-draft recheck, ferried for the daemon's watch (#7546).
	// Internal like the rest of /v1/agent/* — daemon-to-agent-server only,
	// same token gate as send-prompt, never a public API surface.
	mux.HandleFunc("/v1/agent/bound-draft-still-staged", rpcHandler(hs.BoundDraftStillStaged))
	// Compatibility tripwire for older daemons. The behavior is gone, but an
	// old caller gets migration guidance instead of a successful no-op.
	mux.HandleFunc("/v1/agent/tap-enter", rpcHandler(hs.RemovedAutoYes))
	mux.HandleFunc("/v1/agent/archive", rpcHandler(hs.Archive))
	mux.HandleFunc(session.AgentProposalUncheckpointedPath, rpcHandler(hs.ProposalUncheckpointed))
	mux.HandleFunc("/v1/agent/kill", rpcHandler(hs.Kill))
	mux.HandleFunc("/v1/agent/workspace-facts", rpcHandler(hs.WorkspaceFacts))
	mux.HandleFunc("/v1/agent/move-snapshot", rpcHandlerCtx(hs.MoveSnapshot))
	mux.HandleFunc("/v1/agent/move-stop", rpcHandler(hs.MoveStop))
	mux.HandleFunc("/v1/agent/move-conversation", rpcHandler(hs.MoveConversation))
	mux.HandleFunc("GET /v1/agent/move-conversation-archive", hs.moveConvs.ServeBundle)
	mux.HandleFunc("GET /v1/agent/move-bundle", hs.moveSnaps.ServeBundle)
	mux.HandleFunc("/v1/agent/stop", rpcHandler(hs.StopPreserving))
	// W7.1: stop the agent and start it again in this workspace, resuming the
	// provider's conversation. Advertised as the "relaunch" feature.
	mux.HandleFunc("/v1/agent/relaunch", rpcHandler(hs.Relaunch))
	mux.HandleFunc(agentproto.EditorPath, rpcHandler(hs.Editor))
	mux.HandleFunc(agentproto.EditorStopPath, rpcHandler(hs.EditorStop))
	// W7.5: swap the agent for another in this workspace. Advertised as the
	// "agent-swap" feature.
	mux.HandleFunc("/v1/agent/swap-agent", rpcHandler(hs.SwapAgent))
	// W7.6: rotate the account scope and relaunch. Advertised as the
	// "account-swap" feature.
	mux.HandleFunc("/v1/agent/swap-account", rpcHandler(hs.SwapAccount))
	mux.HandleFunc("/v1/agent/swap-account-status", rpcHandler(hs.SwapAccountStatus))
	mux.HandleFunc("/v1/agent/swap-account-discard", rpcHandler(hs.DiscardAccountNext))
	// The W4.3 tab surface (#5571): stable-id create/close and the roster with
	// exit evidence, over the same envelope dispatch. These are the routes the
	// "tab-api" feature token on /v1/health advertises.
	mux.HandleFunc("/v1/agent/tab-create", rpcHandler(hs.TabCreate))
	mux.HandleFunc("/v1/agent/tab-close", rpcHandler(hs.TabClose))
	mux.HandleFunc("/v1/agent/tabs", rpcHandler(hs.Tabs))
	// #5997: the daemon names the agent tab. Advertised as "agent-tab-id".
	mux.HandleFunc("/v1/agent/agent-tab-id", rpcHandler(hs.AgentTabID))

	// WS data plane — same paths, same broker, same wire as the daemon (§1.1: all
	// over the same routes the daemon mux already serves).
	mux.HandleFunc("GET /v1/sessions/{id}/stream", hs.streamHandler)
	mux.HandleFunc("GET /v1/sessions/{id}/stream-info", hs.streamInfoHandler)
	mux.HandleFunc("GET /v1/events", hs.eventsHandler)

	// Loopback port relay (W5.1): raw TCP to 127.0.0.1:<port> in the workspace.
	mux.HandleFunc("GET "+agentproto.RelayPath, hs.relayHandler)

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeHTTPError(w, r, http.StatusNotFound, fmt.Errorf("unknown route %q", r.URL.Path))
	})
	return mux
}

// agentServerWireFeatures is the capability token list /v1/health advertises
// (#5571 W4.3): `version` says which af build answered, `features` says which
// surfaces it speaks, so a driving daemon can learn what a sandbox agent-server
// offers BEFORE calling a route that might not exist on an older build — the
// additive-contract answer to wire drift, where a missing token means degrade
// rather than fail. Tokens name route clusters, not the implementation, so a
// client tests "tab-api" rather than inferring it from the version string.
var agentServerWireFeatures = []string{
	// "tab-api": POST /v1/agent/tab-create, /v1/agent/tab-close, and
	// /v1/agent/tabs — stable-id create/close plus the roster with exit
	// evidence.
	"tab-api",
	// "tab-id-addressing": ?tab_id= on the WS stream and tab_id on preview —
	// the id-addressed data plane (ws_pty.go's bindTab picks the binding).
	"tab-id-addressing",
	// "agent-tab-id": POST /v1/agent/agent-tab-id — the daemon tells the sandbox
	// which stable id its agent tab carries, so the agent tab is addressed by id
	// like every other tab (#5997).
	session.AgentTabIDFeature,
	// "relaunch": POST /v1/agent/relaunch — stop the agent and start it again
	// in this workspace with the provider's resume (#5571 W7.1).
	session.RelaunchFeature,
	// "move-snapshot": POST /v1/agent/move-stop and /v1/agent/move-snapshot, GET /v1/agent/move-bundle
	// and include_ignored on /v1/agent/workspace-facts — the sandbox side of a
	// move back to local (#8656).
	session.MoveSnapshotFeature,
	session.MoveConversationFeature, // #8656 PR 6: see headlessServer.MoveConversation
	// "editor": POST /v1/agent/editor and /v1/agent/relay?target=editor — the
	// workspace's own code-server, relayed to the daemon (#5571 W5.4).
	agentproto.EditorFeature,
	// "agent-swap": POST /v1/agent/swap-agent — replace the agent with another
	// in this workspace, resolving the new agent's program on this host (#5571 W7.5).
	session.SwapAgentFeature,
	// "account-swap": POST /v1/agent/swap-account — rotate the staged account
	// scope in and relaunch the agent on it (#5571 W7.6).
	session.AccountSwapFeature,
	// "account-swap-discard": POST /v1/agent/swap-account-discard — drop the
	// staged scope serialized with the swap, tombstoning the swap's id so a
	// queued request can never commit it (#7773 R2).
	session.AccountSwapDiscardFeature,
	// "account-swap-scoped-stage": the swap-account staging protocol under
	// which the daemon stages at account.next.<swap-id> and the request's
	// scoped_stage marker says which spelling this server's rename consumes
	// (#7793). A server without it still rotates the shared account.next.
	session.AccountSwapScopedStageFeature,
	// "tab-restore": a restart adoption's Launch carries the roster; survivors
	// are rebound, never re-run (W1.4, #6162).
	session.TabRestoreFeature,
	// "tab-restore-retry": POST /v1/agent/restore-tabs, the same rebind on a
	// running server (#6235).
	session.TabRestoreRetryFeature,
	// "tree-cpu": POST /v1/agent/cpu — the workspace process tree's cumulative
	// CPU clock, the idle-pause evaluator's "is it working" evidence (#5571
	// W11).
	session.TreeCPUFeature,
	session.ComposerFrameFeature, // POST /v1/agent/composer-frame: see agentserver_headless_composer_frame.go
}

// agentHealthResponse is GET /v1/health's payload: liveness, the build version
// the banner also carries, and the wire features this server speaks (#5571
// W4.3).
type agentHealthResponse struct {
	OK       bool     `json:"ok"`
	Version  string   `json:"version"`
	Features []string `json:"features"`
}

// healthHandler answers GET /v1/health with liveness plus the version/features
// advertisement — the property that makes the route a capability probe, not
// just a ping.
func (hs *headlessServer) healthHandler(w http.ResponseWriter, r *http.Request) {
	writeHTTPSuccess(w, r, agentHealthResponse{
		OK:       true,
		Version:  Version(),
		Features: agentServerWireFeatures,
	})
}

// --- control REST: 1:1 mirror of session.AgentServer -----------------------

// agentLifecycleRequest carries the firstTimeSetup flag Provision/Launch take: a
// fresh create materializes the worktree and spawns; a restore reconnects.
type agentLifecycleRequest struct {
	FirstTimeSetup bool `json:"first_time_setup"`
	// RestartAdoption marks the launch that adopts a restarted agent-server's
	// surviving workspace (W1.4); only it is refused a guessed respawn.
	RestartAdoption bool `json:"restart_adoption,omitempty"`
	// SiblingTabs: non-agent tabs the daemon's row records (restart adoption).
	SiblingTabs int `json:"sibling_tabs,omitempty"`
	// Tabs: the surviving-tab roster (feature tab-restore).
	Tabs []session.TabData `json:"tabs,omitempty"`
	// Conversation is the daemon's recorded conversation for this launch to
	// resume (#5571 W7.2); honored only where this host's provider store holds it.
	Conversation *session.AgentConversationData `json:"conversation,omitempty"`
}

// agentExposeResponse is StreamEndpoint over the wire — where this session's data
// plane is reachable. For the local runtime it is Local=true with an empty URL;
// the driver then dials the WS stream on this same listener.
type agentExposeResponse struct {
	Local bool   `json:"local"`
	URL   string `json:"url"`
}

func (hs *headlessServer) Expose(_ struct{}, resp *agentExposeResponse) error {
	ep, err := hs.as.Expose()
	if err != nil {
		return err
	}
	resp.Local = ep.Local
	resp.URL = ep.URL
	return nil
}

// agentSnapshotResponse is Observation over the wire — the non-interactive poll
// the daemon reads each tick.
type agentSnapshotResponse struct {
	Updated     bool                      `json:"updated"`
	Baseline    bool                      `json:"baseline"`
	HasPrompt   bool                      `json:"has_prompt"`
	Content     string                    `json:"content"`
	ModelChange *session.AgentModelChange `json:"model_change,omitempty"`
	// Captured reports whether this server's own pane probe actually
	// captured (#5221 review): the daemon's observation streak must not count
	// a snapshot whose in-sandbox capture-pane failed. Always sent so the
	// client can distinguish a reported miss from a server that predates the
	// field.
	Captured bool `json:"captured"`
	// Reflow marks an updated frame attributed to a viewer resize (#7434) —
	// churn a no-indicator agent must not answer an attention request with.
	// Always sent like Captured so a new client can tell a real "not reflow"
	// from a server that predates the field; the client's absent→false
	// resolution makes the two indistinguishable by design.
	Reflow bool `json:"reflow"`
	// DialogHold is this server's trust gate holding a launch dialog on an
	// unchanged pane past the settle time (#7635); omitted when there is none.
	// A daemon that predates the field ignores it.
	DialogHold *session.DialogHold `json:"dialog_hold,omitempty"`
	// Conversation is the conversation identity once the server has one
	// (#5571 W7.2); omitted until then.
	Conversation *session.AgentConversationData `json:"conversation,omitempty"`
}

func (hs *headlessServer) Snapshot(_ struct{}, resp *agentSnapshotResponse) error {
	obs, err := hs.as.Snapshot()
	if err != nil {
		return err
	}
	resp.Updated = obs.Updated
	resp.Baseline = obs.Baseline
	resp.HasPrompt = obs.HasPrompt
	resp.Content = obs.Content
	resp.ModelChange = obs.ModelChange
	resp.Captured = obs.Captured
	resp.Reflow = obs.Reflow
	resp.DialogHold = obs.DialogHold
	if hs.inst != nil {
		if conv := hs.inst.AgentConversation(); conv.HasID() {
			resp.Conversation = &conv
		}
	}
	return nil
}

// agentPreviewRequest selects a tab's content; Full=true returns the entire
// scrollback history, false the visible screen. TabID addresses the tab by its
// stable id and takes precedence over the ordinal Tab, exactly as the daemon's
// own PreviewRequest resolves — a stale id is a 404 (session.ErrTabGone through
// rpcHandler), never a silent fallback to whatever sits at Tab (#5571 W4.3).
type agentPreviewRequest struct {
	TabID string `json:"tab_id,omitempty"`
	Tab   int    `json:"tab"`
	Full  bool   `json:"full"`
	// Grid asks for the per-row grid capture with cursor and size (#5571 W4.2).
	// A server that predates it ignores the field and never sets HasGrid, which
	// is how the client knows to keep the joined Content.
	Grid bool `json:"grid,omitempty"`
}

type agentPreviewResponse struct {
	Content  string         `json:"content"`
	Modes    terminal.Modes `json:"terminal_modes,omitempty"`
	HasModes bool           `json:"has_terminal_modes,omitempty"`
	// LinesAbove is the scrollback above Content; LinesAboveKnown says whether
	// it was measured (0 and "unmeasured" differ, #3169).
	LinesAbove      int  `json:"lines_above,omitempty"`
	LinesAboveKnown bool `json:"lines_above_known,omitempty"`
	// The grid answer: Grid is one line per pane row, 0-based cursor, measured size.
	HasGrid       bool   `json:"has_grid,omitempty"`
	Grid          string `json:"grid,omitempty"`
	HasCursor     bool   `json:"has_cursor,omitempty"`
	CursorRow     int    `json:"cursor_row,omitempty"`
	CursorCol     int    `json:"cursor_col,omitempty"`
	HasVisibility bool   `json:"has_visibility,omitempty"`
	CursorVisible bool   `json:"cursor_visible,omitempty"`
	HasSize       bool   `json:"has_size,omitempty"`
	Rows          uint16 `json:"rows,omitempty"`
	Cols          uint16 `json:"cols,omitempty"`
}

func (hs *headlessServer) Preview(req agentPreviewRequest, resp *agentPreviewResponse) error {
	var snapshot session.PreviewSnapshot
	var err error
	if req.TabID != "" {
		snapshot, err = hs.as.PreviewByID(req.TabID, req.Full)
	} else {
		snapshot, err = hs.as.Preview(req.Tab, req.Full)
	}
	if err != nil {
		return err
	}
	resp.Content = snapshot.Content
	resp.Modes = snapshot.Modes
	resp.HasModes = snapshot.HasModes
	resp.LinesAbove, resp.LinesAboveKnown = snapshot.LinesAbove, snapshot.LinesAboveKnown
	if !req.Grid || req.Full {
		return nil
	}
	gs, ok := hs.as.(session.PaneGridServer)
	if !ok {
		return nil
	}
	var pane session.PaneSnapshot
	var gerr error
	if req.TabID != "" {
		pane, gerr = gs.PreviewGridByID(req.TabID)
	} else {
		pane, gerr = gs.PreviewGrid(req.Tab)
	}
	if gerr != nil {
		// The joined Content above is still a valid answer; the client falls
		// back to it when HasGrid is absent.
		return nil
	}
	resp.HasGrid, resp.Grid, resp.HasCursor, resp.CursorRow, resp.CursorCol, resp.HasVisibility, resp.CursorVisible, resp.HasSize, resp.Rows, resp.Cols =
		true, string(pane.Screen), pane.HasCursor, pane.CursorRow, pane.CursorCol, pane.HasVisibility, pane.CursorVisible, pane.HasSize, pane.Rows, pane.Cols
	if pane.HasModes {
		resp.Modes, resp.HasModes = pane.Modes, true
	}
	return nil
}

type agentAliveResponse struct {
	Alive bool `json:"alive"`
}

func (hs *headlessServer) Alive(_ struct{}, resp *agentAliveResponse) error {
	alive, err := hs.as.Alive()
	if err != nil {
		// Propagate rather than answering a confident `alive:false`. This is the
		// SERVER end of the probe the daemon uses to decide whether to re-provision
		// a sandbox, and the caller must be able to tell "the agent is gone" from
		// "nobody could tell" — reporting the latter as the former is what
		// re-provisions over live work (#1794). In practice the in-sandbox server
		// probes its own tmux in-process and never errors.
		return err
	}
	resp.Alive = alive
	return nil
}

// agentCPUResponse is POST /v1/agent/cpu's payload (#5571 W11) — this
// workspace's process tree cumulative CPU clock as of AtUnix. Two samples over
// the evaluator's window give the "is the tree working" rate; a one-shot
// percentage would smear tab churn. Processes rides along so the daemon can
// log what it measured.
type agentCPUResponse struct {
	CPUSeconds float64          `json:"cpu_seconds"`
	AtUnix     int64            `json:"at_unix"`
	Processes  int              `json:"processes"`
	Members    []agentCPUMember `json:"members,omitempty"`
}

// agentCPUMember is one workspace pane process's contribution to the tree
// sum — reported so the evaluator's debug log can name what kept a rate up
// instead of arguing about it.
type agentCPUMember struct {
	PID        int     `json:"pid"`
	Comm       string  `json:"comm"`
	CPUSeconds float64 `json:"cpu_seconds"`
}

// TreeCPU is the evidence route the daemon's idle-pause evaluator samples over
// pause_after. The workspace's process tree is the pane set plus the subtrees
// this server supervises outside the panes: tmux daemonizes (its server
// reparents to init), so the panes — every shell tab, process tab and agent —
// hang under the workspace's tmux server, rooted by the instance's pinned
// (pid, startID) server evidence and verified against the live snapshot so a
// recycled pid cannot pull a foreign tree in; while code-server's subtree
// (its language servers, debug sessions and integrated-terminal builds —
// work that outlives a closed browser tab) hangs under this server.
// proctree.WorkspaceTreeCPU owns the membership — the agent-server process
// itself, the tmux server, and af's own probe execs are excluded by
// construction, since none of them carry workspace work.
//
// Any unreadable process fails the whole probe: an unmeasurable subtree is not
// a quiet one. The caller treats a failure exactly like a missing route —
// "CPU unknown" — and an unknown reading is never eligible to pause, so the
// honest answer is the error, not a partial sum.
func (hs *headlessServer) TreeCPU(_ struct{}, resp *agentCPUResponse) error {
	snap, err := proctree.Snapshot()
	if err != nil {
		return fmt.Errorf("cpu probe: %w", err)
	}
	if hs.inst == nil {
		return fmt.Errorf("cpu probe: no workspace instance is bound")
	}
	serverPID, serverStartID, ok := hs.inst.RuntimeServerIdentity()
	if !ok {
		return fmt.Errorf("cpu probe: no tmux server identity was recorded for the workspace")
	}
	hs.cpuLedgerMu.Lock()
	if hs.cpuLedger == nil || hs.cpuLedgerPID != serverPID || hs.cpuLedgerStart != serverStartID {
		hs.cpuLedger = &proctree.TreeLedger{}
		hs.cpuLedgerPID = serverPID
		hs.cpuLedgerStart = serverStartID
	}
	total, members, err := proctree.WorkspaceTreeCPU(snap, serverPID, serverStartID, os.Getpid(), hs.cpuLedger,
		func(pid int) (proctree.ProcClock, error) {
			return proctree.CPUClock(proctree.Process{PID: pid})
		})
	hs.cpuLedgerMu.Unlock()
	if err != nil {
		return fmt.Errorf("cpu probe: %w", err)
	}
	resp.CPUSeconds = total.Seconds()
	resp.AtUnix = time.Now().Unix()
	resp.Processes = len(members)
	// The member breakdown is what the evaluator's debug log needs to NAME
	// the process keeping a rate up — sorted by cost so the top of the list
	// is the answer, and capped so an unbounded tree stays a bounded reply.
	sort.Slice(members, func(i, j int) bool { return members[i].CPU > members[j].CPU })
	for i, m := range members {
		if i >= 24 {
			break
		}
		resp.Members = append(resp.Members, agentCPUMember{PID: m.Process.PID, Comm: m.Process.Comm, CPUSeconds: m.CPU.Seconds()})
	}
	return nil
}

type agentSendPromptRequest struct {
	Prompt string `json:"prompt"`
}

type agentSendPromptResponse struct {
	OK     bool                         `json:"ok"`
	Status session.PromptDeliveryStatus `json:"status"`
}

func (hs *headlessServer) SendPrompt(req agentSendPromptRequest, resp *agentSendPromptResponse) error {
	status, err := session.SendPromptWithStatus(hs.as, req.Prompt)
	if err != nil {
		return err
	}
	resp.OK = true
	resp.Status = status
	return nil
}

// agentBoundDraftStillStagedResponse carries only the closed enum: the
// daemon phrases each verdict itself, so the wire can never carry text the
// attention flag or logs might repeat (#7546 — no prompt-derived content
// crosses this route; none crosses any route beyond the send that already
// delivered it).
type agentBoundDraftStillStagedResponse struct {
	Read session.StagedDraftRead `json:"read"`
}

// BoundDraftStillStaged asks the in-sandbox session where the last send's
// bound composer evidence sits — the same session.StagedDraftChecker read the
// daemon's watch runs locally, answered on the side that owns the pane.
func (hs *headlessServer) BoundDraftStillStaged(_ struct{}, resp *agentBoundDraftStillStagedResponse) error {
	read, _ := session.BoundDraftStillStaged(hs.as)
	resp.Read = read
	return nil
}

func (hs *headlessServer) RemovedAutoYes(_ struct{}, _ *agentOKResponse) error {
	return config.RemovedAutoYesError()
}

// agentArchiveResponse carries the pushed branch back to the driving daemon so
// it can record which branch to clone on a later restore (#1592 Phase 4 PR6).
type agentArchiveResponse struct {
	Branch string `json:"branch"`
}

// Archive commits + pushes the workspace's branch to origin, making it durable
// on GitHub before the daemon reaps this sandbox (#1592 Phase 4 PR6).
func (hs *headlessServer) Archive(_ struct{}, resp *agentArchiveResponse) error {
	// Single-flighted: a retry that arrives while an archive is still running joins
	// it instead of starting a second one on the same worktree (#2997 finding 2).
	branch, err := hs.archive.do(hs.as.Archive)
	if err != nil {
		return err
	}
	resp.Branch = branch
	return nil
}

func (hs *headlessServer) Kill(_ struct{}, resp *agentOKResponse) error {
	if err := hs.stopEditor(); err != nil {
		log.WarningLog.Printf("agent-server: workspace editor teardown: %v", err)
	}
	if err := hs.as.Kill(false); err != nil {
		return err
	}
	// This RPC retires the generation's durable swap record (#7897): af
	// sessions kill and create-cleanup remove the session's row here, and
	// archive teardown retires it on a row it keeps — safe because archive
	// refuses a session with an in-flight swap (daemon/archive.go). A signal
	// never reaches this handler or any Kill (#8737): shutdownWorkspace takes
	// the preserving stop, so the record survives with the workspace for the
	// reattach's restart to rehydrate in this session dir. A record can also outlive its row —
	// af reset, or a kill a dead server never answered — which is harmless:
	// it sits in a mktemp session dir no later generation reuses, so nothing
	// ever loads it into a new generation's recorder.
	if hs.inst != nil {
		hs.inst.RetireDurableAccountSwapRecord()
	}
	resp.OK = true
	return nil
}
