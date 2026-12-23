package session

import "testing"

// TestClaudeLimitKindOfBannerLeads pins the kinds the pane banner leads name.
// "session limit" is Claude Code's wording for the short window (2.1.356), so
// it is the 5-hour kind: task keys a time-only reset's stale window on this
// answer, and a short wall read as long would idle a session for a day (#8634).
func TestClaudeLimitKindOfBannerLeads(t *testing.T) {
	for lead, want := range map[string]string{
		"You've hit your 5-hour limit":       "five_hour",
		"You've hit your session limit":      "five_hour",
		"You've hit your weekly limit":       "seven_day",
		"You've hit your Opus limit":         "opus",
		"You've hit your Sonnet limit":       "sonnet",
		"You've hit your hourly-burst limit": "",
		"":                                   "",
	} {
		if got := ClaudeLimitKindOf(lead); got != want {
			t.Errorf("ClaudeLimitKindOf(%q) = %q, want %q", lead, got, want)
		}
	}
}
