package daemon

import (
	"errors"
	"sync"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// reattachConcurrency bounds how many restored sandbox rows dial their
// transport at once, so a daemon with many off-box sessions does not open every
// ssh connection in the same instant.
const reattachConcurrency = 8

// reattachRestoredRuntimes re-binds every restored ssh/sandbox/hook row that
// persisted a runtime identity to its still-running agent-server (#5571 W1.5).
// It runs in the background after the instances are published: a slow or dead
// host must not hold up daemon readiness, and a row that cannot be reached
// simply stays as the loader left it (inert, Lost) — today's behavior — until
// the unreachable-state work (W1.3) projects it properly.
//
// It must be called only AFTER sweepStartupOrphanSandboxTunnels: that sweep kills
// every tunnel bearing this AF home's ownership marker, which would catch the
// tunnels reattachment has just opened. Each attempt runs under the session's
// operation lock — the same one restore and Lost recovery hold — and re-verifies
// the row is still the registered instance before probing.
func (m *Manager) reattachRestoredRuntimes() {
	type row struct {
		key  string
		inst *session.Instance
	}
	m.mu.Lock()
	rows := make([]row, 0, len(m.instances))
	for key, inst := range m.instances {
		if inst != nil {
			rows = append(rows, row{key, inst})
		}
	}
	m.mu.Unlock()
	// Tracked so a stop joins it by its deadline, or enters it in its ledger
	// and exits holding the home (#7440): it persists to instances.json.
	reattachDone, admitted := m.reattachRuns.begin()
	if !admitted {
		return
	}
	go func() {
		defer reattachDone()
		sem := make(chan struct{}, reattachConcurrency)
		var wg sync.WaitGroup
		for _, r := range rows {
			wg.Add(1)
			sem <- struct{}{}
			go func(key string, inst *session.Instance) {
				defer wg.Done()
				defer func() { <-sem }()
				// Ineligible rows (local, docker, archived, tombstoned, paused,
				// or rows written before the runtime identity existed) return
				// immediately.
				err := m.reattachRow(key, inst)
				if err != nil && !errors.Is(err, session.ErrReattachIneligible) {
					log.WarningLog.Printf("daemon: could not reattach session %q to its sandbox after restart: %v", inst.Title, err)
					// The host may have been paused or stopped while af was down
					// (#8339); no probe ever visits an unbound row to find out.
					repoID, _ := splitDaemonInstanceKey(key)
					m.oweHostReconnect(repoID, inst, err)
				} else if errors.Is(err, session.ErrReattachIneligible) {
					// A paused row is ineligible — its transport was cut
					// deliberately and only an op-driven resume may rebuild it.
					// But a marker left by a FAILED recovery (PausedData.
					// ReconnectOwed) covers an awake host nothing will revisit: no
					// probe runs on a paused row and an idle session never
					// self-generates the wake op. The startup reattach cannot
					// re-derive that obligation the way it does for an unbound row
					// (HookRuntimeUnbound is false while paused), so re-arm the
					// sweep from the durable flag. owePausedReconnect is a no-op for
					// an ordinary idle pause and every non-hook ineligible row.
					repoID, _ := splitDaemonInstanceKey(key)
					m.owePausedReconnect(repoID, inst)
				}
			}(r.key, r.inst)
		}
		wg.Wait()
	}()
}

// reattachRow runs one reattach of a row under its operation lock, as long as the
// row is still the registered instance.
func (m *Manager) reattachRow(key string, inst *session.Instance) error {
	// Joined by a stop like the startup pass: it persists to instances.json.
	done, admitted := m.reattachRuns.begin()
	if !admitted {
		return session.ErrReattachIneligible
	}
	defer done()
	opLock, _, err := m.lockSessionOperationWithin(key, "reattach", inst.Title)
	if err != nil {
		return err
	}
	defer opLock.Unlock()
	m.mu.Lock()
	current := m.instances[key] == inst
	m.mu.Unlock()
	if !current {
		return session.ErrReattachIneligible
	}
	repoID, _ := splitDaemonInstanceKey(key)
	m.installReattachPersists(repoID, key, inst)
	err = inst.ReattachSandbox()
	inst.SettleAttentionAfterReattach()
	m.settleInterruptedRun(repoID, inst)
	return err
}

// settleInterruptedRun stamps the owning task when a reattach adopted a restarted
// agent-server. The restart may have respawned the agent, so the session already
// ended its in-flight run, before observations resumed.
func (m *Manager) settleInterruptedRun(repoID string, inst *session.Instance) {
	if inst.ConsumeTaskRunInterrupted() {
		stampTaskRunInterrupted(inst, m.taskRunPeerSnapshot())
		m.persistInstance(repoID, inst)
	}
}

// installReattachPersists hands a reattach its two durable writers. The caller
// holds the row's operation lock.
func (m *Manager) installReattachPersists(repoID, key string, inst *session.Instance) {
	// A W1.4 restart records its runtime identity (PID, address, the adoption it
	// still owes) durably before it spawns and before it adopts: a daemon that
	// exits mid-restart must reload a row that names the server it left running.
	inst.SetRuntimeIdentityPersist(func(i *session.Instance) error {
		return m.persistInstanceErr(repoID, i)
	})
	// An in-flight swap record is reconciled inside the reattach — before
	// anything is admitted — and its settle is settlement-class: written under
	// this op lock, the ordering fence persistSettlementUnderAdmission names
	// (#7793).
	inst.SetOffBoxSwapPersist(func(i *session.Instance) error {
		return m.persistSettlementUnderAdmission(repoID, key, i)
	})
}
