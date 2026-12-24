package api

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"

	"github.com/spf13/cobra"
)

// watchOutcome classifies a single session snapshot for `sessions watch`. The
// values mirror session.Activity one-for-one; the state machine itself lives in
// the session package (session.ClassifyActivity) so the watch-task concurrency
// limit (#1892) decides "is this session still busy?" from the same code rather
// than a second copy that could drift.
type watchOutcome int

const (
	// watchPending: the agent is still working, or a create/kill/archive/restore
	// op is mid-flight, or it is blocked on a usage limit that auto-resumes
	// (#1146) — keep polling.
	watchPending watchOutcome = iota
	// watchReady: the agent went idle and is awaiting input — done working, ready
	// for review. Exits 0.
	watchReady
	// watchTerminal: the session reached a state it cannot leave on its own
	// (lost/dead/archived) — stop watching and exit non-zero with the reason.
	watchTerminal
)

var (
	watchTimeoutFlag  time.Duration
	watchIntervalFlag time.Duration
)

// classifyWatch maps a session snapshot onto the watch state machine by
// delegating to session.ClassifyActivity — the shared projection of the
// canonical two-axis state (#1195), which the daemon's watch-task concurrency
// limit reads too (#1892). The returned reason is a human clause for the
// terminal case (and the ready line). The timeout is the backstop if a session
// never leaves the pending state.
func classifyWatch(d *session.InstanceData) (watchOutcome, string) {
	activity, reason := session.ClassifyActivity(*d)
	switch activity {
	case session.ActivityIdle:
		return watchReady, "idle · awaiting input"
	case session.ActivityTerminal:
		return watchTerminal, reason
	}
	return watchPending, reason
}

// watchDeps holds the injectable dependencies of the watch loop so tests can
// drive the state machine deterministically without a real daemon or wall clock.
type watchDeps struct {
	get      func(title string) (*session.InstanceData, error)
	interval time.Duration
	timeout  time.Duration
	now      func() time.Time
	sleep    func(time.Duration)
	// fromDisk reports whether the record get just returned was read from
	// disk because no daemon answered. Nil means never.
	fromDisk func() bool
	// notice writes a line for the user; nil means stderr.
	notice func(string)
}

// daemonDownNotice is what a watch says, once per spell, when no daemon
// answers: the stored status is the last one the daemon wrote, and nobody is
// observing the session, so idle read from it is not idle (#6976).
func daemonDownNotice(title string, d *session.InstanceData) string {
	return fmt.Sprintf("af sessions watch: the af daemon is not running, so %q's status (last recorded: %s) cannot be confirmed; waiting for the daemon to come back",
		title, describeWatchState(d))
}

// unreachableDetail reports a confirmed outage (#8672), which stops both forms
// of the watch: no answer can come until the agent-server answers again, and
// its last-known status cannot be confirmed. A blip the daemon has not
// confirmed keeps waiting, and so does one beside a confirmation older than its
// own Since: that mark outlived a plain clear of an earlier flag (it is kept
// for the end-of-outage mail), and ConfirmUnreachable moves it once this flag
// is confirmed. A Lost, Dead or Archived row reports that verdict instead: it
// is af's own finding, not a stale observation.
func unreachableDetail(d session.InstanceData) (string, bool) {
	u := d.Unreachable
	if u == nil || d.UnreachableConfirmedAt.IsZero() || d.UnreachableConfirmedAt.Before(u.Since) {
		return "", false
	}
	switch d.Liveness {
	case session.LiveLost, session.LiveDead, session.LiveArchived:
		return "", false
	}
	return fmt.Sprintf("its agent-server has not answered since %s (%s); its last-known status, %s, cannot be confirmed",
		u.Since.UTC().Format(time.RFC3339), u.Error, session.LivenessName(d.Liveness)), true
}

