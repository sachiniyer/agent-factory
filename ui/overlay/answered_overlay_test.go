package overlay

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/layout/zones"
)

func answeredFixture() []AnsweredEntry {
	at := time.Date(2026, 12, 17, 9, 30, 0, 0, time.UTC)
	return []AnsweredEntry{
		{Summary: "Which DB?", Question: "Which database should the cache use?\nWe need one by Friday.", Choices: []string{"Postgres"}, By: "human", At: at},
		{Summary: "Name", Question: "What should the flag be called?", Text: "use --newest", By: "human", At: at.Add(-time.Hour)},
	}
}

func newAnswered(total int, entries []AnsweredEntry) *AnsweredOverlay {
	a := NewAnsweredOverlay("worker", total, entries)
	a.SetLocation(time.UTC)
	a.SetMaxSize(100, 40)
	return a
}

// Collapsed by default: one line per entry with its summary, answer, who and
// when, and no question body until the entry is expanded.
func TestAnsweredOverlayStartsCollapsed(t *testing.T) {
	out := renderedText(newAnswered(2, answeredFixture()).Render())
	for _, want := range []string{
		"Answered questions (2)", "Asked by worker · newest first",
		"Which DB? · Postgres · human · 2026-12-17 09:30",
		"Name · “use --newest” · human · 2026-12-17 08:30",
		"enter expand · esc close",
	} {
		assert.Contains(t, out, want)
	}
	assert.NotContains(t, out, "We need one by Friday.")
	assert.NotContains(t, out, "Answered by")
}

func TestAnsweredOverlayExpandsAndCollapses(t *testing.T) {
	a := newAnswered(2, answeredFixture())
	assert.False(t, a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyDown}))
	assert.False(t, a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}))
	assert.Equal(t, 1, a.Expanded())
	out := renderedText(a.Render())
	assert.Contains(t, out, "What should the flag be called?")
	assert.Contains(t, out, "Wrote: “use --newest”")
	assert.Contains(t, out, "Answered by human · 2026-12-17 08:30")
	assert.NotContains(t, out, "We need one by Friday.", "only the highlighted entry expands")

	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyUp})
	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyRight})
	assert.Equal(t, 0, a.Expanded())
	out = renderedText(a.Render())
	assert.Contains(t, out, "We need one by Friday.")
	assert.Contains(t, out, "Chose: Postgres")

	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyLeft})
	assert.Equal(t, -1, a.Expanded())
	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})
	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})
	assert.Equal(t, -1, a.Expanded(), "enter on the expanded entry collapses it")

	assert.True(t, a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEsc}))
}

// A list the daemon's limit cut says so, and the title keeps the full count.
func TestAnsweredOverlayNamesATruncatedList(t *testing.T) {
	out := renderedText(newAnswered(120, answeredFixture()).Render())
	assert.Contains(t, out, "Answered questions (120)")
	assert.Contains(t, out, "the newest 2")
}

// On a short terminal the window follows the cursor; the title and hint stay.
func TestAnsweredOverlayScrollsToTheCursor(t *testing.T) {
	var entries []AnsweredEntry
	for i := range 30 {
		entries = append(entries, AnsweredEntry{Summary: fmt.Sprintf("Question %02d", i), Question: "q", Choices: []string{"x"}, By: "human"})
	}
	a := newAnswered(30, entries)
	a.SetMaxSize(80, 16)
	for range 25 {
		a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyDown})
	}
	out := renderedText(a.Render())
	assert.Contains(t, out, "Question 25")
	assert.NotContains(t, out, "Question 00")
	assert.Contains(t, out, "Answered questions (30)")
	assert.Contains(t, out, "esc close")
	assert.LessOrEqual(t, len(strings.Split(strings.TrimRight(a.Render(), "\n"), "\n")), 16)
}

func TestAnsweredOverlayClickTogglesTheEntry(t *testing.T) {
	a := newAnswered(2, answeredFixture())
	reg := zones.NewRegistry()
	a.RegisterZones(reg, layout.Point{})
	r, ok := reg.Find(zones.OverlaySelectRow(1))
	require.True(t, ok, "entry 1 has a click target")
	hit, _, ok := reg.Resolve(r.X+1, r.Y)
	require.True(t, ok)
	idx, _ := zones.OverlaySelectIdx(hit)
	a.Toggle(idx)
	assert.Equal(t, 1, a.Cursor())
	assert.Equal(t, 1, a.Expanded())
}

// An expanded entry taller than the box scrolls (Codex on #8666): at 80x24 a
// 25-line question with a long free-text answer is readable to its last line,
// down past the end moves on to the next entry, and up scrolls back first.
func TestAnsweredOverlayScrollsATallExpandedEntry(t *testing.T) {
	at := time.Date(2026, 12, 17, 9, 30, 0, 0, time.UTC)
	var q []string
	for i := 1; i <= 25; i++ {
		q = append(q, fmt.Sprintf("Question line %d.", i))
	}
	entries := []AnsweredEntry{
		{Summary: "Tall", Question: strings.Join(q, "\n"), Text: strings.Repeat("long answer ", 30) + "END-OF-ANSWER", By: "human", At: at},
		{Summary: "Next", Question: "Short?", Choices: []string{"Postgres"}, By: "human", At: at.Add(-time.Hour)},
	}
	a := NewAnsweredOverlay("worker", 2, entries)
	a.SetLocation(time.UTC)
	a.SetWidth(60)
	a.SetMaxSize(80, 24)
	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})
	out := renderedText(a.Render())
	assert.Contains(t, out, "Question line 1.")
	assert.NotContains(t, out, "Answered by human", "the tail is below the box at first")
	assert.Contains(t, out, "↑/↓ scroll")

	for range 100 {
		if strings.Contains(renderedText(a.Render()), "Answered by human · 2026-12-17 09:30") {
			break
		}
		a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyDown})
	}
	out = renderedText(a.Render())
	assert.Contains(t, out, "END-OF-ANSWER")
	assert.Contains(t, out, "Answered by human · 2026-12-17 09:30", "scrolling reaches the entry's last line")
	assert.Equal(t, 0, a.Cursor(), "scrolling stays on the expanded entry")

	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyDown})
	a.Render()
	assert.Equal(t, 1, a.Cursor(), "down past the end moves to the next entry")

	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyUp})
	a.Render()
	assert.Equal(t, 0, a.Cursor())
	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyPgDown})
	a.Render()
	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyUp})
	a.Render()
	assert.Equal(t, 0, a.Cursor(), "up scrolls the detail back before it leaves the entry")
}
