package tmux

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// #8801: every launch dialog af answers or holds, as Claude Code 2.1.341 and
// 2.1.357 paint it. Both builds paint every footer in lower case, and the
// MCP-server dialog's reads "esc to reject" where 2.1.322's read "Esc to
// cancel". The captures are real: each build's linux-x64 binary in a private
// tmux server with a throwaway HOME, in a fresh repository whose path is
// scrubbed to /home/u/proj; the MCP ones with a .mcp.json naming servers that
// run `true` and a folder already trusted, the bypass one with
// --dangerously-skip-permissions, the first-run one with no .claude.json. No
// Enter was sent, so nothing was trusted, enabled or accepted.
var issue8801Builds = []string{"claude_2_1_341", "claude_2_1_357"}

// The MCP-server dialog is declined exactly as on 2.1.322: Enter on the
// preselected "Continue without using this MCP server", and nothing when the
// cursor is on a row that would enable the server.
func TestIssue8801MCPServerDialogIsDeclinedAsBefore(t *testing.T) {
	for _, build := range issue8801Builds {
		handled, cmds := pollStaticPane(t, readTrustFixture(t, build+"_mcp_server_dialog.ansi"), 1)
		require.True(t, handled, build)
		require.Equal(t, []string{"Enter"}, injectedKeyNames(sentKeystrokes(cmds)), "%s: af confirms the preselected decline row", build)

		handled, cmds = pollStaticPane(t, readTrustFixture(t, build+"_mcp_server_dialog_cursor_on_use.ansi"), 4)
		require.True(t, handled, build)
		require.Empty(t, sentKeystrokes(cmds), "%s: af never confirms a row that enables the server", build)
	}
}

// The multi-server picker is rejected with one Esc, as on 2.1.322. Before, its
// lower-case footer read as no dialog at all, and the create's Enter would
// have submitted "Enable selected" with every server preselected.
func TestIssue8801MCPServersPickerIsRejectedAsBefore(t *testing.T) {
	for _, build := range issue8801Builds {
		handled, cmds := pollStaticPane(t, readTrustFixture(t, build+"_mcp_multi_server_dialog.ansi"), 4)
		require.True(t, handled, build)
		require.Equal(t, []string{"Escape"}, injectedKeyNames(sentKeystrokes(cmds)), build)
	}
}

// On panes too small for them, the new forms hold without a key, as the old
// ones do: the MCP dialogs at 30 columns, where their footers wrap, and
// 2.1.357's folder-trust dialog on short panes, where it paints a
// "Trusting: <path>" row under its footer.
func TestIssue8801CutOffNewFormsHold(t *testing.T) {
	names := []string{
		"claude_2_1_357_folder_trust_dialog_80x6.ansi",
		"claude_2_1_357_folder_trust_dialog_40x7.ansi",
		"claude_2_1_357_folder_trust_dialog_10x4.ansi",
	}
	for _, build := range issue8801Builds {
		names = append(names, build+"_mcp_server_dialog_30_columns.ansi", build+"_mcp_multi_server_dialog_30_columns.ansi")
	}
	for _, name := range names {
		requireRemnantHold(t, name, readTrustFixture(t, name))
	}
}

// The screens af never answers still hold under their own kinds.
func TestIssue8801FirstRunScreensStillHold(t *testing.T) {
	for _, build := range issue8801Builds {
		for name, kind := range map[string]DialogHoldKind{
			build + "_bypass_dialog.ansi": DialogHoldBypass,
			build + "_first_run.ansi":     DialogHoldFirstRun,
		} {
			content := readTrustFixture(t, name)
			require.Equal(t, kind, claudeDialogHoldKind(claudeScreenOf(content)), name)
			requireRemnantHold(t, name, content)
		}
	}
}

// unknownDialog is a picker no reader knows, in the shape every Claude Code
// launch dialog has.
const unknownDialog = "────────────────────────────────────────\n" +
	" Choose how this project shares its history?\n\n" +
	" Shared history is visible to everyone on the project.\n\n" +
	" ❯ Keep it private\n   Share it\n\n" +
	" enter to confirm · esc to cancel\n"

