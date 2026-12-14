package ui

import (
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-runewidth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/store"
)

// attentionUIInstance builds a live Ready instance carrying an attention
// request — the row shape that advertises the `!` verb and counts toward the
// fleet suffix (#8449).
func attentionUIInstance(t *testing.T, title string) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: t.TempDir(), Program: "test"})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Ready)
	_, err = inst.SetAttention("which file?", time.Now())
	require.NoError(t, err)
	return inst
}

// TestMenuOffersAttentionDismissOnlyOnMarkedRow pins the hint's gate to the
// mark's predicate (#8449 TP-1): `!` is advertised exactly where the row
// paints its attention mark — not on a quiet row, where the verb would
// promise a dismiss nothing needs.
func TestMenuOffersAttentionDismissOnlyOnMarkedRow(t *testing.T) {
	m := NewMenu()
	m.SetInstance(attentionUIInstance(t, "worker"))
	require.True(t, menuHasOption(m, keys.KeyDismissAttention),
		"an attention-marked row must advertise the dismiss verb")

	m.SetInstance(readyUIInstance())
	require.False(t, menuHasOption(m, keys.KeyDismissAttention),
		"a quiet row must not advertise a dismiss it has no request for")
}

// TestSidebarHeaderCountsAttentionRows pins the navigation-mode half of TP-4:
// the Sessions header carries the fleet's attention count in words — the web
// rail's "N sessions need attention" — counted from the same predicate the
// rows' marks use, so the header cannot claim a count the rail doesn't show.
func TestSidebarHeaderCountsAttentionRows(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	addTestInstance(s, attentionUIInstance(t, "asks-one"))
	addTestInstance(s, archTestInstance(t, "quiet", session.Ready))
	addTestInstance(s, attentionUIInstance(t, "asks-two"))
	s.SetSize(60, 40)

	view := stripANSI(s.View())
	assert.Contains(t, view, "Sessions (3)")
	assert.Contains(t, view, "· 2 need attention",
		"the header counts the attention-marked live rows")
}

// TestSidebarHeaderAttentionSuffixYieldsToLabel pins the degrade: the count
// lives in the cells the header label leaves — it truncates to them and never
// pushes the header past the rail's width.
func TestSidebarHeaderAttentionSuffixYieldsToLabel(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	addTestInstance(s, attentionUIInstance(t, "asks-one"))

	for _, w := range []int{18, 16, 14, 12} {
		s.SetSize(w, 40)
		for _, line := range strings.Split(stripANSI(s.View()), "\n") {
			assert.LessOrEqualf(t, runewidth.StringWidth(line), w,
				"width %d: no row may exceed the rail", w)
		}
	}
}

// TestMenuInteractiveCarriesTheFleetCount pins the interactive-mode half of
// TP-4: while keys forward into a pane the rail is hidden, so the bar carries
// the count the Sessions header otherwise owns — and stops carrying it the
// moment navigation returns.
func TestMenuInteractiveCarriesTheFleetCount(t *testing.T) {
	m := NewMenu()
	m.SetInstance(attentionUIInstance(t, "worker"))
	m.SetAttentionCount(2)
	m.SetSize(80, 1)

	m.SetInteractive(true)
	interactive := stripANSI(m.String())
	assert.Contains(t, interactive, "ctrl+] nav mode", "the escape hatch stays first")
	assert.Contains(t, interactive, "· 2 need attention",
		"interactive mode carries the fleet count on the bar")

	m.SetInteractive(false)
	nav := stripANSI(m.String())
	assert.NotContains(t, nav, "need attention",
		"navigation mode leaves the count to the Sessions header")

	m.SetInteractive(true)
	m.SetAttentionCount(0)
	assert.NotContains(t, stripANSI(m.String()), "need attention",
		"a zero count collapses back to the bare escape hatch")
}

// TestMenuInteractiveAttentionCountNeverCrowdsTheHatch pins the narrow bar:
// the count truncates inside the cells the hints leave and vanishes rather
// than push the detach hint past the width.
func TestMenuInteractiveAttentionCountNeverCrowdsTheHatch(t *testing.T) {
	m := NewMenu()
	m.SetInstance(attentionUIInstance(t, "worker"))
	m.SetInteractive(true)
	m.SetAttentionCount(12)

	for _, w := range []int{30, 24, 20, 16} {
		m.SetSize(w, 1)
		out := stripANSI(m.String())
		assert.LessOrEqualf(t, runewidth.StringWidth(out), w,
			"width %d: the bar must not overflow", w)
	}
}
