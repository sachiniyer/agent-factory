package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/sachiniyer/agent-factory/task"
)

// errSessionNotFound classifies only a resolver's authoritative miss. Its text
// is deliberately "not found" so wrapping it preserves the existing messages
// byte-for-byte. DeleteProject uses errors.Is on this in process because its own
// under-lock snapshot proves the target existed; normal KillSession callers
// still receive the same error, and the sentinel does not survive net/rpc.
var errSessionNotFound = errors.New("not found")

// KillSession tears down and deletes the resolved session. It returns the stable
// identity (id + title) of the session it ACTUALLY resolved and acted on, so the
// control server publishes the killed event for exactly that session — never the
// request's own (possibly stale) id under a cross-repo title collision (#1592
// Phase 5 follow-up).
func (m *Manager) KillSession(req KillSessionRequest) (session.InstanceData, error) {
	return m.killSessionRequestedBy(req, "internal daemon caller", nil, nil)
}

// sessionTeardownGuard is an extra precondition a caller may attach to a
// destructive session op. It is evaluated INSIDE that op's fence — after the
// per-session op-lock is held and the killsInFlight claim is registered, and
// before the op touches anything — and is handed the instance the map holds
// under m.mu at that moment (nil when the target is a ghost record with no live
// instance). A non-nil return aborts the op with the session bit-for-bit
// unchanged.
//
// It exists because a decision taken OUTSIDE that fence cannot be acted on
// safely: whatever it observed can change in the gap before the destructive
// call, which is exactly how a task teardown reached a session a user had
// adopted (#3865). Every caller but that teardown passes nil.
type sessionTeardownGuard func(current *session.Instance) error

// runSessionTeardownGuard evaluates guard against the instance the manager holds
// under key RIGHT NOW. Both destructive ops call it from inside their fence, and
// they read the map rather than reusing the instance they resolved before it —
// the whole point of a guard here is that it answers about current state, not
// about the state that motivated the operation.
func (m *Manager) runSessionTeardownGuard(guard sessionTeardownGuard, key string) error {
	if guard == nil {
		return nil
	}
	m.mu.Lock()
	current := m.instances[key]
	m.mu.Unlock()
	return guard(current)
}

