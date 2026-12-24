package tmux

import (
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/stretchr/testify/require"
)

// #8808: a working Claude Code agent's own pickers. Every capture is real:
// the published 2.1.357 linux-x64 binary in a private tmux server at 120×40,
// with a throwaway HOME, a trusted throwaway repository scrubbed to
// /home/u/proj, and no login. A model turn came from a local fake Messages
// API (ANTHROPIC_BASE_URL) that answered with an AskUserQuestion or a Bash
// tool use, or with text. No option was chosen, so nothing was run.
//
//   - live_question: the agent's multiple-choice question.
//   - live_permission: a Bash permission prompt, under "defaultMode":
//     "default" (without --dangerously-skip-permissions).
//   - live_model, live_config: /model and /config typed at the input box.
//   - live_question_declined: the question after one Esc, back at the input
//     box.
//   - live_list_output: a reply quoting a ❯ option list and a picker footer,
//     above the input box.
//   - live_draft: the input box holding an unsent draft.
//   - live_{question,model,config}_after_turns: the same menus in a session
//     af created and prompted, captured from af's own pane with af's capture
//     flags, under several earlier turns whose "❯" prompt rows, "❯ /model"
//     among them, sit above the menu. The first /model capture alone missed
//     that: through the daemon, /model read clear and a send's Enter chose
//     its highlighted row, until ▔ counted as the menu's top edge.
//
// After the independent review of 98f9e50c (#8815), at 100, 60 and 40
// columns × 30 rows (live_<screen>_<width>): /model, /permissions, /memory,
// /resume (with one earlier conversation to list) and /rewind; and, read
// clear, the idle input box and the working screen, whose status row ends
// "esc to interrupt". Under about 60 columns Claude Code drops a footer's
// first hint, /resume's footer begins "space to preview" or "ctrl+a to",
// and /memory paints a ❯ toggle above its highlighted row: each read clear
// at 98f9e50c. The claude_2_1_341_live_*_50 captures are the same misses
// on 2.1.341 at 50 columns.
var liveMenuCaptures = []string{
	"claude_2_1_357_live_question.ansi",
	"claude_2_1_357_live_permission.ansi",
	"claude_2_1_357_live_model.ansi",
	"claude_2_1_357_live_config.ansi",
	"claude_2_1_357_live_question_after_turns.ansi",
	"claude_2_1_357_live_model_after_turns.ansi",
	"claude_2_1_357_live_config_after_turns.ansi",
	"claude_2_1_357_live_model_100.ansi",
	"claude_2_1_357_live_model_60.ansi",
	"claude_2_1_357_live_model_40.ansi",
	"claude_2_1_357_live_permissions_100.ansi",
	"claude_2_1_357_live_permissions_60.ansi",
	"claude_2_1_357_live_permissions_40.ansi",
	"claude_2_1_357_live_memory_100.ansi",
	"claude_2_1_357_live_memory_60.ansi",
	"claude_2_1_357_live_memory_40.ansi",
	"claude_2_1_357_live_resume_100.ansi",
	"claude_2_1_357_live_resume_60.ansi",
	"claude_2_1_357_live_resume_40.ansi",
	"claude_2_1_357_live_rewind_100.ansi",
	"claude_2_1_357_live_rewind_60.ansi",
	"claude_2_1_357_live_rewind_40.ansi",
	"claude_2_1_341_live_model_50.ansi",
	"claude_2_1_341_live_permissions_50.ansi",
	"claude_2_1_341_live_memory_50.ansi",
}

var liveNoMenuCaptures = []string{
	"claude_2_1_357_idle_composer_100x30.ansi",
	"claude_2_1_328_idle_composer_80x24.ansi",
	"claude_2_1_357_live_question_declined.ansi",
	"claude_2_1_357_live_list_output.ansi",
	"claude_2_1_357_live_draft.ansi",
	"claude_2_1_357_live_idle_100.ansi",
	"claude_2_1_357_live_idle_60.ansi",
	"claude_2_1_357_live_idle_40.ansi",
	"claude_2_1_357_live_working_100.ansi",
	"claude_2_1_357_live_working_60.ansi",
	"claude_2_1_357_live_working_40.ansi",
}

