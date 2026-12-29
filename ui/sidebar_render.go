package ui

import (
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/tree"

	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"
)

// String renders the sidebar. The item list is windowed around the selection
// (#787): lipgloss.Place pads short content but never truncates, so rendering
// every row would overflow the allocation once enough instances exist and push
// the menu/error box below the fold. A blind clamp (the #700 fix for the
// content pane) would be wrong here because the selected row can sit below the
// fold while navigating — instead the rendered slice scrolls so the selection
// is always visible, with "▲/▼ N more" rows marking hidden items.
// chromeLines is the fixed chrome above the sidebar's item list: one leading
// blank line plus the title row. Shared by String()'s window budget and the
// zone registration's y origin so the two can't drift.
const chromeLines = 2

func (s *Sidebar) String() string {
	s.syncFromStore()

	rows, heights, totalLines := s.measureVisibleRows()
	start, end, hiddenAbove, hiddenBelow := s.fitRenderedWindow(heights, totalLines)

	s.registerZones(heights, start, end, hiddenAbove > 0)

	var b strings.Builder
	b.WriteString("\n")

	// Title bar. Clamp the chip width to the allocation and truncate the text
	// to the chip: lipgloss.Place pads but never clips, so at ultra-narrow
	// widths the 15-cell " Agent Factory " (or the padded chip itself) would
	// otherwise push the row past s.width — the same #646 overflow class the
	// section headers hit. The chip doubles as the tree's focus-ring indicator:
	// underline disappears when focus is elsewhere.
	titleWidth := s.contentWidth() + 2
	if s.width > 0 && titleWidth > s.width {
		titleWidth = s.width
	}
	titleChip := mainTitle
	if !s.focused {
		titleChip = blurredTitle
	}
	b.WriteString(lipgloss.Place(
		titleWidth, 1, lipgloss.Left, lipgloss.Bottom,
		s.renderTitleChip(titleChip, titleWidth)))

	if hiddenAbove > 0 {
		b.WriteString("\n")
		b.WriteString(s.renderWindowIndicator("▲", hiddenAbove))
	}
	for i := start; i < end; i++ {
		b.WriteString("\n")
		b.WriteString(rows[i])
	}
	if hiddenBelow > 0 {
		b.WriteString("\n")
		b.WriteString(s.renderWindowIndicator("▼", hiddenBelow))
	}

	// Size to the exact allocation with the shared helper: it pads AND truncates
	// in both dimensions, which is what this needs — fitWindow force-includes the
	// first windowed row even when it alone exceeds the height budget (e.g. a tall
	// PR row at a tiny height), and rare row shapes (double-digit index prefixes at
	// ultra-narrow widths) can still exceed the width after the per-row truncation
	// (#646/#700 class).
	//
	// It used to run lipgloss.Place first and clamp after. Place pads but never
	// truncates, so it was doing only the half the clamp already does — and doing
	// it in lipgloss's measure, which puts back the cells the clamp deliberately
	// withholds from a row whose width cannot be trusted (#3614). One pass, one
	// measure.
	if s.width > 0 && s.height > 0 {
		return layout.ClampToRect(b.String(), layout.Rect{W: s.width, H: s.height})
	}
	out := lipgloss.Place(s.width, s.height, lipgloss.Left, lipgloss.Top, b.String())
	if s.height > 0 {
		if lines := strings.Split(out, "\n"); len(lines) > s.height {
			out = strings.Join(lines[:s.height], "\n")
		}
	}
	return out
}

