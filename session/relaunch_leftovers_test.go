package session

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// These drive a relaunch's stop against real processes on a private tmux
// server (testguard.IsolateTmux) in the shapes #8851 names. Each one starts a
// marked agent session, records its pane the way Start does, ends the pane so
// the session vanishes, and then relaunches a dead agent (wasAlive false).

// loopingHelper is the background command Claude leaves behind: started
// detached (setsid) so it leaves the pane's kernel session, ignoring the
// pane's hangup, and looping on sleep — so one pid stays and one keeps
// changing, as in the issue. It writes its own pid to pidFile.
func loopingHelper(pidFile string) string {
	return detachCommand() + " sh -c 'trap \"\" HUP; echo $$ >\"" + pidFile + "\"; while :; do sleep 0.2; done' </dev/null >/dev/null 2>&1 &"
}

// detachCommand is setsid(1) where it exists. macOS ships no setsid binary, so
// there the fixture never started and never wrote its pid (#8885); perl, which
// macOS does ship, makes the same setsid(2) call before exec'ing the command.
func detachCommand() string {
	if _, err := exec.LookPath("setsid"); err == nil {
		return "setsid"
	}
	return `perl -MPOSIX -e 'defined(POSIX::setsid()) or die "setsid: $!"; exec @ARGV or die "exec: $!"'`
}

// darwinRefusesLeftovers: on darwin the #8851 leftover admission never admits.
// Its ancestry walk (leftoverAncestryClear) accepts an ancestor only when it is
// positively not tmux, and every chain there ends at launchd, pid 1, whose
// command line an unprivileged process may not read: TmuxIdentityOf answers
// TmuxUnknown and the walk refuses (#8885). That is the safe direction — the
// relaunch refuses with its advice and signals nothing — so the tests pin it
// rather than relax the walk.
func darwinRefusesLeftovers() bool {
	return runtime.GOOS == "darwin" && os.Geteuid() != 0
}

// TestRelaunchClearsADetachedHelperLeftByAVanishedAgent is the issue's shape:
// the helper is reparented away from the pane, outside the pane root's SID,
// with no recorded pair and no proven ancestor, carrying the session's markers
// and exactly its launch generation. The relaunch clears it and starts the
// replacement. Without #8851 it refuses with "no captured predecessor to
// place" on every attempt.
func TestRelaunchClearsADetachedHelperLeftByAVanishedAgent(t *testing.T) {
	testguard.IsolateTmux(t)
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	name := leftoverSessionName()
	pidFile := filepath.Join(t.TempDir(), "helper.pid")

	ts, root := spawnMarkedAgent(t, name, home, "gen-8851", loopingHelper(pidFile)+" exec sleep 300")
	helper := waitForPIDFile(t, pidFile)
	require.NotEqual(t, root.PID, helper.SID, "the helper must have left the pane's kernel session, as setsid does")
	vanishAgent(t, name, root, helper)
	var logged syncBuffer
	log.CaptureOutput(t, log.WarningLog, "", &logged)

	respawned := 0
	err := stopThenRespawn("t", ts, false, func() {}, func() error { respawned++; return nil })
	if darwinRefusesLeftovers() {
		require.Error(t, err, "darwin cannot read launchd's command line, so the leftover is refused")
		require.Zero(t, respawned)
		require.True(t, proctree.AliveSame(helper), "a refused relaunch must not signal the helper")
		return
	}
	require.NoError(t, err, "the vanished agent's own leftover must be cleared, not refused")
	require.Equal(t, 1, respawned)
	require.False(t, proctree.AliveSame(helper), "the detached helper must be gone after the relaunch")

	// One line names what was stopped: pid and command name, never arguments.
	var stopped []string
	for _, line := range strings.Split(logged.String(), "\n") {
		if strings.Contains(line, "relaunch stopped processes left by its vanished agent") {
			stopped = append(stopped, line)
		}
	}
	require.Len(t, stopped, 1, "one log line per relaunch: %s", logged.String())
	require.Contains(t, stopped[0], fmt.Sprintf("%d (sh)", helper.PID))
	require.NotContains(t, stopped[0], "while", "the log must not carry a process's arguments")
}

