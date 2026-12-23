package overlay

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/layout/zones"
)

func answerQuestionFixture(multi, other bool) AnswerQuestion {
	return AnswerQuestion{
		Asker: "worker", Header: "Which DB?", Question: "Which database should the cache use?",
		Options: []AnswerOption{
			{Label: "Postgres", Description: "the one we already run"},
			{Label: "SQLite"},
			{Label: "Redis", Description: "fast, but another service"},
		},
		Multi: multi, AllowOther: other, Open: 1,
	}
}

func newAnswerOverlay(q AnswerQuestion) *AnswerOverlay {
	a := NewAnswerOverlay(q)
	a.SetMaxSize(100, 40)
	return a
}

func runes(s string) tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)} }

// TestAnswerOverlayRendersQuestionOptionsAndOther pins the form's content: the
// header as title, the asker, the question, every option with its
// description, and the Other line only when the asker allowed free text.
func TestAnswerOverlayRendersQuestionOptionsAndOther(t *testing.T) {
	out := renderedText(newAnswerOverlay(answerQuestionFixture(false, true)).Render())
	for _, want := range []string{
		"Which DB?", "From worker", "Which database should the cache use?",
		"Postgres", "the one we already run", "SQLite", "Redis", "fast, but another service",
		"Other: ", "enter answer · esc cancel",
	} {
		assert.Contains(t, out, want)
	}
	assert.NotContains(t, out, "[ ]", "a single-choice question draws no checkboxes")

	closed := renderedText(newAnswerOverlay(answerQuestionFixture(false, false)).Render())
	assert.NotContains(t, closed, "Other:", "no Other line without allow_other")

	many := answerQuestionFixture(false, false)
	many.Header, many.Open = "", 3
	text := renderedText(newAnswerOverlay(many).Render())
	assert.Contains(t, text, "Question", "the title falls back when the asker gave no header")
	assert.Contains(t, text, "the newest of 3 open questions")
}

// TestAnswerOverlaySingleChoiceIsTheCursorRow pins single select: enter sends
// the option under the cursor, and nothing else.
func TestAnswerOverlaySingleChoiceIsTheCursorRow(t *testing.T) {
	a := newAnswerOverlay(answerQuestionFixture(false, true))
	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyDown})
	a.HandleKeyPress(runes("j"))
	assert.False(t, a.HandleKeyPress(tea.KeyMsg{Type: tea.KeySpace}), "space does not close a single-choice form")
	require.True(t, a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}))
	assert.True(t, a.IsSubmitted())
	choices, text := a.Answer()
	assert.Equal(t, []string{"Redis"}, choices)
	assert.Empty(t, text)
}

// TestAnswerOverlayOtherRowTypes pins the free-text row: letters type there —
// j and k included — instead of moving, backspace edits, and the answer is
// the text alone on a single-choice question.
func TestAnswerOverlayOtherRowTypes(t *testing.T) {
	a := newAnswerOverlay(answerQuestionFixture(false, true))
	for range 3 {
		a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyDown})
	}
	a.HandleKeyPress(runes("use jk"))
	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeySpace})
	a.HandleKeyPress(runes("x"))
	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyBackspace})
	a.HandleKeyPress(runes("Mongo"))
	assert.Contains(t, renderedText(a.Render()), "Other: use jk Mongo")
	require.True(t, a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}))
	choices, text := a.Answer()
	assert.Nil(t, choices)
	assert.Equal(t, "use jk Mongo", text)

	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyUp})
	choices, text = a.Answer()
	assert.Equal(t, []string{"Redis"}, choices, "moving off the Other row picks the option again")
	assert.Empty(t, text)
}

// TestAnswerOverlayMultiSelect pins the checkbox mode: space toggles the
// cursor's option, the answer is every checked label in order plus any Other
// text, and a click toggles without submitting.
func TestAnswerOverlayMultiSelect(t *testing.T) {
	a := newAnswerOverlay(answerQuestionFixture(true, true))
	assert.Contains(t, renderedText(a.Render()), "[ ] Postgres")
	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeySpace})
	a.Toggle(2)
	assert.Contains(t, renderedText(a.Render()), "[x] Redis")
	assert.False(t, a.IsSubmitted(), "a click never submits")
	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyDown})
	a.HandleKeyPress(runes("also memcached"))
	require.True(t, a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}))
	choices, text := a.Answer()
	assert.Equal(t, []string{"Postgres", "Redis"}, choices)
	assert.Equal(t, "also memcached", text)
}

