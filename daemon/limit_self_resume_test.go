package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

var errNoLimitResumeScreen = errors.New("no pane in this fixture")

// withLimitResumeScreen makes the due-time screen read return each screen in
// turn (the last one repeats), with the agent alive or not.
func withLimitResumeScreen(t *testing.T, alive bool, screens ...string) {
	t.Helper()
	prevScreen, prevAlive := limitResumeScreen, limitResumeAgentAlive
	t.Cleanup(func() { limitResumeScreen, limitResumeAgentAlive = prevScreen, prevAlive })
	n := 0
	limitResumeScreen = func(*session.Instance) (string, error) {
		s := screens[min(n, len(screens)-1)]
		n++
		return s, nil
	}
	limitResumeAgentAlive = func(*session.Instance) bool { return alive }
}

const (
	selfResumeWall = "  ⎿  You've hit your weekly limit · resets 1pm (UTC)\n" +
		"  ⚠ Usage limit reached · limit resets 1pm\n" +
		"    Continuing automatically at 1pm · esc to cancel · /usage-credits to continue now\n"
	plainWall = "  ⎿  You've hit your weekly limit · resets 1pm (UTC)\n\n❯ \n"
)

// recordedPane is one of the task package's recorded Claude panes.
func recordedPane(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "task", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// dueSelfResume parks a session, then moves the clock past its due time.
func dueSelfResume(t *testing.T) (*Manager, *session.Instance, *limitResumeBackend, func(time.Duration)) {
	t.Helper()
	advance := withFrozenClock(t)
	resetAt := nowFunc().Add(time.Hour)
	manager, _, inst, backend := newAutoResumeManager(t, "", true, "finish the migration", resetAt)
	advance(time.Hour + limitResumeGrace + time.Second)
	return manager, inst, backend, advance
}

// #8753: at due the agent is working — Claude resumed by itself. The park
// settles and af sends nothing.
func TestSelfResumeWorkingAtDueSendsNothing(t *testing.T) {
	manager, inst, backend, _ := dueSelfResume(t)
	withLimitResumeScreen(t, true, recordedPane(t, "claude_working_thinking.ansi"))
	manager.ResumeLimitedSessions()
	if _, _, prompts := backend.snapshot(); len(prompts) != 0 {
		t.Fatalf("af typed a second turn into a session that resumed by itself: %v", prompts)
	}
	if inst.LimitReached() {
		t.Fatal("the park must settle")
	}
}

// The wall and its promise are still there at due: af waits one grace period
// and looks again; the clause is gone and the agent works, so it settles
// without sending.
func TestSelfResumeClauseStillThereThenGone(t *testing.T) {
	manager, inst, backend, advance := dueSelfResume(t)
	withLimitResumeScreen(t, true, selfResumeWall, recordedPane(t, "claude_working_thinking.ansi"))
	manager.ResumeLimitedSessions()
	if _, _, prompts := backend.snapshot(); len(prompts) != 0 || !inst.LimitReached() {
		t.Fatalf("while the promise stands af waits: prompts=%v parked=%v", prompts, inst.LimitReached())
	}
	advance(limitResumeGrace + time.Second)
	manager.ResumeLimitedSessions()
	if _, _, prompts := backend.snapshot(); len(prompts) != 0 {
		t.Fatalf("af sent after Claude resumed: %v", prompts)
	}
	if inst.LimitReached() {
		t.Fatal("the park must settle once the agent resumed")
	}
}

// A promise that is never kept is waited on a bounded number of times; then
// af resumes as before.
func TestSelfResumeIsWaitedOnABoundedNumberOfTimes(t *testing.T) {
	manager, _, backend, advance := dueSelfResume(t)
	withLimitResumeScreen(t, true, selfResumeWall)
	for i := 0; i < selfResumeLooks; i++ {
		manager.ResumeLimitedSessions()
		if _, _, prompts := backend.snapshot(); len(prompts) != 0 {
			t.Fatalf("look %d sent: %v", i+1, prompts)
		}
		advance(limitResumeGrace + time.Second)
	}
	manager.ResumeLimitedSessions()
	if _, _, prompts := backend.snapshot(); len(prompts) != 1 {
		t.Fatalf("after %d looks af resumes as before; prompts=%v", selfResumeLooks, prompts)
	}
}

// The clause is on screen but the Claude process is dead: nobody will keep the
// promise, so af resumes as before.
func TestSelfResumeDeadAgentIsResumed(t *testing.T) {
	manager, _, backend, _ := dueSelfResume(t)
	withLimitResumeScreen(t, false, selfResumeWall)
	manager.ResumeLimitedSessions()
	if _, _, prompts := backend.snapshot(); len(prompts) != 1 {
		t.Fatalf("a dead agent keeps no promise; af must resume: prompts=%v", prompts)
	}
}

// A plain banner — no promise, or Esc pressed — is resumed as today.
func TestSelfResumePlainBannerIsSent(t *testing.T) {
	manager, _, backend, _ := dueSelfResume(t)
	withLimitResumeScreen(t, true, plainWall)
	manager.ResumeLimitedSessions()
	if _, _, prompts := backend.snapshot(); len(prompts) != 1 {
		t.Fatalf("a plain banner is resumed as before: prompts=%v", prompts)
	}
}

// The wall gone from an idle screen also means it resumed by itself.
func TestSelfResumeWallGoneSettles(t *testing.T) {
	manager, inst, backend, _ := dueSelfResume(t)
	withLimitResumeScreen(t, true, recordedPane(t, "claude_idle_fresh.ansi"))
	manager.ResumeLimitedSessions()
	if _, _, prompts := backend.snapshot(); len(prompts) != 0 || inst.LimitReached() {
		t.Fatalf("a gone wall settles without a send: prompts=%v parked=%v", prompts, inst.LimitReached())
	}
}
