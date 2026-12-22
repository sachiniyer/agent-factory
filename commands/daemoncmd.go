package commands

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/internal/linger"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/task"

	"github.com/spf13/cobra"
)

// The daemon is the single always-on host for task schedules (cron and watch
// scripts), session monitoring, and the web UI. Launching the TUI starts it:
// the cold start reads session state through the daemon
// (coldStartFromSnapshot -> withDaemonHTTP -> daemon.EnsureDaemon), and
// ensureDaemonForTasks covers the scheduled-work case. `af daemon install`
// registers a user-level autostart unit so schedules and the web UI survive
// logouts and reboots without ever opening af.

var daemonCmd = &cobra.Command{
	Use:   "daemon",
	Short: "Manage the background daemon: serves the web UI and schedules tasks",
	Long: `The agent-factory daemon runs task cron schedules in-process, supervises
watch-task scripts, monitors sessions, and serves the bundled web UI.

The web UI is part of the daemon — there is no separate web command — so it is
served whenever the daemon is running. Running af starts one: the TUI reads
session state through the daemon and spawns it if none is up, so simply opening
af serves the web UI. Any enabled task starts one too. Only
standalone commands that never talk to the daemon (such as 'af config list')
leave it down.

With af running, open:

    http://localhost:8443

It needs no token by default, so the page connects as soon as it loads. Set
network.listen_addr to change the address (or to "" to turn the web server off).
network.require_token = true demands a bearer token ('af token show') from network
peers; on the default loopback listener same-host callers stay exempt, so the
UI keeps opening with no login on this machine. Add network.require_loopback_token =
true to require the token from localhost as well.
Note that 'af agent-server' does not serve the web UI: it is the headless
per-workspace backend a daemon drives on a remote machine.

Clients reach the daemon over a local Unix socket by default. To drive one from
another machine, either ssh to that host and run 'af' there, or give network.listen_addr
a routable address and point a client at it with the persistent --daemon-url and
--token flags. A routable listener with the token off is REFUSED: with
network.require_token = false anyone who can reach the address drives your agents,
so af declines to bind it unless you opt in with
network.allow_unauthenticated_network = true. Set network.require_token = true
instead unless you trust the network (turn it on BEFORE moving the address — the
write guard refuses the tokenless-network posture). That listener speaks plain
HTTP either way, so put it behind a reverse
proxy or a private network (Tailscale/VPN) if you need TLS.
Full guide: https://sachiniyer.github.io/agent-factory/remote-http-auth/

Install the daemon as a user-level autostart unit (systemd user service on
Linux, launchd agent on macOS) so tasks keep firing and the web UI stays up
after reboots, even when af is never opened:

    af daemon install`,
}

var daemonInstallCmd = &cobra.Command{
	Use:   "install",
	Short: "Register the daemon to start automatically at login",
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()

		// Without lingering a systemd user unit stops at logout and is not
		// started at boot, so enable it or refuse before touching anything (W9.8).
		if err := linger.Ensure(); err != nil {
			return err
		}
		unitPath, err := daemon.InstallAutostart()
		if err != nil {
			return err
		}
		fmt.Printf("daemon autostart installed: %s\n", unitPath)
		if linger.Applies() {
			fmt.Println("systemd lingering is on: the daemon survives logout and starts at boot, keeping task schedules running across reboots")
		} else {
			fmt.Println("the daemon now starts at login and keeps task schedules running across reboots")
		}
		return nil
	},
}

var daemonUninstallCmd = &cobra.Command{
	Use:   "uninstall",
	Short: "Remove the daemon autostart unit",
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()

		unitPath, err := daemon.UninstallAutostart()
		if err != nil {
			return err
		}
		if unitPath == "" {
			fmt.Println("no daemon autostart unit is installed")
			return nil
		}
		fmt.Printf("daemon autostart removed: %s\n", unitPath)
		fmt.Println("the daemon still starts on demand whenever you run af with enabled tasks")
		return nil
	},
}

// daemonStatusJSON switches `af daemon status` to the shared {data,error}
// envelope. Local to this command (like `af api`'s --json) — there is no
// bare-vs-envelope legacy to preserve.
var daemonStatusJSON bool

