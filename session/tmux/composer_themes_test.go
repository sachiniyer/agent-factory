package tmux

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	xansi "github.com/charmbracelet/x/ansi"
)

// Claude Code 2.1.358 draws its ghost text undimmed in the light themes and
// under NO_COLOR (#8685 review, P1): the `Try "…"` hint in 38;5;240 (light,
// light-daltonized), 90 (light-ansi) or no attribute at all (NO_COLOR), and
// the post-turn prompt suggestion the same way. These are real captures
// (capture-pane -p -e -J, 120x40, trimmed to the last 8 rows), each with a
// .cursor sidecar holding the pane cursor as col,row in the trimmed grid.
//
// The composer check must not call any of them empty: from text alone a
// suggestion cannot be told from a typed draft whose cursor was moved home
// (the _cursor_home frames are byte-identical under NO_COLOR). So the mail
// default must not rely on these composers being readable.
var themeFixtures = []string{"light", "light_daltonized", "light_ansi", "dark_no_color"}

func TestComposerDraftPresent_UndimmedGhostTextHolds(t *testing.T) {
	for _, theme := range themeFixtures {
		for _, tc := range []struct {
			state     string
			draft     bool
			provable  bool
			cursorCol int
		}{
			{"fresh_try_hint", false, false, 2},
			{"prompt_suggestion", true, true, 2},
			{"typed_draft", true, true, 19},
			{"typed_draft_cursor_home", true, true, 2},
		} {
			name := fmt.Sprintf("claude_2_1_358_%s_%s_120x40", theme, tc.state)
			t.Run(name, func(t *testing.T) {
				raw, err := os.ReadFile(filepath.Join("testdata", name+".ansi"))
				if err != nil {
					t.Fatal(err)
				}
				present, provable := ComposerDraftPresent(string(raw))
				if present != tc.draft || provable != tc.provable {
					t.Fatalf("got (draft=%v, provable=%v), want (draft=%v, provable=%v)", present, provable, tc.draft, tc.provable)
				}
				cur, err := os.ReadFile(filepath.Join("testdata", name+".cursor"))
				if err != nil {
					t.Fatal(err)
				}
				var col, row int
				if _, err := fmt.Sscanf(strings.TrimSpace(string(cur)), "%d,%d", &col, &row); err != nil {
					t.Fatal(err)
				}
				rows := paneGridRows(xansi.Strip(string(raw)))
				if anchor := lastComposerGlyphRow(rows); row != anchor || col != tc.cursorCol {
					t.Fatalf("cursor %d,%d: want column %d on the composer row %d", col, row, tc.cursorCol, anchor)
				}
			})
		}
	}
}
