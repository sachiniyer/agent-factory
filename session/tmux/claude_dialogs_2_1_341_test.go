package tmux

import (
	"errors"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/stretchr/testify/require"
)

// pollLaunchFrames polls a pane af launched, whose launch gate is open as
// Start leaves it, showing frames in turn, one per poll and the last one
// thereafter.
func pollLaunchFrames(t *testing.T, polls int, frames ...string) (handled bool, cmds []string) {
	t.Helper()
	advance := setClaudeTrustClock(t)
	var mu sync.Mutex
	shown := 0
	cmdExec := cmd_test.MockCmdExec{
		RunFunc: func(c *exec.Cmd) error {
			mu.Lock()
			defer mu.Unlock()
			cmds = append(cmds, strings.Join(c.Args, " "))
			return nil
		},
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			if strings.Contains(strings.Join(c.Args, " "), "display-message") {
				return []byte("0 0 0"), nil
			}
			mu.Lock()
			defer mu.Unlock()
			return []byte(frames[min(shown, len(frames)-1)]), nil
		},
	}
	session := newTmuxSession(toTmuxName("launch", ""), ProgramClaude, NewMockPtyFactory(t), cmdExec)
	session.claudeTrust.launching = true
	for i := 0; i < polls; i++ {
		advance(time.Second)
		handled = session.CheckAndHandleTrustPrompt()
		mu.Lock()
		shown++
		mu.Unlock()
	}
	return handled, cmds
}

// requireLaunchHold is requireRemnantHold on a pane af launched.
func requireLaunchHold(t *testing.T, name, content string) {
	t.Helper()
	handled, cmds := pollLaunchFrames(t, 4, content)
	require.True(t, handled, "%s: the pane shows a launch dialog and read clear:\n%s", name, visibleTextOf(content))
	require.Empty(t, sentKeystrokes(cmds), "%s: a hold sends no key; got %v", name, cmds)
}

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
		requireLaunchHold(t, name, readTrustFixture(t, name))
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

// TestIssue8801UnknownDialogHolds pins the general rule: while af launches the
// agent, a picker footer at the bottom of the pane under an option block with
// the ❯ cursor holds, without a key, under the generic subject — whatever the
// dialog says, and whatever case its footer is in.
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
		handled, cmds := pollLaunchFrames(t, 4, content)
		require.True(t, handled, name)
		require.Empty(t, sentKeystrokes(cmds), "%s: af does not know the options, so it sends no key", name)
	}
}

