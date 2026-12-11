package tmux

import (
	"regexp"
	"slices"
	"strings"
)

// Two codex screens af never answers and must never type into (#8341). Each
// takes a typed prompt as an answer: the hooks review commits an option on a
// digit and on Enter, and the approval overlay approves on "y" or "p" and on
// the Enter that ends every delivery. Before these readers neither one was
// recognized, its line-leading "›" row read as the composer, and a delivered
// prompt landed in it.
//
// Both are ListSelectionViews, which hide the terminal cursor while the
// composer shows one (measured on codex-cli 0.174.0: cursor_flag 0 on each
// screen, 1 on the composer). CheckAndHandleTrustPrompt pairs each reader
// with that hidden-cursor oracle, as it does the directory-trust tail holds,
// so the same words quoted above a live composer never hold. Neither reader
// sends a key: there is no row af may choose on the user's behalf. The
// unattended path for each is the launch command's own opt-in —
// --dangerously-bypass-hook-trust for the review, an approval policy of never
// (-a never, or --dangerously-bypass-approvals-and-sandbox) for the overlay —
// which af passes through and never adds.
//
// The wording below is upstream's, whitespace-stripped the way
// compactCodexTrustPane strips the pane, and identical at rust-v0.171.0,
// rust-v0.174.0, rust-v0.177.2 and rust-v0.179.0-alpha.1
// (codex-rs/tui/src/startup_hooks_review.rs and
// codex-rs/tui/src/bottom_pane/approval_overlay.rs).

// The startup hooks review (StartupDialog::Hooks):
//
//	Hooks need review
//	1 hook is new or changed.
//	Hooks can run outside the sandbox after you trust them.
//	[Trusting hooks...]
//	[Failed to trust hooks: <error>]
//
//	› 1. Review hooks
//	  2. Trust all and continue
//	  3. Continue without trusting (hooks won't run)
//
//	enter confirm · esc skip
//
// While a "Trust all" write runs, the rows lose their numbers and the footer
// is not painted.
const (
	codexHooksReviewHeader   = "Hooksneedreview"
	codexHooksReviewSandbox  = "Hookscanrunoutsidethesandboxafteryoutrustthem."
	codexHooksReviewTrusting = "Trustinghooks..."
	codexHooksReviewFailed   = "Failedtotrusthooks:"
	codexHooksReviewFooter   = "enterconfirm·escskip"
)

var codexHooksReviewOptions = []string{
	"Reviewhooks",
	"Trustallandcontinue",
	"Continuewithouttrusting(hookswon'trun)",
}

// codexHooksReviewCounts is the count line after its digits, in each number.
var codexHooksReviewCounts = []string{"hookisneworchanged.", "hooksareneworchanged."}

// codexScreenStep is one reader step's outcome on the rest of the pane.
type codexScreenStep int

const (
	// codexStepMatched: the step's row is whole; read on after it.
	codexStepMatched codexScreenStep = iota
	// codexStepPainting: the pane ends inside the step's row.
	codexStepPainting
	// codexStepMismatch: the pane shows something the screen does not paint.
	codexStepMismatch
)

// codexConsumeRow reads one row of alternatives off the front of rest.
func codexConsumeRow(rest string, alts ...string) (string, codexScreenStep) {
	for _, alt := range alts {
		if strings.HasPrefix(rest, alt) {
			return rest[len(alt):], codexStepMatched
		}
	}
	for _, alt := range alts {
		if strings.HasPrefix(alt, rest) {
			return "", codexStepPainting
		}
	}
	return rest, codexStepMismatch
}

// codexHooksReviewOptionRows is option row i in every form it is painted:
// selected or not, numbered or (while trusting) not.
func codexHooksReviewOptionRows(i int) []string {
	label := codexHooksReviewOptions[i]
	number := string(rune('1'+i)) + "."
	return []string{"›" + number + label, number + label, "›" + label, label}
}

// codexHooksReviewOf reports whether the pane's last content is codex's
// startup hooks review, whole or still painting: its header at the start of
// a line, then nothing but the screen's own rows, in order, at any width,
// with nothing after its footer. Content after a whole footer is output that
// continued past a quoted copy, not the live screen.
func codexHooksReviewOf(content string) bool {
	p := compactCodexTrustPane(content)
	at := lastCodexLineAnchored(p, codexHooksReviewHeader)
	if at < 0 {
		return false
	}
	return codexHooksReviewRest(p, at+len(codexHooksReviewHeader))
}

func codexHooksReviewRest(p codexTrustPane, from int) bool {
	rest := p.flat[from:]
	// The count line: digits, then the sentence in its number.
	digits := len(rest) - len(strings.TrimLeft(rest, "0123456789"))
	if digits == len(rest) {
		return true
	}
	if digits == 0 {
		return false
	}
	rest, step := codexConsumeRow(rest[digits:], codexHooksReviewCounts...)
	if step != codexStepMatched {
		return step == codexStepPainting
	}
	if rest, step = codexConsumeRow(rest, codexHooksReviewSandbox); step != codexStepMatched {
		return step == codexStepPainting
	}
	if next, step := codexConsumeRow(rest, codexHooksReviewTrusting); step == codexStepPainting {
		return true
	} else if step == codexStepMatched {
		rest = next
	}
	// A failed write paints its error, any text, before the rows: read on
	// from the first line that begins the first row.
	if next, step := codexConsumeRow(rest, codexHooksReviewFailed); step == codexStepPainting {
		return true
	} else if step == codexStepMatched {
		offset := len(p.flat) - len(next)
		resume := -1
		for _, start := range p.starts {
			if start < offset {
				continue
			}
			if _, s := codexConsumeRow(p.flat[start:], codexHooksReviewOptionRows(0)...); s != codexStepMismatch {
				resume = start
				break
			}
		}
		if resume < 0 {
			return true // the error paragraph is the last content
		}
		rest = p.flat[resume:]
	}
	for i := range codexHooksReviewOptions {
		if rest, step = codexConsumeRow(rest, codexHooksReviewOptionRows(i)...); step != codexStepMatched {
			return step == codexStepPainting
		}
	}
	if rest == "" {
		return true // the rows while trusting, or the footer not yet begun
	}
	rest, step = codexConsumeRow(rest, codexHooksReviewFooter)
	return step == codexStepPainting || (step == codexStepMatched && rest == "")
}