// daemonStatusInfo is the read-only liveness/topology snapshot printed by
// `af daemon status`. It is derived from daemon.Health() (the same no-spawn
// Ping `af doctor` uses), a bounded read-only service-manager probe, and an
// os.Stat of the HTTP socket. It never starts, stops, or reloads anything.
type daemonStatusInfo struct {
	Running           bool                         `json:"running"`
	Version           string                       `json:"version,omitempty"`
	BootID            string                       `json:"boot_id,omitempty"`
	TransactionID     string                       `json:"transaction_id,omitempty"`
	Phase             daemon.DaemonPhase           `json:"phase,omitempty"`
	Listeners         *daemon.DaemonListenerStatus `json:"listeners,omitempty"`
	ControlSocket     string                       `json:"control_socket"`
	ControlSocketFile bool                         `json:"control_socket_file"`
	HTTPSocket        string                       `json:"http_socket"`
	HTTPSocketFile    bool                         `json:"http_socket_file"`
	PID               int                          `json:"pid"`
	PIDVerified       bool                         `json:"pid_verified"`
	// PIDUnverifiable means pid names a live af daemon whose home could not
	// be bound — inconclusive, NOT absent: it may be this home's daemon with
	// an unreadable process frame (#5188).
	PIDUnverifiable   bool                     `json:"pid_unverifiable,omitempty"`
	ServingPID        int                      `json:"serving_pid,omitempty"`
	AutostartUnit     bool                     `json:"autostart_unit"`
	AutostartEnabled  string                   `json:"autostart_enabled,omitempty"`
	AutostartActive   string                   `json:"autostart_active,omitempty"`
	UnitPID           int                      `json:"unit_pid,omitempty"`
	Supervised        string                   `json:"serving_daemon_supervised,omitempty"`
	SupervisionDetail string                   `json:"supervision_detail,omitempty"`
	BootConfig        *daemon.DaemonBootConfig `json:"boot_config,omitempty"`
	ConfigMatches     string                   `json:"config_matches_running_daemon,omitempty"`
	ConfigDetail      string                   `json:"config_detail,omitempty"`
	BinaryStale       bool                     `json:"binary_stale"`
	// ExposureWarning is non-empty when the config on disk describes the #2090
	// exposure shape — a non-loopback listen_addr with the token off. Since
	// #5137 the text it carries is the REFUSAL reason (ListenerBindRefusal)
	// unless network.allow_unauthenticated_network opted in, in which case it is
	// the serving-exposure notice (ListenerExposureNotice).
	//
	// It replaces cannot_start_reason, which named a dead end that no longer
	// exists: the daemon starts under either posture now — what is refused is
	// the TCP listener, not the process — so a field meaning "it cannot start"
	// could only ever have been wrong. omitempty keeps the JSON byte-identical
	// for every consumer whose posture is safe, which is every consumer on the
	// default config.
	ExposureWarning string `json:"exposure_warning,omitempty"`
}

// collectDaemonStatus builds a daemonStatusInfo from the read-only health
// probe. httpSocketPath is resolved separately (its own path helper) and
// stat'd; a missing config dir leaves the field empty rather than erroring, so
// status still reports the control-plane facts.
func collectDaemonStatus() daemonStatusInfo {
	h := daemonHealthFn()
	unitServesHome := false
	var unitScopeErr error
	if configDir, err := configDirFn(); err != nil {
		unitScopeErr = fmt.Errorf("cannot resolve the config dir to scope the autostart unit: %w", err)
	} else {
		unitServesHome, _, unitScopeErr = autostartUnitServesHomeFn(configDir)
	}
	var supervision daemon.SupervisionInfo
	if unitScopeErr == nil && unitServesHome {
		supervision = daemonStatusSupervisionFn()
	}
	info := daemonStatusInfo{
		Running:           h.PingErr == nil,
		Version:           h.DaemonVersion,
		BootID:            h.BootID,
		TransactionID:     h.TransactionID,
		Phase:             h.Phase,
		ControlSocket:     h.SocketPath,
		ControlSocketFile: h.SocketExists,
		PID:               h.PIDFilePID,
		PIDVerified:       h.PIDVerified,
		PIDUnverifiable:   h.PIDUnverifiable,
		ServingPID:        h.ServingPID,
		AutostartUnit:     unitServesHome || (unitScopeErr != nil && h.AutostartUnit),
		BootConfig:        h.BootConfig,
		BinaryStale:       h.BinaryDeleted,
	}
	if unitServesHome {
		info.AutostartEnabled = supervision.Enabled.String()
		info.AutostartActive = supervision.Active.String()
		info.UnitPID = supervision.MainPID
	}
	if h.PingErr == nil && h.Phase != "" {
		listeners := h.Listeners
		info.Listeners = &listeners
	}
	if httpPath, err := daemon.DaemonHTTPSocketPath(); err == nil {
		info.HTTPSocket = httpPath
		if _, err := os.Stat(httpPath); err == nil {
			info.HTTPSocketFile = true
		}
	}
	// Read-only (LoadConfigReadOnly materializes and converts nothing, so `af
	// daemon status` never writes config as a side effect). Reported whether or
	// not a daemon is running: an exposed listener is most worth saying when it is
	// actually being served. The comparison below pairs this disk read with the
	// immutable posture returned by the running daemon's Ping (#2168 Phase 4).
	var current *config.Config
	if load, err := config.LoadConfigReadOnly(); err == nil {
		current = load.Config
		info.ExposureWarning = listenerStatusWarning(current)
	}
	if info.Running {
		supervised := daemon.AnswerNo()
		if unitScopeErr != nil {
			supervised = daemon.Undetermined(fmt.Errorf("cannot tell whether the installed autostart unit serves this home: %w", unitScopeErr))
		} else if unitServesHome {
			supervised = daemon.ServingDaemonSupervised(h, supervision)
		}
		info.Supervised = supervised.String()
		if cause := supervised.Cause(); cause != nil {
			info.SupervisionDetail = cause.Error()
		}
		matches := daemon.RunningConfigMatches(h, current)
		info.ConfigMatches = matches.String()
		if cause := matches.Cause(); cause != nil {
			info.ConfigDetail = cause.Error()
		} else if info.ConfigMatches == daemon.AnswerNo().String() {
			info.ConfigDetail = daemon.RunningConfigDifference(h.BootConfig, current)
		}
	}
	return info
}

// listenerStatusWarning composes the exposure/refusal line for `af daemon
// status` from the config on disk: the #5137 refusal reason when the posture
// would be refused, else the #2090 exposure notice when the operator opted in.
// What a RUNNING daemon serves under its last-applied config — including a
// socket still bound under a now-refused file — is reported by the live
// listener rows; reconciling the two against each other is follow-up (#5185).
func listenerStatusWarning(current *config.Config) string {
	if refusal := config.ListenerBindRefusal(current); refusal != "" {
		return refusal
	}
	return config.ListenerExposureNotice(current)
}

