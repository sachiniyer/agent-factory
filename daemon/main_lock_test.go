package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/heldlock"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// slowMainLockSeams lowers the slow-hold threshold to d for one test and gives
// it a fresh per-holder rate limit.
func slowMainLockSeams(t *testing.T, d time.Duration) {
	t.Helper()
	prevAfter, prevLines := mainLockSlowHoldAfter, mainLockSlowLines
	mainLockSlowHoldAfter, mainLockSlowLines = d, heldlock.NewLimiter(time.Minute)
	t.Cleanup(func() { mainLockSlowHoldAfter, mainLockSlowLines = prevAfter, prevLines })
}

//go:noinline
func holdMainLockBriefly(m *Manager, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	time.Sleep(d)
}

// TestMainLockSlowHoldIsLoggedByHolder: a hold past the threshold is logged
// once, naming the function that took m.mu; a repeat by the same holder within
// the minute is not; a hold under the threshold logs nothing (#8861).
func TestMainLockSlowHoldIsLoggedByHolder(t *testing.T) {
	warn := captureWarnings(t)
	m := &Manager{}

	slowMainLockSeams(t, time.Second)
	holdMainLockBriefly(m, 5*time.Millisecond)
	require.NotContains(t, warn.String(), "daemon main lock", "a normal hold logs nothing")

	slowMainLockSeams(t, time.Millisecond)
	holdMainLockBriefly(m, 5*time.Millisecond)
	holdMainLockBriefly(m, 5*time.Millisecond)
	got := warn.String()
	require.Contains(t, got, "daemon main lock (m.mu) was held for ")
	require.Contains(t, got, "by daemon.holdMainLockBriefly (main_lock_test.go:", "the line names the holder")
	require.Contains(t, got, "TestMainLockSlowHoldIsLoggedByHolder", "the line names the holder's callers too")
	require.Equal(t, 1, strings.Count(got, "daemon main lock"), "one line per holder per minute")
}

//go:noinline
func holdMainLockUntil(m *Manager, held chan<- struct{}, release <-chan struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	close(held)
	<-release
}

// TestAbandonedFinalSaveNamesTheMainLockHolder: a final save stuck waiting
// for m.mu is abandoned at its deadline, and the abandon line names who holds
// m.mu and for how long — the stop #8861 measured, where nothing did.
func TestAbandonedFinalSaveNamesTheMainLockHolder(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	testguard.IsolateTmux(t)
	warn := captureWarnings(t)
	manager, err := NewManager(config.DefaultConfig())
	require.NoError(t, err)
	shortenDrainTotal(t, 50*time.Millisecond)

	held, release := make(chan struct{}), make(chan struct{})
	go holdMainLockUntil(manager, held, release)
	<-held

	saved := make(chan struct{})
	previousSave := finalSave
	finalSave = func(m *Manager) error {
		defer close(saved)
		m.noteSavePhase("taking the session snapshot")
		m.InstancesSnapshot()
		return nil
	}
	t.Cleanup(func() { finalSave = previousSave })

	manager.lifecycle.stopClock().begin()
	checkpointAfterDrain(manager, true)
	close(release)
	<-saved

	got := warn.String()
	require.Contains(t, got, "abandoning it while taking the session snapshot")
	require.Contains(t, got, "m.mu held for ", "the abandon line says how long m.mu has been held")
	require.Contains(t, got, "by daemon.holdMainLockUntil (main_lock_test.go:", "the abandon line names the holder")
}
