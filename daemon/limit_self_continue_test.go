package daemon

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// #8880 follow-up: once af counts Claude's "⎿" + no-break-space messages,
// screens it never matched before become sightings. The one that matters:
// Claude reaches its reset and continues BY ITSELF — no new prompt row — so
// the old message stays on screen above the turn it served. A healthy session
// must not park on it, whatever the row remembers, local or off-box.

// offBoxClaudeBackend makes a session read as off-box (StreamsViaAgentServer),
// so its pane is read with the zone unknown.
type offBoxClaudeBackend struct{ *session.FakeBackend }

func (offBoxClaudeBackend) Type() string { return "docker" }

// clockPhrase renders at as Claude prints a reset clock: "3pm".
func clockPhrase(at time.Time) string {
	h, suffix := at.Hour()%12, "am"
	if at.Hour() >= 12 {
		suffix = "pm"
	}
	if h == 0 {
		h = 12
	}
	return fmt.Sprintf("%d%s", h, suffix)
}

// selfContinueScreen is the captured #8880 screen with its reset clock set to
// reset. continued draws the turn Claude served after the reset and drops the
// "⚠" footer; otherwise the footer is still on screen and Claude is waiting.
func selfContinueScreen(reset time.Time, continued bool) string {
	clock := clockPhrase(reset)
	again := "\x1b[38;5;248m\x1b[49m∷ \x1b[3mUsage limit reached again · set to continue automatically at " + clock + "\x1b[0m"
	notice := "  \x1b[38;5;248m⎿  \x1b[38;5;211mYou've hit your weekly limit · resets " + clock + " (UTC)"
	rule := "\x1b[38;5;244m" + strings.Repeat("─", 20)
	rows := []string{again, notice, "", "❯ X", "X", "", again, notice}
	if continued {
		rows = append(rows, "", "\x1b[38;5;231m●\x1b[39m Picking up where I left off.", "  ⎿  Read 3 files", "",
			"\x1b[38;5;231m●\x1b[39m Done. X", "")
	}
	rows = append(rows, " \x1b[39m      \x1b[38;5;114m✔ Update installed · Restart to update\x1b[39m", rule, "\x1b[39m❯", rule)
	if !continued {
		rows = append(rows, "\x1b[39m  \x1b[38;5;231m⚠ Usage limit reached · limit resets "+clock)
	}
	return strings.Join(rows, "\n") + "\n"
}

func selfContinueSession(t *testing.T, offBox bool) (*Manager, *session.Instance) {
	t.Helper()
	m, repoID, repoPath := newStatusTestManager(t)
	inst := registerStartedAgent(t, m, repoID, repoPath, "self-continue", tmux.ProgramClaude)
	if offBox {
		inst.SetBackend(offBoxClaudeBackend{session.NewFakeBackend()})
	}
	if inst.StreamsViaAgentServer() != offBox {
		t.Fatalf("fixture: off-box = %v, want %v", inst.StreamsViaAgentServer(), offBox)
	}
	return m, inst
}

// pollScreen runs the idle poll over screen and fails if it parked the row or
// recorded a limit.
func pollScreen(t *testing.T, m *Manager, inst *session.Instance, screen, msg string) {
	t.Helper()
	before := len(inst.AccountLimitObservations())
	_, epoch := inst.InFlightOpAndEpoch()
	m.resolveIdleLiveness(inst, screen, epoch)
	if inst.LimitReached() {
		reset, _ := inst.LimitResetAt()
		t.Fatalf("%s: a healthy session parked, reset %v", msg, reset)
	}
	if after := inst.AccountLimitObservations(); len(after) != before {
		t.Fatalf("%s: a limit was recorded: %+v", msg, after)
	}
}

// The reset passed within the last hour (at the top of it).
func passedReset() time.Time { return time.Now().UTC().Truncate(time.Hour) }

// Question 1: the row recorded this claim ("resets 3pm (UTC)", reset passed)
// and moved past it. Once Claude has served a turn the message is history; on
// a screen with no turn drawn yet, the residue rule holds.
func TestSelfContinueRecordedClaimDoesNotPark(t *testing.T) {
	for _, offBox := range []bool{false, true} {
		t.Run(fmt.Sprintf("offBox=%v", offBox), func(t *testing.T) {
			m, inst := selfContinueSession(t, offBox)
			reset := passedReset()
			evidence := "resets " + clockPhrase(reset) + " (UTC)"
			waiting := selfContinueScreen(reset, false)
			s := m.limitDetector.Load().SightZoneUnknown(waiting, tmux.ProgramClaude, reset.Add(-time.Hour))
			if !s.Hit || s.Evidence != evidence {
				t.Fatalf("fixture: the waiting screen must read the zoned message, got %+v", s)
			}
			inst.SetLimitReachedAtEvidence(reset, evidence, session.LimitBanner{Prefix: s.BannerPrefix, Count: s.BannerCount}, false)
			inst.ClearLimitReachedSent()

			pollScreen(t, m, inst, selfContinueScreen(reset, true), "a served turn below the message")

			// No turn drawn yet and the footer gone: the same message, still the
			// last thing on screen, is the recorded wall's residue.
			noTurn := strings.Replace(waiting, "\x1b[39m  \x1b[38;5;231m⚠ Usage limit reached · limit resets "+clockPhrase(reset)+"\n", "", 1)
			pollScreen(t, m, inst, noTurn, "the recorded claim's residue")
		})
	}
}

