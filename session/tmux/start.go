package tmux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/internal/fsprobe"
	"github.com/sachiniyer/agent-factory/log"
)

// socketFSProbe is the test seam over the shared bounded filesystem probe on
// the tmux launch path. The fsprobe implementation answers with the
// filesystem's own errno from THIS process — the verdict a tmux server's
// internal failure loses into its output text.
var socketFSProbe = fsprobe.Write

// statSocketDir is the test seam over fsprobe.Stat — the bounded metadata
// lookup that decides whether the uid socket root exists. It must be
// bounded: a launch failure reaches this lookup while the daemon's
// synchronous restore poll holds the instance, and an unbounded os.Stat on
// an existing-but-wedged bind/NFS mount would block Start forever instead
// of entering environmental backoff (#5295 review).
var statSocketDir = fsprobe.Stat

// tmuxSocketFilesystemDir returns the directory whose filesystem must accept
// tmux's own server-state writes — the socket file and the tmux-<uid>
// directory the server creates it under — for a launch from THIS process's
// environment. It mirrors the socket-identity resolution the dedicated-server
// scope names itself after: $TMUX names a live socket path (probe the
// directory that hosts it), otherwise the default socket resolves under
// ${TMUX_TMPDIR:-/tmp}/tmux-<uid> — probe the base, because the uid dir may
// not exist yet while its parent must be writable for tmux to create it.
// The returned error carries a failed uid-dir stat as evidence; the dir is
// still the right probe target, so callers join the error and probe anyway.
func tmuxSocketFilesystemDir() (string, error) {
	if identity := os.Getenv("TMUX"); identity != "" {
		if socket, _, ok := strings.Cut(identity, ","); ok && socket != "" {
			return filepath.Dir(socket), nil
		}
	}
	base := os.Getenv("TMUX_TMPDIR")
	if base == "" {
		base = "/tmp"
	}
	// The server creates its socket under base/tmux-<uid>, not base itself —
	// and an EXISTING uid dir is the filesystem the socket write actually
	// lands on. If that child is a bind mount or its own (full) filesystem,
	// probing the healthy parent would answer the wrong filesystem's
	// question while tmux's failure stays an opaque ExitError (#5295
	// review). Fall back to base only when the uid dir does not exist yet:
	// then base is where tmux will create it. A stat that FAILS is not a
	// fallback to base — the uid dir stays the probe target so the write
	// probe's own bounded verdict lands for the filesystem tmux actually
	// uses, and the stat error returns as joined evidence.
	uidDir := filepath.Join(base, fmt.Sprintf("tmux-%d", os.Getuid()))
	st, err := statSocketDir(uidDir)
	switch {
	case err == nil && st != nil && st.IsDir():
		return uidDir, nil
	case err != nil && !os.IsNotExist(err):
		return uidDir, err
	default:
		return base, nil
	}
}

// spawnPaneColumns and spawnPaneRows are the window size every pane af
// creates starts at. `new-session -d` gives a detached pane no client to size
// against, so without -x/-y it keeps whatever the server's default-size or a
// transient client last left — measured at 68 columns on a daemon-created
// session in #8227, under the ~110 columns Claude Code's folder-trust dialog
// needs to render unwrapped (it prints "Resize your terminal to at least 110
// columns" below that). The floor clears the dialog's own minimum with
// margin, and it is a SPAWN size only: the window-size manual pin queued
// below keeps it against a plain `tmux attach` (#7434), while every af-driven
// resize — a viewer's ResizeWindow — still applies over it, so the floor
// costs a viewed pane one repaint and a headless one nothing.
const (
	spawnPaneColumns = 120
	spawnPaneRows    = 40
)

// Start creates and starts a new tmux session, then attaches to it. Program is the command to run in
// the session (ex. claude). workdir is the git worktree directory.
func (t *TmuxSession) Start(workDir string) error {
	// A Start that fails AFTER its prepare step minted launch capabilities has
	// nothing for them to belong to; one that succeeds installs them and retires
	// what the session held before. A refusal at the existing-session gate minted
	// nothing and leaves the live session's capability alone.
	t.beginCapabilityPrepare()
	err := t.start(workDir)
	if err != nil {
		t.revokePendingCapabilities()
	} else {
		t.commitCapabilities(true)
		// Stamp the launch's pane-root identity for the vanished-session
		// sweep's membership evidence (#7435 R6): this is the one point every
		// spawn passes through — agent launch, shell/process tab, respawn —
		// and a session whose pane later vanishes can still prove its cohort
		// only if the root was recorded while tmux could answer for it.
		// Best-effort like the evidence itself: an unanswerable pane query
		// leaves the sweep fail-closed rather than failing a healthy launch.
		// The stamp runs on EVERY successful spawn, not only when no evidence
		// exists yet: a respawn of an existing TmuxSession (a restored shell
		// tab) always replaced the pane — a surviving start() reaches here
		// only through new-session — so evidence the previous launch left
		// names a different pane incarnation and must be restamped (Codex
		// 4597265491). The supersede clears the stale pair first, so even a
		// re-stamp that cannot answer retires it: keeping an anchor whose
		// StartID predates the actual root would lower tier 2's
		// no-earlier-than bound onto the wrong incarnation. The server
		// identity retired inside start() at the new-session issue (#7469
		// R1a), keyed to "a new incarnation can exist" rather than to this
		// success path: a spawn that fails after new-session leaves the
		// record absent, never stale — so this path only re-stamps.
		t.reconcilePaneRootEvidence(paneRootAnswer{supersede: true})
		if _, rootErr := t.PaneRootProcess(); rootErr != nil {
			log.InfoLog.Printf("tmux session %s: could not record pane-root identity at spawn: %v", t.sanitizedName, rootErr)
		}
	}
	return err
}

