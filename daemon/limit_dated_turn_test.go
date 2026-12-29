package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
)

// #8634 review, item 1, at the daemon poll: a dated weekly banner can stay on
// the visible pane after its wall really ended — an in-pane /login to another
// account, a plan upgrade, an early provider reset — while the agent works
// below it at the banner's recorded anchor. A turn the session's own
// transcript records after the banner's refusal beats the banner's date; the
// row settles Ready. The control is the same pane and transcript without that
// turn: the date stands and the row parks.

// datedWeeklyWorkedPane is datedWeeklyPane after the wall ended: the banner is
// still on screen, an in-pane /login and a successful turn printed below it.
const datedWeeklyWorkedPane = "> nightly release check\n" +
	"  ⎿  You've hit your weekly limit · resets Dec 23, 5am (America/Los_Angeles)\n" +
	"     /usage-credits to finish what you're working on.\n\n" +
	"> /login\n  ⎿  Login successful\n\n" +
	"> nightly release check\n⏺ Done — the release check passed.\n\n> "

func writeTranscriptLines(t *testing.T, path string, recs ...map[string]any) {
	t.Helper()
	var out []byte
	for _, rec := range recs {
		line, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		out = append(append(out, line...), '\n')
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
}

func datedWeeklyRefusalRecord(at, resetsAt time.Time) map[string]any {
	return map[string]any{
		"type": "assistant", "timestamp": at.UTC().Format(time.RFC3339),
		"message": map[string]any{"model": "<synthetic>", "role": "assistant",
			"content": []any{map[string]any{"type": "text",
				"text": "You've hit your weekly limit · resets Dec 23, 5am (America/Los_Angeles)"}}},
		"apiError": "usage_limit_reached",
		"apiErrorParams": map[string]any{"rate_limit_info": map[string]any{
			"status": "rejected", "rateLimitType": "seven_day", "resetsAt": resetsAt.Unix()}},
		"isApiErrorMessage": true,
		"session_id":        replayOwnConvID,
	}
}

func servedTurnRecord(at time.Time) map[string]any {
	return map[string]any{
		"type": "assistant", "timestamp": at.UTC().Format(time.RFC3339),
		"message": map[string]any{"model": "claude-opus-5-5", "role": "assistant",
			"content": []any{map[string]any{"type": "text", "text": "Done — the release check passed."}}},
		"session_id": replayOwnConvID,
	}
}

func loginRecords(at time.Time) []map[string]any {
	return []map[string]any{
		{"type": "user", "timestamp": at.UTC().Format(time.RFC3339),
			"message": map[string]any{"role": "user", "content": "<command-name>/login</command-name>"}},
		{"type": "system", "timestamp": at.Add(time.Minute).UTC().Format(time.RFC3339),
			"content": "Login successful"},
	}
}

func TestPollDoesNotParkADatedBannerAfterATurnWasServed(t *testing.T) {
	pollAt := time.Date(2026, 12, 20, 10, 7, 0, 0, time.UTC)
	bannerReset := time.Date(2026, 12, 23, 13, 0, 0, 0, time.UTC)
	spentReset := time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)
	refusedAt := pollAt.Add(-2 * time.Hour)

	for _, tc := range []struct {
		name     string
		pane     string
		records  []map[string]any
		wantPark bool
	}{
		{
			name:    "a turn served after the banner's refusal",
			pane:    datedWeeklyWorkedPane,
			records: []map[string]any{datedWeeklyRefusalRecord(refusedAt, bannerReset), servedTurnRecord(refusedAt.Add(30 * time.Minute))},
		},
		{
			name: "an in-pane /login, then a served turn",
			pane: datedWeeklyWorkedPane,
			records: append(append([]map[string]any{datedWeeklyRefusalRecord(refusedAt, bannerReset)},
				loginRecords(refusedAt.Add(time.Minute))...), servedTurnRecord(refusedAt.Add(5*time.Minute))),
		},
		{
			name:     "control: no turn after the refusal, the date stands",
			pane:     datedWeeklyPane,
			records:  []map[string]any{datedWeeklyRefusalRecord(refusedAt, bannerReset)},
			wantPark: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := nowFunc
			nowFunc = func() time.Time { return pollAt }
			t.Cleanup(func() { nowFunc = prev })

			manager, _, inst, _ := newAutoResumeManager(t, "", true, "nightly release check", spentReset)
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
			writeTranscriptLines(t, filepath.Join(dirs[0], replayOwnConvID+".jsonl"), tc.records...)
			if !inst.SetAgentConversation(session.AgentConversationData{Agent: "claude", ID: replayOwnConvID}) {
				t.Fatal("the fixture must bind the session's own conversation id")
			}

			// The recorded wall: the banner's phrase at a spent instant,
			// sighted on the pane before any work printed below it, then
			// cleared by a landed resume send.
			first := manager.limitDetector.Load().Sight(datedWeeklyPane, inst.ResolvedAgent(), nowFunc())
			if !first.Hit || !first.ResetDated {
				t.Fatalf("the fixture pane must hit a dated weekly banner, got %+v", first)
			}
			inst.SetLimitReachedAtEvidence(spentReset, first.Evidence,
				session.LimitBanner{Prefix: first.BannerPrefix, Count: first.BannerCount}, false)
			inst.ClearLimitReachedSent()

			// The worked pane keeps the banner at the recorded anchor. Its
			// later prompt and turn make the banner history on screen too
			// (#8890); Standing is the banner's own sighting.
			s := manager.limitDetector.Load().Sight(tc.pane, inst.ResolvedAgent(), nowFunc())
			if standing, ok := s.Standing(); ok {
				s = standing
			}
			if s.BannerPrefix != first.BannerPrefix || s.BannerCount != first.BannerCount {
				t.Fatalf("the banner must still sit at the recorded anchor, got %+v", s)
			}

			_, epoch := inst.InFlightOpAndEpoch()
			manager.resolveIdleLiveness(inst, tc.pane, epoch)
			if got := inst.LimitReached(); got != tc.wantPark {
				t.Fatalf("LimitReached = %v, want %v (liveness %v)", got, tc.wantPark, inst.GetLiveness())
			}
			if tc.wantPark {
				if got, ok := inst.LimitResetAt(); !ok || !got.Equal(bannerReset) {
					t.Fatalf("the row must park on the banner's reset %v, got %v (ok=%v)", bannerReset, got, ok)
				}
				return
			}
			if got := inst.GetLiveness(); got != session.LiveReady {
				t.Fatalf("a session that worked after the banner must settle Ready, got %v", got)
			}
		})
	}
}
