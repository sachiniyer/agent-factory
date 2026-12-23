package daemon

import (
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

// deferredFlipMaxAge bounds how long a running↔ready flip may sit in memory
// before the poll writes it (#6976). A flip costs a whole-file read-modify-
// write of its project's instances file, so on a home with thousands of
// archived rows a session that flips every few seconds kept the daemon busy
// rewriting rows nothing reads back; with this bound a repo's flips cost at
// most one write per interval, whatever their number.
const deferredFlipMaxAge = 30 * time.Second

// deferredFlips holds the rows whose last running↔ready flip is published
// but not yet written. A leaf lock: nothing is acquired while it is held.
type deferredFlips struct {
	mu    sync.Mutex
	since map[string]deferredFlip
}

type deferredFlip struct {
	repoID   string
	instance *session.Instance
	since    time.Time
}

// deferrableFlip reports whether a poll write that moves a row from before to
// data.Liveness may wait for the batched flush instead of landing now. Only a
// flip between the two healthy idle states of a local row qualifies, and only
// on a row nothing after a restart reads its stored liveness for: the
// restarted daemon re-derives running or ready from the pane on its first
// tick. A task run's slot count, an owed on_complete (whose adoption evidence
// is last_pane_churn_at), a pending handoff, account swap or kill, and a
// startup-unknown row each read the stored record, so their flips are written
// at once, as before. The caller has already established that no other
// durable field changed.
func deferrableFlip(before session.Liveness, data session.InstanceData) bool {
	idle := func(l session.Liveness) bool { return l == session.LiveRunning || l == session.LiveReady }
	return idle(before) && idle(data.Liveness) && data.UsesLocalTmux() &&
		!data.TaskRunActive && data.PendingOnComplete == nil &&
		data.PendingHandoffMission == "" && data.PendingAccountSwap == nil &&
		data.KillPending == nil && !data.StartupStateUnknown && !data.UserKilled
}

// note records that instance holds a flip its file does not. The first
// unwritten flip's time is kept, so a row that flips every tick is still
// written once per deferredFlipMaxAge.
func (d *deferredFlips) note(repoID, key string, instance *session.Instance) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if prior, ok := d.since[key]; ok && prior.instance == instance {
		return
	}
	if d.since == nil {
		d.since = make(map[string]deferredFlip)
	}
	d.since[key] = deferredFlip{repoID: repoID, instance: instance, since: nowFunc()}
}

// clear forgets key's flip once a write carried instance's current row.
func (d *deferredFlips) clear(key string, instance *session.Instance) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if prior, ok := d.since[key]; ok && prior.instance == instance {
		delete(d.since, key)
	}
}

// due returns, per repo, every deferred row of each repo holding a flip older
// than deferredFlipMaxAge (all of them when force), so one write carries all
// of a repo's flips.
func (d *deferredFlips) due(now time.Time, force bool) map[string]map[string]*session.Instance {
	d.mu.Lock()
	defer d.mu.Unlock()
	dueRepos := make(map[string]bool)
	for _, f := range d.since {
		if force || now.Sub(f.since) >= deferredFlipMaxAge {
			dueRepos[f.repoID] = true
		}
	}
	out := make(map[string]map[string]*session.Instance, len(dueRepos))
	for key, f := range d.since {
		if dueRepos[f.repoID] {
			if out[f.repoID] == nil {
				out[f.repoID] = make(map[string]*session.Instance)
			}
			out[f.repoID][key] = f.instance
		}
	}
	return out
}

// flushDeferredFlips writes the deferred flips that are due, one write per
// repo, under the ordering the poll writer itself takes: the repo start lock,
// then the row-write lock, with each row's op axis re-checked and its whole
// projection re-read under them. A row an operation now holds is left to that
// operation's own write; a row that is no longer tracked, or has left the two
// idle states, was written by whatever moved it and is dropped. The flip was
// published when it happened, so nothing is published here. A failed write
// keeps the rows for the next pass.
func (m *Manager) flushDeferredFlips(force bool) {
	for repoID, rows := range m.deferredFlips.due(nowFunc(), force) {
		repoStartLock := m.startLockForRepo(repoID)
		repoStartLock.Lock()
		m.mu.Lock()
		for key, instance := range rows {
			if m.instances[key] != instance {
				m.deferredFlips.clear(key, instance)
				delete(rows, key)
			}
		}
		m.mu.Unlock()
		// The row-write lock is a leaf (rowWriteLockForRepo): no daemon lock
		// is taken while it is held.
		rowLock := m.rowWriteLockForRepo(repoID)
		rowLock.Lock()
		var batch []session.InstanceData
		var keys []string
		for key, instance := range rows {
			if instance.GetInFlightOp() != session.OpNone {
				continue
			}
			data := instance.ToInstanceData()
			if data.InFlightOp != session.OpNone {
				continue
			}
			if data.Liveness != session.LiveRunning && data.Liveness != session.LiveReady {
				m.deferredFlips.clear(key, instance)
				continue
			}
			batch = append(batch, data)
			keys = append(keys, key)
		}
		var errs []error
		var fileErr error
		if len(batch) > 0 {
			errs, fileErr = persistInstancesData(repoID, batch)
		}
		rowLock.Unlock()
		if fileErr != nil {
			m.warn().Printf("failed to persist %d deferred status changes (will retry): %v", len(batch), fileErr)
		} else {
			for k, key := range keys {
				if errs[k] != nil {
					m.warn().Printf("failed to persist deferred status for %q: %v", batch[k].Title, errs[k])
				}
				// A refused row (gone from storage, or its title now another
				// session's) cannot be written by retrying either. Cleared
				// under the start lock, so a flip noted after this write is kept.
				m.deferredFlips.clear(key, rows[key])
			}
		}
		repoStartLock.Unlock()
	}
}
