package session

import (
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/stretchr/testify/require"
)

// #8634: a Claude session whose recorded wall's reset has passed, but whose
// pane still shows a live weekly banner naming a future date, was never
// flagged as limited again. The residue verdict judged the sighting only
// against the recorded claim, and a recorded claim can match a banner it did
// not produce — one with no phrase admits any phrase at its position, and one
// with the same phrase can carry a different, spent instant. No new turn
// starts under a quota-dead composer, so no fresh refusal rescues it, and
// every delivery is typed into the limited pane.
//
// Every clock below is fixed (#8556): a dated banner read against the real
// clock flips between "ahead" and "spent" as the calendar moves.

const (
	datedWeeklyEvidence = "resets Dec 23, 5am (America/Los_Angeles)"
	datedWeeklyBanner   = "You've hit your weekly limit"
)

var (
	// datedSpentReset is the recorded wall's reset: it passed before the poll.
	datedSpentReset = time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)
	// datedWeeklyReset is what "resets Dec 23, 5am (America/Los_Angeles)"
	// resolves to — the banner's own reset, still ahead of datedPollAt.
	datedWeeklyReset = time.Date(2026, 12, 23, 13, 0, 0, 0, time.UTC)
	// datedPollAt is the poll that reads the live banner.
	datedPollAt = time.Date(2026, 12, 20, 10, 7, 0, 0, time.UTC)
	// datedBanner is the anchor the poll reads the banner at — the same
	// position the recorded wall was sighted at.
	datedBanner = LimitBanner{Prefix: "> nightly release check\n  ⎿  ", Count: 1}
)

// retiredWallInstance parks a claude row on a wall with the given phrase and
// spent reset, then clears it the way the resume sweep does once its send
// landed — the state the issue's rows were in: ready, recorded wall expired.
func retiredWallInstance(t *testing.T, evidence string) *Instance {
	t.Helper()
	inst := &Instance{Program: tmux.ProgramClaude}
	restore := freezeInstanceNow(datedSpentReset.Add(-2 * time.Hour))
	inst.SetLimitReachedAtEvidence(datedSpentReset, evidence, datedBanner, false)
	restore()
	require.True(t, inst.LimitReached())
	restore = freezeInstanceNow(datedSpentReset.Add(limitTestGrace))
	inst.ClearLimitReachedSent()
	restore()
	require.False(t, inst.LimitReached())
	return inst
}

// limitTestGrace mirrors the daemon's limitResumeGrace: the sweep clears the
// wall a couple of minutes past its reset.
const limitTestGrace = 3 * time.Minute

// pollSighting runs the daemon poll's two session calls for one sighting:
// the residue verdict, then — when it is not residue — the park.
func pollSighting(inst *Instance, now, resetAt time.Time, evidence string, datedReset time.Time) (residue, parked bool) {
	residue, fresh := inst.LimitSightingIsResidue(now, datedBanner.Prefix, datedBanner.Count,
		evidence, datedWeeklyBanner, datedReset, false)
	if residue {
		return true, false
	}
	_, epoch := inst.InFlightOpAndEpoch()
	return false, inst.SetLimitReachedAtEpochSighting(resetAt, evidence, datedBanner, epoch, false, fresh)
}

// TestDatedBannerReflagsAfterExpiredWall is requirement 1: a banner naming an
// explicit future date re-flags the row with that reset, whatever the
// expired recorded wall says, and the park is its own claim — no borrowed
// spent reset, no borrowed send tombstone.
func TestDatedBannerReflagsAfterExpiredWall(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recorded string
	}{
		// The recorded claim carried no phrase (its clause clipped, the
		// native wait status, a reset-less hold): it admits any phrase at
		// its position.
		{"recorded wall carried no phrase", ""},
		// The recorded claim carries the banner's own phrase but a different,
		// spent instant (a transcript correction, a borrowed shadow).
		{"recorded wall carried the same phrase at a spent instant", datedWeeklyEvidence},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := retiredWallInstance(t, tc.recorded)
			defer freezeInstanceNow(datedPollAt)()

			// The pre-fix verdict: residue, so the row settles Ready.
			residue, fresh := inst.LimitSightingIsResidue(datedPollAt, datedBanner.Prefix, datedBanner.Count,
				datedWeeklyEvidence, datedWeeklyBanner, time.Time{}, false)
			require.True(t, residue, "without the banner's dated reset the shape is the expired wall's residue")
			require.False(t, fresh)

			residue, parked := pollSighting(inst, datedPollAt, datedWeeklyReset, datedWeeklyEvidence, datedWeeklyReset)
			require.False(t, residue, "a banner naming a reset still ahead is a live wall, not residue")
			require.True(t, parked)
			requireParkedReset(t, inst, datedWeeklyReset)
			require.Equal(t, datedWeeklyEvidence, inst.LimitResetEvidence())
			require.False(t, inst.LimitWallPromptSent(),
				"the re-flagged wall's resume has not been sent; the expired wall's tombstone must not ride over")
		})
	}
}

