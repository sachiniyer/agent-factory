package task

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

const (
	refusalWaitConvID = "28e1b947-ba23-4588-988b-3c688b6f241c"
	refusalWaitPane   = "> nightly release check\n" +
		"  ⎿  You've hit your weekly limit · resets Dec 16, 5am (America/Los_Angeles)\n" +
		"     /usage-credits to finish what you're working on.\n"
)

// bindRefusalTranscript gives inst a worktree, a temp Claude config dir and a
// bound conversation, and returns the path of the session's own transcript.
func bindRefusalTranscript(t *testing.T, inst *session.Instance) string {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	gw, err := sessiongit.NewGitWorktreeFromStorage(inst.Path, t.TempDir(), inst.Title, "wait", "", false, true)
	if err != nil {
		t.Fatal(err)
	}
	inst.SetGitWorktreeForTest(gw)
	// A started session always has its Agent tab; the conversation id lives
	// there. NewTmuxSession only builds the handle — no tmux is started.
	inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, tmux.ProgramClaude))
	_, dirs, err := inst.ClaudeRunTranscriptDirs()
	if err != nil || len(dirs) == 0 {
		t.Fatalf("ClaudeRunTranscriptDirs = %v, %v", dirs, err)
	}
	if err := os.MkdirAll(dirs[0], 0o755); err != nil {
		t.Fatal(err)
	}
	if !inst.SetAgentConversation(session.AgentConversationData{Agent: "claude", ID: refusalWaitConvID}) {
		t.Fatal("the fixture must bind the session's own conversation id")
	}
	return filepath.Join(dirs[0], refusalWaitConvID+".jsonl")
}

// writeWeeklyRefusal writes the refusal record Claude leaves when it turns a
// prompt down at the weekly wall (fabricated content, the real shape).
func writeWeeklyRefusal(t *testing.T, path string, recordedAt, resetsAt time.Time) {
	t.Helper()
	line, err := json.Marshal(map[string]any{
		"type":      "assistant",
		"timestamp": recordedAt.UTC().Format(time.RFC3339),
		"message": map[string]any{"model": "<synthetic>", "role": "assistant",
			"content": []any{map[string]any{"type": "text",
				"text": "You've hit your weekly limit · resets Dec 16, 5am (America/Los_Angeles)"}}},
		"apiError": "usage_limit_reached",
		"apiErrorParams": map[string]any{"rate_limit_info": map[string]any{
			"status": "rejected", "rateLimitType": "seven_day", "resetsAt": resetsAt.Unix()}},
		"isApiErrorMessage": true,
		"session_id":        refusalWaitConvID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestWaitForReadyCarriesFreshRefusalIntoThePark is #8518's Codex finding on
// the readiness path (#8473): a row parked on a weekly wall whose reset has
// passed gets a prompt, Claude refuses it, and the pane shows the identical
// banner. The readiness wait must report a LimitReachedError marked as a fresh
// refusal with the refusal's own reset, and the park that consumes it must
// take that reset rather than the recorded wall's spent one — otherwise the
// delivery retries against a deadline that has already passed. The control is
// the expired wall's OWN refusal: it names the spent reset, so the wall
// retires and the wait sends past the banner.
func TestWaitForReadyCarriesFreshRefusalIntoThePark(t *testing.T) {
	defer setWaitForReadyTimingForTest(2*time.Second, time.Millisecond)()
	// A fixed clock (#8556, #8634): the banner names "Dec 16", and a dated
	// reset still ahead is a live wall, so reading it against the real clock
	// would flip this test every year in the week before Dec 16. Two days
	// past that date the banner's own reset is spent, as the test intends.
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	defer setWaitLimitForTest(NewLimitDetector(nil), func() time.Time { return now })()

	spentReset := now.Add(-10 * time.Minute)
	attempt := now.Add(-time.Minute)
	sighting := NewLimitDetector(nil).Sight(refusalWaitPane, "claude", now)
	if !sighting.Hit {
		t.Fatal("the fixture pane must hit the weekly banner")
	}
	anchor := session.LimitBanner{Prefix: sighting.BannerPrefix, Count: sighting.BannerCount}

	t.Run("a fresh refusal parks with the new reset", func(t *testing.T) {
		freshReset := now.Add(5 * time.Hour)
		inst := newPreviewInstanceWithProgram(t, "claude", func() (string, error) { return refusalWaitPane, nil })
		transcript := bindRefusalTranscript(t, inst)
		inst.SetLimitReachedAtEvidence(spentReset, sighting.Evidence, anchor, false)
		inst.RecordPromptAttempt(session.PromptDelivered, attempt)
		writeWeeklyRefusal(t, transcript, now.Add(-30*time.Second), freshReset)

		var limitErr *LimitReachedError
		if err := WaitForReady(context.Background(), inst); !errors.As(err, &limitErr) {
			t.Fatalf("a fresh refusal renewing the expired wall must park, got %v", err)
		}
		if !limitErr.FreshRefusal {
			t.Fatal("the readiness error must carry the fresh-refusal verdict to its park")
		}
		if !limitErr.ResetAt.Equal(freshReset) {
			t.Fatalf("ResetAt = %v, want the refusal's %v", limitErr.ResetAt, freshReset)
		}

		// The park a delivery makes from the error (not a fresh runtime: the
		// pane is the one the row already parked on).
		inst.SetLimitReachedAtEvidence(limitErr.ResetAt, limitErr.Evidence, session.LimitBanner{
			Prefix: limitErr.BannerPrefix, Count: limitErr.BannerCount, FreshRefusal: limitErr.FreshRefusal,
		}, false)
		if got, ok := inst.LimitResetAt(); !ok || !got.Equal(freshReset) {
			t.Fatalf("the park must take the refusal's reset %v, got %v (ok=%v)", freshReset, got, ok)
		}
	})

	t.Run("the expired wall's own refusal still retires", func(t *testing.T) {
		calls := 0
		inst := newPreviewInstanceWithProgram(t, "claude", func() (string, error) {
			calls++
			if calls == 1 {
				return refusalWaitPane, nil
			}
			return "transcript above\n❯ ", nil
		})
		transcript := bindRefusalTranscript(t, inst)
		inst.SetLimitReachedAtEvidence(spentReset, sighting.Evidence, anchor, false)
		inst.RecordPromptAttempt(session.PromptDelivered, attempt)
		// Stamped after the prompt, but it is the wall's own refusal: it names
		// the reset that has already passed.
		writeWeeklyRefusal(t, transcript, now.Add(-30*time.Second), spentReset)

		if err := WaitForReady(context.Background(), inst); err != nil {
			t.Fatalf("the expired wall's own refusal is residue; the wait must send past it, got %v", err)
		}
	})
}
