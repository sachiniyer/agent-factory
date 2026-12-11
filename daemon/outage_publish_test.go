package daemon

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/session"
)

func drainUpdatedFor(events <-chan agentproto.Event, title string) int {
	n := 0
	for {
		select {
		case ev := <-events:
			if ev.Type != agentproto.EventSessionUpdated {
				continue
			}
			var payload session.InstanceData
			if err := json.Unmarshal(ev.Data, &payload); err == nil && payload.Title == title {
				n++
			}
		case <-time.After(100 * time.Millisecond):
			return n
		}
	}
}

// The outage publisher must not announce a row the daemon no longer holds
// (#5723): a kill that commits while the refresh runs removes the map entry and
// publishes session.killed, and a session.updated after it would resurrect the
// row in an event-driven client.
func TestRefreshStatusPublishingOutage_NoUpdatedAfterTheRowIsGone(t *testing.T) {
	withRemoteLossThresholds(t, 3, time.Minute, time.Second)
	manager, repoID, repoPath := newStatusTestManager(t)
	inst, _ := registerStartedRemote(t, manager, repoID, repoPath, "outage-gone", "http://127.0.0.1:1", session.Running)

	// Control: while the row is registered, the flag change IS announced.
	_, events := manager.events.subscribe()
	manager.refreshInstanceStatusPublishingOutage(repoID, inst)
	if inst.UnreachableSnapshot() == nil {
		t.Fatal("premise: the unanswered probe must raise the unreachable flag")
	}
	if got := drainUpdatedFor(events, "outage-gone"); got == 0 {
		t.Fatal("control: a registered row's outage change must publish session.updated")
	}

	// The kill commits during the refresh: the row leaves the registry. The next
	// outage change (a cleared flag here) must not be announced for it.
	inst.ClearUnreachable()
	manager.mu.Lock()
	delete(manager.instances, daemonInstanceKey(repoID, "outage-gone"))
	manager.mu.Unlock()
	manager.refreshInstanceStatusPublishingOutage(repoID, inst)
	if got := drainUpdatedFor(events, "outage-gone"); got != 0 {
		t.Fatalf("published %d session.updated for a row no longer registered — a late event resurrects a killed session", got)
	}
}

// TestRefreshStatusPublishingOutage_SerializesWithTheRowWriteLock is the #5571
// W11 finding on the reconciliation side: this writer snapshots and persists a
// whole row under the start lock and m.mu only, so a pause checkpoint holding
// the row-write lock could be overtaken by an older snapshot landing after it —
// erasing the durable pause marker. The snapshot+persist must join the row
// lock's ordering domain.
//
// The deterministic check is the blocking itself: hold the row lock and the
// reconciliation cannot reach its write.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: the writer took only the start lock and
// m.mu, so it completed while the row lock was held.
func TestRefreshStatusPublishingOutage_SerializesWithTheRowWriteLock(t *testing.T) {
	withRemoteLossThresholds(t, 3, time.Minute, time.Second)
	manager, repoID, repoPath := newStatusTestManager(t)
	inst, _ := registerStartedRemote(t, manager, repoID, repoPath, "outage-rowlock", "http://127.0.0.1:1", session.Running)

	rowLock := manager.rowWriteLockForRepo(repoID)
	rowLock.Lock()

	done := make(chan struct{})
	go func() {
		manager.refreshInstanceStatusPublishingOutage(repoID, inst)
		close(done)
	}()

	select {
	case <-done:
		rowLock.Unlock()
		t.Fatal("the reconciliation published while a pause checkpoint held the row lock: " +
			"its snapshot+write is not serialized against pause/resume checkpoints, so a stale " +
			"unpaused payload can land after the marker")
	case <-time.After(150 * time.Millisecond):
	}

	rowLock.Unlock()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the reconciliation never finished after the row lock was released")
	}
	if inst.UnreachableSnapshot() == nil {
		t.Fatal("premise: the unanswered probe must raise the unreachable flag")
	}
}
