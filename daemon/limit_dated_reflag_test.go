package daemon

import (
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/sachiniyer/agent-factory/task"
)

// datedWeeklyPane is the #8634 pane: a Claude session at its weekly wall, the
// banner naming an explicit date that is still ahead of the poll.
const datedWeeklyPane = "> nightly release check\n" +
	"  ⎿  You've hit your weekly limit · resets Dec 23, 5am (America/Los_Angeles)\n" +
	"     /usage-credits to finish what you're working on.\n\n> "

// TestPollReflagsALiveDatedWeeklyBannerAndParksDeliveries replays #8634: the
// row's recorded wall carries the banner's own phrase at a reset that already
// passed, the resume sweep cleared it, and the pane still shows the weekly
// banner — whose own date is three days ahead. No new turn starts, so the
// transcript records no fresh refusal. The poll must re-flag the row with the
// banner's reset, and a task delivery must then park instead of typing into
// the quota-dead composer.
//
// Every clock the decision reads is fixed (#8556): nowFunc is pinned to the
// poll instant, and the recorded reset lies in 2026, so the session's own
// clock reads it as expired whenever the suite runs.
func TestPollReflagsALiveDatedWeeklyBannerAndParksDeliveries(t *testing.T) {
	pollAt := time.Date(2026, 12, 20, 10, 7, 0, 0, time.UTC)
	bannerReset := time.Date(2026, 12, 23, 13, 0, 0, 0, time.UTC)
	spentReset := time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)
	prev := nowFunc
	nowFunc = func() time.Time { return pollAt }
	t.Cleanup(func() { nowFunc = prev })

	manager, repoID, repoPath := newStatusTestManager(t)
	recorder := &promptRecorder{}
	backend := recordingBackend{readyFakeBackend{session.NewFakeBackend()}, recorder}
	inst := registerStarted(t, manager, repoID, repoPath, "root", backend, true, session.Running)
	inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, tmux.ProgramClaude))

	sighting := manager.limitDetector.Load().Sight(datedWeeklyPane, inst.ResolvedAgent(), nowFunc())
	if !sighting.Hit || !sighting.ResetDated || !sighting.ResetAt.Equal(bannerReset) {
		t.Fatalf("the fixture pane must hit a dated weekly banner resetting at %v, got %+v", bannerReset, sighting)
	}
	// The recorded wall: the banner's phrase at a spent instant, cleared by
	// a landed resume send.
	inst.SetLimitReachedAtEvidence(spentReset, sighting.Evidence,
		session.LimitBanner{Prefix: sighting.BannerPrefix, Count: sighting.BannerCount}, false)
	inst.ClearLimitReachedSent()
	if inst.LimitReached() {
		t.Fatal("the fixture must start from the cleared row")
	}

	_, epoch := inst.InFlightOpAndEpoch()
	manager.resolveIdleLiveness(inst, datedWeeklyPane, epoch)
	if !inst.LimitReached() {
		t.Fatalf("a banner naming a reset still ahead is a live wall; liveness = %v", inst.GetLiveness())
	}
	if got, ok := inst.LimitResetAt(); !ok || !got.Equal(bannerReset) {
		t.Fatalf("the row must park on the banner's own reset %v, got %v (ok=%v)", bannerReset, got, ok)
	}
	if inst.LimitWallPromptSent() {
		t.Fatal("the re-flagged wall's resume has not been sent; the expired wall's tombstone must not ride over")
	}
	if got := session.IdleReasonFor(inst.ToInstanceData()); got != session.IdleReasonUsageLimit {
		t.Fatalf("idle reason = %q, want %q", got, session.IdleReasonUsageLimit)
	}

	// The nightly delivery now parks at the wall instead of typing (#4223).
	routeTaskDeliveryToManager(t, manager)
	addTargetedCronTask(t, "a8634001", repoPath, "root", "nightly release check")
	if err := RunTask("a8634001", task.ProjectExpectation{}); err != nil {
		t.Fatalf("RunTask: %v", err)
	}
	if got := recorder.snapshot(); len(got) != 0 {
		t.Fatalf("a delivery to the re-flagged row typed into the limited pane: %v", got)
	}
	stored, err := task.GetTask("a8634001")
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if stored.LastRunStatus != TaskStatusLimitParked {
		t.Fatalf("delivery recorded status %q, want %q", stored.LastRunStatus, TaskStatusLimitParked)
	}
}
