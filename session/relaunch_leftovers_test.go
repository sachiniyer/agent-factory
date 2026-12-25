package session

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// #8851, in the shape Claude leaves behind: the agent starts a background shell
// command detached (its own session, setsid), that shell loops on sleep, and the
// agent's pane exits. The helper is reparented away from the pane and carries
// the session's markers, but not the pane root's SID. A relaunch must clear it
// and start the replacement, rather than refuse on every attempt.
func TestRelaunchClearsADetachedHelperLeftByAVanishedAgent(t *testing.T) {
	testguard.IsolateTmux(t)
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	name := fmt.Sprintf("af_relaunch_leftover_%d", time.Now().UnixNano())
	const generation = "gen-8851"

	ts, helper := spawnVanishedAgentWithDetachedHelper(t, name, home, generation)

	respawned := 0
	err := stopThenRespawn("t", ts, false, func() {}, func() error { respawned++; return nil })
	require.NoError(t, err, "the vanished agent's own leftover must be cleared, not refused")
	require.Equal(t, 1, respawned)
	require.False(t, proctree.AliveSame(helper), "the detached helper must be gone after the relaunch")
}

// spawnVanishedAgentWithDetachedHelper starts a marked tmux session whose pane
// launches a setsid'd shell looping on sleep, records the pane root the way
// Start does, then ends the pane so the session vanishes with the helper still
// running. It returns the session handle and the helper's identity.
func spawnVanishedAgentWithDetachedHelper(t *testing.T, name, home, generation string) (*tmux.TmuxSession, proctree.Process) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "helper.pid")
	script := "setsid sh -c 'trap \"\" HUP; echo $$ >\"" + pidFile + "\"; while :; do sleep 0.2; done' </dev/null >/dev/null 2>&1 & exec sleep 300"
	out, err := exec.Command("tmux", "new-session", "-d", "-s", name, "-c", t.TempDir(),
		"-e", tmux.EnvMarkerSession+"="+name,
		"-e", tmux.EnvMarkerHome+"="+home,
		"-e", tmux.EnvMarkerGeneration+"="+generation,
		"sh", "-c", script).CombinedOutput()
	require.NoError(t, err, "start the agent session: %s", out)

	var helperPID int
	require.Eventually(t, func() bool {
		data, readErr := os.ReadFile(pidFile)
		if readErr != nil {
			return false
		}
		helperPID, readErr = strconv.Atoi(strings.TrimSpace(string(data)))
		return readErr == nil && helperPID > 1
	}, 5*time.Second, 20*time.Millisecond, "the helper never wrote its pid")
	helper, err := proctree.Lookup(helperPID)
	require.NoError(t, err)
	t.Cleanup(func() { _ = proctree.Signal(helper, syscall.SIGKILL) })

	ts := tmux.NewTmuxSessionFromSanitizedName(name, "sleep 300")
	root, err := ts.PaneRootProcess()
	require.NoError(t, err)
	require.NotEqual(t, root.PID, helper.SID, "the helper must have left the pane's kernel session, as setsid does")

	require.NoError(t, proctree.Signal(root, syscall.SIGKILL), "end the agent's pane")
	require.Eventually(t, func() bool {
		return exec.Command("tmux", "has-session", "-t", tmux.ExactTarget(name)).Run() != nil
	}, 5*time.Second, 20*time.Millisecond, "the agent's tmux session never vanished")
	require.Eventually(t, func() bool {
		current, lookupErr := proctree.Lookup(helper.PID)
		return lookupErr == nil && current.StartID == helper.StartID && current.PPID != root.PID
	}, 5*time.Second, 20*time.Millisecond, "the helper must outlive the pane and be reparented")
	require.True(t, proctree.AliveSame(helper))
	return ts, helper
}
