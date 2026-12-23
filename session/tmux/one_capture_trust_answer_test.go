package tmux

import (
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
)

// TestStatusTickObservesThePaneAfterItAnswersATrustDialog pins the other half
// of #8761: the gate now reads the observation's own capture, so a tick whose
// gate answers a dialog must capture again and observe the screen AFTER the
// dismissal — the order the poll had when the gate captured first. A tick that
// types nothing captures once.
func TestStatusTickObservesThePaneAfterItAnswersATrustDialog(t *testing.T) {
	dialog := readTrustFixture(t, "claude_2_1_113_folder_trust_dialog.ansi")
	composer := readTrustFixture(t, "claude_2_1_328_idle_composer_80x24.ansi")
	advance := setClaudeTrustClock(t)
	gen := &tmuxGeneration{sessionID: "$5", serverPID: "111", created: "222"}
	name := toTmuxName("trust-answer", "")
	answered := false
	captures := 0
	var keys []string
	exe := cmd_test.MockCmdExec{
		RunFunc: func(c *exec.Cmd) error {
			args := strings.Join(c.Args, " ")
			if strings.Contains(args, "send-keys") {
				keys = append(keys, injectedKeyNames([]string{args})...)
				if strings.HasSuffix(args, " Enter") {
					answered = true
				}
			}
			return nil
		},
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			args := strings.Join(c.Args, " ")
			pane := dialog
			if answered {
				pane = composer
			}
			switch {
			case strings.Contains(args, captureIdentityPrefix):
				captures++
				return []byte(captureIdentityPrefix + "111 222 0 " + name + "\n" + pane), nil
			case strings.Contains(args, "display-message"):
				return []byte("0 0 0"), nil
			default:
				return []byte(pane), nil
			}
		},
	}
	s := newTmuxSession(name, ProgramClaude, NewMockPtyFactory(t), exe)
	s.monitor = &statusMonitor{generation: gen, lastGenerationProbe: time.Now()}
	for tick := 0; tick < 6 && !answered; tick++ {
		advance(time.Second)
		captures = 0
		_, _, content, _, captured, _ := s.HasUpdatedObserved(nil, true)
		require.True(t, captured)
		if answered {
			require.Equal(t, composer, content, "the tick that answered the dialog must observe the screen after it")
			require.Equal(t, 2, captures, "the answering tick captures once more, for the screen after the dismissal")
		} else {
			require.Equal(t, dialog, content)
			require.Equal(t, 1, captures, "a tick that types nothing captures the pane once")
		}
	}
	require.True(t, answered, "the gate never answered the dialog; keys sent: %q", keys)
}
