package tmux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/cmd"
	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/log"
)

// ExistsOrUnknown reports session existence as a deliberately LOSSY bool: it
// returns true for "the session exists OR tmux could not be reached (a wedged /
// timed-out has-session)", and false ONLY for "definitively absent" — tmux
// answered and said no such session. A wedged has-session is laundered into true
// here (via sessionExists), the conservative lie a bool is forced to tell.
//
// The name states the lie so it is visible at every call site. Contract:
//
//   - A caller MAY act on !ExistsOrUnknown() ("definitively gone"): classify a
//     failed command as ErrSessionGone, or skip the idempotent teardown of an
//     already-absent session. A wedged server reads as "exists", so these callers
//     never falsely tear down or abandon a session that is merely slow — the safe
//     direction, and the reason this form is kept.
//   - A caller MUST NOT read a bare true as proof of life: "true" folds in "I
//     could not tell". Any site that treats existence as EVIDENCE or as a POSITIVE
//     gate must call ProbeSession() and handle !known explicitly (#1917/#1962).
func (t *TmuxSession) ExistsOrUnknown() bool {
	return sessionExists(t.cmdExec, t.sanitizedName)
}

// sessionExists reports whether a tmux session with the exact name `name`
// currently exists. Shared by ExistsOrUnknown and the receiver-less
// CleanupSessions path so both probe identically.
//
// Bounded by tmuxCommandTimeout (#1917): has-session against a wedged server
// parks forever, and this probe is the fallback on nearly every tmux error path
// in the package — including Close's, on the daemon's undeletable-session
// teardown.
//
// A tripped deadline reports TRUE (exists). The bool cannot express "unknown",
// so the answer has to be the one that is safe to be wrong about, and every
// caller that acts destructively acts on FALSE: Close reaps the session's
// process trees, and io.go/clientless.go raise ErrSessionGone, which the daemon
// reads as a confirmed death. A false "gone" against a server that is merely
// wedged would SIGKILL a live agent's process tree and tear down a session that
// is still running — the exact mistake tmuxTimeoutContext exists to prevent. A
// false "exists" only costs a best-effort skip, so it is the conservative lie.
//
// Callers that must not paper over the difference do not use this probe at all:
// they check ctx.Err() on their own bounded command and skip it entirely (see
// tmuxTimeoutContext, and Close's kill-session timeout branch).
//
// A non-timeout failure — the usual `has-session` exit 1 for "no such session",
// or any other tmux error — still reports false, preserving the pre-#1917
// conflation callers already relied on.
func sessionExists(cmdExec cmd.Executor, name string) bool {
	existsOrUnknown, _ := sessionExistsReportingAnswer(cmdExec, name)
	return existsOrUnknown
}

// sessionExistsReportingAnswer is sessionExists for a caller that branches on
// the lossy bool but must not treat its true as proof of life: answered is false
// when that true is the timeout's conservative lie. RestoreWithResult needs both
// — it rebinds on either true, but only an answered one is evidence that a live
// session stands behind the name (#4473).
func sessionExistsReportingAnswer(cmdExec cmd.Executor, name string) (existsOrUnknown, answered bool) {
	exists, known := probeSession(cmdExec, name)
	if !known {
		log.WarningLog.Printf("tmux has-session for %s timed out after %s; the server is wedged, so "+
			"reporting the session as still present rather than risk a false teardown", name, tmuxCommandTimeout)
		return true, false
	}
	return exists, true
}

// ProbeSession reports whether this session exists AND whether tmux actually
// ANSWERED — the tri-state a bool cannot express (#1917 round 8).
//
// ExistsOrUnknown has to pick yes or no, so a timed-out probe becomes "yes": the
// conservative lie, safe for the read-only callers that only ever act on "no". But
// it launders UNKNOWN into AFFIRMATIVE at the bottom of the stack, and every caller
// above is then downstream of a lie it cannot detect — which is how a wedged tmux
// server came to be reported as a live agent, and how a liveness counter built on
// affirmative evidence got fooled anyway. Callers that treat "alive" as EVIDENCE
// must take this form; callers that merely need a bool keep the lie, knowingly.
//
// It is Start's pre-spawn gate — socket-ENOENT is plain absence. Existing-
// session callers use ProbeSessionLiveness or Restore's probeRestore instead
// (see probeKind).
func (t *TmuxSession) ProbeSession() (exists bool, known bool) {
	return probeSession(t.cmdExec, t.sanitizedName)
}

// probeSessionWithin is ProbeSession bounded by a caller's own REMAINING budget
// rather than the flat tmuxCommandTimeout (#2099 poll-loop class).
//
// Start's readiness poll carries its own 2s deadline, and the only code that
// decides to give up on it — the loop's `select { case <-timeout: ... }` — runs
// AFTER the synchronous probe returns. Bounding the probe at the flat
// tmuxCommandTimeout (10s) would let one wedged has-session hold the goroutine
// for the whole 10s: the give-up case stays unreachable past the poll's own 2s
// deadline, so the poll overshoots its budget 5x. Bounding each probe by what is
// LEFT of the budget is what makes that deadline actually fire on time. Mirrors
// capturePaneForDeliveryWithin, which exists for the same reason.
func (t *TmuxSession) probeSessionWithin(budget time.Duration) (exists bool, known bool) {
	ctx, cancel := tmuxTimeoutContextWithin(budget)
	defer cancel()
	return probeSessionContext(ctx, t.cmdExec, t.sanitizedName)
}

// ProbeSessionStrict reports whether this session exists with the same
// three-valued contract as SessionHomeMarker: (true, true, nil) when the session
// exists, (false, true, nil) when tmux positively reported it absent, and
// (false, false, non-nil error) for any other outcome — timeout OR a non-timeout
// failure that did not carry tmux's "can't find session" diagnostic. Unlike
// ProbeSession, a socket-policy failure or transient wrapper error is not
// collapsed into confirmed absence, so only a positively confirmed absence
// permits the caller to proceed safely.
func (t *TmuxSession) ProbeSessionStrict() (exists bool, known bool, err error) {
	return probeSessionStrict(t.cmdExec, t.sanitizedName)
}