// liveSession is a claude pane af did not launch whose capture is whatever
// show was last given, and which records every tmux command it runs.
type liveSession struct {
	*TmuxSession
	mu    sync.Mutex
	shown string
	cmds  []string
}

func newLiveSession(t *testing.T, content string) *liveSession {
	t.Helper()
	l := &liveSession{shown: content}
	l.TmuxSession = newTmuxSession(toTmuxName("live-menu", ""), ProgramClaude, NewMockPtyFactory(t), cmd_test.MockCmdExec{
		RunFunc: func(c *exec.Cmd) error {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.cmds = append(l.cmds, strings.Join(c.Args, " "))
			return nil
		},
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			if strings.Contains(strings.Join(c.Args, " "), "display-message") {
				return []byte("4242 120 40 1700000000"), nil
			}
			l.mu.Lock()
			defer l.mu.Unlock()
			return []byte(l.shown), nil
		},
	})
	return l
}

func (l *liveSession) show(content string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.shown = content
}

func (l *liveSession) keys() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return sentKeystrokes(l.cmds)
}

// Each live menu holds every send — the gate's answer is what
// SendPromptWithStatus refuses on — under its own kind, with no key, no
// notice however long it stays, and on a launched pane only once the
// agent's input box has been seen. The kind names the menu for the refusal.
func TestIssue8808LiveMenusHoldWithoutKeyOrNotice(t *testing.T) {
	composer := readTrustFixture(t, "claude_2_1_357_idle_composer_100x30.ansi")
	for _, name := range liveMenuCaptures {
		screen := readTrustFixture(t, name)
		require.True(t, claudeLiveMenuOf(claudeScreenOf(screen)), name)

		handled, cmds := pollLaunchFrames(t, 4, composer, screen)
		require.True(t, handled, "%s after the input box", name)
		require.Empty(t, sentKeystrokes(cmds), name)

		advance := setClaudeTrustClock(t)
		live := newLiveSession(t, screen)
		for i := 0; i < 4; i++ {
			advance(claudeDialogHoldSettle)
			require.True(t, live.CheckAndHandleTrustPrompt(), "%s on a pane af did not launch", name)
		}
		require.Empty(t, live.keys(), "%s: af answers nothing and presses no Escape", name)
		require.Equal(t, DialogHoldClaudeMenu, live.HeldDialogKind(), name)
		_, noticed := live.DialogHoldNotice()
		require.False(t, noticed, "%s: a menu raises no needs-you", name)
	}
	// A fresh /model is no launch dialog: the launch reader, which knows
	// only the fixed footer starts and short hints, leaves it alone (the
	// assertion #8807's removed test carried).
	_, launchShape := claudeUnknownDialogOf(claudeScreenOf(readTrustFixture(t, "claude_2_1_357_live_model.ansi")))
	require.False(t, launchShape, "/model is the live reader's, not the launch reader's")
	require.Equal(t, "an open Claude Code menu or question it won't type into", DialogHoldSubject(DialogHoldClaudeMenu, 0, 0))
	require.Equal(t, "answer it in the session's agent tab and retry", DialogHoldCreateRemedy(DialogHoldClaudeMenu, "/home/u/repo"))
}

// A false hold here would refuse every send to a working session, which is
// worse than the bug: the idle input box, one holding a draft, the input box
// after a question was declined, and a reply that quotes an option list and a
// picker footer all stay clear, launched or not.
func TestIssue8808ScreensThatAreNoMenuStayClear(t *testing.T) {
	composer := readTrustFixture(t, "claude_2_1_357_idle_composer_100x30.ansi")
	for _, name := range liveNoMenuCaptures {
		screen := readTrustFixture(t, name)
		require.False(t, claudeLiveMenuOf(claudeScreenOf(screen)), name)

		handled, cmds := pollLaunchFrames(t, 4, composer, screen)
		require.False(t, handled, "%s after the input box", name)
		require.Empty(t, sentKeystrokes(cmds), name)

		handled, cmds = pollStaticPane(t, screen, 4)
		require.False(t, handled, "%s on a pane af did not launch", name)
		require.Empty(t, sentKeystrokes(cmds), name)
	}
}