func (t *TmuxSession) start(workDir string) error {
	// A fresh attempt supersedes any earlier proof: whatever an aborted Start
	// established about this name, it is about to be re-established or replaced.
	t.setProvenNoPane(false)
	t.setClosedConclusively(false)
	// The teardown mark is NOT a proof and is not superseded by the attempt: on a
	// same-object restart (agent swap) it describes the session af just closed,
	// which is still what the status monitor would report gone if this Start
	// fails before a replacement exists. It clears below only on tmux's answer
	// that a session is live behind the name (Codex on #4473).
	//
	// Check if the session already exists. This is a POSITIVE existence gate, so
	// it must not read the lossy bool: a wedged/timed-out has-session is NOT proof
	// the name is taken, and ExistsOrUnknown would launder it into "already
	// exists" — the exact misread #1962 fixes. Surface the timeout instead so the
	// caller learns the server never answered rather than that the name collided.
	exists, known := t.ProbeSession()
	if !known {
		// The pre-spawn gate's non-answer is environmental evidence in its
		// own right: a wedged or filesystem-stuck server cannot answer
		// has-session, and every retry would charge the structural budget
		// for a condition that resolves on its own. Pair a distinct
		// sentinel with the deadline so the classifier's
		// deadline+sentinel arm reads the bounded environmental class —
		// NOT every ErrTmuxTimeout, since the later readiness timeout can
		// also mean the pane command exited instantly (#5295 review).
		return fmt.Errorf("%w: has-session probe for session %q did not answer: %w: %w",
			ErrTmuxTimeout, t.sanitizedName, ErrTmuxServerNoAnswer, context.DeadlineExceeded)
	}
	if exists {
		// A live session af did not just create holds the name, so no teardown
		// request describes it — but only when the live session IS the
		// generation the current monitor polls. An old monitor bound to a
		// prior generation keeps its mark while a replacement owns the name:
		// its poll must still read af's own teardown of that generation as
		// expected (Codex on #4473).
		t.clearTeardownMarkForConfirmedGeneration()
		return fmt.Errorf("%w: %w: %s", ErrSessionNotStarted, ErrSessionNameTaken, t.sanitizedName)
	}
	// Refuse to spawn into a directory that is not there: `new-session -c`
	// silently falls back to the tmux server's current directory when the path
	// is missing, so without this check a respawn of a deleted worktree lands
	// the agent in an unrelated checkout or the daemon's $HOME (#5172). This is
	// the one seam every af spawn — create, restore, respawn, tab — passes
	// through. The name is already proved absent above and nothing has run
	// new-session, so a refusal here can leave no pane behind.
	//
	// The stat must be bounded, not a raw os.Stat: workDir is not confined to
	// af's home — sibling worktrees live beside the user's repo, `--here`
	// launches in the user's own checkout, and restore re-uses persisted paths
	// verbatim, so the path can sit on an existing-but-wedged bind/NFS/FUSE
	// mount whose stat blocks in an uninterruptible D state. An unbounded
	// stat here would wedge the daemon's synchronous create handler (and any
	// lock held under it) forever instead of entering environmental backoff
	// (#5295 review). statSocketDir runs the lookup inside fsprobe.Stat's 2s
	// flight and returns the typed ErrProbeTimedOut + context.DeadlineExceeded
	// pair on non-answer, which the lost-restore environmental classifier
	// reads as the bounded environmental class — the same discipline
	// tmuxSocketFilesystemDir and the worktree-add probe already keep.
	if workDir != "" {
		st, err := statSocketDir(workDir)
		if err != nil || st == nil || !st.IsDir() {
			// Not just "missing": an unreadable or un-stat-able directory is
			// equally unverifiable, and either verdict refuses the spawn. A
			// bounded non-answer (ErrProbeTimedOut: context.DeadlineExceeded)
			// is joined into the chain so the lost-restore classifier routes
			// the session to environmental backoff instead of hanging.
			if err == nil {
				err = fmt.Errorf("not a directory")
			}
			t.proveNoPaneIfDeterminatelyAbsent()
			return fmt.Errorf("%w: %w: session %q cannot start in %s: %w",
				ErrSessionNotStarted, ErrSpawnDirMissing, t.sanitizedName, workDir, err)
		}
	}
	// The name is positively absent, so any Start from here creates a new pane
	// process. Drop diagnostics owned by the prior process at that proven runtime
	// boundary. SetProgram cannot do this: the live-session Restore path rewrites
	// the command string without re-execing the existing pane.
	t.resetCodexSafetyState()
	t.resetCodexUpdateState()
	// Same proven boundary: a key af sent to the PREVIOUS pane process cannot
	// explain anything the new one does (#3579).
	t.resetDialogKeystroke()
	t.resetClaudeTrustState()
	// And a hold timed against the previous pane process is not this one's.
	t.dialogHold.clear()

	// Create a new detached tmux session and start claude in it. The -e
	// markers (when supported) let `af doctor` trace any process the pane
	// spawns back to this session even after it is orphaned (#1104).
	// No separate program read here: prepareLaunchEnvironment snapshots the command and
	// its generated-args declaration together, so the two cannot be torn apart by a
	// concurrent rewrite (#3083 review).
	wrappedProgram, launchEnv, importNames, sessionEnv, defaultCommand, envErr := t.prepareLaunchEnvironment(workDir)
	if envErr != nil {
		// Nothing has run new-session, so if the name is DETERMINATELY absent no pane
		// can exist behind it and a teardown need not gate on liveness (#2985).
		t.proveNoPaneIfDeterminatelyAbsent()
		return fmt.Errorf("%w: prepare filtered session environment: %w", ErrSessionNotStarted, envErr)
	}
	args := []string{"new-session", "-d", "-s", t.sanitizedName, "-c", workDir,
		"-x", strconv.Itoa(spawnPaneColumns), "-y", strconv.Itoa(spawnPaneRows)}
	args = append(args, sessionEnvFlags(t.sanitizedName, newSessionGeneration(), t.launchInstanceID())...)
	for _, entry := range sessionEnv {
		args = append(args, "-e", entry)
	}
	args = append(args, wrappedProgram)
	if defaultCommand != "" {
		args = append(args, ";", "set-option", "-t", ExactTarget(t.sanitizedName), "default-command", defaultCommand)
	}
	t.programMu.RLock()
	remainOnExit := t.remainOnExit
	account := t.account
	accountAgent := t.accountAgent
	skipWindowSizePin := t.skipWindowSizePin
	t.programMu.RUnlock()
	if !skipWindowSizePin {
		// Pin window-size manual atomically with the spawn so a plain
		// `tmux attach` — the one resize path the daemon cannot see — never
		// resizes the pane to a client's terminal: the reflow would read as
		// churn and answer a live attention request with no work behind it
		// (#7434). Every af-driven resize still applies (resize-window works
		// on a manual window, and flips the option to manual on its own
		// anyway), so this only changes what an external client does to an
		// unviewed session — the shape every pane already has the moment an
		// af viewer attaches once. window-size is a WINDOW option, so -w and
		// the window target (=name:) are what land it; a session-scoped -t
		// =name silently sets nothing (#7437 review). -q covers only the
		// option being unknown before tmux 2.9, which predates the option.
		args = append(args, ";", "set-option", "-w", "-q", "-t", ExactTarget(t.sanitizedName), "window-size", "manual")
	}
	if remainOnExit {
		// Atomic with new-session so even a command that exits instantly is
		// held as a dead pane rather than racing the option (#4479). The pane's
		// own @af_pane_pid stamp is written by the launch shim inside the pane
		// (sessionenv stamps its own pid — the shim IS the pane root), so no
		// spawn-side command is needed and nothing here races death (#5319).
		args = append(args, ";", "set-option", "-w", "-t", ExactTarget(t.sanitizedName), "remain-on-exit", "on")
	}
	// Mask the UNSELECTED account boundary names so a shell tab or
	// default-command process in this account's session can never inherit
	// another account's identity or shell-startup variable from the server's
	// global environment — e.g. a user `set-environment -g`, an
	// update-environment import, or a server that predates the current
	// allowlist. The selected names are written by new-session's -e flags
	// above; the refresh's -r half used to mask the rest on the Start path,
	// and folding it into this same new-session queue keeps the mask without
	// a separate bounded command: a transient set-environment failure here
	// cannot Close() the freshly created, healthy pane, because the existence
	// poll below confirms the pane before a failed command's exit is ever
	// observed (review of #5347).
	if account != "" {
		selected := make(map[string]struct{}, len(sessionEnv))
		for _, entry := range sessionEnv {
			if name, _, ok := strings.Cut(entry, "="); ok {
				selected[name] = struct{}{}
			}
		}
		for _, name := range accountSessionBoundaryNames(accountAgent) {
			if _, ok := selected[name]; ok {
				continue
			}
			args = append(args, ";", "set-environment", "-r", "-t", ExactTarget(t.sanitizedName), name)
		}
	}
	// Bootstrap before deciding whether new-session needs a temporary
	// update-environment override. Otherwise the no-server probe below omits
	// the override, the bootstrap creates a filtered server, and the first pane
	// loses its agent-specific environment. Thread the result into command
	// selection so a failed bootstrap falls back without repeating its timeout.
	serverErr := EnsureDaemonServer()
	args, restoreUpdateEnvironment, envErr := t.importClientEnvironmentArgs(args, importNames)
	if envErr != nil {
		// Same proof as above: still read-only, still before new-session.
		t.proveNoPaneIfDeterminatelyAbsent()
		return fmt.Errorf("%w: prepare existing tmux session environment: %w", ErrSessionNotStarted, envErr)
	}
	if restoreUpdateEnvironment != nil {
		// tmux abandons a ;-chained queue at the first failed command, so the
		// queue's own trailing restore is not guaranteed: any mid-queue failure
		// would leave the server's update-environment permanently expanded to
		// the credential import list, and every later launch would re-read the
		// corrupted value as its baseline. Re-apply the baseline on EVERY exit
		// path once the expansion is queued — a slightly delayed restore on a
		// failure rather than never (#5390). Bounded like every tmux command in
		// this package; best-effort, because a server too wedged to answer has
		// no healthy session outcome to withhold anyway.
		defer func() {
			ctx, cancel := tmuxTimeoutContext()
			if err := t.runTmuxBounded(ctx, restoreUpdateEnvironment...); err != nil {
				log.WarningLog.Printf(
					"could not restore tmux update-environment after %s launch (credential import list may stay expanded): %v",
					t.sanitizedName, err)
			}
			cancel()
		}()
	}
	cmd, systemdScoped := newTmuxServerCommandAfterEnsure(serverErr, args...)
	// A fresh tmux server snapshots its first client's environment. Filter the
	// client as well as the pane so a server created here never stores unrelated
	// credentials in its global environment. The pane exec shim filters again
	// for an already-running server whose global environment predates this fix.
	cmd.Env = append([]string(nil), launchEnv...)

	// The gate above proved no session behind the name; the pane process
	// starts inside this call (#7147).
	t.setSpawnedAt(time.Now())
	// new-session ISSUING is the server record's retirement boundary —
	// "a new incarnation can exist", never Start's success (#7469 R1a).
	// From here on a replacement server may answer the same socket: if the
	// spawn then fails readiness or exits, the previous incarnation's
	// (socket, server pid) must already be absent from memory and from the
	// row the next persistence writes, or a detached own helper carrying
	// the REPLACEMENT's TMUX tuple reads foreign — named, left alive, while
	// teardown deletes the worktree under it. Absent is undecidable, which
	// keeps today's verdict either way; a stamp or seed clears the retired
	// marker when fresh evidence lands.
	t.RetireServerIdentity()
	ptmx, commandDone, err := startPtyTracked(t.ptyFactory, cmd)
	if err != nil {
		if systemdScoped {
			err = fmt.Errorf("systemd-run --user --scope could not start: %w", err)
		}
		// A failed PtyFactory.Start means the process did not begin, which is why
		// this path may return ErrSessionNotStarted. Keep the historical defensive
		// cleanup for injected factories or platform edges that expose a partial
		// session. ExistsOrUnknown is safe here: the only action gated on true is a
		// bounded best-effort kill-session, never a false liveness claim.
		exists := t.ExistsOrUnknown()
		var notOurs error
		if exists {
			notOurs = t.closeOwnershipRefusal()
		}
		if notOurs != nil {
			// #8109: nothing at the name is this start's (see below), and one this
			// home cannot prove its own is never captured or killed.
			err = fmt.Errorf("%w (the session at the name was left standing: %w)", err, notOurs)
		} else if exists {
			captured, captureErr := captureSessionProcessTrees(t.cmdExec, t.sanitizedName, "", false)
			leaked := captured.Procs
			// Protection is decided from the SAME snapshot the capture used —
			// even a partial one is better than a second, later table: a pane
			// process dying on the cleanup kill reparents a reaper the pane
			// spawned, and protection decided afterwards is decided from the
			// wrong tree (Codex on #7433, #7435 item 3).
			protected := reapProtectedSet(captured.Snapshot, leaked, nil)
			if errors.Is(captureErr, errDeadPaneOwnershipAmbiguous) {
				// A dead pane's live pid is undecidable (#7988): kill-session
				// must not run while its ownership is undecided — the row it
				// comes from is the evidence every retry re-decides. The tmux
				// session is left standing; the create is not: the refusal
				// rides inside the start error, which still wraps
				// ErrSessionNotStarted, so the caller drops the create and
				// removes the worktree (backend_local.go). That is correct
				// only because a session found on this path cannot be THIS
				// start's — a failed PtyFactory.Start means the new-session
				// command never ran, so whatever answers the name is not
				// this attempt's pane.
				err = fmt.Errorf("%w (a dead pane's live pid is undecidable, so the session was left for the retry: %w)", err, captureErr)
			} else {
				// Bound the cleanup kill-session (#2028): on bare exec.Command it could
				// hang forever on a wedged tmux server, and Start is on the daemon's
				// create/launch path, so an unbounded stall here wedges that handler. Route
				// it through the same bounded runner as the rest of the package's tmux
				// commands (#1917) — a tripped deadline degrades to a best-effort cleanup
				// failure, the same as any other kill-session error below.
				ctx, cancel := tmuxTimeoutContext()
				cleanupErr := t.runTmuxBounded(ctx, "kill-session", "-t", ExactTarget(t.sanitizedName))
				cancel()
				if cleanupErr != nil {
					err = fmt.Errorf("%w (cleanup error: %w)", err, cleanupErr)
				} else if len(leaked) > 0 {
					// Start failed and we are tearing the partial session down ourselves;
					// its processes are going with it by design, not escaping (#2765).
					go reapSessionProcesses(reapOnRequest, t.sanitizedName, leaked, reapGraceWait, reapTermWait, protected, nil)
				}
			}
		}
		return fmt.Errorf("%w: error starting tmux session: %w", ErrSessionNotStarted, err)
	}

	t.observeStart(StartBeforeExistencePoll)
	// Poll for session existence with exponential backoff. Break only on a probe
	// that ANSWERED "exists" (known && exists): reading the lossy bool here let a
	// mid-poll wedge exit the loop as if the session had come up, so Start reported
	// success for a session tmux never confirmed (#1962). A !known probe means keep
	// waiting until the 2s deadline, then take the timeout path below — which
	// threads pane-state / ErrTmuxTimeout correctly.
	//
	// Each probe is bounded by what is LEFT of the 2s budget, NOT the flat
	// tmuxCommandTimeout. The select's `case <-timeout` (the give-up path) only
	// runs AFTER this synchronous probe returns, so bounding the probe at the
	// flat 10s would let one wedged has-session hold the goroutine for the whole
	// 10s and leave that give-up case unreachable past the poll's own 2s deadline
	// (#2099 poll-loop class). probeSessionWithin/tmuxTimeoutContextWithin are what
	// make the deadline actually fire on time. Mirrors the paste-delivery poll.
	timeout := time.After(sessionReadyDeadline)
	pollDeadline := time.Now().Add(sessionReadyDeadline)
	sleepDuration := 5 * time.Millisecond
	for {
		if exists, known := t.probeSessionWithin(time.Until(pollDeadline)); known && exists {
			// The replacement is live: from here on a vanish is this session's,
			// and af has not asked for it. There is no mark to clear here — the
			// inner Restore installs a fresh monitor, which starts unmarked,
			// while the OLD monitor keeps its mark so a poll in flight across
			// this confirmation still attributes the old session's death to
			// the teardown af asked for (Codex on #4473).
			break
		}
		select {
		case commandErr := <-commandDone:
			// A nil exit only means the detached new-session command completed;
			// tmux may need another poll before the session becomes visible. A
			// non-zero systemd-run exit, however, is the actionable cause. Before
			// #2176 that status was discarded by Pty's reaper and the operator saw
			// only a misleading tmux readiness timeout.
			commandDone = nil
			if commandErr != nil {
				_ = ptmx.Close()
				// The launch process began. Its exit status, even paired with later
				// name absence, cannot prove a pane never ran and is not still flushing
				// after tmux removed its session. Keep every answered post-spawn failure
				// outside ErrSessionNotStarted so LocalBackend preserves the worktree.
				return t.classifyLaunchError(commandErr, systemdScoped)
			}
		case <-timeout:
			// Snapshot commandDone BEFORE closing the PTY. ptmx.Close()
			// hangs up the launch client's controlling terminal, which can
			// cause cmd.Wait() to publish a shutdown-induced nonzero exit;
			// if that wait goroutine wins the race with a receive AFTER the
			// close, the code would treat the shutdown-induced status as the
			// original launch failure and return before
			// CloseAndWaitForPaneExit — potentially leaving a late-created
			// session or pane running while reporting a misleading launch
			// error. Draining before the close means only an exit that was
			// ALREADY pending at the deadline (a genuine launch failure)
			// takes this early-return path; a close-induced exit falls
			// through to the readiness-timeout path below, which
			// CloseAndWaitForPaneExit reconciles.
			//
			// The deadline and the launch-exit channel can both be ready at
			// the same select (Go chooses pseudo-randomly among ready cases),
			// and the exit can also land after the deadline fires. A pending
			// nonzero launch exit is the actionable cause — the same facts
			// as the commandErr case above — so drain it non-blockingly and
			// classify it the same way before falling back to the
			// readiness-timeout path. Without this drain the exit is
			// silently discarded (the deadline is already past, so no later
			// iteration can read it), the operator is told a misleading
			// "machine too busy / program exited instantly" readiness
			// timeout, and LocalBackend deletes the fresh worktree on what
			// is purely goroutine scheduling — the deletion flip the
			// commandErr case's invariant exists to prevent. The drain also
			// preserves the socketFSProbe errno evidence the timeout arm
			// alone skips, so a real resource verdict still rides the chain
			// for the lost-restore environmental classifier (#5295 review).
			var lateCommandErr error
			select {
			case lateCommandErr = <-commandDone:
			default:
			}
			ptmx.Close()
			if lateCommandErr != nil {
				return t.classifyLaunchError(lateCommandErr, systemdScoped)
			}
			// Two things look identical from here: tmux never showed us the
			// session inside the deadline (a loaded machine delays the server
			// fork, #4606), or the pane program exited instantly (bad path,
			// rejected flag) and took the whole session down before this poll saw
			// it (#1116, #1131). Say what was observed and name both.
			timeoutErr := sessionReadyTimeoutError(t.sanitizedName, t.programCmd())
			if systemdScoped {
				timeoutErr = fmt.Errorf("systemd-run --user --scope completed but the tmux session did not appear: %w", timeoutErr)
			}
			// The timeout classification is load-bearing: Launch uses it for
			// diagnostics, and older callers may still distinguish an unknown tmux
			// outcome from a clean pre-spawn failure. %w, never %v, so the sentinel
			// survives every wrapping layer.
			// A timeout may happen after tmux created a pane but before has-session
			// observed it. Teardown alone is not cleanup proof: kill-session returns
			// before the pane process finishes flushing. Wait for that process here,
			// and keep the outcome unknown if it outlives the bound, so LocalBackend
			// cannot remove the fresh worktree underneath its final writes.
			// No occupancy scan here, deliberately (#2998). This point sits ABOVE
			// gw.Cleanup(), which is what cancels a still-running
			// post_worktree_command — so a scan here matches AF's own provisioning
			// hook, whose cmd.Dir is this worktree. It also cannot see whether the
			// worktree is EXTERNAL: for an `--here` launch this is the user's own
			// checkout, which cleanup never removes and where the invoking shell
			// normally sits. Both produce refusals that block a legitimate cleanup.
			// The check belongs below, where ownership is known and the hooks are
			// already cancelled; recorded as a residual on #2998.
			cleanupState, cleanupErr := t.CloseAndWaitForPaneExit()
			if cleanupErr != nil {
				timeoutErr = fmt.Errorf("%w (cleanup error: %w)", timeoutErr, cleanupErr)
			}
			// A successful close+pane-exit confirmation on a positive-policy name
			// establishes that the exact launch identity is gone. The old blanket
			// timeout classification was necessary only while a fresh title could
			// contain spellings tmux rewrote (#2207); legacy exact names still stay
			// on that conservative path through hasStableTmuxSpelling.
			if cleanupState == PaneStateKnown && cleanupErr == nil && hasStableTmuxSpelling(t.sanitizedName) {
				return fmt.Errorf("%w: %w", timeoutErr, ErrSessionNotStarted)
			}
			return fmt.Errorf("%w: %w", timeoutErr, ErrTmuxTimeout)
		default:
			time.Sleep(sleepDuration)
			// Exponential backoff up to 50ms max
			if sleepDuration < 50*time.Millisecond {
				sleepDuration *= 2
			}
		}
	}
	ptmx.Close()

	// The server this session was created on, read once while tmux still
	// answers for it. If the attach below finds the session gone, comparing
	// this pid with whichever server answers then is what tells a pane that
	// died from a server that died or was replaced (#6581). Diagnostic only:
	// an unanswered read leaves it empty and changes nothing else.
	var createdOnServer string
	if gen, _ := t.confirmedGeneration(); gen != nil {
		createdOnServer = gen.serverPID
	}

	// Set history limit to enable scrollback (default is 2000, we'll use 10000 for
	// more history). Bounded like every other tmux command in this package (#1917/
	// #2028): these run on the daemon's create path, so a wedged server must not
	// hang them; both are best-effort and only log on failure.
	ctx, cancel := tmuxTimeoutContext()
	if err := t.runTmuxBounded(ctx, "set-option", "-t", ExactTarget(t.sanitizedName), "history-limit", "10000"); err != nil {
		// Logged at INFO with no "Warning:" text (#2166): the level is the
		// severity signal, and an embedded "Warning:" makes an INFO line trip a
		// log scraper that greps for the word.
		log.InfoLog.Printf("failed to set history-limit for session %s (scrollback stays at the tmux default): %v", t.sanitizedName, err)
	}
	cancel()

	// Enable mouse scrolling for the session
	ctx, cancel = tmuxTimeoutContext()
	if err := t.runTmuxBounded(ctx, "set-option", "-t", ExactTarget(t.sanitizedName), "mouse", "on"); err != nil {
		log.InfoLog.Printf("failed to enable mouse scrolling for session %s: %v", t.sanitizedName, err)
	}
	cancel()

	// Attach to the session we just created. Pass empty workDir so a missing
	// session here surfaces as an error rather than recursively re-spawning,
	// and confirmedFresh because the existence poll above already answered for
	// the session THIS Start created — an unanswered rebind probe here is a
	// wedged server, not the retired generation coming back (Codex on #4473).
	t.observeStart(StartBeforeAttachProbe)
	_, err = t.restoreWithResult("", true)
	if err != nil {
		// Probe BEFORE Close (which kills the session): the existence poll
		// above saw the session, so if it is gone again by attach time the
		// pane program exited within milliseconds of launch. Say so instead
		// of the misleading "session does not exist" (#1116, #1131).
		//
		// !ExistsOrUnknown is the definitively-absent branch: a wedged→"exists"
		// only means we fall through to the generic "error restoring" message
		// instead of the more specific "vanished" one — never a false "vanished"
		// claim against a merely-slow server. This only picks the error wording;
		// no destructive action is gated on it (#1962).
		vanished := !t.ExistsOrUnknown()
		// Which server answers now, read BEFORE Close: the report names the
		// server's state at the vanish, not after af's own teardown ran.
		var fate serverFateReport
		if vanished {
			fate = t.serverFateSince(createdOnServer)
		}
		// Preserve the teardown's unknown classification for callers even though
		// Launch now independently fails closed on every post-spawn Start error.
		state, cleanupErr := t.Close()
		if cleanupErr != nil {
			err = fmt.Errorf("%w (cleanup error: %w)", err, cleanupErr)
		}
		if state != PaneStateKnown {
			err = fmt.Errorf("%w: %w", err, ErrTmuxTimeout)
		}
		if vanished {
			return t.vanishedBeforeAttachError(fate, err)
		}
		return fmt.Errorf("error restoring tmux session: %w", err)
	}

	return nil
}

