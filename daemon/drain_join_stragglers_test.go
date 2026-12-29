package daemon

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// #8861: a stop logged "shutdown join exceeded 3s; skipping the final save"
// and nothing said what the join was still waiting for. The line now names
// each joined routine still running, how many background mutations had not
// finished, and who holds m.mu.

func TestJoinTimeoutNamesWhatItWasStillWaitingFor(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	manager, _ := newManagerCapturingWarnings(t, config.DefaultConfig())
	warn := captureWarnings(t)
	shortenDrainTotal(t, 300*time.Millisecond)

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	// A joined routine that holds m.mu and never returns, as a poll pass stuck
	// behind a wedged lock would.
	var workers sync.WaitGroup
	workers.Add(1)
	routineDone := manager.lifecycle.routines().begin("the session poll loop")
	locked := make(chan struct{})
	go func() {
		defer workers.Done()
		defer routineDone()
		manager.mu.Lock()
		defer manager.mu.Unlock()
		close(locked)
		<-release
	}()
	<-locked
	// A background mutation admitted before the stop that never finishes.
	require.True(t, manager.launchBackgroundMutation(func(<-chan struct{}) { <-release }))

	joined, _ := runDrain(t, 5*time.Second, manager, nil, func() error { return nil }, &workers)

	require.False(t, joined)
	got := warn.String()
	require.Contains(t, got, "shutdown join exceeded")
	require.Contains(t, got, "Still running: the session poll loop (running", "the line must name the routine the join was waiting for")
	require.Contains(t, got, "; 1 background mutation;", "the line must count the unfinished background mutations")
	require.Contains(t, got, "m.mu held for", "the line must name who holds the main lock")
}

// The start functions register the routine they launch under its name and
// remove it when it returns, so the join's line names real routines.
func TestJoinedRoutinesAreNamedWhileRunning(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	manager, _ := newManagerCapturingWarnings(t, config.DefaultConfig())
	none := "nothing running"
	routines := manager.lifecycle.routines()
	require.Equal(t, none, routines.describeOr(time.Now(), none))

	stop := make(chan struct{})
	var wg sync.WaitGroup
	startHandoffReportLoop(manager, stop, &wg)
	require.Contains(t, routines.describeOr(time.Now(), none), "the account handoff report loop (running")

	close(stop)
	wg.Wait()
	require.Equal(t, none, routines.describeOr(time.Now(), none), "a routine that returned must no longer be named")
}
