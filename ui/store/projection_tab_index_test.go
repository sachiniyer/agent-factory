package store

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

// tabIndex32 must never wrap: values inside int32 pass through, values outside
// saturate at the bounds so a corrupt index cannot silently become another —
// possibly negative — index (CodeQL go/incorrect-integer-conversion).
func TestTabIndex32(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   int
		want int32
	}{
		{"zero", 0, 0},
		{"small positive", 5, 5},
		{"small negative", -3, -3},
		{"at max", math.MaxInt32, math.MaxInt32},
		{"above max saturates", math.MaxInt32 + 1, math.MaxInt32},
		{"huge saturates", math.MaxInt, math.MaxInt32},
		{"at min", math.MinInt32, math.MinInt32},
		{"below min saturates", math.MinInt32 - 1, math.MinInt32},
		{"huge negative saturates", math.MinInt, math.MinInt32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tabIndex32(tc.in))
		})
	}
}