// RestoreResult says whether RestoreWithResult reattached to the persisted
// process or had to create a replacement process for it.
type RestoreResult uint8

const (
	RestoreReattached RestoreResult = iota
	RestoreRespawned
)

// Restore attaches to an existing tmux session. If the session is missing
// (e.g. the tmux server died after a machine reboot, see #386) and workDir is
// non-empty, a fresh session is spawned in workDir using the same program so
// persisted instances can resume across reboots. If the session is missing
// and workDir is empty, the missing-session condition is surfaced as an error;
// real failures (PTY open errors, Start failures such as missing binaries or
// vanished worktrees) are always surfaced.
//
// When re-spawning, the program string is rewritten via resumeProgram so
// agents that expose a "resume the most recent session in cwd" flag pick
// the prior conversation back up instead of starting fresh (#595). Agents
// without such a flag, or programs that already include one, are left
// untouched.
func (t *TmuxSession) Restore(workDir string) error {
	_, err := t.RestoreWithResult(workDir)
	return err
}

// RestoreWithResult performs Restore and reports whether its definitive-absence
// branch successfully created a replacement process. Callers that retain facts
// about one concrete pane use this result to retire them only on replacement.
func (t *TmuxSession) RestoreWithResult(workDir string) (RestoreResult, error) {
	return t.restoreWithResult(workDir, false)
}

