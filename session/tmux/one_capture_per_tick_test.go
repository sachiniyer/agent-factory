package tmux

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
)

// TestStatusTickCapturesAnIdleAgentPaneOnce pins #6976: the status tick's
// trust/permission gate reads the same capture the observation reads. Before,
// the gate captured the pane by name and the observation captured it again
// with its identity line, so every claude/codex pane cost two tmux processes a
// tick and the two verdicts of one tick could rest on two different screens.
func TestStatusTickCapturesAnIdleAgentPaneOnce(t *testing.T) {
	gen := &tmuxGeneration{sessionID: "$5", serverPID: "111", created: "222"}
	for _, tc := range []struct{ program, pane string }{
		{"claude", "claude_2_1_328_idle_composer_80x24.ansi"},
		{"codex", "codex_0_174_0_composer.ansi"},
	} {
		t.Run(tc.program, func(t *testing.T) {
			pane, err := os.ReadFile(filepath.Join("testdata", tc.pane))
			require.NoError(t, err)
			name := toTmuxName("one-capture-"+tc.program, "")
			var calls []string
			exe := cmd_test.MockCmdExec{
				RunFunc: func(c *exec.Cmd) error {
					calls = append(calls, strings.Join(c.Args, " "))
					return nil
				},
				OutputFunc: func(c *exec.Cmd) ([]byte, error) {
					calls = append(calls, strings.Join(c.Args, " "))
					return []byte(captureIdentityPrefix + "111 222 0 " + name + "\n" + string(pane)), nil
				},
			}
			s := newTmuxSession(name, tc.program, NewMockPtyFactory(t), exe)
			// The generation probe is not due, so the capture is the tick's
			// only reason to run tmux.
			s.monitor = &statusMonitor{generation: gen, lastGenerationProbe: time.Now()}
			for range 3 {
				calls = nil
				_, _, content, _, captured, _ := s.HasUpdatedObserved(nil, true)
				require.True(t, captured)
				require.Equal(t, string(pane), content)
				require.Len(t, calls, 1, "an idle %s pane must cost one tmux process per tick, got %q", tc.program, calls)
				require.Contains(t, calls[0], "capture-pane")
				require.Contains(t, calls[0], captureIdentityPrefix)
			}
		})
	}
}
