package task

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The screen from #8753, as newer Claude Code shows it: the banner names its
// zone, the two lines below it do not.
const zoneScreen = "" +
	"  ⎿  You've hit your weekly limit · resets 1pm (UTC)\n" +
	"∷ Usage limit reached · set to continue automatically at 1pm\n" +
	"  ⚠ Usage limit reached · limit resets 1pm\n" +
	"    Continuing automatically at 1pm · esc to cancel · /usage-credits to continue now\n"

const zoneFooter = "" +
	"  ⚠ Usage limit reached · limit resets 1pm\n" +
	"    Continuing automatically at 1pm · esc to cancel · /usage-credits to continue now\n"

func zoneAt(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	require.NoError(t, err)
	return loc
}

// #8753: the zoned banner and the zoneless footer state the same clock, so
// they are one wall, read in the banner's zone — wherever the daemon runs, and
// whether or not af knows the agent's zone.
func TestLimitResetZonedBannerBeatsZonelessFooter(t *testing.T) {
	want := time.Date(2026, 12, 23, 13, 0, 0, 0, time.UTC)
	instant := time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)
	d := NewLimitDetector(nil)
	for _, zone := range []string{"America/Los_Angeles", "UTC", "Asia/Kolkata"} {
		now := instant.In(zoneAt(t, zone))
		for name, s := range map[string]LimitSighting{
			"local":  d.Sight(zoneScreen, tmux.ProgramClaude, now),
			"remote": d.SightZoneUnknown(zoneScreen, tmux.ProgramClaude, now),
		} {
			require.True(t, s.Hit, "%s %s", zone, name)
			require.True(t, s.HasResetTime, "%s %s", zone, name)
			require.Equal(t, want, s.ResetAt, "daemon in %s, %s session", zone, name)
			require.Contains(t, s.Evidence, "(UTC)", "the evidence is the zoned clause's")
			require.Contains(t, s.BannerText, "weekly limit", "and so is the anchor")
		}
	}
}

// The footer alone (the banner scrolled away): a local agent shares the
// daemon's zone, so its clock is read there; an off-box agent's zone is
// unknown, so no reset is recorded rather than a guess.
func TestLimitResetFooterAlone(t *testing.T) {
	la := zoneAt(t, "America/Los_Angeles")
	now := time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC).In(la)
	d := NewLimitDetector(nil)

	local := d.Sight(zoneFooter, tmux.ProgramClaude, now)
	require.True(t, local.Hit)
	require.True(t, local.HasResetTime)
	require.Equal(t, time.Date(2026, 12, 23, 13, 0, 0, 0, la).UTC(), local.ResetAt, "read in the zone the agent shares with the daemon")

	remote := d.SightZoneUnknown(zoneFooter, tmux.ProgramClaude, now)
	require.True(t, remote.Hit, "detection never depends on the reset")
	require.False(t, remote.HasResetTime, "no zone, no guess")
	require.Empty(t, remote.Evidence, "an empty claim: a parked row keeps what it recorded")
}

// A zoned banner further up with a DIFFERENT clock is a stale wall: it never
// wins over the newer footer below it.
func TestLimitResetStaleZonedBannerDoesNotWin(t *testing.T) {
	screen := "  ⎿  You've hit your weekly limit · resets 9am (UTC)\n" +
		"  > continue\n" + zoneFooter
	la := zoneAt(t, "America/Los_Angeles")
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC).In(la)
	d := NewLimitDetector(nil)

	local := d.Sight(screen, tmux.ProgramClaude, now)
	require.True(t, local.HasResetTime)
	require.Equal(t, time.Date(2026, 12, 23, 13, 0, 0, 0, la).UTC(), local.ResetAt, "the footer's own clock, not the stale 9am")
	require.NotContains(t, local.Evidence, "UTC")

	remote := d.SightZoneUnknown(screen, tmux.ProgramClaude, now)
	require.True(t, remote.Hit)
	require.False(t, remote.HasResetTime, "the stale zoned banner does not lend its zone")
}

