package overlay

import (
	"strings"
	"testing"

	"github.com/muesli/termenv"
	"github.com/stretchr/testify/assert"
)

// TestProjectPickerRowCarriesSwatch pins the picker half of #8449 TP-11: a
// coloured project's row reads "■ name (N)", selected or not, and a project
// without a colour reads as it always did.
func TestProjectPickerRowCarriesSwatch(t *testing.T) {
	forceProfile(t, termenv.TrueColor)

	p := NewProjectPickerOverlay([]Project{
		{Name: "agent-factory", Root: "/repo/agent-factory", SessionCount: 2, Color: "#2f5fd8"},
		{Name: "notes", Root: "/repo/notes", SessionCount: 1, Color: "#d83f2f"},
		{Name: "plain", Root: "/repo/plain"},
	}, "/repo/agent-factory")
	p.SetMaxSize(80, 24)

	out := p.Render()
	text := renderedText(out)
	assert.Contains(t, text, "■ agent-factory (2)")
	assert.Contains(t, text, "■ notes (1)")
	assert.NotContains(t, text, "■ plain")
	assert.Contains(t, text, "plain (0)")
	assert.Contains(t, out, "38;2;47;95;216", "the selected row's swatch is in its colour")
	assert.Contains(t, out, "38;2;216;63;47", "an unselected row's swatch is in its colour")
}

// TestProjectPickerSwatchAbsentUnderNoColor: under NO_COLOR the picker draws
// names only.
func TestProjectPickerSwatchAbsentUnderNoColor(t *testing.T) {
	forceProfile(t, termenv.Ascii)

	p := NewProjectPickerOverlay([]Project{
		{Name: "agent-factory", Root: "/repo/agent-factory", Color: "#2f5fd8"},
	}, "/repo/agent-factory")
	p.SetMaxSize(80, 24)
	assert.False(t, strings.Contains(p.Render(), "■"))
}

// TestMergeGraftCarriesProjectColour: when a degraded read's preserved
// registry row is grafted onto a fresh session row, the registration's colour
// travels with its identity rather than being lost on the graft.
func TestMergeGraftCarriesProjectColour(t *testing.T) {
	old := []Project{{RepoID: "r1", Name: "repo", Root: "/repo", RegistryID: "prj_1", RegistryRoot: "/repo", Color: "#2f5fd8"}}
	fresh := []Project{{RepoID: "r1", Name: "repo", Root: "/repo", SessionCount: 2}}
	merged := MergePreservingSessionRows(old, fresh, true)
	var got *Project
	for i := range merged {
		if merged[i].RepoID == "r1" {
			got = &merged[i]
		}
	}
	if assert.NotNil(t, got) {
		assert.Equal(t, "prj_1", got.RegistryID)
		assert.Equal(t, "#2f5fd8", got.Color)
	}
}
