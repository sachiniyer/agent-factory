package tmux

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The bypass-permissions acceptance: "No, exit" is preselected, so an
// automated Enter would end the session — the gate must hold, never send a
// key (#8296).
func TestClaudeFirstRun_BypassDialogHolds(t *testing.T) {
	frame := "WARNING: Claude Code running in Bypass Permissions mode\n" +
		"In Bypass Permissions mode, Claude Code will not ask for your approval before running potentially dangerous commands.\n" +
		"This mode should only be used in a sandboxed container/VM that has restricted internet access and can easily be restored if damaged.\n" +
		"By proceeding, you accept all responsibility for actions taken while running in Bypass Permissions mode.\n" +
		"❯ 1. No, exit\n" +
		"  2. Yes, I accept\n" +
		"Enter to confirm · Esc to cancel\n"
	screen := claudeScreenOf(frame)
	require.Equal(t, claudeFirstRunBypass, claudeFirstRunScreenOf(screen))
	require.Equal(t, DialogHoldBypass, claudeDialogHoldKind(screen))
	require.Equal(t, "a bypass-permissions acceptance it won't answer on its own", DialogHoldSubject(DialogHoldBypass, 0, 0))
}

// The dialog paints top-down: a capture mid-paint with only the warning
// header still owns the pane and must hold (#8296).
func TestClaudeFirstRun_BypassPaintingHolds(t *testing.T) {
	frame := "WARNING: Claude Code running in Bypass Permissions mode\n" +
		"In Bypass Permissions mode, Claude Code will not ask for your approval\n"
	screen := claudeScreenOf(frame)
	require.Equal(t, claudeFirstRunBypass, claudeFirstRunScreenOf(screen))
	require.Equal(t, DialogHoldBypass, claudeDialogHoldKind(screen))
}

func TestClaudeFirstRun_SetupScreensHold(t *testing.T) {
	for name, frame := range map[string]string{
		"theme picker": "Let's get started.\n" +
			"Choose the text style that looks best with your terminal\n" +
			"To change this later, run /theme\n\n" +
			"  1. Auto (match terminal)\n" +
			"❯ 2. Dark mode ✔\n" +
			"  3. Light mode\n" +
			"  4. Dark mode (colorblind-friendly)\n\n" +
			"  Syntax theme: Monokai Extended (ctrl+t to disable)\n",
		"login method": "Claude Code can be used with your Claude subscription or billed based on API usage through your Console account.\n" +
			"Select login method:\n\n" +
			"❯ 1. Claude account with subscription\n" +
			"  2. Anthropic Console account\n" +
			"  3. 3rd-party platform\n",
		"login preamble only": "Claude Code can be used with your Claude subscription or billed\n",
		"security notes": "Security notes:\n\n" +
			"  Claude can make mistakes\n" +
			"  You should always review Claude's responses, especially when running code.\n\n" +
			"  Due to prompt injection risks, only use it with code you trust\n" +
			"  For more details see: https://code.claude.com/docs/en/security\n\n" +
			"Press Enter to continue...\n",
		"security notes painting": "Security notes:\n\n  Claude can make mistakes\n",
	} {
		t.Run(name, func(t *testing.T) {
			screen := claudeScreenOf(frame)
			require.Equal(t, claudeFirstRunSetup, claudeFirstRunScreenOf(screen), frame)
			require.Equal(t, DialogHoldFirstRun, claudeDialogHoldKind(screen))
		})
	}
	require.Equal(t, "a first-run setup screen it won't answer on its own", DialogHoldSubject(DialogHoldFirstRun, 0, 0))
}

// A working agent quoting a first-run screen in scrollback is not a live
// screen: the composer drawn last owns the pane (#7464).
func TestClaudeFirstRun_QuotedInScrollbackClears(t *testing.T) {
	rule := strings.Repeat("─", 30)
	frame := "Security notes:\n" +
		"  Claude can make mistakes\n" +
		"Press Enter to continue...\n" +
		rule + "\n" +
		"❯ explain the notes above\n" +
		rule + "\n"
	screen := claudeScreenOf(frame)
	require.Equal(t, claudeFirstRunNone, claudeFirstRunScreenOf(screen))
}

// An idle pane, a folder-trust dialog and ordinary agent output must not be
// claimed by the first-run readers.
func TestClaudeFirstRun_OtherPanesClear(t *testing.T) {
	rule := strings.Repeat("─", 30)
	farFromTail := "The bypass flag was once called Bypass Permissions mode in older docs\n" +
		strings.Repeat("ordinary output line\n", claudeFirstRunTailWindow+5)
	for name, frame := range map[string]string{
		"empty composer": rule + "\n❯ \n" + rule + "\n",
		"folder trust": "Do you trust the files in this folder?\n\n" +
			"❯ 1. Yes, I trust this folder\n  2. No, exit\n\n" +
			"Enter to confirm · Esc to cancel\n",
		// The anchor phrase in prose far above the pane's tail is output, not a
		// live screen; the same phrase inside the window deliberately holds —
		// an unreadable modal tail and quoted output cannot be told apart, and
		// holding is the safe direction (the MCP tail readers chose the same).
		"anchor scrolled away": farFromTail,
		"bare shell":           "$ claude --dangerously-skip-permissions\n",
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, claudeFirstRunNone, claudeFirstRunScreenOf(claudeScreenOf(frame)), name)
		})
	}
}
