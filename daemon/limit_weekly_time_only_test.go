package daemon

import (
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// weeklyTimeOnlyPane is the #8634 time-only case: Claude drops the date from
// a weekly banner's reset clause once the reset is less than a day away.
const weeklyTimeOnlyPane = "> nightly release check\n" +
	"  ⎿  You've hit your weekly limit · resets 7am (America/Los_Angeles)\n" +
	"     /usage-credits to finish what you're working on.\n\n> "

// TestPollWeeklyTimeOnlyBanner pins both halves of the #8634 time-only fix
// at the poll. A weekly banner first read after its clock time names
// tomorrow's reset, not today's spent one: under the 5-hour bound (#8546) the
// row parked on an expired claim and the sweep resumed it into the dead quota
// at once. And once a row has recorded the banner, re-reading it past the
// reset never rolls the stored reset forward a day: the same phrase at the
// same position is the same wall (#6765), whatever a fresh parse would say.
func TestPollWeeklyTimeOnlyBanner(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatalf("load America/Los_Angeles: %v", err)
	}
	today7 := time.Date(2026, 12, 23, 7, 0, 0, 0, la).UTC()
	tomorrow7 := time.Date(2026, 12, 24, 7, 0, 0, 0, la).UTC()
	var now time.Time
	prev := nowFunc
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = prev })

	poll := func(t *testing.T, inst *session.Instance, manager *Manager, at time.Time) time.Time {
		t.Helper()
		now = at
		_, epoch := inst.InFlightOpAndEpoch()
		manager.resolveIdleLiveness(inst, weeklyTimeOnlyPane, epoch)
		if !inst.LimitReached() {
			t.Fatalf("poll at %v: the weekly banner must park the row; liveness = %v", at, inst.GetLiveness())
		}
		got, ok := inst.LimitResetAt()
		if !ok {
			t.Fatalf("poll at %v: the parked row lost its reset", at)
		}
		return got
	}
	newRow := func(t *testing.T) (*Manager, *session.Instance) {
		t.Helper()
		manager, repoID, repoPath := newStatusTestManager(t)
		inst := registerStarted(t, manager, repoID, repoPath, "root", readyFakeBackend{session.NewFakeBackend()}, true, session.Running)
		inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, tmux.ProgramClaude))
		return manager, inst
	}

	t.Run("first read after the clock time parks on tomorrow's reset", func(t *testing.T) {
		manager, inst := newRow(t)
		if got := poll(t, inst, manager, time.Date(2026, 12, 23, 10, 0, 0, 0, la)); !got.Equal(tomorrow7) {
			t.Fatalf("reset = %v, want tomorrow's %v", got, tomorrow7)
		}
	})

	t.Run("a re-read past the recorded reset keeps it", func(t *testing.T) {
		manager, inst := newRow(t)
		if got := poll(t, inst, manager, time.Date(2026, 12, 23, 6, 0, 0, 0, la)); !got.Equal(today7) {
			t.Fatalf("first read before 7am: reset = %v, want today's %v", got, today7)
		}
		for _, at := range []time.Time{
			time.Date(2026, 12, 23, 7, 5, 0, 0, la),
			time.Date(2026, 12, 23, 10, 0, 0, 0, la),
		} {
			if got := poll(t, inst, manager, at); !got.Equal(today7) {
				t.Fatalf("re-read at %v moved the reset from %v to %v", at, today7, got)
			}
		}
	})
}
