package tree

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/sachiniyer/agent-factory/session"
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
//   - QuestionMark: the request stands for an open `af ask` question to the
//     human (#8448). It leads the row's detail line, not the status slot: the
//     slot keeps the "!" every request wears, so the needs-you count, the
//     filter and the `!` key read one mark, and the "?" says which kind it is.
const (
	AttentionIcon = "! "
	QuestionMark  = "? "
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
