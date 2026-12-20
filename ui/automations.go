package ui

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/task"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/layout/zones"
	"github.com/sachiniyer/agent-factory/ui/store"
	"github.com/sachiniyer/agent-factory/ui/tree"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

var automationsTitleStyle = lipgloss.NewStyle().
	Bold(true).Underline(true).
	Foreground(activeTheme.Ink)

var automationsTitleDimStyle = lipgloss.NewStyle().
	Bold(true).
	Foreground(activeTheme.Ink)

var automationsEnabledStyle = lipgloss.NewStyle().
	Foreground(activeTheme.Ink)

var automationsDisabledStyle = lipgloss.NewStyle().
	Foreground(activeTheme.InkMuted)

// automationsOverdueStyle paints the overdue marker and its detail text in the
// theme's warning color. It is a color and a static glyph and nothing else — no
// spinner, no blink (#1766): state reads from a glyph in this app.
var automationsOverdueStyle = lipgloss.NewStyle().
	Foreground(activeTheme.Dead)

// automationsUnknownStyle paints a row whose health could not be established.
// Muted rather than warning-colored on purpose: an unknown is not a failure, and
// coloring it like one trains people to ignore the rows that are.
var automationsUnknownStyle = lipgloss.NewStyle().
	Foreground(activeTheme.InkMuted)

// automationItemTitleStyle paints an automation's title in the SAME adaptive
// color the instances tree uses for instance titles (tree.InstanceTitleColor),
// so the automations rail and the instance list above it read as one stacked
// list rather than two differently-colored ones (#1126).
var automationItemTitleStyle = lipgloss.NewStyle().
	Foreground(tree.InstanceTitleColor)

// automationDetailStyle renders an expanded row's cron/watch/status detail
// line — the recede gray the tree uses for its branch/description lines, so the
// detail reads as secondary to the title it hangs under (#1126).
var automationDetailStyle = lipgloss.NewStyle().
	Foreground(activeTheme.InkMuted)

var automationsHintStyle = lipgloss.NewStyle().
	Foreground(activeTheme.InkMuted)

// AutomationsPane is the bottom section of the left rail (#1087 revised RFC
// §2.1's bottom strip): one row per task — the enabled glyph and the task
// title in the instances-list title color — pinned under the instances tree
// behind a horizontal rule. Rows are collapsed by default (title only, #1126
// dropped the always-on trailing cron/next/last text); the focused cursor's
// row expands to reveal its trigger and next/last-run detail on a dim indented
// line beneath the title. The full TaskPane manager (list + edit/create form)
// is NOT hosted in the rail: it opens as a centered modal overlay (like the
// hooks editor), so its form is never clamped into the narrow rail. The pane
// OWNS the TaskPane the overlay hosts; the rows render straight off the store
// projection so the section and the manager can never show different task sets
// after a reload.
//
// It implements layout.Pane. While focused the rows carry a cursor
// (up/down/j/k via HandleKey); the root opens the manager overlay on Enter or
// the global task-manager key and moves the focus ring on Esc.
type AutomationsPane struct {
	proj     *store.Projection
	taskPane *TaskPane

	rect    layout.Rect
	compact bool
	focused bool

	// selected is the focused section's cursor over the projection's task
	// list; selectedTaskID is the ID of the task that cursor names. The
	// projection's task list is replaced wholesale on the 750ms poll
	// (app/sync.go refreshTasks), so a raw index silently re-points at a
	// different task after an out-of-band remove/reorder ahead of the cursor.
	// resolveSelected re-homes the index onto the tracked ID whenever the
	// cursor is read, falling back to the clamped index only when that task is
	// gone — the same identity-tracking the TaskPane (selectTaskID) and
	// ProjectsPane (SetProjects) use (#7116, #7229, #7551). offset is the
	// scroll window start so the cursor stays visible in the few in-rail rows.
	selected       int
	selectedTaskID string
	offset         int

	// now returns the current time for next-run derivation; a fixed value in
	// tests so rendered "next" columns are deterministic.
	now func() time.Time

	// zones is the shared mouse hit-test registry (#1024 R4); String()
	// registers the section plus its task rows every frame. Nil skips.
	zones *zones.Registry
}

// NewAutomationsPane creates the section over the given projection.
func NewAutomationsPane(proj *store.Projection) *AutomationsPane {
	return &AutomationsPane{
		proj:     proj,
		taskPane: NewTaskPane(),
		now:      time.Now,
	}
}

// TaskPane returns the task manager this section owns (hosted by the root's
// tasks overlay).
func (a *AutomationsPane) TaskPane() *TaskPane {
	return a.taskPane
}

