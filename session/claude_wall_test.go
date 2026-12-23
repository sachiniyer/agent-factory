package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/handoff"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/stretchr/testify/require"
)

// TestClaudeTranscriptWall pins the handoff engine's Claude wall evidence
// (#6776 phase 3): a refusal record in the session's own conversation, on the
// account it runs on now, naming a reset still ahead with no turn served after
// it, confirms the wall. Every other transcript state stays unconfirmed and
// says why. Every clock is fixed (#8556).
func TestClaudeTranscriptWall(t *testing.T) {
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	refusedAt := now.Add(-time.Hour)
	weeklyReset := now.Add(4 * 24 * time.Hour)
	refusal := func(at time.Time, kind string, reset any) []byte {
		return claudeLimitRecordWith(t, at.UTC().Format(time.RFC3339), refusalWeeklyText, kind, reset)
	}

	for _, tc := range []struct {
		name       string
		bindOwn    bool
		own        [][]byte
		sibling    [][]byte
		wantReason string
		wantKind   string
	}{
		{
			name:       "a current weekly refusal confirms",
			bindOwn:    true,
			own:        [][]byte{claudeTurnRecord(t, refusedAt.Add(-time.Hour)), refusal(refusedAt, "seven_day", weeklyReset.Unix())},
			wantReason: handoff.TranscriptRefusal, wantKind: "seven_day",
		},
		{
			name:       "a current five-hour refusal confirms",
			bindOwn:    true,
			own:        [][]byte{refusal(refusedAt, "five_hour", now.Add(2*time.Hour).Unix())},
			wantReason: handoff.TranscriptRefusal, wantKind: "five_hour",
		},
		{
			name:       "a turn served after the refusal: the wall ended",
			bindOwn:    true,
			own:        [][]byte{refusal(refusedAt, "seven_day", weeklyReset.Unix()), claudeTurnRecord(t, refusedAt.Add(time.Minute))},
			wantReason: "turn-served", wantKind: "seven_day",
		},
		{
			name:       "the refusal's reset already passed",
			bindOwn:    true,
			own:        [][]byte{refusal(refusedAt, "five_hour", now.Add(-time.Minute).Unix())},
			wantReason: "refusal-expired", wantKind: "five_hour",
		},
		{
			name:       "a refusal with no reset",
			bindOwn:    true,
			own:        [][]byte{refusal(refusedAt, "seven_day", nil)},
			wantReason: "refusal-no-reset",
		},
		{
			name:       "a malformed refusal",
			bindOwn:    true,
			own:        [][]byte{refusal(refusedAt, "seven_day", "soon")},
			wantReason: "refusal-malformed",
		},
		{
			name:       "no refusal in the transcript",
			bindOwn:    true,
			own:        [][]byte{claudeTurnRecord(t, refusedAt)},
			wantReason: "no-refusal",
		},
		{
			name:       "a sibling conversation's refusal is not this session's",
			bindOwn:    true,
			own:        [][]byte{claudeTurnRecord(t, refusedAt.Add(-time.Hour))},
			sibling:    [][]byte{refusal(refusedAt, "seven_day", weeklyReset.Unix())},
			wantReason: "no-refusal",
		},
		{
			name:       "no transcript file for the conversation",
			bindOwn:    true,
			sibling:    [][]byte{claudeTurnRecord(t, refusedAt)},
			wantReason: "no-transcript",
		},
		{
			name:       "no recorded conversation",
			bindOwn:    false,
			own:        [][]byte{refusal(refusedAt, "seven_day", weeklyReset.Unix())},
			wantReason: "no-conversation",
		},
		{
			name:       "a refusal stamped in the future is not yet evidence",
			bindOwn:    true,
			own:        [][]byte{refusal(now.Add(time.Minute), "seven_day", weeklyReset.Unix())},
			wantReason: "no-refusal",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := refusalInstance(t, tc.bindOwn, tc.own, tc.sibling)
			got := inst.ClaudeTranscriptWall(now)
			require.Equal(t, tc.wantReason, got.Reason)
			require.Equal(t, tc.wantReason == handoff.TranscriptRefusal, got.Confirmed)
			require.Equal(t, tc.wantKind, got.Kind)
		})
	}
}

// A transcript carried in from another account holds that account's refusal
// below the carry watermark: it never confirms the current account's wall,
// and an account whose carry quarantine overflowed proves nothing at all.
func TestClaudeTranscriptWallIgnoresCarriedRefusal(t *testing.T) {
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	inst, workDir := claudeLimitInstance(t, "new")
	inst.Tabs = []*Tab{{Name: agentTabName, Kind: TabKindAgent,
		Conversation: AgentConversationData{Agent: "claude", ID: refusalOwnConvID}}}
	afHome := testguard.CanonicalTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", afHome)
	t.Setenv("HOME", t.TempDir())
	configDir := filepath.Join(afHome, "accounts", "claude", "new")
	require.NoError(t, os.MkdirAll(configDir, 0o700))
	path := writeClaudeTranscript(t, configDir, workDir, refusalOwnConvID,
		claudeLimitRecordWith(t, now.Add(-time.Hour).UTC().Format(time.RFC3339), refusalWeeklyText,
			"seven_day", now.Add(72*time.Hour).Unix()))
	require.True(t, inst.ClaudeTranscriptWall(now).Confirmed, "before the carry is recorded the record is this home's")
	info, err := os.Stat(path)
	require.NoError(t, err)
	store := handoff.NewStore(filepath.Join(afHome, "instances", handoff.StateFileName))
	require.NoError(t, store.RecordCarriedPrefix(path, info.Size()))

	got := inst.ClaudeTranscriptWall(now)
	require.False(t, got.Confirmed, "the source account's refusal must not confirm this account's wall")
	require.Equal(t, "no-refusal", got.Reason)
}

func TestClaudeTranscriptWallNotClaude(t *testing.T) {
	inst := &Instance{Program: "codex"}
	require.Equal(t, handoff.TranscriptWall{Reason: "not-claude"},
		inst.ClaudeTranscriptWall(time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)))
}

// A conversation file the scan cannot open is unreadable evidence, never a
// transcript inspected clean (Codex review on #8694).
func TestClaudeTranscriptWallUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a 0o000 file")
	}
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	inst := refusalInstance(t, true, [][]byte{claudeLimitRecordWith(t, now.Add(-time.Hour).UTC().Format(time.RFC3339),
		refusalWeeklyText, "seven_day", now.Add(72*time.Hour).Unix())}, nil)
	_, dirs, err := inst.ClaudeRunTranscriptDirs()
	require.NoError(t, err)
	var path string
	for _, dir := range dirs {
		if candidate := filepath.Join(dir, refusalOwnConvID+".jsonl"); fileExists(candidate) {
			path = candidate
		}
	}
	require.NotEmpty(t, path)
	require.NoError(t, os.Chmod(path, 0o000))
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	got := inst.ClaudeTranscriptWall(now)
	require.False(t, got.Confirmed)
	require.Equal(t, "transcript-unreadable", got.Reason)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
