package daemon

import (
	"fmt"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/move"
	"github.com/sachiniyer/agent-factory/session"
)

// moveTracker is the Manager's backend-move state (#8656). running names the
// rows whose move runs in this process (a kill answers those at once instead of
// waiting on the move's op lock); retries is the backoff of rows recovery could
// not settle yet; recovering is the rows a recovery goroutine is working on.
// Every entry is dropped once its move settles or its row is gone.
type moveTracker struct {
	mu         sync.Mutex
	running    map[string]bool
	retries    map[string]*moveRetry
	recovering map[string]bool
}

type moveRetry struct {
	attempts int
	next     time.Time
}

// begin marks key's move as running in this process; false when one already is.
func (t *moveTracker) begin(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.running[key] {
		return false
	}
	if t.running == nil {
		t.running = map[string]bool{}
	}
	t.running[key] = true
	return true
}

func (t *moveTracker) end(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.running, key)
}

func (t *moveTracker) isRunning(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.running[key]
}

// claim reserves key for one recovery attempt when none is in flight, its move
// is not running here, and its backoff has passed.
func (t *moveTracker) claim(key string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.running[key] || t.recovering[key] {
		return false
	}
	if r := t.retries[key]; r != nil && now.Before(r.next) {
		return false
	}
	if t.recovering == nil {
		t.recovering = map[string]bool{}
	}
	t.recovering[key] = true
	return true
}

// settle releases the claim: a settled move drops its retry state, an
// unsettled one backs off the way the Lost restore does.
func (t *moveTracker) settle(key string, settled bool, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.recovering, key)
	if settled {
		delete(t.retries, key)
		return
	}
	if t.retries == nil {
		t.retries = map[string]*moveRetry{}
	}
	r := t.retries[key]
	if r == nil {
		r = &moveRetry{}
		t.retries[key] = r
	}
	r.attempts++
	r.next = now.Add(lostRestoreBackoff(r.attempts))
}

// prune drops retry state for rows that are no longer moving.
func (t *moveTracker) prune(moving map[string]bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key := range t.retries {
		if !moving[key] {
			delete(t.retries, key)
		}
	}
}

// idle reports whether no recovery goroutine is running (for tests).
func (t *moveTracker) idle() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.recovering) == 0
}

// RecoverMoves settles every row left mid-move (#8656) from its record alone,
// as the restart table on move.Phase says. It runs from the poll loop but does
// the work off it: a recovery may run delete_cmd (bounded by the hook runtime's
// delete timeout, 60s) and git, so each row gets its own goroutine, one at a
// time per row. A row whose move runs in this process is skipped; one that
// could not be settled — a reap not confirmed — is retried with the Lost
// restore's backoff, without a daemon restart.
func (m *Manager) RecoverMoves() {
	type entry struct {
		key, repoID string
		inst        *session.Instance
	}
	var entries []entry
	moving := map[string]bool{}
	m.mu.Lock()
	for key, inst := range m.instances {
		if inst.Move() != nil {
			repoID, _ := splitDaemonInstanceKey(key)
			entries = append(entries, entry{key, repoID, inst})
			moving[key] = true
		}
	}
	m.mu.Unlock()
	m.moves.prune(moving)
	now := time.Now()
	for _, e := range entries {
		if !m.moves.claim(e.key, now) {
			continue
		}
		go m.recoverMoveEntry(e.repoID, e.key, e.inst)
	}
}

func (m *Manager) recoverMoveEntry(repoID, key string, inst *session.Instance) {
	settled := false
	defer func() { m.moves.settle(key, settled, time.Now()) }()
	opLock := m.opLockFor(key)
	if !opLock.TryLock() {
		return
	}
	defer opLock.Unlock()
	m.mu.Lock()
	current := m.instances[key]
	m.mu.Unlock()
	if current != inst {
		return
	}
	if err := m.recoverMove(repoID, key, inst); err != nil {
		m.warn().Printf("move: session %q: %v", inst.Title, err)
		return
	}
	settled = true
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
	m.removeMoveLeftovers(inst, inst.Move())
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
		m.removeMoveLeftovers(inst, rec)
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
	m.removeMoveLeftovers(src, rec)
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
	m.mu.Lock()
	replaced := m.instances[key] != inst
	m.mu.Unlock()
	if replaced {
		return nil, fmt.Errorf("the row was replaced during the move's recovery")
	}
	// Built with the record still on it, so the load starts nothing: the
	// caller lowers the fence, and the Lost restore relaunches the agent once.
	built, err := fromInstanceDataForRefresh(session.MoveSourceData(inst.ToInstanceData(), rec), loadRestoreContext(repoID, nil))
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

// removeMoveLeftovers removes a settled move's snapshot bundle directory (it
// holds the session's uncommitted work) and the snapshot ref a crash may have
// left in the user's repository. Best effort: a failure is logged, never a
// reason to keep the move unsettled.
func (m *Manager) removeMoveLeftovers(inst *session.Instance, rec *session.MoveRecord) {
	repo := ""
	if rec != nil && rec.Source.Worktree != nil {
		repo = rec.Source.Worktree.RepoPath
	}
	dir, err := moveTempDirPath(inst.ID)
	if err != nil {
		dir = ""
	}
	if err := move.RemoveLeftovers(repo, inst.ID, dir); err != nil {
		m.warn().Printf("move: session %q: removing what the move left behind: %v", inst.Title, err)
	}
}