// restoreWithResult is RestoreWithResult plus confirmedFresh: the caller
// already proved THIS operation's new-session answers the name (Start's inner
// attach), so an unanswered rebind must not inherit the outgoing monitor's
// generation — that generation is retired, and binding the live replacement
// to it latches the fresh monitor dead the moment the server answers again
// (Codex on #4473).
func (t *TmuxSession) restoreWithResult(workDir string, confirmedFresh bool) (RestoreResult, error) {
	// !existsOrUnknown is the definitively-absent branch (#1962): only a session
	// tmux CONFIRMED gone triggers the re-spawn. A wedged→"exists" falls through
	// to the pure rebind below, which is the safe direction — re-spawning against
	// a server that is merely wedged around a still-live session would create a
	// duplicate. The #386 respawn design has always fired only on definitive
	// absence, and this preserves it.
	existsOrUnknown, answered, existErr := t.restoreExistence()
	if existErr != nil {
		return RestoreReattached, existErr
	}
	if !existsOrUnknown {
		if workDir == "" {
			return RestoreReattached, fmt.Errorf("tmux session %q does not exist", t.sanitizedName)
		}
		// The respawn launches new-session -c <workDir>; a worktree deleted
		// since the session persisted means tmux silently falls back to the
		// server's cwd instead of failing (#5172). Refuse up front, naming the
		// path, so the caller routes the session to the lost/rebuild loop
		// rather than launching an agent into an unrelated directory. (Start
		// itself refuses too — this check keeps the refusal typed for restore
		// callers before the program rewrite happens.) The live-session
		// reattach branch below is unaffected: a live pane is not re-launched
		// into anything.
		//
		// The stat is routed through statSocketDir (fsprobe.Stat) for the
		// same reason Start's gate is: this branch runs on the daemon's
		// synchronous restore poll, and a persisted worktree path can sit on
		// an existing-but-wedged mount whose unbounded stat would block the
		// poll (and the locks it holds) forever instead of entering
		// environmental backoff (#5295 review). The bounded non-answer's
		// ErrProbeTimedOut + context.DeadlineExceeded pair is joined into the
		// ErrSpawnDirMissing chain so the classifier routes the session to
		// capped environmental backoff rather than hanging.
		st, err := statSocketDir(workDir)
		if err != nil || st == nil || !st.IsDir() {
			if err == nil {
				err = fmt.Errorf("not a directory")
			}
			return RestoreReattached, fmt.Errorf(
				"%w: tmux session %q missing on Restore and its worktree %s is unavailable: %w",
				ErrSpawnDirMissing, t.sanitizedName, workDir, err)
		}
		log.InfoLog.Printf("tmux session %q missing on Restore; re-spawning in %s", t.sanitizedName, workDir)
		// Program AND declaration together: the resume flags are af-authored, so a
		// stale declaration would refuse an account-scoped restore (#3083 review).
		t.rewriteProgramCmdByAf(t.resumeRewrite())
		if step := t.takeBeforeRespawn(); step != nil {
			if err := step(); err != nil {
				return RestoreReattached, err
			}
		}
		if err := t.Start(workDir); err != nil {
			return RestoreReattached, err
		}
		return RestoreRespawned, nil
	}

	// The session is live. Restore is now a pure logical rebind (#1592 Phase 2
	// PR7): it opens NO `tmux attach-session` render client — the local runtime's
	// data plane is the daemon's clientless agent-server (pipe-pane → WS broker,
	// PR5/6), and interactive full-screen attach is a WS subscriber in the client
	// (apiclient.AttachStream). All Restore still owes is a fresh status monitor,
	// swapped under monitorMu because the daemon poll may be inside HasUpdated()
	// reading the old pointer and mutating its fields right now (#1528). A caller
	// with a workDir is reattaching persisted state, so its first capture only
	// establishes the monitor baseline; Start's inner Restore("") keeps the fresh
	// process behavior where first output is an update.
	//
	// Clear the ProvenNoPane and ClosedConclusively flags: reattaching to a LIVE
	// session means this object is now in front of a pane that genuinely exists,
	// so any earlier absence proof is invalidated. Without this clear, a reattach
	// through this branch inherits a stale flag and stopForAccountSwap skips its
	// liveness check for a pane that is still running.
	return RestoreReattached, t.reattach(reattachOptions{
		answered: answered, confirmedFresh: confirmedFresh, refreshAccount: true, baseline: workDir != "",
	})
}

