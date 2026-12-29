package daemon

import (
	"errors"
	"fmt"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/git"
)

// killTombstonePersist is the durable write persistKillTombstone runs. A package
// var so tests can force the write to fail in isolation — exercising the abort
// that keeps a kill from destroying a session it could not record (#1917) —
// without disturbing any other persist. Mirrors archivePersist's precedent.
// Production points it at the real writer and never reassigns it.
var killTombstonePersist = persistInstanceData

func killTargetStableID(instance *session.Instance, data *session.InstanceData) string {
	if instance != nil {
		return instance.ID
	}
	if data != nil {
		return data.ID
	}
	return ""
}

func (m *Manager) currentInstanceReplaced(key string, target *session.Instance, targetID string) bool {
	if targetID == "" {
		return false
	}
	m.mu.Lock()
	current := m.instances[key]
	m.mu.Unlock()
	return current != nil && current != target && current.ID != "" && current.ID != targetID
}

// movedWhileWaiting reports whether a backend move replaced target while the
// caller waited for its op lock (#8911): the same session, by stable id, under
// a new pointer (hookMoveSteps.swap). The instance the caller holds is the one
// that left, so a kill or a forget must not tear it down or record it.
// moves.isRunning already turns away a kill that arrives during a move; this
// is the move that started and ended while the kill waited for the lock.
func (m *Manager) movedWhileWaiting(key string, target *session.Instance) bool {
	if target == nil || target.ID == "" {
		return false
	}
	m.mu.Lock()
	current := m.instances[key]
	m.mu.Unlock()
	return current != nil && current != target && current.ID == target.ID
}

// errMovedWhileKillWaited is the refusal both kill verbs give for it.
func errMovedWhileKillWaited(title string) error {
	return fmt.Errorf("session %q moved while the kill waited; kill it again", title)
}

// stableIDCompatible reports whether a record's stable ID contradicts an
// expected ID: an empty ID on either side is unknown and contradicts nothing,
// so an empty expectedID is a wildcard and an empty recordID is a legacy
// record that never stored an ID. It is deliberately looser than session's
// stableIDMatches, where an empty expected ID binds only an empty record
// (the ghost-kill case, #8396) — the two are NOT interchangeable.
func stableIDCompatible(recordID, expectedID string) bool {
	return expectedID == "" || recordID == "" || recordID == expectedID
}

// persistKillTombstone writes the kill-intent tombstone (#1108) for the session
// KillSession is about to tear down, so a record surviving a crash or teardown
// failure mid-kill is never classified Lost and restored. It returns the write
// error: the tombstone is the kill's COMMIT POINT, so the caller must abort
// before teardown rather than destroy a session whose kill it could not record.
//
// It was best-effort ("a failed write only degrades to the pre-tombstone crash
// window") — which is no longer a defensible trade now that the write can fail on
// lock contention rather than only on a disk fault (#1917). Without a durable
// tombstone, a daemon that dies between teardown and the record delete reloads a
// non-tombstoned record whose tmux is gone, classifies it Lost, and RESTORES it —
// resurrecting a session the user explicitly killed, in a worktree that teardown
// already deleted. Refusing a kill we cannot record is recoverable; that is not.
//
// The in-memory flag is set only AFTER the write lands, and the tombstone data is
// built without mutating the instance. Marking first would leave a session the
// poll's refreshInstanceStatus routes to finishUserKill — completing, on the next
// tick, the very kill this function just refused, and defeating the abort.
func (m *Manager) persistKillTombstone(repoID string, instance *session.Instance, data *session.InstanceData) error {
	if instance == nil && data == nil {
		return nil
	}
	// The write and the in-memory mark happen under ONE hold of the repo lock, and
	// that atomicity is the whole point (#1917).
	//
	// Every other writer of this repo's records — the status poll's persist above
	// all — takes this same lock and serializes instance.ToInstanceData() under it.
	// Marking AFTER the unlock left a window where a poll could acquire the lock,
	// read the instance while userKilled was still false, and write the tombstone
	// straight back out. A teardown timeout or a crash after that would then leave a
	// surviving record with NO tombstone, which the next daemon reads as Lost and
	// RESTORES — resurrecting a session the user explicitly killed, exactly the
	// outcome the tombstone exists to prevent.
	//
	// Marking inside the hold closes it: a poll either lands before (and we
	// overwrite its record with the tombstone) or after (and it reads userKilled
	// true). A commit point another writer can silently roll back is not one.
	repoStartLock := m.startLockForRepo(repoID)
	repoStartLock.Lock()
	// The row-write lock joins the hold: the pause/resume checkpoints
	// (#5571 W11) snapshot and persist under it WITHOUT the start lock, so a
	// tombstone written only under the start lock could be overtaken by a
	// pause callback that snapshotted userKilled=false — erasing the commit
	// point on disk. Row-write is the innermost leaf, so taking it inside
	// the start lock is the documented direction; the snapshot, the write,
	// AND the in-memory mark all live inside it now, so a serialized pause
	// write either lands before (and this write wins) or reads the mark.
	rowLock := m.rowWriteLockForRepo(repoID)
	rowLock.Lock()
	// The SNAPSHOT is taken under the lock too, not just the mark. Reading it
	// outside would leave the same window one step earlier: a poll could persist
	// between the read and this acquire, and our write would clobber its record with
	// a stale copy. The comment above claimed every writer serializes
	// ToInstanceData() under this lock — true of the others, and it had to be made
	// true of this one.
	var d session.InstanceData
	if instance != nil {
		d = instance.ToInstanceData()
	} else {
		d = *data
	}
	d.UserKilled = true
	if d.KillPending == nil {
		d.KillPending = session.NewKillPendingData(nowFunc())
	}
	err := killTombstonePersist(repoID, d)
	if err == nil && instance != nil {
		instance.StampKillPending(d.KillPending.Since)
		instance.MarkUserKilled()
	} else if err == nil {
		// A ghost's later writes come from data, so the age has to ride on it.
		data.KillPending = d.KillPending
	}
	rowLock.Unlock()
	repoStartLock.Unlock()
	if err != nil {
		m.warn().Printf("failed to persist kill tombstone for %q: %v", d.Title, err)
		return err
	}
	return nil
}

