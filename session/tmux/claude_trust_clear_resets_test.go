package tmux

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	cmd_test "github.com/sachiniyer/agent-factory/cmd/cmd_test"
)

// The Claude branch's clear path resets two pieces of dialog memory (#8841
// review, P3: neither had a test). Each test drives the real handler over a
// dialog, a dialog-free frame, then a dialog again.

// claudeTrustClearFrame is a composer with no dialog on the pane: the handler
// reads it clear.
const claudeTrustClearFrame = "╭──────────────────────────────────────────╮\n│ > Try \"how do I…\"                        │\n╰──────────────────────────────────────────╯\n? for shortcuts\n"

// A dialog-free frame restarts the settle clock. Without that, a second
// dialog would be typed into on its first poll, on the strength of a first
// dialog seen long before, which is the early key Claude Code drops
// (TestCheckAndHandleTrustPrompt_ClaudeFolderTrustWaitsForTheDialogToSettle).
func TestCheckAndHandleTrustPrompt_ClearFrameRestartsTheSettleClock(t *testing.T) {
	advance := setClaudeTrustClock(t)
	pane := &claudeFolderTrustPane{options: []string{claudeTrustNoLabel, claudeTrustYesLabel}}
	session, keys := claudeTrustSession(t, pane)

	require.True(t, session.CheckAndHandleTrustPrompt(), "the first dialog is seen, and its settle clock starts")
	require.Empty(t, injectedKeyNames(*keys))
	advance(4 * claudeTrustSettleDelay) // the first dialog has long settled

	// The dialog goes: a pane with no dialog on it.
	pane.mu.Lock()
	pane.frozen, pane.stale = true, claudeTrustClearFrame
	pane.mu.Unlock()
	require.False(t, session.CheckAndHandleTrustPrompt(), "a composer with no dialog reads clear")

	// A dialog again, on the very next poll: it has only just been painted.
	pane.mu.Lock()
	pane.frozen, pane.stale = false, ""
	pane.mu.Unlock()
	require.True(t, session.CheckAndHandleTrustPrompt())
	require.Empty(t, injectedKeyNames(*keys),
		"af must not type into a dialog it has only just seen, whatever an earlier dialog's clock said; got %v", *keys)

	// Once this dialog has settled, af answers it as usual.
	advance(claudeTrustSettleDelay)
	require.True(t, session.CheckAndHandleTrustPrompt())
	require.Equal(t, []string{"Down", "Enter"}, injectedKeyNames(*keys))
}

// A dialog-free frame retires the refusal notice, so a later dialog af cannot
// read is reported again rather than swallowed by the first report.
func TestCheckAndHandleTrustPrompt_ClearFrameLetsALaterUnreadableDialogBeReportedAgain(t *testing.T) {
	setClaudeTrustClock(t)
	_, _, errLog := captureTrustPromptLogs(t)
	// The six-server picker with its header scrolled off: held, and refused
	// once, by name (TestCheckAndHandleTrustPrompt_Issue7463PickerWithItsHeaderScrolledOffHolds).
	unreadable := strings.Join([]string{
		"  Select any you wish to enable.",
		"",
		"  MCP servers may execute code or access system resources. All tool calls",
		"  require approval. Learn more in the MCP documentation.",
		"",
		"  ❯ [✔] probe-1",
		"    [✔] probe-2",
		"    [✔] probe-3",
		"    [✔] probe-4",
		"  ↓ [✔] probe-5",
		"       Enable selected",
		" Space to select · Esc to reject all",
	}, "\n")
	content := unreadable
	var cmds []string
	session := newTmuxSession(toTmuxName("reported", ""), ProgramClaude, NewMockPtyFactory(t), cmd_test.MockCmdExec{
		RunFunc: func(c *exec.Cmd) error {
			cmds = append(cmds, strings.Join(c.Args, " "))
			return nil
		},
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			if strings.Contains(strings.Join(c.Args, " "), "display-message") {
				return []byte("0 0 0"), nil
			}
			return []byte(content), nil
		},
	})
	refusals := func() int { return strings.Count(errLog.String(), "refusing to answer") }

	for i := 0; i < 3; i++ {
		require.True(t, session.CheckAndHandleTrustPrompt())
	}
	require.Equal(t, 1, refusals(), "the first unreadable dialog is reported once, not once per poll")

	content = claudeTrustClearFrame
	require.False(t, session.CheckAndHandleTrustPrompt())

	content = unreadable
	for i := 0; i < 3; i++ {
		require.True(t, session.CheckAndHandleTrustPrompt())
	}
	require.Equal(t, 2, refusals(), "the dialog that came back is reported again, once")
	require.Empty(t, sentKeystrokes(cmds), "no key at any point")
}
