package tmux

import "strings"

// claude_first_run.go reads the first-run screens a fresh claude config dir
// parks on — the theme picker, the login-method picker, the security notes,
// and the bypass-permissions acceptance — none of which any trust or MCP
// clause was written for. The synced-account scope carries only
// .credentials.json, so a remote pane that misses its .claude.json seed shows
// exactly these screens (#8296).
//
// Unlike the folder-trust and MCP readers, every verdict here HOLDS and sends
// nothing. af never answers a first-run screen: "No, exit" is preselected on
// the bypass acceptance, the theme and login pickers are the operator's own
// choices, and the seed — not a keystroke — is the supported way past them.
// The send path refuses to submit into a held pane with the hold's reason.

// claudeFirstRunVerdict is which first-run screen class owns the pane.
type claudeFirstRunVerdict int

const (
	// claudeFirstRunNone: no first-run screen owns the pane.
	claudeFirstRunNone claudeFirstRunVerdict = iota
	// claudeFirstRunSetup: a first-run setup screen (theme picker, login
	// method, security notes) owns the pane — whole or still painting.
	claudeFirstRunSetup
	// claudeFirstRunBypass: the bypass-permissions acceptance owns the pane —
	// whole or still painting.
	claudeFirstRunBypass
)

// claudeFirstRunAnchors pairs each screen's opening row with a hold verdict.
// Paint is top-down, so a frame whose anchor is near the pane's last painted
// row is that screen still drawing; the anchor far above a live composer is
// scrollback a working agent quoted, and reads as none.
type claudeFirstRunScreen struct {
	verdict claudeFirstRunVerdict
	anchor  string
}

var claudeFirstRunScreens = []claudeFirstRunScreen{
	{
		// WARNING: Claude Code running in Bypass Permissions mode
		//   … body …
		// ❯ 1. No, exit
		//   2. Yes, I accept
		// Enter to confirm · Esc to cancel
		verdict: claudeFirstRunBypass,
		anchor:  "Bypass Permissions mode",
	},
	{
		// Let's get started.
		// Choose the text style that looks best with your terminal
		// To change this later, run /theme
		// ❯ 2. Dark mode ✔ … Syntax theme: …
		verdict: claudeFirstRunSetup,
		anchor:  "Choose the text style that looks best with your terminal",
	},
	{
		// Claude Code can be used with your Claude subscription or billed
		// based on API usage through your Console account.
		// Select login method:
		verdict: claudeFirstRunSetup,
		anchor:  "Select login method",
	},
	{
		// Security notes:
		//   Claude can make mistakes …
		//   Due to prompt injection risks, only use it with code you trust
		//   For more details see: https://code.claude.com/docs/en/security
		// Press Enter to continue...
		verdict: claudeFirstRunSetup,
		anchor:  "Security notes",
	},
	// The login screen's own "use your Claude subscription" preamble, before
	// the "Select login method" row paints: a partial of the same screen.
	{
		verdict: claudeFirstRunSetup,
		anchor:  "Claude Code can be used with your Claude subscription",
	},
}

// claudeFirstRunTailWindow bounds how far below a screen's anchor the pane's
// last painted row may sit before the anchor reads as scrollback instead of a
// live first-run screen. Every screen above is at most ~15 rows, so 20 leaves
// room for wrapped rows on a narrow pane.
const claudeFirstRunTailWindow = 20

// claudeFirstRunScreenOf reports whether a first-run screen owns the pane's
// trailing region. It never answers "can af dismiss this" — every verdict
// means hold — it only names which screen class is in the way.
func claudeFirstRunScreenOf(screen visibleText) claudeFirstRunVerdict {
	lines := screen.lines()
	last := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			last = i
			break
		}
	}
	if last < 0 {
		return claudeFirstRunNone
	}
	// A composer drawn last owns the pane (#7464): claudeScreenOf has already
	// canonicalized it, so rows above it — quoted first-run text in scrollback
	// included — are not a live screen.
	if claudeCanonicalComposerDrawnLast(lines) {
		return claudeFirstRunNone
	}
	for _, candidate := range claudeFirstRunScreens {
		for i := last; i >= 0 && last-i <= claudeFirstRunTailWindow; i-- {
			if strings.Contains(lines[i], candidate.anchor) {
				return candidate.verdict
			}
		}
	}
	return claudeFirstRunNone
}

// claudeCanonicalComposerDrawnLast reports whether the pane's last content is
// a composer in its canonical (empty) form: opening rule, the canonical prompt
// row, closing rule — the shape claudeScreenOf gives any composer drawn last.
func claudeCanonicalComposerDrawnLast(lines []string) bool {
	for i := 0; i+2 < len(lines); i++ {
		closing, _, ok := claudeComposerBlockAt(lines, i)
		if !ok {
			continue
		}
		prompt := lines[i+1]
		if (prompt == claudeComposerCanonicalPrompt || prompt == claudeComposerCanonicalBoxedPrompt) &&
			claudeComposerDrawnLast(lines[closing+1:]) {
			return true
		}
	}
	return false
}
