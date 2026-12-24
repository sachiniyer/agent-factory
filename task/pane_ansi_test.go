package task

import (
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// tmux's capture-pane -e writes extended underline styles in colon form
// ("4:3" is curly) and overline (53) as "5:3". These are the exact sequences
// tmux 3.5a emitted for them (#8317). ECMA-48 allows any of 0x30-0x3F as a
// CSI parameter byte, so the stripper must remove them like any other SGR.
func TestPaneAnsiEscapeStripsColonParameters(t *testing.T) {
	for _, seq := range []string{"\x1b[4:2m", "\x1b[4:3m", "\x1b[4:4m", "\x1b[4:5m", "\x1b[5:3m", "\x1b[58:2::9:9:9m"} {
		if got := paneAnsiEscape.ReplaceAllString(seq+"X\x1b[0m", ""); got != "X" {
			t.Errorf("stripping %q left %q, want %q", seq, got, "X")
		}
	}
}

// A styled rule or spinner glyph must not hide a working Claude frame.
func TestIsWorkingContentClaudeColonStyledFrame(t *testing.T) {
	pane := claudePane("\x1b[4:3m✻\x1b[0m Orbiting… (2m 14s · ↓ 10.1k tokens)", "❯ ", claudeFooter)
	pane = strings.Replace(pane, claudeRule, "\x1b[5:3m"+claudeRule+"\x1b[0m", 1)
	if !IsWorkingContent(pane, tmux.ProgramClaude) {
		t.Errorf("IsWorkingContent(claude) = false on a frame styled with colon-form SGR\npane:\n%q", pane)
	}
}
