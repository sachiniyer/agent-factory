package overlay

import (
	"fmt"
	"strconv"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	xansi "github.com/charmbracelet/x/ansi"

	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/layout/zones"
)

// The answer overlay (#8448 PR 3) is the TUI's form for an `af ask` question
// an agent put to the human: the question, its options with their
// descriptions, one choice or a checkbox set, and — when the asker allowed it —
// a free-text "Other" line. It only collects the answer; the caller validates
// it against the question and sends it, so the overlay holds no daemon types.

// AnswerOption is one choice the question offers.
type AnswerOption struct {
	Label       string
	Description string
}

// AnswerQuestion is what the overlay shows.
type AnswerQuestion struct {
	// Asker names the session that asked, for the line under the title.
	Asker string
	// Header is the question's short chip; the title falls back to a generic
	// one when the asker gave none.
	Header     string
	Question   string
	Options    []AnswerOption
	Multi      bool
	AllowOther bool
	// Open counts the asker's open questions to the human, this one included;
	// above one, the overlay says which of them it shows.
	Open int
}

// otherLabel leads the free-text row.
const otherLabel = "Other: "

// AnswerOverlay collects one answer. Up/down move between the options and the
// Other row, space toggles a checkbox on a multi-select, typing on the Other
// row edits its text, enter submits and esc cancels.
type AnswerOverlay struct {
	q         AnswerQuestion
	cursor    int
	checks    []bool
	other     string
	errMsg    string
	submitted bool
	canceled  bool
	width     int
	maxWidth  int
	maxHeight int
	// rowLines maps a content line of the last render to the row it draws,
	// so RegisterZones lays click targets over exactly what is on screen.
	rowLines map[int]int
}

// NewAnswerOverlay opens the form on the question's first option.
func NewAnswerOverlay(q AnswerQuestion) *AnswerOverlay {
	return &AnswerOverlay{q: q, checks: make([]bool, len(q.Options)), width: 72}
}

// rowCount is the options plus the Other row when the question allows one.
func (a *AnswerOverlay) rowCount() int {
	if a.q.AllowOther {
		return len(a.q.Options) + 1
	}
	return len(a.q.Options)
}

// onOther reports whether the cursor is on the free-text row.
func (a *AnswerOverlay) onOther() bool {
	return a.q.AllowOther && a.cursor == len(a.q.Options)
}

// HandleKeyPress applies one key and reports whether the overlay closes: on
// enter (IsSubmitted) or esc/ctrl+c (canceled). On the Other row the letter
// keys type, so only the arrows move off it.
func (a *AnswerOverlay) HandleKeyPress(msg tea.KeyMsg) bool {
	switch msg.String() {
	case "up":
		a.move(-1)
		return false
	case "down":
		a.move(1)
		return false
	case "enter":
		a.submitted = true
		return true
	case "esc", "ctrl+c":
		a.canceled = true
		return true
	}
	if a.onOther() {
		if text, ok := ui.EditLine(a.other, msg); ok {
			a.other = text
			a.errMsg = ""
		}
		return false
	}
	switch msg.String() {
	case "k":
		a.move(-1)
	case "j":
		a.move(1)
	case " ", "space":
		a.Toggle(a.cursor)
	}
	return false
}

func (a *AnswerOverlay) move(delta int) {
	next := a.cursor + delta
	if next >= 0 && next < a.rowCount() {
		a.cursor = next
		a.errMsg = ""
	}
}

// Toggle moves the cursor to row idx and, on a multi-select option, flips its
// checkbox — the space key's action and a click's. A click never submits: the
// first answer stands, so only enter sends one.
func (a *AnswerOverlay) Toggle(idx int) {
	if idx < 0 || idx >= a.rowCount() {
		return
	}
	a.cursor = idx
	a.errMsg = ""
	if a.q.Multi && idx < len(a.checks) {
		a.checks[idx] = !a.checks[idx]
	}
}

// Answer is what the form says: the chosen labels and the free text. A single
// choice is the cursor's option, or the Other text when the cursor rests on
// that row; a multi-select is every checked option plus any Other text.
func (a *AnswerOverlay) Answer() (choices []string, text string) {
	text = strings.TrimSpace(a.other)
	if a.q.Multi {
		for i, checked := range a.checks {
			if checked {
				choices = append(choices, a.q.Options[i].Label)
			}
		}
		return choices, text
	}
	if a.onOther() {
		return nil, text
	}
	if a.cursor < len(a.q.Options) {
		return []string{a.q.Options[a.cursor].Label}, ""
	}
	return nil, ""
}

