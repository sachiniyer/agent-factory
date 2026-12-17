package app

import (
	"context"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sachiniyer/agent-factory/config"
)

var Version string

// Run is the main entrypoint into the application. program is the launch
// --program flag; empty means new sessions follow the configured
// default_program, re-read each time one is created (#4889).
// configuredDefault is launch's already-resolved default_program — repo-scoped
// when af was launched inside a repo — and seeds the fallback cache a failed
// re-read keeps, so a transient project-config failure cannot swap the bare
// global default in for the project's own.
func Run(ctx context.Context, program, configuredDefault string, repo *config.RepoContext) error {
	h := newHome(ctx, program, configuredDefault, repo)
	p := tea.NewProgram(
		h,
		tea.WithAltScreen(),
		tea.WithMouseCellMotion(), // Mouse scroll
	)
	// Wire the terminal-handover seams a full-screen attach needs (#2157). The
	// attach is a raw stdin proxy, so for its duration the Program must stop
	// reading the terminal — otherwise its input reader and the attach's pump race
	// each other for every byte the user types or pastes. Bubble Tea's own
	// primitives; the same pair tea.Exec uses around a child that takes over the
	// terminal. Set here rather than in newHome because only Run has the Program.
	h.releaseTerminal = p.ReleaseTerminal
	h.restoreTerminal = p.RestoreTerminal
	// Leave the terminal the way the shell expects on every way out of here — a
	// normal quit, an error, a panic, and the signals that end Run or the process —
	// whenever an attach ever drove it (#6063).
	defer h.restoreTerminalAtExit(terminalExitWriter)
	// Save the user's terminal title before af writes its own needs-you title,
	// and put it back on the way out (#8449 TP-5). Deferred after the restore
	// above, so it runs first, while the terminal is still on af's screen.
	h.pushTerminalTitle(terminalExitWriter)
	defer h.popTerminalTitle(terminalExitWriter)
	defer h.guardTerminalOnSignal(terminalExitWriter)()
	_, err := p.Run()
	return err
}
