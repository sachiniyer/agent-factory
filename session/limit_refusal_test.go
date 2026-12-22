package session

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	refusalOwnConvID     = "28e1b947-ba23-4588-988b-3c688b6f241c"
	refusalSiblingConvID = "11111111-2222-3333-4444-555555555555"
	refusalWeeklyText    = "You've hit your weekly limit · resets Dec 16, 5am (America/Los_Angeles)"
	refusalWeeklyBanner  = "You've hit your weekly limit"
)

// refusalInstance builds a claude row whose transcripts hold own (the
// session's conversation file) and sibling (another session's file in the same
// launch project). bindOwn records the session's conversation id on its Agent
// tab — the attribution ClaudeRefusedSinceLastPrompt requires.
func refusalInstance(t *testing.T, bindOwn bool, own, sibling [][]byte) *Instance {
	t.Helper()
	inst, workDir := claudeLimitInstance(t, "")
	tab := &Tab{Name: agentTabName, Kind: TabKindAgent}
	if bindOwn {
		tab.Conversation = AgentConversationData{Agent: "claude", ID: refusalOwnConvID}
	}
	inst.Tabs = []*Tab{tab}
	home := t.TempDir()
	t.Setenv("HOME", home)
	configDir := claudeLimitConfigDir(t, home, "")
	if own != nil {
		writeClaudeTranscript(t, configDir, workDir, refusalOwnConvID, own...)
	}
	if sibling != nil {
		writeClaudeTranscript(t, configDir, workDir, refusalSiblingConvID, sibling...)
	}
	return inst
}

// TestClaudeRefusedSinceLastPrompt pins #8473's fresh-refusal signal: only a
// refusal in the session's OWN transcript, recorded after the row's latest
// prompt attempt, for the wall the pane shows, and claiming a reset beyond
// the recorded wall's, proves the banner is a new emission.
func TestClaudeRefusedSinceLastPrompt(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	attempt := now.Add(-time.Minute)
	resetsAt := now.Add(20 * time.Hour).Unix()
	stamp := func(at time.Time) string { return at.UTC().Format(time.RFC3339) }
	weekly := func(at time.Time, reset int64) [][]byte {
		return [][]byte{claudeLimitRecordWith(t, stamp(at), refusalWeeklyText, "seven_day", reset)}
	}

	t.Run("a refusal after the delivered prompt is fresh", func(t *testing.T) {
		inst := refusalInstance(t, true, weekly(attempt.Add(time.Second), resetsAt), nil)
		inst.RecordPromptAttempt(PromptDelivered, attempt)
		require.True(t, inst.ClaudeRefusedSinceLastPrompt(now, refusalWeeklyBanner))
	})

	t.Run("a refusal from before the prompt is the old wall's", func(t *testing.T) {
		inst := refusalInstance(t, true, weekly(attempt.Add(-time.Hour), resetsAt), nil)
		inst.RecordPromptAttempt(PromptDelivered, attempt)
		require.False(t, inst.ClaudeRefusedSinceLastPrompt(now, refusalWeeklyBanner),
			"a prompt Claude did not refuse leaves no record after it: the banner may be residue")
	})

	t.Run("no prompt attempt proves nothing", func(t *testing.T) {
		inst := refusalInstance(t, true, weekly(attempt.Add(time.Second), resetsAt), nil)
		require.False(t, inst.ClaudeRefusedSinceLastPrompt(now, refusalWeeklyBanner))
	})

	t.Run("a refusal for a different limit is not this wall's", func(t *testing.T) {
		inst := refusalInstance(t, true, [][]byte{claudeLimitRecord(t, stamp(attempt.Add(time.Second)), resetsAt)}, nil)
		inst.RecordPromptAttempt(PromptDelivered, attempt)
		require.False(t, inst.ClaudeRefusedSinceLastPrompt(now, refusalWeeklyBanner),
			"a five-hour refusal cannot make the weekly banner fresh")
	})

	t.Run("a record stamped after now is not yet evidence", func(t *testing.T) {
		inst := refusalInstance(t, true, weekly(now.Add(time.Minute), resetsAt), nil)
		inst.RecordPromptAttempt(PromptDelivered, attempt)
		require.False(t, inst.ClaudeRefusedSinceLastPrompt(now, refusalWeeklyBanner))
	})

	// #8473 review, finding 2: a sibling session in the same repo writes its
	// refusals into the same launch project. Only the session's own
	// conversation file can prove its prompt was refused.
	t.Run("a sibling session's refusal never counts", func(t *testing.T) {
		sibling := weekly(attempt.Add(time.Second), resetsAt)
		t.Run("own conversation bound, only the sibling refused", func(t *testing.T) {
			inst := refusalInstance(t, true, [][]byte{}, sibling)
			inst.RecordPromptAttempt(PromptDelivered, attempt)
			require.False(t, inst.ClaudeRefusedSinceLastPrompt(now, refusalWeeklyBanner))
		})
		t.Run("no conversation captured: nothing is attributable", func(t *testing.T) {
			inst := refusalInstance(t, false, nil, sibling)
			inst.RecordPromptAttempt(PromptDelivered, attempt)
			require.False(t, inst.ClaudeRefusedSinceLastPrompt(now, refusalWeeklyBanner),
				"without the session's own conversation id the override must not apply")
		})
	})

	// #8473 review, finding 1: the refusal that CAUSED the recorded wall can
	// postdate the last prompt. Once that wall's reset passes, its own refusal
	// is not new evidence, and the wall must retire rather than re-park.
	t.Run("the expired wall's own refusal is not fresh", func(t *testing.T) {
		wallReset := now.Add(-3 * time.Minute) // the wall's reset has passed
		inst := refusalInstance(t, true, weekly(attempt.Add(time.Second), wallReset.Unix()), nil)
		inst.RecordPromptAttempt(PromptDelivered, attempt)
		defer freezeInstanceNow(now)()
		inst.SetLimitReachedAtEvidence(wallReset, clockResetEvidence, staleBanner, false)
		require.True(t, inst.LimitReached())

		require.False(t, inst.ClaudeRefusedSinceLastPrompt(now, refusalWeeklyBanner),
			"a refusal claiming a reset that already passed cannot renew the wall")
		residue, fresh := inst.LimitSightingIsResidue(now, staleBanner.Prefix, staleBanner.Count,
			clockResetEvidence, refusalWeeklyBanner, time.Time{}, false)
		require.True(t, residue, "readiness must send past the expired wall")
		require.False(t, fresh)
	})

	t.Run("a refusal no later than the recorded wall's reset does not renew it", func(t *testing.T) {
		wallReset := now.Add(2 * time.Hour)
		inst := refusalInstance(t, true, weekly(attempt.Add(time.Second), wallReset.Unix()), nil)
		inst.RecordPromptAttempt(PromptDelivered, attempt)
		defer freezeInstanceNow(now)()
		inst.SetLimitReachedAtEvidence(wallReset, clockResetEvidence, staleBanner, false)
		require.False(t, inst.ClaudeRefusedSinceLastPrompt(now, refusalWeeklyBanner),
			"the wall's own refusal names the wall's own reset; it is not a later one")
	})
}