func (m *Manager) killSessionRequestedBy(req KillSessionRequest, requester string, guard sessionTeardownGuard, register requesterTargetRegistrar) (session.InstanceData, error) {
	instance, repoID, title, resolvedID, data, err := m.resolveActionSession(req.ID, req.Title, req.RepoID)
	if err != nil {
		return session.InstanceData{}, err
	}
	m.info().Printf("KillSession requested for session %q (id %s, repo %s) by %s", title, resolvedID, repoID, requester)
	// Canonicalize to the resolved session's title so the killsInFlight key,
	// storage delete, and event all key off the identity we actually resolved
	// (by id), not the request's title. req is a value copy, so this is local.
	req.Title = title
	resolved := session.InstanceData{ID: resolvedID, Title: title}
	targetID := killTargetStableID(instance, data)
	// Kill destroys the session unconditionally (#1579). The old unmerged-work
	// guard that refused kills with commits-not-on-base / a dirty worktree / a
	// branch mismatch was dropped by owner decision: it over-refused ordinary
	// cases — most notably squash-merged branches (whose landed commits aren't
	// ancestors of base) and worktrees checked out on a different branch than the
	// stored session branch — blocking routine cleanup. `af sessions archive`
	// remains the non-destructive, restorable default; kill just kills. The
	// worktree-ownership safety (never delete a checkout af doesn't own) is
	// unaffected — it lives in GitWorktree.Cleanup() (external/in-place worktrees
	// are a no-op there), independent of this dropped guard.

	key := daemonInstanceKey(repoID, req.Title)
	m.mu.Lock()
	if err := m.archiveCleanupBusyLocked(key, req.Title); err != nil {
		m.mu.Unlock()
		return session.InstanceData{}, err
	}
	if _, busy := m.killsInFlight[key]; busy {
		m.mu.Unlock()
		return session.InstanceData{}, fmt.Errorf("kill already in progress for session %q", req.Title)
	}
	m.killsInFlight[key] = struct{}{}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.killsInFlight, key)
		// An explicit kill supersedes any finishUserKill schedule for this session,
		// including a retired one — that is the "kill it again to retry" the
		// retirement log points the operator at (#2737).
		delete(m.killRetries, key)
		m.mu.Unlock()
	}()
	if instance == nil && data != nil && m.ghostCleanupStallActive(key, targetID) {
		return session.InstanceData{}, fmt.Errorf(
			"kill of ghost session %q was not retried because its prior descriptor cleanup is still running in this daemon process; its durable record is retained — restart the daemon before retrying",
			req.Title,
		)
	}

	// Serialize against a Lost-recovery in flight for this session (#1108
	// PR 2): a kill arriving mid-Recover waits for the recover attempt to
	// finish and then tears the (possibly just-restored) session down —
	// never an interleaved teardown-vs-respawn. killsInFlight is registered
	// BEFORE this acquire, so the restore loop's in-lock re-check sees the
	// kill intent and aborts instead of racing to go first.
	//
	// BOUNDED, not blocking (#1917). The exclusion above is kept exactly — this
	// is still a real mutex, and a kill still never interleaves with a respawn —
	// but the wait now has a deadline. An unbounded Lock() here sits inside the
	// killsInFlight guard, so a peer operation that wedges (a stuck Recover, a
	// hung tmux/git subprocess under it) does not just delay this kill: it makes
	// the session permanently undeletable, since every retry is then rejected by
	// the guard this call is holding. Failing cleanly is strictly better than
	// waiting forever, and it is safe to fail HERE specifically because we have
	// not committed to anything yet — the tombstone below is the commit point, so
	// a timeout at this line leaves the session bit-for-bit unchanged and the
	// retry the error asks for is a true retry.
	// A backend move running in this process holds the op lock for as long as
	// provisioning takes; say so now rather than after opLockTimeout (#8656).
	if m.moves.isRunning(key) {
		return session.InstanceData{}, fmt.Errorf("session %q is moving to another backend; the move finishes or rolls back on its own — kill it after that", req.Title)
	}
	if m.moves.isRecovering(key) {
		return session.InstanceData{}, fmt.Errorf("session %q is mid-move and the daemon is settling it now; kill it again in a minute", req.Title)
	}
	opLock := m.opLockFor(key)
	if acquired, _ := lockWithin(opLock, opLockTimeout); !acquired {
		m.warn().Printf("kill of session %q could not acquire its operation lock within %s; another operation on this session is not releasing it", req.Title, opLockTimeout)
		return session.InstanceData{}, errKillBusy(req.Title, opLockTimeout)
	}
	defer opLock.Unlock()

	// Re-derive the requester's set under this lock, from the claim taken
	// (#7760): a serialized-ahead restore or committed archive moved it.
	rederiveRequesterTargetsUnderLock(register, repoID, req.Title, instance, data)

	// From here the kill has exclusive admission. The tombstone below is its
	// commit point; until that write succeeds, every guard leaves the session
	// unchanged. Every later step is individually
	// bounded (the instances flock, and the tmux/git subprocesses under
	// instance.Kill), so this function terminates without needing to abandon work
	// mid-flight. The watchdog only reports a stage — and stacks — if a step
	// somehow outlives its own bound, so the next occurrence names its wedge
	// point instead of leaving it to be inferred from logs (#1917).
	stage := &killStage{}
	defer watchKill(req.Title, killWatchdogTabCount(instance, data), stage)()

	stage.set("checking instance identity")
	if m.currentInstanceReplaced(key, instance, targetID) {
		m.info().Printf("kill of session %q skipped: current instance identity changed before teardown", req.Title)
		return resolved, nil
	}
	if m.movedWhileWaiting(key, instance) {
		return session.InstanceData{}, errMovedWhileKillWaited(req.Title)
	}
	// The pending-prune fence is asked HERE, inside the claim and the op lock (#5189).
	if err := m.killPruneFence(repoID, title, instance); err != nil {
		return session.InstanceData{}, err
	}
	// The caller's own precondition, asked here and nowhere earlier: this line
	// sits inside both the killsInFlight claim (registered above, before the
	// op-lock acquire) and the op-lock, which together are the fence every
	// delivery path contends on. Nothing destructive has happened yet, so a
	// refusal leaves the session exactly as it was.
	if err := m.runSessionTeardownGuard(guard, key); err != nil {
		return session.InstanceData{}, err
	}
	// A moving row's sandbox is settled first, so what follows is an ordinary
	// kill of whichever side owns the row (#8656).
	if instance, err = m.settleMoveBeforeKill(repoID, key, instance); err != nil {
		return session.InstanceData{}, err
	}
	// Admission belongs before the commit point and before AgentServer.Kill closes
	// brokers or the local backend tears panes down. Cleanup's later backstop can
	// retain a record, but it cannot undo teardown that already happened.
	var admissionDischargedRecovery *sessiongit.RelocationRecovery
	if instance != nil {
		// A direct kill of an archived session may be the first operation to
		// learn its origin repo is gone (#3176). Nothing failed before this
		// kill, so no relocation record exists and the admission below would
		// read that absence as permission. Establish and persist the
		// identity-qualified cleanup authorization first — the same record a
		// failed restore leaves — or refuse before the tombstone, leaving at
		// most a conservative, non-destructive fence.
		stage.set("checking archived origin state")
		if prepErr := m.prepareDirectRepoGoneKillCleanup(repoID, req.Title, instance); prepErr != nil {
			return session.InstanceData{}, fmt.Errorf("kill of session %q was not started: %w", req.Title, prepErr)
		}
		stage.set("validating destruction admission")
		// The returned record is any in-memory discharge the tombstone still
		// owes persistence; the failed-tombstone branch below reinstates it.
		var admissionErr error
		admissionDischargedRecovery, admissionErr = admitWorktreeDestruction(instance)
		if admissionErr != nil {
			return session.InstanceData{}, fmt.Errorf(
				"kill of session %q was not started because its worktree relocation is unresolved; nothing was changed: %w",
				req.Title, admissionErr,
			)
		}
	} else if data != nil {
		// The ghost twin of the producer above (#3278 review): an archived,
		// record-free ghost cannot have cleanup authorization built for it, so
		// an origin that cannot be proven present refuses the kill instead of
		// letting ordinary ghost cleanup settle against it and orphan the
		// archive.
		if ghostErr := ghostDirectRepoGoneKillGuard(data); ghostErr != nil {
			return session.InstanceData{}, fmt.Errorf(
				"kill of ghost session %q was not started: %w", req.Title, ghostErr,
			)
		}
		if admissionErr := validateGhostWorktreeDestructionAdmission(data); admissionErr != nil {
			return session.InstanceData{}, fmt.Errorf(
				"kill of ghost session %q was not started because its persisted worktree recovery is not safe to consume; nothing was changed — retry archive or restore before destructive cleanup: %w",
				req.Title, admissionErr,
			)
		}
	}

	// Persist the kill-intent tombstone BEFORE teardown begins (#1108): if the
	// daemon dies or the teardown errors between here and DeleteInstanceByStableID, the
	// surviving record is provably a user kill — the status poll finishes the
	// teardown instead of classifying the vanished session Lost and restoring
	// it. Best-effort: a failed tombstone write degrades to today's crash
	// window, which must not block the kill itself.
	//
	// ABORTS the kill when it cannot be recorded (#1917). This is the commit point:
	// everything above is reversible and nothing has been destroyed yet, so a
	// failure here costs the user a retry. Proceeding instead would tear the
	// session down with no durable record that the user asked for it — and a daemon
	// that then died before the record delete would reload a non-tombstoned row,
	// call it Lost, and RESTORE the session into the worktree teardown had already
	// deleted. The bound that makes this write fail (rather than hang) is only safe
	// because the failure stops here.
	stage.set("persisting kill tombstone")
	if err := m.persistKillTombstone(repoID, instance, data); err != nil {
		m.rollbackDischargedAdmission(instance, admissionDischargedRecovery, req.Title)
		return session.InstanceData{}, fmt.Errorf("kill of session %q was not started: its kill intent could not be recorded, and tearing the session down without that record risks it being restored later; the session was not torn down — retry the kill: %w", req.Title, err)
	}
	// Past the commit point. Every error below leaves the kill durably recorded
	// (and usually the tombstoned row retained as its retry handle), so each one
	// is wrapped as a mutationCommittedError carrying the resolved stable
	// identity — a plain error here tells control/HTTP clients
	// failed-nothing-committed about a session that IS marked killed (#3234).

	// Revoke this session's sandbox callback credential (#2999), anchored to the
	// commit point immediately above rather than to the top of the function
	// (#3012 review). Still before teardown, so the credential dies with the
	// session — but only once the kill is real.
	//
	// It used to sit above the op-lock wait, on the reasoning that intent alone
	// should stop a credential. That reasoning is wrong here, because revocation
	// is NOT reversible on this path: the registry mints only at provision time,
	// so a kill that aborts early — the op-lock timeout, a failed tombstone, or
	// the identity-changed skip, all of which return leaving the session
	// bit-for-bit unchanged and ask the caller to retry — left a still-running
	// sandbox permanently unable to call back. An operation that promises "nothing
	// was changed" must not have changed anything.
	//
	// This is the same rule the archive path already follows; the two placements
	// disagreed and the archive one was right.
	m.sandboxTokens.revoke(resolvedID)

	// Stop this session's VS Code editor before the worktree goes away: it is
	// daemon-owned infrastructure rather than a tab, so no tab teardown covers it,
	// and a killed session's editor would otherwise linger rooted at a directory
	// that is being removed. No-ops when the session never had a vscode tab.
	//
	// Checked TWICE, deliberately. The webtab proxy resolves (and may spawn) an
	// editor without this op-lock — it must, since a spawn blocks for seconds — so
	// a request racing this teardown could start one after the stop below.
	// ensureVSCodeServer refuses once the session is inert, which closes most of
	// that window; the second confirmed stop runs before the durable record is
	// deleted, so "a killed session has no editor" holds on ordering rather than
	// timing, and uncertainty retains the stable-id retry handle.
	vscodeKey := daemonInstanceKey(repoID, req.Title)
	stage.set("stopping vscode editor")
	if err := m.stopVSCodeForInstance(vscodeKey, targetID); err != nil {
		return resolved, &mutationCommittedError{err: fmt.Errorf("kill of session %q could not safely stop its VS Code editor, so its tombstoned record was kept for a retry: %w", req.Title, err)}
	}

	// Carried to the record delete below, which refuses on a non-nil teardown.
	var (
		teardownErr                   error
		settledDescriptorGhostCleanup bool
	)

	if instance != nil {
		stage.set("tearing down tmux + worktree")
		// Retain + retry ONLY when the teardown's outcome is UNKNOWN, gated on the
		// SAME session.TeardownStateUnknown classifier deleteSessionRecord uses below
		// (#2017). Returning here deliberately SKIPS the record delete: an unknown
		// state — tmux never confirmed a pane dead (ErrPaneMayBeLive), or git was cut
		// off mid-removal (ErrWorkspaceStateUnknown) — means the workspace may still be
		// on disk with this record as its only handle, so dropping the record would
		// orphan it and take away the only handle the user has to retry through. The
		// tombstone is already durable, so the kill stays committed: finishUserKill
		// retries it on every poll until it succeeds, with no daemon restart needed
		// — unless the failure can never heal by retrying (CleanupHandleUnusable),
		// in which case the retry is retired and the message must not promise one
		// (#2737, #6791).
		//
		// A KNOWN-state error must NOT retain, or the message it prints is a lie. A
		// remote (docker/ssh/hook) session's Kill joins the in-sandbox /v1/agent/kill
		// REST result with the sandbox reap, so a session whose in-sandbox agent-server
		// already died — the common reason to kill it — returns the failed REST call
		// over a SUCCEEDED reap: a plain endpoint error whose subject is a dead
		// endpoint, not the workspace. The workspace is provably gone, so we fall
		// through to deleteSessionRecord, which logs that cause and deletes the row —
		// instead of the old any-non-nil return reporting "its workspace was left
		// intact … retried automatically" on a fully successful reap and flickering the
		// row for one poll. Mirrors the create-cleanup gate in manager_create.go.
		restoreCheckpoint := instance.SetRepoGoneFinalizationCheckpoint(func() error {
			return m.persistInstanceErr(repoID, instance)
		})
		// Trusting: this call sits inside killsInFlight + the per-session op-lock
		// acquired above, which rules out a same-name replacement appearing
		// mid-teardown (#3413) — see Instance.KillTrustingOwnLifecycleLock.
		teardownErr = instance.KillTrustingOwnLifecycleLock()
		teardownErr = m.retryKillAfterWake(repoID, instance, stage, teardownErr)
		restoreCheckpoint()
		if session.TeardownStateUnknown(teardownErr) {
			pending, perr := m.recordKillFailure(repoID, instance, teardownErr)
			if perr != nil {
				m.warn().Printf("session %q: could not persist the state of its pending kill (the daemon's next attempt writes it again): %v", req.Title, perr)
			}
			return resolved, m.retainedKillTeardownError(req.Title, teardownErr, pending)
		}
		// Checkpoint the settled live teardown BEFORE either fallible tail step.
		// CleanupClaimedRepoGone consumes its in-memory recovery record after the
		// identity-anchored delete; if the editor fence or row delete then fails,
		// leaving cleanup_ready on disk makes a restart reinterpret the now-absent
		// archive as a changed identity and strand the tombstone forever. Persisting
		// the instance's post-teardown projection (including the consumed worktree
		// handle) makes the surviving row an accurate retry handle. This applies to
		// every known live teardown so a failed checkpoint is retried by the poll even
		// after the in-memory recovery handle is gone.
		stage.set("persisting settled teardown")
		if err := m.persistInstanceErr(repoID, instance); err != nil {
			return resolved, &mutationCommittedError{err: fmt.Errorf("kill of session %q completed its live teardown but could not record that settlement; its tombstoned row was kept and will be retried automatically: %w", req.Title, err)}
		}
	} else if data != nil {
		stage.set("cleaning up ghost record")
		// Post-commit re-check (#8396 follow-up): the create family holds no
		// per-session op-lock and no killsInFlight claim (manager_create.go
		// commits entirely under m.mu), so a same-title create admitted
		// between this kill's tombstone write and the destructive tail can
		// commit a successor under the same repo+title key — overwriting
		// the tombstoned ghost's Loading row wholesale on disk and
		// registering a live instance with its own non-empty stable ID.
		// The ghost's recorded tmux name, worktree path and durable row are
		// then the successor's own, and the kill's stale snapshot must NOT
		// act on them: the by-name tmux kill-and-reap, the `git worktree
		// remove`/RemoveAll, and the durable-record delete would each
		// destroy a running session the user just created. The successor's
		// in-memory tracking is already protected by the #8389/#8396
		// untrack narrowing. This pre-cleanup gate catches a successor
		// already tracked at this point; ghostCleanup then RE-CHECKS the
		// same gate immediately before each destructive arm (tmux kill and
		// worktree remove) to close the window a create that commits
		// between this check and those arms would otherwise exploit — and
		// returns superseded=true so this caller short-circuits before the
		// record delete and untrack too. The durable delete is also
		// backstopped by stableIDMatches in DeleteInstanceByStableID — a
		// successor's non-empty row refuses an empty-targetID delete.
		if targetID == "" && m.ghostSupersededByLiveSuccessor(key) {
			m.info().Printf("kill of legacy ghost session %q skipped: a same-title successor was committed mid-kill and owns its lifecycle", req.Title)
			return resolved, nil
		}
		// Same gate as the live-instance branch above: retain + retry ONLY on an
		// UNKNOWN-state teardown, routed through the same session.TeardownStateUnknown
		// classifier (#1917/#2017). ghostCleanup only ever returns an ErrPaneMayBeLive/
		// ErrWorkspaceStateUnknown wrapper or nil today, so this is behavior-preserving —
		// but sharing the predicate keeps this branch from re-introducing the #2017
		// defect (a known-state error misreported as "workspace left intact"): any
		// future known-state error would fall through to deleteSessionRecord instead.
		decoded := data.RestoreArchiveRollbackFence()
		decoded, decodeErr := decoded.RestoreRelocationRecoveryOriginals()
		if decodeErr != nil {
			return resolved, &mutationCommittedError{err: fmt.Errorf("kill of ghost session %q could not decode its cleanup ownership after admission: %w", req.Title, decodeErr)}
		}
		recovery := decoded.Worktree.RelocationRecovery
		descriptorCleanup := recovery != nil && recovery.IdentityKnown &&
			(recovery.State == sessiongit.RelocationRecoveryCleanupReady ||
				recovery.State == sessiongit.RelocationRecoveryCleanupStalled ||
				recovery.State == sessiongit.RelocationRecoveryCleanupFinalizing)
		var lateCleanup <-chan error
		var superseded bool
		teardownErr, lateCleanup, superseded = ghostCleanup(data, req.Title, func(data *session.InstanceData) error {
			return m.persistLateGhostCleanupCheckpoint(repoID, data)
		}, func() bool {
			return targetID == "" && m.ghostSupersededByLiveSuccessor(key)
		})
		if superseded {
			m.info().Printf("kill of legacy ghost session %q skipped: a same-title successor was committed mid-cleanup and owns its lifecycle", req.Title)
			return resolved, nil
		}
		settledDescriptorGhostCleanup = descriptorCleanup && teardownErr == nil && lateCleanup == nil
		if session.TeardownStateUnknown(teardownErr) {
			recovery = data.Worktree.RelocationRecovery
			descriptorStalled := lateCleanup != nil ||
				recovery != nil && recovery.State == sessiongit.RelocationRecoveryCleanupStalled
			if descriptorStalled {
				m.markGhostCleanupStalled(key, targetID)
				if recovery != nil && recovery.State == sessiongit.RelocationRecoveryCleanupStalled {
					if persistErr := m.persistGhostCleanupStall(repoID, data); persistErr != nil {
						teardownErr = errors.Join(teardownErr, fmt.Errorf("persist ghost cleanup stall: %w", persistErr))
					}
				}
				if lateCleanup != nil {
					m.reconcileLateGhostCleanup(repoID, req.Title, key, targetID, lateCleanup)
				}
			}
			// A ghost has no live instance for the poll to visit. A descriptor worker
			// which merely outlived its deadline is not retried: its one definitive
			// result is reconciled above, while the process fence blocks duplicates.
			if descriptorStalled {
				m.warn().Printf("kill of session %q could not complete its ghost teardown; the record is kept, and no second descriptor cleanup may start in this process — restart the daemon before retrying if the first worker does not settle: %v", req.Title, teardownErr)
				return resolved, &mutationCommittedError{err: fmt.Errorf("kill of session %q could not finish tearing it down safely, so its workspace was left intact and its record kept; this one is not retried automatically — restart the daemon before retrying once the cause clears: %w", req.Title, teardownErr)}
			}
			// A ghost has no live instance to carry the needs-operator mark,
			// so its durable row carries it directly: stamp the refusal class
			// that cannot heal without the operator (#8265), and clear a stale
			// one when a different, healable failure now owns the teardown.
			if session.KillCleanupNeedsOperator(teardownErr) {
				data.KillNeedsOperator = session.NewKillNeedsOperatorData(teardownErr, data.Worktree.WorktreePath, nowFunc())
				if persistErr := m.persistGhostCleanupStall(repoID, data); persistErr != nil {
					teardownErr = errors.Join(teardownErr, fmt.Errorf("persist the needs-operator mark: %w", persistErr))
				}
				m.warn().Printf("kill of session %q could not complete its ghost teardown; the record is kept and marked needs-operator — run the kill again once the cause clears: %v", req.Title, teardownErr)
				wayOut := ""
				if verdict, _, _ := session.ForgetKillVerdictData(data); verdict == session.ForgetKillEligible {
					wayOut = ". To end it, " + session.KillForgetRemedy(*data)
				}
				return resolved, &mutationCommittedError{err: fmt.Errorf("kill of session %q could not finish tearing it down safely, so its workspace was left intact and its record kept; it is marked needs-operator — inspect the refusal, then kill the session again once af can prove it: %w%s", req.Title, teardownErr, wayOut)}
			}
			if data.KillNeedsOperator != nil {
				data.KillNeedsOperator = nil
				if persistErr := m.persistGhostCleanupStall(repoID, data); persistErr != nil {
					teardownErr = errors.Join(teardownErr, fmt.Errorf("clear the stale needs-operator mark: %w", persistErr))
				}
			}
			m.warn().Printf("kill of session %q could not complete its ghost teardown; the record is kept, but nothing will retry it automatically (a ghost has no live instance for the poll to visit) — retry the kill once the cause clears: %v", req.Title, teardownErr)
			return resolved, &mutationCommittedError{err: fmt.Errorf("kill of session %q could not finish tearing it down safely, so its workspace was left intact and its record kept; this one is not retried automatically — run the kill again once the cause clears: %w", req.Title, teardownErr)}
		}
	}

	// Re-check before deleting the durable retry handle. A proxy request that
	// passed its pre-spawn fence before the tombstone was committed can finish
	// later; if its exact editor cannot be confirmed stopped, the record must stay
	// so the poll finisher can retry by stable id.
	stage.set("confirming vscode editor teardown")
	if err := m.stopVSCodeForInstance(vscodeKey, targetID); err != nil {
		if settledDescriptorGhostCleanup {
			m.reconcileSettledGhostCleanup(repoID, req.Title, key, targetID)
		}
		return resolved, &mutationCommittedError{err: fmt.Errorf("kill of session %q could not confirm its VS Code editor stopped, so its tombstoned record was kept for a retry: %w", req.Title, err)}
	}

	stage.set("deleting record from storage")
	// Through the one choke point (#1917): it refuses while the teardown's outcome
	// is unknown, so this call site cannot be the one that forgets.
	var evidence session.InstanceData
	if instance != nil {
		evidence = instance.ToInstanceData()
	} else if data != nil {
		evidence = *data
	}
	deleted, err := m.deleteSessionRecord(repoID, req.Title, targetID, teardownErr, evidence)
	if err != nil {
		if settledDescriptorGhostCleanup {
			m.reconcileSettledGhostCleanup(repoID, req.Title, key, targetID)
		}
		// A contended instances flock is retryable and must SAY so (#1917): the
		// tombstone is already durable, so the kill is committed and will be
		// finished either by the user's retry or — with no further input — by
		// finishUserKill on the next poll, which reaches this same delete once
		// this call returns and releases killsInFlight. What must not happen is
		// this call never returning: that is what starved the finisher and made
		// the session undeletable until a daemon restart.
		if errors.Is(err, config.ErrLockTimeout) {
			m.warn().Printf("kill of session %q: the instances record is locked by another agent-factory process; the kill is committed and the daemon will finish it on a later poll: %v", req.Title, err)
			return resolved, &mutationCommittedError{err: fmt.Errorf("kill of session %q could not update its record because another agent-factory process is holding the repo's instances lock; the session is already marked killed and will be reaped automatically — retry if it lingers: %w", req.Title, err)}
		}
		return resolved, &mutationCommittedError{err: fmt.Errorf("failed to delete instance from storage: %w", err)}
	}
	if !deleted {
		m.info().Printf("kill of session %q skipped storage delete: current record has a different instance identity", req.Title)
		return resolved, nil
	}

	m.mu.Lock()
	// An empty targetID is a wildcard under stableIDCompatible — a
	// ghost kill of a legacy no-id record must not untrack whatever live
	// same-key entry a racing title-reuse just tracked. Mirror the
	// --forget-record guard (#8286 review P3-2): current==nil covers the
	// normal ghost kill (key unoccupied) and current==instance covers the
	// live kill; a foreign same-key successor stays tracked for its own
	// lifecycle.
	if current := m.instances[key]; current == nil || current == instance || (targetID != "" && current.ID == targetID) {
		delete(m.instances, key)
		// Same critical section as the record's removal, so the runtime state
		// cannot outlive the session it describes (#3031).
		m.forgetSessionRuntimeStateLocked(repoID, instance)
	}
	m.mu.Unlock()
	return resolved, nil
}

