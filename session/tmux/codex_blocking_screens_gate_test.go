package tmux

import (
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	cmd_test "github.com/sachiniyer/agent-factory/cmd/cmd_test"
)

// #8341, on the recorded codex-cli 0.174.0 captures: the gate answers the
// folder-trust screen it can prove whole and holds the hooks review and the
// approval overlay without a key, so a delivered prompt never lands in one.
// Every capture reports the hidden cursor tmux measured on these screens.

func TestCodex0174FolderTrustIsAnsweredAtEveryRecordedWidth(t *testing.T) {
	for _, fixture := range []string{
		"codex_0_174_0_folder_trust_worktree.ansi",
		"codex_0_174_0_folder_trust_worktree_40_columns.ansi",
		"codex_0_174_0_folder_trust_worktree_30_columns.ansi",
	} {
		handled, cmds := runTrustPromptCheck(t, ProgramCodex, codexFixture(t, fixture))
		require.True(t, handled, "%s: the trust screen was in the way", fixture)
		require.Equal(t, []string{"tmux send-keys -t =af_trust: Enter"}, sentKeystrokes(cmds),
			"%s: af confirms the preselected Trust and continue, exactly once", fixture)
	}
}

func TestCodexHooksReviewAndApprovalHoldWithoutAKey(t *testing.T) {
	for _, fixture := range []string{
		"codex_0_174_0_hooks_review.ansi",
		"codex_0_174_0_hooks_review_30_columns.ansi",
		"codex_0_174_0_exec_approval.ansi",
		"codex_0_174_0_exec_approval_34_columns.ansi",
	} {
		handled, cmds := runTrustPromptCheck(t, ProgramCodex, codexFixture(t, fixture))
		require.True(t, handled, "%s must hold: a typed prompt answers it", fixture)
		require.Empty(t, sentKeystrokes(cmds), "%s: af never answers it; got %v", fixture, cmds)
	}
	handled, cmds := runTrustPromptCheck(t, ProgramCodex, codexFixture(t, "codex_0_174_0_composer.ansi"))
	require.False(t, handled, "the composer is clear to type into")
	require.Empty(t, sentKeystrokes(cmds))
}

// The words alone are not the screen: under a visible cursor — the composer
// owns the pane, and the screen is only quoted above it — nothing holds.
func TestCodexBlockingScreensUnderAVisibleCursorDoNotHold(t *testing.T) {
	for _, fixture := range []string{
		"codex_0_174_0_hooks_review.ansi",
		"codex_0_174_0_exec_approval.ansi",
	} {
		session, cmds := runTrustPromptFrames(t, ProgramCodex, trustPromptFrame{content: codexFixture(t, fixture), cursorVisible: true})
		require.False(t, session.CheckAndHandleTrustPrompt(), fixture)
		require.Empty(t, sentKeystrokes(*cmds), fixture)
	}
}

// A capture mid-paint holds through the gate, at both recorded widths, and
// receives no key.
func TestCodexBlockingScreensHoldThroughTheGateWhilePainting(t *testing.T) {
	for _, tc := range []struct{ fixture, anchor string }{
		{"codex_0_174_0_hooks_review.ansi", "Hooks need review"},
		{"codex_0_174_0_hooks_review_30_columns.ansi", "Hooks need review"},
		{"codex_0_174_0_exec_approval.ansi", "\n›"},
		{"codex_0_174_0_exec_approval_34_columns.ansi", "\n›"},
	} {
		for idx, frame := range codexPaintFrames(t, codexFixturePlain(t, tc.fixture), tc.anchor) {
			handled, cmds := runTrustPromptCheck(t, ProgramCodex, frame)
			require.True(t, handled, "%s frame %d must hold:\n%s", tc.fixture, idx, frame)
			require.Empty(t, sentKeystrokes(cmds), "%s frame %d: no key; got %v", tc.fixture, idx, cmds)
		}
	}
}

