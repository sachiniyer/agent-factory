package tree

import "github.com/mattn/go-runewidth"

// fitNameAndBadge is the rail's one row-budget rule for a name that shares its
// cells with a state badge (#6424, #8117). The name keeps a guaranteed share of
// avail: all of it when it is short, two thirds when it is long. The badge gives
// way first, stepping down through forms (longest first) until one fits beside
// that share; the last form is used even when it does not, so a badge that must
// never vanish ends its list with a short form, and one that may yield to a
// status glyph ends it with "". The name then truncates into whatever the chosen
// badge leaves.
//
// Without the share, a limit row's "[limit] resets Nov 1 9am " ate the whole
// title cell and five limited rows read identically, and the active tab's
// " · open" cut its own label to "Ter…".
func fitNameAndBadge(name string, forms []string, avail int) (string, string) {
	if len(forms) == 0 {
		forms = []string{""}
	}
	nameW := runewidth.StringWidth(name)
	share := min(nameW, max(0, (2*avail+2)/3))
	badge := forms[len(forms)-1]
	for _, f := range forms {
		if runewidth.StringWidth(f)+share <= avail {
			badge = f
			break
		}
	}
	room := avail - runewidth.StringWidth(badge)
	if nameW <= room {
		return name, badge
	}
	tail := "…"
	if room < runewidth.StringWidth(tail) {
		tail = ""
	}
	return runewidth.Truncate(name, max(0, room), tail), badge
}
