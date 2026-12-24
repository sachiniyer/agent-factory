package tmux

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestComposerDraftPresent_ClaudeGhostText runs the draft check on real
// Claude Code captures (#8821). Each one was taken with `capture-pane -p -e
// -J`, the flags the daemon's preview uses, and trimmed to the rows below the
// last turn. The suggestion and hint frames must read empty; every frame
// holding typed text must still read as a draft.
func TestComposerDraftPresent_ClaudeGhostText(t *testing.T) {
	for _, tc := range []struct {
		file  string
		draft bool
	}{
		// The prompt suggestion Claude offers after a turn, with a background
		// shell in the footer: the frame that held a mail nudge for 48 minutes.
		{"claude_2_1_358_prompt_suggestion_one_shell_120_columns.ansi", false},
		{"claude_2_1_358_prompt_suggestion_220_columns.ansi", false},
		{"claude_2_1_358_prompt_suggestion_truncated_18_columns.ansi", false},
		// A fresh session's rotated `Try "…"` hint, under 2.1.358 and under
		// 2.1.341 beside the "Update installed" notice.
		{"claude_2_1_358_fresh_try_hint_120_columns.ansi", false},
		{"claude_2_1_341_fresh_try_hint_update_notice_120_columns.ansi", false},
		{"claude_2_1_341_empty_composer_update_notice_120_columns.ansi", false},
		// Typed text replaces the suggestion and is never dim: still a draft.
		{"claude_2_1_358_typed_over_prompt_suggestion_120_columns.ansi", true},
		{"claude_2_1_358_typed_draft_one_shell_120_columns.ansi", true},
		{"claude_2_1_358_nudge_line_typed_over_prompt_suggestion_120_columns.ansi", true},
	} {
		t.Run(tc.file, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join("testdata", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			present, provable := ComposerDraftPresent(string(b))
			if present != tc.draft || !provable {
				t.Fatalf("got (draft=%v, provable=%v), want (draft=%v, provable=true)", present, provable, tc.draft)
			}
		})
	}
}

// A frame dimmed whole, glyph and all, keeps the old reading: a renderer
// that dims the screen behind a dialog dims a real draft with it.
func TestComposerDraftPresent_DimmedGlyphKeepsTheDraft(t *testing.T) {
	present, provable := ComposerDraftPresent("\x1b[2m❯ my own draft text\x1b[0m\n")
	if !present || !provable {
		t.Fatalf("got (%v,%v), want (true,true)", present, provable)
	}
}

// Ghost relief is Claude's: another agent's dim composer text keeps the old
// reading until a capture shows that agent draws ghost text the same way.
func TestComposerDraftPresent_DimTextUnderAnotherGlyphKeepsTheDraft(t *testing.T) {
	present, provable := ComposerDraftPresent("› \x1b[2mfix the tests\x1b[0m\n")
	if !present || !provable {
		t.Fatalf("got (%v,%v), want (true,true)", present, provable)
	}
}

// Typed text ahead of dim text is a draft: only the dim runes are removed.
func TestComposerDraftPresent_TypedTextBesideGhostTextIsADraft(t *testing.T) {
	present, provable := ComposerDraftPresent("❯ ki\x1b[2mll the background sleep\x1b[0m\n")
	if !present || !provable {
		t.Fatalf("got (%v,%v), want (true,true)", present, provable)
	}
}

func TestSgrSetsDim(t *testing.T) {
	for _, tc := range []struct {
		params  string
		current bool
		want    bool
	}{
		{"2", false, true},
		{"0", true, false},
		{"", true, false},
		{"22", true, false},
		{"1", true, true},            // bold leaves dim alone
		{"38;5;2", false, false},     // palette index 2 is a color, not dim
		{"38;2;2;2;2", false, false}, // truecolor components too
		{"38;5;244;2", false, true},
	} {
		if got := sgrSetsDim(tc.params, tc.current); got != tc.want {
			t.Errorf("sgrSetsDim(%q, %v) = %v, want %v", tc.params, tc.current, got, tc.want)
		}
	}
}

func TestWithoutDimTextKeepsTheGrid(t *testing.T) {
	raw := "a \x1b]8;id=x;https://e.x\x1b\\link\x1b]8;;\x1b\\\n❯ \x1b[2mghost\n\x1b[0m─\n"
	got := withoutDimText(raw)
	want := "a link\n❯      \n─\n"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if strings.Count(got, "\n") != strings.Count(raw, "\n") {
		t.Fatal("row count changed")
	}
}
