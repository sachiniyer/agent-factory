package tmux

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// #8801, the repository form. af starts a session in a git worktree, and there
// Claude Code asks about the repository: 2.1.341 adds "This folder is part of
// the repository at: <root>" to the folder dialog and labels its affirmative
// row "Yes, I trust this folder and its repository"; 2.1.353 on paint "Trust
// this repository?", the repository's root, "Opened from <worktree>" and "Yes,
// I trust this repository". The captures are real, taken as the folder-form
// ones are (claude_folder_trust_8801_test.go), in a worktree of a fresh
// repository with the paths scrubbed to /home/u/repo and /home/u/proj. The
// long-path captures keep their real wrap: their prefix was replaced by one of
// the same length.
var issue8801RepositoryDialogs = []struct{ before, after string }{
	{"claude_2_1_341_folder_trust_dialog_worktree.ansi", "claude_2_1_341_folder_trust_dialog_worktree_cursor_on_yes.ansi"},
	{"claude_2_1_357_folder_trust_dialog_worktree.ansi", "claude_2_1_357_folder_trust_dialog_worktree_cursor_on_yes.ansi"},
}

// TestIssue8801RepositoryDialogsAreAnsweredFromTheCursor pins that af answers
// the repository form as it answers the folder form: Down from the
// preselected "No, exit", and Enter only once a repaint shows the cursor on the
// affirmative row. On master and on #8803 2.1.357's form read as no dialog, so
// the create typed its prompt into it and Claude Code quit, and 2.1.341's held
// until the create failed.
func TestIssue8801RepositoryDialogsAreAnsweredFromTheCursor(t *testing.T) {
	for _, d := range issue8801RepositoryDialogs {
		t.Run(d.before, func(t *testing.T) {
			before, after := readTrustFixture(t, d.before), readTrustFixture(t, d.after)
			require.Equal(t, claudeFolderTrustComplete, claudeFolderTrustDialogOf(claudeScreenOf(before)),
				"the real dialog must read whole")
			require.Equal(t, claudeFolderTrustComplete, claudeFolderTrustDialogOf(claudeScreenOf(after)))

			handled, cmds := pollStaticPane(t, before, 4)
			require.True(t, handled, "the dialog is in the way until it is answered")
			require.Equal(t, []string{"Down"}, injectedKeyNames(sentKeystrokes(cmds)),
				"with the cursor on %q af may only move it toward the affirmative row", claudeTrustNoLabel)

			pane := &realRewordedDialogPane{before: before, after: after}
			advance := setClaudeTrustClock(t)
			session := newTmuxSession(toTmuxName("issue-8801-repo", ""), ProgramClaude, NewMockPtyFactory(t), pane.executor())
			for i := 0; i < 6 && !pane.confirmed(); i++ {
				advance(time.Second)
				require.True(t, session.CheckAndHandleTrustPrompt(), "the dialog is in the way until it is answered")
			}
			require.Equal(t, []string{"Down", "Enter"}, pane.keyNames(),
				"af confirms only once the real repaint shows the cursor on the affirmative row")
		})
	}
}

// TestIssue8801RepositoryDialogWithAWrappedPathIsAnswered pins the form with a
// repository path too long for the pane: Claude Code wraps it behind a "│"
// bar, and the dialog still reads whole.
func TestIssue8801RepositoryDialogWithAWrappedPathIsAnswered(t *testing.T) {
	for _, name := range []string{
		"claude_2_1_341_folder_trust_dialog_worktree_long_path.ansi",
		"claude_2_1_357_folder_trust_dialog_worktree_long_path.ansi",
	} {
		content := readTrustFixture(t, name)
		require.Equal(t, claudeFolderTrustComplete, claudeFolderTrustDialogOf(claudeScreenOf(content)), name)
		handled, cmds := pollStaticPane(t, content, 4)
		require.True(t, handled, name)
		require.Equal(t, []string{"Down"}, injectedKeyNames(sentKeystrokes(cmds)), name)
	}
}

// TestIssue8801RepositoryLabelsAreExact pins that only the labels Claude Code
// paints count as the affirmative row: a draft that begins like one is not.
func TestIssue8801RepositoryLabelsAreExact(t *testing.T) {
	for _, label := range claudeTrustAffirmativeLabels {
		require.True(t, claudeTrustIsAffirmative(label), label)
	}
	for _, label := range []string{"Yes, I trust this repository and its owner", "Yes, I trust this repo", "yes, i trust this repository"} {
		require.False(t, claudeTrustIsAffirmative(label), label)
	}
}