// watchForReady polls until the session reaches a ready-for-review state,
// reaches a terminal state, disappears, or the timeout elapses. On success it
// returns the final snapshot and a nil error; every other outcome returns a
// non-nil error so the CLI exits non-zero. It never spawns a daemon — the getter
// is the same non-spawning snapshot read path `sessions get` uses.
func watchForReady(d watchDeps, title string) (*session.InstanceData, error) {
	start := d.now()
	seen := false
	noticed := false
	for {
		data, err := d.get(title)
		if err != nil {
			// A title that never resolved is a plain not-found error. If the
			// session existed on an earlier poll and then vanished, it was killed
			// or removed out from under us — report that distinctly instead of a
			// bare "not found" so the operator knows their session is gone.
			if errors.Is(err, errTitleNotFound) && seen {
				return nil, fmt.Errorf("session %q disappeared while watching (it was killed or removed)", title)
			}
			return nil, err
		}
		seen = true

		if detail, ok := unreachableDetail(*data); ok {
			return data, fmt.Errorf("session %q is unreachable: %s", title, detail)
		}

		outcome, reason := classifyWatch(data)
		unobserved := d.fromDisk != nil && d.fromDisk()
		switch {
		case outcome == watchTerminal:
			return data, fmt.Errorf("session %q will not become ready: %s", title, reason)
		case unobserved:
			// No daemon answered: a stored idle may be a session that went
			// back to work, or one that was working when the daemon died. Keep
			// waiting; a daemon that comes back answers the next poll.
			if !noticed {
				noticed = true
				if d.notice != nil {
					d.notice(daemonDownNotice(title, data))
				} else {
					fmt.Fprintln(os.Stderr, daemonDownNotice(title, data))
				}
			}
		case outcome == watchReady:
			return data, nil
		}
		// Once per spell: a daemon that answers ends it.
		noticed = noticed && unobserved

		// Still pending. Give up once the window has elapsed rather than blocking
		// forever, reporting the state it was stuck in.
		if d.timeout > 0 && !d.now().Before(start.Add(d.timeout)) {
			state := describeWatchState(data)
			if unobserved {
				state = "unconfirmed: the af daemon is not running; last recorded " + state
			}
			return data, fmt.Errorf("timed out after %s waiting for session %q to become idle (still %s)",
				d.timeout, title, state)
		}
		// Never sleep past the deadline. --interval and --timeout are validated
		// independently, so `--timeout 5s --interval 1h` is accepted — and an
		// unconditional sleep would poll once, block for an hour, and then report a
		// five-second timeout, making the advertised bound a fiction.
		wait := d.interval
		if d.timeout > 0 {
			if remaining := start.Add(d.timeout).Sub(d.now()); remaining < wait {
				wait = remaining
			}
		}
		d.sleep(wait)
	}
}

// describeWatchState renders a short human label for the session's current
// (non-ready) state, used in the timeout message.
func describeWatchState(d *session.InstanceData) string {
	switch d.InFlightOp {
	case session.OpCreating:
		return "being created"
	case session.OpKilling:
		return "being killed"
	case session.OpArchiving:
		return "being archived"
	case session.OpRestoring:
		return "being restored"
	case session.OpReplacing:
		// An agent handoff (#2013) between its outgoing and incoming runtime — a
		// distinct pending op (session/activity.go classifies it as such), not the
		// generic "working" the liveness fallback below would otherwise report (#2530).
		return "being replaced"
	case session.OpRespawning:
		// A limit resume re-spawning the runtime (#2997). Named rather than left to
		// the liveness fallback for the same reason as OpReplacing above: it is a
		// distinct pending op, and "blocked on a usage limit" would describe the
		// state the resume is in the middle of leaving.
		return "being respawned"
	case session.OpMoving:
		return "being moved to another backend"
	}
	// An operation this build has no name for, from a newer daemon. ClassifyActivity
	// holds such a record pending (#3450), so a skewed pair can now reach this
	// timeout — and the liveness fallback below would describe it as "working" or
	// "not idle", hiding the one fact that explains the wait and names its fix. The
	// wording matches classifyWatchStop's unknown-state reason so an operator meets
	// the same sentence whichever watch surface they are on. Diagnostic only: the
	// classification is already correct, and this text changes nothing watch DOES.
	if d.InFlightOp != session.OpNone {
		return "in an operation a newer daemon understands and this af build does not — upgrade af to read it"
	}
	switch d.Liveness {
	case session.LiveRunning:
		return "working"
	case session.LiveLimitReached:
		return "blocked on a usage limit"
	}
	// Fall back to the composed legacy status for pre-#1195 records.
	if d.Status == session.Running {
		return "working"
	}
	return "not idle"
}

