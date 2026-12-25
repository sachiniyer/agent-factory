package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestSavePhaseTimingSplitsStepFromStepsBeforeIt: the abandon and slow-save
// lines report how long the save has been in its current step and how long
// the steps before it took together, so a stop that spent its budget waiting
// before "writing project" is not blamed on the write (#8861).
func TestSavePhaseTimingSplitsStepFromStepsBeforeIt(t *testing.T) {
	m := &Manager{}
	require.Equal(t, "", m.savePhaseNow().step, "no step before the save began")

	m.noteSavePhase("retrying owed settlement writes")
	first := m.savePhase.Load()
	m.noteSavePhase("writing project /p (3 sessions)")
	// Pin the clock: the first step began 3 s ago, the current one 1 s ago.
	now := time.Now()
	m.savePhase.Store(&savePhaseMark{name: "writing project /p (3 sessions)",
		stepBegan: now.Add(-time.Second), saveBegan: now.Add(-3 * time.Second)})
	require.Equal(t, first.saveBegan, first.stepBegan, "the first step starts the save's clock")

	timing := m.savePhaseNow()
	require.Equal(t, "writing project /p (3 sessions)", timing.step)
	require.GreaterOrEqual(t, timing.inStep, time.Second)
	require.Equal(t, 2*time.Second, timing.before)
	require.Contains(t, timing.describe(), "writing project /p (3 sessions) (")
	require.Contains(t, timing.describe(), "in that step, after 2s in the steps before it)")

	require.Contains(t, savePhaseTiming{}.describe(), "an unnamed step")
}

// TestNoteSavePhaseKeepsTheSaveStart: a later step keeps the first step's
// start as the save's start.
func TestNoteSavePhaseKeepsTheSaveStart(t *testing.T) {
	m := &Manager{}
	m.noteSavePhase("a")
	began := m.savePhase.Load().saveBegan
	m.noteSavePhase("b")
	m.noteSavePhase("c")
	require.Equal(t, began, m.savePhase.Load().saveBegan)
	require.Equal(t, "c", m.savePhaseNow().step)
}

// TestSavePhaseTimingNamesTheSlowestStep: with a slow step followed by a fast
// one, both lines name the slow step, not only the last one. A finished
// save's last step competes too; an abandoned save's current one does not,
// since it has not completed (#8861).
func TestSavePhaseTimingNamesTheSlowestStep(t *testing.T) {
	m := &Manager{}
	now := time.Now()
	m.savePhase.Store(&savePhaseMark{name: "writing project /p (4650 sessions)",
		stepBegan: now.Add(-3 * time.Second), saveBegan: now.Add(-4 * time.Second),
		slowestName: "retrying owed settlement writes", slowest: time.Second})
	m.noteSavePhase("writing project /small (2 sessions)")

	timing := m.savePhaseNow()
	require.Equal(t, "writing project /small (2 sessions)", timing.step)
	require.Equal(t, "writing project /p (4650 sessions)", timing.slowestStep)
	require.GreaterOrEqual(t, timing.slowest, 3*time.Second)
	require.Contains(t, timing.describe(), "; slowest step: writing project /p (4650 sessions), 3")
	require.Contains(t, timing.finished().describe(), "; slowest step: writing project /p (4650 sessions), 3",
		"a fast last step does not displace the slow one")

	// A finished save whose last step was the slowest names that step.
	m.savePhase.Store(&savePhaseMark{name: "writing project /big (9 sessions)",
		stepBegan: now.Add(-5 * time.Second), saveBegan: now.Add(-6 * time.Second),
		slowestName: "taking the session snapshot", slowest: time.Second})
	require.Equal(t, "taking the session snapshot", m.savePhaseNow().slowestStep,
		"an abandoned save's current step is not complete")
	require.Equal(t, "writing project /big (9 sessions)", m.savePhaseNow().finished().slowestStep)

	// The first step of a save has no completed step before it.
	fresh := &Manager{}
	fresh.noteSavePhase("retrying owed settlement writes")
	require.NotContains(t, fresh.savePhaseNow().describe(), "slowest step")
	require.Contains(t, fresh.savePhaseNow().finished().describe(), "slowest step: retrying owed settlement writes")
}