// Reopen keeps the form as it was after a refused submit and shows why.
func (a *AnswerOverlay) Reopen(reason string) {
	a.submitted, a.canceled = false, false
	a.errMsg = reason
}

// IsSubmitted reports whether enter closed the overlay.
func (a *AnswerOverlay) IsSubmitted() bool { return a.submitted }

// SetWidth sets the preferred outer width.
func (a *AnswerOverlay) SetWidth(width int) { a.width = width }

// SetMaxSize bounds the rendered overlay.
func (a *AnswerOverlay) SetMaxSize(width, height int) {
	a.maxWidth, a.maxHeight = width, height
}

func (a *AnswerOverlay) title() string {
	if h := strings.TrimSpace(a.q.Header); h != "" {
		return h
	}
	return "Question"
}

func (a *AnswerOverlay) subtitle() string {
	s := "From " + a.q.Asker
	if a.q.Open > 1 {
		s += " · the newest of " + strconv.Itoa(a.q.Open) + " open questions"
	}
	return s
}

// rowText is row i as drawn, minus the cursor marker.
func (a *AnswerOverlay) rowText(i int) string {
	if i >= len(a.q.Options) {
		return otherLabel + a.other
	}
	label := a.q.Options[i].Label
	if !a.q.Multi {
		return label
	}
	if a.checks[i] {
		return "[x] " + label
	}
	return "[ ] " + label
}

func (a *AnswerOverlay) hint(width int) string {
	var candidates []string
	switch {
	case a.onOther():
		candidates = []string{"type your answer · ↑/↓ select · enter answer · esc cancel", "enter answer · esc cancel"}
	case a.q.Multi:
		candidates = []string{"↑/↓ select · space toggle · enter answer · esc cancel", "space toggle · enter answer · esc cancel", "space · enter · esc cancel"}
	default:
		candidates = []string{"↑/↓ select · enter answer · esc cancel", "enter answer · esc cancel"}
	}
	for _, c := range candidates {
		if layout.Cells(c) <= width {
			return c
		}
	}
	return "esc cancel"
}

