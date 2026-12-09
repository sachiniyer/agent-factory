package diskpressure

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

const (
	giB = 1 << 30
)

// TestClassify_Watermarks pins the two-dimensional rule: a reading under
// EITHER the percent line OR the byte floor classifies at that level, so a
// huge disk warns by percent and a small one warns by bytes.
func TestClassify_Watermarks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		free  uint64
		total uint64
		want  Level
	}{
		{"ample on a 2T volume", 500 * giB, 2 << 40, LevelOK},
		{"the #6979 sighting (143G/2T = 93% used) warns", 143 * giB, 2 << 40, LevelWarn},
		{"under 5% on a 2T volume fails", 90 * giB, 2 << 40, LevelFail},
		{"small disk: 20% free but under 20 GiB warns", 12 * giB, 50 * giB, LevelWarn},
		{"small disk: under 5 GiB fails even at 30%", 4 * giB, 12 * giB, LevelFail},
		{"exactly at the warn watermark is OK", 20 * giB, 100 * giB, LevelOK},
		{"just under the byte floor warns at 20%", 19 * giB, 100 * giB, LevelWarn},
		{"empty filesystem is nearly full", 0, 100 * giB, LevelFail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, Classify(tc.free, tc.total))
		})
	}
}

// TestRecovered_Hysteresis pins the recovery edge: it sits ABOVE the warn
// watermark, so a reading oscillating around 15% holds the low state instead
// of flapping the daemon log every tick — and both arms (percent AND bytes)
// must clear.
func TestRecovered_Hysteresis(t *testing.T) {
	// In the band: above warn (not BelowWarn) but not yet Recovered.
	band := uint64(21 * giB) // > 20 GiB floor, and >15% of 100 GiB
	assert.False(t, BelowWarn(band, 100*giB))
	assert.False(t, Recovered(band, 100*giB), "21 GiB/100 GiB sits in the hysteresis band — still treated as low")

	assert.True(t, Recovered(22*giB, 100*giB), "22 GiB/100 GiB clears both arms")
	// Both arms must clear: a 100 GiB volume at 16% is 16 GiB — the percent
	// arm holds it; a 1T volume at 20% is 200 GiB — both clear.
	assert.False(t, Recovered(16*giB, 100*giB), "16% does not clear the 17% arm")
	assert.True(t, Recovered(200*giB, 1<<40))
}

func TestFreePercent(t *testing.T) {
	assert.InDelta(t, 7.0, FreePercent(143*giB, 2<<40), 0.1)
	assert.Equal(t, 0.0, FreePercent(0, 0), "zero-capacity reading does not divide by zero")
}

func TestFormatBytes(t *testing.T) {
	assert.Equal(t, "900 B", FormatBytes(900))
	assert.Equal(t, "1.0 KiB", FormatBytes(1024))
	assert.Equal(t, "20.0 GiB", FormatBytes(20<<30))
	assert.Equal(t, "2.0 TiB", FormatBytes(2<<40))
}