// SetNowForTest replaces the wall clock used by the rail and its owned task
// editor. Production leaves the clock installed by NewAutomationsPane intact.
func (a *AutomationsPane) SetNowForTest(now func() time.Time) {
	a.now = now
	a.taskPane.setNowForTest(now)
}

// SetRect implements layout.Pane.
func (a *AutomationsPane) SetRect(r layout.Rect) {
	a.rect = r
}

// SetCompact selects the 1-line summary rendering (degradation ladder <80
// cols / <20 rows, RFC §2.6).
func (a *AutomationsPane) SetCompact(compact bool) {
	a.compact = compact
}

// Focused implements layout.Pane.
func (a *AutomationsPane) Focused() bool { return a.focused }

// Focus implements layout.Pane: the section shows a cursor over its compact
// rows. The task manager itself opens as an overlay (root-driven), never
// in-rail.
func (a *AutomationsPane) Focus() {
	a.focused = true
}

// Blur implements layout.Pane.
func (a *AutomationsPane) Blur() {
	a.focused = false
}

// resolveSelected re-homes the cursor onto the task it tracks by ID, falling
// back to the clamped index only when that task is gone — the identity-tracking
// the TaskPane (selectTaskID) and ProjectsPane (SetProjects) use to keep a cursor
// from drifting onto a different row after the projection replaces its task list
// wholesale on the 750ms poll (#7116, #7229, #7551). The ID is what survives a
// remove/reorder ahead of the cursor; the index is recomputed from it on every
// read. When the tracked task no longer exists the cursor keeps its position,
// clamped, so it lands on the neighbour that took its place, and re-binds the
// tracked ID to that row so a later poll keeps following THAT row instead of
// the removed task again.
func (a *AutomationsPane) resolveSelected() {
	tasks := a.proj.GetTasks()
	if a.selectedTaskID != "" {
		for i, tsk := range tasks {
			if tsk.ID == a.selectedTaskID {
				a.selected = i
				return
			}
		}
	}
	if len(tasks) == 0 {
		a.selected = 0
		a.selectedTaskID = ""
		return
	}
	if a.selected < 0 {
		a.selected = 0
	} else if a.selected >= len(tasks) {
		a.selected = len(tasks) - 1
	}
	a.selectedTaskID = tasks[a.selected].ID
}

// SelectedTaskIndex returns the cursor's task index (clamped; -1 when there
// are no tasks) — the task the manager overlay preselects on open.
func (a *AutomationsPane) SelectedTaskIndex() int {
	a.resolveSelected()
	tasks := a.proj.GetTasks()
	if len(tasks) == 0 {
		return -1
	}
	return layout.ClampInt(a.selected, 0, len(tasks)-1)
}

// HandleKey implements layout.Pane: the focused section owns only its cursor
// movement; everything else (Enter → manager overlay, Esc → focus ring) is
// root-routed so it stays in one place.
func (a *AutomationsPane) HandleKey(msg tea.KeyMsg) (tea.Cmd, bool) {
	if !a.focused {
		return nil, false
	}
	switch msg.String() {
	case "up", "k":
		a.ScrollUp()
		return nil, true
	case "down", "j":
		a.ScrollDown()
		return nil, true
	}
	return nil, false
}

// SetZoneRegistry wires the shared mouse hit-test registry (#1024 R4).
func (a *AutomationsPane) SetZoneRegistry(reg *zones.Registry) {
	a.zones = reg
}

// SelectTaskByID moves the section cursor onto the task with the given id —
// the click action for a task row. Reports whether the task was found. The id
// is stored, not just resolved to an index, so resolveSelected keeps the cursor
// on this task across the wholesale list replacements the 750ms poll feeds.
func (a *AutomationsPane) SelectTaskByID(id string) bool {
	for i, tsk := range a.proj.GetTasks() {
		if tsk.ID == id {
			a.selected = i
			a.selectedTaskID = id
			return true
		}
	}
	return false
}

// ScrollUp moves the section cursor up (wheel/key routing).
func (a *AutomationsPane) ScrollUp() {
	a.resolveSelected()
	tasks := a.proj.GetTasks()
	if a.selected > 0 {
		a.selected--
		a.selectedTaskID = tasks[a.selected].ID
	}
}

// ScrollDown moves the section cursor down.
func (a *AutomationsPane) ScrollDown() {
	a.resolveSelected()
	tasks := a.proj.GetTasks()
	if a.selected < len(tasks)-1 {
		a.selected++
		a.selectedTaskID = tasks[a.selected].ID
	}
}

