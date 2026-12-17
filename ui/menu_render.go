package ui

// menu_render.go holds the status bar's hint rendering: the width-driven hint
// shedding (hintDropOrder / restingHintDropOrder), the hint-row layout (String /
// renderHints), the paired-key chip collapsing (hintPairs), and the click-zone
// geometry (centerStart / appendHintSpan). It was split out of menu.go so that
// the option-set policy (menu.go) and the rendering policy (here) stay under the
// file-length lint separately (#1145).

import (
	"math"
	"strings"

	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/layout/zones"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"
)

// centerStart is where centered content of the given size starts inside a
// box: lipgloss.Place(…, Center, …) computes left = gap - round(gap·0.5), and
// the hint zones must land on exactly the cells Place put the hints on.
func centerStart(box, content int) int {
	gap := box - content
	if gap <= 0 {
		return 0
	}
	return gap - int(math.Round(float64(gap)*0.5))
}

// hintDropOrder lists the options that may be dropped when the hint row is
// wider than the status bar, least valuable first; options in the same inner
// slice drop together, because half of a pair is not a hint anyone can act on.
// For the scroll pair that is now structural as well as editorial: the two
// render as one chip (hintPairs), so dropping one alone would leave a chip
// naming a key the row is no longer offering.
//
// The full instance row is wider than common terminals, so something has to go
// — and before this priority existed the CLAMP
// decided, silently cutting the RIGHT edge, i.e. `? help` and `q quit` first:
// exactly the hints a lost user needs (#1083 play-test). New, help and quit
// remain visible. Delete sheds only below the minimum; `n new` is the tree-focus
// affordance, help/quit are the global escape hatches, and `D delete session` is the
// selected-instance affordance the containerized TUI driver uses to distinguish
// a real row cursor from the sticky single-instance display selection (#1174/#1422
// redo).
//
// The naming row used to be absent from this list because it was short. #1936
// added its initial-prompt hint, taking it from ~62 to ~78 cells — wide enough
// to overflow an 80-column bar once the bar has any padding, at which point the
// clamp would cut `esc cancel` off the right edge. So the prompt hint leads the
// list: it advertises an OPTIONAL field, and losing it costs a user far less
// than losing the way out of the form. Submit/change-program/cancel stay absent
// — those are the form's three load-bearing verbs.
//
// #1933's backend hint took the same row to 95 cells, so it sheds BEFORE the
// prompt hint — deliberately, and not because it matters less in the abstract.
// An 80-column bar can advertise exactly one of the two, #1936 committed that it
// would be the prompt (TestMenuNewInstanceDropsPromptHintBeforeTheWayOut pins the
// 80-column case), and taking an affordance away from users who already have it is
// worse than a new field arriving unadvertised at that one width. The field itself
// still works when its hint is shed, and the help overlay names every field
// at every width so the narrow case is not a dead end.
//
// #3844's account hint takes the row to 112 and sheds FIRST, by the same rule
// applied once more: it is the newest of the optional fields, so shedding it is
// the only drop that takes nothing away from a user who already had it.
//
// #8449's checkout toggle sheds before all of them, for the same reason: it is
// the newest optional field. Its "✓" variant still shows whenever the bar has
// room, and the help overlay names the key at every width.
var hintDropOrder = [][]keys.KeyName{
	{keys.KeySetInPlace, keys.KeyEditInPlace},
	{keys.KeySetAccount, keys.KeyEditAccount},
	{keys.KeySetBackend, keys.KeyEditBackend},
	{keys.KeySetPrompt, keys.KeyEditPrompt},
	// R rename tab is the newest affordance on the instance row, so it sheds
	// before every hint that already lived there — the same rule the
	// account/backend/prompt hints above follow: a new chip arriving
	// unadvertised at narrow widths costs less than evicting an affordance a
	// user already has. The key still works when its hint is shed, and the
	// help overlay names it at every width.
	{keys.KeyRenameTab},
	{keys.KeyShiftUp, keys.KeyShiftDown},
	// The tab-move pair sheds right after the scroll pair: it advertises a
	// convenience the other surfaces also carry, so a narrow bar loses nothing
	// the user cannot still reach — the roster keeps its order, and the
	// drag/CLI paths remain.
	{keys.KeyMoveTabLeft, keys.KeyMoveTabRight},
	{keys.KeyAttach},
	{keys.KeySearch},
	{keys.KeyHooks},
	{keys.KeyArchive},
	{keys.KeyRestore},
	{keys.KeyEnter},
	{keys.KeyTab},
	{keys.KeyPanePrev, keys.KeyPaneNext},
	{keys.KeyOpenPane, keys.KeySplitPane, keys.KeyHidePane},
	{keys.KeyJumpTab},
	{keys.KeyCloseTab},
	{keys.KeyNewTab},
	// The two usage-limit actions shed LAST, and only after everything else has
	// gone (#2085). They appear on one state — a session stuck at a provider
	// wall — and on that row they are the only hints that address why the user is
	// looking at it, so tab/pane discovery goes first and these two outlast it.
	// Handoff before retry: retry is the primary action, handoff its alternative.
	//
	// They are IN this list at all because they have to be. `c retry` used
	// to be absent, which read as "never drop it" but actually meant the row had
	// no give left once everything below it was gone — so at ~45 cells it rendered
	// 48 cells into the bar and the exact-rect clamp cut the RIGHT edge, taking
	// `? help` and `q quit` with it. That is precisely the failure #1083 built
	// this priority list to prevent, re-entered through the one row the list did
	// not cover. Being droppable-last keeps them through every width where they
	// fit and lets the row degrade honestly below that, instead of overflowing.
	//
	// Why not shed help/quit instead, to keep retry/handoff at any width: the
	// floor forbids it. new+delete+help+quit is 42 cells; adding retry+handoff
	// needs 71. Below ~71 something in that set must go, and #1083 settled which
	// — help and quit are the escape hatches a lost user needs most, and they are
	// deliberately absent from this list entirely.
	{keys.KeyHandoff},
	{keys.KeyLimitRetry},
	// `!` sheds with the state verbs, just ahead of the destructive floor: on
	// the attention row it is the only hint that answers why the row is marked
	// (#8449 TP-1), and the shed only takes the advertisement — the verb and
	// the mark both still work.
	{keys.KeyDismissAttention},
	{keys.KeyAnswerQuestion},
	// Below the 42-cell minimum, keep new/help/quit visible; the full
	// Delete session label remains available in general help.
	{keys.KeyKill},
}