// syncBuffer is a bytes.Buffer safe to log into from the sweep's goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A marked process from this home and name but a DIFFERENT generation is not
// this launch's leftover: it is left alone, nothing at all is signalled — not
// even this launch's own helper — and the relaunch still refuses.
func TestRelaunchLeavesAnotherGenerationAloneAndRefuses(t *testing.T) {
	testguard.IsolateTmux(t)
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	name := leftoverSessionName()
	pidFile := filepath.Join(t.TempDir(), "helper.pid")

	ts, root := spawnMarkedAgent(t, name, home, "gen-own", loopingHelper(pidFile)+" exec sleep 300")
	helper := waitForPIDFile(t, pidFile)
	vanishAgent(t, name, root, helper)
	foreign := spawnDetachedMarked(t, name, home, "gen-other")

	respawned := 0
	err := stopThenRespawn("t", ts, false, func() {}, func() error { respawned++; return nil })
	require.Error(t, err)
	require.Contains(t, err.Error(), "gen-other")
	require.Zero(t, respawned)
	require.True(t, proctree.AliveSame(foreign), "a process of another generation was signalled")
	require.True(t, proctree.AliveSame(helper), "a refused sweep signalled something before refusing")
}

// A process carrying the exact markers and generation, but inside a pane of a
// live tmux server that does not carry them itself — af's own server above a
// pane that inherited the markers through its global environment (#6846), or
// a user's server — is not admitted: left alive, and the relaunch refuses.
func TestRelaunchLeavesAnExactMatchBehindAnotherTmuxServerAlone(t *testing.T) {
	testguard.IsolateTmux(t)
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	name := leftoverSessionName()
	const gen = "gen-behind-server"

	ts, root := spawnMarkedAgent(t, name, home, gen, "exec sleep 300")
	vanishAgent(t, name, root, proctree.Process{})

	sock := testguard.SocketPath(t, "other.sock")
	out, err := exec.Command("tmux", "-S", sock, "new-session", "-d", "-s", "other",
		"-e", tmux.EnvMarkerSession+"="+name,
		"-e", tmux.EnvMarkerHome+"="+home,
		"-e", tmux.EnvMarkerGeneration+"="+gen,
		"sleep", "300").CombinedOutput()
	require.NoError(t, err, "start the other server: %s", out)
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", sock, "kill-server").Run() })
	var panePID int
	require.Eventually(t, func() bool {
		lout, lerr := exec.Command("tmux", "-S", sock, "list-panes", "-t", "other", "-F", "#{pane_pid}").Output()
		if lerr != nil {
			return false
		}
		panePID, lerr = strconv.Atoi(strings.TrimSpace(string(lout)))
		return lerr == nil && panePID > 0
	}, 5*time.Second, 20*time.Millisecond)
	pane, err := proctree.Lookup(panePID)
	require.NoError(t, err)

	respawned := 0
	err = stopThenRespawn("t", ts, false, func() {}, func() error { respawned++; return nil })
	require.Error(t, err)
	require.Zero(t, respawned)
	require.True(t, proctree.AliveSame(pane), "a pane under another live tmux server was signalled")
}

// A process that restarted after the session vanished has no recorded
// generation (#8851 decision 4), so the relaunch keeps the strict refusal and
// signals nothing.
func TestRelaunchWithNoRecordedGenerationStillRefuses(t *testing.T) {
	testguard.IsolateTmux(t)
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	name := leftoverSessionName()
	pidFile := filepath.Join(t.TempDir(), "helper.pid")

	_, root := spawnMarkedAgent(t, name, home, "gen-forgotten", loopingHelper(pidFile)+" exec sleep 300")
	helper := waitForPIDFile(t, pidFile)
	vanishAgent(t, name, root, helper)
	restarted := tmux.NewTmuxSessionFromSanitizedName(name, "sleep 300")
	require.Empty(t, restarted.LaunchGeneration())

	err := stopThenRespawn("t", restarted, false, func() {}, func() error { return nil })
	require.Error(t, err)
	require.True(t, proctree.AliveSame(helper), "with no recorded generation nothing may be signalled")
}

