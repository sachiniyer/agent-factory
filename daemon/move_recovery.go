package daemon

import (
	"fmt"
	"sync"

	"github.com/sachiniyer/agent-factory/move"
	"github.com/sachiniyer/agent-factory/session"
)

// moveRecoveryTried remembers the instances this process already tried to
// settle, so a held move is retried once per daemon start — and once after an
// in-process move ends held — rather than on every poll tick.
var moveRecoveryTried sync.Map

// RecoverMoves settles every row left mid-move (#8656) from its record alone,
// as the restart table on move.Phase says. A row whose move is still running in
// this process is skipped: that move holds the session's op lock.
func (m *Manager) RecoverMoves() {
	m.mu.Lock()
	type entry struct {
		key, repoID string
		inst        *session.Instance
	}
	var entries []entry
	for key, inst := range m.instances {
		if inst.Move() != nil {
			repoID, _ := splitDaemonInstanceKey(key)
			entries = append(entries, entry{key, repoID, inst})
		}
	}
	m.mu.Unlock()
	for _, e := range entries {
		if _, done := moveRecoveryTried.Load(e.inst); done {
			continue
		}
		opLock := m.opLockFor(e.key)
		if !opLock.TryLock() {
			continue
		}
		moveRecoveryTried.Store(e.inst, struct{}{})
		if err := m.recoverMove(e.repoID, e.key, e.inst); err != nil {
			m.warn().Printf("move: session %q: %v", e.inst.Title, err)
		}
		opLock.Unlock()
	}
}

// recoverMove carries out the record's recovery for one row. The caller holds
// the session's op lock.
func (m *Manager) recoverMove(repoID, key string, inst *session.Instance) error {
	rec := inst.Move()
	if rec == nil {
		return nil
	}
	action, err := rec.Recovery()
	switch action {
	case move.ActionHold:
		return m.holdMove(repoID, inst, rec, err)
	case move.ActionRelease:
		if rec.Source.Worktree != nil {
			path, rerr := session.ReleaseMovedWorktree(*rec.Source.Worktree, inst.Title, inst.ID)
			if rerr != nil {
				m.warn().Printf("move: session %q: %v; the branch stays checked out there", inst.Title, rerr)
			}
			m.info().Printf("move: session %q: the local worktree it left is at %s", inst.Title, path)
		}
		return m.settleMove(repoID, inst)
	case move.ActionReapThenResume:
		if rerr := session.ReapMoveDestination(inst.Title, rec.Destination); rerr != nil {
			return m.holdMove(repoID, inst, rec, fmt.Errorf("the sandbox could not be confirmed gone, so the local agent was not relaunched: %w", rerr))
		}
	}
	// Resume the source: the row back in its local shape, Lost, with no record —
	// the Lost restore relaunches the agent with its recorded conversation.
	src, err := m.moveSourceRow(repoID, key, inst, rec)
	if err != nil {
		return m.holdMove(repoID, inst, rec, err)
	}
	_ = src.Transition(session.ObserveLiveness(session.LiveLost))
	return m.settleMove(repoID, src)
}

// settleMove clears the record and the fence and persists. A brief the commit
// recorded is then owed through the handoff's own pending-mission delivery.
func (m *Manager) settleMove(repoID string, inst *session.Instance) error {
	inst.SetMove(nil)
	_ = inst.Transition(session.EndMove())
	if inst.PendingHandoffMission() != "" {
		_ = inst.Transition(session.BeginHandoff())
	}
	return m.persistAndPublishInstanceErr(repoID, inst)
}

// holdMove marks the row held — no agent runs, and clients see why in its move
// record — and keeps the record for the next retry.
func (m *Manager) holdMove(repoID string, inst *session.Instance, rec *session.MoveRecord, cause error) error {
	rec.Held = true
	inst.SetMove(rec)
	if err := m.persistAndPublishInstanceErr(repoID, inst); err != nil {
		return fmt.Errorf("move held (%v), and the hold could not be recorded: %w", cause, err)
	}
	return fmt.Errorf("move held: %w", cause)
}

// settleMoveBeforeKill makes a kill of a moving row an ordinary kill (#8656):
// before the commit, the sandbox is reaped by its recorded identity and the
// kill then removes the source exactly as it would a local session; after it,
// the row is the hook session and the kill reaps its sandbox as usual, while
// the local worktree it left stays on disk. A sandbox that cannot be confirmed
// gone refuses the kill, with nothing changed. Returns the instance the kill
// goes on with.
func (m *Manager) settleMoveBeforeKill(repoID, key string, inst *session.Instance) (*session.Instance, error) {
	if inst == nil {
		return nil, nil
	}
	rec := inst.Move()
	if rec == nil {
		return inst, nil
	}
	if rec.Phase == move.PhaseCommitted {
		if rec.Source.Worktree != nil {
			m.info().Printf("kill: session %q had moved to a hook sandbox; the local worktree it left stays at %s", inst.Title, rec.Source.Worktree.WorktreePath)
		}
		inst.SetMove(nil)
		_ = inst.Transition(session.EndMove())
		return inst, nil
	}
	if err := session.ReapMoveDestination(inst.Title, rec.Destination); err != nil {
		return nil, fmt.Errorf("kill of session %q was not started: it is mid-move and its sandbox could not be confirmed gone: %w", inst.Title, err)
	}
	src, err := m.moveSourceRow(repoID, key, inst, rec)
	if err != nil {
		return nil, fmt.Errorf("kill of session %q was not started: its sandbox is gone, but %w", inst.Title, err)
	}
	src.SetMove(nil)
	_ = src.Transition(session.EndMove())
	if err := m.persistAndPublishInstanceErr(repoID, src); err != nil {
		return nil, fmt.Errorf("kill of session %q was not started: its sandbox is gone, but the move's end could not be recorded: %w", inst.Title, err)
	}
	return src, nil
}

// moveSourceRow makes the row the move's source again once its destination is
// gone: the same instance when it is still in the source's shape, otherwise one
// rebuilt from the record (session.MoveSourceData) and put in the map.
func (m *Manager) moveSourceRow(repoID, key string, inst *session.Instance, rec *session.MoveRecord) (*session.Instance, error) {
	if inst.ToInstanceData().BackendType == rec.Source.BackendType {
		return inst, nil
	}
	data := session.MoveSourceData(inst.ToInstanceData(), rec)
	data.Move = nil
	built, err := fromInstanceDataForRefresh(data, loadRestoreContext(repoID, nil))
	if err != nil {
		return nil, fmt.Errorf("the local row could not be rebuilt: %w", err)
	}
	attachSandboxCredentials(m, built)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.instances[key] != inst {
		return nil, fmt.Errorf("the row was replaced during the move's recovery")
	}
	m.instances[key] = built
	return built, nil
}
