package task

import (
	"strings"
	"time"

	xansi "github.com/charmbracelet/x/ansi"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// Reading a reset clause's clock in the right zone (#8753).
//
// Newer Claude Code shows the same wall more than once on one screen: the
// banner names its zone ("resets 1pm (UTC)"), the footer does not ("limit
// resets 1pm"). The footer is the last match, and a clock with no zone was
// read in the daemon's zone — eight hours late for a UTC sandbox read from Los
// Angeles. Two rules fix it:
//
//  1. A clause that names a zone beats a later one that does not, when both
//     state the same clock time: they are the same wall, so the reset, the
//     evidence and the anchor come from the zoned clause. The nearest zoned
//     clause only: one further up with a different clock is a stale wall and
//     never wins over the newer footer.
//  2. A clock with no zone is read in the zone of the machine the agent runs
//     on. For an off-box agent af does not know that zone, so such a reset is
//     dropped: a row already parked on the wall keeps the reset it recorded (a
//     degraded re-sight), and a new one records none — never a guess.
//
// Rule 1 looks at history too (#8880). A zoned clause above the newest
// submitted prompt is history as a wall, but the zone it names is the agent
// machine's, and that does not change between turns. So a zoneless footer
// below a prompt reads its clock in the zone of the nearest zoned clause with
// the same clock, even one above that prompt. The anchor, banner text and
// evidence stay the footer's: only the current match may identify the wall.

// SightZoneUnknown is Sight for an agent on another machine whose time zone af
// does not know (a docker, ssh, sandbox or hook session): a reset that depends
// on the reader's zone is dropped rather than read in the daemon's.
func (d LimitDetector) SightZoneUnknown(content, agent string, now time.Time) LimitSighting {
	return isLimitSighting(content, agent, d.matchers, now, false)
}

// zoneProbes are two zones with different offsets: a reset clause whose
// instant changes between them depends on the reader's zone.
var zoneProbes = [2]*time.Location{time.FixedZone("probe-a", 0), time.FixedZone("probe-b", 5*3600+1800)}

// sightingReset fills s's reset from the matches, by the two rules above. all
// is every anchored match on screen, of which matches is the tail.
func sightingReset(s *LimitSighting, m agentLimitMatcher, agent, content string, matches, all [][]int, now time.Time, zoneKnown bool) {
	parse := func(match []int, at time.Time) (time.Time, string, bool, bool) {
		lineStart := strings.LastIndexByte(content[:match[0]], '\n') + 1
		return m.parseReset(content[lineStart:match[0]], content[match[0]:], at)
	}
	last := matches[len(matches)-1]
	reset, phrase, dated, ok := parse(last, now)
	if !ok {
		return
	}
	dependent := func(match []int) bool {
		a, _, _, okA := parse(match, now.In(zoneProbes[0]))
		b, _, _, okB := parse(match, now.In(zoneProbes[1]))
		return !okA || !okB || !a.Equal(b)
	}
	if dependent(last) {
		if agent == tmux.ProgramClaude {
			if j, ok := zonedTwin(content, all); ok {
				if r, p, d, ok := parse(all[j], now); ok {
					if j < len(all)-len(matches) {
						// History lends its zone, never its anchor or phrase.
						p = phrase
					} else {
						s.BannerPrefix = content[:all[j][0]]
						s.BannerText = strings.Join(strings.Fields(xansi.Strip(content[all[j][0]:all[j][1]])), " ")
					}
					s.ResetAt, s.HasResetTime, s.Evidence, s.ResetDated = r.UTC(), true, p, d
					return
				}
			}
		}
		if !zoneKnown {
			return
		}
	}
	s.ResetAt, s.HasResetTime, s.Evidence, s.ResetDated = reset.UTC(), true, phrase, dated
}

// zonedTwin finds the nearest earlier Claude clause that names a zone and, if
// it states the same clock time as the last (zoneless) clause, returns its
// match index. A nearer zoned clause with another clock is a different wall:
// it stops the search, so a stale banner further up never wins.
func zonedTwin(content string, matches [][]int) (int, bool) {
	clockOf := func(match []int) (hour, minute int, zoned, ok bool) {
		lineStart := strings.LastIndexByte(content[:match[0]], '\n') + 1
		_, reset := claudeResetClause(content[lineStart:match[0]], content[match[0]:])
		if reset == "" {
			return 0, 0, false, false
		}
		for _, z := range parenTZ.FindAllStringSubmatch(reset, -1) {
			if _, err := time.LoadLocation(z[1]); err == nil {
				zoned = true
				break
			}
		}
		hour, minute, ok = parseClockTime(parenTZ.ReplaceAllString(reset, ""))
		return hour, minute, zoned, ok
	}
	h, mi, _, ok := clockOf(matches[len(matches)-1])
	if !ok {
		return 0, false
	}
	for j := len(matches) - 2; j >= 0; j-- {
		hj, mj, zoned, okj := clockOf(matches[j])
		if !okj || !zoned {
			continue
		}
		return j, hj == h && mj == mi
	}
	return 0, false
}