// Shed order for the expanded row's fields (#5153): each field the rail shows
// renders whole or not at all, and this is the order they are dropped in. The
// warning leads (it is the reason the row is marked), the last run answers
// "did it actually fire" ahead of the next one's "when will it", and the
// trigger is configuration — the least informative field at width.
const (
	detailPrioAttention = iota
	detailPrioLast
	detailPrioNext
	detailPrioErrored
	detailPrioTrigger
)

// runFragment is one field of a row's run summary — a single "next", "last",
// "armed", or "errored" clause — tagged with the order it sheds under width
// pressure.
type runFragment struct {
	text string
	prio int
}

// watchSupervision is the watch branch's status fragment: what the supervisor is
// LIVE-observed to be doing, falling back to persisted history only where
// nothing observed it.
//
// watchTaskStatus infers supervision from LastRunStatus, which is history rather
// than supervision, and the two disagree in both directions: a watcher whose
// process died past its restart budget still read "watching", and one that has
// been repaired and re-armed keeps rendering the "stopped"/"errored" its last
// run wrote until some future run overwrites it. The live observation settles
// both, so it is consulted across the whole tri-state rather than only for the
// negative case (#3626 review).
func watchSupervision(tsk task.Task) string {
	if !tsk.Enabled {
		// Not a supervision question: nobody asked for this watcher to run.
		return watchTaskStatus(tsk)
	}
	switch tsk.Arming {
	case task.ArmingArmed:
		// Observed: the supervisor IS running a watcher for this exact definition,
		// so a persisted "stopped" or "errored" describes a past run and must not
		// be rendered as the current state of the watch.
		return "watching"
	case task.ArmingNotArmed:
		// Nothing: attentionFragment leads the line with "not armed", and the rail
		// says a thing once.
		return ""
	}
	// Nothing observed — no daemon running, or one still starting. The persisted
	// history is the only evidence there is, which is what this pane had before
	// arming reached it at all.
	return watchTaskStatus(tsk)
}

// nextRunLabel is the live next fire as the task lists show it. A far-out run
// (task.NextRunFarOut) swaps the short "Jan 02 15:04" — which drops the year and
// so hid a dated cron re-armed for next year — for the dated, distance-carrying
// note (#4843).
func nextRunLabel(tsk task.Task, now time.Time) string {
	if note := task.FarOutNote(tsk, now); note != "" {
		return note
	}
	return tsk.NextRunAt.Format("Jan 02 15:04")
}

func (a *AutomationsPane) runFragments(tsk task.Task) []runFragment {
	var parts []runFragment
	if tsk.IsWatch() {
		if s := watchSupervision(tsk); s != "" {
			parts = append(parts, runFragment{s, detailPrioNext})
		}
	} else if tsk.Enabled && tsk.CronExpr != "" && !tsk.Unschedulable {
		// An unschedulable record says nothing HERE, in any of the cases below.
		// attentionFragment diagnoses every shape of it at the FRONT of the line,
		// because the rail clips from the right and a reason behind the trigger is
		// the half that gets cut. That was already true of the computed fallback;
		// it became true of the arming cases the moment app/sync.go started
		// feeding them (#3626), and "not armed" beside "No upcoming run" is not a
		// second finding — an expression that matches no date will not fire
		// whoever is holding it, so the expression is the only thing to fix.
		//
		// The record's verdict is what decides, not a second local evaluation: a
		// record carrying no verdict (a caller that did not annotate) still falls
		// through to the evaluation below, which is where "No upcoming run" came
		// from before (#2596).
		switch {
		case tsk.NextRunAt != nil:
			// The LIVE armed entry when the record carries one (#3623): a number
			// read off the scheduler cannot promise a fire the scheduler is not
			// holding.
			parts = append(parts, runFragment{"next " + nextRunLabel(tsk, a.now()), detailPrioNext})
		case notArmed(tsk):
			// Nothing: attentionFragment leads the line with "not armed", and the
			// rail's rule is to say it once. Emphatically NOT falling through to the
			// computed fallback below — a task nothing is holding gets no fire time,
			// which is the whole lie #3623 was about.
		case tsk.Arming == task.ArmingArmed:
			// Armed, with no fire time on the entry yet — the daemon has taken the
			// task but its cron has not computed first fires (see withLiveArming).
			// Falling through to the expression here would label a LIVE observation
			// as computed, which is the mislabel in the other direction; the
			// observation is worth more than the number anyway.
			parts = append(parts, runFragment{"armed", detailPrioNext})
		default:
			// Nothing has reported on this task, so the expression is all there is
			// and the fragment SAYS so (#3626). The rail is a tasks.json reader on a
			// 750ms poll; app/sync.go now fetches the daemon's arming observation
			// beside that read, so in steady state one of the cases above answers
			// and this is the daemon-down (or not-yet-answered) path.
			//
			// The qualifier is the whole point of keeping the fallback. "What a
			// running daemon will fire" and "what this expression would imply if
			// something were holding it" are different claims that used to render
			// as the same string — and a task can be enabled, correctly configured
			// and held by nothing at all (#2929). It rides INSIDE the fragment
			// rather than as another "·" part so the caveat cannot drift away from
			// the number it qualifies when the line is joined.
			if sched, err := task.ParseCron(tsk.CronExpr); err == nil {
				if next := sched.Next(a.now()); next.IsZero() {
					// No caveat on this one: an expression that matches no date will
					// never fire whoever is holding it, so the absence is a property of
					// the record and not of what was observed (#2596).
					parts = append(parts, runFragment{"No upcoming run", detailPrioNext})
				} else {
					// The caveat comes FIRST, inside the fragment. Trailing, it was the
					// half a clip ate: this line is ellipsized from the right and the
					// trigger sits ahead of it, so at intermediate widths the timestamp
					// survived while "(from cron)" became the ellipsis — leaving an
					// inference rendered exactly like an observation, which is the one
					// ambiguity the qualifier exists to remove (#3626 review).
					parts = append(parts, runFragment{"from cron: next " + next.Format("Jan 02 15:04"), detailPrioNext})
				}
			}
		}
	}
	if tsk.LastRunAt != nil {
		parts = append(parts, runFragment{"last " + tsk.LastRunAt.Format("Jan 02 15:04"), detailPrioLast})
	}
	// An errored task says so even with no LastRunAt. A task refused at arming
	// has never run, so gating this on a timestamp would hide the one thing it
	// has to report — and an unarmed task is exactly the one that looks healthy
	// otherwise (#2929).
	//
	// Not for a watch task: the watch branch above already reported it through
	// watchTaskStatus, which reads the same "errored:" prefix, and appending here
	// too renders "watch: … · errored · errored".
	if !tsk.IsWatch() && strings.HasPrefix(tsk.LastRunStatus, "errored:") {
		parts = append(parts, runFragment{"errored", detailPrioErrored})
	}
	return parts
}