// forgetKillRetry drops a session's retry state. The schedule describes ONE
// tombstone, so it must not outlive it: the key is repo+title, and a later
// session reusing that title would otherwise inherit a retired entry and
// never be finished at all.
func (m *Manager) forgetKillRetry(key string) {
	m.mu.Lock()
	delete(m.killRetries, key)
	m.mu.Unlock()
}

// restartKillRetry makes a session's kill due now, after something changed what
// its attempts were failing on.
func (m *Manager) restartKillRetry(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if retry := m.killRetries[key]; retry != nil {
		retry.Restart()
	}
}

// noteKillRetryFailure books a failed tombstone cleanup against its retry
// schedule and on the row, and logs each distinct cause once.
//
// A cause that may heal backs off and keeps trying, so an outage that ends still
// recovers without a daemon restart (#1122). A cause that cannot heal by
// retrying — a cleanup handle missing something no attempt can supply, or an
// occupant that is not provably this session's — is retired AND marked
// needs-operator on the durable row: it is reported ONCE with what the operator
// can do, then left alone instead of relitigating it every poll (#2737, #8265).
// The record is retained either way; retiring stops the retrying, not the
// retention.
func (m *Manager) noteKillRetryFailure(repoID, key string, instance *session.Instance, err error) {
	// The durable row's stable id belonging to a different instance is as
	// permanent as the refusals the classifier already retires — no retry
	// supplies an id that was never this instance's — so a persist or delete
	// refusal carrying errStorageIdentityChanged books the needs-operator
	// class too, wherever in the finish the swap surfaced (#8265 review).
	if errors.Is(err, errStorageIdentityChanged) {
		err = fmt.Errorf("%w: %v", session.ErrCleanupHandleUnusable, err)
	}
	title := instance.Title
	m.mu.Lock()
	retry := m.killRetries[key]
	if retry == nil {
		retry = &session.CleanupRetry{}
		m.killRetries[key] = retry
	}
	escalate, report := retry.RecordFailure(nowFunc(), err)
	retired, failures := retry.Retired(), retry.Failures()
	m.mu.Unlock()

	// The mark goes first: the way out on the row depends on it. A failure outside
	// the needs-operator class supersedes an older mark — the operator may have
	// resolved the refusal, and a transient cause now owns the retry.
	if !session.KillCleanupNeedsOperator(err) {
		instance.ClearKillNeedsOperator()
	} else if escalate {
		instance.SetKillNeedsOperator(session.NewKillNeedsOperatorData(err, instance.GetWorktreePath(), nowFunc()))
	}
	// The row is written BEFORE the report, so the log's claim and the row agree.
	// A write that fails for the reason already being reported is not worth a
	// second line on every attempt.
	pending, perr := m.recordKillFailure(repoID, instance, err)
	if perr != nil && (escalate || report) {
		m.warn().Printf("session %q: could not persist the state of its pending kill (the row shows it in memory, and the next attempt writes it again): %v",
			title, perr)
	}

	wayOut := ""
	if pending != nil {
		failures = pending.Failures
		// An unreachable host's error already names both ways out.
		var host *killHostError
		if pending.Remedy != "" && !errors.As(err, &host) {
			wayOut = ". To end it, " + pending.Remedy
		}
	}
	switch {
	case retired:
		if escalate {
			m.err().Printf("finishing kill of %q: this cleanup cannot be completed by retrying it, so af has stopped trying "+
				"after %d attempt(s). The record is KEPT so nothing is silently orphaned, and the session is marked "+
				"needs-operator — resolve the cause and restart the daemon, or kill the session again to retry: %v%s",
				title, failures, err, wayOut)
		}
		// Otherwise already reported; stay silent rather than repeat it.
	case escalate:
		m.err().Printf("finishing kill of %q failed %d consecutive times; the cause looks persistent — "+
			"retrying every %s: %v%s", title, failures, session.CleanupRetrySettledInterval(), err, wayOut)
	case report:
		m.warn().Printf("finishing kill of %q: not deleting the record yet (retrying): %v%s", title, err, wayOut)
	}
}