// probeSession is sessionExists WITHOUT the lossy collapse: it reports whether
// the session exists AND whether tmux actually answered.
//
// The two-value form exists because the collapse above, while safe for the
// probe's many read-only callers, silently destroyed information for the one
// caller that tears sessions down: Close asked "does it still exist?", got back
// a `true` synthesized from a TIMEOUT, and reported an ordinary kill failure —
// so its caller deleted the workspace with the session's fate unknown (#1917).
// A caller that acts on the answer takes this form and handles !known; a caller
// that only reads takes the bool and gets the conservative lie.
func probeSession(cmdExec cmd.Executor, name string) (exists bool, known bool) {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	return probeSessionContext(ctx, cmdExec, name)
}

// probeSessionContext is the shared body of probeSession and the budget-bounded
// probeSessionWithin: one bounded has-session reported as the (exists, known)
// tri-state. A nil err means tmux answered "exists"; a non-nil err with a tripped
// ctx means the probe did not answer (timeout); any other non-nil err is tmux
// answering with a non-"exists" result, which this probe has always conflated
// with absence.
func probeSessionContext(ctx context.Context, cmdExec cmd.Executor, name string) (exists bool, known bool) {
	// Using "-t name" does a prefix match, which is wrong. `-t=` does an exact match.
	err := runTmuxBoundedWith(ctx, cmdExec, "has-session", fmt.Sprintf("-t=%s", name))
	if err == nil {
		return true, true
	}
	if ctx.Err() != nil {
		return false, false
	}
	// tmux answered: the usual `has-session` exit 1 for "no such session", or any
	// other error, which this probe has always conflated with absence.
	return false, true
}

// recoveryWindowObserver is notified when a vanished-session recovery's bounded
// GRACE WAIT opens and closes. Production leaves it nil, so this costs one nil
// check per wait.
//
// It exists because concurrency here can only be inferred from the OUTSIDE by
// timing the whole sweep, and that inference makes the machine the judge. The
// concurrent floor is two grace waits; three sessions' real tmux and /proc work
// sits on top of it, so on a loaded runner a perfectly concurrent
// implementation blows any bound tight enough to also catch a serial one — the
// #3439 flake class, measured failing 8 runs out of 8 at load 75. Overlapping
// waits ARE the property, so the regression observes them directly instead
// (see TestCleanupSessionsRecoversVanishedSessionsConcurrently).
//
// It brackets the WAIT rather than the worker goroutine on purpose. Launching
// the workers together is not the property: a recovery that serialized its
// grace waits behind a shared mutex or semaphore would still let every worker
// start, so an observer at the top of the goroutine would record full overlap
// while reset latency grew by a grace period per session again — the very
// regression this test exists to catch.
var recoveryWindowObserver func(match string, entered bool)

// observeOrphanAncestryObserved is observeOrphanAncestry with the bounded grace
// wait bracketed for recoveryWindowObserver.
func observeOrphanAncestryObserved(captured []proctree.Process, match string, wait time.Duration) ([]proctree.Process, error) {
	if observer := recoveryWindowObserver; observer != nil {
		observer(match, true)
		defer observer(match, false)
	}
	return observeOrphanAncestry(captured, match, wait)
}

// probeSessionStrict is the non-lossy existence probe for CleanupSessions'
// ownership gate. Unlike probeSession, it does not treat every non-timeout
// execution failure as absence: only tmux's ordinary exit 1 paired with its
// exact "can't find session" diagnostic is a determinate answer. Any other
// failure remains unknown and cannot authorize reset to continue to worktree
// deletion.
func probeSessionStrict(cmdExec cmd.Executor, name string) (exists bool, known bool, err error) {
	exists, known, err = probeSessionStrictOnce(cmdExec, name)
	if known || exists {
		return exists, known, err
	}
	// The one re-probe that can change an "unknown" answer: classification
	// already asked the live same-uid server bound to an unlinked socket to
	// reclaim it (tmuxSocketClaimed, via NoServerRunning). If the socket path
	// reappeared, a server owns it and is reachable now — ask it directly
	// rather than reporting unknown for a server that just proved it is alive.
	// A socket that stayed absent is either proved unclaimed (handled inside)
	// or still ambiguous because some server could not be signaled or
	// resolved; re-asking changes nothing in the second case.
	diagnostic, exitOne := tmuxExitOneDiagnostic(err)
	if !exitOne || classifyNoServerDiagnostic(diagnostic) != socketAbsent {
		return exists, known, err
	}
	if socket := absentTmuxSocketPath(diagnostic); socket == "" {
		return exists, known, err
	} else if _, statErr := os.Stat(socket); statErr != nil {
		return exists, known, err
	}
	// The socket file reappeared between the failed probe and now. Let the
	// server finish bind+listen before asking — a client that lands inside
	// that gap reads ECONNREFUSED and would classify a live server as absent.
	time.Sleep(25 * time.Millisecond)
	return probeSessionStrictOnce(cmdExec, name)
}

func probeSessionStrictOnce(cmdExec cmd.Executor, name string) (exists bool, known bool, err error) {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	_, err = outputTmuxBoundedWith(ctx, cmdExec, "has-session", fmt.Sprintf("-t=%s", name))
	if err == nil {
		return true, true, nil
	}
	if ctx.Err() != nil {
		return false, false, fmt.Errorf("%w: has-session %s after %s", ErrTmuxTimeout, name, tmuxCommandTimeout)
	}
	if tmuxProvedSessionAbsent(cmdExec, err, name, "") {
		return false, true, nil
	}
	// Name what tmux actually said. An (*exec.ExitError).Error() is only "exit
	// status 1", and a refusal reported with that alone cost #3469 a diagnosis
	// round trip: the message could not distinguish the answer this probe now
	// classifies from the ones it still cannot.
	return false, false, fmt.Errorf("has-session for %s did not return a usable answer%s: %w",
		name, tmuxDiagnosticSuffix(err), err)
}

