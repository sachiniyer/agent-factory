//go:build linux

package git

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
)

func TestHookWorktreeIdentityDoesNotRecycleInode(t *testing.T) {
	original := &hookWorktreeIdentity{Device: 7, Inode: 11, Token: strings.Repeat("a", hookWorktreeIdentityBytes*2)}
	replacement := &hookWorktreeIdentity{Device: 7, Inode: 11, Token: strings.Repeat("b", hookWorktreeIdentityBytes*2)}
	if original.same(replacement) {
		t.Fatal("a replacement checkout with a recycled inode matched the original identity")
	}
	sameCheckout := &hookWorktreeIdentity{Device: 99, Inode: 101, Token: original.Token}
	if !original.same(sameCheckout) {
		t.Fatal("the durable checkout token did not authorize its own journal")
	}
}

func TestHookProgressOwnerScanDoesNotHoldPublicationLock(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	tree := t.TempDir()
	path, err := hookProgressPath(tree)
	if err != nil {
		t.Fatal(err)
	}
	home, err := config.GetConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	originalLoad := hookProgressOwnerLoad
	entered, release, workerDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var enteredOnce, releaseOnce, workerDoneOnce sync.Once
	hookProgressOwnerLoad = func() (map[string]json.RawMessage, []config.RepoInstancesSkip, error) {
		enteredOnce.Do(func() { close(entered) })
		<-release
		workerDoneOnce.Do(func() { close(workerDone) })
		// Inconclusive on release: the flight's own bound producing that
		// answer is covered by TestHookProgressOwnerScanIsBounded; here the
		// publication path only needs an owner-scan failure.
		return nil, nil, errors.New("owner scan released as inconclusive")
	}
	publisherDone := make(chan error, 1)
	publisherJoined := false
	// Registered BEFORE the draining cleanup below, so LIFO runs it AFTER.
	// A t.Fatal in that drain calls runtime.Goexit and skips the rest of
	// ITS OWN body, but cannot skip a separately registered cleanup (#4160).
	t.Cleanup(func() {
		hookProgressOwnerLoad = originalLoad
	})
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		<-workerDone
		if !publisherJoined {
			<-publisherDone
		}
		deadline := time.Now().Add(relocationTimeoutObservationBudget)
		for {
			hookProgressOwnerFlights.Lock()
			active := hookProgressOwnerFlights.byHome[home]
			hookProgressOwnerFlights.Unlock()
			if active == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("hook progress owner flight did not drain")
			}
			time.Sleep(time.Millisecond)
		}
	})
	go func() {
		_, publishErr := newHookProgress(hookRun{worktreePath: tree, scopeSessionID: "owner"}, nil, "af-hook-owner", "test")
		publisherDone <- publishErr
	}()
	select {
	case <-entered:
	case <-time.After(relocationTimeoutObservationBudget):
		t.Fatal("hook progress owner scan did not start")
	}
	acquired, lockErr := config.TryWithFileLock(filepath.Join(filepath.Dir(path), ".progress"), func() error { return nil })
	if lockErr != nil || !acquired {
		t.Fatalf("owner scan retained the publication lock: acquired=%v err=%v", acquired, lockErr)
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case publishErr := <-publisherDone:
		publisherJoined = true
		if publishErr != nil {
			t.Fatalf("inconclusive owner scan blocked journal publication: %v", publishErr)
		}
	case <-time.After(relocationTimeoutObservationBudget):
		t.Fatal("released instances file wedged publication past the observation watchdog")
	}
}

// TestHookProgressOwnerScanIsBounded covers the flight bound the publication
// test above no longer exercises: a scan that never answers must time out and
// latch, so later calls fail fast instead of re-arming around the wedge.
func TestHookProgressOwnerScanIsBounded(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	home, err := config.GetConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	originalLoad := hookProgressOwnerLoad
	useRelocationIdentityTimeoutForTest(t, 50*time.Millisecond)
	entered, release, workerDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var enteredOnce, releaseOnce, workerDoneOnce sync.Once
	hookProgressOwnerLoad = func() (map[string]json.RawMessage, []config.RepoInstancesSkip, error) {
		enteredOnce.Do(func() { close(entered) })
		<-release
		workerDoneOnce.Do(func() { close(workerDone) })
		return nil, nil, errors.New("owner scan released")
	}
	t.Cleanup(func() { hookProgressOwnerLoad = originalLoad })
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		<-workerDone
	})
	result := make(chan error, 1)
	go func() {
		_, err := boundedHookProgressOwners()
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(relocationTimeoutObservationBudget):
		t.Fatal("hook progress owner scan did not start")
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stalled owner scan error = %v, want deadline exceeded", err)
		}
	case <-time.After(3 * relocationIdentityTimeout.Load()):
		releaseOnce.Do(func() { close(release) })
		<-result
		t.Fatal("stalled owner scan ignored its bound")
	}
	// A timed-out worker still parked on the scan keeps later calls failing
	// fast rather than letting them wait on the same wedge.
	if _, err := boundedHookProgressOwners(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("owner scan after a timed-out flight error = %v, want still-running deadline", err)
	}
	releaseOnce.Do(func() { close(release) })
	<-workerDone
	waitForHookTestCondition(t, relocationTimeoutObservationBudget, func() bool {
		hookProgressOwnerFlights.Lock()
		defer hookProgressOwnerFlights.Unlock()
		return hookProgressOwnerFlights.byHome[home] == nil
	}, "hook progress owner flight did not drain")
	hookProgressOwnerLoad = originalLoad
	if _, err := boundedHookProgressOwners(); errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("owner scan stayed latched after the stalled flight drained: %v", err)
	}
}