// A tmux server the agent itself started inherits the session's markers, and
// so do its panes: both are this session's leftovers and are stopped (#8851
// decision 3).
func TestRelaunchStopsATmuxServerTheAgentStarted(t *testing.T) {
	testguard.IsolateTmux(t)
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	name := leftoverSessionName()
	sock := testguard.SocketPath(t, "agent.sock")
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", sock, "kill-server").Run() })

	ts, root := spawnMarkedAgent(t, name, home, "gen-own-server",
		"tmux -S '"+sock+"' new-session -d -s mine 'sleep 300'; exec sleep 300")
	var server, pane proctree.Process
	require.Eventually(t, func() bool {
		sout, serr := exec.Command("tmux", "-S", sock, "display-message", "-p", "-t", "mine", "#{pid} #{pane_pid}").Output()
		if serr != nil {
			return false
		}
		fields := strings.Fields(string(sout))
		if len(fields) != 2 {
			return false
		}
		spid, _ := strconv.Atoi(fields[0])
		ppid, _ := strconv.Atoi(fields[1])
		var lerr error
		if server, lerr = proctree.Lookup(spid); lerr != nil {
			return false
		}
		pane, lerr = proctree.Lookup(ppid)
		return lerr == nil
	}, 5*time.Second, 20*time.Millisecond, "the agent's own tmux server never answered")
	vanishAgent(t, name, root, server)

	err := stopThenRespawn("t", ts, false, func() {}, func() error { return nil })
	if darwinRefusesLeftovers() {
		require.ErrorContains(t, err, "sits behind a tmux server", "darwin cannot read launchd's command line, so the server is refused")
		require.True(t, proctree.AliveSame(server), "a refused relaunch must not signal the agent's tmux server")
		require.True(t, proctree.AliveSame(pane), "a refused relaunch must not signal the server's pane")
		return
	}
	require.NoError(t, err)
	require.False(t, proctree.AliveSame(server), "the agent's own tmux server must be stopped")
	require.False(t, proctree.AliveSame(pane), "its pane must be stopped with it")
}

func leftoverSessionName() string {
	return fmt.Sprintf("af_relaunch_leftover_%d", time.Now().UnixNano())
}

// spawnMarkedAgent starts the agent's tmux session with the markers af stamps
// at launch and records its pane the way Start does — which is also where the
// TmuxSession learns its launch generation.
func spawnMarkedAgent(t *testing.T, name, home, generation, script string) (*tmux.TmuxSession, proctree.Process) {
	t.Helper()
	out, err := exec.Command("tmux", "new-session", "-d", "-s", name, "-c", t.TempDir(),
		"-e", tmux.EnvMarkerSession+"="+name,
		"-e", tmux.EnvMarkerHome+"="+home,
		"-e", tmux.EnvMarkerGeneration+"="+generation,
		"sh", "-c", script).CombinedOutput()
	require.NoError(t, err, "start the agent session: %s", out)
	ts := tmux.NewTmuxSessionFromSanitizedName(name, "sleep 300")
	root, err := ts.PaneRootProcess()
	require.NoError(t, err)
	require.Equal(t, generation, ts.LaunchGeneration(), "the pane resolution must record the launch generation")
	return ts, root
}

// vanishAgent ends the agent's pane, waits for its session to vanish, and —
// when survivor is set — for the survivor to outlive it.
func vanishAgent(t *testing.T, name string, root, survivor proctree.Process) {
	t.Helper()
	require.NoError(t, proctree.Signal(root, syscall.SIGKILL), "end the agent's pane")
	require.Eventually(t, func() bool {
		return exec.Command("tmux", "has-session", "-t", tmux.ExactTarget(name)).Run() != nil
	}, 5*time.Second, 20*time.Millisecond, "the agent's tmux session never vanished")
	if survivor.PID == 0 {
		return
	}
	require.Eventually(t, func() bool {
		current, err := proctree.Lookup(survivor.PID)
		return err == nil && current.StartID == survivor.StartID && current.PPID != root.PID
	}, 5*time.Second, 20*time.Millisecond, "the survivor must outlive the pane and be reparented")
}

// spawnDetachedMarked starts a setsid'd marked process that is reparented away
// from this test process, so the sweep cannot place it in its own subtree.
func spawnDetachedMarked(t *testing.T, name, home, generation string) proctree.Process {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "detached.pid")
	c := exec.Command("sh", "-c", loopingHelper(pidFile))
	c.Env = []string{"PATH=" + os.Getenv("PATH"),
		tmux.EnvMarkerSession + "=" + name,
		tmux.EnvMarkerHome + "=" + home,
		tmux.EnvMarkerGeneration + "=" + generation,
	}
	require.NoError(t, c.Run())
	return waitForPIDFile(t, pidFile)
}

// waitForPIDFile reads the pid a fixture process wrote and returns its
// identity, killing it when the test ends.
func waitForPIDFile(t *testing.T, pidFile string) proctree.Process {
	t.Helper()
	var pid int
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil && pid > 1
	}, 5*time.Second, 20*time.Millisecond, "the fixture never wrote its pid")
	p, err := proctree.Lookup(pid)
	require.NoError(t, err)
	t.Cleanup(func() { _ = proctree.Signal(p, syscall.SIGKILL) })
	return p
}
