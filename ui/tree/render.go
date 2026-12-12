package tree

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/theme"
)

const readyIcon = "● "

// blankIcon fills the status cell for a working/busy row, which shows no status
// glyph (#1766: only a waiting/Ready session gets the green dot). Its two cells
// match the width every status glyph occupies (glyph + trailing pad space) so a
// dot-less row keeps the title/branch columns aligned with its neighbors.
const blankIcon = "  "

// Theme is the subset of the TUI palette the tree renderer needs. It is
// supplied by ui.ApplyTheme so this subpackage does not import ui.
type Theme struct {
	Foreground          lipgloss.TerminalColor
	ForegroundStrong    lipgloss.TerminalColor
	ForegroundMuted     lipgloss.TerminalColor
	ForegroundDim       lipgloss.TerminalColor
	SelectionBackground lipgloss.TerminalColor
	SelectionForeground lipgloss.TerminalColor
	Ready               lipgloss.TerminalColor
	Lost                lipgloss.TerminalColor
	Dead                lipgloss.TerminalColor
	ArchiveWarning      lipgloss.TerminalColor
	Attention           lipgloss.TerminalColor
}

// deadIcon is hollow (not the filled readyIcon) so a dead session differs from
// a healthy Ready one by shape as well as color — the distinction survives low
// contrast and color-blindness (#935).
const deadIcon = "○ "

// lostIcon marks a session whose tmux vanished with no kill on record (#1108)
// — recovery-eligible, unlike a corpse. Hollow like deadIcon (it cannot be
// attached right now, #935) but dotted + amber so "lost, coming back" reads
// differently from "dead" by shape as well as color.
const lostIcon = "◌ "

// archivedIcon marks an archived session (#1028): a filed-away box glyph, muted.
// Deliberately distinct in shape from the running/ready/lost dots so an archived
// row reads as "put away, restartable" rather than any live/vanished state.
const archivedIcon = "▧ "

// limitIcon marks a session blocked at a usage-limit wall (#1146): a filled
// diamond, distinct in shape from every dot/box glyph so "blocked on limit"
// never reads as a live Running/Ready session — the honest surface the whole
// feature exists for. Paired with the [limit] title prefix so it survives low
// contrast and color-blindness, the same discipline as the dead/lost dots.
// (Refines the provisional ◒ slot Phase 1e stubbed for #1204.)
const limitIcon = "◆ "

// The rail's two needs-you marks keep the web's two concepts apart, and share one
// rendering (needsYouMark): the same attention colour role, in the status glyph's
// slot. Both are static: the TUI has no animation (#1766), where the web's
// attention dot blinks. Each is exported per concept.
//
//   - AttentionIcon: the session's agent asked for the user (#5461), the web's
//     bell and Attention chip. A bang, distinct in shape from every
//     dot/diamond/box glyph, echoing the automations rail's "[!]" marker.
const (
	AttentionIcon = "! "
)

// needsYouMark draws a needs-you icon in the generated attention role the web's
// dot uses, rather than the dead/lost ambers, so a request never reads as
// breakage.
func needsYouMark(icon string) string {
	return attentionStyle.Render(icon)
}

// expandedArrow/collapsedArrow mark an instance row whose tab children are
// shown/hidden; nonExpandableArrow keeps transient rows (never expandable, see
// Expandable) aligned with their siblings.
const (
	expandedArrow      = "▾"
	collapsedArrow     = "▸"
	nonExpandableArrow = " "
)

var readyStyle = lipgloss.NewStyle()

// deadStyle paints the status dot of a session whose backing tmux/remote
// session has vanished (#935). A muted gray — the same recede treatment used
// for a deleting row — keeps a corpse from reading as a healthy green session.
var deadStyle = lipgloss.NewStyle()

// lostStyle paints the status dot of a Lost session (#1108): amber, not the
// corpse gray — the session is expected to come back, but must not read as a
// healthy green either.
var lostStyle = lipgloss.NewStyle()

// archivedStyle paints an archived session's dot + dims its title (#1028): the
// same muted gray as a deleting/dead recede, so a filed-away session never reads
// as live. Reused for the title/desc foreground below.
var archivedStyle = lipgloss.NewStyle()

// limitStyle paints the status glyph of a usage-limit-blocked session (#1146): a
// warning red-orange, distinct from the ready-green, lost-amber, and dead/
// archived gray so the blocked state is unmistakable at a glance.
var limitStyle = lipgloss.NewStyle()

// attentionStyle paints the needs-you marks (needsYouMark) in the generated
// attention role — the same token the web's blinking dot draws — and
// attentionColor paints an attention request's detail line.
var attentionStyle = lipgloss.NewStyle()
var attentionColor lipgloss.TerminalColor

// limitBadgePrefix returns the sidebar title prefix for a usage-limit-blocked
// session (#1146): "[limit] resets <t> " when a reset time is known, else a bare
// "[limit] ". Kept a helper (not inlined) so the tab pane / search overlay could
// reuse the exact same wording if they later surface it.
func limitBadgePrefix(i *session.Instance, now time.Time) string {
	resetAt, ok := i.LimitResetAt()
	if !ok {
		return "[limit] "
	}
	return fmt.Sprintf("[limit] resets %s ", formatLimitReset(resetAt, now))
}

