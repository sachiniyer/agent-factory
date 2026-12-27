package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/handoff"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// #8890: what the claude transcript checks answer for an old limit message
// that sits above a later submitted prompt and its finished turn. The pane
// anchor is the one the detector gives that screen (the banner is the first
// match, so its prefix is everything above it and the count is one).
const historyBannerPrefix = "❯ fix the flaky test\n● Running the suite.\n  ⎿  "

// The same account, resumed after the wall's reset in a runtime af did not
// record the wall in (a daemon restart, a relaunch): the transcript shows the
// refusal expired and a turn served after it, but nothing reads that as
// "history", so the residue verdict cannot help and the pane's time-only
// reset, rolled forward to the next 9:40am, is what the row would park on.
func TestClaudeHistorySameAccountTranscriptAnswers(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second) // the residue verdict reads the real clock
	refusedAt := now.Add(-6 * time.Hour)
	inst := refusalInstance(t, true, [][]byte{
		claudeLimitRecordWith(t, refusedAt.Format(time.RFC3339), refusalFiveHourText, "five_hour", refusedAt.Add(3*time.Hour).Unix()),
		claudeTurnRecord(t, now.Add(-time.Hour)),
	}, nil)

	wall := inst.ClaudeTranscriptWall(now)
	require.False(t, wall.Confirmed)
	require.Equal(t, "refusal-expired", wall.Reason)
	_, ok := inst.ClaudeActiveLimitReset(now, claudeFiveHourBanner)
	require.False(t, ok, "the transcript supplies no reset, so the pane's rolled-forward one stands")
	residue, _ := inst.LimitSightingIsResidue(now, historyBannerPrefix, 1, refusalFiveHourEvidence, claudeFiveHourBanner, time.Time{}, false)
	require.False(t, residue, "no recorded wall: the old message is not residue, so today the row parks")

	// Control, the part the transcript checks already cover: the same runtime
	// recorded this wall and its resume landed, so the old message is residue.
	inst.SetLimitReachedAtEvidence(refusedAt.Add(3*time.Hour), refusalFiveHourEvidence,
		LimitBanner{Prefix: historyBannerPrefix, Count: 1}, false)
	inst.ClearLimitReachedSent()
	residue, _ = inst.LimitSightingIsResidue(now, historyBannerPrefix, 1, refusalFiveHourEvidence, claudeFiveHourBanner, time.Time{}, false)
	require.True(t, residue, "the row's own recorded, spent wall is residue")
}

// After an account change: the conversation is carried to account "b" and
// resumed there, the old account's message is redrawn above the handoff
// prompt and its finished turn. The carried refusal sits below the carry
// watermark, so the transcript (correctly) proves nothing against "b" — and
// nothing in it makes the message history either. The wall af recorded is
// account "a"'s, so the residue verdict does not apply to it: today the row
// parks on "b", and the observation is written against "b".
func TestClaudeHistoryAccountChangeTranscriptAnswers(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second) // the residue verdict reads the real clock
	refusedAt := now.Add(-6 * time.Hour)
	inst, workDir := claudeLimitInstance(t, "a")
	inst.Tabs = []*Tab{{Name: agentTabName, Kind: TabKindAgent,
		Conversation: AgentConversationData{Agent: "claude", ID: refusalOwnConvID}}}
	afHome := testguard.CanonicalTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", afHome)
	t.Setenv("HOME", t.TempDir())

	// Account "a" hit the wall; af recorded it, and the handoff cleared it.
	inst.SetLimitReachedAtEvidence(refusedAt.Add(3*time.Hour), refusalFiveHourEvidence,
		LimitBanner{Prefix: historyBannerPrefix, Count: 1}, false)
	inst.ClearLimitReachedSent()

	// The conversation now lives in "b"'s home: the carried prefix holds
	// "a"'s refusal, and "b" served the handoff turn after it.
	inst.Account = "b"
	configDir := filepath.Join(afHome, "accounts", "claude", "b")
	require.NoError(t, os.MkdirAll(configDir, 0o700))
	path := writeClaudeTranscript(t, configDir, workDir, refusalOwnConvID,
		claudeLimitRecordWith(t, refusedAt.Format(time.RFC3339), refusalFiveHourText, "five_hour", refusedAt.Add(3*time.Hour).Unix()))
	info, err := os.Stat(path)
	require.NoError(t, err)
	store := handoff.NewStore(filepath.Join(afHome, "instances", handoff.StateFileName))
	require.NoError(t, store.RecordCarriedPrefix(path, info.Size()))
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.Write(append(claudeTurnRecord(t, now.Add(-time.Minute)), '\n'))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	wall := inst.ClaudeTranscriptWall(now)
	require.False(t, wall.Confirmed, "account a's refusal never confirms a wall on b")
	require.Equal(t, "no-refusal", wall.Reason)
	_, ok := inst.ClaudeActiveLimitReset(now, claudeFiveHourBanner)
	require.False(t, ok)
	residue, _ := inst.LimitSightingIsResidue(now, historyBannerPrefix, 1, refusalFiveHourEvidence, claudeFiveHourBanner, time.Time{}, false)
	require.False(t, residue, "the recorded wall is a's: today the old message parks the row on b")
}

const (
	refusalFiveHourText     = "You've hit your 5-hour limit · resets 9:40am (America/Los_Angeles)"
	refusalFiveHourEvidence = "resets 9:40am (America/Los_Angeles)"
)