// TestAnswerOverlayEscCancels pins that esc closes the form without a submit.
func TestAnswerOverlayEscCancels(t *testing.T) {
	a := newAnswerOverlay(answerQuestionFixture(false, true))
	require.True(t, a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEsc}))
	assert.False(t, a.IsSubmitted())
}

// TestAnswerOverlayReopenShowsWhy pins a refused submit: the form keeps its
// state, is no longer submitted, and says why until the user moves on.
func TestAnswerOverlayReopenShowsWhy(t *testing.T) {
	a := newAnswerOverlay(answerQuestionFixture(true, false))
	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})
	a.Reopen("Check at least one option with space.")
	assert.False(t, a.IsSubmitted())
	assert.Contains(t, renderedText(a.Render()), "Check at least one option with space.")
	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyDown})
	assert.NotContains(t, renderedText(a.Render()), "Check at least one option")
}

// TestAnswerOverlayShortBoxKeepsRowsAndHint pins the squeeze: a long question
// in a short terminal gives up its tail and the other rows' descriptions,
// never an option row or the escape hatch.
func TestAnswerOverlayShortBoxKeepsRowsAndHint(t *testing.T) {
	q := answerQuestionFixture(false, true)
	q.Question = strings.Repeat("a long question line that wraps ", 30)
	a := NewAnswerOverlay(q)
	a.SetMaxSize(70, 18)
	out := renderedText(a.Render())
	assert.LessOrEqual(t, len(strings.Split(out, "\n")), 18)
	for _, want := range []string{"Postgres", "SQLite", "Redis", "Other: ", "esc cancel", "…"} {
		assert.Contains(t, out, want)
	}
	assert.Contains(t, out, "the one we already run", "the cursor's description stays")
	assert.NotContains(t, out, "fast, but another service", "other rows' descriptions go first")
}

// TestAnswerOverlayZonesCoverEveryRow pins the click targets: each option and
// the Other row register a zone, on the line that draws them.
func TestAnswerOverlayZonesCoverEveryRow(t *testing.T) {
	a := newAnswerOverlay(answerQuestionFixture(false, true))
	reg := zones.NewRegistry()
	a.RegisterZones(reg, layout.Point{X: 3, Y: 5})
	lines := strings.Split(renderedText(a.Render()), "\n")
	for i, label := range []string{"Postgres", "SQLite", "Redis", "Other: "} {
		r, ok := reg.Find(zones.OverlaySelectRow(i))
		require.True(t, ok, "row %d must register a click zone", i)
		assert.Contains(t, lines[r.Y-5], label, "row %d's zone sits on its own line", i)
	}
}

// TestAnswerOverlayLongCursorDescriptionFits pins the worst valid question on
// an 80x24 terminal: eight options, an Other line and a 300-character
// description under the cursor. The description gives way to the rows and
// the hint, so the form never outgrows the screen.
func TestAnswerOverlayLongCursorDescriptionFits(t *testing.T) {
	q := AnswerQuestion{Asker: "worker", Question: "Pick one", AllowOther: true}
	for i := range 8 {
		q.Options = append(q.Options, AnswerOption{Label: "option " + string(rune('a'+i))})
	}
	q.Options[0].Description = strings.Repeat("long description ", 18)[:300]
	a := NewAnswerOverlay(q)
	a.SetWidth(48)
	a.SetMaxSize(80, 24)
	out := renderedText(a.Render())
	assert.LessOrEqual(t, len(strings.Split(out, "\n")), 24)
	for _, want := range []string{"option a", "option h", "Other: ", "esc cancel"} {
		assert.Contains(t, out, want)
	}
}

// TestAnswerOverlayOtherShowsTheEditedEnd pins a long Other answer: the row
// shows the answer's tail, where typing and backspace act, not its head.
func TestAnswerOverlayOtherShowsTheEditedEnd(t *testing.T) {
	a := NewAnswerOverlay(answerQuestionFixture(false, true))
	a.SetWidth(48)
	a.SetMaxSize(80, 24)
	for range 3 {
		a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyDown})
	}
	a.HandleKeyPress(runes(strings.Repeat("start ", 20) + "the very end"))
	out := renderedText(a.Render())
	assert.Contains(t, out, "the very end")
	assert.Contains(t, out, "Other: …")
	assert.NotContains(t, out, "Other: start")
}

