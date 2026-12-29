package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

//go:noinline
func holdMainLockBriefly(m *Manager, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	time.Sleep(d)
}

// TestMainLockSlowHoldIsLoggedByHolder: a hold past the threshold is logged
// naming the function that took m.mu and its callers; a hold under the
// threshold logs nothing (#8861).
func TestMainLockSlowHoldIsLoggedByHolder(t *testing.T) {
	warn := captureWarnings(t)

	// The production threshold (zero means mainLockSlowHold).
	holdMainLockBriefly(&Manager{}, 5*time.Millisecond)
	require.NotContains(t, warn.String(), "daemon main lock", "a normal hold logs nothing")

	m := &Manager{}
	m.mu.slowAfter = time.Millisecond
	holdMainLockBriefly(m, 5*time.Millisecond)
	got := warn.String()
	require.Contains(t, got, "daemon main lock (m.mu) was held for ")
	require.Contains(t, got, "by daemon.holdMainLockBriefly (main_lock_test.go:", "the line names the holder")
	require.Contains(t, got, "TestMainLockSlowHoldIsLoggedByHolder", "the line names the holder's callers too")
	require.Equal(t, 1, strings.Count(got, "daemon main lock"))
	require.Empty(t, m.mu.holderNow(), "a released lock has no holder")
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

// TestFinalSaveNotesItsWaitForTheMainLock: the real final save notes waiting
// for m.mu as its own step, apart from the snapshot's work, and names who held
// m.mu when the wait began. A stop in #8861 spent 3.98 s in "taking the session
// snapshot", and nothing said whether that was the lock or the rows.
func TestFinalSaveNotesItsWaitForTheMainLock(t *testing.T) {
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
		return m.SaveInstancesForShutdown()
	}
	t.Cleanup(func() { finalSave = previousSave })

	manager.lifecycle.stopClock().begin()
	checkpointAfterDrain(manager, true)
	close(release)
	<-saved

	got := warn.String()
	require.Contains(t, got, "abandoning it while waiting for the main lock (m.mu; when the wait began, m.mu held for ")
	require.Regexp(t, `abandoning it while waiting for the main lock \(m\.mu; when the wait began, m\.mu held for \S+ by daemon\.holdMainLockUntil \(main_lock_test\.go:\d+\)(?: ← \S+ \([^()]*\))*\) \(`, got,
		"the step names the holder seen when the wait began, and closes its parenthesis before the timing")
	require.NotContains(t, got, "abandoning it while retrying owed settlement writes", "the settlement retry's lock wait must not be reported as its work")
	require.NotContains(t, got, "abandoning it while taking the session snapshot", "the lock wait must not be reported as the snapshot's work")
}
