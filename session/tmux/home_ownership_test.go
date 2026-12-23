package tmux

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/cmd"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// #8109: tmux session names carry no af home, so two homes under one uid can
// hold the same name. These pin the property on a real, private tmux server:
// af never probes as its own, closes or kills a session whose AF_HOME marker
// names another home, while a marker-less session (pre-marker build, tmux <
// 3.2) keeps master's behavior so an upgrade strands nothing.

// startHomeMarkedSession starts a long-running session on the test's private
// server, stamped with AF_HOME=home as sessionEnvFlags would, or with no
// marker at all when home is empty.
func startHomeMarkedSession(t *testing.T, name, home string) {
	t.Helper()
	args := []string{"new-session", "-d", "-s", name}
	if home != "" {
		args = append(args, "-e", EnvMarkerHome+"="+home)
	}
	require.NoError(t, exec.Command("tmux", append(args, "sleep 300")...).Run())
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", ExactTarget(name)).Run() })
}

func tmuxSessionPresent(name string) bool {
	return exec.Command("tmux", "has-session", "-t="+name).Run() == nil
}

func livenessOf(name string) probeAnswer {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	return probeSessionAs(ctx, cmd.MakeExecutor(), name, probeLiveness)
}

func TestForeignHomeSessionIsNeitherProbedAsOursNorClosed(t *testing.T) {
	testguard.IsolateTmux(t)
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	other := t.TempDir()
	const name = "af_8109_foreign"
	startHomeMarkedSession(t, name, other)

	a := livenessOf(name)
	require.False(t, a.known, "another home's session must read unknown, never this home's live agent")
	require.False(t, a.exists)

	s := NewTmuxSessionFromSanitizedName(name, "sh")
	_, _, err := s.restoreExistence()
	require.Error(t, err, "restore must refuse to attach to another home's session")
	require.Contains(t, err.Error(), other)

	state, err := s.Close()
	require.Error(t, err)
	require.Equal(t, PaneStateUnknown, state)
	require.True(t, tmuxSessionPresent(name), "Close killed another af home's session")

	state, _, err = s.CloseAndWaitForPaneExitReportingBlindness()
	require.Error(t, err)
	require.Equal(t, PaneStateUnknown, state, "a refused teardown must not license worktree cleanup")
	require.True(t, tmuxSessionPresent(name), "CloseAndWaitForPaneExit killed another af home's session")
}

func TestOwnAndUnmarkedSessionsStillProbeAndClose(t *testing.T) {
	testguard.IsolateTmux(t)
	own := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", own)
	for name, home := range map[string]string{
		"af_8109_own":      own,
		"af_8109_unmarked": "", // pre-marker build or tmux < 3.2: kept as ours
	} {
		startHomeMarkedSession(t, name, home)

		a := livenessOf(name)
		require.True(t, a.known && a.exists, "%s must still read alive", name)

		s := NewTmuxSessionFromSanitizedName(name, "sh")
		state, _, err := s.CloseAndWaitForPaneExitReportingBlindness()
		require.NoError(t, err, name)
		require.Equal(t, PaneStateKnown, state, name)
		require.False(t, tmuxSessionPresent(name), "%s must still be closable", name)

		// Already gone: the marker read fails, the strict probe proves absence,
		// and the close stays idempotent (#967).
		_, err = s.Close()
		require.NoError(t, err, name)
	}
}
