package tmux

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestUnclearedDraftComposerWithholdsTheRedelivery pins #8216: the composer
// holds a user draft the retry's own C-u cannot clear (a vim-NORMAL composer,
// where the keystroke is inert), the first paste strands truncated, its Enter
// is absorbed, and the pane then stands still — every condition master's
// redelivery honored. On master the retry's clear is inert too, so the second
// paste lands behind DRAFT+STRAND and fuses the prompt with text that was
// never the prompt's. The gate must withhold it: exactly one paste, the
// delivery reported sent-unverified, and the first attempt's staged evidence
// kept in place.
func TestUnclearedDraftComposerWithholdsTheRedelivery(t *testing.T) {
	warnings := captureWarningLog(t)
	m := &stagedDraftPane{
		clearIsNoop:     true, // the inert clear — C-u changes nothing here
		composer:        []string{"a user draft the composer keeps"},
		swallowedEnters: 1, // the strand's Enter is absorbed as a newline
		render:          func(string) []string { return []string{redeliverStrandRender} },
	}
	status, pastes, enters := sendStaged(t, m, redeliverPrompt)
	require.Equal(t, PromptSentUnverified, status,
		"the withheld redelivery reports the honest unconfirmed status")
	require.Equal(t, 1, pastes,
		"a clear that left the draft and strand in place must never paste a second copy behind them")
	require.Equal(t, 1, enters,
		"no Enter past the first attempt's absorbed one")
	require.Contains(t, warnings.String(), "did not leave a provably empty composer",
		"the withhold is logged with the gate's reason")
}

// TestUnlocatableComposerWithholdsTheRedelivery pins the other half of the
// property: when the post-clear frame carries no composer prompt row at all —
// a repaint af cannot attribute — "the composer can't be located" is as much
// a withhold as leftover text is. The strand and idle wait still prove
// absence; the retry still must not paste blind.
func TestUnlocatableComposerWithholdsTheRedelivery(t *testing.T) {
	m := &stagedDraftPane{
		glyph:           "x", // rows lead with no prompt glyph af knows
		swallowedEnters: 1,
		render:          func(string) []string { return []string{redeliverStrandRender} },
	}
	status, pastes, _ := sendStaged(t, m, redeliverPrompt)
	require.Equal(t, PromptSentUnverified, status)
	require.Equal(t, 1, pastes,
		"a pane whose composer cannot be located must never get a second paste")
}

// TestGlyphLeadingDraftContinuationWithholdsTheRedelivery pins the
// anchor-in-draft hole: the inert-clear composer holds a draft whose last
// line is a bare continuation glyph, so the pane's last prompt-glyph row sits
// INSIDE the draft — treating it as the live composer and pasting would fuse
// the prompt behind text above the anchor the region never reads. The
// first-row proof must reject it.
func TestGlyphLeadingDraftContinuationWithholdsTheRedelivery(t *testing.T) {
	m := &stagedDraftPane{
		clearIsNoop:     true,
		composer:        []string{"draft head", "›"},
		swallowedEnters: 1,
		render:          func(string) []string { return []string{redeliverStrandRender} },
	}
	status, pastes, _ := sendStaged(t, m, redeliverPrompt)
	require.Equal(t, PromptSentUnverified, status)
	require.Equal(t, 1, pastes,
		"an anchor inside a draft is not the composer's first row — the paste must be withheld")
}

// TestIdlePlaceholderComposerStillRedelivers is the control: a working clear
// that leaves the agent's own placeholder — provably empty ghost text —
// still gets its one redelivery. The gate removes redeliveries, it never adds
// or blocks the ones the clear made safe. Devin's mid-turn hint doubles as
// the provable shape here: the post-submit repaint is attributable (#7023's
// reading), so the delivery ends delivered, not merely fired.
func TestIdlePlaceholderComposerStillRedelivers(t *testing.T) {
	m := &stagedDraftPane{
		glyph:           "❭",
		transcript:      []string{strings.Repeat("─", 80)}, // the ruled lane's top edge
		placeholder:     "Guide Devin while it works",
		swallowedEnters: 1,
		render:          func(string) []string { return []string{redeliverStrandRender} },
		afterPaste: func(inner *stagedDraftPane) {
			inner.render = literalRender
		},
	}
	status, pastes, _ := sendStaged(t, m, redeliverPrompt)
	require.Equal(t, 2, pastes,
		"a clear that left the agent's own placeholder proved the composer empty — the redelivery fires")
	require.Equal(t, PromptDelivered, status)
}

// TestComposerProvenEmpty is the gate's pane-shape table: every shape that
// must prove the composer EMPTY for the redelivery to paste into it, and
// every shape that must stay unprovable and withhold.
func TestComposerProvenEmpty(t *testing.T) {
	rule := strings.Repeat("─", 80)
	for _, tc := range []struct {
		name  string
		pane  string
		empty bool
	}{
		// Proven empty — the shapes a working clear leaves.
		{"codex bare glyph at pane top", "› \n", true},
		{"codex idle placeholder with footer",
			codexLanePane(nil, "› Ask Codex to do anything"), true},
		{"ultra bare glyph at pane top", "» \n", true},
		{"ultra idle placeholder with footer",
			codexLanePane(nil, "» Ask Codex to do anything"), true},
		{"ultra composer under an echo with the transcript gap",
			"› " + redeliverPrompt + "\n\n» \n", true},
		{"devin idle placeholder between rules",
			devinLanePane(nil, "❭ Ask Devin to build features, fix bugs, or work on your code"), true},
		{"claude bare prompt under rules", rule + "\n❯ \n" + rule + "\n", true},
		{"claude observed Try hint",
			rule + "\n❯ Try \"how do I…\"\n" + rule + "\n", true},
		{"claude queued-message hint",
			rule + "\n❯ Press up to edit queued messages\n" + rule + "\n", true},
		{"boxed bare prompt", "╭────────────╮\n│ >  │\n╰────────────╯", true},
		{"codex bare glyph under a top rule", rule + "\n› \n", true},

		// Unprovable — every one of these withholds the redelivery.
		{"draft text on the glyph row", "› still typing\n", false},
		{"draft on a continuation row", "› \n  still typing\n", false},
		{"draft past an interior blank, no border", "› \n\n  still typing\n", false},
		{"draft past an interior blank, bordered", codexLanePane(nil, "› ", "", "  still typing"), false},
		{"draft ending in a bare continuation glyph", "› draft head\n  ›\n", false},
		{"block-rune draft row", "› \n  ████████\n", false},
		{"boxed draft", "╭────────────╮\n│ > still typing │\n╰────────────╯", false},
		{"bare unboxed prompt", "> \n", false},
		{"no composer glyph row", "user@host:~$ \n", false},
		{"claude rotating hint af cannot name",
			rule + "\n❯ Try \"refactor the tests\"\n" + rule + "\n", false},
		{"another agent's placeholder under this glyph",
			"› Ask Devin to build features, fix bugs, or work on your code\n", false},
		{"placeholder text plus more", "› Ask Codex to do anything else\n", false},
		{"echo glued directly above the composer",
			"› " + redeliverPrompt + "\n» \n", false},
		{"status row glued inside the composer region",
			"› \n  GPT-6-Astra ultra · ~/x · Pursuing goal\n", false},
		{"unknown footer below an empty composer",
			"› \n" + rule + "\n  some status af cannot parse\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			empty, why := composerProvenEmpty(tc.pane)
			require.Equal(t, tc.empty, empty, "composerProvenEmpty(%q): %s", tc.pane, why)
		})
	}
}