// itemPrefixWidth is the fixed lead of a collapsed row — the selection marker
// (1) + its 2-cell slot gap + the enabled glyph "[✓]" (3) + a 1-cell gap —
// that the title starts after and the expanded detail line indents to, so a
// row's detail aligns under its title.
const itemPrefixWidth = 7

// titleRow renders one collapsed automation row: the enabled/disabled glyph and
// the task title in the instance-title color — and nothing else (#1126: no
// always-on trailing cron/next/last text). The focused, expanded row is marked
// "▾" and its title bolded; every other row leads with a blank marker. The
// marker occupies the same slot session rows give theirs — two blank cells
// before the row content (#5350) — so the ▾ never reads as fused to the
// checkbox.
func (a *AutomationsPane) titleRow(tsk task.Task, expanded bool) string {
	glyph, glyphStyle := "[✓]", automationsEnabledStyle
	if !tsk.Enabled {
		glyph, glyphStyle = "[✗]", automationsDisabledStyle
	}
	// An overdue task takes over the enabled glyph rather than adding a column
	// (#3623). It can only ever BE enabled — the derivation says nothing about a
	// disabled task — so the two can never collide, and replacing the mark keeps
	// the row exactly as wide as it was at the 22-column rail minimum. Collapsed
	// rows are the point: a warning you have to focus a row to see is one nobody
	// sees.
	// An unknown gets its own mark rather than borrowing either neighbour's. A
	// tick would be the claim this whole change exists to stop making, and "[!]"
	// would call an unestablished thing a failure (#3623 review).
	if tsk.Unassessable {
		glyph, glyphStyle = "[?]", automationsUnknownStyle
	}
	if needsAttention(tsk) {
		glyph, glyphStyle = "[!]", automationsOverdueStyle
	}
	marker := " "
	nameStyle := automationItemTitleStyle
	if expanded {
		marker = SelectionMarker("▾")
		nameStyle = nameStyle.Bold(true).Background(activeTheme.SurfaceRaised).Foreground(activeTheme.Ink)
		glyphStyle = glyphStyle.Background(activeTheme.SurfaceRaised)
		if !needsAttention(tsk) {
			glyphStyle = glyphStyle.Foreground(activeTheme.Ink)
		}
	}
	name := tsk.Name
	if name == "" {
		name = "(unnamed)"
	}
	// Both gaps carry the selection background when the row is expanded so the
	// highlighted band stays continuous from the marker to the title.
	markerGap, titleGap := "  ", " "
	if expanded {
		markerGap = nameStyle.Render(markerGap)
		titleGap = nameStyle.Render(titleGap)
	}
	return fitLine(marker+markerGap+glyphStyle.Render(glyph)+titleGap+nameStyle.Render(name), a.rect.W)
}