// formatLimitReset renders a usage-limit reset time for the sidebar badge in the
// viewer's local zone: a bare hour like "3pm" on the hour, "3:04pm" otherwise,
// prefixed with the month/day ("Jul 6 3pm") when the reset is not today so a
// weekly-limit reset days out is unambiguous. now is passed in for testability.
func formatLimitReset(reset, now time.Time) string {
	reset = reset.Local()
	now = now.Local()
	clock := strings.ToLower(reset.Format("3:04pm"))
	if reset.Minute() == 0 {
		clock = strings.ToLower(reset.Format("3pm"))
	}
	if reset.Year() == now.Year() && reset.YearDay() == now.YearDay() {
		return clock
	}
	return reset.Format("Jan 2") + " " + clock
}

// InstanceTitleColor is the foreground of an unselected instance title — the
// adaptive near-black (light) / near-white (dark) that reads as primary text
// in the tree. It is exported as the single source of truth so surfaces
// stacked below the tree — the automations rail (#1126) — can paint their own
// titles in the exact same color and the two lists can never drift apart, the
// same single-definition discipline AccentColor uses for the accent.
var InstanceTitleColor lipgloss.TerminalColor

var titleStyle = lipgloss.NewStyle()

var listDescStyle = lipgloss.NewStyle()

var selectedTitleStyle = lipgloss.NewStyle()

var selectedDescStyle = lipgloss.NewStyle()

// tabRowStyle renders tab child rows in the same primary foreground as the
// Agent/active tab label (#1456). Selection still supplies the row highlight.
var tabRowStyle = lipgloss.NewStyle()

// tabRowActiveStyle keeps tab rows in the same foreground; the " · open"
// marker carries the active cue.
var tabRowActiveStyle = lipgloss.NewStyle()

// tabRowSelectedStyle highlights the tab row under the tree cursor with the
// same background the selected instance row uses.
var tabRowSelectedStyle = lipgloss.NewStyle()

// deletingTitleColor dims a mid-deletion row — title and branch line —
// to the description gray so it visually recedes while its teardown runs in
// the background (#844, #853).
var deletingTitleColor lipgloss.TerminalColor

// placeholderTitleColor renders the autocreate-name shadow text (#2470) in the
// muted foreground so it reads as a suggestion, not a real name — the same
// treatment the task/prompt forms give their placeholders.
var placeholderTitleColor lipgloss.TerminalColor

// archiveWarningColor makes an incomplete archive visible independently of its
// ordinary liveness glyph. The warning prose itself remains the daemon's bounded
// projection and includes the retained source location.
var archiveWarningColor lipgloss.TerminalColor

func init() {
	t := theme.Colors()
	ApplyTheme(Theme{
		Foreground:          t["ink"],
		ForegroundStrong:    t["ink"],
		ForegroundMuted:     t["ink-muted"],
		ForegroundDim:       t["ink-muted"],
		SelectionBackground: t["surface-raised"],
		SelectionForeground: t["ink"],
		Ready:               t["ready"],
		Lost:                t["lost"],
		Dead:                t["dead"],
		ArchiveWarning:      t["dead"],
		Attention:           t["attention"],
	})
}

// ApplyTheme rebuilds package-level tree styles after the TUI palette changes.
func ApplyTheme(t Theme) {
	readyStyle = lipgloss.NewStyle().Foreground(t.Ready)
	deadStyle = lipgloss.NewStyle().Foreground(t.Dead)
	lostStyle = lipgloss.NewStyle().Foreground(t.Lost)
	archivedStyle = lipgloss.NewStyle().Foreground(theme.Colors()["archived"])
	limitStyle = lipgloss.NewStyle().Foreground(theme.Colors()["limit-reached"])
	attentionColor = t.Attention
	attentionStyle = lipgloss.NewStyle().Foreground(attentionColor)

	InstanceTitleColor = t.Foreground
	titleStyle = lipgloss.NewStyle().
		Padding(1, 1, 0, 1).
		Foreground(InstanceTitleColor)
	listDescStyle = lipgloss.NewStyle().
		Padding(0, 1, 1, 1).
		Foreground(t.ForegroundMuted)
	selectedTitleStyle = lipgloss.NewStyle().
		Padding(1, 1, 0, 1).
		Background(t.SelectionBackground).
		Foreground(t.SelectionForeground)
	selectedDescStyle = lipgloss.NewStyle().
		Padding(0, 1, 1, 1).
		Background(t.SelectionBackground).
		Foreground(t.SelectionForeground)
	tabRowStyle = lipgloss.NewStyle().
		Foreground(InstanceTitleColor)
	tabRowActiveStyle = lipgloss.NewStyle().
		Foreground(InstanceTitleColor)
	tabRowSelectedStyle = lipgloss.NewStyle().
		Background(t.SelectionBackground).
		Foreground(t.SelectionForeground)
	deletingTitleColor = t.ForegroundMuted
	placeholderTitleColor = t.ForegroundMuted
	archiveWarningColor = t.ArchiveWarning
}

