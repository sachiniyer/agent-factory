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