// measureVisibleRows renders every row that can enter the viewport, returning
// the styled strings, their line heights, and the list's total line count.
// Every row occupies at least one line, so rows beyond the later of the
// selection/current scroll start plus a whole viewport cannot be reached by
// fitWindow — that suffix gets a one-line lower bound instead of styling
// thousands of invisible rows. Rows before/around selection retain exact
// heights and existing scrolling.
func (s *Sidebar) measureVisibleRows() (rows []string, heights []int, totalLines int) {
	lastMeasured := len(s.visibleItems) - 1
	if s.height > chromeLines {
		lastMeasured = max(s.scrollOffset, s.selectedIdx) + s.height - chromeLines
	}
	rows = make([]string, len(s.visibleItems))
	heights = make([]int, len(s.visibleItems))
	for i, item := range s.visibleItems {
		if i > lastMeasured {
			heights[i] = 1
			totalLines++
			continue
		}
		isSelected := i == s.selectedIdx
		switch {
		case item.IsHeader:
			rows[i] = s.renderHeader(item.Kind, isSelected)
		case item.Kind == SectionInstances && item.IsTab:
			rows[i] = s.renderTabRow(item, isSelected)
		default:
			// An instance row — live (SectionInstances) or archived (SectionArchived,
			// flat #1028). Both index GetInstances() by ItemIndex.
			rows[i] = s.renderInstance(item.ItemIndex, isSelected, item.Tree)
		}
		heights[i] = lipgloss.Height(rows[i])
		totalLines += heights[i]
	}
	return rows, heights, totalLines
}

// fitRenderedWindow computes which visibleItems indices the CURRENT list puts
// on screen — scrolling minimally so the selection stays visible — and records
// the result as renderedStart/renderedEnd. String() calls it each frame;
// ensureRenderedWindow calls it lazily between a rebuild and the next frame so
// the bounds never describe a list that has already been replaced (#4755
// review): the window is the only place a ▾ marker exists, so it is what
// scopes the resting-binding fallback.
func (s *Sidebar) fitRenderedWindow(heights []int, totalLines int) (start, end, hiddenAbove, hiddenBelow int) {
	avail := s.height - chromeLines
	start, end = 0, len(s.visibleItems)
	if s.height > 0 && totalLines > avail {
		s.scrollToSelection(heights, avail)
		start = s.scrollOffset
		end, _, _ = fitWindow(heights, start, avail)
		hiddenAbove = start
		hiddenBelow = len(s.visibleItems) - end
	} else {
		s.scrollOffset = 0
	}
	s.renderedStart, s.renderedEnd, s.hasRendered = start, end, true
	return start, end, hiddenAbove, hiddenBelow
}

// ensureRenderedWindow refits the rendered row window when a rebuild has
// replaced the list since the last paint — a key update lands in that gap
// before String() runs, and resolving row verbs off the stale bounds would
// let the footer advertise (or dispatch to) a row that is not on screen
// (#4755 review). One measurement per stale window; the paint reuses it via
// String()'s own fit.
func (s *Sidebar) ensureRenderedWindow() {
	if s.hasRendered {
		return
	}
	_, heights, totalLines := s.measureVisibleRows()
	s.fitRenderedWindow(heights, totalLines)
}

// scrollToSelection clamps scrollOffset and moves it minimally so the selected
// row is fully inside the rendered window. For tab rows, the parent instance
// title is treated as the top anchor when it fits, preserving the rendered
// group header even though vertical nav stops on tabs only. Only called when
// the list overflows the allocation.
func (s *Sidebar) scrollToSelection(heights []int, avail int) {
	n := len(heights)
	if s.scrollOffset > n-1 {
		s.scrollOffset = n - 1
	}
	if s.scrollOffset < 0 {
		s.scrollOffset = 0
	}
	anchor := s.scrollAnchorIndex()
	if anchor < s.scrollOffset {
		s.scrollOffset = anchor
	}
	for s.scrollOffset < s.selectedIdx {
		end, _, _ := fitWindow(heights, s.scrollOffset, avail)
		if s.selectedIdx < end {
			break
		}
		s.scrollOffset++
	}
	// Fill from the bottom: when the tail of the list fits starting one row
	// earlier (items were removed or the selection sits at the end), scroll
	// up to use the slack rather than render dead space below the last item.
	for s.scrollOffset > 0 {
		if end, _, _ := fitWindow(heights, s.scrollOffset-1, avail); end < n {
			break
		}
		s.scrollOffset--
	}
}