// codexDialogHoldSession is dialogHoldSession for a codex pane.
func codexDialogHoldSession(t *testing.T, pane *dialogHoldPane) (*TmuxSession, func(time.Duration)) {
	t.Helper()
	advance := setClaudeTrustClock(t)
	cmdExec := cmd_test.MockCmdExec{
		RunFunc: func(c *exec.Cmd) error {
			if joined := strings.Join(c.Args, " "); strings.Contains(joined, "send-keys") {
				pane.keys = append(pane.keys, joined)
			}
			return nil
		},
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			joined := strings.Join(c.Args, " ")
			if strings.Contains(joined, "pane_pid") {
				pane.identityReads++
				return []byte(pane.identity), nil
			}
			if strings.Contains(joined, "display-message") {
				return []byte("0 0 0"), nil
			}
			return []byte(pane.content), nil
		},
	}
	return newTmuxSession(toTmuxName("held", ""), ProgramCodex, NewMockPtyFactory(t), cmdExec), advance
}

// A hooks review left on screen past the settle time becomes a notice that
// names it and says where to answer it — the same mechanism #7635 built for
// claude, so a remote codex session stuck on it is flagged rather than silent.
// A send refused into it names it too, with the launch command's opt-in.
func TestCodexHooksReviewHeldPastSettleRaisesItsNotice(t *testing.T) {
	_, warnings, _ := captureTrustPromptLogs(t)
	pane := &dialogHoldPane{content: codexFixture(t, "codex_0_174_0_hooks_review.ansi"), identity: "4242 100 32 1763553600"}
	session, advance := codexDialogHoldSession(t, pane)

	require.True(t, session.CheckAndHandleTrustPrompt())
	require.Equal(t, DialogHoldCodexHooks, session.HeldDialogKind(), "named on the first held poll, before any settle")
	require.Equal(t, "a Codex hooks review it won't answer on its own", session.HeldTrustSubject())
	_, raised := session.DialogHoldNotice()
	require.False(t, raised)

	advance(claudeDialogHoldSettle)
	require.True(t, session.CheckAndHandleTrustPrompt())
	notice, raised := session.DialogHoldNotice()
	require.True(t, raised)
	require.Equal(t, DialogHoldCodexHooks, notice.Kind)
	require.Equal(t, "af is waiting on a Codex hooks review it won't answer on its own (pane 100×32). Answer it in the session's agent tab.", notice.Reason())
	require.Equal(t, 1, raisedLines(warnings.String()))
	require.Empty(t, pane.keys, "the hold never sends a key")

	// The user answers; the pane shows the composer, and the hold is gone.
	pane.content = codexFixture(t, "codex_0_174_0_composer.ansi")
	require.False(t, session.CheckAndHandleTrustPrompt())
	_, raised = session.DialogHoldNotice()
	require.False(t, raised)
	require.Empty(t, session.HeldDialogKind())
}

// An approval prompt is the agent's ordinary mid-run question: held and
// named for a refused send, but never raised as a notice however long it
// stays — and a notice another screen raised is withdrawn when it appears.
func TestCodexApprovalHoldIsNamedButRaisesNoNotice(t *testing.T) {
	pane := &dialogHoldPane{content: codexFixture(t, "codex_0_174_0_hooks_review.ansi"), identity: "4242 100 32 1763553600"}
	session, advance := codexDialogHoldSession(t, pane)
	require.True(t, session.CheckAndHandleTrustPrompt())
	advance(claudeDialogHoldSettle)
	require.True(t, session.CheckAndHandleTrustPrompt())
	_, raised := session.DialogHoldNotice()
	require.True(t, raised, "precondition: the hooks review's notice is up")

	pane.content = codexFixture(t, "codex_0_174_0_exec_approval.ansi")
	for range 3 {
		require.True(t, session.CheckAndHandleTrustPrompt())
		_, raised = session.DialogHoldNotice()
		require.False(t, raised, "an approval prompt never raises a notice")
		require.Equal(t, DialogHoldCodexApproval, session.HeldDialogKind())
		require.Equal(t, "a Codex approval prompt it won't answer on its own", session.HeldTrustSubject())
		advance(claudeDialogHoldSettle)
	}
	require.Empty(t, pane.keys)
}