// restingHintDropOrder is the compact resting-row menu's shed order (#4755
// review): `r restore` is the one verb that row exists to offer, so it sheds
// LAST — after delete, the conditional handoff retry, and `s open pane`
// (#5260). The pane hint is a Lost/Dead row's second verb — the diagnostic
// surface that row alone keeps — so it outlives everything except restore;
// on an archived row it is not offered at all and this slot is a no-op. The
// shared order above serves the live row, where restore is an early shed and
// delete the last; applied to the resting menu it hid the primary hint at
// realistic widths while keeping `D`. n/?/q stay the undroppable floor, as
// everywhere.
var restingHintDropOrder = [][]keys.KeyName{
	{keys.KeyKill},
	{keys.KeyLimitRetry},
	{keys.KeyOpenPane},
	{keys.KeyRestore},
}

func (m *Menu) String() string {
	if m.width <= 0 || m.height <= 0 {
		return ""
	}
	if m.statusText != "" {
		line := menuStyle.Render(fitLine(m.statusText, m.width))
		return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, line)
	}

	// Keep context-specific hints within the bar width, dropping options
	// in priority order and re-render. Whatever still doesn't fit after the
	// drop list is exhausted is clamped by the status bar as before.
	drop := make(map[keys.KeyName]bool)
	line, spans := m.renderHints(drop)
	for _, ks := range m.dropOrder {
		if lipgloss.Width(line) <= m.width {
			break
		}
		for _, k := range ks {
			drop[k] = true
		}
		line, spans = m.renderHints(drop)
	}

	// Interactive mode hides the rail, so the bar carries the fleet attention
	// count the Sessions header otherwise owns (#8449 TP-4) — the web's drawer
	// count, in the same words. It lives inside whatever cells the hints left;
	// it never crowds the escape hatch it trails.
	if m.interactive && m.attentionCount > 0 {
		if avail := m.width - lipgloss.Width(line); avail > 0 {
			line += attentionMenuStyle.Render(
				runewidth.Truncate(attentionCountSuffix(m.attentionCount), avail, ""))
		}
	}

	// Register a click zone per surviving hint (#1024 R4), on the exact
	// cells lipgloss.Place is about to center the row onto.
	if m.zones != nil {
		x0 := m.origin.X + centerStart(m.width, lipgloss.Width(line))
		y := m.origin.Y + centerStart(m.height, 1)
		for _, span := range spans {
			m.zones.Register(zones.StatusHint(span.key),
				layout.Rect{X: x0 + span.x, Y: y, W: span.w, H: 1})
		}
	}

	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, line)
}

// hintSpan is one rendered hint's horizontal extent within the (un-centered)
// hint row: x is the printable-cell offset where its key text starts, w spans
// through the end of its description. key is the binding's primary key
// string — the StatusHint zone id payload, i.e. what a click "presses".
type hintSpan struct {
	key  string
	x, w int
}

