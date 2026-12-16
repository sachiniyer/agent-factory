package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
)

// weeklyRefusalPane is a limited Claude pane that has already been fed the same
// prompt several times: each delivery printed the same weekly banner below it.
// A capture of the visible window holds whole repeats only, so every capture is
// byte-identical — the shape in #8473 where a new banner sits exactly where the
// last one did, with the same count and the same reset phrase.
var weeklyRefusalPane = strings.Repeat(
	"> nightly release check\n"+
		"  ⎿  You've hit your weekly limit · resets Dec 16, 5am (America/Los_Angeles)\n"+
		"     /usage-credits to finish what you're working on.\n\n", 3) + "> "

// appendWeeklyRefusal appends the refusal record Claude writes when it turns a
// prompt down at the weekly wall (fabricated content, the real shape).
func appendWeeklyRefusal(t *testing.T, path string, recordedAt, resetsAt time.Time) {
	t.Helper()
	rec := map[string]any{
		"type":      "assistant",
		"timestamp": recordedAt.UTC().Format(time.RFC3339Nano),
		"message": map[string]any{
			"model": "<synthetic>",
			"role":  "assistant",
			"content": []any{map[string]any{"type": "text",
				"text": "You've hit your weekly limit · resets Dec 16, 5am (America/Los_Angeles)"}},
		},
		"apiError": "usage_limit_reached",
		"apiErrorParams": map[string]any{"rate_limit_info": map[string]any{
			"status": "rejected", "rateLimitType": "seven_day", "resetsAt": resetsAt.Unix(),
		}},
		"isApiErrorMessage": true,
		"session_id":        "28e1b947-ba23-4588-988b-3c688b6f241c",
	}
	line, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		t.Fatal(err)
	}
}

// TestPollParksEachRepeatedWeeklyRefusalAfterADeliveredPrompt replays #8473:
// a prompt is delivered into a session at its weekly wall, Claude refuses it
// and prints the same banner again, and that repeats. Each refusal is a fresh
// wall, so every poll after it must park the row and show the usage limit —
// not read the repeat as the leftover of the wall the row already moved past
// and settle Ready, which let every later delivery go into the limited pane.
// The control at the end is #6959's residue case: a delivered prompt Claude
// did NOT refuse (the limit really lifted) leaves the old banner as residue.
const (
	replayOwnConvID     = "28e1b947-ba23-4588-988b-3c688b6f241c"
	replaySiblingConvID = "11111111-2222-3333-4444-555555555555"
)

