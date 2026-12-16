package app

import (
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/ui/overlay"
)

// raiseSnapshotOutage drives h past the failure grace so the cannot-reach-daemon
// screen is up, through Update so the pacing tick is re-armed as in production.
func raiseSnapshotOutage(t *testing.T, h *home, clock *fakeClock) {
	t.Helper()
	failed := snapshotFetchedMsg{repoID: h.repoID, err: errors.New("connection refused")}
	_, _ = h.Update(failed)
	clock.advance(snapshotFailureGrace)
	_, _ = h.Update(failed)
	require.True(t, h.snapshotUnavailable, "precondition: the outage screen is up")
}

// TestSnapshotOutageCountsDownToTheNextAttempt pins #8449 TP-7: the
// cannot-reach-daemon screen names when the snapshot loop retries — the web's
// "retry in Ns" — from the time the landed poll re-armed the tick, and drops
// the countdown while an attempt is in flight rather than saying "0s".
func TestSnapshotOutageCountsDownToTheNextAttempt(t *testing.T) {
	h := newTestHome(t)
	clock := &fakeClock{}
	h.snapshotClock = clock.Now
	resizeHome(h, 120, 36)
	raiseSnapshotOutage(t, h, clock)

	view := ansi.Strip(h.View())
	require.Contains(t, view, "Cannot reach the daemon")
	require.Contains(t, view, "Previous sessions are retained · retrying automatically · retry in 1s.")

	// The tick fired: the attempt is in flight, so there is nothing to count.
	_, _ = h.Update(tickRefreshExternalMessage{})
	view = ansi.Strip(h.View())
	require.Contains(t, view, "Previous sessions are retained · retrying automatically.")
	require.NotContains(t, view, "retry in")
}

// TestSnapshotRetryInRoundsUpAndExpires: the countdown is whole seconds rounded
// up, and an attempt time already passed reads as none.
func TestSnapshotRetryInRoundsUpAndExpires(t *testing.T) {
	h := newTestHome(t)
	clock := &fakeClock{}
	h.snapshotClock = clock.Now
	require.Zero(t, h.snapshotRetryIn(), "nothing scheduled yet")

	h.snapshotNextAttempt = clock.Now().Add(2500 * time.Millisecond)
	require.Equal(t, 3, h.snapshotRetryIn())
	clock.advance(1500 * time.Millisecond)
	require.Equal(t, 1, h.snapshotRetryIn())
	clock.advance(time.Second)
	require.Zero(t, h.snapshotRetryIn())
	require.Equal(t, "Previous sessions are retained · retrying automatically.", h.snapshotUnavailableDetail())

	_ = h.armSnapshotTick()
	require.Equal(t, clock.Now().Add(snapshotRefreshInterval), h.snapshotNextAttempt)
}

// TestHelpVersionFooter pins #8449 TP-13's wording: "af <version>", and the
// daemon's version only when it differs.
func TestHelpVersionFooter(t *testing.T) {
	for _, tc := range []struct{ af, daemon, want string }{
		{"1.0.383", "", "af 1.0.383"},
		{"1.0.383", "1.0.383", "af 1.0.383"},
		{"1.0.383", "1.0.380", "af 1.0.383 · daemon 1.0.380"},
		{"", "1.0.380", "daemon 1.0.380"},
		{"", "", ""},
	} {
		require.Equalf(t, tc.want, ansi.Strip(helpVersionFooter(tc.af, tc.daemon)), "af %q daemon %q", tc.af, tc.daemon)
	}
}

// TestGeneralHelpEndsWithVersions: the ? overlay's last line is the version
// footer, carrying the daemon version the listener health poll reported.
func TestGeneralHelpEndsWithVersions(t *testing.T) {
	old := Version
	t.Cleanup(func() { Version = old })
	Version = "1.0.383"

	h := newTestHome(t)
	_, _ = h.handleWebListenerNotice(webListenerNoticeMsg{daemonVersion: "1.0.380"})
	require.Equal(t, "1.0.380", h.daemonVersion)
	// A failed read keeps the last version heard.
	_, _ = h.handleWebListenerNotice(webListenerNoticeMsg{})
	require.Equal(t, "1.0.380", h.daemonVersion)

	for _, w := range []int{0, 60} {
		content := ansi.Strip(helpTypeGeneral{daemonVersion: h.daemonVersion}.toContentWidth(w))
		lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
		require.Equalf(t, "af 1.0.383 · daemon 1.0.380", strings.TrimSpace(lines[len(lines)-1]), "width %d", w)
	}
	content := ansi.Strip(helpTypeGeneral{daemonVersion: "1.0.383"}.toContentWidth(60))
	require.NotContains(t, content, "daemon 1.0.383", "a matching daemon is not named twice")

	// The ? key opens the overlay with the polled version.
	resizeHome(h, 200, 90)
	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("?")})
	require.Equal(t, stateHelp, h.state)
	require.Contains(t, ansi.Strip(h.View()), "af 1.0.383 · daemon 1.0.380")
}

// TestRailTitleChipTakesActiveProjectColour pins the app half of #8449 TP-11:
// the registry colour on the active project's row reaches the rail title chip,
// and a project without one clears it.
func TestRailTitleChipTakesActiveProjectColour(t *testing.T) {
	h := newTestHome(t)
	h.repoRoot, h.repoID = "/repos/alpha", "alpha"
	h.sidebar.SetProjectName("alpha")
	h.setSidebarProjects([]overlay.Project{
		{RepoID: "alpha", Name: "alpha", Root: "/repos/alpha", Color: "#2f5fd8"},
		{RepoID: "beta", Name: "beta", Root: "/repos/beta"},
	}, false)
	rows := h.projects.Projects()
	require.Equal(t, "#2f5fd8", rows[0].Color, "the colour reaches the Projects rows")

	h.syncProjectChipColor()
	require.Equal(t, "#2f5fd8", h.sidebar.ProjectColor())

	h.repoRoot, h.repoID = "/repos/beta", "beta"
	h.syncProjectChipColor()
	require.Empty(t, h.sidebar.ProjectColor(), "a project with no colour clears the swatch")
}
