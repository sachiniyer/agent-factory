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
// when the save's first step began, the completed time of every step name so
// far, and the slowest of those. A name entered more than once, such as a seal
// that waits on many sessions' locks, is added up, so many short segments are
// reported as the one total they cost (#8861). A mark is never modified once
// stored.
type savePhaseMark struct {
	name         string
	stepBegan    time.Time
	saveBegan    time.Time
	totals       map[string]savePhaseTotal
	slowestName  string
	slowest      time.Duration
	slowestTimes int
}

// savePhaseTotal is the completed time a step name took, over how many times.
type savePhaseTotal struct {
	took  time.Duration
	times int
}

// saveClock is the final save's clock; a seam so a test can step it.
var saveClock = time.Now

// noteSavePhase records that the final save has entered step phase, which
// completes the step before it.
func (m *Manager) noteSavePhase(phase string) {
	now := saveClock()
	mark := &savePhaseMark{name: phase, stepBegan: now, saveBegan: now}
	if prev := m.savePhase.Load(); prev != nil {
		mark.saveBegan = prev.saveBegan
		mark.slowestName, mark.slowest, mark.slowestTimes = prev.slowestName, prev.slowest, prev.slowestTimes
		mark.totals = make(map[string]savePhaseTotal, len(prev.totals)+1)
		for name, total := range prev.totals {
			mark.totals[name] = total
		}
		total := mark.totals[prev.name]
		total.took += now.Sub(prev.stepBegan)
		total.times++
		mark.totals[prev.name] = total
		// A total only grows, so the slowest name stays the slowest as it grows.
		if mark.slowestName == "" || mark.slowestName == prev.name || total.took > mark.slowest {
			mark.slowestName, mark.slowest, mark.slowestTimes = prev.name, total.took, total.times
		}
	}
	m.savePhase.Store(mark)
}

// savePhaseTiming is where the final save stands at one moment: the step it
// is in, how long it has been in that step this time, the step name's total
// counting this time and how many times it was entered, how long the steps
// before it took together, and the slowest step name completed so far ("" when
// there was none), with its total.
type savePhaseTiming struct {
	step         string
	inStep       time.Duration
	stepTotal    time.Duration
	stepTimes    int
	before       time.Duration
	slowestStep  string
	slowest      time.Duration
	slowestTimes int
}

// savePhaseNow is the final save's current step as of now; step is "" before
// the save began.
func (m *Manager) savePhaseNow() savePhaseTiming {
	p := m.savePhase.Load()
	if p == nil {
		return savePhaseTiming{}
	}
	inStep := saveClock().Sub(p.stepBegan)
	earlier := p.totals[p.name]
	return savePhaseTiming{step: p.name, inStep: inStep, stepTotal: earlier.took + inStep, stepTimes: earlier.times + 1,
		before: p.stepBegan.Sub(p.saveBegan), slowestStep: p.slowestName, slowest: p.slowest, slowestTimes: p.slowestTimes}
}

// finished is the timing of a save that has returned: its last step is
// complete, so it competes for the slowest step too, with its name's total.
func (t savePhaseTiming) finished() savePhaseTiming {
	if t.step != "" && (t.slowestStep == "" || t.slowestStep == t.step || t.stepTotal > t.slowest) {
		t.slowestStep, t.slowest, t.slowestTimes = t.step, t.stepTotal, t.stepTimes
	}
	return t
}

// timesSuffix reads " over n times" for a step name entered more than once.
func timesSuffix(n int) string {
	if n > 1 {
		return fmt.Sprintf(" over %d times", n)
	}
	return ""
}

// describe renders the timing for the stop's log lines (#8861).
func (t savePhaseTiming) describe() string {
	step := t.step
	if step == "" {
		step = "an unnamed step"
	}
	inStep := t.inStep.Round(time.Millisecond).String() + " in that step"
	if t.stepTimes > 1 {
		inStep += fmt.Sprintf(" this time, %s%s in all", t.stepTotal.Round(time.Millisecond), timesSuffix(t.stepTimes))
	}
	out := fmt.Sprintf("%s (%s, after %s in the steps before it)", step, inStep, t.before.Round(time.Millisecond))
	if t.slowestStep != "" {
		out += fmt.Sprintf("; slowest step: %s, %s%s", t.slowestStep, t.slowest.Round(time.Millisecond), timesSuffix(t.slowestTimes))
	}
	return out
}