// printDaemonStatusHuman renders the snapshot as a short human report mirroring
// the wording `af doctor` uses for the daemon check.
func printDaemonStatusHuman(cmd *cobra.Command, info daemonStatusInfo) {
	w := cmd.OutOrStdout()
	if info.Running {
		fmt.Fprintln(w, "daemon: running")
	} else {
		// The on-demand promise is unconditional: since #2168 Phase 0 there is no
		// config the daemon refuses to START under — #5137 kept that, scoping its
		// refusal to the TCP listener alone, so this line is never a lie.
		fmt.Fprintln(w, "daemon: not running (starts on demand when you run af with an enabled task)")
	}
	if info.Phase != "" {
		fmt.Fprintf(w, "  phase:          %s\n", info.Phase)
	}
	if info.Version != "" {
		fmt.Fprintf(w, "  version:        %s\n", info.Version)
	}
	if info.BootID != "" {
		fmt.Fprintf(w, "  boot id:        %s\n", info.BootID)
	}
	if info.TransactionID != "" {
		fmt.Fprintf(w, "  transaction:    %s\n", info.TransactionID)
	}
	if info.Listeners != nil {
		httpState := "not bound"
		if info.Listeners.HTTPUnixBound {
			httpState = "bound"
		}
		fmt.Fprintf(w, "  http listener:  %s\n", httpState)
		switch {
		case !info.Listeners.TCPConfigured:
			fmt.Fprintln(w, "  tcp listener:   disabled")
		case info.Listeners.TCPBound:
			fmt.Fprintf(w, "  tcp listener:   %s (bound)\n", info.Listeners.TCPBoundAddr)
		case info.Listeners.TCPRefusalReason != "":
			// Configured, unbound, and refused is a DECISION (#5137), not a bind
			// failure — "(not bound)" would send the operator debugging a port
			// that was never attempted, so the reason is printed with the three
			// fixes it carries.
			fmt.Fprintf(w, "  tcp listener:   %s (refused)\n", info.Listeners.TCPListenAddr)
			fmt.Fprintf(w, "    refused:      %s\n", info.Listeners.TCPRefusalReason)
		default:
			fmt.Fprintf(w, "  tcp listener:   %s (%s)\n", info.Listeners.TCPListenAddr, notBoundNote(info.Listeners.TCPBindError, info.Listeners.BindRetrying))
			if info.Listeners.WebListenerUnbound() {
				// The README sends a first-run user to this address; say it is not
				// served and what to do (#6386).
				fmt.Fprintf(w, "    web UI:       not served at http://%s — %s\n", info.Listeners.TCPListenAddr, daemon.WebListenerRemedy)
			}
		}
		// The web-tab preview listener (#1856). Only printed when configured, so an
		// operator who never set network.preview_listen_addr sees no extra line.
		switch {
		case !info.Listeners.PreviewConfigured:
			// network.preview_listen_addr unset: omit the line entirely (the common case).
		case info.Listeners.PreviewBound:
			fmt.Fprintf(w, "  preview listen: %s (bound)\n", info.Listeners.PreviewBoundAddr)
		default:
			fmt.Fprintf(w, "  preview listen: %s (%s)\n", info.Listeners.PreviewListenAddr, notBoundNote(info.Listeners.PreviewBindError, info.Listeners.BindRetrying))
		}
	}
	fmt.Fprintf(w, "  control socket: %s (%s)\n", info.ControlSocket, presence(info.ControlSocketFile))
	if info.HTTPSocket != "" {
		fmt.Fprintf(w, "  http socket:    %s (%s)\n", info.HTTPSocket, presence(info.HTTPSocketFile))
	}
	if info.PID > 0 {
		pidNote := "unverified"
		switch {
		case info.PIDVerified:
			pidNote = "verified"
		case info.PIDUnverifiable:
			pidNote = "live af daemon, home unproven"
		}
		fmt.Fprintf(w, "  pid:            %d (%s)\n", info.PID, pidNote)
	} else {
		fmt.Fprintln(w, "  pid:            (no daemon.pid on disk)")
	}
	if info.ServingPID > 0 {
		fmt.Fprintf(w, "  responder pid:  %d\n", info.ServingPID)
	}
	if info.AutostartUnit {
		enabled, active := info.AutostartEnabled, info.AutostartActive
		if enabled == "" {
			enabled = "unknown"
		}
		if active == "" {
			active = "unknown"
		}
		fmt.Fprintf(w, "  autostart:      installed · enabled=%s · active=%s\n", enabled, active)
	} else {
		fmt.Fprintln(w, "  autostart:      no unit for this home (`af daemon install` to keep schedules running across reboots)")
	}
	if info.Running {
		switch info.Supervised {
		case "yes":
			fmt.Fprintf(w, "  supervision:    installed unit owns responding daemon pid %d\n", info.ServingPID)
		case "no":
			switch {
			case !info.AutostartUnit:
				fmt.Fprintln(w, "  warning:        responding daemon is not supervised because no autostart unit serves this home")
			case info.AutostartActive == "no" || info.AutostartActive == "not-found":
				fmt.Fprintln(w, "  warning:        daemon is responding, but the installed unit is not running it — the responder is not supervised; run `af daemon adopt` to hand it back")
			case info.UnitPID > 0:
				fmt.Fprintf(w, "  warning:        responding daemon pid %d is not supervised by the installed unit, which owns pid %d; run `af daemon adopt` to hand it back\n",
					info.ServingPID, info.UnitPID)
			default:
				fmt.Fprintln(w, "  warning:        responding daemon is not supervised by the installed unit; run `af daemon adopt` to hand it back")
			}
		default:
			detail := info.SupervisionDetail
			if detail == "" {
				detail = "the service manager or responding daemon did not report enough identity information"
			}
			fmt.Fprintf(w, "  supervision:    unknown (%s)\n", detail)
		}

		switch info.ConfigMatches {
		case "yes":
			fmt.Fprintln(w, "  daemon config:  file matches the running daemon")
		case "no":
			fmt.Fprintf(w, "  warning:        config on disk differs from the running daemon (%s) — restart the daemon to apply it\n",
				info.ConfigDetail)
		default:
			detail := info.ConfigDetail
			if detail == "" {
				detail = "the responding daemon did not report its boot config"
			}
			fmt.Fprintf(w, "  daemon config:  unknown (%s)\n", detail)
		}
	}
	if info.BinaryStale {
		fmt.Fprintf(w, "  warning:        pid %d is running a binary since replaced on disk — restart the daemon to pick up the new version\n", info.PID)
	}
	if info.ExposureWarning != "" {
		fmt.Fprintf(w, "  warning:        %s\n", info.ExposureWarning)
	}
}

