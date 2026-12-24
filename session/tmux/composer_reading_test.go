package tmux

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readThemeFixture(t *testing.T, name string) (grid string, col, row int) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name+".ansi"))
	if err != nil {
		t.Fatal(err)
	}
	cur, err := os.ReadFile(filepath.Join("testdata", name+".cursor"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Sscanf(strings.TrimSpace(string(cur)), "%d,%d", &col, &row); err != nil {
		t.Fatal(err)
	}
	return string(raw), col, row
}

// The real 2.1.358 captures with their cursors (#8685 item 2): in every
// theme where the ghost text is undimmed, a hint or a suggestion sits at the
// input start, a typed draft does not, and a draft moved home cannot be told
// from a ghost.
func TestReadComposer_UndimmedThemes(t *testing.T) {
	for _, theme := range themeFixtures {
		for _, tc := range []struct {
			state string
			want  ComposerReading
		}{
			{"fresh_try_hint", ComposerAtInputStart},
			{"prompt_suggestion", ComposerAtInputStart},
			{"typed_draft", ComposerDraft},
			{"typed_draft_cursor_home", ComposerAtInputStart},
		} {
			name := fmt.Sprintf("claude_2_1_358_%s_%s_120x40", theme, tc.state)
			t.Run(name, func(t *testing.T) {
				grid, col, row := readThemeFixture(t, name)
				if got := ReadComposer(grid, col, row, true); got != tc.want {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			})
		}
	}
}

func TestReadComposer_EdgeCases(t *testing.T) {
	grid, _, row := readThemeFixture(t, "claude_2_1_358_light_typed_draft_120x40")
	if got := ReadComposer(grid, 0, 0, false); got != ComposerDraft {
		t.Errorf("no cursor, typed text: got %v, want draft", got)
	}
	if got := ReadComposer(grid, 2, row-2, true); got != ComposerUnreadable {
		t.Errorf("cursor above the composer: got %v, want unreadable", got)
	}
	if got := ReadComposer(grid, 3, row, true); got != ComposerDraft {
		t.Errorf("cursor one column into the input: got %v, want draft", got)
	}
	hint, _, _ := readThemeFixture(t, "claude_2_1_358_dark_no_color_fresh_try_hint_120x40")
	if got := ReadComposer(hint, 0, 0, false); got != ComposerUnreadable {
		t.Errorf("no cursor, unprovable hint: got %v, want unreadable", got)
	}
	if got := ReadComposer("output only\nno composer here\n", 0, 1, true); got != ComposerUnreadable {
		t.Errorf("no composer row: got %v, want unreadable", got)
	}
	if got := ReadComposer("out\n\x1b[39m❯ \x1b[2mdim suggestion\x1b[0m\n", 2, 1, true); got != ComposerEmpty {
		t.Errorf("dim ghost text: got %v, want empty", got)
	}
}

func TestComposerInputStartCol(t *testing.T) {
	for row, want := range map[string]int{
		"❯ commit these files": 2,
		"❯ ":                   2,
		"│ > draft │":          4,
		"  › Ask Codex":        4,
		"no glyph":             -1,
		"❯x":                   -1,
	} {
		if got := composerInputStartCol(row); got != want {
			t.Errorf("composerInputStartCol(%q) = %d, want %d", row, got, want)
		}
	}
}

func TestParseComposerFrame(t *testing.T) {
	f, err := parseComposerFrame("2,37\nMARK\nrow0\n❯ x\n", "MARK")
	if err != nil {
		t.Fatal(err)
	}
	if f.CursorCol != 2 || f.CursorRow != 37 || f.Grid != "row0\n❯ x\n" {
		t.Fatalf("got %+v", f)
	}
	if _, err := parseComposerFrame("2,37\nrow0 MARK\n", "MARK"); err == nil {
		t.Fatal("a pane line cannot stand in for the delimiter")
	}
}
