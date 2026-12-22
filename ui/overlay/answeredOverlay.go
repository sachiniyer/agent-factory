package overlay

import (
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/layout/zones"
)

// The answered-questions overlay (#8448 follow-up) lists one session's
// answered `af ask` questions, newest first. It is read-only: each entry is
// one collapsed line — the question's summary, the answer, who answered and
// when — and enter expands the highlighted entry to the whole question, the
// chosen labels and free text, and who answered when. Like the answer form it
// holds no daemon types; the caller maps the views onto AnsweredEntry.

// AnsweredEntry is one answered question as the overlay shows it.
type AnsweredEntry struct {
	// Summary is the question's header chip, else its first line.
	Summary  string
	Question string
	// Choices are the chosen option labels; Text is the free-text answer.
	Choices []string
	Text    string
	// By is who answered ("human" for the operator); At is when.
	By string
	At time.Time
}

// answer is the entry's answer on one line: the labels, then the quoted text.
func (e AnsweredEntry) answer() string {
	parts := append([]string(nil), e.Choices...)
	if t := strings.Join(strings.Fields(e.Text), " "); t != "" {
		parts = append(parts, "“"+t+"”")
	}
	if len(parts) == 0 {
		return "no answer"
	}
	return strings.Join(parts, " · ")
}

// AnsweredOverlay is the list. Up/down (or k/j) move, enter or → expands the
// highlighted entry and ← or enter again collapses it, esc closes.
type AnsweredOverlay struct {
	asker     string
	total     int
	entries   []AnsweredEntry
	cursor    int
	expanded  int // index of the expanded entry; -1 when every entry is collapsed
	closed    bool
	width     int
	maxWidth  int
	maxHeight int
	loc       *time.Location
	// rowLines maps a content line of the last render to the entry it heads,
	// so RegisterZones lays click targets over exactly what is on screen.
	rowLines map[int]int
	// scroll is how many lines the expanded entry under the cursor is scrolled
	// down, for a detail taller than the box (Codex on #8666); overflow is how
	// far it can scroll, measured by the last render, and page that render's
	// body height.
	scroll   int
	overflow int
	page     int
}

// NewAnsweredOverlay opens the list on its newest entry, every entry
// collapsed. total is how many answered questions the session has, which can
// exceed len(entries) when the daemon's limit cut the list.
func NewAnsweredOverlay(asker string, total int, entries []AnsweredEntry) *AnsweredOverlay {
	return &AnsweredOverlay{
		asker: asker, total: max(total, len(entries)), entries: entries,
		expanded: -1, width: 72, loc: time.Local,
	}
}

// SetLocation sets the zone "when" is shown in (tests pin UTC).
func (a *AnsweredOverlay) SetLocation(loc *time.Location) { a.loc = loc }

// HandleKeyPress applies one key and reports whether the overlay closes.
func (a *AnsweredOverlay) HandleKeyPress(msg tea.KeyMsg) bool {
	switch msg.String() {
	case "up", "k":
		if a.scrolling() && a.scroll > 0 {
			a.scroll--
		} else {
			a.move(-1)
		}
	case "down", "j":
		if a.scrolling() && a.scroll < a.overflow {
			a.scroll++
		} else {
			a.move(1)
		}
	case "pgup":
		if a.scrolling() {
			a.scroll = max(a.scroll-max(a.page-1, 1), 0)
		}
	case "pgdown":
		if a.scrolling() {
			a.scroll = min(a.scroll+max(a.page-1, 1), a.overflow)
		}
	case "enter", " ", "space":
		a.Toggle(a.cursor)
	case "right", "l":
		if a.expanded != a.cursor {
			a.expanded, a.scroll = a.cursor, 0
		}
	case "left", "h":
		a.expanded, a.scroll = -1, 0
	case "esc", "ctrl+c", "q":
		a.closed = true
		return true
	}
	return false
}

func (a *AnsweredOverlay) move(delta int) {
	if next := a.cursor + delta; next >= 0 && next < len(a.entries) {
		a.cursor = next
		a.scroll = 0
	}
}

// scrolling reports whether the cursor's entry is expanded and taller than
// the box, so up/down scroll its detail before they move between entries.
func (a *AnsweredOverlay) scrolling() bool {
	return a.expanded == a.cursor && a.overflow > 0
}

// Toggle moves the cursor to entry idx and expands it, or collapses it when it
// is already the expanded one — enter's action and a click's.
func (a *AnsweredOverlay) Toggle(idx int) {
	if idx < 0 || idx >= len(a.entries) {
		return
	}
	a.cursor = idx
	a.scroll = 0
	if a.expanded == idx {
		a.expanded = -1
	} else {
		a.expanded = idx
	}
}

// Cursor is the highlighted entry; Expanded the expanded one, or -1.
func (a *AnsweredOverlay) Cursor() int   { return a.cursor }
func (a *AnsweredOverlay) Expanded() int { return a.expanded }

// SetWidth sets the preferred outer width.
func (a *AnsweredOverlay) SetWidth(width int) { a.width = width }

// SetMaxSize bounds the rendered overlay.
func (a *AnsweredOverlay) SetMaxSize(width, height int) {
	a.maxWidth, a.maxHeight = width, height
}

// Title is the overlay's heading, "Answered questions (N)".
func (a *AnsweredOverlay) Title() string {
	return "Answered questions (" + strconv.Itoa(a.total) + ")"
}

func (a *AnsweredOverlay) subtitle() string {
	s := "Asked by " + a.asker + " · newest first"
	if a.total > len(a.entries) {
		s += " · the newest " + strconv.Itoa(len(a.entries))
	}
	return s
}

