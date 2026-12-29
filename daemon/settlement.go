package daemon

import (
	"fmt"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/session"
)

// settleOwedEntry identifies a session whose settlement write did not land, so
// the poll can retry it. Keyed elsewhere by stable instance identity; the pointer
// is what proves the row has not been replaced since.
type settleOwedEntry struct {
	repoID   string
	key      string
	instance *session.Instance
}

// dischargeRetryEntry holds a stand-down discharge whose durable marker-CLEAR did
// not land, so the poll can re-run it. Keyed by stable instance identity like
// settleOwed but carried in its OWN map (m.dischargeOwed): a generic settlement's
// recordSettlementWrite must not retire it, since the whole-row write that ret the
// generic retry re-writes the restored marker along with the row and would lose
// the clear while disk still carries it. marker is the obligation's identity —
// the flush re-runs the discharge only while THIS marker is still the one the
// stand-down failed to clear, so a marker filed after the stand-down is not
// clobbered.
type dischargeRetryEntry struct {
	repoID   string
	key      string
	instance *session.Instance
	marker   *session.PendingOnCompleteData
}

// A SETTLEMENT is the write that records the outcome of an irreversible step —
// the class of persist in this package that may not be best-effort.
//
// persistInstance's contract is that a dropped write is a checkpoint "the next
// poll/tick will re-attempt". That holds for status, and only for status: the
// poll's change detection (persistPollChange) covers liveness and the limit reset
// time and nothing else. Any other fact a settlement carries is invisible to it,
// so a lost write survives every later writer and is repaired only by the
// whole-state shutdown checkpoint — which the unclean exit that makes the
// divergence matter is exactly what skips.
//
// What that costs depends on the fact:
//
//   - a handoff's PendingHandoffMission is a standing instruction, so losing its
//     clear leaves a stale replacement fence. Mission-scoped ambiguity now blocks
//     automatic replay, but an operator could still retry work the agent ran;
//   - a recovery's branchCreatedByUs says af created this branch and may delete
//     it, so losing the flip leaves an af-* branch nothing will ever clean up
//     (#2883, and the outcome #1841 named).
//
// So settlement writes are durable AND retried: the failure reaches the caller
// instead of a log line, and the row joins a retry set the poll drains until the
// write lands. It announces like every other committed change (#2782) — memory
// has already moved, whether or not disk agreed yet.
func (m *Manager) persistSettlement(repoID, key string, instance *session.Instance) error {
	// Bookkeeping belongs to the SAME repo-ordered critical section as the write.
	// If it happened after unlock, an older successful checkpoint could resume
	// late and erase the retry obligation from a newer failed settlement.
	repoStartLock := m.startLockForRepo(repoID)
	repoStartLock.Lock()
	err := m.writeSettlement(repoID, key, instance)
	repoStartLock.Unlock()
	return settlementError(instance, err)
}

// persistSettlementUnderAdmission is persistSettlement for a caller that already
// holds the repository's worktree admission lock, which sits to the RIGHT of the
// start lock in the documented order (startLockForRepo): taking the start lock
// from there is the #6197 inversion. The bookkeeping stays in the same critical
// section as the write as far as the row is concerned, because the restore/recover
// op fence the caller runs under excludes every other settlement writer of it; see
// persistUnderAdmission.
func (m *Manager) persistSettlementUnderAdmission(repoID, key string, instance *session.Instance) error {
	return settlementError(instance, m.writeSettlement(repoID, key, instance))
}

// writeSettlement is the write, announcement and retry bookkeeping of a
// settlement. The caller owns the ordering: the start lock for persistSettlement,
// the op fence under admission for persistSettlementUnderAdmission.
func (m *Manager) writeSettlement(repoID, key string, instance *session.Instance) error {
	// Snapshot and write in the row-write lock, so this snapshot orders against
	// the admission writers whichever path reached it (#6210).
	rowLock := m.rowWriteLockForRepo(repoID)
	rowLock.Lock()
	data := instance.ToInstanceData()
	err := persistInstanceData(repoID, data)
	rowLock.Unlock()
	m.publishEvent(agentproto.EventSessionUpdated, data)
	m.recordSettlementWrite(repoID, key, instance, err)
	return err
}

