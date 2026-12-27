package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/handoff"
	"github.com/sachiniyer/agent-factory/internal/agentaccount"
	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
)

// #8890: with limit_account_candidates set, a claude session af just moved to
// another account resumes its conversation there, and the old account's limit
// message is redrawn above the handoff prompt and the turn the new account
// served. That message must not park the session, record a limit against the
// new account, or move it on to the next candidate.

// claudeMovedScreen is that screen, spliced from the recorded Claude panes:
// the limited turn, the handoff prompt, a finished turn, the idle composer.
func claudeMovedScreen(t *testing.T) string {
	t.Helper()
	rows := func(name string, from, to int) string {
		return strings.Join(strings.SplitAfter(recordedPane(t, name), "\n")[from:to], "")
	}
	return rows("claude_usage_limit.ansi", 0, 13) +
		"\n❯ [Agent Factory] Handed off from claude account \"\" to claude account \"work\". Continue the same task.\n" +
		rows("claude_idle_after_turn.ansi", 7, 15) +
		rows("claude_idle_after_turn.ansi", 35, 41)
}

// movedClaudeSession swaps a limited ambient claude session to "work" through
// the scheduler, as limit_account_candidates does, then adds "personal" as the
// next candidate. It returns the session on "work", unparked, with the swap's
// one respawn and one prompt already counted.
func movedClaudeSession(t *testing.T) (*Manager, *session.Instance, *limitResumeBackend, func(time.Duration)) {
	t.Helper()
	advance := withFrozenClock(t)
	manager, _, inst, backend := newAutoResumeManager(t, "", true, "finish the migration", nowFunc().Add(time.Hour))
	configureLimitAccountCandidate(t, manager, "work")
	advance(time.Second)
	manager.ResumeLimitedSessions()
	if account, auto := inst.AccountSelection(); account != "work" || !auto || inst.LimitReached() {
		t.Fatalf("fixture: want an unparked session moved to work, got account %q auto %v parked %v", account, auto, inst.LimitReached())
	}
	if _, respawns, prompts := backend.snapshot(); respawns != 1 || len(prompts) != 1 {
		t.Fatalf("fixture: the move is one respawn and one prompt, got %d and %v", respawns, prompts)
	}
	home, err := config.GetConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agentaccount.Register(home, "claude", "personal"); err != nil {
		t.Fatal(err)
	}
	writeLimitAccountCandidates(t, "limit_account_candidates = [\"work\", \"personal\"]\n")
	manager.Config().LimitAccountCandidates = []string{"work", "personal"}
	return manager, inst, backend, advance
}

// writeMovedTranscript writes the session's conversation into work's
// transcript dir. carried is written first and marked as the carry prefix
// (the old account's records); own follows it, as work's.
func writeMovedTranscript(t *testing.T, inst *session.Instance, carried, own []map[string]any) {
	t.Helper()
	gw, err := sessiongit.NewGitWorktreeFromStorage(inst.Path, t.TempDir(), inst.Title, "limited", "", false, true)
	if err != nil {
		t.Fatal(err)
	}
	inst.SetGitWorktreeForTest(gw)
	_, dirs, err := inst.ClaudeRunTranscriptDirs()
	if err != nil || len(dirs) == 0 {
		t.Fatalf("ClaudeRunTranscriptDirs = %v, %v", dirs, err)
	}
	if err := os.MkdirAll(dirs[0], 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dirs[0], replayOwnConvID+".jsonl")
	writeTranscriptLines(t, path, carried...)
	if len(carried) > 0 {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		store, err := handoff.DefaultStore()
		if err != nil {
			t.Fatal(err)
		}
		if err := store.RecordCarriedPrefix(path, info.Size()); err != nil {
			t.Fatal(err)
		}
	}
	prefix, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeTranscriptLines(t, path, own...)
	rest, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(prefix, rest...), 0o600); err != nil {
		t.Fatal(err)
	}
	if !inst.SetAgentConversation(session.AgentConversationData{Agent: "claude", ID: replayOwnConvID}) {
		t.Fatal("the fixture must bind the session's own conversation id")
	}
}

func fiveHourRefusalRecord(at, resetsAt time.Time) map[string]any {
	rec := datedWeeklyRefusalRecord(at, resetsAt)
	rec["message"] = map[string]any{"model": "<synthetic>", "role": "assistant",
		"content": []any{map[string]any{"type": "text", "text": "Claude usage limit reached. Your limit will reset at 2pm (America/New_York)."}}}
	rec["apiErrorParams"] = map[string]any{"rate_limit_info": map[string]any{
		"status": "rejected", "rateLimitType": "five_hour", "resetsAt": resetsAt.Unix()}}
	return rec
}

func observedOn(inst *session.Instance, account string) bool {
	for _, o := range inst.AccountLimitObservations() {
		if o.Account == account {
			return true
		}
	}
	return false
}