// hintPairs are adjacent options the row renders as ONE chip, keyed by the
// leading option. Both bindings in a pair carry the identical description, so
// printing each on its own spent 44 cells saying one thing twice —
// `ctrl+u scroll pane · ctrl+d scroll pane` — in a row that sheds hints by
// width (#2580). The chip is `ctrl+u/ctrl+d scroll pane`, the form the help
// overlay already uses for this pair.
//
// The glyphs come from the effective bindings rather than a pinned helpLabel:
// helpLabel covers only the DEFAULT binding by design, so a [keys] rebind of
// scroll_up would have shown a label naming a key that no longer scrolls.
var hintPairs = map[keys.KeyName]keys.KeyName{
	keys.KeyShiftUp:     keys.KeyShiftDown,
	keys.KeyMoveTabLeft: keys.KeyMoveTabRight,
}

// renderHints renders the option row, skipping dropped options, and reports
// each rendered hint's cell extent for the click zones. Separators follow
// group membership of the options actually rendered: a middle dot within a
// group, a vertical bar between groups.
func (m *Menu) renderHints(drop map[keys.KeyName]bool) (string, []hintSpan) {
	groupOf := func(i int) int {
		for gi, g := range m.groups {
			if i >= g.start && i < g.end {
				return gi
			}
		}
		return -1
	}

	var s strings.Builder
	var spans []hintSpan
	col := 0
	write := func(chunk string) {
		s.WriteString(chunk)
		col += lipgloss.Width(chunk)
	}
	prevGroup := -1
	first := true
	skip := -1
	for i, k := range m.options {
		if drop[k] || i == skip {
			continue
		}
		binding := keys.GlobalKeyBindings[k]

		// A fully-suppressed binding advertises a key no press can hit — its
		// Help().Key is "" once keys.buildMaps shrinks its active keys to zero
		// (an override taking the action's only default, #1461). Render nothing
		// rather than an empty-glyph chip; a surviving partner, if any, falls
		// through to a normal single-key hint below. This mirrors appendHintSpan,
		// which already registers no click zone for a zero-key binding.
		if len(binding.Keys()) == 0 {
			continue
		}

		// A pair collapses only when its partner is the very next option, still
		// rendered, still pressable, and in the same group — otherwise the chip
		// would claim a key the row is not actually offering (or collapse over
		// an empty partner glyph, leaving a dangling slash).
		partner, paired := hintPairs[k]
		if paired {
			paired = i+1 < len(m.options) && m.options[i+1] == partner &&
				!drop[partner] && groupOf(i) == groupOf(i+1) &&
				len(keys.GlobalKeyBindings[partner].Keys()) > 0
		}

		var (
			localActionStyle = actionGroupStyle
			localKeyStyle    = keyStyle
			localDescStyle   = descStyle
		)
		if m.keyDown == k {
			localActionStyle = localActionStyle.Underline(true)
			localKeyStyle = localKeyStyle.Underline(true)
			localDescStyle = localDescStyle.Underline(true)
		}

		group := groupOf(i)
		inActionGroup := group >= 0 && m.groups[group].isAction

		if !first {
			if group != prevGroup {
				write(sepStyle.Render(verticalSeparator))
			} else {
				write(sepStyle.Render(separator))
			}
		}
		first = false
		prevGroup = group

		keyText, descText := localKeyStyle, localDescStyle
		if inActionGroup {
			keyText, descText = localActionStyle, localActionStyle
		}

		start := col
		if paired {
			// Each key claims the cells of its OWN glyph, so collapsing the pair
			// costs neither of them its click target and a click still presses
			// the key printed under the pointer. The shared description belongs
			// to both and is claimed by neither.
			partnerBinding := keys.GlobalKeyBindings[partner]
			write(keyText.Render(binding.Help().Key))
			spans = appendHintSpan(spans, binding, start, col-start)
			write(keyText.Render("/"))
			partnerStart := col
			write(keyText.Render(partnerBinding.Help().Key))
			spans = appendHintSpan(spans, partnerBinding, partnerStart, col-partnerStart)
			write(" ")
			write(descText.Render(binding.Help().Desc))
			skip = i + 1
			continue
		}

		write(keyText.Render(binding.Help().Key))
		write(" ")
		write(descText.Render(binding.Help().Desc))
		// KeyJumpTab's "1-9" chip names nine keys, not one action — it gets
		// no click zone. Everything else is clickable by its primary key.
		if k != keys.KeyJumpTab {
			spans = appendHintSpan(spans, binding, start, col-start)
		}
	}

	return menuStyle.Render(s.String()), spans
}

// appendHintSpan records a clickable extent for a binding, keyed by its primary
// key string — what a click on those cells "presses". A binding with no keys
// registers nothing rather than a zone that presses "".
func appendHintSpan(spans []hintSpan, binding key.Binding, x, w int) []hintSpan {
	bkeys := binding.Keys()
	if len(bkeys) == 0 {
		return spans
	}
	return append(spans, hintSpan{key: bkeys[0], x: x, w: w})
}