// TestDatedBannerReflagRetiresAtItsOwnReset pins the loop #6959 guards
// against: once the re-flagged wall's own reset passes and its resume lands,
// the same banner re-read is residue again — the dated reset does not roll
// forward, so the row is never re-parked on it.
func TestDatedBannerReflagRetiresAtItsOwnReset(t *testing.T) {
	inst := retiredWallInstance(t, "")
	restore := freezeInstanceNow(datedPollAt)
	_, parked := pollSighting(inst, datedPollAt, datedWeeklyReset, datedWeeklyEvidence, datedWeeklyReset)
	restore()
	require.True(t, parked)

	afterReset := datedWeeklyReset.Add(limitTestGrace)
	restore = freezeInstanceNow(afterReset)
	defer restore()
	inst.ClearLimitReachedSent()
	// The poll re-parses the unchanged banner: the yearless date that just
	// passed resolves to this year's, the spent instant.
	residue, parked := pollSighting(inst, afterReset.Add(time.Minute), datedWeeklyReset, datedWeeklyEvidence, datedWeeklyReset)
	require.True(t, residue, "the banner whose own dated reset passed is the stale wall it always was")
	require.False(t, parked)
	require.False(t, inst.LimitReached())
}

// TestStaleDatedBannerDoesNotRepark is requirement 2: a banner whose own
// dated reset has passed does not re-park the row, and a yearless date long
// past — which resolves to next year — does not park it for a year either.
func TestStaleDatedBannerDoesNotRepark(t *testing.T) {
	t.Run("the banner's own reset passed", func(t *testing.T) {
		inst := retiredWallInstance(t, "")
		defer freezeInstanceNow(datedPollAt)()
		const stale = "resets Dec 16, 5am (America/Los_Angeles)"
		residue, parked := pollSighting(inst, datedPollAt, datedSpentReset, stale, datedSpentReset)
		require.True(t, residue)
		require.False(t, parked)
	})
	t.Run("a date beyond the longest window is not a live wall", func(t *testing.T) {
		inst := retiredWallInstance(t, "")
		defer freezeInstanceNow(datedPollAt)()
		nextYear := time.Date(2027, 12, 16, 13, 0, 0, 0, time.UTC)
		residue, parked := pollSighting(inst, datedPollAt, nextYear, "resets Dec 16, 5am (America/Los_Angeles)", nextYear)
		require.True(t, residue, "no fresh banner names a reset more than a week out")
		require.False(t, parked)
	})
}

// TestTimeOnlyBannerStillDoesNotRollForward is requirement 3: a time-only
// banner merely still on screen is residue once its recorded wall expires —
// its re-parse rolls to tomorrow, and that roll is the reading clock's guess,
// never the banner's fact (#6959). The detector reports no dated reset for it.
func TestTimeOnlyBannerStillDoesNotRollForward(t *testing.T) {
	const timeOnly = "resets 5am (America/Los_Angeles)"
	inst := retiredWallInstance(t, timeOnly)
	rolled := datedSpentReset.Add(24 * time.Hour)
	readAt := rolled.Add(-4 * time.Hour) // within the 5h window: the parse rolls
	defer freezeInstanceNow(readAt)()
	residue, parked := pollSighting(inst, readAt, rolled, timeOnly, time.Time{})
	require.True(t, residue, "a time-only banner still on screen must not roll the wall forward a day")
	require.False(t, parked)
}
