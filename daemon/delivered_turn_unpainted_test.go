package daemon

import (
	"os"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// TestIdleLivenessHoldsUntilDeliveredTurnPaints pins #8317's pre-paint window
// at the poll. The delivery baseline is the frame captured with Enter, so a
// still pane after a confirmed delivery is the agent not having painted its
// turn yet: the row keeps Running instead of reading finished. Any pane change
// after the attempt releases the hold, so an instant finish still settles on
// the tick that sees it, and a usage-limit wall still parks on its own tick.
func TestIdleLivenessHoldsUntilDeliveredTurnPaints(t *testing.T) {
	raw, err := os.ReadFile("../task/testdata/claude_idle_after_turn.ansi")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	finished := string(raw)
	attempt := time.Date(2026, 12, 23, 1, 53, 20, 0, time.UTC)
	now := attempt.Add(2 * time.Second)
	prev := nowFunc
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = prev })

	newRow := func(t *testing.T) (*Manager, *session.Instance) {
		t.Helper()
		manager, repoID, repoPath := newStatusTestManager(t)
		inst := registerStarted(t, manager, repoID, repoPath, "lane", readyFakeBackend{session.NewFakeBackend()}, true, session.Running)
		inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, tmux.ProgramClaude))
		if !inst.RecordPromptAttempt(session.PromptDelivered, attempt) {
			t.Fatal("RecordPromptAttempt refused")
		}
		return manager, inst
	}
	settle := func(manager *Manager, inst *session.Instance, pane string) {
		_, epoch := inst.InFlightOpAndEpoch()
		manager.resolveIdleLiveness(inst, pane, epoch)
	}

	t.Run("an unchanged pane after delivery keeps Running", func(t *testing.T) {
		manager, inst := newRow(t)
		settle(manager, inst, finished)
		if got := inst.GetLiveness(); got != session.LiveRunning {
			t.Fatalf("liveness = %v, want Running until the delivered turn paints", got)
		}
	})

	t.Run("a pane change after delivery releases the hold", func(t *testing.T) {
		manager, inst := newRow(t)
		_, epoch := inst.InFlightOpAndEpoch()
		inst.RecordPaneChurnCheckpointAtEpoch(attempt.Add(time.Second), epoch)
		settle(manager, inst, finished)
		if got := inst.GetLiveness(); got != session.LiveReady {
			t.Fatalf("liveness = %v, want Ready: the turn painted and finished", got)
		}
	})

	t.Run("a usage-limit wall still parks while held", func(t *testing.T) {
		manager, inst := newRow(t)
		settle(manager, inst, weeklyTimeOnlyPane)
		if !inst.LimitReached() {
			t.Fatalf("liveness = %v, want LimitReached on the same tick", inst.GetLiveness())
		}
	})
}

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
