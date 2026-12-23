package daemon

import (
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

// TestProposalBriefReadyNeedsNoOperation pins the #8317 reader audit: a row
// whose liveness reads Ready while an operation is in flight is not idle, so a
// proposal brief must not be pasted into it.
func TestProposalBriefReadyNeedsNoOperation(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerStarted(t, manager, repoID, repoPath, "lane", readyFakeBackend{session.NewFakeBackend()}, true, session.Ready)
	// One poll, so the Ready is this daemon's own observation (#6976).
	manager.RefreshStatuses()
	if !proposalBriefReady(inst) {
		t.Fatalf("a settled Ready row with no operation must take a brief (liveness %v)", inst.GetLiveness())
	}
	for _, op := range []session.InFlightOp{session.OpCreating, session.OpRestoring} {
		inst.SetInFlightOpForTest(op)
		if proposalBriefReady(inst) {
			t.Errorf("proposalBriefReady with %v in flight = true, want false", op)
		}
	}
}

// TestProposalBriefReadyNeedsACaptureSinceStart (#6976): a row loaded as Ready
// carries the stored status, which can be a flip old. Until a probe in this
// daemon has captured the pane, no brief goes in; a capture that shows the
// pane idle lets it.
func TestProposalBriefReadyNeedsACaptureSinceStart(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	backend := &flakyCaptureBackend{FakeBackend: session.NewFakeBackend()}
	inst := registerStarted(t, manager, repoID, repoPath, "loaded-ready", backend, true, session.Ready)
	if proposalBriefReady(inst) {
		t.Fatal("a row loaded as Ready took a brief before any capture")
	}

	manager.RefreshStatuses()
	if proposalBriefReady(inst) {
		t.Fatalf("a failed first capture must not let a brief in (liveness %v)", inst.GetLiveness())
	}

	backend.captured = true
	manager.RefreshStatuses()
	if got := inst.GetLiveness(); got != session.LiveReady {
		t.Fatalf("anti-vacuous: a captured idle pane should read Ready, got %v", got)
	}
	if !proposalBriefReady(inst) {
		t.Fatal("a capture showing the pane idle must let the brief in")
	}
}

// TestProposalBriefReadyTakesAPausedRowWithoutACapture (#6976): a sandbox
// paused for idleness is never probed after a restart, so a capture gate alone
// would hold its brief forever. Its pause is the idle proof; the send resumes
// it before pasting.
func TestProposalBriefReadyTakesAPausedRowWithoutACapture(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	backend := &flakyCaptureBackend{FakeBackend: session.NewFakeBackend()}
	inst := registerStarted(t, manager, repoID, repoPath, "paused", backend, true, session.Ready)
	if proposalBriefReady(inst) {
		t.Fatal("anti-vacuous: an unpaused row with no capture takes no brief")
	}
	inst.ReconcilePaused(&session.PausedData{Since: time.Now(), Reason: "idle"})
	if !proposalBriefReady(inst) {
		t.Fatal("a row paused for idleness must take its brief without a capture")
	}
	inst.SetInFlightOpForTest(session.OpRestoring)
	if proposalBriefReady(inst) {
		t.Fatal("an operation in flight still holds the brief on a paused row")
	}
}
