package tmux

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	xansi "github.com/charmbracelet/x/ansi"
)

// This file pins the Codex Ultra binding-contract that boundEvidence's
// positional-binding branch must anchor the live-composer region with the wide
// glyph set (stagedLastComposerAnchor), not the narrow lastComposerGlyphRow.
// The narrow set does not recognize the Ultra-tier "»" composer prompt, so on
// an Ultra pane whose transcript carries a pre-existing "› " echo above a "» "
// composer, the anchor lands on the echo row and the region swallows the
// transcript echo — letting bound.tail bind from evidence that predates the
// paste and voiding the #3293 redelivery safety net (#78a9d35d review).

// TestUltraBoundEvidenceDoesNotBindPreExistingEcho guards the binding contract:
// a pre-existing identical "› " echo above a truncated "» " composer must not
// bind, because the completion tail is absent from the composer. The wide
// anchor lands on the "» " composer row (not the "› " echo above it), so the
// region holds only the truncated copy and binds nothing — keeping the #3293
// redelivery path open.
func TestUltraBoundEvidenceDoesNotBindPreExistingEcho(t *testing.T) {
	boundary := codexLanePane([]string{"› " + redeliverPrompt}, "» "+redeliverStrandRender)
	baseline := codexLanePane([]string{"› " + redeliverPrompt})

	rows := paneGridRows(xansi.Strip(boundary))
	require.Equal(t, 0, lastComposerGlyphRow(rows),
		"the narrow anchor lands on the › echo row — the root cause of the mis-bind")
	require.Equal(t, 1, stagedLastComposerAnchor(rows),
		"the wide anchor lands on the » composer row")

	probe := newDeliveryProbe(redeliverPrompt).withBaseline(baseline)
	bound := probe.boundEvidence(normalizeDelivery(xansi.Strip(boundary)), boundary)
	require.False(t, bound.tail,
		"a pre-existing identical echo above a truncated Ultra composer must not bind")
	require.False(t, bound.any(),
		"a still-partial boundary binds nothing and keeps the #3293 redelivery path")
}

// TestUltraBoundEvidenceBindsScrolledOffEchoByPosition guards the #4884 case
// the positional-binding branch exists for: a history-less Ultra pane where an
// older identical copy scrolled off (count flat) and the composer holds the
// whole prompt. The wide anchor must still bind here — the whole prompt sits
// in the composer below the anchor. The narrow anchor returned -1 for a frame
// whose only glyph is "»", so positional binding never fired on Ultra.
func TestUltraBoundEvidenceBindsScrolledOffEchoByPosition(t *testing.T) {
	boundary := codexLanePane(nil, "» "+redeliverPrompt)
	baseline := codexLanePane([]string{"› " + redeliverPrompt})

	probe := newDeliveryProbe(redeliverPrompt).withBaseline(baseline)
	boundaryText := normalizeDelivery(xansi.Strip(boundary))
	require.Equal(t, probe.completionBaseline, strings.Count(boundaryText, probe.completion),
		"fixture: the scrolled-off echo holds the count flat — the #4884 shape")

	bound := probe.boundEvidence(boundaryText, boundary)
	require.True(t, bound.tail,
		"a whole prompt in the Ultra composer binds positionally when the count is flat")
}

// TestUltraTruncatedRedeliveryFiresOnce is the end-to-end guard through
// SendKeysCommandObserved: an Ultra pane with a pre-existing identical echo,
// a truncating re-paste (#1982), and an absorbed Enter. The false bind used to
// veto the #3293 redelivery (pastes=1, prompt silently lost); after the fix the
// still-partial boundary binds nothing, the absence proof survives, and the
// prompt is redelivered once (pastes=2).
func TestUltraTruncatedRedeliveryFiresOnce(t *testing.T) {
	errors := captureErrorLog(t)
	warnings := captureWarningLog(t)

	m := &stagedDraftPane{
		glyph:     "»",
		echoGlyph: "›",
		// Codex draws its composer a blank row under the transcript; without
		// that gap the » anchor is not provably the block's first row and the
		// #8216 own-clear gate withholds the retry.
		transcript:      []string{"› " + redeliverPrompt, ""},
		swallowedEnters: 1,
		render:          func(payload string) []string { return []string{redeliverStrandRender} },
		afterPaste: func(inner *stagedDraftPane) {
			inner.render = literalRender
		},
	}
	status, pastes, enters := sendStaged(t, m, redeliverPrompt)

	require.Equal(t, 2, pastes, "observed-absent must trigger exactly one automatic redelivery (#3293)")
	require.Equal(t, 2, enters, "each attempt must submit through its own Enter")
	require.Equal(t, 1, strings.Count(errors.String(), "prompt delivery observed absent"),
		"the stranded first attempt must log the observed-absent ERROR")
	require.Contains(t, warnings.String(), "redelivering prompt",
		"the redelivery must fire and be logged")
	require.NotEqual(t, PromptNotDelivered, status,
		"the prompt was redelivered and is no longer silently lost")
}