// The hold ends with the menu. The gate keeps no memory of a menu between
// checks: each one reads a fresh capture, so the first check after Esc — the
// one a send runs before it types — reads clear, with no poll in between to
// forget the menu first. Held again when another menu opens.
func TestIssue8808HoldEndsWithTheMenu(t *testing.T) {
	advance := setClaudeTrustClock(t)
	live := newLiveSession(t, readTrustFixture(t, "claude_2_1_357_live_question.ansi"))
	for i := 0; i < 3; i++ {
		advance(claudeDialogHoldSettle)
		require.True(t, live.CheckAndHandleTrustPrompt(), "the question is open")
	}
	require.Equal(t, DialogHoldClaudeMenu, live.HeldDialogKind())

	live.show(readTrustFixture(t, "claude_2_1_357_live_question_declined.ansi"))
	require.False(t, live.CheckAndHandleTrustPrompt(), "the very next check after Esc reads clear")
	require.Empty(t, live.HeldDialogKind(), "nothing left on record to refuse a send with")

	live.show(readTrustFixture(t, "claude_2_1_357_live_model.ansi"))
	require.True(t, live.CheckAndHandleTrustPrompt(), "a menu opened again holds again")
	require.Empty(t, live.keys())
}

// The launch rule is unchanged (#8801): while af launches the agent, a picker
// no reader knows is still a launch dialog, held under the generic kind, which
// is the one a settled hold raises a notice for.
func TestIssue8808LaunchDialogKeepsItsKind(t *testing.T) {
	advance := setClaudeTrustClock(t)
	live := newLiveSession(t, unknownDialog)
	live.claudeTrust.launching = true
	for i := 0; i < 3; i++ {
		advance(time.Second)
		require.True(t, live.CheckAndHandleTrustPrompt())
	}
	require.Equal(t, DialogHoldOther, live.HeldDialogKind())

	// The same picker on a live pane is a menu, held silently.
	live = newLiveSession(t, unknownDialog)
	require.True(t, live.CheckAndHandleTrustPrompt())
	require.Equal(t, DialogHoldClaudeMenu, live.HeldDialogKind())
}

// The live reader leaves #7399/#7453/#7454's quoted options under a
// composer clear, as the launch reader does: options straight under a
// composer's edge, under a composer whose closing rule is gone, or under a
// whole ruled composer, carry no heading of their own.
func TestIssue8808QuotedOptionsUnderAComposerAreNoMenu(t *testing.T) {
	options := " ❯ 1. Yes, I trust this folder\n   2. No, exit\n\n enter to confirm · esc to cancel\n"
	for name, content := range map[string]string{
		"a ruled composer":        "────────────\n> fix it\n────────────\n" + options,
		"its closing rule gone":   "────────────\n> fix it\n" + options,
		"its top cut off":         "│ > fix it │\n╰──────────╯\n" + options,
		"options under a rule":    "────────────\n" + options,
		"options under a heading": "────────────\n Pick one\n\n" + options,
	} {
		want := name == "options under a heading"
		require.Equal(t, want, claudeLiveMenuOf(claudeScreenOf(content)), "%s:\n%s", name, content)
	}
}

// A live footer may begin with any hint only when one of them is "esc to
// …": every live menu captured has one. Hints that each read as a key and
// a verb, with no escape hint and no known first key, are no menu's footer.
func TestIssue8808LiveFooterNeedsAnEscHintWhereverItStarts(t *testing.T) {
	menu := func(footer string) string {
		return "────────────\n Pick one\n\n ❯ 1. First\n   2. Second\n\n " + footer + "\n"
	}
	for footer, want := range map[string]bool{
		"s to use this session only · enter to save · esc to cancel":    true,
		"ctrl+a to show all projects · ctrl+r to rename · esc to close": true,
		"/ to search · esc to close":                                    true,
		"s to use this session only · enter to save":                    false,
		"ctrl+a to show all projects · ctrl+r to rename":                false,
		"esc to close": false,
	} {
		require.Equal(t, want, claudeLiveMenuOf(claudeScreenOf(menu(footer))), footer)
	}
}