// presence is the file-present/absent label shared by the two socket lines.
func presence(exists bool) string {
	if exists {
		return "present"
	}
	return "absent"
}

var daemonStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Report daemon liveness, config freshness, and supervision",
	Long: `With --daemon-url (or AF_DAEMON_URL, or a saved target) this reads the TARGET's
health route and reports whether it responds, its version, phase and boot
identity — never this machine's sockets or autostart unit.

Print a read-only snapshot of the background daemon: whether it is responding
on the control socket, the control and HTTP socket paths (and whether their
files are present), the recorded and responding pids, whether the installed
autostart unit owns that responding process, whether the config on disk matches
what the daemon booted with, and whether the running binary was replaced.

It never contacts a paused daemon in a way that spawns one and never starts the
daemon. Service-manager inspection is bounded and read-only. Use --json for a
machine-readable form wrapped in the shared {data,error} envelope.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()

		// A remote target's status is the target's, read from its health route;
		// this machine's sockets, pid and autostart unit say nothing about it.
		if apiclient.IsRemoteTarget() {
			return runRemoteDaemonStatus(cmd)
		}
		info := collectDaemonStatus()
		if daemonStatusJSON {
			return apiproto.WriteEnvelope(cmd.OutOrStdout(), apiproto.Success(info))
		}
		printDaemonStatusHuman(cmd, info)
		return nil
	},
}

// daemonRestartQuiet suppresses the "no daemon" no-op line. The install
// scripts use this so fresh installs stay quiet while real restarts still
// print a confirmation.
var daemonRestartQuiet bool

var daemonRestartCmd = &cobra.Command{
	Use:   "restart",
	Short: "Restart the running daemon without stopping live sessions",
	Long: `Restart the background daemon if one is running. Live sessions keep running