// TestIssue8801UnknownDialogHolds pins the general rule: a picker footer at
// the bottom of the pane under an option block with the ❯ cursor holds,
// without a key, under the generic subject — whatever the dialog says, and
// whatever case its footer is in.
func TestIssue8801UnknownDialogHolds(t *testing.T) {
	for name, content := range map[string]string{
		"the dialog":                     unknownDialog,
		"its footer in title case":       strings.Replace(unknownDialog, "enter to confirm · esc to cancel", "Enter to confirm · Esc to cancel", 1),
		"a three-hint footer":            strings.Replace(unknownDialog, "enter to confirm · esc to cancel", "↑/↓ to navigate · enter to select · esc to go back", 1),
		"its footer wrapped":             strings.Replace(unknownDialog, "enter to confirm · esc to cancel", "enter to confirm ·\n esc to cancel", 1),
		"no rule above it, a short pane": " ❯ Keep it private\n   Share it\n\n enter to confirm · esc to cancel\n",
	} {
		screen := claudeScreenOf(content)
		title, held := claudeUnknownDialogOf(screen)
		require.True(t, held, "%s:\n%s", name, content)
		if name == "the dialog" {
			require.Equal(t, "Choose how this project shares its history?", title)
		}
		require.Equal(t, DialogHoldOther, claudeDialogHoldKind(screen), name)
		handled, cmds := pollStaticPane(t, content, 4)
		require.True(t, handled, name)
		require.Empty(t, sentKeystrokes(cmds), "%s: af does not know the options, so it sends no key", name)
	}
}

// The rule leaves alone what is not a live picker: the ordinary input box,
// a dialog an agent quotes above its composer, a composer drawn over quoted
// options, a status row under the footer, and a footer that is no picker's.
func TestIssue8801UnknownDialogRuleLeavesOtherPanesClear(t *testing.T) {
	for name, content := range map[string]string{
		"the idle composer":           readTrustFixture(t, "claude_2_1_328_idle_composer_80x24.ansi"),
		"quoted above the composer":   unknownDialog + "\n────────────────────────────────────────\n❯ \n────────────────────────────────────────\n  ? for shortcuts\n",
		"a composer over the options": "────────────\n> fix it\n────────────\n\n ❯ Keep it private\n   Share it\n\n enter to confirm · esc to cancel\n",
		"a ❯ draft above the options": "❯ fix it\n\n ❯ Keep it private\n   Share it\n\n enter to confirm · esc to cancel\n",
		"a status row under it":       strings.TrimSuffix(unknownDialog, "\n") + "\n ? for shortcuts\n",
		"no cursor in the block":      strings.Replace(unknownDialog, "❯ Keep", "  Keep", 1),
		"prose ending the pane":       " ❯ Keep it private\n   Share it\n\n Press enter to confirm, or esc to cancel.\n",
		"one hint, no picker footer":  " ❯ Keep it private\n   Share it\n\n enter to confirm\n",
	} {
		_, held := claudeUnknownDialogOf(claudeScreenOf(content))
		require.False(t, held, "%s:\n%s", name, content)
	}
}

// claudeFootersCanonical rewrites only a footer it can tell apart from other
// text, and keeps every row's width.
func TestIssue8801FootersCanonical(t *testing.T) {
	whole := visibleText(" ❯ No, exit\n\n enter to confirm · esc to cancel\n")
	require.Equal(t, visibleText(" ❯ No, exit\n\n Enter to confirm · Esc to cancel\n"), claudeFootersCanonical(whole))

	mcp := visibleText("  ❯ Continue without using\n    this MCP server\n\n  enter to confirm · esc to\n  reject\n")
	require.Equal(t, visibleText("  ❯ Continue without using\n    this MCP server\n\n  Enter to confirm · Esc to\n  cancel\n"), claudeFootersCanonical(mcp))

	trusting := visibleText(" ❯ No, exit\n enter to confirm · esc to cancel\n Trusting: /home/u/proj\n")
	require.Equal(t, visibleText(" ❯ No, exit\n Enter to confirm · Esc to cancel\n\n"), claudeFootersCanonical(trusting))

	for name, content := range map[string]visibleText{
		"the known spelling":          " ❯ No, exit\n\n Enter to confirm · Esc to cancel\n",
		"a known footer cut mid-word": " ❯ No, exit\n\n En\n te\n r\n to\n co\n nf\n ir\n m\n ·\n E\n s\n",
		"a letter or two":             " ❯ No, exit\n\n en\n",
		"a Trusting row alone":        " Trusting: /home/u/proj\n",
		"prose":                       "Then press enter to confirm · esc to cancel\n",
	} {
		require.Equal(t, content, claudeFootersCanonical(content), name)
	}
}
