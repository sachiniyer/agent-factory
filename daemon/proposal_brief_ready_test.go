package daemon

import (
	"testing"

	"github.com/sachiniyer/agent-factory/session"
)

// TestProposalBriefReadyNeedsNoOperation pins the #8317 reader audit: a row
// whose liveness reads Ready while an operation is in flight is not idle, so a
// proposal brief must not be pasted into it.
func TestProposalBriefReadyNeedsNoOperation(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerStarted(t, manager, repoID, repoPath, "lane", readyFakeBackend{session.NewFakeBackend()}, true, session.Ready)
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
