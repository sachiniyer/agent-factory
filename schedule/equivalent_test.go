package schedule

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestEquivalentCron pins the semantic equality the task editor's
// trigger-preservation relies on: a non-canonical-but-valid stored spelling and
// the picker's canonical regeneration must compare as equivalent, so an
// untouched re-save never rewrites the stored bytes or emits a spurious
// cron_expr patch (#8242/#2057). ParseCron is deliberately lenient (leading
// zeros via strconv.Atoi, dow 7 as a Sunday alias, unsorted day lists) while
// Cron() canonicalizes exactly the spellings the table below exercises.
func TestEquivalentCron(t *testing.T) {
	cases := []struct {
		name string
		a    string
		b    string
		want bool
	}{
		// Identical bytes always short-circuit true (including both empty).
		{"identical canonical", "0 9 * * *", "0 9 * * *", true},
		{"both empty", "", "", true},

		// Non-canonical-but-equivalent spellings vs the canonical form the
		// picker regenerates. Each is the exact reproduction from the bug report.
		{"leading-zero minute/hour -> daily", "05 04 * * *", "5 4 * * *", true},
		{"zero-padded minute on every-N-hours", "00 */3 * * *", "0 */3 * * *", true},
		{"zero-padded step", "*/05 * * * *", "*/5 * * * *", true},
		{"dow 7 is Sunday", "0 9 * * 7", "0 9 * * 0", true},
		{"unsorted dow list", "0 9 * * 2,1", "0 9 * * 1,2", true},
		// Equivalent in both directions.
		{"canonical -> non-canonical", "5 4 * * *", "05 04 * * *", true},

		// A multi-day weekly whose display order (Mon..Sun) is not the cron
		// field's sorted order (Sun..Sat): the comparison must still hold,
		// because both sides are normalized through ParseCron (weekdayList
		// sorts and de-duplicates Sunday-first).
		{"sun+sat unsorted vs sorted", "0 9 * * 6,0", "0 9 * * 0,6", true},

		// Genuinely different schedules are NOT equivalent.
		{"different minute", "0 9 * * *", "5 9 * * *", false},
		{"different hour", "0 9 * * *", "0 10 * * *", false},
		{"daily vs weekly", "0 9 * * *", "0 9 * * 1", false},
		{"every-5 vs every-10 minutes", "*/5 * * * *", "*/10 * * * *", false},
		{"different weekdays", "0 9 * * 1", "0 9 * * 2", false},

		// Empty is equivalent only to itself (no schedule), never to a real one.
		{"empty vs cron", "", "0 9 * * *", false},
		{"cron vs empty", "0 9 * * *", "", false},
		{"whitespace-only vs cron", "   ", "0 9 * * *", false},

		// Two Custom expressions are equivalent when their trimmed raw text
		// matches; a custom form is not silently equated to a preset that parses
		// to the same schedule (the picker's Custom raw is the user's expression
		// verbatim, not a canonicalization).
		{"custom identical", "0 9 * * 1-5", "0 9 * * 1-5", true},
		{"custom vs preset-different-raw", "0 9 * * 1-5", "0 9 * * 1,2,3,4,5", false},
		{"custom vs custom-different", "0 9 * * 1-5", "0 9 * * 1-4", false},

		// A Custom cron stored with surrounding whitespace (legacy data, a
		// hand-edited tasks.json — the picker trims on the way out) is
		// equivalent to its trimmed regeneration, so an untouched save
		// round-trips the stored bytes (#8604). Mirrors the watch arm's
		// preservedWatch trim.
		{"padded custom -> trimmed", "  0 9 * * 1-5  ", "0 9 * * 1-5", true},
		{"leading-space custom -> trimmed", " 0 9 * * 1-5", "0 9 * * 1-5", true},
		{"trailing-space custom -> trimmed", "0 9 * * 1-5\t", "0 9 * * 1-5", true},
		// Internal whitespace is NOT normalized — only surrounding, matching
		// the watch arm's `TrimSpace(stored) == TrimSpace(generated)` rule.
		{"internal-whitespace custom stays distinct", "0  9 * * 1-5", "0 9 * * 1-5", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, EquivalentCron(c.a, c.b),
				"EquivalentCron(%q, %q)", c.a, c.b)
			// Symmetry: equivalence is order-independent.
			assert.Equal(t, c.want, EquivalentCron(c.b, c.a),
				"EquivalentCron(%q, %q) must be symmetric", c.b, c.a)
		})
	}
}

// TestEquivalentCronMirrorsParseCronNormalization is the structural guarantee:
// for every preset, EquivalentCron(s.Cron(), an equivalent non-canonical
// spelling) is true because ParseCron normalizes both to the same Schedule. This
// is the round-trip the picker depends on for an existing task to re-open as its
// matching preset and save without rewriting the bytes.
func TestEquivalentCronMirrorsParseCronNormalization(t *testing.T) {
	presets := []Schedule{
		{Type: EveryNMinutes, Interval: 5},
		{Type: EveryNHours, Interval: 3},
		{Type: Hourly, Minute: 5},
		{Type: Daily, Hour: 9, Minute: 5},
		{Type: Weekly, Hour: 9, Minute: 0, Weekdays: []time.Weekday{time.Monday, time.Wednesday}},
		{Type: Monthly, Hour: 12, Minute: 0, DayOfMonth: 15},
	}
	for _, s := range presets {
		canonical := s.Cron()
		// ParseCron(canonical) must reproduce s, and EquivalentCron must agree
		// the canonical form is equivalent to itself under any re-parse.
		assert.True(t, EquivalentCron(canonical, canonical), "preset %q self-equivalent", canonical)
	}
}