// TestTailToFitIsLinear pins the Other row on a huge paste: the visible tail
// is found in one pass, so a 50,000-character answer still renders at once.
func TestTailToFitIsLinear(t *testing.T) {
	assert.Equal(t, "abc", tailToFit("abc", 5))
	assert.Equal(t, "…cde", tailToFit("abcde", 4))
	assert.Equal(t, "…界", tailToFit("世界", 3))
	assert.Equal(t, "", tailToFit("abc", 0))

	a := NewAnswerOverlay(answerQuestionFixture(false, true))
	a.SetMaxSize(80, 24)
	for range 3 {
		a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyDown})
	}
	for _, n := range []int{2000, 50000} {
		a.other = ""
		a.HandleKeyPress(runes(strings.Repeat("x", n-3) + "end"))
		start := time.Now()
		out := renderedText(a.Render())
		assert.Less(t, time.Since(start), 500*time.Millisecond, "a %d-character paste renders at once", n)
		assert.Contains(t, out, "xend")
		assert.Contains(t, out, "Other: …")
	}
}

// eightOptionQuestion is the tallest valid form: eight options plus Other.
func eightOptionQuestion() AnswerQuestion {
	q := AnswerQuestion{Asker: "worker", Header: "Pick", Question: "Which one?", AllowOther: true, Open: 1}
	for i := range 8 {
		q.Options = append(q.Options, AnswerOption{Label: "option-" + string(rune('a'+i))})
	}
	return q
}

// TestAnswerOverlayWindowsRowsOnAShortTerminal is #8525's first half: on an
// 80x14 terminal eight options and Other cannot all fit, so the rows window
// around the cursor behind "more" markers, the hint stays, moving the cursor
// scrolls the hidden rows in, and the click zones cover only drawn rows.
func TestAnswerOverlayWindowsRowsOnAShortTerminal(t *testing.T) {
	a := NewAnswerOverlay(eightOptionQuestion())
	a.SetMaxSize(80, 14)
	check := func(stage string) []string {
		lines := strings.Split(renderedText(a.Render()), "\n")
		assert.LessOrEqual(t, len(lines), 14, "%s: the form fits the terminal", stage)
		assert.Contains(t, strings.Join(lines, "\n"), "esc cancel", "%s: the hint stays on screen", stage)
		reg := zones.NewRegistry()
		a.RegisterZones(reg, layout.Point{})
		for row := range a.rowCount() {
			r, ok := reg.Find(zones.OverlaySelectRow(row))
			if !ok {
				continue
			}
			assert.Contains(t, lines[r.Y], a.rowText(row), "%s: row %d's zone sits on its own line", stage, row)
		}
		_, drawn := reg.Find(zones.OverlaySelectRow(a.cursor))
		assert.True(t, drawn, "%s: the cursor's row is drawn", stage)
		return lines
	}
	out := strings.Join(check("top"), "\n")
	assert.Contains(t, out, "more below")
	assert.NotContains(t, out, "more above")
	assert.NotContains(t, out, "Other: ")

	for range 8 {
		a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyDown})
	}
	out = strings.Join(check("bottom"), "\n")
	assert.Contains(t, out, "▸ Other: ", "moving the cursor scrolls the last row into view")
	assert.Contains(t, out, "more above")
	assert.NotContains(t, out, "more below")
}

// TestAnswerOverlayShowsTheCursorLabelInFull is #8525's second half: labels
// may be 80 runes, wider than an 80-column form, and two that differ only at
// the end rendered alike. The cursor's label wraps, so the choice enter sends
// can be read whole.
func TestAnswerOverlayShowsTheCursorLabelInFull(t *testing.T) {
	head := strings.Repeat("use the shared staging cluster ", 3)[:74]
	q := AnswerQuestion{Asker: "worker", Question: "Where?", Open: 1, Options: []AnswerOption{
		{Label: head + "-east"}, {Label: head + "-west"},
	}}
	a := NewAnswerOverlay(q)
	a.SetMaxSize(80, 24)
	words := func() string {
		return strings.Join(strings.Fields(strings.ReplaceAll(renderedText(a.Render()), "│", " ")), " ")
	}
	flat := words()
	assert.Contains(t, flat, strings.Join(strings.Fields(head+"-east"), " "), "the cursor's whole label is on screen")
	a.HandleKeyPress(tea.KeyMsg{Type: tea.KeyDown})
	flat = words()
	assert.Contains(t, flat, strings.Join(strings.Fields(head+"-west"), " "), "and the next one's, once the cursor moves")
}