func settlementError(instance *session.Instance, err error) error {
	if err != nil {
		return fmt.Errorf(
			"the settled state for %q could not be written to disk "+
				"(the daemon retries it on its poll; an unclean exit before it lands would lose this outcome): %w",
			instance.Title, err)
	}
	return nil
}

// prepareRuntimeReplacement durably retires facts owned by the predecessor at
// the replacement's ConfirmLive boundary. Production Recover and Respawn
// implementations confirm the fresh runtime live before returning, so clearing
// and persisting only after they return leaves a crash window: restart sees the
// new process, classifies it as a reattach, and reloads predecessor evidence.
//
// The ordinary post-operation noteRuntimeReplaced call remains necessary. A
// slow remote replacement can accumulate fresh transport observations after
// this boundary reset and before it returns; the post-success reset retires
// those in-memory observations, while this settlement makes the fence safe.
func (m *Manager) prepareRuntimeReplacement(repoID, key string, instance *session.Instance) error {
	m.noteRuntimeReplaced(repoID, instance)
	// A restore landing on a replacement runtime ends a still-in-flight task
	// run as interrupted (#4222). The end belongs in THIS settlement: the
	// transition's own interrupt lands only in memory, and a daemon exit
	// between this boundary write and the post-recovery persist would
	// otherwise reload TaskRunActive=true on the replacement's own verified
	// identity — verified, because this write is exactly what published it —
	// and let its first idle edge complete the run for on_complete. Scoped to
	// OpRestoring by the callee; a limit-resume boundary replays the prompt.
	// The stamp stays one-shot so the post-recovery noteRuntimeReplaced
	// reports the outcome exactly once.
	instance.InterruptTaskRunForRestoreBoundary()
	// Runs at the respawn's live boundary, inside Recover/Respawn, which every
	// caller reaches while holding the repository's worktree admission lock —
	// or, for a non-local backend, under the operation fence alone — so the
	// start lock must not be taken here (#6197, #6880).
	if err := m.persistSettlementUnderAdmission(repoID, key, instance); err != nil {
		return fmt.Errorf("the predecessor runtime could not be retired before its replacement became live: %w", err)
	}
	return nil
}

func (m *Manager) persistRuntimeReplacement(repoID, title string, instance *session.Instance) {
	if err := m.persistSettlement(repoID, daemonInstanceKey(repoID, title), instance); err != nil {
		m.warn().Printf("restored remote session %q with predecessor evidence cleared in memory but not yet on disk: %v", title, err)
	}
}

// testHookRecordSettlementWrite runs at the top of recordSettlementWrite,
// before it takes the global manager lock m.mu — the exact point the row-write
// leaf contract (rowWriteLockForRepo) covers: that lock is the innermost lock and
// must never be held while acquiring another daemon lock. Tests pin the caller
// here to probe whether the row-write lock has been released first. No-op in
// production.
var testHookRecordSettlementWrite = func() {}

// recordSettlementWrite keeps a failed whole-row write eligible for poll retry,
// or retires an older obligation when a later whole-row write subsumes it. Every
// production caller invokes it before releasing the repo start lock that ordered
// the corresponding write, so completion scheduling cannot invert those facts.
func (m *Manager) recordSettlementWrite(repoID, key string, instance *session.Instance, err error) {
	testHookRecordSettlementWrite()
	owedKey := stableSessionKey(repoID, instance)
	m.mu.Lock()
	if err != nil {
		if m.settleOwed == nil {
			m.settleOwed = make(map[string]settleOwedEntry)
		}
		m.settleOwed[owedKey] = settleOwedEntry{repoID: repoID, key: key, instance: instance}
	} else {
		delete(m.settleOwed, owedKey)
	}
	m.mu.Unlock()
}

