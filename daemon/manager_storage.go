package daemon

import (
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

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
// its deadline is logged with the step it was in and how long it spent there
// and before it (#6976, #8861).
func (m *Manager) SaveInstancesForShutdown() error {
	m.savePhase.Store(nil)
	m.noteSavePhase("retrying owed settlement writes")
	m.FlushOwedSettlements()
	m.noteSavePhase("taking the session snapshot")
	instances := m.InstancesSnapshot()
	return m.storage.SaveInstancesForShutdown(instances, m.noteSavePhase)
}

// savePhaseMark is the final save's current step: its name, when it began,
// and when the save's first step began.
type savePhaseMark struct {
	name      string
	stepBegan time.Time
	saveBegan time.Time
}

// noteSavePhase records that the final save has entered step phase.
func (m *Manager) noteSavePhase(phase string) {
	now := time.Now()
	mark := &savePhaseMark{name: phase, stepBegan: now, saveBegan: now}
	if prev := m.savePhase.Load(); prev != nil {
		mark.saveBegan = prev.saveBegan
	}
	m.savePhase.Store(mark)
}

// savePhaseTiming is where the final save stands at one moment: the step it
// is in, how long it has been in that step, and how long the steps before it
// took together.
type savePhaseTiming struct {
	step   string
	inStep time.Duration
	before time.Duration
}

// savePhaseNow is the final save's current step as of now; step is "" before
// the save began.
func (m *Manager) savePhaseNow() savePhaseTiming {
	p := m.savePhase.Load()
	if p == nil {
		return savePhaseTiming{}
	}
	return savePhaseTiming{step: p.name, inStep: time.Since(p.stepBegan), before: p.stepBegan.Sub(p.saveBegan)}
}

// describe renders the timing for the stop's log lines.
func (t savePhaseTiming) describe() string {
	step := t.step
	if step == "" {
		step = "an unnamed step"
	}
	return fmt.Sprintf("%s (%s in that step, after %s in the steps before it)",
		step, t.inStep.Round(time.Millisecond), t.before.Round(time.Millisecond))
}
