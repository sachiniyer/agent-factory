package app

import (
	"io"
	"path/filepath"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/tree"
)

// The terminal title carries the needs-you count while af runs (#8449 TP-5):
// "(2) af · repo" while two sessions need the user, "af · repo" otherwise. The
// user's own title is pushed onto xterm's title stack when Run starts and popped
// on every way out of it, so a quit, an error, a recovered panic and the signals
// guardTerminalOnSignal handles all hand the shell back the title it had.
//
// Inside tmux the OSC 2 sets the pane title, and a terminal that ignores OSC or
// has no title stack ignores all three sequences, so the feature is harmless
// where it cannot show.

// pushTerminalTitle saves the user's title before af writes its own.
func (m *home) pushTerminalTitle(out io.Writer) {
	if m.titlePushed.CompareAndSwap(false, true) {
		_, _ = io.WriteString(out, ui.TerminalTitlePush)
	}
}

// popTerminalTitle restores the title pushTerminalTitle saved. It writes at
// most once per push, so the deferred restore and the signal guard cannot both
// pop and take an entry off the stack that af never put there.
func (m *home) popTerminalTitle(out io.Writer) {
	if m.titlePushed.CompareAndSwap(true, false) {
		_, _ = io.WriteString(out, ui.TerminalTitlePop)
	}
}

// liveAttentionCount is the fleet's needs-you count: live rows the "!" mark
// paints on (tree.AttentionShown), the same count the Sessions header and the
// interactive status bar show (#8449 TP-4).
func (m *home) liveAttentionCount() int {
	if m.store == nil {
		return 0
	}
	return countNeedsYou(m.store.GetInstances())
}

func countNeedsYou(instances []*session.Instance) int {
	count := 0
	for _, inst := range instances {
		if inst.ShownArchived() {
			continue
		}
		if tree.AttentionShown(inst) {
			count++
		}
	}
	return count
}

// terminalTitleCmd returns the command that writes the terminal title, or nil
// when it has not changed since the last write: Update calls it for every
// message, and the title is written only on a change, never once per frame.
//
// While a full-screen attach holds the terminal nothing is written: the attach
// owns the terminal's bytes and the TUI's renderer is released. A nested client
// may set its own title meanwhile, so once the TUI has the terminal back
// (titleStale) the title is written again even if af's own value is unchanged.
func (m *home) terminalTitleCmd() tea.Cmd {
	// No title is written that af could not restore: only a Run that pushed the
	// user's title manages it (a headless home in a test never does).
	if !m.titlePushed.Load() || m.attached.Load() {
		return nil
	}
	if m.titleStale.Swap(false) {
		m.titleTracker.Invalidate()
	}
	title := ui.TerminalTitle(m.titleProject(), m.liveAttentionCount())
	if !m.titleTracker.Next(title) {
		return nil
	}
	return tea.SetWindowTitle(title)
}

// titleProject is the project the title names: the rail title chip's name,
// set by a project switch, else the repo this run was launched in (the chip is
// empty at launch, and launching in a repo scopes the TUI to it). Registry mode
// has neither, and the title is plain "af".
func (m *home) titleProject() string {
	if m.sidebar != nil {
		if name := m.sidebar.ProjectName(); name != "" {
			return name
		}
	}
	if m.repoRoot != "" {
		return filepath.Base(m.repoRoot)
	}
	return ""
}

// withTerminalTitle adds the title write, when there is one, to the command an
// Update returns.
func (m *home) withTerminalTitle(cmd tea.Cmd) tea.Cmd {
	title := m.terminalTitleCmd()
	if title == nil {
		return cmd
	}
	if cmd == nil {
		return title
	}
	return tea.Batch(cmd, title)
}