// newWeeklyRefusalReplay builds an auto-resume manager whose claude session
// is parked on weeklyRefusalPane's wall with a reset that has passed, and
// whose Claude transcripts live in a temp config dir under the project
// directory Claude derives from the session's worktree. bindOwn records the
// session's own conversation id — the only transcript whose refusals are
// attributable to it. It returns the project directory transcripts go in.
func newWeeklyRefusalReplay(t *testing.T, bindOwn bool) (*Manager, *session.Instance, *limitResumeBackend, func(time.Duration), string) {
	t.Helper()
	advance := withFrozenClock(t)
	base := nowFunc()
	manager, _, inst, backend := newAutoResumeManager(t, "", true, "nightly release check", base.Add(-time.Hour))

	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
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
	if bindOwn {
		if err := os.WriteFile(filepath.Join(dirs[0], replayOwnConvID+".jsonl"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if !inst.SetAgentConversation(session.AgentConversationData{Agent: "claude", ID: replayOwnConvID}) {
			t.Fatal("the fixture must bind the session's own conversation id")
		}
	}

	sighting := manager.limitDetector.Load().Sight(weeklyRefusalPane, inst.ResolvedAgent(), nowFunc())
	if !sighting.Hit || sighting.BannerText != "You've hit your weekly limit" {
		t.Fatalf("the fixture pane must hit the weekly banner, got %+v", sighting)
	}
	// The row's first wall, already parked from this pane with a reset that
	// has passed — the resume that answers it is the first delivered prompt.
	inst.SetLimitReachedAtEvidence(base.Add(-time.Hour), sighting.Evidence,
		session.LimitBanner{Prefix: sighting.BannerPrefix, Count: sighting.BannerCount}, false)
	return manager, inst, backend, advance, dirs[0]
}

func TestPollParksEachRepeatedWeeklyRefusalAfterADeliveredPrompt(t *testing.T) {
	manager, inst, backend, advance, project := newWeeklyRefusalReplay(t, true)
	transcript := filepath.Join(project, replayOwnConvID+".jsonl")
	resetAt, _ := inst.LimitResetAt()
	for cycle := 1; cycle <= 3; cycle++ {
		// Past reset+grace the scheduler delivers the prompt and clears the wall.
		advance(resetAt.Sub(nowFunc()) + limitResumeGrace + time.Second)
		manager.ResumeLimitedSessions()
		if _, _, prompts := backend.snapshot(); len(prompts) != cycle {
			t.Fatalf("cycle %d: want %d delivered prompts, got %v", cycle, cycle, prompts)
		}
		if inst.LimitReached() {
			t.Fatalf("cycle %d: the landed send clears the wall", cycle)
		}

		// Claude refuses the prompt and prints the same banner; the pane
		// capture is unchanged byte for byte.
		resetAt = nowFunc().Add(time.Hour)
		appendWeeklyRefusal(t, transcript, nowFunc().Add(time.Second), resetAt)
		advance(2 * time.Second)

		_, epoch := inst.InFlightOpAndEpoch()
		manager.resolveIdleLiveness(inst, weeklyRefusalPane, epoch)
		if !inst.LimitReached() {
			t.Fatalf("cycle %d: a banner Claude printed for a just-delivered prompt is a fresh wall; liveness = %v",
				cycle, inst.GetLiveness())
		}
		if got := session.IdleReasonFor(inst.ToInstanceData()); got != session.IdleReasonUsageLimit {
			t.Fatalf("cycle %d: idle reason = %q, want %q", cycle, got, session.IdleReasonUsageLimit)
		}
		if got, ok := inst.LimitResetAt(); !ok || !got.Equal(resetAt) {
			t.Fatalf("cycle %d: the fresh wall parks on its own refusal's reset: got %v (ok=%v), want %v",
				cycle, got, ok, resetAt)
		}
	}

	// Control: the next delivered prompt goes through and Claude records no
	// refusal. The unchanged banner is the leftover of the wall the row just
	// moved past — residue, never a wall.
	advance(resetAt.Sub(nowFunc()) + limitResumeGrace + time.Second)
	manager.ResumeLimitedSessions()
	if _, _, prompts := backend.snapshot(); len(prompts) != 4 {
		t.Fatalf("control: want 4 delivered prompts, got %v", prompts)
	}
	advance(2 * time.Second)
	_, epoch := inst.InFlightOpAndEpoch()
	manager.resolveIdleLiveness(inst, weeklyRefusalPane, epoch)
	if inst.LimitReached() {
		t.Fatal("control: with no refusal after the prompt, the old banner is residue")
	}
	if got := inst.GetLiveness(); got != session.LiveReady {
		t.Fatalf("control: liveness = %v, want ready", got)
	}
}

// TestPollIgnoresASiblingSessionsWeeklyRefusal is #8473 review finding 2:
// two Claude sessions in one repo write their transcripts into the same
// project directory. Only the sibling's prompt was refused; this session's
// delivered prompt went through, so its old banner is residue. A refusal this
// session cannot attribute to its own conversation must not park it.
func TestPollIgnoresASiblingSessionsWeeklyRefusal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		bindOwn bool
	}{
		{"own conversation bound, only the sibling refused", true},
		{"no conversation captured, only the sibling refused", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, inst, backend, advance, project := newWeeklyRefusalReplay(t, tc.bindOwn)
			resetAt, _ := inst.LimitResetAt()

			advance(resetAt.Sub(nowFunc()) + limitResumeGrace + time.Second)
			manager.ResumeLimitedSessions()
			if _, _, prompts := backend.snapshot(); len(prompts) != 1 {
				t.Fatalf("want 1 delivered prompt, got %v", prompts)
			}
			appendWeeklyRefusal(t, filepath.Join(project, replaySiblingConvID+".jsonl"),
				nowFunc().Add(time.Second), nowFunc().Add(time.Hour))
			advance(2 * time.Second)

			_, epoch := inst.InFlightOpAndEpoch()
			manager.resolveIdleLiveness(inst, weeklyRefusalPane, epoch)
			if inst.LimitReached() {
				t.Fatal("a sibling session's refusal must not park this session")
			}
			if got := inst.GetLiveness(); got != session.LiveReady {
				t.Fatalf("liveness = %v, want ready", got)
			}
		})
	}
}