// tmuxDiagnosticSuffix renders CommandDiagnostic as a parenthesized clause for
// an error message, or "" when there is nothing to render.
func tmuxDiagnosticSuffix(err error) string {
	diagnostic := CommandDiagnostic(err)
	if diagnostic == "" {
		return ""
	}
	return " (" + diagnostic + ")"
}

// ExactTarget builds an exact-match `-t` target spec for the named session.
// It is the canonical spelling every af-built tmux target derives from —
// packages outside session/tmux must use it rather than open-coding the `=`
// prefix, so the exact-match convention cannot silently drift (#1195).
//
// tmux resolves a bare `-t name` by exact match first and then PREFIX match, so
// once an agent session dies a bare target silently resolves to a surviving
// sibling — e.g. the shell tab `<name>__shell` of which `<name>` is an exact
// prefix. Capturing or sending to that sibling masks the dead agent and skips
// the liveness check (#1006).
//
// The leading `=` forces an exact session match. The trailing `:` is required
// for the pane-target commands (capture-pane, send-keys, set-option): without
// it tmux parses `=name` as a bare pane spec and reports "can't find pane:
// =name" even when the session exists. Appending the (empty) window component
// makes tmux parse `=name` as the session and resolve to its active pane. The
// session-target commands (kill-session, attach-session) accept the same form,
// so every action command shares one exact-match spelling.
func ExactTarget(name string) string {
	return fmt.Sprintf("=%s:", name)
}

// ExactSessionTarget builds the exact-match session-target spelling `=name`:
// the same `=`-prefixed guarantee as ExactTarget without resolving to the
// session's active pane. Session-target commands (has-session, kill-session,
// attach-session) and the manual-remedy commands af suggests to the operator
// use it. Pane-target commands must use ExactTarget instead — tmux parses a
// bare `=name` there as a pane spec and reports "can't find pane: =name".
func ExactSessionTarget(name string) string {
	return "=" + name
}