// The same shape on a live session is the agent's own question, or a menu the
// user opened (/model, /config): the rule leaves it to every path that already
// handles a live pane, as on master. A pane af did not launch — adopted after
// a daemon restart — has no launch gate, and a launched pane closes its gate
// once the agent's input box has been drawn last on it.
func TestIssue8801UnknownDialogOnALiveSessionStaysClear(t *testing.T) {
	handled, cmds := pollStaticPane(t, unknownDialog, 4)
	require.False(t, handled, "a pane af did not launch")
	require.Empty(t, sentKeystrokes(cmds))

	composer := readTrustFixture(t, "claude_2_1_328_idle_composer_80x24.ansi")
	require.True(t, claudeComposerIsLast(claudeScreenOf(composer)), "the fixture is the agent at its input box")
	handled, cmds = pollLaunchFrames(t, 4, composer, unknownDialog)
	require.False(t, handled, "a launched pane that has shown its input box")
	require.Empty(t, sentKeystrokes(cmds))

	// Before the input box, the same pane holds.
	handled, _ = pollLaunchFrames(t, 4, unknownDialog)
	require.True(t, handled)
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

// The title a refusal names is cut by runes, never inside a character.
func TestIssue8801UnknownDialogTitleIsCutByRunes(t *testing.T) {
	long := strings.Repeat("é", claudeUnknownDialogMaxTitle+5)
	content := " " + long + "\n\n ❯ Keep it private\n   Share it\n\n enter to confirm · esc to cancel\n"
	title, held := claudeUnknownDialogOf(claudeScreenOf(content))
	require.True(t, held)
	require.Equal(t, strings.Repeat("é", claudeUnknownDialogMaxTitle)+"…", title)
}

// liveQuestion is Claude Code's multiple-choice question as the #8807 review
// quotes its footer. It is built, not captured: the real one needs a model
// turn, so a login. /model and /config are real 2.1.357 captures, taken in a
// trusted throwaway repository by typing the command at the input box.
const liveQuestion = "  Which file should I change first?\n\n" +
	"  ❯ 1. config.go\n    2. main.go\n    3. Type something.\n\n" +
	"  Enter to select · ↑/↓ to navigate · Esc to cancel\n"

// TestIssue8801LiveMenusAreNeitherHeldNorFlagged pins the #8807 decision: the
// general rule acts only while a session starts. A live session showing the
// agent's multiple-choice question, /model or /config gets no hold from it, no
// hold kind on record (so nothing for attention to flag), and no key — the
// same as on master. Live is a launched pane that has shown its input box, or
// a pane af did not launch at all.
func TestIssue8801LiveMenusAreNeitherHeldNorFlagged(t *testing.T) {
	composer := readTrustFixture(t, "claude_2_1_357_idle_composer_100x30.ansi")
	require.True(t, claudeComposerIsLast(claudeScreenOf(composer)), "the fixture is the agent at its input box")
	model := readTrustFixture(t, "claude_2_1_357_live_model.ansi")
	_, modelShape := claudeUnknownDialogOf(claudeScreenOf(model))
	require.False(t, modelShape, "the /model menu's footer has a hint the rule does not read as a picker's")
	for name, screen := range map[string]string{
		"the multiple-choice question": liveQuestion,
		"/model":                       model,
		"/config":                      readTrustFixture(t, "claude_2_1_357_live_config.ansi"),
		"an unknown picker":            unknownDialog,
	} {
		handled, cmds := pollLaunchFrames(t, 4, composer, screen)
		require.False(t, handled, "%s after the input box", name)
		require.Empty(t, sentKeystrokes(cmds), name)

		handled, cmds = pollStaticPane(t, screen, 4)
		require.False(t, handled, "%s on a pane af did not launch", name)
		require.Empty(t, sentKeystrokes(cmds), name)
	}
	// Nothing on record either: the recorder only times a hold.
	session := newTmuxSession(toTmuxName("live", ""), ProgramClaude, NewMockPtyFactory(t), cmd_test.MockCmdExec{
		RunFunc: func(*exec.Cmd) error { return nil },
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			if strings.Contains(strings.Join(c.Args, " "), "display-message") {
				return []byte("0 0 0"), nil
			}
			return []byte(liveQuestion), nil
		},
	})
	advance := setClaudeTrustClock(t)
	for i := 0; i < 4; i++ {
		advance(claudeDialogHoldSettle)
		require.False(t, session.CheckAndHandleTrustPrompt())
	}
	require.Empty(t, session.HeldDialogKind(), "no hold kind for attention to flag")
	_, noticed := session.DialogHoldNotice()
	require.False(t, noticed, "no hold notice")
}

// TestIssue8801RestartedAgentHoldsAgain pins the other half: a session already
// past its launch that af starts anew — a relaunch, or a restore that starts
// the agent again — goes through Start, which opens the launch gate, so an
// unknown dialog on the new pane process holds again.
func TestIssue8801RestartedAgentHoldsAgain(t *testing.T) {
	var started bool
	var mu sync.Mutex
	session := newTmuxSession(toTmuxName("relaunch", ""), ProgramClaude, NewMockPtyFactory(t), cmd_test.MockCmdExec{
		RunFunc: func(c *exec.Cmd) error {
			mu.Lock()
			defer mu.Unlock()
			if !started {
				for _, arg := range c.Args {
					if arg == "has-session" {
						return errors.New("can't find session")
					}
				}
			}
			return nil
		},
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			if !started {
				return nil, errors.New("no server running")
			}
			if strings.Contains(strings.Join(c.Args, " "), "display-message") {
				return []byte("0 0 0"), nil
			}
			return []byte(unknownDialog), nil
		},
	})
	session.claudeTrust.launching = false // the previous pane process reached its input box
	_ = session.Start(t.TempDir())        // the boundary is the name proven absent, not the launch succeeding
	mu.Lock()
	started = true
	mu.Unlock()

	advance := setClaudeTrustClock(t)
	for i := 0; i < 4; i++ {
		advance(time.Second)
		require.True(t, session.CheckAndHandleTrustPrompt(), "the relaunched agent's unknown dialog holds")
	}
	require.Equal(t, DialogHoldOther, session.HeldDialogKind())
}