// FlushOwedSettlements retries settlement writes that did not land, so a
// transient failure self-heals within a poll tick instead of leaving the next
// daemon to load an outcome that never happened. Driven from the daemon poll, and
// a no-op in the overwhelmingly common case where no write ever failed.
func (m *Manager) FlushOwedSettlements() {
	m.mu.Lock()
	m.flushOwedSettlementsHolding()
}

// flushOwedSettlementsHolding is FlushOwedSettlements for a caller that already
// holds m.mu; it releases the lock. The final save takes m.mu itself first, so
// it can log the wait for the lock as its own step (#8861).
func (m *Manager) flushOwedSettlementsHolding() {
	owed := make([]settleOwedEntry, 0, len(m.settleOwed))
	for _, entry := range m.settleOwed {
		owed = append(owed, entry)
	}
	discharges := make([]dischargeRetryEntry, 0, len(m.dischargeOwed))
	for _, entry := range m.dischargeOwed {
		discharges = append(discharges, entry)
	}
	m.mu.Unlock()

	for _, entry := range owed {
		m.mu.Lock()
		registered := m.instances[entry.key] == entry.instance
		if !registered {
			delete(m.settleOwed, stableSessionKey(entry.repoID, entry.instance))
		}
		m.mu.Unlock()
		// The row is gone (killed) or a successor took its key. Its record is being
		// deleted or belongs to another instance now, so writing this snapshot back
		// would fight whatever removed it — and there is nothing left to settle
		// either way, because a tombstone outranks every other marker on load
		// (session.FromInstanceData).
		if !registered {
			continue
		}
		if err := m.flushOneOwedSettlement(entry); err != nil {
			m.warn().Printf("settlement retry for %q: %v", entry.instance.Title, err)
		}
	}
	for _, entry := range discharges {
		m.mu.Lock()
		registered := m.instances[entry.key] == entry.instance
		if !registered {
			delete(m.dischargeOwed, stableSessionKey(entry.repoID, entry.instance))
		}
		m.mu.Unlock()
		if !registered {
			continue
		}
		if err := m.flushDischargeRetry(entry); err != nil {
			m.warn().Printf("discharge retry for %q: %v", entry.instance.Title, err)
		}
	}
}

// flushOneOwedSettlement retries one owed write, but only while the session
// is between operations.
//
// A retry is a WHOLE-ROW write of live memory, so running it inside another
// session transaction would checkpoint that transaction's half-built state. A
// second handoff is the concrete case: it raises OpReplacing and rewrites Program
// BEFORE it records its own mission marker, and disk strips the transient op — so
// a retry landing in that window stores the incoming agent as settled with no
// obligation at all, and a crash before the real checkpoint loses that takeover
// brief entirely. Trading a duplicated mission for a lost one is not a fix.
//
// The per-session op lock is what actually serializes this, because that is the
// lock every lifecycle operation holds for its whole transaction; the in-flight-op
// re-check under it is the same fence persistPollChange puts in front of the only
// other poll-driven whole-row write. TryLock, never Lock: the poll goroutine must
// not stall behind a slow teardown, and a skipped retry costs nothing — the
// obligation stays owed for the next tick, and a newer settlement on the same row
// discharges it outright.
func (m *Manager) flushOneOwedSettlement(entry settleOwedEntry) error {
	opLock := m.opLockFor(entry.key)
	if !opLock.TryLock() {
		return nil
	}
	defer opLock.Unlock()

	// Re-verify under the lock. Registration can change while the lock is acquired,
	// and an op raised outside it must not be flattened by this write.
	m.mu.Lock()
	registered := m.instances[entry.key] == entry.instance
	m.mu.Unlock()
	if !registered || entry.instance.GetInFlightOp() != session.OpNone {
		return nil
	}
	return m.persistSettlement(entry.repoID, entry.key, entry.instance)
}
