package session

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// #8634 review, item 1: a dated banner can stay on the visible pane after
// the wall really ended before its date — an in-pane /login to another
// account, a plan upgrade, an early provider reset. The agent then works
// BELOW the banner, so the banner keeps the recorded anchor, and the dated
// override alone would park a working session until the date. A turn the
// session's own transcript records after the banner's refusal must beat the
// date; when that cannot be shown, parking is the default.
//
// Every clock is fixed (#8556).

const datedWeeklyText = "You've hit your weekly limit · resets Dec 23, 5am (America/Los_Angeles)"

// claudeTurnRecord is a successful assistant turn, the real shape Claude
// writes (fabricated content).
func claudeTurnRecord(t *testing.T, at time.Time) []byte {
	t.Helper()
	line, err := json.Marshal(map[string]any{
		"type":      "assistant",
		"timestamp": at.UTC().Format(time.RFC3339),
		"message": map[string]any{
			"model": "claude-opus-5-5", "role": "assistant",
			"content": []any{map[string]any{"type": "text", "text": "Done — the release check passed."}},
		},
		"session_id": refusalOwnConvID,
	})
	require.NoError(t, err)
	return line
}

// transcriptRecord is any other record line, for the /login exchange.
func transcriptRecord(t *testing.T, rec map[string]any) []byte {
	t.Helper()
	line, err := json.Marshal(rec)
	require.NoError(t, err)
	return line
}

// turnEvidenceInstance is a claude row with the given own-conversation
// transcript and an expired, retired recorded wall at datedBanner's anchor —
// the state #8634's rows were in.
func turnEvidenceInstance(t *testing.T, bindOwn bool, own [][]byte) *Instance {
	t.Helper()
	inst := refusalInstance(t, bindOwn, own, nil)
	restore := freezeInstanceNow(datedSpentReset.Add(-2 * time.Hour))
	inst.SetLimitReachedAtEvidence(datedSpentReset, datedWeeklyEvidence, datedBanner, false)
	restore()
	restore = freezeInstanceNow(datedSpentReset.Add(limitTestGrace))
	inst.ClearLimitReachedSent()
	restore()
	require.False(t, inst.LimitReached())
	return inst
}

func TestDatedBannerYieldsToATurnServedAfterIt(t *testing.T) {
	refusedAt := datedPollAt.Add(-2 * time.Hour)
	refusal := func(at time.Time, text string) []byte {
		return claudeLimitRecordWith(t, at.UTC().Format(time.RFC3339), text, "seven_day", datedWeeklyReset.Unix())
	}
	stamp := func(at time.Time) string { return at.UTC().Format(time.RFC3339) }

	for _, tc := range []struct {
		name     string
		bindOwn  bool
		own      [][]byte
		wantPark bool
		why      string
	}{
		{
			name:    "a turn served after the banner's refusal: the wall ended early",
			bindOwn: true,
			own:     [][]byte{refusal(refusedAt, datedWeeklyText), claudeTurnRecord(t, refusedAt.Add(30*time.Minute))},
			why:     "a session that worked after the banner must not be parked on its date",
		},
		{
			name:    "an in-pane /login to another account, then a served turn",
			bindOwn: true,
			own: [][]byte{
				refusal(refusedAt, datedWeeklyText),
				transcriptRecord(t, map[string]any{"type": "user", "timestamp": stamp(refusedAt.Add(time.Minute)),
					"message": map[string]any{"role": "user", "content": "<command-name>/login</command-name>"}}),
				transcriptRecord(t, map[string]any{"type": "system", "timestamp": stamp(refusedAt.Add(2 * time.Minute)),
					"content": "Login successful"}),
				claudeTurnRecord(t, refusedAt.Add(5*time.Minute)),
			},
			why: "the new account served a turn after the banner; its wall is not this session's",
		},
		{
			name:     "the only turn predates the banner's refusal",
			bindOwn:  true,
			own:      [][]byte{claudeTurnRecord(t, refusedAt.Add(-time.Hour)), refusal(refusedAt, datedWeeklyText)},
			wantPark: true,
			why:      "work before the refusal says nothing about the wall after it",
		},
		{
			name:    "a turn after an EARLIER wall's refusal does not clear the banner's",
			bindOwn: true,
			own: [][]byte{
				refusal(refusedAt.Add(-48*time.Hour), "You've hit your weekly limit · resets Dec 16, 5am (America/Los_Angeles)"),
				claudeTurnRecord(t, refusedAt.Add(-24*time.Hour)),
				refusal(refusedAt, datedWeeklyText),
			},
			wantPark: true,
			why:      "the turn is ordered against the refusal that printed THIS banner",
		},
		{
			name:    "an error Claude wrote itself is not a served turn",
			bindOwn: true,
			own: [][]byte{
				refusal(refusedAt, datedWeeklyText),
				transcriptRecord(t, map[string]any{"type": "assistant", "timestamp": stamp(refusedAt.Add(time.Minute)),
					"isApiErrorMessage": true, "apiError": "overloaded",
					"message": map[string]any{"model": "<synthetic>", "role": "assistant", "content": []any{}}}),
			},
			wantPark: true,
			why:      "a synthetic error record proves no quota",
		},
		{
			name:     "a turn stamped after now is not yet evidence",
			bindOwn:  true,
			own:      [][]byte{refusal(refusedAt, datedWeeklyText), claudeTurnRecord(t, datedPollAt.Add(time.Minute))},
			wantPark: true,
			why:      "clock skew must not clear a wall",
		},
		{
			name:     "no refusal record for the banner: undetermined",
			bindOwn:  true,
			own:      [][]byte{claudeTurnRecord(t, refusedAt)},
			wantPark: true,
			why:      "without the banner's refusal a turn cannot be ordered against it",
		},
		{
			name:     "no conversation id: undetermined",
			bindOwn:  false,
			own:      [][]byte{refusal(refusedAt, datedWeeklyText), claudeTurnRecord(t, refusedAt.Add(time.Hour))},
			wantPark: true,
			why:      "an unattributable transcript proves nothing about this session",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := turnEvidenceInstance(t, tc.bindOwn, tc.own)
			defer freezeInstanceNow(datedPollAt)()
			residue, parked := pollSighting(inst, datedPollAt, datedWeeklyReset, datedWeeklyEvidence, datedWeeklyReset)
			require.Equal(t, tc.wantPark, parked, tc.why)
			require.Equal(t, !tc.wantPark, residue, tc.why)
			require.Equal(t, tc.wantPark, inst.LimitReached(), tc.why)
		})
	}
}
