package commands

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/internal/autoupdate"
	"github.com/sachiniyer/agent-factory/internal/upgradetxn"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/spf13/cobra"
)

// requestDaemonShutdownFn is indirected so tests can stub the daemon
// shutdown call without standing up a real control socket. The production
// implementation contacts the local control plane (#436) and asks any
// running daemon to exit before the upgrade path respawns it from the freshly
// written binary (#498/#1386).
var requestDaemonShutdownFn = daemon.RequestRestartShutdown

// osExecutableFn is indirected so tests can point the upgrade flow at a
// temp file rather than overwriting the test binary itself.
var osExecutableFn = os.Executable

const (
	releaseBaseURL = autoupdate.ReleaseBaseURL
)

// Download timeouts are variables (not consts) so tests can shrink them to
// keep the stalled-server case under a few seconds.
var (
	// downloadTimeout caps the total time spent fetching the checksum manifest
	// and release tarball. Binaries are <10MB but we stay generous to tolerate
	// slow links.
	downloadTimeout = 5 * time.Minute
	// downloadResponseHeaderTimeout caps the time spent waiting for response
	// headers, so a server that accepts the TCP connection but never replies
	// fails fast instead of consuming the full downloadTimeout budget.
	downloadResponseHeaderTimeout = autoupdate.DefaultResponseHeaderTimeout
)

// downloadBinaryFn is indirected so tests can stub the download without
// standing up an httptest server.
var downloadBinaryFn = downloadBinary

// downloadBinary fetches the release tarball at url, verifies it against the
// sibling checksum manifest, and returns the embedded `agent-factory` binary
// bytes. CandidateStager bounds both the overall fetch and response-header wait
// so a stalled server cannot hang the caller (#471).
func downloadBinary(url string, timeout time.Duration) ([]byte, error) {
	return candidateStager().Download(url, timeout)
}

func candidateStager() autoupdate.CandidateStager {
	stager := autoupdate.DefaultCandidateStager()
	stager.ResponseHeaderTimeout = downloadResponseHeaderTimeout
	return stager
}

// upgradeAllowDowngrade is the opt-in for intentional channel-switch
// downgrades (#1212). By default `af upgrade` refuses to install a release
// that is older than the running binary — e.g. switching update_channel from
// preview to stable when the newest stable is behind the preview you're on.
// --allow-downgrade skips that guard.
var upgradeAllowDowngrade bool

// upgradeNoRestart opts out of the post-upgrade daemon restart. The restart is
// not new — `af upgrade` has restarted the running daemon since #498/#1386 —
// so this is the opt-out for behavior that already exists, not a new default
// (#1947). Default stays restart: a fix that never reaches the daemon is not
// shipped.
var upgradeNoRestart bool

// upgradeAllowRejected overrides the rejected-candidate ledger. A human is present
// on this path, which is the whole difference from the daemon and launch updaters:
// those refuse outright because nobody is there to weigh it, while `af upgrade` is
// the repair command and must not be the thing that CANNOT be used to repair. A
// candidate that failed validation once may still be the right thing to install
// deliberately — after the cause is understood, or to reproduce it.
var upgradeAllowRejected bool

// daemonHealthFn is indirected so tests can describe the daemon's liveness
// without a real control socket or PID file. Read-only: daemon.Health never
// spawns or signals anything.
var daemonHealthFn = daemon.Health

func init() {
	upgradeCmd.Flags().BoolVar(&upgradeAllowDowngrade, "allow-downgrade", false,
		"Install the channel's latest release even if it is older than the current binary (e.g. switching from preview back to stable)")
	upgradeCmd.Flags().BoolVar(&upgradeNoRestart, "no-restart", false,
		"Leave the running daemon alone (af upgrade restarts it by default so the new binary takes effect)")
	upgradeCmd.Flags().BoolVar(&upgradeIgnoreActiveUpgrade, ignoreActiveUpgradeFlag, false,
		"Install even while a daemon upgrade transaction is in progress (this can leave that upgrade unable to roll back)")
	upgradeCmd.Flags().BoolVar(&upgradeAllowRejected, allowRejectedFlag, false,
		"Install even if this exact build was rolled back on this machine (it failed validation here before)")
}