// CleanupSessions kills every af_-prefixed tmux session owned by THIS
// agent-factory home, ownership proven by the AF_HOME session-environment
// marker stamped at creation (#1120). Sessions carrying another home's marker
// (a second install, a test's sandbox home) and sessions with no marker at
// all (pre-marker builds, tmux <3.2) are skipped and logged: killing a
// session this home cannot prove it owns is worse than leaving it, and a
// test sweep that escapes onto the developer's real server must be a no-op
// (#1122). `af doctor` lists unowned af_ sessions with a manual kill command.
func CleanupSessions(cmdExec cmd.Executor) error {
	// First try to list sessions. Bounded by tmuxCommandTimeout (#2099): this is
	// the first tmux command of the sweep, and `af reset` runs the sweep
	// synchronously in a short-lived CLI process, so an unbounded stall here is a
	// user-visible hang with no way out but ^C.
	listCtx, listCancel := tmuxTimeoutContext()
	output, err := outputTmuxBoundedWith(listCtx, cmdExec, "ls")
	listTimedOut := listCtx.Err() != nil
	listCancel()

	// The listing has THREE outcomes and they must never collapse into two
	// (#2870). `af reset` calls this before it deletes worktrees, prunes
	// branches, and erases records, so "there are no sessions" is a licence to
	// destroy — and it may only be issued when tmux actually ANSWERED:
	//
	//   listed, and here they are  -> err == nil, fall through and sweep them.
	//   listed, and there are none -> a definitive no-server diagnostic (or an
	//                                 empty successful listing); return nil.
	//   could not list             -> abort. Fail CLOSED, with the underlying
	//                                 error: a warning here is not a safeguard,
	//                                 because by the time it is read the
	//                                 worktree is gone.
	//
	// This is the same rule the storage half of the reset already follows — an
	// unreadable instances.json is preserved rather than treated as an empty
	// repo (#868/#869) — applied to the one read that was still collapsing
	// "I could not tell" into "nothing is there".
	if err != nil {
		if listTimedOut {
			// A wedged server has told us NOTHING about what is running, so the
			// sweep must abort rather than proceed on an empty list — an empty
			// list here would silently read as "nothing to clean up" and report
			// success for a reset that swept nothing.
			return fmt.Errorf("%w: tmux ls after %s", ErrTmuxTimeout, tmuxCommandTimeout)
		}
		if NoServerRunning(err) {
			return nil // tmux answered: no server on this socket, so no sessions
		}
		// Name what was unreadable AND what was therefore not done. tmux writes
		// its reason to stderr, which the bare error swallows — `exit status 1`
		// on its own gives the user nothing to act on.
		//
		// The socket-absent case gets its own sentence, because otherwise the
		// message reads like a contradiction: tmux said the socket is missing,
		// yet af refuses as if the state were unknown. It IS unknown, and the
		// reason is not guessable from the diagnostic (#2875).
		if diagnostic, exitOne := tmuxExitOneDiagnostic(err); exitOne &&
			classifyNoServerDiagnostic(diagnostic) == socketAbsent {
			// Name only who could still own the socket: a server bound to some
			// other socket was ruled out, and signalling it recovers nothing.
			// Only identified servers are offered a signal (#7541).
			socketPath := absentTmuxSocketPath(diagnostic)
			servers, boundUnidentified, unidentified, unattributed, unsettled := possibleSocketOwners(socketPath)
			owners := describeSocketOwners(servers, boundUnidentified, unidentified, unattributed)
			advice := recreateSocketAdvice(servers, boundUnidentified, unidentified, unattributed)
			if unsettled.count > 0 {
				owners = withUnsettledSocketTables(owners, unsettled, servers, boundUnidentified, unidentified, unattributed)
				advice += ". " + unsettledSocketTablesAdvice(unsettled)
			}
			if dir := missingSocketDir(socketPath); dir != "" {
				// The uncertainty a signal cannot clear: a deleted directory
				// is what leaves the comparison undecidable (#7647). Naming
				// the discharge is not enough — the deleted component may
				// have been a link to a live server's dir (#7562), so the
				// clause names the check that makes recreating it safe.
				advice += ". " + deletedSocketDirAdvice(dir, servers, boundUnidentified, unidentified, unattributed)
			}
			return fmt.Errorf("could not list tmux sessions%s, but %s. A server whose socket is removed "+
				"(a /tmp cleaner will do it) keeps running with its sessions alive, so the missing socket "+
				"does not prove there are none. Refusing to sweep: no tmux session was killed. %s: %w",
				tmuxDiagnosticSuffix(err), owners,
				advice, err)
		}
		return fmt.Errorf("could not list tmux sessions%s; refusing to sweep with the session set "+
			"unknown — no tmux session was killed: %w", tmuxDiagnosticSuffix(err), err)
	}

	// Anchor to start-of-line so `af_` embedded in a non-agent session name
	// (e.g. `my_af_project:`) is never matched and killed (#613).
	re := regexp.MustCompile(fmt.Sprintf(`(?m)^%s[^:]*:`, regexp.QuoteMeta(TmuxPrefix)))
	prefixed := re.FindAllString(string(output), -1)
	for i, match := range prefixed {
		prefixed[i] = match[:strings.Index(match, ":")]
	}
	// Capture every listed session's verified pane process tree before marker
	// lookup. If the session vanishes during that lookup, tmux can no longer
	// recover its pane ancestry; this is the last authoritative opportunity to
	// bind any detached helper to the session. Capture errors are retained for
	// the vanished-session branch; a live owned session is captured again just
	// before kill, and a foreign session's unreadable panes never block this
	// home's sweep.
	preMarkerProcesses := make(map[string][]proctree.Process, len(prefixed))
	preMarkerCaptureErrs := make(map[string]error, len(prefixed))
	preMarkerPaneSIDs := make(map[string]map[int]bool, len(prefixed))
	preMarkerPrograms := make(map[string]map[int]string, len(prefixed))
	// The server identity each capture carried (#7469): the sweep judges a
	// detached marked carrier against it — provably another server is
	// foreign, refused and named, never signalled.
	preMarkerServers := make(map[string]ServerIdentity, len(prefixed))
	preMarkerGenerations := make(map[string]orphanGenerationSet, len(prefixed))
	for _, match := range prefixed {
		// The pre-marker capture is the sole consumer of the server record
		// — wantServer=true (#7581 item 4): it alone pays the corroborated
		// socket read and the namespace proof.
		preMarkerCapture, captureErr := captureSessionProcessTrees(cmdExec, match, "", true)
		preMarkerProcesses[match], preMarkerCaptureErrs[match] = preMarkerCapture.Procs, captureErr
		preMarkerPaneSIDs[match] = preMarkerCapture.PaneSIDs
		preMarkerPrograms[match] = preMarkerCapture.RecordedPrograms
		preMarkerServers[match] = preMarkerCapture.Server
		// Retain the generation while the captured pane tree is still alive.
		// Waiting until a vanished-session recovery begins may be too late to
		// read its immutable environment, especially when a helper starts after
		// this snapshot and the pane root then exits (#3309 review).
		preMarkerGenerations[match] = orphanGenerations(preMarkerProcesses[match], match)
		if errors.Is(preMarkerCaptureErrs[match], ErrTmuxTimeout) {
			// The server is already known to be wedged. Do not launch the
			// ownership probe against it and pay another full timeout for an
			// answer that still could not authorize deletion.
			return fmt.Errorf("cannot capture tmux session %s processes before ownership lookup; refusing to continue cleanup: %w",
				match, preMarkerCaptureErrs[match])
		}
	}

	// Home-scope the sweep (#1122): the af_ prefix alone does not prove this
	// home owns the session — another install or an escaped test process can
	// see the same server. Only the AF_HOME marker match does.
	ownHome, err := afHomeDir()
	if err != nil {
		return fmt.Errorf("cannot resolve this agent-factory home; refusing to sweep tmux sessions: %w", err)
	}
	matches := make([]string, 0, len(prefixed))
	var unprovenErrs error
	ownHomeUnprovableReported := false
	for _, match := range prefixed {
		home, ok, markerErr := SessionHomeMarker(cmdExec, match)
		if markerErr != nil {
			if errors.Is(markerErr, ErrTmuxTimeout) {
				// The same server is already known to be wedged. A fallback
				// probe would wait on it for another full timeout and still
				// could not turn the ownership result into affirmative state.
				return fmt.Errorf("cannot determine tmux session %s ownership; refusing to continue cleanup: %w", match, markerErr)
			}
			// The session may have disappeared after `tmux ls`. Re-probe the
			// exact name after every non-timeout marker error: only an authoritative
			// has-session absence turns this race into a successful cleanup. Session
			// absence is not process absence: a detached AF_SESSION-marked helper may
			// have survived after tmux lost the pane ancestry used by the normal
			// reaper, so the absent branch performs an ownership-scoped process sweep.
			exists, known, probeErr := probeSessionStrict(cmdExec, match)
			if known && !exists {
				if reapErr := reapVanishedSessionProcessCohort(match, ownHome, preMarkerProcesses[match],
					preMarkerCaptureErrs[match], preMarkerGenerations[match],
					cohortMembership{
						PaneSIDs:         preMarkerPaneSIDs[match],
						RecordedPrograms: preMarkerPrograms[match],
						OwnServer:        preMarkerServers[match],
					}, false); reapErr != nil {
					return fmt.Errorf("tmux session %s vanished during ownership lookup, but its process cleanup is incomplete: %w",
						match, reapErr)
				}
				log.InfoLog.Printf("tmux session %s vanished during ownership lookup; marked orphan process sweep completed", match)
				continue
			}
			if !known {
				return fmt.Errorf("cannot determine tmux session %s ownership or whether it survived; refusing to continue cleanup: %w",
					match, errors.Join(markerErr, probeErr))
			}
			return fmt.Errorf("cannot determine tmux session %s ownership; refusing to continue cleanup: %w", match, markerErr)
		}
		switch {
		case !ok:
			log.InfoLog.Printf("leaving tmux session %s: no AF_HOME ownership marker (pre-marker build or tmux <3.2); kill manually with: %s", match,
				shellsuggest.Command("tmux", "kill-session", "-t", ExactSessionTarget(match)))
		case classifyHomeDir(home, ownHome) == homeForeign:
			log.InfoLog.Printf("leaving tmux session %s: owned by another agent-factory home (%s)", match, home)
		case classifyHomeDir(home, ownHome) != homeSame:
			// Unproven is not "foreign": a relative or unstat-able marker
			// could name THIS home just as easily as another's, so the
			// session is left alone — and it is an ERROR, never "leave it"
			// and return nil. `af reset` takes a nil return as permission
			// to delete worktrees, and a live pane it cannot attribute may
			// still be writing to one (Codex on #7435).
			switch {
			case !filepath.IsAbs(ownHome):
				// The unprovable side is THIS install's own home: af was
				// launched with a relative (or empty) home, so no session's
				// marker can be proven against it. Name that root cause and
				// its fix ONCE — repeating it per session reads as N
				// distinct failures (#7435 R10).
				log.InfoLog.Printf("leaving tmux session %s: this install's own home (%s) is not an absolute path, so its home marker (%s) cannot be proven to name it", match, ownHome, home)
				if !ownHomeUnprovableReported {
					ownHomeUnprovableReported = true
					unprovenErrs = errors.Join(unprovenErrs, fmt.Errorf(
						"this install's own home (%s) is not an absolute path, so no tmux session's ownership can be proven; set AGENT_FACTORY_HOME to an absolute path and retry; refusing cleanup", ownHome))
				}
			default:
				log.InfoLog.Printf("leaving tmux session %s: home marker (%s) ownership cannot be proven", match, home)
				unprovenErrs = errors.Join(unprovenErrs, fmt.Errorf(
					"tmux session %s home marker (%s) ownership cannot be proven; refusing cleanup", match, home))
			}
		default:
			matches = append(matches, match)
		}
	}

	// Capture and immediately close each complete session fence (#1104). A
	// failed capture keeps a confirmed-live or unknown session untouched. A
	// confirmed-absent session queues recovery from both its verified post-marker
	// partial tree and its marker-validated pre-marker snapshot. Recovery waits
	// run only after every complete session has been killed, so a still-live pane
	// cannot launch new work during another session's bounded orphan sweep.
	leakedBySession := make(map[string][]proctree.Process, len(matches))
	protectedBySession := make(map[string]protectedSet, len(matches))
	killed := make([]string, 0, len(matches))
	recoveries := make([]vanishedSessionRecovery, 0, len(matches))
	var incompleteCaptures error
	var killErr error
	for _, match := range matches {
		captured, captureErr := captureSessionProcessTrees(cmdExec, match, "", false)
		leaked := captured.Procs
		// Each match's protection comes from ITS OWN capture's snapshot, taken
		// before that match's kill: a pane process dying on a kill reparents a
		// reaper the pane spawned, and protection decided from a later table —
		// or from an earlier match's — is decided from the wrong tree
		// (Codex on #7433, #7435 item 3).
		protected := reapProtectedSet(captured.Snapshot, leaked, nil)
		if captureErr != nil {
			vanished := errors.Is(captureErr, ErrSessionVanishedBeforeCapture)
			var probeErr error
			if !vanished {
				exists, known, err := probeSessionStrict(cmdExec, match)
				probeErr = err
				vanished = known && !exists
			}
			if !vanished {
				incompleteCaptures = errors.Join(incompleteCaptures,
					fmt.Errorf("cannot capture tmux session %s processes before cleanup: %w",
						match, errors.Join(captureErr, probeErr)))
				continue
			}
			recoveries = append(recoveries, vanishedSessionRecovery{
				match:              match,
				verifiedProcesses:  leaked,
				markerCandidates:   preMarkerProcesses[match],
				markerPaneSIDs:     preMarkerPaneSIDs[match],
				recordedPrograms:   preMarkerPrograms[match],
				ownServer:          preMarkerServers[match],
				markerCaptureError: preMarkerCaptureErrs[match],
				captureError:       captureErr,
				generations:        preMarkerGenerations[match],
			})
			continue
		}

		log.InfoLog.Printf("cleaning up session: %s", match)
		// `=` forces an exact session match so a name extracted from `tmux ls`
		// kills exactly that session and never a prefix-matching sibling (#1006).
		//
		// Bounded by tmuxCommandTimeout (#2099) so one undeletable session cannot
		// wedge the whole sweep.
		killCtx, killCancel := tmuxTimeoutContext()
		killErrRaw := runTmuxBoundedWith(killCtx, cmdExec, "kill-session", "-t", ExactTarget(match))
		killTimedOut := killCtx.Err() != nil
		killCancel()
		if killErrRaw != nil {
			if killTimedOut {
				// Do NOT fall back to the sessionExists probe on a tripped
				// deadline: it spawns another tmux command against the same
				// wedged server and would hang identically, buying nothing (see
				// tmuxTimeoutContext). Report the wedge and stop.
				killErr = errors.Join(killErr,
					fmt.Errorf("%w: kill-session %s after %s", ErrTmuxTimeout, match, tmuxCommandTimeout))
				break
			}
			// Idempotent teardown (#967): a session can vanish between the
			// `tmux ls` above and this kill (TOCTOU). A gone session is the
			// goal of cleanup, but only an authoritative absence may turn the
			// kill error into success. A failed re-probe leaves teardown unknown
			// and must stop before process trees are reaped.
			exists, known, probeErr := probeSessionStrict(cmdExec, match)
			if !known {
				killErr = errors.Join(killErr,
					fmt.Errorf("failed to kill tmux session %s and cannot determine whether it survived: %w",
						match, errors.Join(killErrRaw, probeErr)))
				continue
			}
			if exists {
				killErr = errors.Join(killErr, fmt.Errorf("failed to kill tmux session %s: %v", match, killErrRaw))
				continue
			}
		}
		leakedBySession[match] = leaked
		protectedBySession[match] = protected
		killed = append(killed, match)
	}

	// Sweep requested kills and vanished-session recoveries concurrently: their
	// grace waits overlap, while this short-lived reset process still blocks
	// until every sweep has finished.
	var wg sync.WaitGroup
	processSweepErrs := make(chan error, len(killed)+len(recoveries))
	for _, match := range killed {
		leaked := leakedBySession[match]
		if len(leaked) == 0 {
			continue
		}
		wg.Add(1)
		go func(match string, leaked []proctree.Process, protected protectedSet) {
			defer wg.Done()
			// These sessions were just killed BY this sweep, on request: their
			// processes are being destroyed with them, not caught escaping (#2765).
			//
			// The RETURN VALUE is the verdict, not a detail (#3414). A bounded
			// escalation is allowed to lose, and what it hands back is the set that
			// was still alive after SIGKILL. Dropping it converted an unconfirmed
			// teardown into a confirmed one, and `af reset` deletes these sessions'
			// worktrees as its very next step — so a survivor still writing into one
			// had its directory removed underneath it, silently. Same rule as
			// CloseAndWaitForPaneExit, which already refuses on this exact signal.
			if remaining := reapOnRequestProcesses(reapOnRequest, match, leaked,
				reapGraceWait, reapTermWait, protected, nil); len(remaining) > 0 {
				processSweepErrs <- survivingProcessesError(match, remaining, protected)
			}
		}(match, leaked, protectedBySession[match])
	}
	for _, recovery := range recoveries {
		wg.Add(1)
		go func(recovery vanishedSessionRecovery) {
			defer wg.Done()
			if reapErr := recoverVanishedSessionProcesses(recovery, ownHome); reapErr != nil {
				processSweepErrs <- fmt.Errorf("tmux session %s vanished during process capture, but its process cleanup is incomplete: %w",
					recovery.match, errors.Join(recovery.captureError, reapErr))
				return
			}
			log.InfoLog.Printf("tmux session %s vanished during process capture; orphan process sweep completed", recovery.match)
		}(recovery)
	}
	wg.Wait()
	close(processSweepErrs)
	var processSweepErr error
	for sweepErr := range processSweepErrs {
		processSweepErr = errors.Join(processSweepErr, sweepErr)
	}
	var captureRefusal error
	if incompleteCaptures != nil {
		captureRefusal = fmt.Errorf("refusing to kill incompletely captured tmux sessions: %w", incompleteCaptures)
	}
	return errors.Join(killErr, captureRefusal, processSweepErr, unprovenErrs)
}