in tmux; the new daemon re-adopts persisted session state on startup. If no
daemon is running, this command exits successfully without starting one.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()
		return runDaemonRestart(cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

func runDaemonRestart(w, errOut io.Writer) error {
	// Preserve this command's documented no-op before touching the installed
	// unit. A stale or foreign unit is irrelevant when there is no daemon to
	// stop, and failing to parse/reload it must not turn an idempotent restart
	// into an error (#2185). Undetermined deliberately falls through to the
	// fail-closed refresh path; only a completed negative authorizes the no-op —
	// and the unproven-PID answer below is neither: it declines the unit
	// mutation without claiming absence (#5188).
	absent := false
	unproven := false
	var presenceCause error
	daemonRestartPresenceFn().Match(
		func() {},
		func() { absent = true },
		func() { absent = true },
		func(cause error) {
			unproven = errors.Is(cause, errRestartPresenceUnproven)
			presenceCause = cause
		},
	)
	if absent {
		if !daemonRestartQuiet {
			fmt.Fprintln(w, "no running daemon to restart")
		}
		return nil
	}
	if unproven {
		// daemon.pid names a live af daemon whose home cannot be verified.
		// Restart is powerless here either way: this home's socket is dead
		// (RequestRestartShutdown would no-op) and the pid may belong to another
		// home's daemon, so mutating the unit on its behalf is not
		// authorized. This is an inconclusive refusal, not the documented
		// no-daemon no-op — it must exit nonzero: install.sh and
		// dev-install.sh run `af daemon restart --quiet` and emit their
		// only restart warning on a nonzero status, so a nil return would
		// silently leave an old (possibly foreign) daemon running.
		return fmt.Errorf("a live af daemon exists but its home could not be verified; refusing to restart an unproven daemon — check `af daemon status`: %w", presenceCause)
	}

	execPath, err := osExecutableFn()
	if err != nil {
		return fmt.Errorf("failed to find current executable: %w", err)
	}
	resolvedPath, err := filepath.EvalSymlinks(execPath)
	if err != nil {
		return fmt.Errorf("failed to resolve executable path: %w", err)
	}
	// Existing Linux installs carry their rendered unit on disk. Make a unit
	// serving THIS home restart-safe before the Shutdown RPC: refreshing it
	// afterwards is too late, because systemd may already have cgroup-killed
	// tmux (#2176). A foreign unit cannot own this daemon and is left untouched.
	if err := refreshAutostartUnitForCurrentHome(); err != nil {
		return fmt.Errorf("refusing to restart through an unsafe daemon autostart unit: %w", err)
	}

	result, err := restartDaemonFromPathDetailed(resolvedPath)
	if err != nil {
		return err
	}

	switch {
	case result.Shutdown == daemon.ShutdownNoDaemon:
		if !daemonRestartQuiet {
			fmt.Fprintln(w, "no running daemon to restart")
		}
	case result.Respawn.NotReadyErr != nil:
		// The unit took the restart, but no new daemon has answered (#8664).
		fmt.Fprint(errOut, respawnNotReadyNote(result.Respawn.NotReadyErr))
	case result.Shutdown == daemon.ShutdownViaSIGTERM:
		fmt.Fprintln(w, "daemon restarted (stopped old daemon via SIGTERM fallback)")
	default:
		fmt.Fprintln(w, "daemon restarted")
	}
	// The success line above is true only as far as "a daemon is running": a
	// respawn that fell back to an ad-hoc daemon — because the autostart unit's
	// restart failed (UnitErr) or because its ownership of this home could not
	// be determined so it was left alone (UnitGateErr) — lost systemd/launchd
	// supervision. It dies with the session and will not return at next login.
	// Printing plain success over that demotion is the exact anti-pattern
	// respawnDaemonAfterUpgrade's contract names as "half of #1947"; `af
	// upgrade` reports the same demotions via reportUpgradeRestart. af daemon
	// restart wrote no new binary, so the wording names only the supervision
	// loss and the repair.
	if result.Respawn.UnitErr != nil {
		fmt.Fprintf(errOut, "The daemon autostart unit could not be restarted: %v\n", result.Respawn.UnitErr)
		fmt.Fprintln(errOut, "The daemon was restarted as an ad-hoc process instead: it is unsupervised and will not return at next login. Re-register it with `af daemon install`.")
	}
	if result.Respawn.UnitGateErr != nil {
		fmt.Fprintf(errOut, "The daemon autostart unit was left alone: %v\n", result.Respawn.UnitGateErr)
		fmt.Fprintln(errOut, "Restarting a unit we cannot prove serves this AF home could stop an unrelated daemon, so the daemon was restarted as an unsupervised ad-hoc process: it will not return at next login.")
		// NOT `af daemon restart`: that re-enters this same respawn, hits this
		// same gate, and falls back to an ad-hoc daemon again — it would look
		// like it worked while leaving supervision just as broken. Only a
		// reinstall re-registers the unit for THIS home (InstallAutostart
		// bakes the current AGENT_FACTORY_HOME and starts it), so it is the
		// only repair that ends with the daemon supervised.
		fmt.Fprintln(errOut, "Re-register this home's unit with `af daemon install` to restore supervision.")
	}
	return nil
}

func init() {
	daemonStatusCmd.Flags().BoolVar(&daemonStatusJSON, "json", false,
		"Emit the status as JSON wrapped in the {data,error} envelope")
	daemonRestartCmd.Flags().BoolVar(&daemonRestartQuiet, "quiet", false,
		"Suppress output when no daemon is running")
	daemonCmd.AddCommand(daemonInstallCmd)
	daemonCmd.AddCommand(daemonRestartCmd)
	daemonCmd.AddCommand(daemonUninstallCmd)
	daemonCmd.AddCommand(daemonStatusCmd)
}

// respawnDaemonFn is indirected so upgrade/auto-update tests can observe the
// respawn without launching a real daemon.
var respawnDaemonFn = respawnDaemonAfterUpgrade

// Indirection points so respawnDaemonAfterUpgrade tests can observe which
// branch ran without touching the real systemctl/launchctl or spawning a
// daemon process. autostartUnitServesHomeFn (reset.go) is shared.
var (
	autostartInstalledFn        = daemon.AutostartInstalled
	restartAutostartUnitFn      = daemon.RestartAutostartUnit
	ensureDaemonFromPathFn      = daemon.EnsureDaemonFromPath
	waitForShutdownCompletionFn = daemon.WaitForShutdownCompletion
	autostartUnitExecPathFn     = daemon.AutostartUnitExecPath
	refreshAutostartUnitFn      = daemon.RefreshAutostartUnit
	configDirFn                 = config.GetConfigDir
	daemonRestartPresenceFn     = probeDaemonRestartPresence
	daemonStatusSupervisionFn   = daemon.AutostartSupervision
)

// errRestartPresenceUnproven is the sentinel Undetermined cause
// probeDaemonRestartPresence returns when the ONLY evidence is a pid file
// naming a live af daemon whose home cannot be verified (#5188): the daemon
// it names may serve another home, so it authorizes neither the "no daemon"
// no-op nor the pre-shutdown unit refresh — runDaemonRestart matches on it
// to report the inconclusive state and stop.
var errRestartPresenceUnproven = errors.New("daemon.pid names a live af daemon whose home could not be verified")

// probeDaemonRestartPresence gives the explicit restart command a three-value
// read-only answer before it mutates an installed unit. A responding daemon or
// a verified daemon PID is positive evidence. Only RequestRestartShutdown's own
// kernel-level absent answers are negative; every other failure to look remains
// Undetermined, so it cannot silently authorize the no-op.
func probeDaemonRestartPresence() daemon.ProbeAnswer {
	h := daemonHealthFn()
	if h.PIDVerified {
		return daemon.AnswerYes()
	}
	if h.PIDUnverifiable && h.PingErr != nil {
		// A live af daemon exists but its home is unproven — possibly
		// another home's daemon under this home's pid file. The sentinel is
		// earned ONLY when the ping proved the socket absent — ENOENT or
		// ECONNREFUSED, the same kernel answers RequestRestartShutdown treats as
		// daemon-absent, so the gate goes through ClassifyShutdownTarget
		// rather than ClassifyPingFailure (which reads every non-timeout
		// failure as No). A timeout, EACCES, or reset is indeterminate (a
		// live-but-backlogged daemon fails Ping the same way — #2014/#2039),
		// and on macOS the unreadable-environ unverifiable shape is the
		// norm, so short-circuiting on an indeterminate ping would make an
		// explicit `af daemon restart` silently skip a reachable daemon.
		// Not "absent" (it may be this home's socket-lost daemon) and not
		// "present" (unproven): carried as Undetermined with a sentinel
		// cause so the caller can decline the unit mutation without
		// declaring no daemon.
		definiteAbsent := false
		daemon.ClassifyShutdownTarget(h.PingErr).Match(
			func() {},
			func() { definiteAbsent = true },
			func() { definiteAbsent = true },
			func(error) {},
		)
		if definiteAbsent {
			return daemon.Undetermined(fmt.Errorf("%w (pid %d)", errRestartPresenceUnproven, h.PIDFilePID))
		}
	}
	return daemon.ClassifyShutdownTarget(h.PingErr)
}

// autostartRefreshScopeError means we could not prove that the installed unit
// belongs to this home. It is distinct from a refresh failure: reinstalling is
// the only honest repair, while suggesting `af daemon restart` would re-enter
// the same unprovable gate.
type autostartRefreshScopeError struct{ err error }

func (e *autostartRefreshScopeError) Error() string { return e.err.Error() }
func (e *autostartRefreshScopeError) Unwrap() error { return e.err }

// refreshAutostartUnitForCurrentHome applies the restart-safety migration only
// to the installed unit that can actually own the daemon being stopped. Unit
// presence, unit ownership, and refresh now share AutostartUnitServesHome's
// single parser instead of letting an alternate AGENT_FACTORY_HOME rewrite or
// reload an unrelated user's unit (#2185).
func refreshAutostartUnitForCurrentHome() error {
	configDir, err := configDirFn()
	if err != nil {
		return &autostartRefreshScopeError{err: fmt.Errorf(
			"cannot resolve the config dir to scope the autostart unit refresh: %w", err)}
	}
	serves, installed, err := autostartUnitServesHomeFn(configDir)
	if err != nil {
		return &autostartRefreshScopeError{err: fmt.Errorf(
			"cannot tell whether the autostart unit serves %s: %w", configDir, err)}
	}
	if !installed || !serves {
		return nil
	}
	return refreshAutostartUnitFn()
}

// respawnResult reports the ways a respawn can succeed and still leave the
// user worse off than they think, so callers can say so instead of assuming
// the restart landed the way they asked. Both were log-only warnings printed
// underneath an unqualified "Restarted the running daemon from the new binary"
// (#1947). The zero value is the good outcome: the daemon came back, on the
// binary we just wrote, however it was started.
type respawnResult struct {
	// UnitErr is set when a unit restart was attempted and failed, so the
	// daemon was demoted to the ad-hoc fallback: running and on the new
	// binary, but unsupervised — it dies with the session and skips the next
	// login. Nil when no unit was restarted because none serves this home,
	// which is not a degradation.
	UnitErr error
	// UnitGateErr is set when we could not TELL whether the installed unit
	// serves this home, so we conservatively did not restart it and spawned an
	// ad-hoc daemon instead. That is the safe call, but it is a real
	// degradation the user has to hear about: if the unit was in fact theirs,
	// their supervised daemon just became an unsupervised one. Distinct from
	// the quiet, correct "no unit serves this home" case, which is not an
	// error and must stay silent.
	UnitGateErr error
	// StaleUnitExec is the binary the restarted unit launches, set only when
	// that is NOT the binary the upgrade just wrote. The unit bakes its
	// program path at install time, so a second install on the box brings the
	// OLD image straight back up — the restart lands, and changes nothing.
	StaleUnitExec string
	// NotReadyErr is set when the unit restart was accepted but the new daemon
	// did not answer within respawnReadyTimeout (#8664): the restart happened,
	// the daemon is not known to be back. Callers must not report it restarted.
	NotReadyErr error
}

// restartPhase names the step of the shutdown-then-respawn sequence that
// failed. The two failures are OPPOSITE states and must never share a message:
//
//   - restartPhaseShutdown: the old daemon would not stop, so it is STILL
//     RUNNING THE OLD BINARY. That is #1947's own symptom — the upgrade did not
//     reach the daemon.
//   - restartPhaseShutdownUnknown: the check could not answer, so NOTHING is
//     known about whether a daemon is running. Distinct from both above, because
//     each of their remedies is wrong here.
//   - restartPhaseRespawn: the old daemon stopped but no new one came up, so
//     NOTHING IS RUNNING. Task schedules, watch scripts, and session monitoring
//     are all stopped until something starts a daemon.
//
// "Still on the old code" and "no daemon at all" need opposite remedies, and
// telling them apart by reading the wrapped error's text is exactly the
// guessing this PR exists to delete. The phase is carried, not inferred.
type restartPhase int

const (
	// restartPhaseNone: nothing failed. The zero value, valid only alongside a
	// nil error.
	restartPhaseNone restartPhase = iota
	restartPhaseShutdown
	restartPhaseRespawn
	// restartPhaseShutdownUnknown: the shutdown CHECK itself failed, so whether a
	// daemon is running was never established. A THIRD state, and folding it into
	// restartPhaseShutdown is what #3097 reports: that phase asserts "it is still
	// running the old binary", which sends the operator hunting for a process that
	// may not exist — or, read the other way, lets them wait for one that is
	// already gone. Both remedies are wrong when the answer is "we could not tell".
	restartPhaseShutdownUnknown
	// restartPhaseShutdownIncomplete: the old daemon acknowledged Shutdown but
	// had not finished tearing down when the wait's bound expired, so it is STILL
	// ALIVE (draining, or wedged) and the respawn was withheld rather than raced
	// against it (#5007). Distinct from restartPhaseShutdown (it did agree to
	// stop, and normally exits on its own) and from restartPhaseRespawn (no
	// respawn was attempted, and a daemon is still running).
	restartPhaseShutdownIncomplete
)

// restartOutcome is the whole story of a shutdown-then-respawn: how the old
// daemon was stopped, and how (or whether) a new one came back.
type restartOutcome struct {
	Shutdown daemon.ShutdownResult
	// Respawned is false when no daemon was running, so nothing was respawned.
	Respawned bool
	Respawn   respawnResult
	// FailedPhase is restartPhaseNone unless the accompanying error is
	// non-nil, and names which half of the sequence broke.
	FailedPhase restartPhase
	// OldPID is the stopped daemon's PID as RequestRestartShutdown reported it, 0 when
	// unknown. Carried so the report can name the process a user may need to
	// inspect when its shutdown did not finish.
	OldPID int
}

// restartDaemonFromPath keeps the (result, error) shape the auto-update path is
// written against. Callers that must report on the restart's fidelity — `af
// upgrade` and `af daemon restart` — use restartDaemonFromPathDetailed, which
// returns the full restartOutcome including the respawn demotion fields; this
// wrapper discards them and must not be adopted by any caller that surfaces the
// restart's result to a user.
func restartDaemonFromPath(execPath string) (daemon.ShutdownResult, error) {
	outcome, err := restartDaemonFromPathDetailed(execPath)
	return outcome.Shutdown, err
}

func restartDaemonFromPathDetailed(execPath string) (restartOutcome, error) {
	result, target, shutdownErr := requestDaemonShutdownFn()
	outcome := restartOutcome{Shutdown: result, OldPID: target.PID}
	if shutdownErr != nil {
		// ShutdownNoDaemon alongside an ERROR is not "no daemon" and not "a daemon
		// refused to stop" — it is RequestRestartShutdown saying it could not determine
		// which (a socket it could not stat, for instance). Reporting it as a failed
		// stop asserts a running daemon that was never observed (#3097).
		if result == daemon.ShutdownNoDaemon {
			outcome.FailedPhase = restartPhaseShutdownUnknown
			return outcome, fmt.Errorf("could not determine whether a daemon is running: %w", shutdownErr)
		}
		outcome.FailedPhase = restartPhaseShutdown
		return outcome, fmt.Errorf("failed to stop running daemon: %w", shutdownErr)
	}
	if result == daemon.ShutdownNoDaemon {
		return outcome, nil
	}
	respawn, err := respawnDaemonFn(execPath, target)
	outcome.Respawn = respawn
	if err != nil {
		outcome.FailedPhase = restartPhaseRespawn
		if errors.Is(err, daemon.ErrShutdownIncomplete) {
			outcome.FailedPhase = restartPhaseShutdownIncomplete
		}
		return outcome, fmt.Errorf("failed to restart daemon: %w", err)
	}
	outcome.Respawned = true
	return outcome, nil
}

// unitRestartTarget decides whether the post-upgrade respawn may restart the
// installed autostart unit, and reports the binary that unit would launch.
//
// "A unit file exists" and "that unit is the daemon I just stopped" are
// different questions (#1916/#1919, and #1950 for this path). The unit bakes
// its AGENT_FACTORY_HOME at install time, so `AGENT_FACTORY_HOME=/tmp/sandbox
// af upgrade` gating on existence alone restarts the developer's REAL daemon
// and returns — leaving the sandbox it was actually upgrading with no daemon
// at all. Anything short of proof that the unit serves this home means we do
// not touch it and spawn an ad-hoc daemon for the home in front of us.
// gateErr is returned (not just logged) when the decision could not be made:
// skipping the unit is the safe call, but it silently costs a supervised
// daemon its supervision, and this whole path exists because degradations that
// only reach the log are degradations nobody fixes.
func unitRestartTarget() (useUnit bool, unitExec string, gateErr error) {
	configDir, err := configDirFn()
	if err != nil {
		return false, "", fmt.Errorf("cannot resolve the config dir to check whether the autostart unit serves this home: %w", err)
	}
	serves, installed, err := autostartUnitServesHomeFn(configDir)
	if err != nil {
		return false, "", fmt.Errorf("cannot tell whether the autostart unit serves %s: %w", configDir, err)
	}
	if !installed || !serves {
		// The ordinary answer for an ad-hoc install, and for any upgrade run
		// against a home the installed unit does not serve. Not an error.
		return false, "", nil
	}
	// Best-effort, and log-only on purpose: the unit restart below is the
	// authority on whether the daemon came back, and it is about to run either
	// way. An unreadable program path costs only the staleness check — no
	// behavior changes — so it does not warrant a line the user must act on.
	unitExec, _, err = autostartUnitExecPathFn()
	if err != nil {
		log.WarningLog.Printf("post-upgrade respawn: cannot read the autostart unit's program path, so cannot check it launches the upgraded binary: %v", err)
	}
	return true, unitExec, nil
}

// staleUnitExec reports the unit's program path when it is NOT the binary the
// upgrade just wrote, and "" when they agree (or when it cannot be told).
// Both sides are resolved through symlinks first: the unit is routinely
// installed with a symlinked path (~/.local/bin/af) while the upgrade resolves
// to the real file, and those are the same binary.
func staleUnitExec(unitExec, upgradedPath string) string {
	if unitExec == "" {
		return ""
	}
	if canonicalExec(unitExec) == canonicalExec(upgradedPath) {
		return ""
	}
	return unitExec
}

// canonicalExec resolves p through symlinks, falling back to the input when it
// cannot be resolved (the unit may name a binary that no longer exists — which
// is itself worth reporting as a mismatch rather than swallowing).
func canonicalExec(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	return p
}

// respawnDaemonAfterUpgrade restores the daemon that the upgrade/auto-update
// path just stopped. The Shutdown RPC is a clean exit, and the autostart unit
// uses Restart=on-failure (deliberately — Restart=always would make the
// daemon unstoppable via RPC), so the service manager will not bring the
// daemon back on its own. When the unit is installed AND SERVES THIS HOME,
// restart it through systemctl/launchctl so the daemon stays supervised
// instead of being demoted to an ad-hoc child that dies with the session and
// skips the next reboot (#796). Without such a unit, or when the service
// manager call fails, spawn an ad-hoc daemon.
//
// The returned respawnResult says which of those actually happened. Callers
// must report a degraded respawn rather than printing plain success over it:
// silently demoting to an ad-hoc daemon under a "Restarted the running daemon"
// line is half of #1947.
//
// Both branches respawn unconditionally: callers only reach this function
// after stopping a running daemon, and that daemon may have been serving the
// web UI or monitoring sessions with zero enabled tasks. Gating the fallback
// on enabled tasks leaves those users without a daemon until the next af run.
// The task gate belongs only on the cold-start path (ensureDaemonForTasks),
// where nothing was running and "no enabled tasks" means there is nothing to
// start.
func respawnDaemonAfterUpgrade(execPath string, target daemon.ShutdownTarget) (respawnResult, error) {
	// The Shutdown RPC acks before the daemon tears down, so the old daemon can
	// still be alive — and still answering pings — here. Respawning into that
	// window makes EnsureDaemon — or the unit-restarted daemon's own startup
	// ping guard — mistake the dying daemon for a live one and skip the spawn,
	// leaving no daemon at all once it exits (#854, #5007). Wait for the old
	// process to exit first (or, with no PID, for its socket to go quiet); the
	// SIGTERM fallback already waited for process exit, so the wait returns
	// immediately on that path. If the bound expires the old daemon is still
	// alive, so withhold the respawn on BOTH the unit and ad-hoc paths rather
	// than race it, and hand the caller the reason to report.
	if err := waitForShutdownCompletionFn(target); err != nil {
		return respawnResult{}, fmt.Errorf("the old daemon is %s (%w)", shutdownIncompleteHint(target.PID), err)
	}
	var unitErr error
	useUnit, unitExec, gateErr := unitRestartTarget()
	if gateErr != nil {
		log.WarningLog.Printf("post-upgrade respawn: not restarting the autostart unit: %v", gateErr)
	}
	if useUnit {
		err := restartAutostartUnitFn()
		if err == nil {
			log.InfoLog.Printf("restarted the daemon autostart unit from the new binary")
			return respawnResult{
				StaleUnitExec: staleUnitExec(unitExec, execPath),
				NotReadyErr:   awaitRespawnedUnitDaemon(),
			}, nil
		}
		unitErr = err
		log.WarningLog.Printf("failed to restart the daemon autostart unit; falling back to an ad-hoc daemon: %v", err)
	}
	if err := ensureDaemonFromPathFn(execPath); err != nil {
		log.ErrorLog.Printf("failed to respawn daemon after upgrade: %v", err)
		if unitErr != nil {
			return respawnResult{UnitErr: unitErr, UnitGateErr: gateErr},
				fmt.Errorf("unit restart failed: %w; ad-hoc fallback failed: %v", unitErr, err)
		}
		return respawnResult{UnitGateErr: gateErr}, err
	}
	return respawnResult{UnitErr: unitErr, UnitGateErr: gateErr}, nil
}

// ensureDaemonForTasks starts the daemon when any enabled task exists, so
// cron schedules are evaluated even if the user never opens the TUI.
// Failures are logged rather than surfaced: this is a best-effort background
// ensure — the TUI runs its own daemon.EnsureDaemon on its first control
// call, and the next af invocation retries.
//
// The enabled-task gate is correct here and only here: this is the cold-start
// path (af launch), where no daemon was previously running. The post-upgrade
// respawn path must not use it — see respawnDaemonAfterUpgrade (#813).
func ensureDaemonForTasks() {
	tasks, err := task.LoadTasks()
	if err != nil {
		log.WarningLog.Printf("failed to load tasks while ensuring daemon: %v", err)
		return
	}
	for _, t := range tasks {
		if t.Enabled {
			if err := daemon.EnsureDaemon(); err != nil {
				log.ErrorLog.Printf("failed to start daemon for scheduled tasks: %v", err)
			}
			return
		}
	}
}

// notBoundNote words a listener that is configured but not accepting: the last
// bind failure and, when the daemon is still retrying it in the background
// (#5571 W9.9), that it will keep trying.
func notBoundNote(bindErr string, retrying bool) string {
	note := "not bound"
	if retrying {
		note += ", retrying"
	}
	if bindErr != "" {
		note += ": " + bindErr
	}
	return note
}
