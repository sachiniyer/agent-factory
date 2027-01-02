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

// The screens 14 sandbox sessions parked on in #8880, as captured (session
// text replaced by X). Claude Code draws its result gutter as "⎿" and a
// NO-BREAK space before the banner; the row anchor took that for text, so the
// zoned banners were never matched and only the zoneless "⚠" footer counted.
var (
	zoneNBSPAgain  = "\x1b[38;5;248m\x1b[49m∷ \x1b[3mUsage limit reached again · set to continue automatically at 3pm\x1b[0m"
	zoneNBSPBanner = "  \x1b[38;5;248m⎿  \x1b[38;5;211mYou've hit your weekly limit · resets 3pm (UTC)"
	zoneNBSPTail   = []string{
		" \x1b[39m      \x1b[38;5;114m✔ Update installed · Restart to update\x1b[39m",
		"\x1b[38;5;244m" + strings.Repeat("─", 20),
		"\x1b[39m❯",
		"\x1b[38;5;244m" + strings.Repeat("─", 20),
		"\x1b[39m  \x1b[38;5;231m⚠ Usage limit reached · limit resets 3pm",
	}
)

func zoneNBSPScreen(middle ...string) string {
	rows := append([]string{zoneNBSPAgain, zoneNBSPBanner, "", "❯ X", "X", "", zoneNBSPAgain, zoneNBSPBanner}, middle...)
	return strings.Join(append(rows, zoneNBSPTail...), "\n") + "\n"
}

func TestLimitResetNoBreakSpaceGutterIsABanner(t *testing.T) {
	narrow := strings.Join([]string{
		"\x1b[38;5;248m\x1b[49m∷ \x1b[3mUsage limit reached again · set to continue automatically\x1b[0m",
		"\x1b[38;5;248m\x1b[3mat 3pm\x1b[0m",
		zoneNBSPBanner,
	}, "\n")
	screens := map[string]string{
		"most rows":               zoneNBSPScreen(),
		"a turn cell in between":  zoneNBSPScreen("", "● X", ""),
		"the footer wraps at 3pm": narrow + "\n" + strings.Join(zoneNBSPTail, "\n") + "\n",
	}
	now := time.Date(2026, 12, 31, 12, 14, 0, 0, time.UTC).In(zoneAt(t, "America/Los_Angeles"))
	want := time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC)
	d := NewLimitDetector(nil)
	for name, screen := range screens {
		s := d.SightZoneUnknown(screen, tmux.ProgramClaude, now)
		require.True(t, s.Hit, name)
		require.Greater(t, s.BannerCount, 1, "%s: the ⎿  banners count", name)
		require.True(t, s.HasResetTime, "%s: the zone was on screen", name)
		require.Equal(t, want, s.ResetAt, name)
		require.Equal(t, "resets 3pm (UTC)", s.Evidence, name)
		require.Equal(t, "You've hit your weekly limit", s.BannerText, name)
	}
}

// zoneNBSPContinued is the #8880 screen after the reset passed: Claude went on
// by itself — no new prompt row — served a turn, and sits idle at the composer
// with the old message still on screen and the "⚠" footer gone.
func zoneNBSPContinued() string {
	rows := []string{zoneNBSPAgain, zoneNBSPBanner, "", "❯ X", "X", "", zoneNBSPAgain, zoneNBSPBanner, "",
		"\x1b[38;5;231m●\x1b[39m Picking up where I left off.", "  ⎿  Read 3 files", "",
		"\x1b[38;5;231m●\x1b[39m Done. X", ""}
	return strings.Join(append(rows, zoneNBSPTail[:4]...), "\n") + "\n"
}

// A message Claude went on past by itself is history, local or off-box.
func TestLimitContinuedByItselfIsHistory(t *testing.T) {
	now := time.Date(2026, 12, 31, 15, 5, 0, 0, time.UTC)
	d := NewLimitDetector(nil)
	for name, s := range map[string]LimitSighting{
		"local":   d.Sight(zoneNBSPContinued(), tmux.ProgramClaude, now),
		"off-box": d.SightZoneUnknown(zoneNBSPContinued(), tmux.ProgramClaude, now),
	} {
		require.False(t, s.Hit, "%s: a served turn below the message and no wait footer: %+v", name, s)
		require.True(t, s.Superseded, name)
	}

	// While the "⚠" footer is on screen Claude is still waiting: the wall
	// stands, whatever turn cell is drawn above it.
	waiting := strings.Replace(zoneNBSPContinued(), "\x1b[39m❯\n\x1b[38;5;244m"+strings.Repeat("─", 20)+"\n",
		"\x1b[39m❯\n\x1b[38;5;244m"+strings.Repeat("─", 20)+"\n"+zoneNBSPTail[4]+"\n", 1)
	require.Contains(t, waiting, "⚠")
	s := d.SightZoneUnknown(waiting, tmux.ProgramClaude, time.Date(2026, 12, 31, 12, 14, 0, 0, time.UTC))
	require.True(t, s.Hit)
	require.Equal(t, time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC), s.ResetAt)
}

