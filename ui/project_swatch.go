package ui

import (
	"regexp"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

// projectSwatchGlyph is the mark the TUI draws beside a project's name to carry
// its colour (#8449 TP-11) — the terminal's half of the web's coloured frame
// and favicon (web/src/project_color.ts).
const projectSwatchGlyph = "■"

// projectSwatchColorPattern accepts the registry's normalized #rrggbb form
// (config.NormalizeProjectColor). Anything else draws no swatch rather than
// handing lipgloss a string it would read as an ANSI index or drop.
var projectSwatchColorPattern = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// ProjectSwatchShown reports whether a swatch for color would paint: the
// project has a valid colour and the terminal renders colour at all. Under
// NO_COLOR or TERM=dumb (termenv's Ascii profile) an uncoloured ■ would say
// nothing about which project this is, so the name stands alone instead.
func ProjectSwatchShown(color string) bool {
	if !projectSwatchColorPattern.MatchString(color) {
		return false
	}
	return lipgloss.ColorProfile() != termenv.Ascii
}

// ProjectSwatch renders "■ " in the project's colour on base's background, or ""
// when ProjectSwatchShown is false. base carries the surrounding cell's
// background so the swatch sits inside a chip or a selected row without a hole
// in it. The trailing space is the gap to the name; it is part of the swatch so a
// caller that gets "" back has no stray space to strip.
func ProjectSwatch(color string, base lipgloss.Style) string {
	if !ProjectSwatchShown(color) {
		return ""
	}
	return base.Foreground(lipgloss.Color(color)).Render(projectSwatchGlyph) + base.Render(" ")
}

// ProjectSwatchWidth is the cells ProjectSwatch takes for color: 2 when it
// paints, else 0.
func ProjectSwatchWidth(color string) int {
	if ProjectSwatchShown(color) {
		return 2
	}
	return 0
}