// validateWatchFlags rejects nonsensical --interval/--timeout values with an
// actionable message (public CLI standard). The duration parser accepts negative
// durations, so guard them here: a negative interval is meaningless, and a
// negative timeout would otherwise slip past the `timeout > 0` check in
// watchForReady and silently wait forever (only 0 means "wait forever").
func validateWatchFlags(interval, timeout time.Duration) error {
	if interval <= 0 {
		return fmt.Errorf("--interval must be positive, got %s", interval)
	}
	if timeout < 0 {
		return fmt.Errorf("--timeout cannot be negative, got %s (use 0 to wait forever)", timeout)
	}
	return nil
}

// getSessionByTitleInScope resolves a single session by title, honoring --repo
// scoping (unlike the all-repo `sessions get`). An empty repoID preserves the
// all-repo lookup; a non-empty one confines the lookup to that repo so a
// same-titled session in a different repo is never watched by mistake. It
// prefers the daemon's live snapshot, consults the repo's disk file on a
// snapshot miss (a persisted row can lag the snapshot's projection, #6882),
// and falls back to a scoped disk scan when no daemon is reachable, mirroring
// getSessionByTitle (#1029 PR 2).
//
// The second return is getSessionByTitle's ambiguity-widening notice, passed
// through unchanged; a scoped lookup never runs that check (a single repo
// cannot be cross-project ambiguous), so it always returns empty.
//
// When the daemon dropped THIS repo at startup due to a corrupted instances.json
// (#603), a miss refuses naming the repo rather than reporting a clean
// not-found, mirroring the scoped disk path (loadRepoInstanceData's parse-error
// refusal) — a session hidden behind the corrupted file is not reported absent.
func getSessionByTitleInScope(repoID, title string) (*session.InstanceData, string, error) {
	data, notice, _, err := lookupSessionByTitleInScope(repoID, title)
	return data, notice, err
}

// lookupSessionByTitleInScope is getSessionByTitleInScope that also reports
// whether the record came from the on-disk fallback taken when no daemon
// answered (see lookupSessionByTitle).
func lookupSessionByTitleInScope(repoID, title string) (*session.InstanceData, string, bool, error) {
	if repoID == "" {
		return lookupSessionByTitle(title)
	}
	data, skipped, fallBack, err := snapshotRead(daemon.SnapshotRequest{RepoID: repoID})
	if err == nil {
		for i := range data {
			if data[i].Title == title {
				return &data[i], "", false, nil
			}
		}
		// Miss within the scope. The daemon reports only this repo's drop
		// (SkippedRepos is scoped to RepoID), so a non-empty set means THIS repo
		// was dropped at startup and may be hiding the title.
		if len(skipped) > 0 {
			return nil, "", false, skippedReposError(skipped)
		}
		// A persisted row can be absent from the snapshot while refresh or
		// materialization is still catching up (#6882): check the repo's disk
		// file before claiming the scope does not hold the title, mirroring the
		// daemon's own scoped resolver (findInstanceDataByTitle) and the
		// unscoped union in getSessionByTitle. A remote's disk is not local, so
		// its snapshot miss is the whole answer.
		if !apiclient.IsRemoteTarget() {
			disk, derr := diskListSessions(repoID)
			if derr != nil {
				// The file could not be read or parsed — it may be hiding the
				// title, so the miss is not clean (mirrors the disk-fallback
				// branch below, which returns the same error).
				return nil, "", false, derr
			}
			for i := range disk {
				if disk[i].Title == title {
					view := unconfirmedLiveProjection(disk[i])
					return &view, "", false, nil
				}
			}
		}
		return nil, "", false, fmt.Errorf("session %q %w", title, errTitleNotFound)
	}
	// Remote target: no local disk fallback; surface the daemon error (e.g. a
	// 401 from a bad token) instead of masking it as "instance not found" via a
	// same-machine disk scan (#1679).
	if !fallBack {
		return nil, "", false, err
	}
	data, err = diskListSessions(repoID)
	if err != nil {
		return nil, "", false, err
	}
	for i := range data {
		if data[i].Title == title {
			return &data[i], "", true, nil
		}
	}
	return nil, "", false, fmt.Errorf("session %q %w", title, errTitleNotFound)
}