// InstanceRenderer renders the tree's rows: session.Instance rows (absorbed
// from ui/list.go) and their tab child rows.
type InstanceRenderer struct {
	// width is the effective content width — the caller passes the sidebar's
	// usable column (its rect minus row padding), keeping the layout math in
	// one place outside this package.
	width int
	// namingInstance and namePlaceholder drive the autocreate-name shadow text
	// (#2470): while an instance with an EMPTY title is being named, its row shows
	// namePlaceholder in muted foreground instead of a blank name. Keyed by pointer
	// identity so only the one row being named shows it, and it vanishes the instant
	// the title is non-empty (the user typed a character). Set by the sidebar from
	// the app's naming state; the zero value means "not naming", so every other
	// caller (and every existing test) renders exactly as before.
	namingInstance  *session.Instance
	namePlaceholder string

	// namingTitleRejected asks whether the row being rendered is the create
	// form's row with its refused title still armed for replace-on-type
	// (#8026): while armed the title line renders in the theme's selection
	// mark, so the retained text reads as "type to replace", not ordinary
	// input. The caller wires it, so a render off the event loop reads the
	// form's armed flag through whatever guard that flag lives behind — the
	// same pull the tab pane's isNaming check makes. nil means "no form can
	// be armed": every other render (and every pre-wiring test) is unchanged.
	namingTitleRejected func(*session.Instance) bool

	// now supplies wall time for limit-reset and idle-age labels. Production uses
	// time.Now; deterministic app-model stills replace it through SetNowForTest.
	now func() time.Time
}

// NewInstanceRenderer creates a renderer.
func NewInstanceRenderer() *InstanceRenderer {
	return &InstanceRenderer{now: time.Now}
}

// SetNowForTest replaces the wall clock used by rendered relative-time labels.
// Production leaves the clock installed by NewInstanceRenderer intact.
func (r *InstanceRenderer) SetNowForTest(now func() time.Time) {
	r.now = now
}

// SetWidth sets the effective content width rows render into.
func (r *InstanceRenderer) SetWidth(width int) {
	r.width = width
}

// SetNamePlaceholder sets the instance whose empty-title row shows shadow text,
// and that text (#2470). Passing (nil, "") clears it — the state the renderer
// carries between naming sessions.
func (r *InstanceRenderer) SetNamePlaceholder(inst *session.Instance, text string) {
	r.namingInstance = inst
	r.namePlaceholder = text
}

// SetNamingTitleRejectedCheck wires the predicate that asks, per row at paint
// time, whether it is the create form's row with its refused title still armed
// for replace-on-type (#8026) — the mark that makes the retained text read as
// "type to replace". nil clears it.
func (r *InstanceRenderer) SetNamingTitleRejectedCheck(f func(*session.Instance) bool) {
	r.namingTitleRejected = f
}

// branchIcon is the real terminal branch glyph ⎇ (U+2387), matching the web
// UI (web/src/ui.ts). It previously rendered a Cherokee syllabary letter
// (U+13D7) that merely resembled a branch mark (#1761).
const branchIcon = "⎇"

// ArrowCell returns the (x, y) cell of the ▾/▸ expand/collapse arrow within
// an instance row block rendered at content width w, for mouse hit-testing
// (#1024 R4): detailed blocks retain top padding; collapsed rows have none.
// The arrow follows that row offset, one cell after left padding + the prefix's
// leading space. ok is false at ultra-narrow widths, where Render drops the
// arrow from the prefix entirely (the #646 fallback) — the sidebar registers
// no arrow zone then. Kept next to Render so the prefix layout and the hit
// target can't drift apart; the render test pins them together against actual
// output.
func ArrowCell(w int, detailed bool) (x, y int, ok bool) {
	if w <= 9 {
		return 0, 0, false
	}
	if detailed {
		return 2, 1, true
	}
	return 2, 0, true
}

// instancePrefix renders the display-only tree prefix on instance rows. It
// intentionally does not include the instance's 1-based index (#1494).
func instancePrefix(arrow string, width int) string {
	if width <= 9 {
		return ""
	}
	return fmt.Sprintf(" %s ", arrow)
}

func retainedArchiveLocation(warning string) string {
	const marker = "retained at "
	start := strings.Index(warning, marker)
	if start < 0 {
		return ""
	}
	rest := warning[start:]
	end := len(rest)
	for _, delimiter := range []string{"; skipped paths", "; af skipped"} {
		if index := strings.Index(rest, delimiter); index >= 0 && index < end {
			end = index
		}
	}
	return strings.TrimSpace(rest[:end])
}