// recordKillFailure puts one failed teardown attempt on the tombstoned row, makes
// it durable, and tells event-driven clients. The returned state is what the row
// now shows, whether or not the write landed. The caller holds the session's kill
// claim.
func (m *Manager) recordKillFailure(repoID string, instance *session.Instance, cause error) (*session.KillPendingData, error) {
	var host *killHostError
	if errors.As(cause, &host) {
		cause = host.facts()
	}
	pending := instance.NoteKillFailure(cause)
	err := m.persistInstanceErr(repoID, instance)
	// Under m.mu with the registry check, as every row publish is: a session
	// dropped meanwhile must not be put back by a late session.updated (#5723).
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.instances[daemonInstanceKey(repoID, instance.Title)] == instance {
		m.publishEvent(agentproto.EventSessionUpdated, instance.ToInstanceData())
	}
	return pending, err
}

// finishUserKill completes the teardown of a session whose record carries the
// kill-intent tombstone (#1108): the previous KillSession was interrupted by a
// daemon crash or a teardown error after the tombstone write. Mirrors the tail
// of KillSession — best-effort Kill, targeted record delete, map removal, and
// the root kill grace window (#1844) — and retries on the next poll if the
// record delete fails. Skips while an explicit KillSession for the same session
// is still in flight. Anything KillSession's tail learns to do after the
// tombstone write belongs here too: the tombstone means the user's kill is
// already committed, so the two paths must reach the same end state.
func (m *Manager) finishUserKill(repoID string, instance *session.Instance) {
	key := daemonInstanceKey(repoID, instance.Title)
	m.mu.Lock()
	if _, busy := m.killsInFlight[key]; busy {
		m.mu.Unlock()
		return
	}
	// Retrying a retained tombstone is paced, and a tombstone that cannot be
	// completed by retrying is not retried at all. This used to run on every
	// status poll — once a second, forever, for a cause that could not heal
	// (#2737).
	retry := m.killRetries[key]
	if retry != nil && !retry.Due(nowFunc()) {
		m.mu.Unlock()
		return
	}
	if m.killHostWakeRunningLocked(repoID, instance) {
		m.mu.Unlock()
		return
	}
	m.killsInFlight[key] = struct{}{}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.killsInFlight, key)
		m.mu.Unlock()
	}()

	// TryLock, not Lock: this runs on the poll goroutine, which must not
	// stall behind a concurrent slow operation on this session; the next
	// poll retries. (A KillSession in flight was already skipped above, so
	// contention here is only a still-releasing lock.)
	opLock := m.opLockFor(key)
	if !opLock.TryLock() {
		return
	}
	defer opLock.Unlock()

	m.mu.Lock()
	current := m.instances[key]
	m.mu.Unlock()
	if current != instance {
		return
	}

	// Match KillSession's post-tombstone editor teardown. The kill is already
	// committed, so even when the workspace teardown remains unknown and the
	// record is retained for another retry, no daemon-owned editor should keep
	// serving it. Stop twice to close the same proxy-spawn race KillSession does:
	// UserKilled blocks new spawns, and the second confirmed stop catches one that
	// passed the check just before the tombstone became visible. Both happen before
	// record deletion so an unknown outcome keeps the stable-id retry handle.
	if err := m.stopVSCodeForInstance(key, instance.ID); err != nil {
		// Paced like the record-delete failure below: a persistent editor cleanup
		// failure is the same once-per-poll hot loop this scheduler exists to bound
		// (#2737), just reached by a different return.
		m.noteKillRetryFailure(repoID, key, instance,
			fmt.Errorf("VS Code editor teardown remains unknown: %w", err))
		return
	}

	if retry == nil {
		// The first attempt only. The row counts the later ones, and a cause that
		// changes is logged as it is booked (#8381).
		m.warn().Printf("finishing interrupted kill of session %q (tombstoned record survived its teardown)", instance.Title)
	}
	// Re-establish missing repo-gone cleanup authorization before retrying the
	// teardown (#3278 review). The tombstone may have committed while the
	// origin was present and the origin deleted before this retry; the
	// explicit-kill path re-derives authorization on entry, and without the
	// same step here the archived-origin teardown recheck refuses every poll
	// and this retry loop can never converge. A no-op for everything but an
	// archived, local, record-free instance.
	if err := m.prepareDirectRepoGoneKillCleanup(repoID, instance.Title, instance); err != nil {
		m.noteKillRetryFailure(repoID, key, instance,
			fmt.Errorf("could not re-establish repo-gone cleanup authorization: %w", err))
		return
	}
	// Kill's own best-effort handling already swallows every failure tmux or git
	// ANSWERED with, so anything that reaches here is a teardown that could not be
	// completed SAFELY — a pane whose liveness is unknown, or a worktree whose
	// removal was cut off mid-delete. Deleting the record anyway would strand the
	// worktree and take away the user's only handle on it, so keep the record and
	// let the next poll try again: this loop IS the retry, and it is the reason a
	// bounded teardown does not need a daemon restart to converge (#1917).
	// Match explicit KillSession's pre-unlink durability fence. A retained
	// tombstone can reach this retry with cleanup_ready still live; installing the
	// checkpoint before Kill ensures descriptor cleanup persists
	// cleanup_finalizing before removing the archive root. The post-Kill persist
	// below is too late to close that crash window.
	restoreCheckpoint := instance.SetRepoGoneFinalizationCheckpoint(func() error {
		return m.persistInstanceErr(repoID, instance)
	})
	// Trusting: this retry sits inside killsInFlight + the per-session op-lock
	// acquired above for the whole call, which rules out a same-name
	// replacement appearing mid-teardown (#3413) — same guarantee as
	// killSessionRequestedBy. Without this, a tombstoned kill whose survivor
	// carries a newer generation than any captured predecessor would take the
	// empty-cohort refusal on every automatic retry and never converge,
	// leaving the tombstone stranded until the user manually kills again
	// (Codex on #3583).
	teardownErr := instance.KillTrustingOwnLifecycleLock()
	restoreCheckpoint()
	if !session.TeardownStateUnknown(teardownErr) {
		// A settled live teardown may have consumed the only in-memory copy of a
		// cleanup-ready relocation record. Make that settlement durable before the
		// editor/delete tail, matching explicit KillSession; otherwise a daemon exit
		// after either tail failure reloads the stale record against an absent archive.
		if err := m.persistInstanceErr(repoID, instance); err != nil {
			m.noteKillRetryFailure(repoID, key, instance,
				fmt.Errorf("could not persist the settled live teardown: %w", err))
			return
		}
	} else {
		teardownErr = explainKillWake(instance, teardownErr)
		// Deferred so it starts after the failure below is booked: a wake that
		// succeeds clears that schedule, and the next poll retries at once.
		defer m.wakeKilledHost(repoID, key, instance, teardownErr)
	}
	if err := m.stopVSCodeForInstance(key, instance.ID); err != nil {
		m.noteKillRetryFailure(repoID, key, instance,
			fmt.Errorf("could not confirm the VS Code editor stopped: %w", err))
		return
	}
	if session.TeardownStateUnknown(teardownErr) {
		// deleteSessionRecord below would refuse on this too (#1917). Booking the
		// teardown's own error instead keeps its preamble off the row.
		m.noteKillRetryFailure(repoID, key, instance, teardownErr)
		return
	}
	// Through the one choke point (#1917): it refuses while the teardown's outcome
	// is unknown, so this loop keeps the record and retries instead of orphaning the
	// workspace. This loop IS the retry.
	deleted, err := m.deleteSessionRecord(repoID, instance.Title, instance.ID, teardownErr,
		instance.ToInstanceData())
	if err != nil {
		m.noteKillRetryFailure(repoID, key, instance, err)
		return
	}
	if !deleted {
		// The identity refusal is the record's way of saying this row no longer
		// belongs to this instance: the on-disk row's id can never equal the
		// tombstoned instance's again, so the refusal cannot heal — book it
		// through the needs-operator class rather than retrying it every poll
		// (#8265).
		m.noteKillRetryFailure(repoID, key, instance, differentInstanceIdentityRefusal())
		return
	}
	m.forgetKillRetry(key)
	removed := false
	m.mu.Lock()
	if m.instances[key] == instance {
		delete(m.instances, key)
		m.forgetSessionRuntimeStateLocked(repoID, instance)
		removed = true
	}
	m.mu.Unlock()
	if removed {
		// Explicit RPC kills publish this from control_server after their
		// synchronous delete. A tombstone completed by the poll has no wrapper to
		// do that, so publish at the point its durable row and authoritative map
		// entry actually disappear. Stable-id payloads keep a delayed event from
		// removing a replacement that reused the title.
		m.publishEvent(agentproto.EventSessionKilled, session.InstanceData{ID: instance.ID, Title: instance.Title})
	}
}