// ReattachOnly performs only the live-session rebind half of
// RestoreWithResult: it never takes the definitive-absence respawn branch, so
// it is the restore primitive for a process tab, whose command must run
// exactly once at creation and never be re-executed by af (#4479). Call it only
// when the session exists or its state is unknown — a confirmed-absent session
// gets no rebind and no respawn, because the pane it named is gone either way.
//
// answered is the caller's own existence probe's known (ProbeSession): true
// only when tmux answered that the session exists, false when the probe did not
// answer. It carries the same meaning as RestoreWithResult's has-session answer
// and binds the fresh monitor the same way (#4473). The rebind does not probe
// existence again, so a wedged server costs the caller one bounded has-session,
// not two.
//
// On a pane held by remain-on-exit the rebind is equally correct: the session
// still exists, the monitor simply never fires, and the pane's retained output
// stays previewable.
func (t *TmuxSession) ReattachOnly(workDir string, answered bool) error {
	return t.reattach(reattachOptions{answered: answered, refreshAccount: true, baseline: workDir != ""})
}

// ReattachInert rebinds a session that is still alive and does nothing else:
// no definitive-absence respawn (there is no directory to spawn into) and no
// account-environment refresh. It is the load path of a row whose worktree was
// deleted outside af (#5102), kept only so its live pane stays bound and the
// row stays archivable. The refresh exists to heal the scope env a later spawn
// inherits, and nothing will spawn into a deleted worktree; running it anyway
// is a dozen bounded tmux commands whose transient failure would load the row
// startup-unknown — excluded from reconciliation and refused by archive, the
// one remedy the row is being kept for. A confirmed-absent session is reported
// exactly as RestoreWithResult("") reports it.
//
// Its monitor baselines like any reattach of persisted state: the pane predates
// this process, so its first capture is not new output. A fresh monitor would
// report it as an update across a mere daemon restart, recording false churn and
// overwriting a persisted Ready or LimitReached with Running.
func (t *TmuxSession) ReattachInert() error {
	existsOrUnknown, answered := sessionExistsReportingAnswer(t.cmdExec, t.sanitizedName)
	if !existsOrUnknown {
		return fmt.Errorf("tmux session %q does not exist", t.sanitizedName)
	}
	return t.reattach(reattachOptions{answered: answered, baseline: true})
}

