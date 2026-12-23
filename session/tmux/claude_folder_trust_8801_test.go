package tmux

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// #8801: Claude Code 2.1.341 paints the folder-trust footer in lower case
// ("enter to confirm · esc to cancel"), and 2.1.353 replaces the "Is this a
// project you created or one you trust?" sentence with a title row, "Trust this
// folder?". The captures are real: each version's linux-x64 binary in a private
// tmux server at 120x40, with a throwaway HOME and af's capture flags
// (-p -e -J), in a fresh repository whose path is scrubbed to /home/u/proj. The
// cursor-on-yes captures are the frame each painted after one Down. No Enter
// was sent, so no folder was trusted. The short and narrow captures are the
// same dialog on panes too small for it.
var issue8801Dialogs = []struct{ before, after string }{
	{"claude_2_1_341_folder_trust_dialog.ansi", "claude_2_1_341_folder_trust_dialog_cursor_on_yes.ansi"},
	{"claude_2_1_357_folder_trust_dialog.ansi", "claude_2_1_357_folder_trust_dialog_cursor_on_yes.ansi"},
}

// TestIssue8801NewDialogFormsAreAnsweredFromTheCursor pins that af reads both
// new forms whole and answers them as it answers 2.1.328's: Claude Code
// preselects "No, exit", the first option, so af moves the cursor with Down
// and confirms with Enter only once a repaint shows the cursor on "Yes, I
// trust this folder". An Enter on the first frame would quit the agent.
func TestIssue8801NewDialogFormsAreAnsweredFromTheCursor(t *testing.T) {
	for _, d := range issue8801Dialogs {
		t.Run(d.before, func(t *testing.T) {
			before, after := readTrustFixture(t, d.before), readTrustFixture(t, d.after)
			require.Equal(t, claudeFolderTrustComplete, claudeFolderTrustDialogOf(claudeScreenOf(before)),
				"the real dialog must read whole, or af holds it until the create fails")
			require.Equal(t, claudeFolderTrustComplete, claudeFolderTrustDialogOf(claudeScreenOf(after)))

			handled, cmds := pollStaticPane(t, before, 4)
			require.True(t, handled, "the dialog is in the way until it is answered")
			require.Equal(t, []string{"Down"}, injectedKeyNames(sentKeystrokes(cmds)),
				"with the cursor on %q af may only move it toward %q", claudeTrustNoLabel, claudeTrustYesLabel)

			pane := &realRewordedDialogPane{before: before, after: after}
			advance := setClaudeTrustClock(t)
			session := newTmuxSession(toTmuxName("issue-8801", ""), ProgramClaude, NewMockPtyFactory(t), pane.executor())
			for i := 0; i < 6 && !pane.confirmed(); i++ {
				advance(time.Second)
				require.True(t, session.CheckAndHandleTrustPrompt(), "the dialog is in the way until it is answered")
			}
			require.Equal(t, []string{"Down", "Enter"}, pane.keyNames(),
				"af confirms only once the real repaint shows the cursor on the affirmative row")
		})
	}
}

// TestIssue8801CutOffDialogsStillHold pins that the new forms on a pane too
// small for them still hold without a key: a pane that cut the dialog off
// cannot show which option the cursor is on.
func TestIssue8801CutOffDialogsStillHold(t *testing.T) {
	for _, name := range []string{
		"claude_2_1_341_folder_trust_dialog_4_columns.ansi",
		"claude_2_1_341_folder_trust_dialog_80x6.ansi",
		"claude_2_1_341_folder_trust_dialog_40x7.ansi",
		"claude_2_1_341_folder_trust_dialog_10x4.ansi",
		"claude_2_1_357_folder_trust_dialog_4_columns.ansi",
	} {
		requireRemnantHold(t, name, readTrustFixture(t, name))
	}

	// The lower-case footer cut short mid-paint is the dialog still being
	// painted: partial, never whole.
	for _, d := range issue8801Dialogs {
		content := readTrustFixture(t, d.before)
		at := strings.Index(content, "mconfirm")
		require.Positive(t, at, "the capture paints its footer's words one escape each")
		cut := content[:at+len("mconf")] + "\n"
		require.Equal(t, claudeFolderTrustPartial, claudeFolderTrustDialogOf(claudeScreenOf(cut)), d.before)
		requireRemnantHold(t, d.before+" cut mid-footer", cut)
	}
}

// TestIssue8801QuotedTitleDialogInjectsNothing pins the quote rule for the
// 2.1.353 title: the dialog's text above the agent's own composer is a pane
// with no dialog on it, and no key is sent into it.
func TestIssue8801QuotedTitleDialogInjectsNothing(t *testing.T) {
	dialog := claudeFolderTrustTitleQuestion + "\n\n /home/u/proj\n\n" +
		"Files here can run code without asking.\n\n" +
		"❯ " + claudeTrustNoLabel + "\n  " + claudeTrustYesLabel + "\n\n" +
		"enter to confirm · esc to cancel\n"
	content := dialog + "\n╭────────────────────────────────────╮\n" +
		"│ > Type your message here           │\n╰────────────────────────────────────╯\n? for shortcuts\n"
	handled, cmds := pollStaticPane(t, content, 4)
	require.False(t, handled, "the agent's composer below the dialog's text shows a working agent")
	require.Empty(t, sentKeystrokes(cmds))
}
