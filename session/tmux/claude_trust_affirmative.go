package tmux

import (
	"slices"
	"strings"
)

// claudeTrustAffirmativeLabels are the affirmative row as each form of the
// dialog paints it. In a git worktree, which is where af starts a session,
// 2.1.341 paints "Yes, I trust this folder and its repository", and 2.1.353 on
// paint "Yes, I trust this repository" under a "Trust this repository?" title
// (#8801).
var claudeTrustAffirmativeLabels = []string{
	claudeTrustAffirmativeLabel,
	"Yes, I trust this folder and its repository",
	"Yes, I trust this repository",
}

// claudeTrustIsAffirmative reports whether label is one of
// claudeTrustAffirmativeLabels exactly.
func claudeTrustIsAffirmative(label string) bool {
	return slices.Contains(claudeTrustAffirmativeLabels, label)
}

// claudeTrustAffirmativeBegunBy reports whether some affirmative label begins
// with label: the row as far as a paint or a narrow pane left it.
func claudeTrustAffirmativeBegunBy(label string) bool {
	for _, affirmative := range claudeTrustAffirmativeLabels {
		if strings.HasPrefix(affirmative, label) {
			return true
		}
	}
	return false
}

// claudeTrustAffirmativeEndedBy reports whether some affirmative label ends
// with tail.
func claudeTrustAffirmativeEndedBy(tail string) bool {
	for _, affirmative := range claudeTrustAffirmativeLabels {
		if strings.HasSuffix(affirmative, tail) {
			return true
		}
	}
	return false
}

// claudeTrustAffirmativeSquashedIn reports whether squashed text, as
// claudeSquash leaves it, holds an affirmative label.
func claudeTrustAffirmativeSquashedIn(text string) bool {
	for _, affirmative := range claudeTrustAffirmativeLabels {
		if strings.Contains(text, claudeSquash(affirmative)) {
			return true
		}
	}
	return false
}

// claudeTrustAffirmativeIn reports whether text holds an affirmative label.
func claudeTrustAffirmativeIn(text string) bool {
	for _, affirmative := range claudeTrustAffirmativeLabels {
		if strings.Contains(text, affirmative) {
			return true
		}
	}
	return false
}
