package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/agentaccount"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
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

// refusedSwapFallback parks a session whose account-swap candidates are all
// refused at admission while its ordinary reset is already due, so the swap
// falls back to the plain resume of the live runtime — the same Claude that
// printed its promise (#8753 review P2).
func refusedSwapFallback(t *testing.T) (*Manager, *session.Instance, *limitResumeBackend) {
	t.Helper()
	base := nowFunc()
	manager, _, inst, backend := newAutoResumeManager(
		t, "", true, "continue the original task", base.Add(-limitResumeGrace-time.Second))
	home, err := config.GetConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"broken", "work"} {
		if _, err := agentaccount.Register(home, tmux.ProgramClaude, name); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}
	writeLimitAccountCandidates(t, "limit_account_candidates = [\"broken\", \"work\"]\n"+
		"[program_overrides]\nclaude = \"claude --continue\"\n")
	manager.Config().LimitAccountCandidates = []string{"broken", "work"}
	inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, "claude --continue"))
	return manager, inst, backend
}

// A refused swap's fallback is a resume to the live runtime, so it runs the
// same check: the promise still on screen waits, nothing is sent.
func TestSelfResumeRefusedSwapFallbackWaits(t *testing.T) {
	manager, inst, backend := refusedSwapFallback(t)
	withLimitResumeScreen(t, true, selfResumeWall)
	manager.ResumeLimitedSessions()
	if _, respawns, prompts := backend.snapshot(); respawns != 0 || len(prompts) != 0 {
		t.Fatalf("the fallback typed into a session that promised to resume: respawns=%d prompts=%v", respawns, prompts)
	}
	if !inst.LimitReached() {
		t.Fatal("while the promise stands the park stays")
	}
}

// And an agent already working settles the park with nothing sent.
func TestSelfResumeRefusedSwapFallbackWorking(t *testing.T) {
	manager, inst, backend := refusedSwapFallback(t)
	withLimitResumeScreen(t, true, recordedPane(t, "claude_working_thinking.ansi"))
	manager.ResumeLimitedSessions()
	if _, _, prompts := backend.snapshot(); len(prompts) != 0 {
		t.Fatalf("the fallback typed into a working session: %v", prompts)
	}
	if inst.LimitReached() {
		t.Fatal("the park must settle")
	}
}

// The look budget belongs to one wall: a new wall recorded on the row starts
// it again (#8753 review P3).
func TestSelfResumeLooksStartAgainForANewWall(t *testing.T) {
	manager, inst, backend, advance := dueSelfResume(t)
	withLimitResumeScreen(t, true, selfResumeWall)
	for i := 0; i < selfResumeLooks; i++ {
		manager.ResumeLimitedSessions()
		advance(limitResumeGrace + time.Second)
	}
	if _, _, prompts := backend.snapshot(); len(prompts) != 0 {
		t.Fatalf("still waiting: %v", prompts)
	}
	inst.SetLimitReached(nowFunc().Add(-limitResumeGrace - time.Second)) // a new wall, already due
	manager.ResumeLimitedSessions()
	if _, _, prompts := backend.snapshot(); len(prompts) != 0 {
		t.Fatalf("a new wall gets its own looks; af sent at once: %v", prompts)
	}
}

// dueCodexSelfResume is dueSelfResume for a codex session.
func dueCodexSelfResume(t *testing.T) (*Manager, *session.Instance, *limitResumeBackend) {
	t.Helper()
	manager, inst, backend, _ := dueSelfResume(t)
	shimDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(shimDir, tmux.ProgramCodex), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	inst.Program = tmux.ProgramCodex
	inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, tmux.ProgramCodex))
	if got := inst.ResolvedAgent(); got != tmux.ProgramCodex {
		t.Fatalf("fixture agent = %q, want codex", got)
	}
	return manager, inst, backend
}

// #8887: a codex row parked on a wall codex has since answered — the screen
// shows a submitted prompt and a finished turn below the banner — settles at
// due without the resume prompt being typed into the finished session. This
// is what a row parked wrongly by an older af does after the upgrade.
func TestCodexWallBehindLaterTurnSettlesWithoutSend(t *testing.T) {
	manager, inst, backend := dueCodexSelfResume(t)
	screen := "■ You’ve hit your usage limit. Visit https://chatgpt.com/settings/usage to purchase more credits or try again at Dec\n" +
		"21st, 2026 2:56 PM.\n\n" +
		"› Continue the same task.\n\n" +
		"▸ Worked for 1m 38s • 02:32\n\n" +
		"• Everything is complete. The report was sent.\n\n" +
		"──────────────────────────────────────────────────\n" +
		"» Ask Codex to do anything\n" +
		"──────────────────────────────────────────────────\n"
	withLimitResumeScreen(t, true, screen)
	manager.ResumeLimitedSessions()
	if _, _, prompts := backend.snapshot(); len(prompts) != 0 {
		t.Fatalf("af typed the resume prompt into a finished codex session: %v", prompts)
	}
	if inst.LimitReached() {
		t.Fatal("the park must settle")
	}
}

// A codex wall still standing at due — the banner is the newest thing on
// screen — is resumed as before, and so is a codex screen that shows no
// banner at all: only positive evidence settles a codex park.
func TestCodexWallStandingOrUnreadIsResumed(t *testing.T) {
	for name, screen := range map[string]string{
		"standing":  "■ You've hit your usage limit. Please try again at 6:34 AM.\n\n» Ask Codex to do anything\n",
		"no banner": "",
	} {
		t.Run(name, func(t *testing.T) {
			manager, _, backend := dueCodexSelfResume(t)
			withLimitResumeScreen(t, true, screen)
			manager.ResumeLimitedSessions()
			if _, _, prompts := backend.snapshot(); len(prompts) != 1 {
				t.Fatalf("a codex wall without a later turn is resumed as before: prompts=%v", prompts)
			}
		})
	}
}