func TestClaudeOldLimitAfterMoveIsNotParkedRecordedOrMovedOn(t *testing.T) {
	for name, transcript := range map[string]func(t *testing.T, inst *session.Instance, now time.Time){
		"no transcript": func(*testing.T, *session.Instance, time.Time) {},
		"the old account's refusal carried, work served the handoff turn": func(t *testing.T, inst *session.Instance, now time.Time) {
			writeMovedTranscript(t, inst,
				[]map[string]any{fiveHourRefusalRecord(now.Add(-2*time.Hour), now.Add(3*time.Hour))},
				[]map[string]any{servedTurnRecord(now.Add(-time.Minute))})
		},
	} {
		t.Run(name, func(t *testing.T) {
			manager, inst, backend, advance := movedClaudeSession(t)
			transcript(t, inst, nowFunc())

			_, epoch := inst.InFlightOpAndEpoch()
			manager.resolveIdleLiveness(inst, claudeMovedScreen(t), epoch)
			if inst.LimitReached() {
				t.Fatalf("the old account's message parked the moved session (reset %v)", inst.GetLiveness())
			}
			if got := inst.GetLiveness(); got != session.LiveReady {
				t.Fatalf("liveness = %v, want Ready", got)
			}
			if observedOn(inst, "work") {
				t.Fatalf("a limit was recorded against work: %+v", inst.AccountLimitObservations())
			}

			advance(time.Second)
			manager.ResumeLimitedSessions()
			if _, respawns, prompts := backend.snapshot(); respawns != 1 || len(prompts) != 1 {
				t.Fatalf("the moved session was resumed or moved on: respawns %d, prompts %v", respawns, prompts)
			}
			if account, _ := inst.AccountSelection(); account != "work" {
				t.Fatalf("the moved session was moved on to %q", account)
			}
		})
	}
}

// Control: the same screen, but work's own transcript shows a standing refusal
// with no turn served after it. The transcript overrules the screen's
// "history", so the session parks on work — the expensive error is the miss.
func TestClaudeOldLimitAfterMoveStandingTranscriptRefusalParks(t *testing.T) {
	manager, inst, _, _ := movedClaudeSession(t)
	now := nowFunc()
	writeMovedTranscript(t, inst, nil, []map[string]any{
		servedTurnRecord(now.Add(-10 * time.Minute)),
		fiveHourRefusalRecord(now.Add(-time.Minute), now.Add(3*time.Hour)),
	})
	_, epoch := inst.InFlightOpAndEpoch()
	manager.resolveIdleLiveness(inst, claudeMovedScreen(t), epoch)
	if !inst.LimitReached() {
		t.Fatal("a standing refusal in work's own transcript must park the session")
	}
	if got, ok := inst.LimitResetAt(); !ok || !got.Equal(now.Add(3*time.Hour).Truncate(time.Second)) {
		t.Fatalf("the park takes the transcript's reset, got %v (ok=%v)", got, ok)
	}
}

// A session an older af parked on that message settles at due, before any
// swap candidate is tried: no prompt, no respawn, no move.
func TestClaudeOldLimitParkedByOlderAfSettlesWithoutSendOrMove(t *testing.T) {
	manager, inst, backend, advance := movedClaudeSession(t)
	s := manager.limitDetector.Load().Sight(claudeMovedScreen(t), inst.ResolvedAgent(), nowFunc())
	standing, ok := s.Standing()
	if !ok {
		t.Fatalf("fixture: the screen must be superseded, got %+v", s)
	}
	inst.SetLimitReachedAtEvidence(standing.ResetAt, standing.Evidence,
		session.LimitBanner{Prefix: standing.BannerPrefix, Count: standing.BannerCount}, false)
	withLimitResumeScreen(t, true, claudeMovedScreen(t))

	advance(time.Second)
	manager.ResumeLimitedSessions()
	if _, respawns, prompts := backend.snapshot(); respawns != 1 || len(prompts) != 1 {
		t.Fatalf("af resumed or moved the finished session: respawns %d, prompts %v", respawns, prompts)
	}
	if account, _ := inst.AccountSelection(); account != "work" {
		t.Fatalf("the session was moved on to %q", account)
	}
	if inst.LimitReached() {
		t.Fatal("the park must settle")
	}
}

// The plain-resume path (no swap planned): a claude row parked on the old
// message settles at due through selfResumeCheck, which reads the screen once;
// wallBehindLaterTurn does not read it a second time.
func TestClaudeOldLimitPlainResumeSettlesOnOneCapture(t *testing.T) {
	manager, inst, backend, _ := dueSelfResume(t)
	prevScreen, prevAlive := limitResumeScreen, limitResumeAgentAlive
	t.Cleanup(func() { limitResumeScreen, limitResumeAgentAlive = prevScreen, prevAlive })
	captures := 0
	limitResumeScreen = func(*session.Instance) (string, error) {
		captures++
		return claudeMovedScreen(t), nil
	}
	limitResumeAgentAlive = func(*session.Instance) bool { return true }

	manager.ResumeLimitedSessions()
	if _, _, prompts := backend.snapshot(); len(prompts) != 0 {
		t.Fatalf("af typed the resume prompt into a finished claude session: %v", prompts)
	}
	if inst.LimitReached() {
		t.Fatal("the park must settle")
	}
	if captures != 1 {
		t.Fatalf("a plain claude due pass read the screen %d times, want 1", captures)
	}
}
