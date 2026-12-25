package session

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// holdAgentOp runs a relaunch on s that holds agentOpMu until the returned
// release is called, and returns once it holds the lock.
func holdAgentOp(t *testing.T, s *localAgentServer) (release func()) {
	t.Helper()
	holding := make(chan struct{})
	done := make(chan struct{})
	relaunched := make(chan error, 1)
	go func() {
		relaunched <- s.relaunchWith(func() error {
			close(holding)
			<-done
			return nil
		})
	}()
	<-holding
	return func() {
		close(done)
		require.NoError(t, <-relaunched)
	}
}

// #8853: a launch that waited for agentOpMu behind a relaunch, and whose caller
// gave up meanwhile (the daemon's 30s call timed out, or its connection
// dropped), starts nothing once it gets the lock. Without this it starts an
// agent after a relaunch refused to, beside the leftovers the refusal protects.
func TestLaunchContextStartsNothingForAnAbandonedRequest(t *testing.T) {
	be := NewFakeBackend()
	inst, err := NewInstance(InstanceOptions{Title: "abandoned", Path: t.TempDir(), Program: "claude"})
	require.NoError(t, err)
	inst.SetBackend(be)
	s := &localAgentServer{inst: inst}

	release := holdAgentOp(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	launched := make(chan error, 1)
	go func() { launched <- s.LaunchContext(ctx, false) }()
	time.Sleep(50 * time.Millisecond) // the launch is now waiting for the lock
	cancel()                          // its caller gives up
	release()

	select {
	case err = <-launched:
	case <-be.StartCalled():
		be.CompleteStart()
		<-launched
		t.Fatal("an abandoned launch started the agent")
	case <-time.After(5 * time.Second):
		t.Fatal("the launch never returned")
	}
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "the agent was not started")
}

// The adopted launch is the same: a restart adoption's request that gave up
// while waiting starts nothing.
func TestLaunchAdoptedContextStartsNothingForAnAbandonedRequest(t *testing.T) {
	inst, err := NewInstance(InstanceOptions{Title: "adopted-abandoned", Path: t.TempDir(), Program: "claude"})
	require.NoError(t, err)
	inst.SetBackend(&LocalBackend{})
	s, ok := inst.AgentServer().(*localAgentServer)
	require.True(t, ok)
	respawned := false
	prev := adoptedRespawn
	adoptedRespawn = func(*LocalBackend, *Instance) error { respawned = true; return nil }
	t.Cleanup(func() { adoptedRespawn = prev })

	release := holdAgentOp(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	launched := make(chan error, 1)
	go func() { launched <- inst.LaunchAdoptedContext(ctx, nil) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	release()

	require.ErrorIs(t, <-launched, context.Canceled)
	require.False(t, respawned, "an abandoned adopted launch respawned the agent")
}