// Render renders an instance row. expanded selects the ▾/▸ tree arrow; a
// non-expandable instance (see Expandable) renders a blank arrow cell so its
// title stays aligned with its siblings.
func (r *InstanceRenderer) Render(i *session.Instance, _ int, selected bool, hasMultipleRepos bool, expanded bool) string {
	archiveWarning := i.ArchiveWarning()
	callbackWarning := i.CallbackUnavailable()
	agentConfigSkipped := i.AgentConfigSkipped()
	setupHookFailed := i.SetupHookFailed()
	arrow := nonExpandableArrow
	if Expandable(i) {
		if expanded {
			arrow = expandedArrow
		} else {
			arrow = collapsedArrow
		}
	}
	prefix := instancePrefix(arrow, r.width)
	// The arrow is multibyte, so alignment math below must use the prefix's
	// CELL width, never len(prefix).
	prefixWidth := runewidth.StringWidth(prefix)
	titleS := selectedTitleStyle
	descS := selectedDescStyle
	if !selected {
		titleS = titleStyle
		descS = listDescStyle
	}
	// A create-form row still holding its refused title marks it for
	// replace-on-type (#8026): the naming row is always the rail's selected
	// row, so bold on top of the selected treatment is what distinguishes
	// "retype replaces this" from an ordinary selected title. The armed flag
	// is pulled through the wired predicate so a render off the event loop
	// reads it under the flag's own guard.
	if r.namingTitleRejected != nil && r.namingTitleRejected(i) {
		titleS = titleS.Bold(true)
	}

	// The detail block's bottom padding spaces the branch (or warning) line
	// off the tab children below it; a collapsed row renders no children, so
	// the pad would dangle as an orphaned blank row (#6612).
	if !expanded {
		descS = descS.PaddingBottom(0)
	}

	// Unexpanded, unselected sessions start with one row. The selected group
	// retains its branch and operation details; failures remain visible below.
	if !selected && !expanded {
		titleS = titleS.PaddingTop(0)
	}

	// Status glyph. Read the two axes directly (#1195): a row with ANY in-flight op
	// — create, restore, kill, or archive — is a working/busy state and shows NO
	// status glyph (#1766); otherwise the daemon-owned liveness picks the glyph. The
	// liveness switch is TOTAL — every value is rendered explicitly, no silent
	// default — so adding a Liveness value (LimitReached landed this way, #1146)
	// forces a deliberate choice here. Only a waiting/Ready session gets a (green)
	// dot; every working/busy state renders blankIcon so the columns stay aligned.
	liveness := i.GetLiveness()
	op := i.GetInFlightOp()
	// The agent's attention request (#5461). The guard mirrors the web's
	// hasAttention (web/src/status.ts): the request paints only where the row
	// reads as live — Ready or working, a busy-masked in-flight op included — so
	// a stale projection cannot put it over a dead/lost/archived/limit glyph.
	// The daemon clears the request on those states; this covers a projection
	// that has not caught up.
	att := i.Attention()
	// A committed kill's own state stands in for the liveness it outdates (#8381).
	// An op on the row is newer still, so it draws as any op does.
	killPending := i.KillPendingSnapshot()
	showKill := killPending != nil && op == session.OpNone
	showAttention := att != nil && !showKill &&
		(op != session.OpNone ||
			liveness == session.LiveReady ||
			liveness == session.LiveRunning ||
			liveness == session.LivenessUnset)
	attentionText := ""
	if showAttention {
		attentionText = "needs attention"
		if reason := strings.TrimSpace(att.Reason); reason != "" {
			attentionText += ": " + reason
		}
	}
	var join string
	switch {
	case showKill && liveness != session.LiveArchived:
		join = deadStyle.Render(deadIcon)
	case showAttention:
		// The ask outranks every status glyph the way the web's attention dot
		// replaces the status dot — a Ready row's green returns when the request
		// clears, and the reason rides the detail line below.
		join = needsYouMark(AttentionIcon)
	case op != session.OpNone:
		// The op axis is checked FIRST and DELIBERATELY masks the liveness glyph:
		// an in-flight create/restore is a loading state (nothing, not a spinner —
		// #1766), and this ordering is load-bearing for two cases in particular:
		//   - OpRestoring on a still-Archived instance (rehomed into the live
		//     section, #1210) must NOT draw the ▧ archived glyph — it draws blank.
		//   - a completing op whose liveness already flipped to Ready must NOT draw
		//     the green dot prematurely — the dot appears only once the op clears.
		// Kill/archive keep their [deleting] title prefix below (create/restore add
		// no prefix — a bare, clean loading row).
		join = blankIcon
	default:
		switch liveness {
		case session.LiveRunning:
			join = blankIcon
		case session.LiveReady:
			join = readyStyle.Render(readyIcon)
		case session.LiveDead:
			join = deadStyle.Render(deadIcon)
		case session.LiveLost:
			join = lostStyle.Render(lostIcon)
		case session.LiveArchived:
			join = archivedStyle.Render(archivedIcon)
		case session.LiveLimitReached:
			join = limitStyle.Render(limitIcon)
		case session.LivenessUnset:
			// Serialization sentinel, never a live in-memory value; treated as
			// working — no status glyph.
			join = blankIcon
		}
	}

	// Cut the title if it's too long
	titleText := i.Title
	// Autocreate-name shadow text (#2470): a row being named with an empty title
	// shows the suggested name in muted foreground. The check is exact-empty, not
	// trimmed, so typing any character (a space included) reveals the real title and
	// hides the placeholder — flowing the suggestion through the same truncation and
	// prefix logic below, just recoloured.
	placeholder := i == r.namingInstance && i.Title == "" && r.namePlaceholder != ""
	if placeholder {
		titleText = r.namePlaceholder
		if !selected {
			titleS = titleS.Foreground(placeholderTitleColor)
		}
	}
	if i.Capabilities().Workspace == session.WorkspaceRemote {
		titleText = "[remote] " + titleText
	}
	// A deleting row shows no status glyph (like any working row) but is
	// explicitly marked and dimmed so it reads as "going away", not "busy
	// working" (#844).
	// A lost row is explicitly marked so "tmux vanished under it, no kill on
	// record" (#1108) is readable without decoding the amber dot; the title
	// keeps full contrast — unlike deleting/dead treatments, the session is
	// expected back.
	if liveness == session.LiveLost && !showKill {
		titleText = "[lost] " + titleText
	}
	if op == session.OpKilling || op == session.OpArchiving {
		titleText = "[deleting] " + titleText
		if !selected {
			titleS = titleS.Foreground(InstanceTitleColor)
		}
		// Unselected deleting rows recede together; selection retains ink.
		if !selected {
			descS = descS.Foreground(deletingTitleColor)
		}
	}
	// An archived row (#1028) is dimmed and carries the ▧ archived glyph so it
	// reads as "filed away, restartable" rather than a live session. It
	// deliberately carries NO "[archived] " text prefix: unlike the
	// transient [deleting]/[lost] states, the Archived list is a persistent list
	// the user browses BY NAME, and an 11-char word prefix eats the whole title
	// cell at ordinary sidebar widths (~13 cols), clipping every name to
	// "[archived]..." (#1225). The state is already conveyed three other ways on
	// the same row — the ▧ glyph, the dimming below, and the "▼ Archived (n)"
	// section header — so the name stays full-width like a live row's.
	// A row waiting on your answer keeps full contrast: it is put away, but it
	// is yours to act on.
	if liveness == session.LiveArchived && !selected {
		titleS = titleS.Foreground(InstanceTitleColor)
		descS = descS.Foreground(deletingTitleColor)
	}
	// A usage-limit-blocked row (#1146) is prefixed with a [limit] marker and its
	// reset time when known ("[limit] resets 3pm"), so the sidebar says WHY the
	// session is stalled and roughly when it frees up — retry now with c. The title
	// keeps full contrast (like [lost]): the session is blocked, not gone.
	if liveness == session.LiveLimitReached && !showKill {
		titleText = limitBadgePrefix(i, r.now()) + titleText
	}
	// An incomplete archive stays exceptional after automatic Lost recovery.
	// Unlike an operation toast, this prefix and the retained-source line below
	// are derived on every render from the live snapshot, so they cannot expire.
	if archiveWarning != "" {
		titleText = "[archive incomplete] " + titleText
	}
	// An unreachable row (#5571 W1.3) keeps full contrast like [lost]: the
	// session is expected back, and the marker — deliberately STATIC text, not
	// an animated indicator — says only that af's view of it is unverified.
	// It sits just inside [model changed]: the outage explains why every other
	// prefix on the row may be stale.
	if i.UnreachableSnapshot() != nil && !showKill {
		titleText = "[unreachable] " + titleText
	}
	// A paused row (#5571 W11) reads the same way — static text, full contrast:
	// the sandbox is deliberately suspended, not gone, and the marker says so.
	// "resuming" wins while the wake is in flight so the row says which way the
	// state is moving rather than where it was.
	if p := i.PausedSnapshot(); p != nil && !showKill {
		if i.IsResuming() {
			titleText = "[resuming] " + titleText
		} else {
			titleText = "[paused] " + titleText
		}
	}
	if showKill {
		titleText = "[kill pending] " + titleText
	}
	// A verified post-safety-dialog model change is orthogonal to liveness: the
	// session can keep working and otherwise look healthy. Add it LAST so it is
	// the outermost prefix; narrow rails retain the reason before lower-priority
	// remote/lifecycle context or the title can be clipped (#2307).
	if i.AgentModelChange() != nil {
		titleText = "[model changed] " + titleText
	}
	prefixSepWidth := 0
	if prefix != "" {
		prefixSepWidth = 1
	}
	widthAvail := r.width - 3 - prefixWidth - prefixSepWidth
	if widthAvail <= 0 {
		// No room for any title text at this width; render just the prefix.
		// lipgloss.Place doesn't clip oversize content, so leaving titleText
		// intact here would spill past sidebarW (#646).
		titleText = ""
	} else if runewidth.StringWidth(titleText) > widthAvail {
		// Drop the "…" tail when the container is too narrow to fit it,
		// otherwise runewidth.Truncate returns content wider than widthAvail
		// and lipgloss.Place won't clip the overflow.
		tail := "…"
		if widthAvail < runewidth.StringWidth(tail) {
			tail = ""
		}
		titleText = runewidth.Truncate(titleText, widthAvail, tail)
	}
	// At very narrow widths (sidebarW ≤ 11, r.width ≤ 9) the row would still
	// overflow sidebarW even with the bot's titleText="" fix above:
	// titleStyle.Padding(1,1,0,1) and descStyle's matching horizontal padding
	// each add 2 cells beyond r.width, exceeding the buffer the sidebar
	// carves out below sidebarW. JoinVertical then pads the
	// shorter title row up to the wider branchLine row, so the row spills past
	// the sidebar container. Drop horizontal padding on both styles at narrow
	// widths so the rendered row stays inside sidebarW (#646). Keep the top
	// padding line so the existing test's line indexing still works.
	if r.width <= 9 {
		titleS = titleS.PaddingLeft(0).PaddingRight(0)
		descS = descS.PaddingLeft(0).PaddingRight(0)
	}
	titleContent := titleText
	if prefix != "" {
		titleContent = fmt.Sprintf("%s %s", prefix, titleText)
	}
	// The status glyph is laid out FROM THE RIGHT EDGE, and the title fills what
	// is left (#3614). It reserved its width before too — the title went into
	// width-3 and the glyph was joined after — but by lipgloss.Width, which
	// under-counts clustered content: a title carrying a ZWJ family produced a row
	// the sidebar's own ClampToRect then measured as over-wide, and what a
	// right-to-left clamp cuts off such a row is its TAIL, which is where this
	// glyph lives. RowWithRightAffix does the same reservation in the measure the
	// clamp enforces, so the over-estimate costs a shorter title and the ● stays.
	title := titleS.Render(layout.RowWithRightAffix(titleContent, " "+join, r.width))

	// Use the mutex-guarded accessor so this read (on the renderer
	// goroutine) doesn't race with LocalBackend.Start's write on the
	// instance-creation tea.Cmd goroutine.
	branch := i.GetBranch()
	hasBranch := branch != ""
	// An unstarted local row has no repo yet; an off-box snapshot row never
	// starts on this side but does carry its project (W8.8). An unknown repo
	// just leaves the row unlabelled — it is not an error worth logging on
	// every render.
	offBox := i.Capabilities().Workspace != session.WorkspaceLocalWorktree
	if (i.Started() || offBox) && hasMultipleRepos {
		if repoName, err := i.RepoName(); err == nil && hasBranch {
			branch += fmt.Sprintf(" (%s)", repoName)
		} else if err == nil {
			// No branch to attach the context to; the repo name still
			// disambiguates, but the row must not pick up the branch glyph.
			branch = fmt.Sprintf("(%s)", repoName)
		}
	}

	// An off-box row names where it runs (#5571 W6.4); a local row says nothing
	// extra. The place trails the branch so the branch keeps its leading slot.
	if place := i.Placement().Short(); place != "" {
		if branch != "" {
			branch += " · " + place
		} else {
			branch = place
		}
	}

	// The ⎇ labels the row's branch, so it only leads a row that names one:
	// in front of a bare idle detail or a repo name it would mark a phrase
	// that is not a branch (#4174).
	branchMarker := ""
	if hasBranch {
		branchMarker = branchIcon + "-"
	}

	remainingWidth := r.width
	remainingWidth -= prefixWidth
	remainingWidth -= runewidth.StringWidth(branchMarker)
	remainingWidth-- // for the literal " " in the branchLine format string

	description := branch
	restoreFailed := false
	restoreWaiting := false
	unreachableRow := false
	pausedRow := false
	if p := i.PausedSnapshot(); p != nil {
		// The pause detail leads like the outage detail does (#5571 W11): it
		// explains why nothing on this row is moving — the sandbox is
		// suspended, and every other fact may be as of the pause. "resuming"
		// names the in-flight wake; both render unselected because the state
		// is the row's whole story while it lasts.
		var detail string
		if i.IsResuming() {
			detail = "resuming paused sandbox"
		} else {
			detail = fmt.Sprintf("paused %s", formatPaneChurnAge(p.Since, r.now())+" ago")
			if p.Reason != "" {
				detail += idleDetailSeparator + p.Reason
			}
		}
		if branch != "" {
			description = detail + " · " + branch
		} else {
			description = detail
		}
		pausedRow = true
	}
	if u := i.UnreachableSnapshot(); !pausedRow && u != nil {
		// The outage detail outranks branch and idle detail alike: it explains
		// why every other fact on the row may be stale, so it leads like a
		// restore outcome does and the branch trails it (#5571 W1.3).
		detail := fmt.Sprintf("unreachable %s · %s", formatPaneChurnAge(u.Since, r.now())+" ago", u.Error)
		if attentionText != "" {
			// The request may itself be part of the stale view — the outage
			// leads — but it is still what the daemon reports, so the reason
			// stays on the line rather than hiding until the row re-probes.
			detail += idleDetailSeparator + attentionText
		}
		if branch != "" {
			description = detail + " · " + branch
		} else {
			description = detail
		}
		unreachableRow = true
		descS = descS.Foreground(archiveWarningColor)
	}
	if reason, restoreFailure, restoreWait, churnAt := i.IdleReasonDetailSnapshot(); !unreachableRow && !pausedRow && reason != session.IdleReasonNone {
		detail := idleReasonDetail(reason, churnAt, r.now())
		if reason == session.IdleReasonRestoreGaveUp && restoreFailure != nil {
			detail = restoreFailure.Detail()
			restoreFailed = true
			descS = descS.Foreground(archiveWarningColor)
		}
		if reason == session.IdleReasonRestoreWaitingOnEnvironment && restoreWait != nil {
			// A waiting row is not terminal — it keeps the plain color and
			// clears itself the moment a restore attempt goes through or the
			// failure turns structural — but its detail is as long as the
			// gave-up one, so it takes the same detail-first layout: trailed
			// behind the branch it would never fit at real rail widths.
			detail = restoreWait.Detail()
			restoreWaiting = true
		}
		if branch == "" {
			description = detail
		} else if restoreFailed || restoreWaiting {
			// A restore-outcome row exists to report that outcome — the
			// gave-up row warning-colored and permanent, the waiting row in
			// the plain color until it resolves — so the actionable detail
			// leads and the branch trails it, the exception to the
			// branch-first order.
			description = detail + " · " + branch
		} else {
			// The branch leads so right-truncation eats the idle detail
			// first: this row exists to name the branch, and a leading
			// detail truncated the branch away entirely (#4174).
			description = fitIdleDetail(branch, detail, remainingWidth)
		}
	}
	// The agent's ask (#5461) is the row's actionable fact, so it leads the
	// detail the way the outage and restore-outcome details do and the branch
	// trails. It outranks the ordinary idle detail — the way the web's
	// attention bucket tops operatorKind — but yields to the staleness and
	// restore reports above, which explain the row itself.
	if attentionText != "" && !unreachableRow && !pausedRow && !restoreFailed && !restoreWaiting {
		if branch != "" {
			description = attentionText + idleDetailSeparator + branch
		} else {
			description = attentionText
		}
		descS = descS.Foreground(attentionColor)
	}
	if showKill {
		// Nothing else on the line outlives the kill, so its state replaces it.
		description, branchMarker = killPendingDetail(killPending, r.now()), ""
		remainingWidth = r.width - prefixWidth - 1
		if killPending.Persistent() {
			descS = descS.Foreground(archiveWarningColor)
		}
	}
	// Don't show the branch if there's no space for it; otherwise fit it into
	// remainingWidth. runewidth.Truncate reserves the "…" tail (1 cell) inside
	// remainingWidth itself, so we must NOT subtract for the tail here. The old
	// code subtracted 3 to reserve the ASCII "..." tail — now that the tail is
	// a single cell, that over-reserved 2 cells and mis-truncated at narrow
	// widths (#1772 review).
	if !selected && !expanded && archiveWarning == "" && callbackWarning == "" && len(agentConfigSkipped) == 0 && !restoreFailed && !restoreWaiting && !unreachableRow && !pausedRow && !showKill {
		description = ""
	}
	branchWidth := runewidth.StringWidth(description)
	if remainingWidth <= 0 {
		description = ""
	} else if branchWidth > remainingWidth {
		description = runewidth.Truncate(description, remainingWidth, "…")
	}
	remainingWidth -= runewidth.StringWidth(description)

	// Add spaces to fill the remaining width.
	spaces := ""
	if remainingWidth > 0 {
		spaces = strings.Repeat(" ", remainingWidth)
	}

	branchLine := fmt.Sprintf("%s %s%s%s", strings.Repeat(" ", prefixWidth), branchMarker, description, spaces)

	lines := []string{title}
	var warningTexts []string
	if archiveWarning != "" {
		if location := retainedArchiveLocation(archiveWarning); location != "" {
			// Put the recovery location before the prose-heavy warning. A typical
			// sidebar cannot fit the full bounded report on one line, but it must
			// still show where the complete bytes remain.
			warningTexts = append(warningTexts, location)
		}
		warningTexts = append(warningTexts, archiveWarning)
	}
	if callbackWarning != "" {
		// The cross-surface phrase, verbatim — the picker's JSON, the web banner
		// and this row all name it identically so the user greps one string and
		// finds every place af said it (#5571 W3.1).
		warningTexts = append(warningTexts, session.CallbackUnavailablePrefix+callbackWarning)
	}
	if len(agentConfigSkipped) > 0 {
		// Same cross-surface contract as the callback notice (#6337): the row
		// names every declared config file af could not place, with the reason.
		warningTexts = append(warningTexts, session.AgentConfigSkippedPrefix+strings.Join(agentConfigSkipped, "; "))
	}
	if setupHookFailed != "" {
		// Same cross-surface contract again (#6667): the row names the failed
		// setup_commands entry and the retained output log.
		warningTexts = append(warningTexts, session.SetupHookFailedPrefix+setupHookFailed)
	}
	if len(warningTexts) == 0 {
		if description != "" {
			lines = append(lines, descS.Render(branchLine))
		}
	} else {
		// Move the ordinary description's bottom padding to the warning so the
		// notice is part of the same row block rather than separated by whitespace.
		if description != "" {
			lines = append(lines, descS.PaddingBottom(0).Render(branchLine))
		}
		for index, warningText := range warningTexts {
			glyph := "  "
			if index == 0 {
				glyph = "⚠ "
			}
			warningPrefix := strings.Repeat(" ", prefixWidth) + glyph
			warningWidth := r.width - runewidth.StringWidth(warningPrefix)
			if warningWidth <= 0 {
				warningText = ""
			} else if runewidth.StringWidth(warningText) > warningWidth {
				warningText = runewidth.Truncate(warningText, warningWidth, "…")
			}
			warningStyle := descS.Foreground(archiveWarningColor)
			if index < len(warningTexts)-1 {
				warningStyle = warningStyle.PaddingBottom(0)
			}
			lines = append(lines, warningStyle.Render(warningPrefix+warningText))
		}
	}

	// Join title and subtitle in the CONTRACT measure. lipgloss pads every line of
	// a stacked block out to its widest by lipgloss.Width, which would put back
	// exactly the cells RowWithRightAffix just took off the clustered title row —
	// and the clamp downstream would then cut the tail, and the glyph with it
	// (#3614).
	text := layout.JoinVertical(lines...)

	return text
}