// A sub-agent's refusal inside a turn that goes on: if the main turn is served
// afterwards the account is serving, and the message is history; if the main
// turn is refused too, its own message is the wall.
func TestLimitSubAgentRefusalInsideATurn(t *testing.T) {
	head := "❯ fix it\n● Task(explore)\n  ⎿  You've hit your weekly limit · resets 3pm (UTC)\n"
	composer := strings.Join(zoneNBSPTail[1:4], "\n") + "\n"
	now := time.Date(2026, 12, 31, 12, 14, 0, 0, time.UTC)
	d := NewLimitDetector(nil)
	served := d.Sight(head+"● I'll do it myself. Done.\n"+composer, tmux.ProgramClaude, now)
	require.False(t, served.Hit, "%+v", served)
	refused := d.Sight(head+"● Continuing.\n  ⎿  You've hit your weekly limit · resets 3pm (UTC)\n"+composer, tmux.ProgramClaude, now)
	require.True(t, refused.Hit)
	require.Equal(t, 2, refused.BannerCount)
}

// Review of #8998: the shapes the wider anchor admits, decided.
func TestLimitNoBreakSpaceGutterReviewShapes(t *testing.T) {
	notice := func(name string) string {
		return "  \x1b[38;5;248m⎿  \x1b[38;5;211mYou've hit your " + name + " limit · resets 3pm (UTC)\x1b[39m\n"
	}
	composer := strings.Join(zoneNBSPTail[1:4], "\n") + "\n"
	after := time.Date(2026, 12, 31, 15, 5, 0, 0, time.UTC)
	d := NewLimitDetector(nil)
	sights := func(screen string, now time.Time) map[string]LimitSighting {
		return map[string]LimitSighting{
			"local":   d.Sight(screen, tmux.ProgramClaude, now),
			"off-box": d.SightZoneUnknown(screen, tmux.ProgramClaude, now),
		}
	}

	// History: a turn cell follows the message, and no "⚠" footer is shown.
	for name, screen := range map[string]string{
		"auto-continue after the reset (the reviewer's screen)": "❯ do the thing\n● Working on it.\n" + notice("weekly") +
			"● Continuing where I left off.\n● Done: all tests pass.\n" + composer,
		"a tool result whose first line is the phrase": "❯ show me the fixture\n● Bash(cat testdata/limit.txt)\n" + notice("weekly") +
			"● That file holds the banner.\n" + composer,
		"a sub-agent refused on one model while the turn goes on": "❯ review it\n● Task(review)\n" + notice("Opus") +
			"● I reviewed it myself instead.\n" + composer,
	} {
		for where, s := range sights(screen, after) {
			require.False(t, s.Hit, "%s, %s: %+v", name, where, s)
			require.True(t, s.Superseded, "%s, %s", name, where)
		}
	}

	// Known residual, decided: a tool result printing the phrase as its first
	// line, with the turn ending right there, is indistinguishable from the
	// provider's own refusal by position — and a missed wall is the costlier
	// error. It reads as a limit.
	for where, s := range sights("❯ show me the fixture\n● Bash(cat testdata/limit.txt)\n"+notice("weekly")+composer, after) {
		require.True(t, s.Hit, "known residual, %s", where)
	}

	// A wrapped notice rejoins whether the continuation indent is plain spaces
	// or carries the gutter's no-break space.
	before := time.Date(2026, 12, 31, 12, 14, 0, 0, time.UTC)
	for name, indent := range map[string]string{"plain spaces": "     ", "a no-break space": "     "} {
		screen := "❯ do the thing\n  \x1b[38;5;248m⎿  \x1b[38;5;211mYou've hit your weekly limit · resets\n" +
			indent + "3pm (UTC)\x1b[39m\n" + composer
		for where, s := range sights(screen, before) {
			require.True(t, s.Hit, "%s, %s", name, where)
			require.Equal(t, time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC), s.ResetAt, "%s, %s: %+v", name, where, s)
		}
	}
}
