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
	m.lockMainForSave("retrying owed settlement writes")
	m.flushOwedSettlementsHolding()
	m.lockMainForSave("taking the session snapshot")
	instances := daemonInstances(m.instances)
	m.mu.Unlock()
	return m.storage.SaveInstancesForShutdown(instances, m.noteSavePhase)
}

// lockMainForSave takes m.mu for the final save's next step. Waiting for the
// lock is noted as its own step first, naming who held it when the wait began,
// so a held lock is never reported as the step's work (#8861).
func (m *Manager) lockMainForSave(step string) {
	wait := "waiting for the main lock (m.mu)"
	if h := m.mu.holderNow(); h != "" {
		wait = "waiting for the main lock (m.mu; when the wait began, " + h + ")"
	}
	m.noteSavePhase(wait)
	m.mu.Lock()
	m.noteSavePhase(step)
}

// savePhaseMark is the final save's current step: its name, when it began,
// when the save's first step began, and the slowest step completed so far.
type savePhaseMark struct {
	name        string
	stepBegan   time.Time
	saveBegan   time.Time
	slowestName string
	slowest     time.Duration
}

// noteSavePhase records that the final save has entered step phase, which
// completes the step before it.
func (m *Manager) noteSavePhase(phase string) {
	now := time.Now()
	mark := &savePhaseMark{name: phase, stepBegan: now, saveBegan: now}
	if prev := m.savePhase.Load(); prev != nil {
		mark.saveBegan = prev.saveBegan
		mark.slowestName, mark.slowest = prev.slowestName, prev.slowest
		if took := now.Sub(prev.stepBegan); mark.slowestName == "" || took > mark.slowest {
			mark.slowestName, mark.slowest = prev.name, took
		}
	}
	m.savePhase.Store(mark)
}

// savePhaseTiming is where the final save stands at one moment: the step it
// is in, how long it has been in that step, how long the steps before it took
// together, and the slowest of those earlier steps ("" when there were none).
type savePhaseTiming struct {
	step        string
	inStep      time.Duration
	before      time.Duration
	slowestStep string
	slowest     time.Duration
}

// savePhaseNow is the final save's current step as of now; step is "" before
// the save began.
func (m *Manager) savePhaseNow() savePhaseTiming {
	p := m.savePhase.Load()
	if p == nil {
		return savePhaseTiming{}
	}
	return savePhaseTiming{step: p.name, inStep: time.Since(p.stepBegan), before: p.stepBegan.Sub(p.saveBegan),
		slowestStep: p.slowestName, slowest: p.slowest}
}

// finished is the timing of a save that has returned: its last step is
// complete, so it competes for the slowest step too.
func (t savePhaseTiming) finished() savePhaseTiming {
	if t.step != "" && (t.slowestStep == "" || t.inStep > t.slowest) {
		t.slowestStep, t.slowest = t.step, t.inStep
	}
	return t
}

// describe renders the timing for the stop's log lines (#8861).
func (t savePhaseTiming) describe() string {
	step := t.step
	if step == "" {
		step = "an unnamed step"
	}
	out := fmt.Sprintf("%s (%s in that step, after %s in the steps before it)",
		step, t.inStep.Round(time.Millisecond), t.before.Round(time.Millisecond))
	if t.slowestStep != "" {
		out += fmt.Sprintf("; slowest step: %s, %s", t.slowestStep, t.slowest.Round(time.Millisecond))
	}
	return out
}