// reattachOptions are the choices reattach's callers make explicitly.
type reattachOptions struct {
	// answered is whether the existence probe that routed here answered.
	answered bool
	// confirmedFresh is restoreWithResult's: Start's own new-session is what
	// answered the name.
	confirmedFresh bool
	// refreshAccount re-derives the pane's account environment; false only for
	// ReattachInert.
	refreshAccount bool
	// baseline is whether this rebinds persisted state, whose first capture
	// only establishes the monitor's baseline. It used to be inferred from a
	// non-empty workDir, which is what Restore's callers with persisted state
	// pass — but ReattachInert reattaches persisted state with no directory to
	// name (#5102), so the choice is the caller's to state.
	baseline bool
}

// reattach is the live-session rebind shared by restoreWithResult,
// ReattachOnly and ReattachInert.
func (t *TmuxSession) reattach(opts reattachOptions) error {
	answered, confirmedFresh := opts.answered, opts.confirmedFresh
	// Clear ClosedConclusively only when this rebind has positive evidence the
	// session is LIVE: reattaching in front of a pane that genuinely exists
	// invalidates any earlier absence proof (the justification written into
	// restoreWithResult's live-session branch). An UNANSWERED rebind —
	// ReattachOnly(dir, false) from restoreProcessTab's wedge path, or
	// ReattachInert under a wedged has-session — establishes no liveness, so a
	// latched ClosedConclusively from a prior conclusive close is still the best
	// evidence the next swap's stop pass has. Clearing it here would make a
	// conclusively-dead process tab read as "vanished unobserved" and refuse the
	// entire swap with ErrAccountSwapAgentTeardownBlind. The flag's sole consumer
	// (stopForAccountSwap) already re-proves absence through
	// ClosedConclusivelyAndStillAbsent, so keeping the latch on an unanswered
	// rebind is safe: a stale latch fails closed and runs the real close. This
	// mirrors the monitor's generation carry: a wedged probe is no evidence the
	// request resolved, so the generation — like the proof — is preserved.
	//
	// ProvenNoPane is cleared UNCONDITIONALLY. Unlike ClosedConclusively, its bare
	// getter is consumed without a fresh absence probe in
	// closeTabForDestructiveTeardown (teardown.go) and stopForAccountSwap
	// (account_swap.go); a stale bit carried through an unanswered rebind would
	// skip stopping a live pane whose name was recreated after a pre-spawn
	// failure and let destructive teardown delete the worktree under it. The
	// unanswered rebind is no evidence the pre-spawn absence still holds, so the
	// bit must go.
	t.setProvenNoPane(false)
	if answered || confirmedFresh {
		t.setClosedConclusively(false)
	}
	monitor := newStatusMonitor()
	if opts.baseline {
		monitor = newReattachStatusMonitor()
	}
	// Bind the fresh monitor to the generation that just answered live: the
	// resolved (id, server pid, created) tuple names exactly that tmux
	// session, which neither the reused name nor the bare id can do — a poll
	// holding the OLD monitor across this swap must not land a capture on
	// the replacement and read the old mark against the new generation's
	// death, and a replacement server reissuing the same $id must not
	// impersonate it either (#4473 review). nil degrades to the name target.
	// The probe runs only when the existence check answered: a wedged
	// has-session already spent a full tmuxCommandTimeout, and a second
	// command here would pay the same deadline for the same non-answer —
	// once per persisted tab on the local restore path (Codex on #4473).
	// resolvedAt is stamped BEFORE the probe runs, not after: it is the
	// ordering evidence setMonitor uses to decide whether a settled teardown
	// mark may retire, and only a resolution that BEGAN after the close
	// returned proves the teardown did not take (#4473 review).
	var resolved *tmuxGeneration
	var resolvedAt time.Time
	if answered {
		resolvedAt = time.Now()
		resolved, _ = t.confirmedGeneration()
	}
	// The refresh heals a PRE-EXISTING live session whose boundary environment
	// predates or lost its account scope — the restore path's legitimate use
	// (pinned by TestAccountScopedShellTabInheritsSelectedCredentials). It must
	// NOT run when confirmedFresh: Start's new-session queue already wrote the
	// -e session-env entries and default-command atomically in the same call, so
	// re-deriving them here is pure redundancy whose only effect is a dozen extra
	// bounded tmux commands — and a single transient failure there makes Start
	// call t.Close() and destroy the freshly created, healthy pane. It must not
	// run when the probe went unanswered either: a wedged has-session already
	// spent a full tmuxCommandTimeout, and the refresh's first set-environment
	// would pay the same deadline for the same non-answer — twelve times over —
	// violating the one-bounded-has-session discipline the generation probe
	// above and ReattachOnly's doc both promise (Codex on #4473).
	if opts.refreshAccount && !confirmedFresh && answered {
		if err := t.refreshRestoredAccountEnvironment(); err != nil {
			return fmt.Errorf("%w: %w", ErrAccountEnvironmentRefresh, err)
		}
	}
	// A session created before the window-size pin existed still answers
	// `latest`: a user's own `tmux attach` would resize its window — the one
	// reflow path no af call can mark (#7434). Re-pin it here, once per live
	// rebind, on the exact-name window target this monitor owns (never a
	// session found by listing): window-size is a WINDOW option, so -w and
	// =name: are what land it — a session-scoped -t =name sets nothing while
	// -q swallows the miss (#7437 review). Best-effort and quiet: a wedged
	// server is the only failure mode and the monitor still binds below, and
	// -q makes the write a no-op on tmux < 2.9 where the option does not
	// exist. Skipped for confirmedFresh — Start's new-session queue already
	// wrote it in the same call — for an unanswered probe, where a second
	// command would pay the same deadline for the same non-answer, and for
	// panes that keep tmux's attach-sizes behaviour (SkipWindowSizePin:
	// account login panes, the config agent).
	t.programMu.RLock()
	skipWindowSizePin := t.skipWindowSizePin
	t.programMu.RUnlock()
	if answered && !confirmedFresh && !skipWindowSizePin {
		ctx, cancel := tmuxTimeoutContext()
		if err := t.runTmuxBounded(ctx, "set-option", "-w", "-q", "-t", ExactTarget(t.sanitizedName), "window-size", "manual"); err != nil {
			log.WarningLog.Printf("could not pin window-size manual on %s: %v", t.sanitizedName, err)
		}
		cancel()
	}
	// Teardown attribution follows the GENERATION, not the monitor slot: a
	// resolved id matching the outgoing monitor's generation shares its mark
	// (retiring a settled one — the session just answered live), a resolved
	// different generation starts unmarked, and only a fully unanswered
	// rebind carries the old generation — a wedged probe is no evidence the
	// request resolved, so carrying keeps af's own teardown at INFO once the
	// server answers (Codex on #4473). The exception is confirmedFresh:
	// Start's own existence poll already answered for a session THIS Start
	// created, so an unanswered rebind cannot be the retired generation and
	// the fresh monitor must not be bound to it. Either way the OLD monitor
	// keeps its generation, so an in-flight poll still reads its own
	// attribution.
	t.setMonitor(monitor, generationResolution{
		generation: resolved,
		answered:   answered || confirmedFresh,
		startedAt:  resolvedAt,
	})
	// Anchor coverage (#7435 R6): a reattached session whose pane-root
	// identity was never recorded — a restored shell/process tab carrying no
	// persisted pair — stamps its resolved root here so a later vanish still
	// has membership evidence to judge its escapees against. Once stamped the
	// launch/verify paths own the refresh; a nil stamp is the only case that
	// pays the bounded pane query on this path. The query runs only when tmux
	// just answered — an unanswered rebind must not spend another probe on a
	// server that already failed to reply (the rebinding-only contract).
	if (answered || confirmedFresh) && t.paneRootEvidence.Load() == nil {
		if _, rootErr := t.PaneRootProcess(); rootErr != nil {
			log.InfoLog.Printf("tmux session %s: could not record pane-root identity on reattach: %v", t.sanitizedName, rootErr)
		}
	}
	return nil
}