// The approval overlay (ApprovalOverlay), one of:
//
//	Would you like to run the following command?
//	Would you like to make the following edits?
//	Would you like to grant these permissions?
//	Would you like to send input to …?
//	  …
//	› 1. Yes, proceed (y)
//	  2. Yes, and don't ask again … (p)
//	  3. No, and tell Codex what to do differently (esc)
//
//	Press enter to confirm or esc to cancel [or <key> to open thread]
//
// The footer is its last content in every upstream snapshot. A user
// verification prompt and an MCP request paint the same footer under their
// own option rows, and hold the same way.
const (
	codexApprovalTitle  = "Wouldyouliketo"
	codexApprovalFooter = "Pressentertoconfirmoresctocancel"
	// codexApprovalFooterMin is how much of the footer a capture must show
	// before a begun footer counts: "Press" alone is too common a word.
	codexApprovalFooterMin = len("Pressenter")
)

// codexApprovalThreadHint is the footer's optional tail on a request from
// another thread, " or <key> to open thread": whitespace-stripped, "or", a
// key label, then "toopenthread" — whole, or begun while it paints.
const (
	codexApprovalThreadHint   = "toopenthread"
	codexApprovalThreadKeyMax = 16
)

func codexApprovalThreadHintAt(rest string) bool {
	if !strings.HasPrefix(rest, "or") {
		return strings.HasPrefix("or", rest)
	}
	tail := rest[len("or"):]
	if i := strings.Index(tail, codexApprovalThreadHint); i >= 0 {
		return i <= codexApprovalThreadKeyMax && tail[i+len(codexApprovalThreadHint):] == ""
	}
	return len(tail) <= codexApprovalThreadKeyMax+len(codexApprovalThreadHint)
}

// codexSelectedOptionRow matches a selected numbered row, "›1." on, or the
// pane's last content as it begins one: "›" alone or "›1".
var (
	codexSelectedOptionRow   = regexp.MustCompile(`^›[0-9]+\.`)
	codexSelectedOptionBegun = regexp.MustCompile(`^›[0-9]*$`)
)

// codexApprovalOverlayOf reports whether the pane's last content is codex's
// approval overlay, whole or still painting. The last line-leading "›" row
// on the pane must be a selected numbered option — the composer's own "›"
// row, or a user turn above it, is not — and after it the pane must end in
// the overlay's footer, whole or begun. While the footer is not yet painted,
// one of the overlay's titles above the selected row stands in for it.
func codexApprovalOverlayOf(content string) bool {
	p := compactCodexTrustPane(content)
	sel := -1
	for i := len(p.starts) - 1; i >= 0; i-- {
		if strings.HasPrefix(p.flat[p.starts[i]:], "›") {
			sel = i
			break
		}
	}
	if sel < 0 {
		return false
	}
	row := p.flat[p.starts[sel]:]
	if !codexSelectedOptionRow.MatchString(row) {
		return codexSelectedOptionBegun.MatchString(row) && codexApprovalTitleAbove(p, p.starts[sel])
	}
	for _, start := range p.starts[sel+1:] {
		if codexApprovalFooterAt(p.flat[start:]) {
			return true
		}
	}
	return codexApprovalTitleAbove(p, p.starts[sel]) && !codexApprovalFooterInside(p, p.starts[sel])
}

// codexApprovalFooterAt reports whether tail — the pane from a line start to
// its end — is the overlay's footer, whole or begun, and nothing after it.
func codexApprovalFooterAt(tail string) bool {
	if len(tail) < len(codexApprovalFooter) {
		return len(tail) >= codexApprovalFooterMin && strings.HasPrefix(codexApprovalFooter, tail)
	}
	if !strings.HasPrefix(tail, codexApprovalFooter) {
		return false
	}
	rest := tail[len(codexApprovalFooter):]
	return rest == "" || codexApprovalThreadHintAt(rest)
}

// codexApprovalFooterInside reports whether a whole footer starts a line
// after from: an overlay that finished painting with output after it.
func codexApprovalFooterInside(p codexTrustPane, from int) bool {
	for _, start := range p.starts {
		if start > from && strings.HasPrefix(p.flat[start:], codexApprovalFooter) {
			return true
		}
	}
	return false
}

// codexApprovalTitleAbove reports whether one of the overlay's titles starts
// a line before the selected row.
func codexApprovalTitleAbove(p codexTrustPane, sel int) bool {
	at := lastCodexLineAnchored(p, codexApprovalTitle)
	return at >= 0 && at < sel
}

// lastCodexLineAnchored returns the flat offset of the last occurrence of s
// that begins a line, or -1.
func lastCodexLineAnchored(p codexTrustPane, s string) int {
	for idx := strings.LastIndex(p.flat, s); idx >= 0; idx = strings.LastIndex(p.flat[:idx], s) {
		if slices.Contains(p.starts, idx) {
			return idx
		}
	}
	return -1
}
