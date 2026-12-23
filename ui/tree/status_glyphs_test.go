package tree

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// statusTail renders inst's title line and returns its last rune. The status
// slot is right-affixed, so that rune is the drawn status glyph — or the
// title's own last rune ("e" of "probe") when the slot is blank.
func statusTail(t *testing.T, inst *session.Instance) string {
	t.Helper()
	r := NewInstanceRenderer()
	r.SetWidth(120)
	out := r.Render(inst, 1, false, false, false)
	title := ansiEscape.ReplaceAllString(strings.Split(out, "\n")[0], "")
	rs := []rune(strings.TrimRight(title, " "))
	require.NotEmpty(t, rs, "the rendered row must not be empty")
	return string(rs[len(rs)-1])
}

// TestStatusGlyphLegendCoversEveryStatusIcon is the no-drift pin for #8210:
// the help overlay's "Rail glyphs:" section is built from StatusGlyphs, so
// every icon the rail can draw in a session row's status slot must appear in
// it. Ranges sweep PAST the enums' ends so a value added later — with an icon
// Render learns to draw — fails here until the legend names it; a value that
// draws nothing (unset/unknown → blank) is skipped by the title's last rune.
func TestStatusGlyphLegendCoversEveryStatusIcon(t *testing.T) {
	icons := map[string]bool{}
	for _, g := range StatusGlyphs() {
		icons[g.Icon] = true
		assert.NotEmptyf(t, g.Meaning, "legend icon %q must carry a meaning", g.Icon)
	}
	assert.True(t, icons[""], "the legend must name the blank working cell")

	newInst := func() *session.Instance {
		inst, err := session.NewInstance(session.InstanceOptions{
			Title: "probe", Path: t.TempDir(), Program: "test",
		})
		require.NoError(t, err)
		return inst
	}

	for lv := session.Liveness(1); lv <= session.Liveness(63); lv++ {
		inst := newInst()
		if err := inst.Transition(session.ObserveLiveness(lv)); err != nil {
			continue // a liveness the transition rejects draws nothing
		}
		if tail := statusTail(t, inst); tail != "e" {
			assert.Truef(t, icons[tail], "liveness %d draws %q — missing from StatusGlyphs()", lv, tail)
		}
	}

	for op := session.InFlightOp(1); op <= session.InFlightOp(31); op++ {
		inst := newInst()
		require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveReady)))
		inst.SetInFlightOpForTest(op)
		if tail := statusTail(t, inst); tail != "e" {
			assert.Truef(t, icons[tail], "in-flight op %d draws %q — missing from StatusGlyphs()", op, tail)
		}
	}

	// A settled Ready row also re-buckets by its mechanical idle reason
	// (#8449 TP-3): the reason swaps the drawn glyph without touching the
	// enums above, so sweep every prompt-delivery status — with and without
	// pane churn, which is what derives each ready-row reason — the same way.
	attemptedAt := time.Now().Add(-time.Minute)
	for _, status := range []session.PromptDeliveryStatus{
		session.PromptDelivered,
		session.PromptNotDelivered,
		session.PromptSentUnverified,
		session.PromptCouldNotConfirm,
		session.PromptDeliveryStatus("unforeseen-future"),
	} {
		for _, churn := range []bool{false, true} {
			inst := newInst()
			inst.SetStatusForTest(session.Ready)
			require.True(t, inst.RecordPromptAttempt(status, attemptedAt))
			if churn {
				_, epoch := inst.InFlightOpAndEpoch()
				require.True(t, inst.RecordPaneChurnAtEpoch(attemptedAt.Add(time.Second), epoch))
			}
			if tail := statusTail(t, inst); tail != "e" {
				assert.Truef(t, icons[tail],
					"idle reason from delivery status %q (churn=%v) draws %q — missing from StatusGlyphs()",
					status, churn, tail)
			}
		}
	}

	// The needs-you mark outranks the liveness glyph on a live row.
	att := attentionInstance(t, session.Ready, "probe")
	assert.Equal(t, strings.TrimSpace(AttentionIcon), statusTail(t, att))
	assert.True(t, icons[strings.TrimSpace(AttentionIcon)],
		"the attention mark is missing from StatusGlyphs()")
}

// TestStatusGlyphLegendNamesEachIconOnce is #8568: dead and broken drew the
// same ○ on two legend rows, a distinction the legend could not show. Each
// icon gets one row; the shared ○ names every state it covers and where the
// row says which one it is.
func TestStatusGlyphLegendNamesEachIconOnce(t *testing.T) {
	seen := map[string]bool{}
	for _, g := range StatusGlyphs() {
		require.Falsef(t, seen[g.Icon], "icon %q has more than one legend row", g.Icon)
		seen[g.Icon] = true
		if g.Icon == strings.TrimSpace(deadIcon) {
			for _, want := range []string{"dead", "broken", "process exited", "kill pending", "prompt not delivered", "detail line"} {
				assert.Containsf(t, g.Meaning, want, "the ○ row must name %q", want)
			}
		}
	}
}