// needsAttention reports whether the row carries a warning: the task has stopped
// firing on its schedule, its expression can never fire at all, or the daemon
// reports it is not holding it. The first two are read off the record, so the
// rail's disk-backed poll sees them without a daemon; the third arrives on the
// snapshot poll (#3626) and is simply absent when no daemon answered.
func needsAttention(tsk task.Task) bool {
	return tsk.Overdue || tsk.Unschedulable || notArmed(tsk)
}

// notArmed reports an ENABLED task the running daemon says it is not holding. It
// will not fire — that is #2929 — and af doctor already treats it as actionable.
//
// Gated on Enabled because the daemon reports arming for every task, and
// "disabled and therefore not armed" is a true, unsurprising reading of the same
// field; deciding that the enabled one is the interesting case is this surface's
// job. And on ArmingNotArmed specifically, never on ArmingUnknown: nothing having
// reported is not an observation that the task is unarmed, and treating it as one
// would mark every row on the box while a daemon restarts — which is exactly what
// the rail sees, since it polls straight through a restart.
func notArmed(tsk task.Task) bool {
	return tsk.Enabled && tsk.Arming == task.ArmingNotArmed
}

// attentionFragment is the detail line's warning text, or "" when the row is
// healthy. The missed count is omitted rather than printed as zero when the walk
// found none — an uncounted "missed 0" beside "overdue" reads as a
// contradiction — and a count that hit the derivation's cap is marked with a
// trailing "+" so a floor never renders as an exact number.
// The order below is a PRECEDENCE CHAIN, and titleRow's glyph selection runs the
// same one: each rung is a stronger statement about the same task than the rung
// under it, and af doctor orders these facts identically for the same reason — a
// row it has already named is not named again.
//
// Unassessable sits at the BOTTOM, which it did not before arming reached this
// pane. The derivation's own verdicts are mutually exclusive, so while attention
// meant "overdue or unschedulable" nothing could outrank an unknown and checking
// it first was harmless. Arming is layered on separately, so a record with
// nothing to measure from can ALSO be one the daemon refused to arm — and that
// task took the "[!]" glyph from needsAttention while this function explained it
// with "Health unknown", a marked row whose text is about something else. The web
// hit the identical defect the moment its mark widened (#3626 review).
func attentionFragment(tsk task.Task, now time.Time) string {
	if tsk.Unschedulable {
		// EVERY shape is diagnosed here, at the front, for the same reason the
		// overdue fragment leads: at the 22-column rail minimum the line is clipped
		// from the right, and a reason sitting behind the expression leaves the
		// mark unexplained. Leaving the parsing case to the next/last summary put
		// its "No upcoming run" after the trigger, which clipped to
		// "0 0 31 2 * · …" — a [!] row with no explanation, the exact failure the
		// mark exists to prevent (#3623 review).
		//
		// Which shape comes from the SHARED classifier rather than a local
		// ParseCron, which is what had this row calling an ABSENT expression
		// invalid. runFragments suppresses its own copy, so the line says it once.
		switch task.UnschedulableReason(tsk, now) {
		case task.ReasonNoTrigger:
			return "No trigger"
		case task.ReasonInvalidExpression:
			return "Invalid cron expression"
		default:
			return "No upcoming run"
		}
	}
	if tsk.Overdue {
		if tsk.MissedOccurrences <= 0 {
			return "overdue"
		}
		if tsk.MissedOccurrencesCapped {
			return fmt.Sprintf("overdue · missed %d+", tsk.MissedOccurrences)
		}
		return fmt.Sprintf("overdue · missed %d", tsk.MissedOccurrences)
	}
	if notArmed(tsk) {
		// Below overdue deliberately: an overdue task is usually also unarmed, and
		// "it has missed 432 fires" is the sentence worth the rail's width.
		return "not armed"
	}
	if tsk.Unassessable {
		// Says what could not be done rather than what is wrong, and leads the line
		// for the same reason the others do — the rail clips from the right.
		return "Health unknown"
	}
	return ""
}

// detailField is one whole-or-nothing fragment of the expanded row's detail
// line: the styled text to render, its cell width, and its shed priority
// (detailPrio* — smaller survives longer).
type detailField struct {
	styled string
	width  int
	prio   int
}