var sessionsWatchCmd = &cobra.Command{
	Use:   "watch [title]",
	Short: "Wait for idle, or a fleet stop-state change or disappearance",
	Long: `Watch a session and exit 0 when its agent is idle and awaiting input.
Idle does not mean the work is complete.

Polls the daemon's snapshot (the same read path as 'af sessions get') every
--interval (default 2s). Exits non-zero if the session reaches a terminal state
it can't leave on its own (lost, dead, or archived), if it disappears (killed),
if af has confirmed it unreachable (it carries unreachable.since and an
unreachable_confirmed_at no earlier than that: its agent-server stopped
answering past the daemon's retries, so it cannot report idle until it answers
again; a lost, dead or archived row reports that state instead), or if --timeout elapses first (default 30m). A session that is still working, a
usage-limit block that auto-resumes, or a create/archive/restore in progress all
keep the watch waiting.

By default prints a concise line on transition; with --json emits the final
session record. Honors --repo to scope the title lookup to one repository.

If no af daemon answers, watch reads the sessions' on-disk records instead. Those
hold the last status the daemon wrote, and nothing is observing the sessions, so
watch never reports idle from them. The single-title form keeps waiting and
says so once on stderr; when the daemon comes back the watch goes on as usual.
A lost, dead or archived record still ends it. The fleet form does not report
idle sessions while it reads from disk.

With NO title (or --all) it watches every session in scope and returns on the
first stop-state change or disappearance, printing which session and why. It is edge-triggered: the
first poll establishes a baseline and reports nothing, so a session that was
already idle before you called does not fire. Pass --include-current to report
those too, for a driver that wants a starting snapshot; that snapshot omits
archived sessions, which are inert by construction and cannot change on their own
(a session archived WHILE you watch is still reported).

Each reported session carries a reason a driver can act on: idle, usage-limited
(af resumes it automatically — do not prompt it), lost, dead, archived, killed,
gone, unreachable (af confirmed an outage, on the same condition that ends the
single-title form; reported again only after the session answers and stops
anew), or unknown. "idle" covers both "finished its work" and "waiting on input":
af records both as the same state and does not distinguish them, so neither does
this. A session af cannot classify reports "unknown" and is never reported as
idle, because an idle report tells a driver to act.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()

		if err := validateWatchFlags(watchIntervalFlag, watchTimeoutFlag); err != nil {
			return jsonError(err)
		}
		if len(args) == 0 || watchAllFlag {
			if len(args) == 1 && watchAllFlag {
				return jsonError(fmt.Errorf("--all watches every session, so it cannot be combined with the title %q", args[0]))
			}
			return runFleetWatch()
		}
		if watchIncludeCurrentFlag {
			return jsonError(fmt.Errorf("--include-current applies to the fleet form; a single-title watch already reports the session's current state"))
		}

		title := args[0]

		// Snapshot-based read (getSessionByTitleInScope -> snapshotRead): it
		// follows --daemon-url to the remote, so the client's cwd must not scope it.
		scope, err := resolveLookupScope()
		if err != nil {
			return jsonError(err)
		}

		fromDisk := false
		data, err := watchForReady(watchDeps{
			// The ambiguity-widening notice is discarded here on purpose: #3511
			// closed this hole for `sessions get`'s payload, not `watch`'s — an
			// unscoped watch re-resolves the title every poll (up to ~900 times at
			// the default timeout), and folding a per-poll notice into a single
			// final JSON record needs its own design, not a drive-by here.
			get: func(t string) (*session.InstanceData, error) {
				data, _, disk, err := lookupSessionByTitleInScope(scope.RepoID, t)
				fromDisk = disk
				return data, err
			},
			fromDisk: func() bool { return fromDisk },
			interval: watchIntervalFlag,
			timeout:  watchTimeoutFlag,
			now:      time.Now,
			sleep:    time.Sleep,
		}, title)
		if err != nil {
			// After watchForReady's own classification, so a session that
			// resolved and then vanished keeps its "disappeared" wording.
			return jsonError(scope.nameMiss(title, err))
		}

		if envelopeOutput {
			return jsonOut(data)
		}
		fmt.Printf("session %q is idle · awaiting input\n", title)
		return nil
	},
}
