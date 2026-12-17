package keys

// Key-spec rendering and normalization: how a binding's key strings are
// displayed (config spelling, compact help label) and how a [keys] config
// spec is validated and normalized. Split out of keys.go (#1145).

import (
	"strings"
	"unicode/utf8"
)

// displayKeys renders runtime keys as config spellings, or compact help labels.
// It always allocates a new list so introspection cannot mutate dispatch keys.
func displayKeys(keyList []string, compact bool) []string {
	parts := make([]string, len(keyList))
	for i, k := range keyList {
		parts[i] = k
		if display, ok := keyDisplayNames[k]; ok {
			parts[i] = display.config
			if compact {
				parts[i] = display.compact
			}
		}
	}
	return parts
}

// helpLabelFor supplies both the help overlay and menu hints.
func helpLabelFor(keyList []string) string {
	return strings.Join(displayKeys(keyList, true), "/")
}

// HelpLabel is the help and menu label for keyList, for a caller that narrows a
// binding's keys and must relabel what is left.
func HelpLabel(keyList []string) string { return helpLabelFor(keyList) }

func normalizeKeySpec(s string) (string, bool) {
	if s == "" || strings.ContainsAny(s, " \t\n") {
		return "", false
	}
	rest := s
	var ctrl, alt, shift bool
	for {
		switch {
		case strings.HasPrefix(rest, "ctrl+"):
			if ctrl {
				return "", false
			}
			ctrl = true
			rest = rest[len("ctrl+"):]
		case strings.HasPrefix(rest, "alt+"):
			if alt {
				return "", false
			}
			alt = true
			rest = rest[len("alt+"):]
		case strings.HasPrefix(rest, "shift+"):
			if shift {
				return "", false
			}
			shift = true
			rest = rest[len("shift+"):]
		default:
			// Bubble Tea represents Ctrl/Shift on named keys as distinct
			// KeyTypes, not arbitrary modifier flags. Reject combinations it
			// cannot emit; Alt can prefix every supported KeyType.
			if namedKeys[rest] && !namedKeyModifiersSupported(rest, ctrl, shift) {
				return "", false
			}
			if rest == "space" {
				if ctrl {
					rest = "@"
				} else {
					rest = " "
				}
			}
			if !namedKeys[rest] && utf8.RuneCountInString(rest) != 1 {
				return "", false
			}
			// Bubble Tea's Key has no Shift field: for rune input (KeyRunes) it
			// writes the rune verbatim, so Shift+A is emitted as "A", never
			// "shift+a". Only dedicated KeyShift*/KeyCtrlShift* named KeyTypes
			// spell "shift+", and those are already gated by the named-key guard
			// above. Reject shift on a plain rune so the binding is not installed
			// under a spelling Bubble Tea cannot emit (#4040).
			if shift && !namedKeys[rest] {
				return "", false
			}
			var b strings.Builder
			if alt {
				b.WriteString("alt+")
			}
			if ctrl {
				b.WriteString("ctrl+")
			}
			if shift {
				b.WriteString("shift+")
			}
			b.WriteString(rest)
			return b.String(), true
		}
		if rest == "" {
			return "", false
		}
	}
}

// IsDeadShiftRuneSpec reports whether s is a shift+-bearing plain-rune key spec
// that normalizeKeySpec rejects because Bubble Tea can never emit it: the Key
// struct has no Shift field, so for rune input (KeyRunes) it writes the rune
// verbatim — Shift+A is emitted as "A", never "shift+a" — and only the
// dedicated KeyShift*/KeyCtrlShift* named KeyTypes spell "shift+". The load
// path warns and skips these (#4599, "warn now, reject later") so a config
// that already contains one upgrades without refusing to start over a binding
// that was already inert; the write path (`af config set keys`, via
// ValidateOverrides) still rejects a NEW one. The predicate mirrors
// normalizeKeySpec's guard order so it returns true only for the exact case
// the shift guard catches, not for the unrelated rejections around it (an
// unsupported named-key combo like shift+space, a malformed spec like "qq", or
// a reachable spec like "ctrl+a" or "shift+up").
func IsDeadShiftRuneSpec(s string) bool {
	if s == "" || strings.ContainsAny(s, " \t\n") {
		return false
	}
	rest := s
	var ctrl, alt, shift bool
	for {
		switch {
		case strings.HasPrefix(rest, "ctrl+"):
			if ctrl {
				return false
			}
			ctrl = true
			rest = rest[len("ctrl+"):]
		case strings.HasPrefix(rest, "alt+"):
			if alt {
				return false
			}
			alt = true
			rest = rest[len("alt+"):]
		case strings.HasPrefix(rest, "shift+"):
			if shift {
				return false
			}
			shift = true
			rest = rest[len("shift+"):]
		default:
			if namedKeys[rest] && !namedKeyModifiersSupported(rest, ctrl, shift) {
				return false
			}
			if rest == "space" {
				if ctrl {
					rest = "@"
				} else {
					rest = " "
				}
			}
			if !namedKeys[rest] && utf8.RuneCountInString(rest) != 1 {
				return false
			}
			return shift && !namedKeys[rest]
		}
		if rest == "" {
			return false
		}
	}
}

// Mirrors the modified KeyTypes in Bubble Tea v1's key.go. The table test
// checks every namedKeys entry and modifier combination against Key.String.
func namedKeyModifiersSupported(name string, ctrl, shift bool) bool {
	if !ctrl && !shift {
		return true
	}
	switch name {
	case "up", "down", "left", "right", "home", "end":
		return true
	case "pgup", "pgdown", "space":
		return !shift
	case "tab":
		return !ctrl
	default:
		return false
	}
}