// detailRow renders the expanded row's detail as a dim line indented under the
// title — the trigger and run facts a collapsed row hides (#1126). Every field
// renders whole or not at all (#5153): the rail never ellipsizes a timestamp
// into "Oct…", it keeps the fields that fit in detailPrio* order and omits the
// rest. The fields fit inside the fixed itemPrefixWidth indent — the indent is
// layout, not budget, and a detail line pulled left of it reads as a top-level
// row — so a field that does not fit beside it is dropped, never bought with
// indent cells.
func (a *AutomationsPane) detailRow(tsk task.Task) string {
	var fields []detailField
	push := func(text string, style lipgloss.Style, prio int) {
		// Budget with the clamp's own measure (CellsUpperBound): a field priced
		// by Cells can still be tightened by the rectangle contract — a
		// width-ambiguous emoji accepted as "whole" would render clipped by
		// ClampToRect, quietly re-breaking the no-mid-token rule.
		fields = append(fields, detailField{style.Render(text), layout.CellsUpperBound(text), prio})
	}
	// An overdue task leads with the problem, ahead of its own configuration
	// (#3623) — and ahead of every other field in the shed order too, for the
	// same reason: a warning the rail drops is a mark left unexplained.
	if attention := attentionFragment(tsk, a.now()); attention != "" {
		style := lipgloss.NewStyle().Foreground(activeTheme.Ink)
		if needsAttention(tsk) {
			style = style.Foreground(activeTheme.Dead)
		}
		push(attention, style, detailPrioAttention)
	}
	for _, frag := range a.runFragments(tsk) {
		style := automationDetailStyle
		if frag.prio == detailPrioNext {
			style = lipgloss.NewStyle().Foreground(activeTheme.Ink)
		}
		push(frag.text, style, frag.prio)
	}
	trigger := tsk.CronExpr
	if tsk.IsWatch() {
		trigger = "watch: " + tsk.WatchCmd
	}
	if trigger != "" {
		push(trigger, automationDetailStyle, detailPrioTrigger)
	}

	// Keep fields in shed order, each one only ever whole; " · " prices the
	// join between every pair that survives.
	keep := make([]bool, len(fields))
	order := make([]int, len(fields))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		return fields[order[i]].prio < fields[order[j]].prio
	})
	keptW := 0
	avail := a.rect.W - itemPrefixWidth
	for _, i := range order {
		cost := fields[i].width
		if keptW > 0 {
			cost += layout.CellsUpperBound(railHintSeparator)
		}
		if keptW+cost > avail {
			continue
		}
		keep[i] = true
		keptW += cost
	}
	if keptW == 0 {
		return ""
	}
	var parts []string
	for i := range fields {
		if keep[i] {
			parts = append(parts, fields[i].styled)
		}
	}
	return fitLine(strings.Repeat(" ", itemPrefixWidth)+strings.Join(parts, " · "), a.rect.W)
}

// attentionCount returns how many of the projection's tasks carry a WARNING —
// stopped firing, or an expression the scheduler cannot fire. Only enabled cron
// tasks can (see task.DeriveScheduleHealth).
//
// Tasks whose health could not be established are deliberately absent: the
// compact summary this feeds answers "is anything wrong?", and an unknown is not
// an answer of yes. Same line `af doctor` draws — unknowns are named where there
// is room and never raise an alarm — and the rows carry "[?]" for it at any
// width that has rows at all.
func (a *AutomationsPane) attentionCount() int {
	n := 0
	for _, tsk := range a.proj.GetTasks() {
		if needsAttention(tsk) {
			n++
		}
	}
	return n
}

// enabledCount returns how many of the projection's tasks are enabled.
func (a *AutomationsPane) enabledCount() int {
	n := 0
	for _, tsk := range a.proj.GetTasks() {
		if tsk.Enabled {
			n++
		}
	}
	return n
}

// manageHint is the section's sticky affordance — the last NON-NOUN fragment
// the width ladder is allowed to shed: it outranks the secondary count, and
// only the noun itself survives it (TestAutomationsTitleWidthAware's contract,
// re-ordered by #5372).
func (a *AutomationsPane) manageHint() string {
	return railHintSeparator + railActionHint(keys.KeyTaskList, "manage")
}

// titleLine renders the section header through the shared rail ladder
// (ui/rail_header.go). The manage affordance is hints[0], so of the hints it is
// the last cut — under the header's nounLast order it still outlives the
// secondary count, and the noun outlives it (the contract
// TestAutomationsTitleWidthAware pins since #5372).
func (a *AutomationsPane) titleLine(header railHeader, nameStyle lipgloss.Style) string {
	return railTitleLine(header, a.rect.W, nameStyle, automationsHintStyle,
		a.manageHint(),
		railHintSeparator+railActionHint(keys.KeyHooks, "hooks"),
	)
}