// Question 2: the row has no record of the message, or only the untimed,
// phraseless one the 2026-12-31 rows carry. It must not park until tomorrow.
func TestSelfContinueUnrecordedClaimDoesNotPark(t *testing.T) {
	for _, offBox := range []bool{false, true} {
		for _, untimed := range []bool{false, true} {
			t.Run(fmt.Sprintf("offBox=%v/untimedRecord=%v", offBox, untimed), func(t *testing.T) {
				m, inst := selfContinueSession(t, offBox)
				if untimed {
					inst.SetLimitReachedAtEvidence(time.Time{}, "", session.LimitBanner{Count: 1}, false)
					inst.ClearLimitReachedSent()
				}
				pollScreen(t, m, inst, selfContinueScreen(passedReset(), true), "Claude continued by itself")
			})
		}
	}
}

// Question 3: a row parked before the upgrade, banner_count 1 (only the "⚠"
// footer matched), untimed and phraseless, now reads 2 or 3 banners on the
// same screen. After Claude continued, the row settles; while Claude is still
// waiting, the growth re-parks it on the reset the screen states.
func TestSelfContinueRowParkedBeforeUpgrade(t *testing.T) {
	for _, offBox := range []bool{false, true} {
		t.Run(fmt.Sprintf("offBox=%v", offBox), func(t *testing.T) {
			m, inst := selfContinueSession(t, offBox)
			inst.SetLimitReachedAtEvidence(time.Time{}, "", session.LimitBanner{Count: 1}, false)
			pollScreen(t, m, inst, selfContinueScreen(passedReset(), true), "a pre-upgrade parked row after Claude continued")

			m, inst = selfContinueSession(t, offBox)
			inst.SetLimitReachedAtEvidence(time.Time{}, "", session.LimitBanner{Count: 1}, false)
			reset := passedReset().Add(time.Hour)
			_, epoch := inst.InFlightOpAndEpoch()
			m.resolveIdleLiveness(inst, selfContinueScreen(reset, false), epoch)
			got, ok := inst.LimitResetAt()
			if !inst.LimitReached() || !ok || !got.Equal(reset) {
				t.Fatalf("still waiting: want parked on %v, got parked=%v reset=%v (ok=%v)", reset, inst.LimitReached(), got, ok)
			}
		})
	}
}

// Review of #8998 (the upgrade P2): a row parked before the upgrade re-reads
// its screen after the reset passed, with Claude's "⚠" footer still shown. The
// phrase changes ("" or "resets 3pm" → "resets 3pm (UTC)"), so
// setLimitReachedAtEpoch's parked dedupe falls through to a re-park. The new
// phrase must resolve as of the sighting that parked the row — today's 3pm —
// not roll forward to tomorrow and hold the account for a day.
func TestParkedRowReReadAfterResetKeepsTodaysReset(t *testing.T) {
	for _, tc := range []struct {
		name     string
		offBox   bool
		evidence func(reset time.Time) string
		timed    bool
	}{
		{"off-box row parked untimed on the zoneless footer", true, func(time.Time) string { return "" }, false},
		{"local row parked on the footer's own phrase", false, func(reset time.Time) string { return "resets " + clockPhrase(reset) }, true},
	} {
		for _, account := range []string{"", "work"} {
			t.Run(fmt.Sprintf("%s/account=%q", tc.name, account), func(t *testing.T) {
				m, inst := selfContinueSession(t, tc.offBox)
				// A session with no named account files no account observation:
				// the row's own park instant is what the re-read resolves at.
				inst.Account = account
				// Parked now (the session's own clock stamps the sighting), on a
				// wall that resets at the next top of the hour.
				reset := passedReset().Add(time.Hour)
				parkedReset := time.Time{}
				if tc.timed {
					parkedReset = reset
				}
				inst.SetLimitReachedAtEvidence(parkedReset, tc.evidence(reset), session.LimitBanner{Count: 1}, false)

				// The daemon reads the still-waiting screen five minutes after it.
				prev := nowFunc
				nowFunc = func() time.Time { return reset.Add(5 * time.Minute) }
				t.Cleanup(func() { nowFunc = prev })
				_, epoch := inst.InFlightOpAndEpoch()
				m.resolveIdleLiveness(inst, selfContinueScreen(reset, false), epoch)

				got, ok := inst.LimitResetAt()
				if !inst.LimitReached() || !ok || !got.Equal(reset) {
					t.Fatalf("want parked on today's %v, got parked=%v reset=%v (ok=%v)", reset, inst.LimitReached(), got, ok)
				}
				if ev := inst.LimitResetEvidence(); ev != "resets "+clockPhrase(reset)+" (UTC)" {
					t.Fatalf("evidence = %q, want the zoned phrase", ev)
				}
				for _, observation := range inst.AccountLimitObservations() {
					if observation.ResetAt.After(reset) {
						t.Fatalf("a limit past the real reset was recorded against the account: %+v", observation)
					}
				}
			})
		}
	}
}