// survivingProcessesError reports processes that outlived the bounded on-request
// teardown of a session this sweep killed.
//
// It names the PIDs and the session, because aborting a reset is only
// actionable if the user is told what to go look at: the caller (`af reset`)
// stops before deleting anything and prints "Nothing was removed", so this
// message is the entire explanation of why.
func survivingProcessesError(match string, remaining []proctree.Process, protected protectedSet) error {
	return fmt.Errorf("tmux session %s was killed but its processes %s are still alive after bounded teardown"+
		" — they may still be writing to its worktree, which `af reset` deletes next.%s"+
		" Stop them and re-run; inspect them with: %s",
		match, processPIDList(remaining),
		unverifiedDaemonSurvivorClause(remaining, protected),
		shellsuggest.Command("ps", "-o", "pid,ppid,args", "-p", strings.Join(processPIDs(remaining), ",")))
}

// reapOnRequestProcesses is the on-request reaper CleanupSessions runs for each
// session it killed, behind a package var so a test can force the one outcome it
// cannot manufacture portably: a process that survives SIGKILL. Only a D-state
// sleeper or a process this uid may not signal reaches that state, and neither is
// something a test can conjure on demand — proctree treats a zombie as gone, so
// the usual trick does not produce one either. Production always runs
// reapSessionProcesses.
var reapOnRequestProcesses = reapSessionProcesses