// The off-box rule is the agent's machine's zone, for any agent: a Codex clock
// with no zone is dropped off-box, while a countdown — the same instant in
// every zone — is kept.
func TestLimitResetZoneUnknownCodex(t *testing.T) {
	now := time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC).In(zoneAt(t, "America/Los_Angeles"))
	d := NewLimitDetector(nil)
	clock := "■ You've hit your usage limit. Upgrade to Pro, or try again at 6:34 AM.\n"
	require.False(t, d.SightZoneUnknown(clock, tmux.ProgramCodex, now).HasResetTime)
	require.True(t, d.Sight(clock, tmux.ProgramCodex, now).HasResetTime)

	countdown := "■ You've hit your usage limit. Upgrade to Pro, or try again in 2 hours 5 minutes.\n"
	s := d.SightZoneUnknown(countdown, tmux.ProgramCodex, now)
	require.True(t, s.HasResetTime)
	require.Equal(t, now.Add(2*time.Hour+5*time.Minute).UTC(), s.ResetAt)
}

// zoneTarget is a ReadinessTarget that says whether its agent shares the
// daemon's zone.
type zoneTarget struct{ known bool }

func (zoneTarget) ResolvedAgent() string                          { return tmux.ProgramClaude }
func (zoneTarget) PreviewContent(context.Context) (string, error) { return "", nil }
func (zoneTarget) HooksDone() <-chan struct{}                     { return nil }
func (z zoneTarget) AgentZoneKnown() bool                         { return z.known }

// The send-path park reads an off-box agent's footer with the zone unknown.
func TestLimitParkErrorZoneUnknown(t *testing.T) {
	d := NewLimitDetector(nil)
	var park *LimitReachedError
	require.ErrorAs(t, limitParkError(d, zoneFooter, tmux.ProgramClaude, zoneTarget{known: false}), &park)
	require.True(t, park.ResetAt.IsZero(), "no zone, no guess")
	require.Empty(t, park.Evidence)

	require.ErrorAs(t, limitParkError(d, zoneFooter, tmux.ProgramClaude, zoneTarget{known: true}), &park)
	require.False(t, park.ResetAt.IsZero(), "a local agent's clock is read in the shared zone")

	require.ErrorAs(t, limitParkError(d, zoneScreen, tmux.ProgramClaude, zoneTarget{known: false}), &park)
	require.Contains(t, park.Evidence, "(UTC)", "the zoned banner is read even off-box")
}

// #8880: the screen 14 sandbox sessions parked on. Claude retried after the
// wall, so the zoned banner sits above the newest submitted prompt and only a
// zoneless footer is current. The zone is still the sandbox's: the footer's
// clock is read in it, while the anchor, text and evidence stay the footer's.
func TestLimitResetZonedBannerAbovePromptLendsItsZone(t *testing.T) {
	pair := "∷ Usage limit reached again · set to continue automatically at 3pm\n" +
		"  ⎿  You've hit your weekly limit · resets 3pm (UTC)\n"
	footer := "  ⚠ Usage limit reached · limit resets 3pm\n" +
		"    Continuing automatically at 3pm · esc to cancel\n"
	screen := pair + pair + "❯ continue\n⏺ Picking up where I left off.\n" + footer + "\n❯ \n"
	now := time.Date(2026, 12, 31, 12, 14, 0, 0, time.UTC).In(zoneAt(t, "America/Los_Angeles"))
	s := NewLimitDetector(nil).SightZoneUnknown(screen, tmux.ProgramClaude, now)
	require.True(t, s.Hit)
	require.True(t, s.HasResetTime, "the zone was on screen")
	require.Equal(t, time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC), s.ResetAt)
	require.Equal(t, "resets 3pm", s.Evidence, "the current banner's own phrase")
	require.Equal(t, "Usage limit reached", s.BannerText, "history never anchors")
	require.Contains(t, s.BannerPrefix, "❯ continue", "the anchor is the footer below the prompt")

	// A zoned clause above the prompt with another clock is a different wall.
	stale := strings.ReplaceAll(pair, "3pm", "9am")
	s = NewLimitDetector(nil).SightZoneUnknown(stale+"❯ continue\n⏺ ok\n"+footer+"\n❯ \n", tmux.ProgramClaude, now)
	require.True(t, s.Hit)
	require.False(t, s.HasResetTime, "no zone for this clock, no guess")
}