func (m *Manager) SendPrompt(req SendPromptRequest) error {
	_, err := m.SendPromptWithStatus(req)
	return err
}

// SendPromptWithStatus preserves SendPrompt's error contract and additionally
// carries the runtime's closed delivery observation back to command callers.
// It performs no extra wait: local tmux and remote agent-server paths return
// the observation their existing submit already made.
func (m *Manager) SendPromptWithStatus(req SendPromptRequest) (session.PromptDeliveryStatus, error) {
	return m.sendPromptGuarded(req, nil)
}

// sendPromptGuarded is SendPromptWithStatus with an optional send guard. The
// guard runs under the target's op lock on the instance the send is about to
// reach and may refuse it; a sandbox-created task uses it to pin the delivery to
// the session it authorized (#5571 W3.5). It is an argument, not a request
// field: the request is wire data and stays comparable.
// A caller's send refused at the dial is held through sendPromptHeld (#8669).
func (m *Manager) sendPromptGuarded(req SendPromptRequest, guard func(inst *session.Instance, repoID string) error) (session.PromptDeliveryStatus, error) {
	return m.sendPromptAttempt(context.Background(), req, guard)
}

// sendPromptAttempt is sendPromptGuarded withdrawn, with nothing sent, when
// ctx ends before the prompt reaches the transport (a held send whose caller
// left, #8669).
func (m *Manager) sendPromptAttempt(ctx context.Context, req SendPromptRequest, guard func(inst *session.Instance, repoID string) error) (session.PromptDeliveryStatus, error) {
	if req.Prompt == "" {
		return session.PromptCouldNotConfirm, fmt.Errorf("prompt is required")
	}
	// Every return below, up to the AgentServer().SendPrompt at the bottom, fails
	// BEFORE any byte reaches a pane — a resolution/restore failure, or the target
	// racing into teardown. So each is a #2501 pre-flight failure and is tagged
	// notAttempted, so the watch path refunds the rate slot the attempt reserved
	// instead of leaking the per-minute budget over an outage. Only the send
	// itself may have landed, so only it stays charged (see errNotAttempted).
	instance, repoID, title, _, _, err := m.resolveActionSession(req.ID, req.Title, req.RepoID)
	if err != nil {
		// Carry the marker so the tag survives the RPC hop (#2501/#2512); the phrase
		// is natural user text, not an appended token.
		return session.PromptCouldNotConfirm, notAttempted(fmt.Errorf("%w; %s", err, notDeliveredMarker))
	}
	// Canonicalize to the resolved session's title so the killsInFlight gate and
	// delivery target key off the id-resolved identity, not the request's title.
	req.Title = title
	if instance == nil {
		return session.PromptCouldNotConfirm, notAttempted(targetNotRestorableError{title: req.Title})
	}

	key := daemonInstanceKey(repoID, req.Title)
	m.mu.Lock()
	_, killing := m.killsInFlight[key]
	m.mu.Unlock()
	if killing {
		return session.PromptCouldNotConfirm, notAttempted(tearingDownError{title: req.Title})
	}

	opLock := m.opLockFor(key)
	opLock.Lock()
	defer opLock.Unlock()

	m.mu.Lock()
	current := m.instances[key]
	_, killing = m.killsInFlight[key]
	m.mu.Unlock()
	if killing {
		return session.PromptCouldNotConfirm, notAttempted(tearingDownError{title: req.Title})
	}
	if current == nil {
		return session.PromptCouldNotConfirm, notAttempted(fmt.Errorf("target session %q was deleted; prompt not delivered", req.Title))
	}
	if current != instance {
		// Without a stable id the pointer is the only proof of identity, so a
		// replaced id-less row is refused too (#8911, trackedUnderOpLock's rule).
		if instance.ID == "" || current.ID != instance.ID {
			return session.PromptCouldNotConfirm, notAttempted(fmt.Errorf("target session %q changed while preparing prompt; prompt not delivered", req.Title))
		}
		instance = current
	}
	if instance.IsTearingDown() {
		return session.PromptCouldNotConfirm, notAttempted(tearingDownError{title: req.Title})
	}
	if guard != nil {
		if gerr := guard(instance, repoID); gerr != nil {
			return session.PromptCouldNotConfirm, notAttempted(fmt.Errorf("%w; %s", gerr, notDeliveredMarker))
		}
	}
	releaseObservationFence := func() {}
	releaseLimitFence := func() {}
	// Automated deliveries (task spawns) take the authoritative usage-limit
	// fence; a manual send-prompt may be answering the limit picker itself.
	automated := req.TaskOrigin
	if automated {
		// The per-instance fence lets any older pane snapshot publish its derived
		// liveness before this check. The manager fence orders the final read with
		// direct limit publication, while this session's op lock and observation
		// fence keep same-instance lifecycle/observation changes outside the send.
		// Release the manager-wide fence before transport I/O: a wedged target must
		// not block unrelated task deliveries or limit publication daemon-wide.
		testHookTaskPromptBeforeObservationFence()
		releaseObservationFence = instance.HoldAgentObservationSettlement()
		testHookTaskPromptBeforeLimitFence()
		m.accountLimitMu.Lock()
		releaseLimitFence = m.accountLimitMu.Unlock
	}
	livenessErr := taskPromptTargetLivenessError(req.Title, instance.GetLiveness(), automated)
	releaseLimitFence()
	if livenessErr != nil {
		releaseObservationFence()
		return session.PromptCouldNotConfirm, notAttempted(livenessErr)
	}
	// The row can still project a live liveness while the runtime underneath is
	// conclusively gone — the stale-Ready state #8024 left send-prompt answering
	// with tmux's raw exit status (#8025). There is deliberately no liveness
	// PRE-check here: the probe the poll uses conflates any non-timeout
	// has-session failure with absence, so it cannot refuse without being able
	// to refuse a live session (#8025 property 2). The send is attempted
	// exactly as today, and the refusal below fires only on ErrSessionGone —
	// produced solely when tmux's own answer to THIS delivery command proves
	// the absence (submitCommandError's tmuxProvedSessionAbsent classification).
	// A successful send is the user's answer to an attention request. Capture the
	// request BEFORE transport: an agent that raises a new one while the prompt
	// is in flight is asking a question the user never saw, and the keyed clear
	// must leave it alone.
	answered := instance.Attention()
	// Liveness cannot express "owed a stale-pane teardown": a committed retry
	// restores LiveRunning/LiveReady for its owner, and the pane this would
	// reach may still be bound to the deleted inode. The durable flag is the
	// fence — refused here rather than in the liveness guard so the rejection
	// carries notAttempted and the watch path refunds the rate slot (#5371
	// review). Recovery owns the row and retries through its own seam.
	if instance.RebuildTeardownPending() {
		releaseObservationFence()
		return session.PromptCouldNotConfirm, notAttempted(fmt.Errorf(
			"target session %q still owes the teardown of the runtime its rebuilt worktree replaced; prompt not delivered; its recovery retries on its own", req.Title))
	}
	// Resume a paused row before any byte heads for the transport (#5571 W11):
	// the send is the op that wakes it, not the other way around. A resume
	// failure never reached a pane — refundable like every refusal above.
	// This must also precede the dispatch open below: a paused row cannot
	// accept a send at all, and an early return here must not leak a dispatch
	// that no transport ever carried.
	if err := m.ensureRemoteAwake(repoID, instance); err != nil {
		releaseObservationFence()
		return session.PromptCouldNotConfirm, notAttempted(err)
	}
	// Every refusal above ran, so the send is about to transport: a send from
	// another session or a task opens the target's dispatch HERE — before the
	// byte crosses, on the resolved project and instance (never the request's
	// optional scope, which an unscoped send leaves empty). Opening first is
	// the ordering the completion contract needs (Codex on #8254): a finish
	// landing mid-transport closes THIS record rather than reporting
	// unlinked, and no post-send gap can mint an open dispatch behind a
	// completion that already ran. If the transport then proves nothing
	// arrived, the record this send opened is retired below — a pre-existing
	// dispatch is never this send's to close.
	dispatch, dispatchOpened := m.openSendDispatch(repoID, instance, req)
	// A prompt from automation is not the user's answer, and neither is the work
	// it starts (#8926): spend the request's idle spell before the byte crosses,
	// so no Running edge or work evidence it causes can clear the request. Any
	// verdict counts — an unconfirmed send may have arrived. A proven miss is
	// not undone: with no automated turn, no Ready edge re-arms the spell, so
	// the user's first turn of work only re-arms it and their second clears it.
	// Their own prompt, a typed line or a dismissal still clear it at once.
	if answered != nil && automatedSend(req) {
		instance.NoteAutomatedPrompt(answered.SetAt)
	}
	// Deliver through the agent-server (#1592 Phase 2 PR4), not the tmux-shaped
	// Backend method — the daemon's delivery path is runtime-agnostic. SendPrompt
	// is the reliable command path automated deliveries need. This crosses the
	// socket, so its failure is ambiguous ("never sent" vs "sent, reply lost") and
	// is deliberately NOT tagged notAttempted — an ambiguous failure stays charged.
	// A held send's caller may leave during this pre-send capture (#8669).
	confirmation := task.BeginInstanceSendConfirmation(ctx, instance)
	var attemptedAt time.Time
	status, err := instance.SendPromptWithEvidenceCtx(ctx, req.Prompt, sendAttemptClock(confirmation, &attemptedAt))
	releaseObservationFence()
	if attemptedAt.IsZero() && err != nil && ctx.Err() != nil {
		// Withdrawn before the transport: nothing was sent or recorded.
		if dispatchOpened {
			m.closeUndeliveredDispatch(repoID, dispatch.ID)
		}
		return session.PromptNotDelivered, notAttempted(fmt.Errorf("%w: %w; %s", errSendWithdrawn, err, notDeliveredMarker))
	}
	noteRequestRaisedDuringSend(instance, req, answered)
	status = m.promoteUnverifiedSend(instance, status, err, confirmation)
	m.armUnverifiedSendAfter(repoID, instance, req.TaskID, status, err, confirmation, attemptedAt)
	// An unproven send to a remote whose host has stopped answering wakes it
	// now rather than after the poll's 60s probe window, and is settled once the
	// host reconnects (#8417).
	// A dispatch this send opened is handed along: if the settlement later
	// proves the prompt never arrived, that dispatch is retired with it.
	ownedDispatch := ""
	if dispatchOpened && !dispatchUndelivered(status, err) {
		ownedDispatch = dispatch.ID
	}
	m.wakeAfterUnprovenSend(repoID, instance, status, err, confirmation, attemptedAt, ownedDispatch)
	// Delivery evidence changes the row even when liveness does not. Publish it
	// immediately so list clients can distinguish a confirmed miss from #3162's
	// honest could-not-confirm instead of waiting for the status poll.
	if perr := m.persistSettlement(repoID, key, instance); perr != nil {
		m.warn().Printf("prompt delivery evidence for %q: %v", instance.Title, perr)
	}
	if dispatchOpened && dispatchUndelivered(status, err) {
		m.closeUndeliveredDispatch(repoID, dispatch.ID)
	}
	if err != nil {
		// The adoption-discharge refusal is the ONE send-path error that is not
		// ambiguous: NoteAdoptionDelivery returns it only after refusing the
		// write, so this attempt provably delivered nothing and stays refundable
		// (#4984). notAttempted() supplies the wire marker that carries the
		// classification across the control socket to the watch path — a
		// sentinel alone would be flattened to text by net/rpc.
		if errors.Is(err, session.ErrDischargeRefusedDelivery) {
			return status, notAttempted(err)
		}
		// ErrSessionGone is the OTHER send-path error that is not ambiguous
		// (#8025): the tmux layer surfaces it only when tmux's own answer to
		// this very delivery proved the session gone — so the paste provably
		// reached no pane, the attempt delivered nothing, and the honest verdict
		// is the named not-running refusal rather than tmux's raw exit status.
		if errors.Is(err, tmux.ErrSessionGone) {
			return status, notAttempted(sessionNotRunningPromptRefusal(req.Title))
		}
		// A refused or missing endpoint at the dial: no byte left this
		// machine, and the record already reads not delivered (#8669).
		if errors.Is(err, session.ErrEndpointRefused) {
			return status, notAttempted(&refusedSendError{title: req.Title, id: instance.ID, err: err})
		}
		return status, fmt.Errorf("failed to send prompt: %w", err)
	}
	if !automatedSend(req) && status == session.PromptDelivered {
		// A delivered prompt is the user's answer, same as a keystroke into the
		// pane — and the only answer a client with no PTY input can send. A
		// prompt from another session, a task or a mail nudge is automation, not
		// the user (#8926), and PromptNotDelivered (which returns nil) means the
		// answer never arrived. The ambiguous nil-error
		// verdicts (PromptSentUnverified, PromptCouldNotConfirm) prove the RPC
		// completed, not that the pane received the text, so they must not clear
		// the request — only a proven delivery settles the obligation.
		if answered != nil {
			m.queueAttentionClear(instance, answered.SetAt)
		}
	}
	return status, nil
}