// classifyLaunchError is the single classification of an answered nonzero
// launch exit shared by the readiness poll's commandDone and timeout arms. It
// wraps the exit as the actionable launch cause, joins the
// tmuxSocketFilesystemDir/socketFSProbe errno verdict so a real resource verdict
// rides the chain for the lost-restore environmental classifier (#5295
// review), and returns OUTSIDE ErrSessionNotStarted so LocalBackend preserves
// the worktree — the invariant from #2207/#2211 that an answered post-spawn
// failure, even paired with later name absence, cannot prove a pane never ran
// and is not still flushing after tmux removed its session.
//
// Both select arms reach it so the strict both-ready race (the deadline and the
// exit simultaneously ready, or the exit landing just after the deadline) is
// resolved deterministically in favor of the actionable cause rather than
// nondeterministically flipping between "worktree preserved" and "worktree
// deleted" on goroutine scheduling.
func (t *TmuxSession) classifyLaunchError(commandErr error, systemdScoped bool) error {
	var launchErr error
	if systemdScoped {
		launchErr = fmt.Errorf("error starting tmux session: systemd-run --user --scope failed to create session %q: %w", t.sanitizedName, commandErr)
	} else {
		launchErr = fmt.Errorf("error starting tmux session: tmux new-session for %q failed: %w", t.sanitizedName, commandErr)
	}
	// tmux's own resource failure mode the exit status cannot carry: the
	// server dying on its socket/state filesystem (ENOSPC creating the
	// socket or the tmux-<uid> dir) reports only as "can't create
	// socket"/"no space" text in the child's output — invisible to errors.Is
	// by design, and the lost-restore classifier never reads message text.
	// Probe that filesystem from THIS process so a real resource verdict
	// rides the chain instead of the launch failure charging the structural
	// retry budget (#5295 review).
	socketDir, statErr := tmuxSocketFilesystemDir()
	if probeErr := socketFSProbe(socketDir); probeErr != nil {
		launchErr = errors.Join(launchErr,
			fmt.Errorf("write probe of tmux socket filesystem %s also failed: %w", socketDir, probeErr))
	}
	if statErr != nil {
		launchErr = errors.Join(launchErr,
			fmt.Errorf("could not inspect tmux socket filesystem %s: %w", socketDir, statErr))
	}
	return launchErr
}

// sessionReadyDeadline bounds how long Start waits for tmux to report a freshly
// created session. It is scheduler latency, not work, so a machine under heavy
// load can exceed it with a healthy program (#4606).
const sessionReadyDeadline = 2 * time.Second

// sessionReadyTimeoutError is the Start deadline error. It reports the wait
// that expired and both causes it cannot tell apart, rather than blaming the
// program's flags. The leading "timed out waiting for tmux session <name>" is
// matched by callers and tests.
func sessionReadyTimeoutError(name, program string) error {
	return fmt.Errorf("timed out waiting for tmux session %s: it did not appear within %s. Either the machine is too busy for tmux to create it in time (check the load average and retry), or the pane program exited immediately after launch (check that it runs and accepts its flags) (program: %q)",
		name, sessionReadyDeadline, program)
}