// idleReasonDetail renders only the mechanically established vocabulary from
// session.IdleReason. The elapsed suffix is explicitly since the last OBSERVED
// pane churn; it does not claim the agent answered, finished, or became wedged.
// idleDetailSeparator joins the branch to its idle detail, and the idle
// detail's own segments to each other (see idleReasonDetail).
const idleDetailSeparator = " · "

// fitIdleDetail composes the branch-led row "branch · detail" within width
// cells, but trims the idle detail by whole " · "-separated segments rather
// than by rune: the reason label ("pane changed") is the smallest unit that
// still says something, and cutting inside one produced a bare "· …" or a
// one-word "pane …" that reads as a rendering glitch (#4956). The longest run
// of leading segments that fits is kept; when not even the label fits, the
// detail is dropped and the branch renders alone, left to the caller's
// ordinary truncation.
func fitIdleDetail(branch, detail string, width int) string {
	if detail == "" {
		return branch
	}
	segments := strings.Split(detail, idleDetailSeparator)
	for keep := len(segments); keep > 0; keep-- {
		candidate := branch + idleDetailSeparator + strings.Join(segments[:keep], idleDetailSeparator)
		if runewidth.StringWidth(candidate) <= width {
			return candidate
		}
	}
	return branch
}

func idleReasonDetail(reason session.IdleReason, churnAt, now time.Time) string {
	label := reason.Label()
	if label == "" {
		return ""
	}
	detail := label
	if !churnAt.IsZero() {
		age := formatPaneChurnAge(churnAt, now) + " ago"
		if reason == session.IdleReasonSettledAfterPaneChange {
			detail += " · " + age
		} else {
			detail += " · pane changed " + age
		}
	}
	return detail
}

