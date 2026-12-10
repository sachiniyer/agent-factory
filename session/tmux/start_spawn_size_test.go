package tmux

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestIssue8227HeadlessSpawnCarriesTheTrustDialogFloor pins #8227's property:
// a session af starts headless is wide enough for Claude Code's folder-trust
// dialog to render unwrapped, so the gate reads it as rows and answers it as
// it does at normal widths. `new-session -d` gives a detached pane no client
// to size against — without -x/-y it keeps whatever the server or a
// transient client left (68 columns on the daemon-created session the issue
// reports, under Claude's own "at least 110 columns"). The floor rides the
// one new-session every spawn — create, restore, respawn, tab — passes
// through, so Start is where it is pinned.
func TestIssue8227HeadlessSpawnCarriesTheTrustDialogFloor(t *testing.T) {
	program := forceFreshPaneLaunch(t)
	rec := &launchCommandRecorder{}
	ptys := NewMockPtyFactory(t)
	session := newTmuxSession(toTmuxName("headless-width", ""), "claude", ptys, rec.executor(false))
	require.NoError(t, session.Start(t.TempDir()))

	var argv []string
	for _, candidate := range rec.all(ptys) {
		for _, arg := range candidate {
			if arg == "new-session" {
				argv = candidate
				break
			}
		}
	}
	require.NotNil(t, argv, "Start issued no new-session")
	programAt := -1
	for i, arg := range argv {
		if arg == program {
			programAt = i
		}
	}
	require.GreaterOrEqual(t, programAt, 0, "new-session %q carries no program", strings.Join(argv, " "))
	// -x/-y count only before the shell-command word: after it they are part
	// of the command, not options.
	cols, rows := -1, -1
	for i := 0; i+1 < programAt; i++ {
		switch argv[i] {
		case "-x":
			cols, _ = strconv.Atoi(argv[i+1])
		case "-y":
			rows, _ = strconv.Atoi(argv[i+1])
		}
	}
	require.Equal(t, spawnPaneColumns, cols,
		"new-session %q must name the spawn width — with none tmux keeps whatever a transient client left",
		strings.Join(argv, " "))
	require.Equal(t, spawnPaneRows, rows)
	require.GreaterOrEqual(t, spawnPaneColumns, 110,
		"the floor must clear Claude's own \"at least 110 columns\" minimum for the folder-trust dialog")
	require.GreaterOrEqual(t, spawnPaneRows, 19,
		"the floor must clear the dialog's painted height: on the measured 2.1.258 frame its footer is row 18")
}

// TestIssue8227ClientDrivenPaneKeepsTheSpawnFloor covers the panes a real
// `tmux attach` drives — the account login pane, the config agent: they
// skip the window-size pin so a client still resizes them, but at spawn they
// are detached like every other af pane, and their launch dialogs deserve
// the same floor until the first client attaches.
func TestIssue8227ClientDrivenPaneKeepsTheSpawnFloor(t *testing.T) {
	forceFreshPaneLaunch(t)
	rec := &launchCommandRecorder{}
	ptys := NewMockPtyFactory(t)
	session := newTmuxSession(toTmuxName("login-width", ""), "claude", ptys, rec.executor(false))
	session.SkipWindowSizePin()
	require.NoError(t, session.Start(t.TempDir()))

	var argv []string
	for _, candidate := range rec.all(ptys) {
		for _, arg := range candidate {
			if arg == "new-session" {
				argv = candidate
				break
			}
		}
	}
	require.NotNil(t, argv, "Start issued no new-session")
	joined := strings.Join(argv, " ")
	require.Contains(t, joined, " -x "+strconv.Itoa(spawnPaneColumns)+" ",
		"a pin-skipping pane is still spawned headless: %q", joined)
	require.Contains(t, joined, " -y "+strconv.Itoa(spawnPaneRows)+" ")
	require.NotContains(t, joined, "window-size manual",
		"a pin-skipping pane still pins nothing: %q", joined)
}