// compactRailHeader is the section's ONE header vocabulary (#5153): the
// 1-line summary's line and every full-mode width both speak it, because "n (m
// on)" carries strictly more than the old full form's bare "(n)" — restoring
// the noun on a bare count used to remove the enabled and warning numbers at
// the threshold. The noun is whole-or-omitted in both uses — and now whole-OR-
// LAST (#5372): nounLast keeps "Automations:" on the line until nothing else
// fits, because the affordance-last tail dropped it while a bare count still
// rendered, leaving " 1 (1 on) · m manage" at the rail's 22-cell floor with no
// word saying what was counted. Below even the noun's fit the line clips, a
// band the rail's floor never reaches.
func (a *AutomationsPane) compactRailHeader() railHeader {
	tasks := a.proj.GetTasks()
	header := railHeader{
		noun:     "Automations:",
		counts:   fmt.Sprintf("%d (%d on)", len(tasks), a.enabledCount()),
		primary:  fmt.Sprintf("%d", len(tasks)),
		whole:    true,
		nounLast: true,
	}
	if attention := a.attentionCount(); attention > 0 {
		// The degraded one-line mode has no rows, so this line IS the section —
		// and it is the narrowest thing the rail draws. A task that has stopped
		// firing is easiest to miss exactly here, so the count rides the header
		// (#3623).
		//
		// It becomes the PRIMARY as well as riding the counts, which is what
		// #3641's ladder is for: when the width sheds everything but one number,
		// the number that must survive is the one saying something is wrong, not
		// the total.
		//
		// The primary carries the ROW GLYPH rather than the word, and that is a
		// width decision rather than a style one. #3641 added the primary rung
		// so the affordance could not be clipped at the 22-column rail minimum —
		// " 100 overdue" needed 12 of the 11 cells that rung had and fell
		// straight through to the clip. #5372 re-ordered the tail (the noun now
		// outlives the affordance), so the narrowest supported renderings are
		// " Automations: [!] 100" beside the name rather than "[!] 100 · m
		// manage" beside nothing — the glyph form fits beside the noun to four
		// digits, where a spelling picked by digit count would break when a
		// keys rebind repriced the affordance. Past that the ladder keeps the
		// warning and drops the name rather than the number (the compact line
		// IS the whole section — #5374 review). It is also the mark the rows
		// above carry at wider widths.
		//
		// The label is the GLYPH rather than the word "overdue", because the
		// count includes every task carrying the mark — one whose expression the
		// scheduler cannot fire is not late, and compact mode has no rows to
		// correct the impression with (#3623 review). It is also what the primary
		// rung below shows, so the two rungs speak the same vocabulary.
		header.counts = fmt.Sprintf("%d (%d on · [!] %d)", len(tasks), a.enabledCount(), attention)
		header.primary = fmt.Sprintf("[!] %d", attention)
	}
	return header
}

// View implements layout.Pane: exactly rect-sized.
func (a *AutomationsPane) View() string { return a.String() }