type vanishedSessionRecovery struct {
	match             string
	verifiedProcesses []proctree.Process
	markerCandidates  []proctree.Process
	markerPaneSIDs    map[int]bool
	recordedPrograms  map[int]string
	// ownServer is the tmux-server identity the marker capture read from
	// the session's pane rows (#7469) — the record the sweep attributes a
	// detached carrier against.
	ownServer          ServerIdentity
	markerCaptureError error
	captureError       error
	generations        orphanGenerationSet
}

func recoverVanishedSessionProcesses(recovery vanishedSessionRecovery, ownHome string) error {
	// The tmux name is not a session-incarnation identity: another home can
	// reuse it after the ownership read and before this partial capture. Feed
	// both evidence sets through the immutable AF_SESSION/AF_HOME boundary;
	// refreshOrphanCandidates deduplicates them by process identity on every
	// recovery pass and follows descendants that appear during bounded teardown.
	candidates := make([]proctree.Process, 0, len(recovery.markerCandidates)+len(recovery.verifiedProcesses))
	candidates = append(candidates, recovery.markerCandidates...)
	candidates = append(candidates, recovery.verifiedProcesses...)
	// false: this is the background CleanupSessions sweep, which holds no
	// exclusive claim on any one session's lifecycle — see reapVanishedSessionProcesses.
	return reapVanishedSessionProcessCohort(recovery.match, ownHome, candidates,
		recovery.markerCaptureError, recovery.generations,
		cohortMembership{
			PaneSIDs:         recovery.markerPaneSIDs,
			RecordedPrograms: recovery.recordedPrograms,
			OwnServer:        recovery.ownServer,
		}, false)
}