// Render draws the form. When the box is too short for everything, the
// descriptions of rows away from the cursor go first, then the question's
// tail, then rows far from the cursor behind "more" markers; the cursor's
// row with its whole label, the hint and the escape hatch stay.
func (a *AnswerOverlay) Render() string {
	t := ui.CurrentTheme()
	muted := lipgloss.NewStyle().Foreground(t.InkMuted)
	normal := lipgloss.NewStyle().Foreground(t.Ink)
	selected := lipgloss.NewStyle().Bold(true).Background(t.SurfaceRaised).Foreground(t.Ink)
	warn := lipgloss.NewStyle().Foreground(t.Attention)

	style := ui.DialogStyle()
	fit := fitOverlayContent(a.width, 0, a.maxWidth, a.maxHeight, style)
	if fit.W <= 0 {
		fit.W = max(a.width, 1)
	}
	text := overlayTextRect(fit, style)
	w := text.W

	// Fixed chrome: title, subtitle, three blanks, the hint, and the error.
	fixed := 6
	if a.errMsg != "" {
		fixed++
	}
	avail := 1 << 30
	if text.H > 0 {
		avail = text.H - fixed
	}

	descLines := func(i int, full bool) []string {
		if i >= len(a.q.Options) || strings.TrimSpace(a.q.Options[i].Description) == "" {
			return nil
		}
		d := strings.TrimSpace(a.q.Options[i].Description)
		if !full {
			return []string{truncateOverlayLine(muted.Render("    "+d), w)}
		}
		var out []string
		for _, l := range wrapOverlayLines(d, max(w-4, 1)) {
			out = append(out, muted.Render("    "+l))
		}
		return out
	}
	question := wrapOverlayLines(strings.TrimSpace(a.q.Question), w)

	rows := a.rowCount()
	// The cursor's option label wraps, so the choice enter sends can always be
	// read in full (#8525); the Other row keeps its own tail window below.
	cursorLabel := []string{a.rowText(a.cursor)}
	if a.cursor < len(a.q.Options) {
		cursorLabel = wrapOverlayLines(a.rowText(a.cursor), max(w-2, 1))
	}
	extra := len(cursorLabel) - 1
	allDesc := 0
	for i := range rows {
		allDesc += len(descLines(i, i == a.cursor))
	}
	showAll := rows+extra+allDesc+len(question) <= avail
	// When the rows themselves do not fit, they window around the cursor with
	// "more" markers, as the selection overlays do, so the hint stays on
	// screen and moving the cursor scrolls the hidden rows into view.
	start, end, above, below := 0, rows, false, false
	// cursorDesc is the cursor row's description as drawn: whole when it
	// fits, else cut to what is left after the rows and one question line.
	cursorDesc := descLines(a.cursor, true)
	if !showAll {
		if rows+extra+1 > avail {
			start, end, above, below = budgetedSelectionWindow(a.cursor, rows, avail-extra-1, 0)
		}
		shown := end - start + extra
		if above {
			shown++
		}
		if below {
			shown++
		}
		if limit := max(avail-shown-1, 0); len(cursorDesc) > limit {
			cursorDesc = cursorDesc[:limit]
			if limit > 0 {
				cursorDesc[limit-1] = truncateOverlayLine(muted.Render(xansi.Strip(cursorDesc[limit-1])+"…"), w)
			}
		}
		budget := max(avail-shown-len(cursorDesc), 1)
		if len(question) > budget {
			question = question[:budget]
			question[budget-1] = truncateOverlayLine(xansi.Strip(question[budget-1])+"…", w)
		}
	}

	lines := []string{
		truncateOverlayLine(ui.DialogTitleStyle().Render(a.title()), w),
		truncateOverlayLine(muted.Render(a.subtitle()), w),
		"",
	}
	for _, l := range question {
		lines = append(lines, normal.Render(l))
	}
	lines = append(lines, "")
	a.rowLines = map[int]int{}
	if above {
		lines = append(lines, truncateOverlayLine(muted.Render(fmt.Sprintf("  … %d more above", start)), w))
	}
	for i := start; i < end; i++ {
		a.rowLines[len(lines)] = i
		if i == a.cursor {
			item := cursorLabel[0]
			if i >= len(a.q.Options) {
				// The Other row edits at its end, so a long answer shows its
				// tail: the marker, the label, the caret and the end stay put.
				item = otherLabel + tailToFit(a.other, w-layout.Cells("▸ "+otherLabel)-1)
			}
			row := ui.SelectionMarker("▸ ") + selected.Render(item)
			if i >= len(a.q.Options) {
				row += ui.InputCaret()
			}
			lines = append(lines, truncateOverlayLine(row, w))
			for _, l := range cursorLabel[1:] {
				a.rowLines[len(lines)] = i
				lines = append(lines, truncateOverlayLine("  "+selected.Render(l), w))
			}
		} else {
			lines = append(lines, truncateOverlayLine(normal.Render("  "+a.rowText(i)), w))
		}
		switch {
		case i == a.cursor:
			lines = append(lines, cursorDesc...)
		case showAll:
			lines = append(lines, descLines(i, false)...)
		}
	}
	if below {
		lines = append(lines, truncateOverlayLine(muted.Render(fmt.Sprintf("  … %d more below", rows-end)), w))
	}
	lines = append(lines, "")
	if a.errMsg != "" {
		lines = append(lines, truncateOverlayLine(warn.Render(a.errMsg), w))
	}
	lines = append(lines, truncateOverlayLine(ui.ActionHint(a.hint(w)), w))

	style = style.Width(fit.W)
	if fit.H > 0 && len(lines) >= text.H {
		style = style.Height(fit.H)
	}
	return ui.RenderDialog(style, strings.Join(lines, "\n"))
}

// RegisterZones lays one full-width click target over each option row and the
// Other row, from the same render pass the frame draws.
func (a *AnswerOverlay) RegisterZones(reg *zones.Registry, origin layout.Point) {
	if reg == nil {
		return
	}
	rendered := a.Render()
	width := renderedWidth(rendered)
	style := ui.DialogStyle()
	top := style.GetBorderTopSize() + style.GetPaddingTop()
	for line, row := range a.rowLines {
		reg.Register(zones.OverlaySelectRow(row), layout.Rect{
			X: origin.X, Y: origin.Y + top + line, W: width, H: 1,
		})
	}
}

// tailToFit returns the end of s that fits width cells, led by … when the
// head was cut. It walks back from the end once, so a huge paste costs one
// pass over the runes it keeps, not a measure of every suffix.
func tailToFit(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if layout.Cells(s) <= width {
		return s
	}
	r := []rune(s)
	start, used := len(r), 0
	for start > 0 {
		w := xansi.StringWidth(string(r[start-1]))
		if used+w > width-1 {
			break
		}
		used += w
		start--
	}
	// Per-rune widths can undercount a joined grapheme; trim until the
	// measured tail fits. Bounded by the handful of runes a cluster spans.
	tail := "…" + string(r[start:])
	for start < len(r) && layout.Cells(tail) > width {
		start++
		tail = "…" + string(r[start:])
	}
	return tail
}
