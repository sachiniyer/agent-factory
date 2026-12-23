package tmux

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
	return NewTmuxSessionFromSanitizedName(name, "sh").probeOwnSessionAs(ctx, probeLiveness)
}

// countingExec is the real executor, counting the tmux processes it starts.
type countingExec struct {
	cmd.Executor
	n int
}

func (e *countingExec) Run(c *exec.Cmd) error { e.n++; return e.Executor.Run(c) }
func (e *countingExec) Output(c *exec.Cmd) ([]byte, error) {
	e.n++
	return e.Executor.Output(c)
}

// The verdict is read once per incarnation: an idle poll costs the one tmux
// process it cost before #8109, and a session that takes over the name is a
// new incarnation and is read afresh.
func TestHomeVerdictIsReadOncePerIncarnation(t *testing.T) {
	testguard.IsolateTmux(t)
	own := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", own)
	const name = "af_8109_cached"
	startHomeMarkedSession(t, name, own)

	exe := &countingExec{Executor: cmd.MakeExecutor()}
	s := NewTmuxSessionFromSanitizedNameWithDeps(name, "sh", MakePtyFactory(), exe)
	exists, known, notOurs := s.ProbeSessionLiveness()
	require.True(t, exists && known)
	require.NoError(t, notOurs)
	first := exe.n
	for range 3 {
		exe.n = 0
		exists, known, notOurs = s.ProbeSessionLiveness()
		require.True(t, exists && known)
		require.NoError(t, notOurs)
		require.Equal(t, 1, exe.n, "an idle poll must cost one tmux process, as before #8109")
	}
	require.Equal(t, 2, first, "the first poll reads the marker once")

	// Another home's session takes over the name: a new incarnation, read afresh.
	require.NoError(t, exec.Command("tmux", "kill-session", "-t", ExactTarget(name)).Run())
	startHomeMarkedSession(t, name, t.TempDir())
	_, known, notOurs = s.ProbeSessionLiveness()
	require.False(t, known, "a replacement under the same name must not inherit the cached verdict")
	require.ErrorIs(t, notOurs, errSessionNotThisHomes)
}

// ptyFactoryStartingForeign stands in for another home creating the same name
// between Start's existence gate and its PTY failure (#8109 review P3).
type ptyFactoryStartingForeign struct {
	t          *testing.T
	name, home string
}

func (f ptyFactoryStartingForeign) Start(*exec.Cmd) (*os.File, error) {
	startHomeMarkedSession(f.t, f.name, f.home)
	return nil, fmt.Errorf("simulated pty start failure")
}

func TestStartFailureCleanupLeavesAnotherHomesSessionStanding(t *testing.T) {
	testguard.IsolateTmux(t)
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	forceNewSessionEnvMarkers(t, false)
	s := NewTmuxSessionWithDeps("8109-start", "sh",
		ptyFactoryStartingForeign{t: t, name: toTmuxName("8109-start", ""), home: t.TempDir()}, cmd.MakeExecutor())

	err := s.Start(t.TempDir())
	require.ErrorIs(t, err, ErrSessionNotStarted)
	require.ErrorIs(t, err, errSessionNotThisHomes)
	require.True(t, tmuxSessionPresent(toTmuxName("8109-start", "")), "Start's cleanup killed another af home's session")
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

// A tmux that rejects the chained display-message (an older release, a target
// form it does not take) must not turn a live session into a dead one: only a
// plain has-session may say the session is gone, and with no incarnation the
// ownership is read by name (#8686 review).
func TestFailedIncarnationReadFallsBackToAPlainHasSession(t *testing.T) {
	own := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", own)
	const name = "af_8109_olddisplay"
	plain := filepath.Join(t.TempDir(), "plain-has-session")
	scriptedTmuxOnPath(t, `
has-session)
  case "$*" in *display-message*) echo "unknown command: display-message" >&2; exit 1 ;; esac
  : > `+plain+`; exit 0 ;;
show-environment)
  [ "$3" = "=`+name+`:" ] && [ "$4" = AF_HOME ] && { echo "AF_HOME=`+own+`"; exit 0; }
  echo "ownership read by anything but the name" >&2; exit 1 ;;`)

	for _, kind := range []probeKind{probeLiveness, probeRestore} {
		ctx, cancel := tmuxTimeoutContext()
		a := NewTmuxSessionFromSanitizedName(name, "sh").probeOwnSessionAs(ctx, kind)
		cancel()
		require.True(t, a.known && a.exists, "a failed display-message must not read a live session as gone (kind %d): %+v", kind, a)
		require.NoError(t, a.notOurs)
		require.FileExists(t, plain, "the failure must be re-asked with a plain has-session")
	}
}

// A marker and home that are both absolute but cannot be examined yet (the
// marker names this home by a symlink that does not exist yet) are unknown,
// and asked again on the next probe rather than remembered for the
// incarnation (Codex on #8686).
func TestUnexaminableHomeIsReaskedNotCached(t *testing.T) {
	testguard.IsolateTmux(t)
	own := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", own)
	alias := filepath.Join(t.TempDir(), "alias")
	const name = "af_8109_alias"
	startHomeMarkedSession(t, name, alias)

	s := NewTmuxSessionFromSanitizedName(name, "sh")
	_, known, notOurs := s.ProbeSessionLiveness()
	require.False(t, known, "a home marker that cannot be examined is unknown")
	require.ErrorIs(t, notOurs, errSessionNotThisHomes)

	require.NoError(t, os.Symlink(own, alias))
	exists, known, notOurs := s.ProbeSessionLiveness()
	require.NoError(t, notOurs, "the comparison must be asked again once the filesystem answers")
	require.True(t, exists && known)
}
