package tmux

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// A process tab's tmux SESSION killed while the tmux server stays alive answers
// display-message exit 0 with EVERY pane-sourced field empty — only the
// server-global version and the command-equality digit ("1", empty==empty) fill.
// Before the fix readPaneExit folded this "answered, nothing there" reply into
// the same branch as a live running pane (field(0) != "1" ⇒ known:true), so
// ProbePaneExit returned the byte-identical tuple a live session returns and the
// tab's Exit was never recorded while the daemon stayed live. The vanished reply
// now reads UNKNOWN — "tmux could not say the pane is alive" — distinct from a
// live pane's known:true and the same fail-safe direction a timeout takes. See
// the sibling readPaneRow, which classifies the identical reply as
// errPaneQueryFoundNoPane.

// vanishedSessionExpand builds the reply a missing session produces for any of
// the pane-query formats: every pane-sourced field empty, only the server
// version and the command-equality digit ("1", empty==empty) filled. Measured on
// tmux 3.5a against paneExitFormat: `|||||3.5a||||1|`.
func vanishedSessionExpand(version string) *strings.Replacer {
	return strings.NewReplacer(
		"#{pane_dead}", "",
		"#{pane_dead_status}", "",
		"#{pane_dead_time}", "",
		"#{pane_dead_signal}", "",
		"#{pane_pid}", "",
		"#{version}", version,
		"#{"+PanePidMarker+"}", "",
		"#{"+paneDeathsMarker+"}", "",
		"#{pane_tty}", "",
		paneCommandMatchField, "1",
		"#{pane_start_command}", "",
	)
}

// ProbePaneExit must NOT read a killed session's pane-less reply as a live pane.
// A vanished session answers known:false, dead:false — the fail-safe direction
// — not the byte-identical (false, 0, false, zero, true) a live pane answers.
func TestProbePaneExitKilledSessionAnswersUnknown(t *testing.T) {
	vanished := vanishedSessionExpand("3.5a")
	ts := NewTmuxSessionWithDeps("pane-vanished", "true", nil, cmd_test.MockCmdExec{
		RunFunc: func(*exec.Cmd) error { return nil },
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			s := c.String()
			if strings.Contains(s, "display-message") || strings.Contains(s, "list-panes") {
				return []byte(vanished.Replace(c.Args[len(c.Args)-1]) + "\n"), nil
			}
			return nil, nil
		},
	})
	dead, status, statusKnown, at, known := ts.ProbePaneExit()
	assert.False(t, known, "a killed session's pane-less reply must not read as a live pane")
	assert.False(t, dead)
	assert.False(t, statusKnown, "no status is fabricated for a session that answered no pane")
	assert.Zero(t, status)
	assert.True(t, at.IsZero(), "no exit time is fabricated for a session that answered no pane")
}

// The live pane (pane_dead "0", pane_pid populated) must keep reading alive:
// known:true, dead:false. This is the regression guard for the discriminator — a
// live pane's pane_pid is never empty, so the vanished-session branch cannot
// swallow it.
func TestProbePaneExitLivePaneIsDistinctFromAVanishedSession(t *testing.T) {
	live := strings.NewReplacer(
		"#{pane_dead}", "0",
		"#{pane_pid}", "6558",
		"#{version}", "3.5a",
		"#{pane_tty}", "/dev/pts/1",
		paneCommandMatchField, "1",
	)
	ts := NewTmuxSessionWithDeps("pane-live-distinct", "true", nil, cmd_test.MockCmdExec{
		RunFunc: func(*exec.Cmd) error { return nil },
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			if strings.Contains(c.String(), "display-message") || strings.Contains(c.String(), "list-panes") {
				return []byte(live.Replace(c.Args[len(c.Args)-1]) + "\n"), nil
			}
			return nil, nil
		},
	})
	dead, _, _, _, known := ts.ProbePaneExit()
	assert.True(t, known, "a live pane with a populated pane_pid must still read alive")
	assert.False(t, dead)
}

// Real-tmux reproduction: create a session running `sleep 600`, kill it while a
// second session keeps the server alive, and confirm ProbePaneExit answers
// known:false — distinct from the live answer the same session gave before the
// kill. This is the end-to-end proof against the same path the bug took.
func TestProbePaneExitKilledSessionAnswersUnknownOnRealTmux(t *testing.T) {
	testguard.IsolateTmux(t)
	name := fmt.Sprintf("af_test_vanished_%d", time.Now().UnixNano())
	keepalive := fmt.Sprintf("af_test_keepalive_%d", time.Now().UnixNano())
	// A second session holds the tmux server alive after the probe session is
	// killed — the bug's trigger (server stays up, this session vanishes).
	require.NoError(t, exec.Command("tmux", "new-session", "-d", "-s", keepalive, "sleep 300").Run())
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", ExactTarget(keepalive)).Run() })

	require.NoError(t, exec.Command("tmux", "new-session", "-d", "-s", name, afPaneLaunch("sleep 600"),
		";", "set-option", "-w", "-t", ExactTarget(name), "remain-on-exit", "on").Run())
	require.NoError(t, exec.Command("tmux", panePidStampArgs(ExactTarget(name))...).Run())
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", ExactTarget(name)).Run() })
	require.Equal(t, "0", tmuxDisplay(t, name, "#{pane_dead}"), "sanity: the pane is alive")
	require.NotEqual(t, "", tmuxDisplay(t, name, "#{"+PanePidMarker+"}"),
		"sanity: af stamped the recorded command's pane")

	// The live session answers alive. The recorded command's pane is live, so
	// its pane_pid is populated and the probe reports known:true, dead:false.
	live := NewTmuxSessionFromSanitizedName(name, "sleep 600")
	dead, _, _, _, known := live.ProbePaneExit()
	require.True(t, known, "a live session's pane must read known")
	require.False(t, dead)

	// Kill the probe session while the server stays alive (keepalive holds it).
	require.NoError(t, exec.Command("tmux", "kill-session", "-t", ExactTarget(name)).Run())

	vanished := NewTmuxSessionFromSanitizedName(name, "sleep 600")
	dead, _, _, _, known = vanished.ProbePaneExit()
	assert.False(t, known, "a killed session's pane-less reply must read unknown, not alive")
	assert.False(t, dead)
}