var upgradeCmd = &cobra.Command{
	Use:   "upgrade",
	Short: "Upgrade agent-factory to the latest release on the configured channel",
	Long: `Upgrade agent-factory to the newest release on the configured update
channel (stable by default, or preview via the update_channel config key).

You rarely need this: af auto-updates on launch by default, at most once every
6 hours, and re-launches you into the new version. Disable that with
auto_update = false in your config to pin the installed version — af upgrade
keeps working either way.

A manual upgrade never downgrades: if the channel's latest release is older
than the running binary — which happens when you switch from the preview
channel back to stable — the upgrade is a no-op with an explanation. Pass
--allow-downgrade to install the older release anyway.

A manual upgrade also refuses to install a build this machine has already rolled
back, so this repair path does not silently reinstall the bytes the rollback just
recovered from. Publishing a corrected build is the normal fix; pass
--allow-rejected to install the rejected build anyway.

The same refusal protects launch auto-update and the daemon's transactional
upgrade. Neither unattended path can override it; only af upgrade offers
--allow-rejected because a human is present to make that choice.

af upgrade restarts the running daemon after the swap, and always has: the
daemon keeps executing the old code until something restarts it, so a fix that
does not reach it is not really installed. Live sessions survive — they run in
tmux and the new daemon re-adopts them. Pass --no-restart to leave the daemon
on the old binary until you restart it yourself with 'af daemon restart'.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		// RequestRestartShutdown's SIGTERM fallback (#504) writes through
		// log.InfoLog / log.WarningLog. Initialize logging up-front so those
		// pointers are non-nil when we hit a pre-#501 daemon — otherwise the
		// upgrade panics with a nil-deref instead of finishing cleanly (#514).
		log.Initialize(false)
		defer log.Close()

		goos := runtime.GOOS
		goarch := runtime.GOARCH

		if goos == "windows" {
			return fmt.Errorf("af upgrade is not supported on Windows; download manually from %s", releaseBaseURL)
		}

		// Resolve the newest release on the configured update channel
		// (#1041). The releases/latest/download redirect only serves the
		// stable channel; a preview-channel user upgraded through it would
		// silently downgrade back to the older stable.
		channel := updateChannel()
		latestTag, downloadURL, err := latestDownloadURL(channel, goos, goarch, manualCheckTimeout)
		if err != nil {
			return err
		}

		// Guard against silently downgrading (#1212): switching from a newer
		// preview to an older stable resolves an older tag here, and without
		// this check runUpgrade would happily install it. shouldUpgrade
		// reuses the same version validation and ordering as auto-update.
		proceed, msg := shouldUpgrade(latestTag, version, channel, upgradeAllowDowngrade)
		if msg != "" {
			fmt.Println(msg)
		}
		if !proceed {
			return nil
		}

		fmt.Printf("Downloading %s for %s/%s...\n", latestTag, goos, goarch)
		return runUpgrade(cmd.OutOrStdout(), cmd.ErrOrStderr(), downloadURL, upgradeNoRestart)
	},
}

// shouldUpgrade decides whether `af upgrade` should install latestTag over the
// currently running version, and returns a user-facing message to print
// (empty when there is nothing to say beyond the normal download line). It
// reuses the shared version validation and autoupdate.IsNewer ordering so
// preview precedence matches auto-update exactly:
// 1.2.0 < 1.2.1-preview-1 < 1.2.1-preview-2 < 1.2.1 (#1212).
//
//   - latest newer than current  -> proceed (normal upgrade).
//   - latest older than current  -> refuse unless allowDowngrade, naming both
//     versions and the channel so a preview->stable switch doesn't silently
//     roll the binary back.
//   - already on the latest       -> no-op with a friendly note.
//   - off-scheme/unparseable tag  -> refuse; we can't prove it isn't a
//     downgrade, and installing blind is exactly the bug we're guarding.
func shouldUpgrade(latestTag, current, channel string, allowDowngrade bool) (proceed bool, msg string) {
	latest := strings.TrimPrefix(latestTag, "v")
	cur := strings.TrimPrefix(current, "v")

	if !autoupdate.IsValidVersion(latest) {
		return false, fmt.Sprintf(
			"Cannot compare latest release %q against the current %s; refusing to upgrade to avoid an accidental downgrade.",
			latestTag, current)
	}

	switch {
	case autoupdate.IsNewer(latest, cur):
		return true, ""
	case autoupdate.IsNewer(cur, latest):
		// latest is strictly older than current: a real downgrade.
		if allowDowngrade {
			return true, fmt.Sprintf("Downgrading %s -> %s (--allow-downgrade).", current, latestTag)
		}
		return false, fmt.Sprintf(
			"af upgrade would downgrade %s -> %s (%s channel). Re-run with --allow-downgrade to proceed.",
			current, latestTag, channel)
	default:
		// Equal base+precedence: already on the channel's latest release.
		if allowDowngrade {
			return true, fmt.Sprintf("Reinstalling %s (--allow-downgrade).", latestTag)
		}
		return false, fmt.Sprintf("Already on the latest %s release (%s).", channel, current)
	}
}

// runUpgrade downloads the release tarball at downloadURL, atomically swaps
// the current executable with the embedded binary, and (unless noRestart)
// restarts any running daemon so users actually pick up the new image.
// Extracted from upgradeCmd.RunE so tests can drive it without going through
// Cobra. out carries the result; errOut carries anything that means the user
// is not running the version they just installed.
func runUpgrade(out, errOut io.Writer, downloadURL string, noRestart bool) error {
	// Refuse before spending a download on a swap we are not going to perform.
	// writeExecutableInPlaceAllowing below is the actual guard; this only buys the user a
	// faster, cheaper refusal (#2212).
	if !upgradeIgnoreActiveUpgrade {
		if active := activeUpgradeOwningExecutable(); active != nil {
			return &blockedInPlaceInstallError{active: active, flag: "--" + ignoreActiveUpgradeFlag}
		}
	}

	binary, err := downloadBinaryFn(downloadURL, downloadTimeout)
	if err != nil {
		return err
	}

	execPath, err := osExecutableFn()
	if err != nil {
		return fmt.Errorf("failed to find current executable: %w", err)
	}
	// Resolve symlinks so we replace the real binary, not the symlink
	// pointing to it (e.g. on macOS Homebrew installs).
	resolvedPath, err := filepath.EvalSymlinks(execPath)
	if err != nil {
		return fmt.Errorf("failed to resolve executable path: %w", err)
	}

	// The ledger applies here too: after a rollback leaves the user on the older
	// version, the still-latest release is the exact build that failed validation,
	// so the ordinary repair command would silently reinstall it and restart the
	// daemon on it. Refused by default — but overridable, because a human is on this
	// path and `af upgrade` is the command they repair WITH. An unoverridable block
	// here would be the shape #2859 was bitten by.
	if !upgradeAllowRejected {
		rejected, entry, ledgerErr := upgradetxn.CandidateRejected(resolvedPath, binary)
		if ledgerErr != nil {
			return fmt.Errorf("cannot read the rejected-candidate ledger, so this release is not safe to install (use --%s to install anyway): %w",
				allowRejectedFlag, ledgerErr)
		}
		if rejected {
			return fmt.Errorf(
				"this release (%s) is byte-for-byte the build this machine rolled back at %s (%s); it failed validation here. Publish a corrected build, or pass --%s to install it anyway",
				entry.Version, entry.RejectedAt.Format(time.RFC3339), entry.Reason, allowRejectedFlag)
		}
	}

	if err := writeExecutableInPlaceAllowing(resolvedPath, binary, upgradeIgnoreActiveUpgrade, "--"+ignoreActiveUpgradeFlag, upgradeAllowRejected); err != nil {
		var blocked *blockedInPlaceInstallError
		if errors.As(err, &blocked) {
			return err
		}
		return fmt.Errorf("failed to write new binary: %w", err)
	}

	if err := refreshAutostartUnitForCurrentHome(); err != nil {
		fmt.Fprintln(out, "Upgraded successfully!")
		fmt.Fprintf(errOut, "The daemon autostart unit could not be made restart-safe: %v\n", err)
		var scopeErr *autostartRefreshScopeError
		switch {
		case errors.As(err, &scopeErr):
			fmt.Fprintln(errOut, "The running daemon was left alone because af could not prove the installed unit belongs to this home. Run `af daemon install` to restore an authoritative unit before restarting.")
		case noRestart:
			fmt.Fprintln(errOut, "The running daemon was left alone as requested, but the installed unit still needs repair. Run `af daemon install` before restarting it.")
		default:
			fmt.Fprintln(errOut, "The running daemon was left alone because restarting through the stale unit could stop live tmux sessions. Run `af daemon install`, then `af daemon restart`.")
		}
		return nil
	}

	if noRestart {
		fmt.Fprintln(out, "Upgraded successfully! Left the running daemon alone (--no-restart); it keeps executing the old binary until you run `af daemon restart`.")
		return nil
	}

	// The running daemon process still references the old binary's inode on
	// Linux, so users would keep running the stale image until they killed it
	// manually. Restart any running daemon now from the freshly written binary
	// (#498/#1386). Pre-#501 daemons don't speak the Shutdown RPC, so
	// RequestRestartShutdown falls back to PID-file-based SIGTERM (#504).
	outcome, restartErr := restartDaemonFromPathDetailed(resolvedPath)
	reportUpgradeRestart(out, errOut, outcome, restartErr, resolvedPath)
	return nil
}

// stopDaemonHint names a command that actually stops a daemon we could not
// stop over the control socket.
//
// It is deliberately NOT `af daemon restart`. Every state this hint fires in
// is one where the control socket did not answer, and `af daemon restart` goes
// straight back through it: daemon.RequestRestartShutdown stats the socket and
// returns (ShutdownNoDaemon, nil) on fs.ErrNotExist or ECONNREFUSED — the
// SIGTERM fallback fires only for a method-not-found reply on a socket that
// DID answer — so restartDaemonFromPath returns early and `af daemon restart`
// prints "no running daemon to restart" and stops nothing. Recommending the
// thing that just failed is how a user ends up on the old daemon believing
// they are patched, which is the whole bug.
//
// The pid is a fact we already hold, so the hint is built from that instead.
// `kill` sends SIGTERM, which the daemon handles (daemon.go's signal.Notify),
// and it names ONE pid: the repo's own pkill -f -- '--daemon' fallback would
// also kill daemons serving other AF homes.
func stopDaemonHint(h daemon.HealthStatus) string {
	if h.PIDVerified && h.PIDFilePID > 0 {
		return fmt.Sprintf("Stop it with `kill %d`, then run af — the next run starts a fresh daemon from the new binary.", h.PIDFilePID)
	}
	// No verified pid to name: point at the command that finds it rather than
	// guessing one.
	return "Find its pid with `af daemon status` and stop it, then run af — the next run starts a fresh daemon from the new binary."
}

// startDaemonHint names what brings a daemon back when none is running.
//
// Also NOT `af daemon restart`: with no daemon up there is no socket, so it
// reports "no running daemon to restart" and starts nothing — it restarts, it
// does not start. Running af does start one (the TUI cold start calls
// daemon.EnsureDaemon, as does ensureDaemonForTasks), and `af daemon install`
// both starts one and re-registers it for this home (systemctl --user enable
// --now / a RunAtLoad launchd agent), which is the only option here that ends
// with the daemon supervised.
func startDaemonHint() string {
	return "Running af starts one from the new binary; `af daemon install` starts it and keeps it supervised across logins."
}

// shutdownIncompleteHint is the #5007 spec's bound-expired wording, shared by
// the upgrade report and the withheld-respawn error. Its steps are ordered by
// safety: wait for the old daemon to exit before running af again, since a
// draining daemon normally exits on its own; escalate to `kill -9` only if it is
// still there after several minutes, and say that the kill loses in-flight
// shutdown work. The wait comes first because running af early is not
// harmless: the old daemon closes its control socket before its final save, so
// an af run in that window finds no socket and reclaims the home through
// StopDaemon — SIGTERM, then SIGKILL — destroying the very work the withheld
// respawn exists to protect. The verb is `kill -9` because a draining daemon
// absorbs SIGTERM by design.
//
// The check is `af daemon status`, not `ps`: the user acts minutes after this
// prints, by which time the pid may name a different process. Each status run
// re-verifies that this home's recorded pid is a live `af --daemon` ("verified"),
// and it never starts a daemon, so it is safe to run during the drain. A bare
// `ps -p` would pass for whatever reused the pid, and "any leftover
// `af --daemon`" may serve another home.
func shutdownIncompleteHint(pid int) string {
	if pid > 0 {
		return fmt.Sprintf("still finishing its shutdown (pid %d) — it normally exits on its own: wait until `af daemon status` no longer shows pid %d as verified, then run af again (running af sooner can kill it mid-shutdown). If it still does after several minutes, it may be wedged: kill -9 %d (in-flight shutdown work may be lost).", pid, pid, pid)
	}
	return "still finishing its shutdown — it normally exits on its own: wait until `af daemon status` no longer shows a verified pid, then run af again (running af sooner can kill it mid-shutdown). If it still does after several minutes, it may be wedged: kill -9 that pid (in-flight shutdown work may be lost)."
}

// reportUpgradeRestart tells the user what the restart actually did.
//
// The rule (#1947): never claim the daemon is on the new binary unless it is.
// A restart that runs, fails to land, and reports success is worse than no
// restart at all — the user stops looking. Every path that leaves a daemon on
// the old image says so on errOut, with the command that fixes it; the quiet
// success line is reserved for "the daemon is now running what you installed"
// and for "there was no daemon to restart", which is not a problem.
func reportUpgradeRestart(out, errOut io.Writer, outcome restartOutcome, restartErr error, upgradedPath string) {
	switch outcome.FailedPhase {
	case restartPhaseShutdown:
		// The old daemon would not stop, so it is still serving the old
		// binary: #1947's exact symptom, reached by a different road.
		fmt.Fprintln(out, "Upgraded successfully!")
		fmt.Fprintf(errOut, "The running daemon could not be stopped: %v\n", restartErr)
		fmt.Fprintln(errOut, "It is still running the old binary, so this upgrade has not reached it yet.")
		fmt.Fprintln(errOut, stopDaemonHint(daemonHealthFn()))
		return
	case restartPhaseShutdownUnknown:
		// Neither "it is still running" nor "nothing is running" — say the true
		// thing, which is that we do not know, and give a check rather than a
		// remedy. Asserting either state here is what sends someone hunting a
		// daemon that is not there, or waiting for one that is (#3097).
		fmt.Fprintln(out, "Upgraded successfully!")
		// Ask the OTHER source before settling for uncertainty. The shutdown check
		// failing does not mean nothing knows: Health reads the pid file directly,
		// so a socket it could not stat can still sit beside a verified live pid —
		// and then the state IS known and the operator gets a real remedy, naming
		// the pid. Reporting unknown there would downgrade a determined answer, which
		// is the same collapse this whole change is about, one source over. It would
		// also send them to `af daemon restart`, which re-enters the failing check.
		// A daemon that ANSWERED the ping is the strongest evidence available, and
		// it is independent of the pid file: PingErr is nil only when something
		// responded on the control socket, and Health always attempts that ping. A
		// transient stat error can leave the pid file unreadable — PIDVerified
		// false — while the daemon is demonstrably alive, so checking the pid alone
		// would report "unknown" about a daemon that just talked to us.
		h := daemonHealthFn()
		switch {
		case h.PingErr == nil || h.PIDVerified:
			fmt.Fprintf(errOut, "The running daemon could not be stopped: %v\n", restartErr)
			fmt.Fprintln(errOut, "Its process is still verifiably alive, so it is still running the old binary.")
			fmt.Fprintln(errOut, stopDaemonHint(h))
			return
		case h.PIDUnverifiable:
			// PIDUnverifiable counts as evidence a daemon may still be
			// up: the pid file names a live af daemon whose home just
			// could not be bound, so "could not determine" is still the
			// truthful line — but claimed alongside a pid worth checking,
			// not bare ignorance, and NOT alongside a stop instruction:
			// the state proves neither ownership nor which binary, and af
			// itself refuses to signal a pid it cannot bind to this home.
			fmt.Fprintf(errOut, "Could not determine whether the daemon was stopped: %v\n", restartErr)
			fmt.Fprintf(errOut, "pid %d is a live af daemon, but its home could not be verified — it may serve another home, or be this home's daemon still running the old binary.\n", h.PIDFilePID)
			fmt.Fprintln(errOut, "Check `af daemon status` — it re-verifies the pid's home on every run.")
			return
		}
		fmt.Fprintf(errOut, "Could not determine whether a daemon is running: %v\n", restartErr)
		fmt.Fprintln(errOut, "No daemon was found and its process could not be verified either, so this upgrade may or may not have reached one.")
		fmt.Fprintln(errOut, "Check with `af daemon status` before assuming either way.")
		return
	case restartPhaseShutdownIncomplete:
		// The old daemon agreed to stop but is still alive at the bound, so the
		// respawn was withheld rather than raced against it (#5007). It is not
		// "nothing is running" and not "it refused": it is still draining.
		fmt.Fprintln(out, "Upgraded successfully!")
		fmt.Fprintln(errOut, "The old daemon is "+shutdownIncompleteHint(outcome.OldPID))
		return
	case restartPhaseRespawn:
		// The opposite state: the old daemon is gone and nothing replaced it.
		fmt.Fprintln(out, "Upgraded successfully!")
		fmt.Fprintf(errOut, "The old daemon was stopped, but a new one could not be started: %v\n", restartErr)
		fmt.Fprintln(errOut, "No daemon is running at all right now, so task schedules, watch scripts, and session monitoring are stopped.")
		fmt.Fprintln(errOut, startDaemonHint())
		return
	}

	if !outcome.Respawned {
		// RequestRestartShutdown reports ShutdownNoDaemon for a missing or
		// unreachable socket, so "no daemon was running" and "a daemon is
		// running that we cannot see" arrive identically. Ask the health probe
		// which one this is before printing an all-clear.
		if h := daemonHealthFn(); h.PIDVerified {
			fmt.Fprintln(out, "Upgraded successfully!")
			fmt.Fprintf(errOut, "No daemon answered the control socket, but pid %d is a running af daemon, so it was not restarted.\n", h.PIDFilePID)
			fmt.Fprintln(errOut, "It is still running the old binary.")
			fmt.Fprintln(errOut, stopDaemonHint(h))
			return
		} else if h.PIDUnverifiable {
			// A live af daemon exists under the pid file but its home is
			// unproven: it may be this home's daemon the socket could not
			// reach, or another home's daemon the upgrade never touched.
			// Neither the quiet all-clear nor "still running the old
			// binary, stop it" is honest — report the inconclusive state
			// and print no stop instruction for a pid af cannot bind.
			fmt.Fprintln(out, "Upgraded successfully!")
			fmt.Fprintf(errOut, "No daemon answered the control socket, and pid %d is a live af daemon whose home could not be verified — it may serve another home.\n", h.PIDFilePID)
			fmt.Fprintln(errOut, "Cannot determine whether this home's daemon was restarted — check `af daemon status`.")
			return
		}
		fmt.Fprintln(out, "Upgraded successfully!")
		return
	}

	// The unit took the restart but the new daemon has not answered yet: it
	// may still be restoring sessions, or it may not be coming back. Either
	// way "restarted" is not yet true, so say what is (#8664).
	if notReady := outcome.Respawn.NotReadyErr; notReady != nil {
		fmt.Fprintln(out, "Upgraded successfully!")
		fmt.Fprint(errOut, respawnNotReadyNote(notReady))
		if stale := outcome.Respawn.StaleUnitExec; stale != "" {
			fmt.Fprintf(errOut, "The autostart unit also launches %s — not the binary this upgrade wrote (%s). Re-point it at this one with `af daemon install`.\n", stale, upgradedPath)
		}
		return
	}

	// The restart landed — but on WHAT? A unit that relaunches another
	// install's binary brought the daemon back on the OLD image, so the
	// success line must not go on to claim the new one. stderr is routinely
	// redirected away; a stdout line that needs stderr to not be a lie is the
	// same defect in a new place.
	if stale := outcome.Respawn.StaleUnitExec; stale != "" {
		fmt.Fprintln(out, "Upgraded successfully!")
		fmt.Fprintf(errOut, "The daemon was restarted, but the autostart unit launches %s — not the binary this upgrade wrote (%s).\n", stale, upgradedPath)
		fmt.Fprintln(errOut, "So the daemon is back on that other install's older binary. Re-point the unit at this one with `af daemon install`.")
		return
	}

	switch outcome.Shutdown {
	case daemon.ShutdownViaSIGTERM:
		fmt.Fprintln(out, "Upgraded successfully! Stopped the running daemon (pre-fix; used SIGTERM) and restarted it from the new binary.")
	default:
		fmt.Fprintln(out, "Upgraded successfully! Restarted the running daemon from the new binary.")
	}

	// The daemon IS on the new binary in both cases below — it is the
	// supervision that was lost, so the success line above stands and these
	// qualify it.
	if outcome.Respawn.UnitErr != nil {
		fmt.Fprintf(errOut, "The daemon autostart unit could not be restarted: %v\n", outcome.Respawn.UnitErr)
		fmt.Fprintln(errOut, "The daemon was restarted as an ad-hoc process instead: it is on the new binary, but unsupervised and will not return at next login. Re-register it with `af daemon install`.")
	}
	if outcome.Respawn.UnitGateErr != nil {
		fmt.Fprintf(errOut, "The daemon autostart unit was left alone: %v\n", outcome.Respawn.UnitGateErr)
		fmt.Fprintln(errOut, "Restarting a unit we cannot prove serves this AF home could stop an unrelated daemon, so the daemon was restarted as an unsupervised ad-hoc process: it will not return at next login.")
		// NOT `af daemon restart`: that re-enters this same respawn, hits this
		// same gate, and falls back to an ad-hoc daemon again — it would look
		// like it worked while leaving supervision just as broken. Only a
		// reinstall re-registers the unit for THIS home (InstallAutostart
		// bakes the current AGENT_FACTORY_HOME and starts it), so it is the
		// only repair that ends with the daemon supervised.
		fmt.Fprintln(errOut, "Re-register this home's unit with `af daemon install` to restore supervision.")
	}
}
