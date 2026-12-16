package session

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestClaudeRefusedSinceLastPrompt pins #8473's fresh-refusal signal: only a
// refusal the transcript recorded AFTER the row's latest prompt attempt, for
// the wall the pane shows, proves the banner is a new emission.
func TestClaudeRefusedSinceLastPrompt(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	attempt := now.Add(-time.Minute)
	resetsAt := now.Add(20 * time.Hour).Unix()
	weeklyText := "You've hit your weekly limit · resets Dec 16, 5am (America/Los_Angeles)"
	weeklyBanner := "You've hit your weekly limit"
	stamp := func(at time.Time) string { return at.UTC().Format(time.RFC3339) }

	build := func(t *testing.T, records ...[]byte) *Instance {
		t.Helper()
		inst, workDir := claudeLimitInstance(t, "")
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeClaudeTranscript(t, claudeLimitConfigDir(t, home, ""), workDir,
			"28e1b947-ba23-4588-988b-3c688b6f241c", records...)
		return inst
	}

	t.Run("a refusal after the delivered prompt is fresh", func(t *testing.T) {
		inst := build(t, claudeLimitRecordWith(t, stamp(attempt.Add(time.Second)), weeklyText, "seven_day", resetsAt))
		inst.RecordPromptAttempt(PromptDelivered, attempt)
		require.True(t, inst.ClaudeRefusedSinceLastPrompt(now, weeklyBanner))
	})

	t.Run("a refusal from before the prompt is the old wall's", func(t *testing.T) {
		inst := build(t, claudeLimitRecordWith(t, stamp(attempt.Add(-time.Hour)), weeklyText, "seven_day", resetsAt))
		inst.RecordPromptAttempt(PromptDelivered, attempt)
		require.False(t, inst.ClaudeRefusedSinceLastPrompt(now, weeklyBanner),
			"a prompt Claude did not refuse leaves no record after it: the banner may be residue")
	})

	t.Run("no prompt attempt proves nothing", func(t *testing.T) {
		inst := build(t, claudeLimitRecordWith(t, stamp(attempt.Add(time.Second)), weeklyText, "seven_day", resetsAt))
		require.False(t, inst.ClaudeRefusedSinceLastPrompt(now, weeklyBanner))
	})

	t.Run("a refusal for a different limit is not this wall's", func(t *testing.T) {
		inst := build(t, claudeLimitRecord(t, stamp(attempt.Add(time.Second)), resetsAt))
		inst.RecordPromptAttempt(PromptDelivered, attempt)
		require.False(t, inst.ClaudeRefusedSinceLastPrompt(now, weeklyBanner),
			"a five-hour refusal cannot make the weekly banner fresh")
	})

	t.Run("a record stamped after now is not yet evidence", func(t *testing.T) {
		inst := build(t, claudeLimitRecordWith(t, stamp(now.Add(time.Minute)), weeklyText, "seven_day", resetsAt))
		inst.RecordPromptAttempt(PromptDelivered, attempt)
		require.False(t, inst.ClaudeRefusedSinceLastPrompt(now, weeklyBanner))
	})
}