// reapVanishedSessionProcesses answers "did anything this session spawned
// outlive it?" WITHOUT asking tmux, and acts on the answer rather than merely
// reporting it.
//
// trustLiveGeneration (#3413) lets a caller that holds this session's exclusive
// lifecycle lock for its ENTIRE sweep — archive and kill, via
// closeTabForDestructiveTeardown; see Instance.KillTrustingOwnLifecycleLock
// for the roster — seed the generation cohort from whatever the live marker
// scan finds, instead of failing closed on an empty one. Every other caller
// (this package's own background CleanupSessions sweep included) passes
// false and keeps the strict #3309 refusal: see reapVanishedSessionProcessCohort.
//
// membership is the kernel evidence the sweep may admit a survivor on: a SID
// a proven pane root led, or a (pid, StartID) pair recorded at spawn — the
// trusting close's caller wires the instance's recorded PaneRootProcess here.
// With NO evidence the gate refuses rather than opening: nothing the marker
// scan finds is signalled or silently cleared (#7435 item 5, R2).
func reapVanishedSessionProcesses(match, ownHome string, candidates []proctree.Process, captureErr error,
	membership cohortMembership, trustLiveGeneration bool) error {
	return reapVanishedSessionProcessCohort(match, ownHome, candidates, captureErr,
		orphanGenerations(candidates, match), membership, trustLiveGeneration)
}

func reapVanishedSessionProcessCohort(match, ownHome string, candidates []proctree.Process, captureErr error,
	generations orphanGenerationSet, membership cohortMembership, trustLiveGeneration bool,
) error {
	// Every candidate the caller hands in was captured inside the PROVEN live
	// tree — a pane-descent or pane-session capture while the session still
	// existed — so the capture itself is its membership proof (item 1 kept
	// descent for exactly this). Candidates added later by the marker scan in
	// refreshOrphanCandidates carry no such proof: they must earn admission
	// through a pane-root SID or a recorded (pid, StartID) pair — or through
	// descent from one of these proven members — so an inherited-marker child
	// of a foreign daemon stays excluded (#7435 item 5).
	proven := make(map[int]uint64, len(candidates))
	for _, p := range candidates {
		proven[p.PID] = p.StartID
	}
	membership.Proven = proven
	// The pty-index → server map is built once per SWEEP (#7469): every
	// attribution pass below shares it, so the kernel's fd/fdinfo reads
	// happen at most once per positively-identified tmux server.
	if membership.owners == nil {
		membership.owners = &serverPtyOwners{}
	}
	if membership.Root.PID == 0 {
		// Anchor tier 2 on a recorded pane root when the caller did not carry
		// one in: a SID the pane evidence names whose leader pair the recorded
		// or captured sets also hold (#7435 R6). The background CleanupSessions
		// sweep reaches the same anchor through the pane roots it observed.
		// With several pane SIDs the anchor is the EARLIEST recorded root —
		// the conservative floor, and deterministic: ranging a map would pick
		// one at random (#7435 R13).
		membership.Root = earliestRecordedRoot(membership.PaneSIDs, membership.Recorded, proven)
	}
	if membership.AgentExe == "" && membership.Root.PID > 0 {
		// The identity is the pane root's RECORDED program, never the root's
		// own Comm: the pane root is af's `sh` wrapper, so Comm answers "sh"
		// for every agent launch and the allowlist would match on the
		// general-purpose runtime, not the agent (#7435 R16). The capture
		// read the program out of the root's live argv while tmux could
		// still answer — and already filtered it to a supported agent
		// identity, so a shell or process tab's entry is absent and tier 2
		// stays shut (#7435 R15). A caller that knows the program (the close
		// path's own TmuxSession) sets AgentExe itself and wins.
		membership.AgentExe = membership.RecordedPrograms[membership.Root.PID]
	}
	// One dedupe set across every markedOrphanProcesses pass below keeps a
	// refused survivor from being reported once per pass it reappears in
	// (#7435 R8).
	reported := make(map[int]bool)
	var sweepErr error
	if captureErr != nil {
		sweepErr = fmt.Errorf("could not establish the complete pane process tree before ownership lookup: %w", captureErr)
	}
	if generations.empty() && trustLiveGeneration {
		// The caller holds this exact session's exclusive lifecycle lock for the
		// whole sweep (archive/kill/root-reap's op-lock, #3413/#3699), and this
		// instance still occupies its (repo, title) map slot throughout — so no
		// OTHER daemon-created instance can mint a same-named replacement while
		// this runs, and a foreign af HOME is excluded by markedOrphanProcesses
		// BEFORE the generation check ever runs (below). With #3309's actual risk
		// — a genuine replacement — structurally excluded here, the live marker
		// scan's own generation(s) can seed the cohort instead of failing closed
		// on an empty one: a flapping session that minted a newer generation
		// between capture and this sweep is reapable again, not stuck forever
		// behind the guard that (correctly) protects the OTHER callers below, who
		// hold no such exclusivity.
		seeded, refreshErr := refreshOrphanCandidates(candidates, match, nil)
		sweepErr = errors.Join(sweepErr, refreshErr)
		candidates = seeded
		generations = orphanGenerations(candidates, match)
	}
	// Establish the generation cohort once, before the grace window opens, from
	// captured predecessor evidence. A blind recovery cannot manufacture that
	// identity from a post-absence marker scan: the first process it finds may be
	// a same-named replacement. In that case inspect only to distinguish harmless
	// foreign-home processes from a local or unattributable occupant, then refuse
	// without signalling anything (#3309 review). markedOrphanProcesses renders
	// that refusal through blindGenerationRefusal, which names the unplaceable
	// pids and the read that tells a leftover from a replacement (#3706).
	// One attestation scope for the whole sweep: the claimant pids these
	// passes meet are stable across refreshes, so blind, per-pass and final
	// inspection share the memo (#7494 item 2). The reap-entry recomputes
	// and the survivor report below take this same att rather than opening
	// a fresh scope per call — four scopes for one sweep priced a wedged
	// claim's full budget once per site (#7509).
	att := newExeAttestations()
	if generations.empty() && membership.LeftoverGeneration != "" {
		// #8851: the sandbox relaunch names its own last launch's generation.
		// First a read-only inspection of EVERY marked process, so one carrying
		// any other generation — or none — refuses the whole sweep before
		// anything is signalled; then the reap below runs on that generation
		// alone.
		generations = orphanGenerationSet{values: map[string]bool{membership.LeftoverGeneration: true}}
		scan, refreshErr := refreshOrphanCandidates(candidates, match, nil)
		_, _, inspectErr := markedOrphanProcesses(scan, match, ownHome, generations, membership, make(map[int]bool), att)
		if err := errors.Join(sweepErr, refreshErr, inspectErr); err != nil {
			return err
		}
	}
	if generations.empty() {
		blindCandidates, refreshErr := refreshOrphanCandidates(candidates, match, nil)
		_, _, inspectErr := markedOrphanProcesses(blindCandidates, match, ownHome, generations, membership, reported, att)
		return errors.Join(sweepErr, refreshErr, inspectErr)
	}
	initialCandidates, initialErr := refreshOrphanCandidates(candidates, match, &generations)
	sweepErr = errors.Join(sweepErr, initialErr)
	candidates = initialCandidates
	stopped := make(map[int]string)
	defer func() { logStoppedLeftovers(match, membership.LeftoverGeneration, stopped) }()
	// Two refresh/reap passes cover a helper that appears after the pre-marker
	// snapshot and a child it forks during the first bounded grace period. A
	// final non-destructive refresh below is the evidence that cleanup finished.
	for pass := range 2 {
		refreshed := candidates
		var beforeErr error
		if pass > 0 {
			refreshed, beforeErr = refreshOrphanCandidates(candidates, match, &generations)
		}
		observed, observeErr := observeOrphanAncestryObserved(refreshed, match, reapGraceWait)
		refreshed, afterErr := refreshOrphanCandidates(observed, match, &generations)
		sweepErr = errors.Join(sweepErr, beforeErr, observeErr, afterErr)
		marked, _, inspectErr := markedOrphanProcesses(refreshed, match, ownHome, generations, membership, reported, att)
		sweepErr = errors.Join(sweepErr, inspectErr)
		// The tmux session is GONE and these processes are still alive carrying its
		// ownership markers: they outlived the pane tree that was supposed to
		// contain them. This is the real leak, and the one worth a WARNING (#2765).
		// nil protected: no capture-and-kill preceded this reap — the session is
		// already gone — so the protected set is computed at reap entry, where it
		// still positively excludes the reaper's chain and any af-daemon subtree
		// in the signalled set (#7435).
		for _, p := range marked {
			stopped[p.PID] = p.Comm
		}
		remaining := reapSessionProcesses(reapEscaped, match, marked, 0, reapTermWait, nil, att)
		if len(remaining) > 0 {
			sweepErr = errors.Join(sweepErr, fmt.Errorf("marked processes %s are still alive after bounded teardown",
				processPIDList(remaining)))
		}
		candidates = refreshed
	}
	finalCandidates, refreshErr := refreshOrphanCandidates(candidates, match, &generations)
	left, leftSnap, inspectErr := markedOrphanProcesses(finalCandidates, match, ownHome, generations, membership, reported, att)
	sweepErr = errors.Join(sweepErr, refreshErr, inspectErr)
	// The survivor check applies the SAME exclusion set signalling did
	// (#7435 R3, Codex 4593411284): a POSITIVELY protected process — the
	// reaper's own chain or a proven af-daemon subtree — is spared by proof
	// and must not read as a leak "remained" forever; an unproven-ancestry
	// process is never reported as nothing-found either, so it stays in the
	// set. Both verdicts come out of the same snapshot the filter used.
	left = reportableSurvivors(leftSnap, left, att)
	if len(left) > 0 {
		sweepErr = errors.Join(sweepErr, fmt.Errorf("marked processes %s appeared or remained after the orphan sweep",
			processPIDList(left)))
	}
	return sweepErr
}

