package session

import (
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/stretchr/testify/require"
)

// #8880: LimitWallSightedAt is the reading clock for a phrase first legible
// while parked. It is the row's own park instant, carried across re-reads and
// the serialized shadow, with the account observation as the fallback for a
// claim an older build wrote — and it exists for a session with no account.
func TestLimitWallSightedAtIsTheParkInstant(t *testing.T) {
	parked := time.Date(2026, 12, 31, 12, 14, 0, 0, time.UTC)
	clock := parked
	previous := instanceNow
	instanceNow = func() time.Time { return clock }
	t.Cleanup(func() { instanceNow = previous })

	for _, account := range []string{"", "work"} {
		t.Run("account="+account, func(t *testing.T) {
			clock = parked
			inst := &Instance{Program: tmux.ProgramClaude, Account: account, liveness: LiveRunning}
			_, ok := inst.LimitWallSightedAt()
			require.False(t, ok, "off the wall")

			inst.SetLimitReachedAtEvidence(time.Time{}, "", LimitBanner{Count: 1}, false)
			at, ok := inst.LimitWallSightedAt()
			require.True(t, ok)
			require.Equal(t, parked, at)

			// A parked re-read with a new phrase re-parks; the park instant stays.
			clock = parked.Add(3 * time.Hour)
			require.True(t, inst.SetLimitReachedAtEpoch(parked.Add(3*time.Hour), "resets 3pm (UTC)", LimitBanner{Count: 3}, inst.stateEpoch))
			at, ok = inst.LimitWallSightedAt()
			require.True(t, ok)
			require.Equal(t, parked, at, "a re-read is not a new park")

			// The serialized shadow keeps it across a restart.
			require.Equal(t, parked, limitWallClaimFromData(func() *LimitWallClaimData {
				d := limitWallClaimToData(inst.lastLimitWall)
				return &d
			}()).parkedAt)

			// A claim an older build wrote carries no park instant: the
			// account's observation stands in, and without an account there is
			// nothing to read.
			inst.lastLimitWall.parkedAt = time.Time{}
			at, ok = inst.LimitWallSightedAt()
			if account == "" {
				require.False(t, ok)
			} else {
				require.True(t, ok)
				require.Equal(t, parked.Add(3*time.Hour), at, "the timed observation the re-park filed")
			}

			// Leaving the wall and parking again is a new park.
			inst.ClearLimitReached()
			clock = parked.Add(48 * time.Hour)
			inst.SetLimitReachedAtEvidence(time.Time{}, "", LimitBanner{Count: 1}, false)
			at, ok = inst.LimitWallSightedAt()
			require.True(t, ok)
			require.Equal(t, clock, at)
		})
	}
}
