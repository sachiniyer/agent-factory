package daemon

import (
	"sync"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/session"
)

// mirrorSetupIntoPendingCreate publishes an off-box create's running setup
// through its pending projection while the create waits on readiness (#5571
// W2.6). Until readiness returns the row is not in m.instances, so the poll
// that publishes setup_running for a live row cannot reach it, and a setup
// that ends before the agent is ready would otherwise never show at all.
//
// stop must be called before the create publishes its settled row. It waits
// out a callback already running, so no pending projection is published
// over the settled one.
func (m *Manager) mirrorSetupIntoPendingCreate(key string, instance *session.Instance) (stop func()) {
	var mu sync.Mutex
	stopped := false
	stopObserving := instance.ObserveSetupRunning(func(running *session.SetupRunningData) {
		mu.Lock()
		defer mu.Unlock()
		if stopped {
			return
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		pending, ok := m.pendingCreates[key]
		if !ok {
			return
		}
		pending.SetupRunning = running
		pending.SetupHookFailed = instance.SetupHookFailed()
		m.pendingCreates[key] = pending
		// Under m.mu, the order every row publish keeps: publishEvent never
		// blocks and never takes m.mu.
		m.publishEvent(agentproto.EventSessionUpdated, pending)
	})
	return func() {
		stopObserving()
		mu.Lock()
		stopped = true
		mu.Unlock()
	}
}
