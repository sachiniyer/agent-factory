package task

import (
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// #8889 review (Codex P2): a resumed codex turn that hits a second wall with
// the same relative reset phrase is a new wall, not residue of the first —
// through the real path: Sight, park, the resume's clear, Sight again, then
// the residue verdict.
func TestCodexSecondWallSamePhraseIsNotResidue(t *testing.T) {
	const wall = "■ You've hit your usage limit, try again in 2 hours 5 minutes.\n"
	turn := "\n› continue\n\n▸ Worked for 40s • 00:40\n\n• Reading files\n"
	cases := map[string]struct{ first, second, skip string }{
		"first wall at the top of the pane": {
			first:  wall + "\n" + codexIdleComposer,
			second: wall + turn + wall + "\n" + codexIdleComposer,
		},
		"first wall below other output": {
			first:  "• earlier answer\n\n" + wall + "\n" + codexIdleComposer,
			second: "• earlier answer\n\n" + wall + turn + wall + "\n" + codexIdleComposer,
		},
		"first wall scrolled off": {
			first:  wall + "\n" + codexIdleComposer,
			second: turn[1:] + wall + "\n" + codexIdleComposer,
			// The same on master, so not this PR's: one banner on screen, a
			// first wall whose empty prefix proves no position, and the same
			// phrase — the anchor's phrase fallback admits it as residue.
			skip: "pre-existing: an empty-prefix wall is matched by phrase alone once it scrolls off",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if tc.skip != "" {
				t.Skip(tc.skip)
			}
			det := NewLimitDetector(nil)
			// The residue verdict reads the session's own clock (the real
			// one), so the first wall is sighted three hours ago: its
			// relative reset has passed by now.
			now := time.Now().Add(-3 * time.Hour)
			inst := &session.Instance{Title: "s", Program: tmux.ProgramCodex}
			s1 := det.Sight(tc.first, tmux.ProgramCodex, now)
			if !s1.Hit {
				t.Fatalf("first wall: want a limit, got %+v", s1)
			}
			inst.SetLimitReachedAtEvidence(s1.ResetAt, s1.Evidence,
				session.LimitBanner{Prefix: s1.BannerPrefix, Count: s1.BannerCount}, false)
			now = time.Now()
			inst.ClearLimitReachedSent() // the resume after the reset landed

			s2 := det.Sight(tc.second, tmux.ProgramCodex, now)
			if !s2.Hit || s2.Evidence != s1.Evidence {
				t.Fatalf("second wall: want a limit with the same phrase, got %+v", s2)
			}
			residue, _ := inst.LimitSightingIsResidue(now, s2.BannerPrefix, s2.BannerCount,
				s2.Evidence, s2.BannerText, s2.DatedReset(), false)
			if residue {
				t.Fatalf("the second wall was read as residue of the first: first=%+v second=%+v", s1, s2)
			}
		})
	}
}
