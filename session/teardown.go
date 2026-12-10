package session

import (
	"errors"
	"fmt"

	"github.com/sachiniyer/agent-factory/internal/teardownreq"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// Session teardown core (#1195 Phase 2, audit item #5).
//
// Every kill/archive/discard path used to open-code the same "snapshot each
// tab's tmux under i.mu → close it OUTSIDE the lock → re-lock and clear the
// refs" skeleton, each with its own local tabSession struct and four silent
// divergences (worktree handling, the #802 pane-exit-before-worktree ordering,
// the started fence, and the ref-clear identity guard). teardownTabs collapses
// them into ONE core so a fix to one reaches all: the mode is polymorphic and
// PROVIDES its behavior (tmux verb, worktree action, started fence, tab
// finalization); the core just drives the shared skeleton and invokes the mode.
//
// Phase 2a introduces the KILL and RELEASE-PTY modes and migrates
// LocalBackend.Kill / LocalBackend.CloseAttachOnly. Phase 2b adds the ARCHIVE
// mode — which folds MoveWorktree into the core immediately after the pane-exit
// wait (closing the #802 duplication) — by just implementing this interface; the
// core does not change.

// teardownMode supplies the per-mode behavior teardownTabs invokes. Polymorphic
// dispatch (rather than a type-switch in the core) keeps the core closed to new
// modes: an added mode implements these methods and the core is untouched.
type teardownMode interface {
	// closeTab tears down one tab's tmux session, OUTSIDE i.mu. It reports whether
	// the tab's state was ESTABLISHED (see teardownState) alongside an error for
	// the core to join into teardownTabs' result.
	//
	// The state is a separate return, not a flavor of the error, precisely so a
	// mode CANNOT reduce an unknown to a log line and a nil (#1917): that is how
	// the archive path kept moving worktrees out from under possibly-live panes
	// after the kill path had been fixed. A mode still chooses what to do with the
	// error — kill and archive log a tmux that ANSWERED, so the record can still be
	// dropped (#478) — but it does not get to choose whether the core learns the
	// state is unknown.
	// The bool reports that the session VANISHED WITH NO PANE OBSERVED, so its
	// marker evidence was vacuous and the caller must look for markerless
	// occupants once every tab is closed (#2998).
	closeTab(ts *tmux.TmuxSession, title, tabName string) (teardownState, bool, error)
	// handleWorktree performs the mode's worktree action once every pane is
	// CONFIRMED exited: delete (kill), move (archive — returns the move error for
	// the caller to roll back on), or nothing (release-PTY). gw may be nil. Not
	// called at all when a closeTab reported a possibly-live pane. Reports its own
	// state: a cut-off removal leaves the workspace half-there, and finalize must
	// not run on that.
	handleWorktree(gw *git.GitWorktree, title string) (teardownState, error)
	// clearsStarted reports whether started is set false before teardown. Kill
	// and release-PTY clear it (so the #990 tab-spawn guard fires); archive keeps
	// it true and fences with OpArchiving instead, so a failed move self-heals
	// via the Lost-restore loop.
	clearsStarted() bool
	// reapsPendingTabCleanup reports whether this mode must also tear down the
	// session's unconfirmed tab-close handles (#2669) — the tmux sessions of tabs
	// already off the roster whose kill was never confirmed.
	//
	// True for the two DESTRUCTIVE modes, and load-bearing for both. They touch the
	// workspace, and a pending process is cwd'd in that workspace exactly like a
	// live tab's: archive would otherwise relocate a worktree out from under it,
	// and kill would delete the record — the handle's only home — while the process
	// ran on, permanently untracked. Routing them through the same closeTab gives
	// them the same pane-exit wait and the same unknown-blocks-the-worktree gate.
	//
	// False for release-PTY, and that is not an omission: it runs no kill-session
	// at all. Reaping there would retire durable handles on the strength of a
	// teardown that never killed anything — the precise "unknown read as finished"
	// mistake #2669 is about.
	reapsPendingTabCleanup() bool
	// finalize reconciles the instance's tab list and worktree pointer under a
	// held i.mu after teardown. closed pairs each torn-down tab with the tmux it
	// closed (for identity-guarded ref clearing); gw is the worktree captured
	// before teardown. The caller holds i.mu — finalize must not re-lock.
	finalize(i *Instance, closed []closedTab, gw *git.GitWorktree)
}

// closedTab records the tmux session teardownTabs closed for a tab, keyed by
// that tab's STABLE ID (#1738) rather than by the *Tab pointer it was captured
// from, plus the name the close is reported under.
//
// The pointer is not a stable handle. Since #1904 a rename writes through
// replaceTabFieldLocked, which COPIES the Tab and stores a new pointer in
// i.Tabs — so a rename landing inside teardown's unlock window would leave a
// captured pointer aimed at a stale copy. The ref clear would then nil the dead
// object while the live tab kept a ref to a session that had already been
// killed: no error, no panic, just a tab holding a corpse forever (#1987).
//
// The id survives the copy. The tmux session is kept beside it because the clear
// still has to be identity-guarded — only a ref that is STILL the session we
// closed may be nil'd, never a fresh one a concurrent Start swapped in.
type closedTab struct {
	id   string
	name string
	ts   *tmux.TmuxSession
}

// teardownState reports whether a teardown step ESTABLISHED what it did.
//
// It is the session-layer half of the same idea as tmux.PaneState, and it exists
// for the same reason: bounding a destructive path only helps if the "I don't
// know" answer reaches the code that decides whether to destroy. As an error
// value it did not — every intermediate layer reduced it to log-and-continue
// (#1917 review). As a required return, a layer that wants to drop it must write
// the drop down.
type teardownState int

const (
	// stateUnknown (the ZERO VALUE): a bound tripped, so what the step did — or
	// whether the thing it acted on is still live — is genuinely unknown. Nothing
	// destructive may follow.
	//
	// Zero deliberately (#1917): a mode that returns an unset state, or a future
	// mode whose author forgets the field, refuses to destroy rather than
	// permitting it. Safe is the lazy outcome.
	stateUnknown teardownState = iota
	// stateKnown: the step's effect on the system was established. The mode's own
	// best-effort contract governs from here.
	stateKnown
)

// ErrPaneMayBeLive reports that tmux never confirmed a session dead — the server
// did not answer within its deadline — so the pane may still be RUNNING.
//
// It is the difference between "tmux says the session is gone" and "tmux did not
// say anything". The first is teardown's goal and is best-effort by design
// (#478/#967); the second is an unknown, and the worktree step is not safe to run
// on an unknown: deleting (kill) or moving (archive) the workspace of an agent
// that is still writing to it destroys the user's work on a guess. Callers must
// treat this as "retry later", never as "the tmux part failed, carry on".
var ErrPaneMayBeLive = errors.New("tmux did not confirm the session is dead; its pane may still be running")

// ErrWorkspaceLeftBehind reports that a session was abandoned while its worktree
// was still (partly) on disk, because the cleanup that should have removed it was
// cut off by its own deadline.
//
// It exists for the paths that DISCARD an instance rather than tear one down — a
// failed create, whose instance was never registered or persisted. Those paths have
// no record to keep, so the leftovers have no handle at all: the caller must at
// least refuse to hand the title back out over them (#1917).
var ErrWorkspaceLeftBehind = errors.New("the session's workspace was left on disk: its cleanup was cut off by a deadline")

// ErrWorkspaceStateUnknown reports that a worktree action was cut off by its own
// deadline, so the workspace may be half-removed and is still (partly) on disk.
//
// The caller must keep the session's record: it is the only handle the user — or
// the daemon's own retry — has on the leftovers. Dropping it orphans a registered
// worktree with nothing left pointing at it.
var ErrWorkspaceStateUnknown = errors.New("the worktree action was cut off by its deadline; the workspace may be partially removed")

// TeardownStateUnknown reports whether err means "we do not know whether this
// session's workspace still exists" — as opposed to any other teardown failure.
//
// This distinction is the whole taxonomy, and getting it wrong inverts the design
// (#1917 round 5). A caller that blocks the record delete on ANY teardown error
// turns safe-by-default into STUCK-by-default: a remote session whose sandbox was
// successfully reaped but whose in-sandbox /kill call failed reports an error whose
// subject is a dead HTTP endpoint, not the workspace — the workspace is provably
// gone. Refusing to delete that record makes the finisher retry a dead endpoint
// forever, and the tombstone never clears.
//
// So only these two block, and they exist for exactly one reason each: the pane's
// liveness was never established, or a worktree removal was cut off mid-flight.
// Both mean the workspace may still be on disk with this record as its only handle.
// Everything else — an endpoint that did not answer, a tmux that answered with a
// failure, a sandbox reap that reported a problem — is a teardown that TOLD us
// something, and the record may go.
//
// It lives here, beside the sentinels, because the teardown choke points are their
// only producers: teardownTabs raises them, ghostCleanup forwards them, and no
// other code constructs them. One producer, one predicate, one place to change.
// ErrCleanupHandleUnusable marks a retained cleanup handle that CANNOT be made
// to work by retrying it. It is not "the workspace state is unknown" — that is
// ErrWorkspaceStateUnknown, which is retried precisely because a later attempt
// may learn more. This is the narrower claim that a later attempt is the same
// attempt: the handle itself is missing something no retry can supply.
//
// The case it was added for is a pre-#2704 SSH kill tombstone (#2737). Those
// records carry no host-key posture, so they restore as strict; when the host was
// learned under the af-owned accept-new store, the reconnect can never verify it
// and the cleanup retried once per second forever. Wrapping that failure lets the
// daemon retire the record instead of looping on it.
//
// It composes with ErrWorkspaceStateUnknown rather than replacing it: the
// workspace state IS still unknown, so the record must not be deleted — it is
// only the RETRYING that stops.
var ErrCleanupHandleUnusable = errors.New("this cleanup handle cannot be completed by retrying it")

// CleanupHandleUnusable reports whether err came from a handle no retry can fix.
func CleanupHandleUnusable(err error) bool {
	return errors.Is(err, ErrCleanupHandleUnusable)
}

func TeardownStateUnknown(err error) bool {
	return errors.Is(err, ErrPaneMayBeLive) || errors.Is(err, ErrWorkspaceStateUnknown)
}

// closeTabForDestructiveTeardown is the shared close-and-classify for the two
// modes that go on to touch the workspace (kill and archive).
//
// It is one function, not two, deliberately. When this logic was open-coded per
// mode, kill got the timeout gate and archive did not — so archive, which is the
// DEFAULT reap action and therefore runs constantly, stepped straight from a
// wedged tmux server into MoveWorktree on a possibly-live pane (#1917 review).
// Two copies of a safety rule is one copy of a safety rule.
//
// trustLiveGeneration (#3413) must come from the caller, not be assumed here:
// this session-layer helper is reachable from BOTH daemon's locked kill/archive
// entry points (which hold this session's op-lock unbroken for their entire
// call while the instance still owns its (repo, title) map slot, ruling out a
// same-name replacement appearing mid-teardown) AND from unlocked internal
// cleanup — a setup-error defer killing an instance before it is even
// registered is one real example — which cannot make that claim. Passing true
// from the wrong caller would let a trusted scan adopt a genuine replacement's
// generation and reap it: exactly the #3309 regression the guard exists to
// prevent. See Instance.KillTrustingOwnLifecycleLock and daemon/archive.go's
// archiveTeardown for the only two methods allowed to pass true.
func closeTabForDestructiveTeardown(ts *tmux.TmuxSession, verb, title, tabName string, trustLiveGeneration bool) (teardownState, bool, error) {
	// A session that provably never created a pane has no liveness to establish,
	// so it is KNOWN without asking tmux — which matters because the machines
	// where this happens are the ones where asking cannot be answered (#2985).
	//
	// The gate is the right place for it, and the retention decision is not. A
	// create that fails before spawning used to reach the gate, come back unknown,
	// and be retained as a tombstone holding its title. Exempting it at the
	// RETENTION end instead would either suppress ErrWorkspaceStateUnknown too —
	// releasing the title over a half-removed worktree the record is the only
	// handle on — or drop the record while teardownTabs returns at this gate
	// BEFORE handleWorktree, leaving the freshly created worktree on disk with
	// nothing pointing at it. Answering here lets the rest of the skeleton run:
	// the worktree is removed, finalize clears the refs, and the record drops with
	// no tombstone and no orphan.
	//
	// The predicate is deliberately the narrow one. "Start did not succeed" is a
	// weaker statement that includes a create whose pane spawned and whose setup
	// then failed, and skipping the gate for THAT would delete a worktree under a
	// live agent — see ProvenNoPane.
	// Not blind either: a session that provably never created a pane has no
	// forgotten ancestry to stand in for, so there is nothing for the occupancy
	// check to look for (#2998).
	if ts.ProvenNoPane() {
		return stateKnown, false, nil
	}
	var state tmux.PaneState
	var blind bool
	var err error
	if trustLiveGeneration {
		state, blind, err = ts.CloseAndWaitForPaneExitTrustingOwnGeneration()
	} else {
		state, blind, err = ts.CloseAndWaitForPaneExitReportingBlindness()
	}
	if state != tmux.PaneStateKnown {
		return stateUnknown, blind, fmt.Errorf("%s %q: tab %q: %w", verb, title, tabName, err)
	}
	// Unreachable by construction since #2962: CloseAndWaitForPaneExit returns
	// KNOWN only after every gate passes, and each gate returns UNKNOWN with the
	// error. It used to be able to return KNOWN alongside "kill failed, session
	// still alive", and this branch logged exactly that and let the caller delete
	// the worktree anyway — which was the #2962 defect, since a live session may
	// still be writing to it.
	//
	// #478's best-effort contract still holds for the tmux failure it was written
	// for: a kill-session that fails because the session is ALREADY GONE is the
	// idempotent no-op (#967), reports no error, and drops the record as before.
	// What no longer qualifies is a kill that failed with the session still alive.
	//
	// Kept rather than deleted so that if the contract moves again the failure is
	// visible instead of silent.
	if err != nil {
		log.WarningLog.Printf("%s %q: tmux cleanup for tab %q failed: %v", verb, title, tabName, err)
	}
	return stateKnown, blind, nil
}

// TryTmuxTeardownCount reports how many tmux sessions a teardown of this instance
// would have to close, which is the count that predicts teardown WORK.
//
// Two contributions, because teardownTabs closes both through one sequential loop:
// live tabs whose tab.tmux is non-nil — web and vscode tabs own none and cost
// nothing per-tab — and the PENDING CLEANUP handles of tabs already removed from
// the roster whose kill was never confirmed (#2669). Omitting either direction
// gets a caller budgeting against this wrong: counting the whole roster charges a
// session for iframe tabs it never tears down, while ignoring the pending handles
// under-budgets a session that has accumulated them.
//
// The pending handles are counted unconditionally even though only a destructive
// mode reaps them. A budget should bound the worst case: over-counting delays a
// watchdog, under-counting fires one on healthy work (#3023).
// It never BLOCKS, and that is a correctness requirement rather than a nicety.
// Its caller is the kill watchdog, which is armed while the kill already holds
// killsInFlight and the operation lock — so waiting on i.mu here would stall the
// arming on precisely the stuck-lock wedge the watchdog exists to report, leaving
// the session undeletable with no diagnostics at all (#3023 review). A caller that
// cannot read the roster gets ok=false and is expected to budget from the
// persisted record instead, which needs no lock.
func (i *Instance) TryTmuxTeardownCount() (int, bool) {
	if !i.mu.TryRLock() {
		return 0, false
	}
	defer i.mu.RUnlock()
	n := len(i.pendingTabCleanup)
	for _, tab := range i.Tabs {
		if tab.tmux != nil {
			n++
		}
	}
	return n, true
}

// teardownTabs runs the one teardown skeleton for the given mode. It snapshots
// each tab's tmux under i.mu, tears them down OUTSIDE the lock (closing under
// i.mu would stall every reader while a pane drains), performs the mode's
// worktree action while no pane is cwd'd in the worktree, then re-locks and lets
// the mode finalize the tab/worktree state. Errors from closeTab/handleWorktree
// are joined and returned.
//
// The worktree step is GATED on every pane being confirmed dead (#1917). Bounding
// the tmux commands means they can now return "I don't know" instead of blocking
// forever, and an unknown must stop the destructive step rather than be logged
// and stepped over — otherwise the bound converts a hang (recoverable) into a
// worktree deleted out from under a live agent (not recoverable). On that path
// the mode's finalize is skipped too: it clears the tmux refs and the worktree
// pointer, which are exactly what a retry needs to find intact.
func (i *Instance) teardownTabs(mode teardownMode) error {
	i.mu.Lock()
	closed := make([]closedTab, 0, len(i.Tabs))
	for _, tab := range i.Tabs {
		if tab.tmux != nil {
			// Capture the name here, under the lock, rather than reading it off the
			// *Tab later: the kills below run unlocked, and a concurrent rename is
			// exactly what this struct no longer wants to be holding a pointer into.
			closed = append(closed, closedTab{id: tab.ID, name: tab.Name, ts: tab.tmux})
		}
	}
	// The roster is not the whole runtime. A close that committed but could not
	// confirm its kill left a tmux session running in this same worktree with only
	// a durable handle naming it (#2669), and a destructive teardown has to account
	// for it or it will move/delete the workspace around a live process — or drop
	// the record that is the handle's only home. Captured here so the retirement
	// below removes exactly what this pass tore down.
	var reaped []TabCleanupData
	if mode.reapsPendingTabCleanup() && len(i.pendingTabCleanup) > 0 {
		reaped = append([]TabCleanupData(nil), i.pendingTabCleanup...)
		for _, handle := range reaped {
			// Bound by its EXACT persisted name, the same binding restoreLocalTabs
			// uses. The program is irrelevant to a kill and nothing is started here.
			closed = append(closed, closedTab{
				id: handle.TabID, name: handle.TmuxName, ts: restoreTmuxSession(handle.TmuxName, ""),
			})
		}
	}
	gw := i.gitWorktree
	title := i.Title
	if mode.clearsStarted() {
		if i.started {
			i.started = false
			i.touchLocked()
		}
	}
	i.mu.Unlock()

	var errs []error
	paneMayBeLive := false
	anyBlind := false
	for _, c := range closed {
		state, blind, err := mode.closeTab(c.ts, title, c.name)
		anyBlind = anyBlind || blind
		if err != nil {
			errs = append(errs, err)
		}
		// Gate on the STATE, never on the error: a mode that logs-and-returns-nil
		// still cannot hide an unknown from this check. Written as "not proven
		// known" rather than "== unknown" so an unset/zero state — the state a
		// future mode forgets to set — lands on the safe side (#1917).
		if state != stateKnown {
			paneMayBeLive = true
		}
	}
	// ONE occupancy check, here — after every tab is closed, and only if some tab
	// was blind. Both conditions are load-bearing. Inside the loop it would report
	// siblings this loop had not closed yet; without the blind condition it would
	// run on ordinary teardowns, where a session's own long-lived processes and the
	// tmux server itself legitimately hold a cwd in the workspace (#2998, and the
	// web selftest that caught exactly that).
	//
	// It cannot be delegated to the final tab's close: that tab usually takes the
	// ORDINARY path, so an earlier tab's blindness would never be acted on.
	if anyBlind && !paneMayBeLive {
		if err := CheckWorktreeOccupants(worktreePathOf(gw)); err != nil {
			errs = append(errs, fmt.Errorf("teardown %q: %w", title, err))
			paneMayBeLive = true
		}
	}
	if paneMayBeLive {
		// Do NOT touch the worktree and do NOT finalize: a pane we could not
		// confirm dead may still be running in it. Leaving the refs intact keeps
		// the session exactly retryable — the caller holds the record so the whole
		// teardown runs again once tmux answers.
		errs = append(errs, fmt.Errorf("%w: leaving %q's workspace untouched", ErrPaneMayBeLive, title))
		return errors.Join(errs...)
	}

	wtState, err := mode.handleWorktree(gw, title)
	if err != nil {
		errs = append(errs, err)
	}
	if wtState != stateKnown {
		// The worktree action was cut off mid-flight, so the workspace is still
		// (partly) on disk. finalize would clear the tmux refs and the gitWorktree
		// pointer — the exact state a retry needs — and a later retry would then
		// find no workspace, "succeed", and drop the record, orphaning the leftovers
		// forever. Skip it and report, same rule as the pane gate above.
		errs = append(errs, worktreeRetentionError(err, title))
		return errors.Join(errs...)
	}
	i.mu.Lock()
	mode.finalize(i, closed, gw)
	// Every pane above — live tabs and pending handles alike — is CONFIRMED dead by
	// the gate, so the handles this pass reaped have nothing left to name. Retire
	// exactly those rather than clearing the list: a handle appended after the
	// snapshot above was never torn down here, and dropping it would lose the only
	// pointer to a session nothing killed.
	for idx := range reaped {
		before := len(i.pendingTabCleanup)
		i.pendingTabCleanup = dropTabCleanup(i.pendingTabCleanup, &reaped[idx])
		if len(i.pendingTabCleanup) != before {
			i.touchLocked()
		}
	}
	i.mu.Unlock()

	return errors.Join(errs...)
}

// clearClosedTmuxRefs nils each closed tab's tmux ref under a held i.mu. Shared
// by the kill and release-PTY finalizers.
//
// The fix for #1987 is the RESOLUTION, not the key: this looks the tab up in the
// live roster instead of dereferencing a pointer captured before the unlock
// window, so a copy-on-write rename that replaced i.Tabs[idx] mid-teardown is
// still found rather than silently missed.
//
// Of the two conditions, only the session check is provably load-bearing —
// deleting it lets a concurrent Start's fresh session be clobbered, which a test
// catches. Matching on the id as well is defense in depth and, mainly,
// documentation: it says the thing being cleared is the tab we closed, rather
// than leaving that to incidental pointer equality. (It is not independently
// testable here: closed holds ts alive for the duration, so no other session can
// occupy that address and an id-blind match behaves identically. Said plainly so
// nobody later mistakes the id for the guard.)
//
// A tab whose id no longer resolves has been dropped from the roster entirely;
// there is nothing left to clear, which is the correct no-op.
func clearClosedTmuxRefs(i *Instance, closed []closedTab) {
	for _, c := range closed {
		for idx, tab := range i.Tabs {
			if tab.ID == c.id && tab.tmux == c.ts {
				if tab.tmux != nil {
					tab.tmux = nil
					i.touchLocked()
					// #7469 R1a: unbinding the agent session must not leave
					// a retired server record in the row fields — the
					// spawn boundary that raised it may never re-stamp, and
					// the stale (socket, server pid) would then persist for
					// a restarted daemon's sweep to read the replacement's
					// own survivors foreign. The live cell is unaffected —
					// the closing ts stays reachable through closed[].
					if idx == 0 && c.ts.ServerEvidenceRetired() {
						i.runtimeServerSocket = ""
						i.runtimeServerPID = 0
						i.runtimeServerStartID = 0
						i.runtimeServerSessionID = ""
						i.runtimeServerPIDNS = ""
					}
				}
				break
			}
		}
	}
}

// worktreePathOf reads the path a teardown is about to mutate, or "" when there
// is no worktree to protect. Nil-safe because gw is documented nil-able here.
func worktreePathOf(gw *git.GitWorktree) string {
	if gw == nil {
		return ""
	}
	// An external worktree — an `--here` session, or a legacy one adopted in
	// place — is the USER's own checkout, and Cleanup deliberately removes
	// nothing for it. There is no destructive action to protect, while the path
	// is exactly where the user's own shell normally sits: gating on it would
	// refuse the kill and retain the tombstoned record indefinitely, over a
	// process that was never in danger (Codex on #3001). A seeded workspace
	// (#5571 W11) leaves the same way — the checkout is the provisioner's, and
	// nothing in teardown mutates it — so it names no teardown target either.
	if gw.IsExternalWorktree() || gw.IsSeededWorkspace() {
		return ""
	}
	return gw.GetWorktreePath()
}

// TeardownTargets returns every teardown target a destructive teardown of
// this instance will own (#7754): the tmux session names it will close — the
// agent session, every tmux-backed sibling tab, and each pending cleanup
// handle a retry would still kill — plus the worktree path the writer reaper
// will empty. The daemon's requester registry stores these with the
// requester's registration, and a reaper excuses the requester only when the
// teardown it is running is among them — so a client blocked on ANOTHER
// session's teardown is never exempted from this one's survivor set.
//
// The set is a snapshot: tabs spawned after it is taken are not part of the
// teardown either (a create racing the op-lock cannot be reaped by it), and
// the registration is best-effort by construction — an unresolvable request
// registers nothing, degrading to pre-#5182 behavior rather than exempting a
// guess.
func (i *Instance) TeardownTargets() []teardownreq.Target {
	i.mu.RLock()
	defer i.mu.RUnlock()
	// Pre-sized to len(i.Tabs) with no allocation-size arithmetic — the same
	// trade ghostTmuxNames already made for CodeQL's
	// go/allocation-size-overflow: the uncommon pending handles and the
	// worktree/recovery paths grow the slice themselves, and a make() with
	// no length arithmetic has nothing for the scanner to flag (#2036, #7755).
	targets := make([]teardownreq.Target, 0, len(i.Tabs))
	for _, tab := range i.Tabs {
		if tab.tmux != nil {
			targets = append(targets, teardownreq.TmuxTarget(tab.tmux.SanitizedName()))
		}
	}
	for _, cleanup := range i.pendingTabCleanup {
		if cleanup.TmuxName != "" {
			targets = append(targets, teardownreq.TmuxTarget(cleanup.TmuxName))
		}
	}
	if i.gitWorktree != nil {
		if path := i.gitWorktree.GetWorktreePath(); path != "" {
			targets = append(targets, teardownreq.WorktreeTarget(path))
		}
		// A relocation claim selects its source under the op-lock, after this
		// snapshot: with a recovery record outstanding that source may be the
		// ALTERNATE path, not the worktree path read above (#7754 R4). Register
		// both so the caller's reprieve follows the claim, not the pathname.
		if recovery, ok := i.gitWorktree.GetRelocationRecovery(); ok && recovery.AlternatePath != "" {
			targets = append(targets, teardownreq.WorktreeTarget(recovery.AlternatePath))
		}
	}
	return targets
}