func (s *Sidebar) scrollAnchorIndex() int {
	if s.selectedIdx < 0 || s.selectedIdx >= len(s.visibleItems) {
		return s.selectedIdx
	}
	sel := s.visibleItems[s.selectedIdx]
	if sel.Kind != SectionInstances || !sel.IsTab {
		return s.selectedIdx
	}
	for i := s.selectedIdx - 1; i >= 0; i-- {
		item := s.visibleItems[i]
		if item.Kind == SectionInstances && !item.IsHeader && !item.IsTab &&
			item.ItemIndex == sel.ItemIndex {
			if i > 0 && s.visibleItems[i-1].IsHeader &&
				s.visibleItems[i-1].Kind == SectionInstances {
				return i - 1
			}
			return i
		}
		if isInstanceRow(item) && item.ItemIndex != sel.ItemIndex {
			break
		}
	}
	return s.selectedIdx
}

// fitWindow returns the exclusive end index of the rows that fit when
// rendering starts at offset within avail lines, plus whether "▲"/"▼"
// indicator rows (one line each) are needed. heights[i] is the rendered line
// count of visibleItems[i].
func fitWindow(heights []int, offset, avail int) (end int, topInd, botInd bool) {
	n := len(heights)
	topInd = offset > 0
	for {
		budget := avail
		if topInd {
			budget--
		}
		if botInd {
			budget--
		}
		end = offset
		used := 0
		for end < n && used+heights[end] <= budget {
			used += heights[end]
			end++
		}
		if end == offset && offset < n {
			// Force at least one row so scrolling can always reach the
			// selection; String()'s final clamp bounds any overflow.
			end = offset + 1
		}
		if end == n || botInd {
			return end, topInd, botInd
		}
		// Rows remain below: reserve a line for the "▼" indicator and refit.
		// Shrinking the budget can only shrink end, so this converges in one
		// extra pass.
		botInd = true
	}
}

// renderWindowIndicator renders the one-line "▲ N more" / "▼ N more" marker
// shown in place of rows scrolled out of the window.
func (s *Sidebar) renderWindowIndicator(arrow string, hidden int) string {
	return railWindowIndicator(arrow, hidden, s.contentWidth())
}

// railWindowIndicator renders the rail's shared overflow marker — the
// "▲ N more" / "▼ N more" row the sessions rail draws where its window hides
// items — at the given content width. The bottom rail sections speak the same
// vocabulary so a hidden row announces itself identically in every section
// (#6883).
func railWindowIndicator(arrow string, hidden, width int) string {
	w := width
	if w < 0 {
		w = 0
	}
	text := fmt.Sprintf("%s %d more", arrow, hidden)
	if w > 0 && runewidth.StringWidth(text) > w {
		// Same narrow-width handling as renderHeader: drop the "…" tail when
		// it would itself overflow, since lipgloss.Place won't clip oversize
		// content.
		tail := "…"
		if w < runewidth.StringWidth(tail) {
			tail = ""
		}
		text = runewidth.Truncate(text, w, tail)
	}
	return windowIndicatorStyle.Padding(0, narrowAwarePad(w)).Render(
		lipgloss.Place(w, 1, lipgloss.Left, lipgloss.Center, text))
}

// narrowAwarePad returns the horizontal padding for a one-line sidebar row
// rendered at effective content width w. The 2-cell Padding(0,1) sits OUTSIDE
// the width the row text is truncated to, so at ultra-narrow allocations the
// padded row overflows the sidebar (the #646 overflow class; reproduced by
// T-Rex at SetSize(9,18) on the section header). Drop the padding at the same
// w <= 9 threshold the instance and tab rows already use.
func narrowAwarePad(w int) int {
	if w <= 9 {
		return 0
	}
	return 1
}

// titleText is the title-chip label: the active project's name (#1461) when one
// is set, otherwise the default " Agent Factory " brand. Both are wrapped in the
// same single-space padding the chip has always rendered.
func (s *Sidebar) titleText() string {
	if s.projectName != "" {
		return " " + s.projectName + " "
	}
	return " Agent Factory "
}