func (a *AnsweredOverlay) when(t time.Time) string {
	if t.IsZero() {
		return "unknown time"
	}
	loc := a.loc
	if loc == nil {
		loc = time.Local
	}
	return t.In(loc).Format("2006-01-02 15:04")
}

// collapsed is entry i's one line, minus the cursor marker.
func (a *AnsweredOverlay) collapsed(i int) string {
	e := a.entries[i]
	return e.Summary + " · " + e.answer() + " · " + e.By + " · " + a.when(e.At)
}

// detail is entry i's expanded body, wrapped to w and indented.
func (a *AnsweredOverlay) detail(i, w int) []string {
	e := a.entries[i]
	const indent = "    "
	inner := max(w-len(indent), 1)
	var out []string
	for _, l := range wrapOverlayLines(strings.TrimSpace(e.Question), inner) {
		out = append(out, indent+l)
	}
	if len(e.Choices) > 0 {
		out = append(out, wrapPrefixed(indent+"Chose: ", strings.Join(e.Choices, " · "), w)...)
	}
	if t := strings.TrimSpace(e.Text); t != "" {
		out = append(out, wrapPrefixed(indent+"Wrote: ", "“"+t+"”", w)...)
	}
	out = append(out, truncateOverlayLine(indent+"Answered by "+e.By+" · "+a.when(e.At), w))
	return out
}

// wrapPrefixed wraps s under a leading label, continuing at the label's
// indent.
func wrapPrefixed(prefix, s string, w int) []string {
	pad := strings.Repeat(" ", layout.Cells(prefix))
	var out []string
	for i, l := range wrapOverlayLines(s, max(w-layout.Cells(prefix), 1)) {
		if i == 0 {
			out = append(out, prefix+l)
		} else {
			out = append(out, pad+l)
		}
	}
	return out
}

func (a *AnsweredOverlay) hint(width int) string {
	verb := "expand"
	if a.expanded == a.cursor {
		verb = "collapse"
	}
	move := "↑/↓ select"
	if a.scrolling() {
		move = "↑/↓ scroll"
	}
	for _, c := range []string{
		move + " · enter " + verb + " · esc close",
		"enter " + verb + " · esc close",
	} {
		if layout.Cells(c) <= width {
			return c
		}
	}
	return "esc close"
}

// Render draws the list. When the box is too short, the window of lines
// slides to keep the highlighted entry (and as much of its expansion as fits)
// on screen; the title, the hint and the escape hatch always stay.
func (a *AnsweredOverlay) Render() string {
	t := ui.CurrentTheme()
	muted := lipgloss.NewStyle().Foreground(t.InkMuted)
	normal := lipgloss.NewStyle().Foreground(t.Ink)
	selected := lipgloss.NewStyle().Bold(true).Background(t.SurfaceRaised).Foreground(t.Ink)

	style := ui.DialogStyle()
	fit := fitOverlayContent(a.width, 0, a.maxWidth, a.maxHeight, style)
	if fit.W <= 0 {
		fit.W = max(a.width, 1)
	}
	text := overlayTextRect(fit, style)
	w := text.W

	// The body: one line per entry, plus the expanded entry's detail. heads
	// maps a body line to the entry it heads.
	var body []string
	heads := map[int]int{}
	cursorTop, cursorBottom := 0, 0
	for i := range a.entries {
		if i == a.cursor {
			cursorTop = len(body)
		}
		heads[len(body)] = i
		item := a.collapsed(i)
		if i == a.cursor {
			body = append(body, truncateOverlayLine(ui.SelectionMarker("▸ ")+selected.Render(item), w))
		} else {
			body = append(body, truncateOverlayLine(normal.Render("  "+item), w))
		}
		if i == a.expanded {
			for _, l := range a.detail(i, w) {
				body = append(body, muted.Render(l))
			}
		}
		if i == a.cursor {
			cursorBottom = len(body)
		}
	}

	// Fixed chrome: title, subtitle, two blanks and the hint.
	const fixed = 5
	avail := len(body)
	if text.H > 0 {
		avail = max(text.H-fixed, 1)
	}
	start := 0
	a.page, a.overflow = avail, 0
	if a.expanded == a.cursor {
		a.overflow = max(cursorBottom-cursorTop-avail, 0)
	}
	a.scroll = min(max(a.scroll, 0), a.overflow)
	if len(body) > avail {
		// The smallest start that shows the cursor entry whole, but never past
		// its head. A detail taller than the box starts at its head and scrolls
		// down by a.scroll, so all of it can be read.
		start = max(min(cursorBottom-avail, cursorTop), 0)
		if a.overflow > 0 {
			start = cursorTop + a.scroll
		}
	}
	end := min(start+avail, len(body))

	lines := []string{
		truncateOverlayLine(ui.DialogTitleStyle().Render(a.Title()), w),
		truncateOverlayLine(muted.Render(a.subtitle()), w),
		"",
	}
	a.rowLines = map[int]int{}
	for i := start; i < end; i++ {
		if idx, ok := heads[i]; ok {
			a.rowLines[len(lines)] = idx
		}
		lines = append(lines, body[i])
	}
	lines = append(lines, "", truncateOverlayLine(ui.ActionHint(a.hint(w)), w))

	style = style.Width(fit.W)
	if fit.H > 0 && len(lines) >= text.H {
		style = style.Height(fit.H)
	}
	return ui.RenderDialog(style, strings.Join(lines, "\n"))
}

// RegisterZones lays one full-width click target over each entry's head line,
// from the same render pass the frame draws.
func (a *AnsweredOverlay) RegisterZones(reg *zones.Registry, origin layout.Point) {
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