// differentInstanceIdentityRefusal is booked when the durable row for a
// tombstoned title names a different instance id than the instance that was
// killed — the record this teardown can act on is not this instance's, and no
// retry makes it so: the id on disk cannot change back. It carries
// ErrCleanupHandleUnusable so the paced retry retires the row as
// needs-operator instead of relitigating identical inputs forever (#8265).
func differentInstanceIdentityRefusal() error {
	return fmt.Errorf(
		"%w: current record has a different instance identity; not deleting it",
		session.ErrCleanupHandleUnusable,
	)
}

// retainedKillTeardownError renders the committed-error text for a teardown
// whose outcome is unknown — the record is kept either way, but the retry
// claim differs by class: a healable cause is retried automatically on every
// poll, while a cleanup handle that cannot be rebuilt is retried exactly once
// more — the next poll's finishUserKill attempt, after which the unusable
// cause retires the retry (#2737) — and must not promise a retry schedule that
// does not exist (#6791). The refusal's own text names the way out in both
// cases; a pending kill that settled a remedy (the forget-record way out,
// #8265) has it appended, as the retry loop's report does.
func (m *Manager) retainedKillTeardownError(title string, teardownErr error, pending *session.KillPendingData) *mutationCommittedError {
	wayOut := ""
	if pending != nil && pending.Remedy != "" {
		wayOut = ". To end it, " + pending.Remedy
	}
	if session.CleanupHandleUnusable(teardownErr) {
		m.warn().Printf("kill of session %q could not complete its teardown; the record is kept, the daemon tries it once more on the next poll, and its cleanup handle cannot be repaired by retrying it: %v", title, teardownErr)
		return &mutationCommittedError{err: fmt.Errorf("kill of session %q could not finish tearing it down safely, so its workspace was left intact and its record kept; the daemon makes one more attempt on its next poll and then stops — its cleanup handle cannot be repaired by retrying: %w%s", title, teardownErr, wayOut)}
	}
	if git.IsWorktreeIdentityMismatch(teardownErr) {
		m.warn().Printf("kill of session %q could not complete its teardown; the occupant at its worktree path is not provably this session's, the record is kept, and the daemon tries it once more before marking it needs-operator: %v", title, teardownErr)
		return &mutationCommittedError{err: fmt.Errorf("kill of session %q could not finish tearing it down safely: the occupant at its recorded worktree path is not provably this session's, so af will not delete it. Its record is kept; the daemon makes one more attempt on its next poll and then marks the session needs-operator — inspect the path, then kill the session again once af can prove it: %w%s", title, teardownErr, wayOut)}
	}
	m.warn().Printf("kill of session %q could not complete its teardown; the record is kept and the daemon will retry it: %v", title, teardownErr)
	return &mutationCommittedError{err: fmt.Errorf("kill of session %q could not finish tearing it down safely, so its workspace was left intact; the kill is recorded and will be retried automatically: %w%s", title, teardownErr, wayOut)}
}