// renderTitleChip renders the title chip inside w cells. With a project colour
// set (#8449 TP-11) the chip reads " ■ name ", the swatch painted in the
// project's colour on the chip's own background so the chip has no hole in it.
// The swatch is the first thing to go when the chip cannot also fit a cell of
// the name: a lone coloured square names nothing.
func (s *Sidebar) renderTitleChip(chip lipgloss.Style, w int) string {
	text := s.titleText()
	if s.projectName != "" && ProjectSwatchShown(s.projectColor) {
		// " " + "■ " + at least one cell of the name.
		if lead := 1 + ProjectSwatchWidth(s.projectColor); w <= 0 || w > lead {
			rest := s.projectName + " "
			if w > 0 {
				rest = fitTitleText(rest, w-lead)
			}
			return chip.Render(" ") + ProjectSwatch(s.projectColor, chip) + chip.Render(rest)
		}
	}
	return chip.Render(fitTitleText(text, w))
}

// fitTitleText truncates a title-bar chip's text to w cells so lipgloss.Place
// (which pads but never clips) can't push the row past the sidebar allocation
// at ultra-narrow widths.
func fitTitleText(text string, w int) string {
	if w > 0 && runewidth.StringWidth(text) > w {
		return runewidth.Truncate(text, w, "")
	}
	return text
}

func (s *Sidebar) renderHeader(kind SidebarSectionKind, selected bool) string {
	var expanded bool
	for _, sec := range s.sections {
		if sec.Kind == kind {
			expanded = sec.Expanded
			break
		}
	}

	arrow := "▶ "
	if expanded {
		arrow = "▼ "
	}

	var label string
	instances := s.proj.GetInstances()
	allLive, _ := partitionByArchived(instances)
	// The rows each section renders, with the status filter applied (#8449
	// TP-2): the counts name what the rail shows, and hidden says how many it
	// does not.
	live, archived, hidden := s.shownPartition()
	var filterSuffixes []string
	switch kind {
	case SectionInstances:
		// "Sessions" is the one user-facing noun (#1993) — the empty state, help,
		// search, and actions all say session. Count live ones only; archived
		// sessions live under their own folder. The create flow's naming draft
		// (#6711) is the input its row renders, not yet a session, so it stays
		// out of the count until submit ends the naming. Ask the projection
		// which row that is rather than read an empty title as "the draft": the
		// title is empty only until the user types, and counting from the first
		// keystroke announced a session the user could still cancel (#7230).
		draft := s.proj.Naming()
		created := 0
		for _, idx := range live {
			if instances[idx] != draft {
				created++
			}
		}
		label = fmt.Sprintf("Sessions (%d)", created)
		filterSuffixes = railFilterSuffixes(s.filter.active(), hidden)
	case SectionArchived:
		label = archivedHeaderLabel(s.proj.GetInstances(), archived, s.contentWidth()-runewidth.StringWidth(arrow))
	}

	// The fleet attention count (#8449 TP-4) — the TUI's answer to the web's
	// "N sessions need attention" on the rail (patchNavAttention). It counts
	// with AttentionShown, the predicate the row's "!" mark paints from, so
	// the header's claim and the rail's marks never disagree on which sessions
	// stand; live rows only — an archived row's request cannot paint the mark.
	// It counts every live row, filtered or not: a request is exactly what a
	// narrowed rail must not swallow.
	attentionCount := 0
	if kind == SectionInstances {
		for _, idx := range allLive {
			if tree.AttentionShown(instances[idx]) {
				attentionCount++
			}
		}
	}

	style := sectionHeaderStyle
	if selected {
		style = sectionHeaderSelectedStyle
	}

	w := s.contentWidth()
	text := arrow + label
	if len(filterSuffixes) > 0 {
		// The filter indicator outranks the label's count: a rail that hides
		// rows must say so at every width. Each indicator form is tried with
		// the full label, then with the label's count dropped (the rows it
		// counts sit right below), widest form first; the last resort is the
		// hidden count alone.
		short := filterSuffixes[len(filterSuffixes)-1]
		candidates := make([]string, 0, 2*len(filterSuffixes)+1)
		for _, suf := range filterSuffixes {
			candidates = append(candidates, text+suf, arrow+"Sessions"+suf)
		}
		candidates = append(candidates, arrow+strings.TrimPrefix(short, separator))
		text = candidates[len(candidates)-1]
		for _, c := range candidates {
			if w <= 0 || runewidth.StringWidth(c) <= w {
				text = c
				break
			}
		}
	}
	if w > 0 && runewidth.StringWidth(text) > w {
		// Drop the "…" tail when the container is too narrow to fit it,
		// otherwise runewidth.Truncate returns content wider than w and
		// lipgloss.Place won't clip the overflow.
		tail := "…"
		if w < runewidth.StringWidth(tail) {
			tail = ""
		}
		text = runewidth.Truncate(text, w, tail)
	}
	if attentionCount > 0 {
		// The count yields to the label: it draws only in the cells the
		// truncated header left, painted in the attention role the mark uses.
		// The selected header paints its whole span, so the suffix repeats the
		// header's background — the same contract the tree's inline colored
		// detail keeps on selected rows.
		suffixStyle := attentionHeaderStyle
		if selected {
			suffixStyle = attentionHeaderSelectedStyle
		}
		if avail := w - runewidth.StringWidth(text); avail > 0 {
			// A cut that leaves only the separator says nothing; draw it
			// only when some of the count itself fits.
			if cut := runewidth.Truncate(attentionCountSuffix(attentionCount), avail, ""); strings.Trim(cut, " ·") != "" {
				text += suffixStyle.Render(cut)
			}
		}
	}
	return style.Padding(0, narrowAwarePad(w)).Render(
		lipgloss.Place(w, 1, lipgloss.Left, lipgloss.Center, text))
}

