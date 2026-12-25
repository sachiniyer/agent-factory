package app

import (
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/vt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// lockedEmu serializes writes from the Program's renderer goroutine and the
// test goroutine into one emulator.
type lockedEmu struct {
	mu  sync.Mutex
	emu *vt.Emulator
}

func (l *lockedEmu) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.emu.Write(p)
}

type quitTestModel struct{}

func (quitTestModel) Init() tea.Cmd                       { return nil }
func (quitTestModel) Update(tea.Msg) (tea.Model, tea.Cmd) { return quitTestModel{}, nil }
func (quitTestModel) View() string                        { return "af tui frame" }

// #8868: start af, attach, detach, quit — every byte the real path writes, from
// a real bubbletea Program and the real constants, replayed into the vt emulator.
// The shell's lines and its cursor must come back exactly as af found them, and
// no attach frame may stay on the main screen (#6063).
func TestQuitAfterAttachKeepsTheMainScreen(t *testing.T) {
	const pane = "\x1b[2J\x1b[Hattach frame top\r\nattach frame bottom"
	for _, tc := range []struct {
		name    string
		attachs []string // what each attach's pane stream writes before detach
		movedY  int      // the main-screen row the pane itself left the cursor on; 0 = untouched
	}{
		{"one attach", []string{pane}, 0},
		{"two attaches", []string{pane, pane}, 0},
		{"scroll region set", []string{pane + "\x1b[2;5r\x1b[4;1Hinside region"}, 0},
		// The pane program quit its alt screen and drew on the main one, below the
		// shell's cursor: that frame must not survive the quit (#6063).
		{"pane drew on the main screen", []string{pane + "\x1b[?1049l\x1b[7;1Hattach frame on main"}, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			emu := vt.NewEmulator(40, 10)
			_, err := emu.WriteString("old output 1\r\nold output 2\r\n$ af\r\n")
			require.NoError(t, err)
			before := emu.CursorPosition()
			out := &lockedEmu{emu: emu}

			// An os.Pipe, not nil: RestoreTerminal restarts the input reader, and a
			// file-backed one is cancelable on release.
			in, inW, err := os.Pipe()
			require.NoError(t, err)
			t.Cleanup(func() { _ = in.Close(); _ = inW.Close() })
			p := tea.NewProgram(quitTestModel{}, tea.WithAltScreen(), tea.WithMouseCellMotion(),
				tea.WithOutput(out), tea.WithInput(in), tea.WithoutSignals())
			h := &home{releaseTerminal: p.ReleaseTerminal, restoreTerminal: p.RestoreTerminal}
			done := make(chan error, 1)
			go func() { _, err := p.Run(); done <- err }()
			require.Eventually(t, func() bool {
				out.mu.Lock()
				defer out.mu.Unlock()
				return strings.Contains(emu.String(), "af tui frame")
			}, 2*time.Second, time.Millisecond, "the TUI paints its first frame")
			p.Send(struct{}{}) // returns once the event loop reads, i.e. after Run's initCancelReader: no race with ReleaseTerminal

			for _, stream := range tc.attachs {
				released := h.releaseTerminalToAttach(out)
				require.True(t, released)
				_, _ = io.WriteString(out, stream)
				// apiclient's terminal hand-back on detach.
				_, _ = io.WriteString(out, tmux.NeutralTerminalRestore)
				h.reclaimTerminalFromAttach(out, released)
			}

			p.Quit()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(2 * time.Second):
				t.Fatal("program did not quit")
			}
			h.restoreTerminalAtExit(out)

			got := emu.String()
			for i, want := range []string{"old output 1", "old output 2", "$ af"} {
				assert.Equal(t, want, lineAt(got, i), "line %d must still read %q; screen:\n%s", i, want, got)
			}
			assert.NotContains(t, got, "attach frame", "no attach frame stays on the main screen (#6063)")
			assert.NotContains(t, got, "af tui frame", "no TUI frame stays on the main screen")
			want := before
			if tc.movedY != 0 {
				want.Y = tc.movedY // the pane moved the main cursor itself; af must not move it again
			}
			assert.Equal(t, want, emu.CursorPosition(), "the shell's cursor is where af found it")
		})
	}
}

func lineAt(screen string, i int) string {
	lines := strings.Split(screen, "\n")
	if i >= len(lines) {
		return ""
	}
	return strings.TrimRight(lines[i], " ")
}