func formatPaneChurnAge(churnAt, now time.Time) string {
	return session.CompactAge(now.Sub(churnAt))
}

// activeTabMarker names the tab shown in the pane even when the rail cursor
// previews another tab. Reserve it before truncating the label.
const activeTabMarker = " · open"

// deadTabMarker names a SHELL tab whose exit is stamped (#7944) — proven
// absence of its tmux session, stamped by the daemon's async probe pass. It
// replaces activeTabMarker — a dead tab open in a pane still reads dead,
// because its session is gone and " · open" on it would repeat exactly the
// live-looking lie the bug reported. Reserve it before truncating the label,
// same as the live marker.
const deadTabMarker = " · dead"

// RenderTab renders one tab child row of an expanded instance: an indented
// ├/└ connector, the 1-based slot number (matching the 1-9 jump keys), the
// tab's label, and the activeTabMarker on the tab the content pane is
// showing — or the deadTabMarker on a tab whose exit is recorded, whether or
// not a pane shows it. selected highlights the row under the tree cursor.
//
// When the row overflows, the LABEL is what gets truncated: the marker is
// reserved so an active tab always reads as active. See the truncation comment
// below.
func (r *InstanceRenderer) RenderTab(label string, oneBased int, isLast, selected, active, dead bool) string {
	connector := "├"
	if isLast {
		connector = "└"
	}
	marker := ""
	switch {
	case dead:
		marker = deadTabMarker
	case active:
		marker = activeTabMarker
	}
	prefix := fmt.Sprintf("%s%s %d ",
		strings.Repeat(" ", runewidth.StringWidth(instancePrefix(expandedArrow, r.width))),
		connector, oneBased)
	body := prefix + label
	if r.width > 0 && runewidth.StringWidth(body+marker) > r.width {
		// Same narrow-width handling as the instance rows: drop the "…" tail
		// when it would itself overflow, since the row is placed, not clipped.
		tail := "…"
		if r.width < runewidth.StringWidth(tail) {
			tail = ""
		}
		// Spend the overflow on the NAME, not on the marker (#1983): content
		// elides, indicators don't. Truncating the whole row right-to-left dropped
		// the trailing " · open" first, and that marker is the only thing distinguishing
		// an active tab — tabRowActiveStyle is deliberately identical to
		// tabRowStyle — so an active tab with a long name rendered byte-identically
		// to an inactive one while the tab bar's header still called it active. The
		// marker is not decoration; it is the answer to "which tab am I on?".
		//
		// This row is the one place in the sidebar that puts an indicator to the
		// RIGHT of elastic content, which is why it is the one that broke. Every
		// other affordance is either left-anchored, so right-to-left truncation eats
		// the content first (the ⎇ branch icon, the [limit] title badge, the ▲/▼
		// "N more" arrow, the tab-kind glyph, this row's own slot number), or is
		// right-anchored but explicitly reserved — the instance row's status glyph,
		// which Render keeps by placing the title in width-3 and joining the glyph
		// after. Reserve the width here for the same reason.
		//
		// Measured in cells, not runes: a tab name may hold double-width runes (a
		// process tab is named after its command, a web tab after a session title;
		// neither is guaranteed ASCII).
		if avail := r.width - runewidth.StringWidth(prefix) - runewidth.StringWidth(marker); avail > 0 {
			body = prefix + runewidth.Truncate(label, avail, tail)
		} else {
			// At tight widths the connector yields before the named state cue.
			body = runewidth.Truncate(prefix, max(0, r.width-runewidth.StringWidth(marker)), "")
		}
	}
	style := tabRowStyle
	if active {
		style = tabRowActiveStyle
	}
	if selected {
		style = tabRowSelectedStyle
	}
	pad := 1
	if r.width <= 9 {
		// Match the instance rows' narrow-width padding drop (#646) so the row
		// stays inside the sidebar container.
		pad = 0
	}
	// The marker's width is reserved in the measure the sidebar's clamp enforces
	// (#3614), for the same reason the instance row's ● status glyph is — but the
	// marker stays NEXT TO the name, which is where a tmux-style active cue
	// belongs. lipgloss.Place used to pad this row out in lipgloss's measure, which
	// under-counts a clustered label — a tab is named after a session title or a
	// process command, neither guaranteed ASCII — so the row reached the clamp
	// looking over-wide and the clamp took its tail, which is exactly the marker
	// the reservation above exists to protect.
	return style.Padding(0, pad).Render(
		layout.RowKeepingTail(body, marker, r.width))
}
