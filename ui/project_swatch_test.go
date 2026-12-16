package ui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"
	"github.com/muesli/termenv"
	"github.com/stretchr/testify/assert"

	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/store"
)

// TestProjectSwatchPaintsInTheProjectColour pins #8449 TP-11's glyph: a ■ in
// the registry colour (truecolor 47;95;216 for #2f5fd8) followed by the one-cell
// gap to the name.
func TestProjectSwatchPaintsInTheProjectColour(t *testing.T) {
	forceProfile(t, termenv.TrueColor)

	out := ProjectSwatch("#2f5fd8", lipgloss.NewStyle())
	assert.Equal(t, "■ ", stripANSI(out))
	assert.Contains(t, out, "38;2;47;95;216", "the swatch is painted in the project's colour")
	assert.Equal(t, 2, ProjectSwatchWidth("#2f5fd8"))
}

// TestProjectSwatchAbsentWithoutColour: no colour, or a value that is not the
// registry's #rrggbb form, draws nothing — not an uncoloured square, which
// would say nothing about the project and shift every name by two cells.
func TestProjectSwatchAbsentWithoutColour(t *testing.T) {
	forceProfile(t, termenv.TrueColor)

	for _, c := range []string{"", "red", "#abc", "2f5fd8", "#2f5fd8 ", "#zzzzzz"} {
		assert.Emptyf(t, ProjectSwatch(c, lipgloss.NewStyle()), "colour %q", c)
		assert.Zerof(t, ProjectSwatchWidth(c), "colour %q", c)
	}
}

// TestProjectSwatchAbsentUnderNoColor: under NO_COLOR / TERM=dumb termenv
// renders no colour at all, so the swatch would be a bare ■ — dropped instead.
func TestProjectSwatchAbsentUnderNoColor(t *testing.T) {
	forceProfile(t, termenv.Ascii)

	assert.Empty(t, ProjectSwatch("#2f5fd8", lipgloss.NewStyle()))
	assert.Zero(t, ProjectSwatchWidth("#2f5fd8"))
}

// TestSidebarTitleChipCarriesProjectSwatch: the rail title chip reads
// " ■ name " with a colour set, and stays " name " without one.
func TestSidebarTitleChipCarriesProjectSwatch(t *testing.T) {
	forceProfile(t, termenv.TrueColor)

	s := NewSidebar(store.NewProjection())
	s.SetSize(40, 20)
	s.SetProjectName("agent-factory")

	plain := stripANSI(s.View())
	assert.Contains(t, plain, " agent-factory ")
	assert.NotContains(t, plain, "■", "no colour, no swatch")

	s.SetProjectColor("#2f5fd8")
	out := s.View()
	assert.Contains(t, stripANSI(out), " ■ agent-factory ")
	assert.Contains(t, out, "38;2;47;95;216")

	// The "Agent Factory" fallback names no project, so it never wears one.
	s.SetProjectName("")
	assert.NotContains(t, stripANSI(s.View()), "■")
}

// TestSidebarTitleChipSwatchFitsNarrowRails: the swatch never pushes the chip
// past the rail, and it is shed before it could stand alone with no name.
func TestSidebarTitleChipSwatchFitsNarrowRails(t *testing.T) {
	forceProfile(t, termenv.TrueColor)

	s := NewSidebar(store.NewProjection())
	s.SetProjectName("a-rather-long-project-name")
	s.SetProjectColor("#2f5fd8")
	for _, w := range []int{30, 22, 12, 6, 4, 3, 2} {
		s.SetSize(w, 20)
		lines := strings.Split(stripANSI(s.View()), "\n")
		for _, line := range lines {
			assert.LessOrEqualf(t, runewidth.StringWidth(line), w, "width %d: %q", w, line)
		}
		title := lines[1]
		if strings.Contains(title, "■") {
			assert.Regexpf(t, `■ \S`, title, "width %d: the swatch always has a name beside it", w)
		}
	}
}

// TestProjectsPaneRowCarriesSwatch: the Projects section draws the swatch
// between the marker and the name, on plain and selected rows alike, and none
// for a project without a colour.
func TestProjectsPaneRowCarriesSwatch(t *testing.T) {
	forceProfile(t, termenv.TrueColor)

	rows := testProjectRows()
	rows[1].Color = "#2f5fd8"
	p := newTestProjects(rows)
	p.SetRect(layout.Rect{W: 30, H: 8})

	out := stripANSI(p.String())
	assert.Contains(t, out, "■ website (1)")
	assert.NotContains(t, out, "■ agent-factory")
	assert.NotContains(t, out, "■ infra")

	// Selected row keeps it too.
	sel := p.projectRow(rows[1], true)
	assert.Contains(t, stripANSI(sel), "■ website (1)")
	assert.Contains(t, sel, "38;2;47;95;216")
}

// TestProjectsPaneRowSwatchFitsWidth: every row stays within the rect, and a
// rect too narrow for name and swatch keeps the name.
func TestProjectsPaneRowSwatchFitsWidth(t *testing.T) {
	forceProfile(t, termenv.TrueColor)

	rows := []SidebarProject{{Name: "website", Root: "/r/w", SessionCount: 1, Color: "#2f5fd8"}}
	for _, w := range []int{22, 10, 7, 6, 5} {
		p := newTestProjects(rows)
		p.SetRect(layout.Rect{W: w, H: 6})
		for _, line := range strings.Split(stripANSI(p.String()), "\n") {
			assert.LessOrEqualf(t, runewidth.StringWidth(line), w, "width %d: %q", w, line)
		}
	}
	p := newTestProjects(rows)
	p.SetRect(layout.Rect{W: 7, H: 6})
	assert.NotContains(t, stripANSI(p.projectRow(rows[0], false)), "■",
		"a 7-cell row spends its cells on the name, not the swatch")
}