// earliestRecordedRoot picks the tier-2 anchor when several pane SIDs carry
// recorded or proven leader pairs (#7435 R13): the EARLIEST StartID wins —
// the conservative floor, admitting the largest span the evidence can
// honestly cover — and the pid breaks ties, so the answer is deterministic
// no matter what order the SID map hands its members out in. A zero StartID
// is no anchor at all (tier 2's bound would be vacuous), so it is skipped
// rather than "earliest".
func earliestRecordedRoot(paneSIDs map[int]bool, recorded, proven map[int]uint64) proctree.Process {
	var root proctree.Process
	for sid := range paneSIDs {
		startID, ok := recorded[sid]
		if !ok {
			startID, ok = proven[sid]
		}
		if !ok || startID == 0 {
			continue
		}
		if root.PID == 0 || startID < root.StartID ||
			(startID == root.StartID && sid < root.PID) {
			root = proctree.Process{PID: sid, StartID: startID}
		}
	}
	return root
}

// logStoppedLeftovers is the one line a #8851 relaunch writes naming what its
// sweep signalled: pid and kernel task name only — never arguments, which can
// hold secrets (decision 5). Silent for every other caller and for a sweep
// that signalled nothing.
func logStoppedLeftovers(match, leftoverGeneration string, stopped map[int]string) {
	if leftoverGeneration == "" || len(stopped) == 0 {
		return
	}
	pids := make([]int, 0, len(stopped))
	for pid := range stopped {
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	named := make([]string, 0, len(pids))
	for _, pid := range pids {
		named = append(named, fmt.Sprintf("%d (%s)", pid, stopped[pid]))
	}
	log.WarningLog.Printf("tmux session %s: relaunch stopped processes left by its vanished agent: %s",
		match, strings.Join(named, ", "))
}
