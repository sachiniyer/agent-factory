package tmux

import (
	"strings"
	"testing"
	"time"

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
//
// It also pins the tail analog of TestUnclearedUserChipIsNotBoundEvidence: a
// pre-existing identical literal draft the pre-paste C-u could not clear must
// not bind positionally, or it vetoes the #3293 redelivery on the one-shot
// re-delivery shape that has no automatic follow-up (#1146 limit-resume).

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
		glyph:           "»",
		echoGlyph:       "›",
		transcript:      []string{"› " + redeliverPrompt},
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

// TestUnclearedLiteralDraftInComposerIsNotBoundEvidence is the tail analog of
// TestUnclearedUserChipIsNotBoundEvidence. The pre-paste C-u could not clear a
// pre-existing identical literal draft sitting in the live composer (a busy
// pane or a vim-NORMAL composer — the documented residual gap the #2070 clear
// leaves), so the baseline's own live-composer region already holds the
// completion tail. This paste renders only its prefix (the #1982 truncation
// shape), so the completion count is flat against the baseline and the count
// branch correctly refuses — but the positional branch used to bind the
// pre-existing copy anyway, aliasing another delivery's evidence as this one's
// and voiding the #3293 redelivery safety net.
//
// The contract is symmetric with the chip branch: a draft the pre-paste clear
// could not remove "is already counted there and cannot bind" (#4200 binding
// condition 1, applied to binding in #4530 review). The fix re-derives the
// baseline's own live-composer region over the same anchor and refuses to bind
// when the copy already sat there — guarded by a composer-glyph match so the
// #8131 scrolled-off echo shape (TestUltraBoundEvidenceBindsScrolledOffEchoByPosition,
// an older "› " echo baseline under a "»"-led boundary composer) keeps its
// positional bind.
func TestUnclearedLiteralDraftInComposerIsNotBoundEvidence(t *testing.T) {
	baseline := "› " + redeliverPrompt + "\n"
	partial := string([]rune(redeliverPrompt)[:40]) // only this paste's first 40 runes render
	boundaryGrid := "› " + redeliverPrompt + "\n  " + partial + "\n"

	probe := newDeliveryProbe(redeliverPrompt).withBaseline(baseline)
	boundaryText := normalizeDelivery(boundaryGrid)
	require.Equal(t, probe.completionBaseline, strings.Count(boundaryText, probe.completion),
		"fixture: the pre-existing draft holds the completion count flat against the baseline — the #4884 shape, applied to binding")

	bound := probe.boundEvidence(boundaryText, boundaryGrid)
	require.False(t, bound.tail,
		"a pre-existing identical draft the C-u could not clear must not bind positionally (the tail analog of TestUnclearedUserChipIsNotBoundEvidence)")
	require.False(t, bound.chip,
		"no chip is drawn, so the chip branch must leave the verdict alone")
	require.False(t, bound.any(),
		"a still-partial boundary binds nothing and keeps the #3293 redelivery path open")
}

// TestUnclearedLiteralDraftInComposerUnderUltraComposerIsNotBoundEvidence is
// the same shape under a Codex Ultra "»" composer, with the pre-existing draft
// on the baseline's "»" composer row and the boundary's "»" composer holding
// the same strand plus the partial render. The composer-glyph guard must
// recognize both anchors as "»" (the same composer) and refuse the bind.
func TestUnclearedLiteralDraftInComposerUnderUltraComposerIsNotBoundEvidence(t *testing.T) {
	baseline := codexLanePane(nil, "» "+redeliverPrompt)
	partial := string([]rune(redeliverPrompt)[:40])
	boundary := codexLanePane(nil, "» "+redeliverPrompt, "  "+partial)

	probe := newDeliveryProbe(redeliverPrompt).withBaseline(baseline)
	boundaryText := normalizeDelivery(xansi.Strip(boundary))
	require.Equal(t, probe.completionBaseline, strings.Count(boundaryText, probe.completion),
		"fixture: the pre-existing Ultra-composer draft holds the completion count flat against the baseline")

	bound := probe.boundEvidence(boundaryText, boundary)
	require.False(t, bound.tail,
		"a pre-existing identical Ultra-composer draft the C-u could not clear must not bind positionally")
	require.False(t, bound.any(),
		"a still-partial boundary binds nothing — the #3293 redelivery path must stay open under Ultra too")
}

// TestUnclearedLiteralDraftInComposerRedeliversOnce is the end-to-end guard:
// the staging harness starts with an identical literal draft sitting in the
// composer (the #1146 limit-resume re-send shape), the pre-paste C-u is a no-op
// on it (clearIsNoop: a busy pane or a vim-NORMAL composer), an Enter the
// composer absorbs (swallowedEnters: 1), and the paste renders only its
// 40-rune prefix. Before the fix the false positional bind converted the
// absent observation into sent-unverified and the #3293 redelivery was
// suppressed (pastes=1, prompt silently lost). After the fix the
// still-partial boundary binds nothing, the absence proof survives, and the
// prompt is redelivered exactly once (pastes=2, enters=2) — the same outcome
// #8131 pinned for the echo-above-composer route.
func TestUnclearedLiteralDraftInComposerRedeliversOnce(t *testing.T) {
	defer withPasteDeliveryTiming(30*time.Millisecond, time.Millisecond)()
	errors := captureErrorLog(t)
	warnings := captureWarningLog(t)

	m := &stagedDraftPane{
		swallowedEnters: 1,
		clearIsNoop:     true,
		composer:        []string{redeliverPrompt},
		render:          func(payload string) []string { return []string{redeliverStrandRender} },
		afterPaste: func(inner *stagedDraftPane) {
			// The redelivery's pre-paste C-u is still a no-op, but its paste
			// renders the whole prompt literally: the completion count then
			// grows past the baseline and the second attempt observes landed.
			inner.render = literalRender
		},
	}
	status, pastes, enters := sendStaged(t, m, redeliverPrompt)

	require.Equal(t, 2, pastes, "a pre-existing identical draft the C-u could not clear must not veto the #3293 redelivery")
	require.Equal(t, 2, enters, "each attempt must submit through its own Enter")
	require.Equal(t, 1, strings.Count(errors.String(), "prompt delivery observed absent"),
		"only the stranded first attempt must log the observed-absent ERROR")
	require.Contains(t, warnings.String(), "redelivering prompt",
		"the redelivery must fire and be logged")
	require.NotEqual(t, PromptNotDelivered, status,
		"the prompt was redelivered and is no longer silently lost to that one-shot send")
}