func (s *Sidebar) renderInstance(idx int, selected bool, mark tree.TreeMark) string {
	instances := s.proj.GetInstances()
	if idx < 0 || idx >= len(instances) {
		return ""
	}
	inst := instances[idx]
	s.renderer.SetTreeMark(mark)
	defer s.renderer.SetTreeMark(tree.TreeMark{})
	return s.renderer.Render(inst, idx+1, selected, s.proj.NumRepos() > 1, s.instanceExpanded(inst))
}

// renderTabRow renders one tab child row of an expanded instance. The label
// set comes from tree.TabLabels — the same slots the tab bar shows — and the
// row whose instance and slot match an open pane carries the " · open" marker;
// a tab with a recorded exit carries " · dead" instead (#7944).
func (s *Sidebar) renderTabRow(item SidebarItem, selected bool) string {
	instances := s.proj.GetInstances()
	if item.ItemIndex < 0 || item.ItemIndex >= len(instances) {
		return ""
	}
	inst := instances[item.ItemIndex]
	labels := tree.TabLabels(inst)
	if item.TabIndex < 0 || item.TabIndex >= len(labels) {
		return ""
	}
	dead := false
	if tabs := inst.GetTabs(); item.TabIndex < len(tabs) {
		// Shell kind only: a stamped process tab keeps master's unmarked row —
		// its pane already says "Pane is dead" (#7944 review R5).
		dead = tabs[item.TabIndex].Kind == session.TabKindShell && tabs[item.TabIndex].Exit != nil
	}
	s.renderer.SetTreeMark(item.Tree)
	defer s.renderer.SetTreeMark(tree.TreeMark{})
	return s.renderer.RenderTab(labels[item.TabIndex], item.TabIndex+1,
		item.TabIndex == len(labels)-1, selected, s.proj.FindOpenPane(inst, item.TabIndex) != nil, dead)
}

// archivedHeaderLabel counts the archived sessions for the collapsed folder's
// section header.
func archivedHeaderLabel(instances []*session.Instance, archived []int, width int) string {
	return fmt.Sprintf("Archived (%d)", len(archived))
}
