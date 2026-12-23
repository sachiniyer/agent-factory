package daemon

import "github.com/sachiniyer/agent-factory/session"

func (m *Manager) RefreshInstances() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.refreshLocked()
}

func (m *Manager) InstancesSnapshot() []*session.Instance {
	m.mu.Lock()
	defer m.mu.Unlock()
	return daemonInstances(m.instances)
}

// SaveInstancesForShutdown writes the daemon's terminal checkpoint. A
// stand-down discharge whose durable marker-CLEAR failed is restored in memory
// and retried by the poll's FlushOwedSettlements (#4730); drainDaemon stops the
// poll before this checkpoint runs, so without draining that retry the snapshot
// would serialize the restored marker and a restart would re-arm a teardown the
// worker already stood down. Flush the pending clears first so the checkpoint
// reflects the stand-down decision rather than the marker the failed clear left
// behind.
//
// Each step is recorded as it starts (noteSavePhase), so a save abandoned at
// its deadline is logged with the step it was in (#6976).
func (m *Manager) SaveInstancesForShutdown() error {
	m.noteSavePhase("retrying owed settlement writes")
	m.FlushOwedSettlements()
	m.noteSavePhase("taking the session snapshot")
	instances := m.InstancesSnapshot()
	return m.storage.SaveInstancesForShutdown(instances, m.noteSavePhase)
}

// noteSavePhase records the final save's current step.
func (m *Manager) noteSavePhase(phase string) { m.savePhase.Store(&phase) }

// savePhaseNow is the final save's last recorded step, or "" before it began.
func (m *Manager) savePhaseNow() string {
	if p := m.savePhase.Load(); p != nil {
		return *p
	}
	return ""
}