func (a *AutomationsPane) String() string {
	if a.rect.Empty() {
		return ""
	}
	// The section's base zone: any click inside it that lands on no task row
	// focuses the automations region. Task rows register on top (later wins).
	if a.zones != nil {
		a.zones.Register(zones.AutoBG, a.rect)
	}

	tasks := a.proj.GetTasks()
	a.resolveSelected()

	// 1-line degraded summary (RFC §2.6, <80 cols). The summary has no room
	// for task rows, so every task it counts is hidden below the header — the
	// strip says so with the rail's overflow vocabulary rather than leaving
	// the header as the last visible row while its rows are clipped (#6883).
	// The marker takes the #1560 margin's slot at the 2-row strip; at any
	// taller compact rect the margin still pads the bottom.
	if a.compact || a.rect.H <= 1 {
		style := automationsTitleDimStyle
		if a.focused {
			style = automationsTitleStyle
		}
		lines := []string{a.titleLine(a.compactRailHeader(), style)}
		if n := len(tasks); n > 0 {
			lines = append(lines, railWindowIndicator("▼", n, a.rect.W-2))
		}
		return layout.ClampToRect(strings.Join(lines, "\n"), a.rect)
	}

	nameStyle := automationsTitleDimStyle
	if a.focused {
		nameStyle = automationsTitleStyle
	}
	// The header speaks the compact summary's counts vocabulary at every width
	// (#5153 review): "n (m on)" — and "[!] n" when a task needs attention — is
	// strictly more information than the bare "(n)" the old full form carried,
	// so restoring the noun at its threshold used to REMOVE the enabled and
	// warning counts. With one vocabulary the ladder stays monotonic, and the
	// whole-or-omitted noun still sheds rather than ellipsizing into "Autom…".
	header := a.compactRailHeader()
	title := a.titleLine(header, nameStyle)
	lines := []string{title}

	// Reserve the last rail row as a blank bottom margin so the workspace
	// frame's bottom border never abuts the section's last row (#1560), the way
	// the sidebar's leading blank row keeps the frame's TOP border off the
	// rail. The grid sizes every full-mode section at least layout.AutomationsRows
	// tall (floor / grow-to-content / half-cap all include this margin), so
	// reserving one row costs no visible capacity in the app. Guard the
	// reservation on the section being at least that floor tall: a direct caller
	// that hands the pane a tighter, content-exact rect (below any size the grid
	// ever produces) keeps every content row rather than silently losing one —
	// the margin only matters where a workspace frame is actually drawn beside
	// the section, which is always at the grid's real (>= floor) sizes.
	contentH := a.rect.H
	if a.rect.H >= layout.AutomationsRows {
		contentH = a.rect.H - 1
	}

	// Window the rows around the cursor so a focused selection below the fold
	// scrolls into view instead of moving invisibly, and mark the rows the
	// window hides on either side with the rail's "▲/▼ N more" vocabulary —
	// the same fit as the sessions rail's, so a clipped header is never the
	// last visible row while its rows go uncounted (#6883). The focused
	// selection expands to a 2-line row (title + detail), so its height
	// carries the detail with it rather than reserving a phantom slot: a task
	// whose every field is omitted still renders one line.
	avail := contentH - 1
	if avail < 0 {
		avail = 0
	}
	detail := ""
	heights := make([]int, len(tasks))
	total := 0
	for i := range heights {
		heights[i] = 1
		total++
	}
	if a.focused && a.selected < len(tasks) {
		if d := a.detailRow(tasks[a.selected]); d != "" {
			detail = d
			heights[a.selected] = 2
			total++
		}
	}

	start, end, hiddenAbove, hiddenBelow := 0, len(tasks), 0, 0
	if total > avail {
		// Scroll minimally so the selected row — detail line included —
		// lands inside the rendered window, then fill from the bottom so a
		// tail that fits one row earlier scrolls up rather than leaving dead
		// space below the last task (the sidebar's own scrolling policy).
		if a.offset > a.selected {
			a.offset = a.selected
		}
		if a.offset < 0 {
			a.offset = 0
		}
		for a.offset < a.selected {
			if e, _, _ := fitWindow(heights, a.offset, avail); a.selected < e {
				break
			}
			a.offset++
		}
		for a.offset > 0 {
			if e, _, _ := fitWindow(heights, a.offset-1, avail); e < len(tasks) {
				break
			}
			a.offset--
		}
		start = a.offset
		var topInd, botInd bool
		end, topInd, botInd = fitWindow(heights, start, avail)
		// A force-included row can push the window's lines past the rect —
		// at the floor size an expanded selection plus both markers is one
		// line too many, and the ▼ marker is what the clamp would cut. The
		// detail line is expendable where a marker is not: drop it and refit
		// so the count of hidden rows stays on screen.
		used := 0
		for i := start; i < end; i++ {
			used += heights[i]
		}
		indLines := 0
		if topInd {
			indLines++
		}
		if botInd {
			indLines++
		}
		if heights[a.selected] > 1 && 1+indLines+used > a.rect.H {
			heights[a.selected] = 1
			detail = ""
			end, _, _ = fitWindow(heights, start, avail)
		}
		hiddenAbove = start
		hiddenBelow = len(tasks) - end
	} else {
		a.offset = 0
	}

	if hiddenAbove > 0 {
		lines = append(lines, railWindowIndicator("▲", hiddenAbove, a.rect.W-2))
	}
	for i := start; i < end; i++ {
		expanded := a.focused && i == a.selected
		rowStart := len(lines)
		lines = append(lines, a.titleRow(tasks[i], expanded))
		if expanded && detail != "" && len(lines) < contentH {
			lines = append(lines, detail)
		}
		if a.zones != nil {
			a.zones.Register(zones.AutoTask(tasks[i].ID), layout.Rect{
				X: a.rect.X, Y: a.rect.Y + rowStart, W: a.rect.W, H: len(lines) - rowStart,
			})
		}
	}
	if hiddenBelow > 0 {
		lines = append(lines, railWindowIndicator("▼", hiddenBelow, a.rect.W-2))
	}
	return layout.ClampToRect(strings.Join(lines, "\n"), a.rect)
}