// TestParkAccountSwapAtLimitTakesAFreshRefusalsReset is #8518's Codex finding
// on the swap consumers of a readiness error (#8473): an incoming replacement
// parked on a wall whose reset has passed, re-sighting the identical banner
// that a NEW refusal printed, must take that refusal's reset — not borrow the
// spent claim as the parked re-read of its own banner, which would retry the
// swap against a deadline that has already passed.
func TestParkAccountSwapAtLimitTakesAFreshRefusalsReset(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	spent := now.Add(-10 * time.Minute)
	fresh := now.Add(5 * time.Hour)
	defer freezeInstanceNow(now)()

	t.Run("the fresh refusal's reset stands", func(t *testing.T) {
		inst := automaticAccountSwapLimitInstance("personal")
		require.NoError(t, inst.ParkAutomaticAccountSwapAtLimit(spent, clockResetEvidence, staleBanner, false))
		renewed := staleBanner
		renewed.FreshRefusal = true
		require.NoError(t, inst.ParkAutomaticAccountSwapAtLimit(fresh, clockResetEvidence, renewed, false))
		requireParkedReset(t, inst, fresh)
		require.False(t, inst.LimitWallPromptSent(), "a fresh refusal carries no send tombstone")
		require.False(t, inst.LimitBannerAnchor().FreshRefusal,
			"the flag belongs to the sighting, never the stored wall")
	})

	t.Run("without the flag the same sighting is the parked re-read", func(t *testing.T) {
		inst := automaticAccountSwapLimitInstance("personal")
		require.NoError(t, inst.ParkAutomaticAccountSwapAtLimit(spent, clockResetEvidence, staleBanner, false))
		require.NoError(t, inst.ParkAutomaticAccountSwapAtLimit(fresh, clockResetEvidence, staleBanner, false))
		requireParkedReset(t, inst, spent)
	})
}
