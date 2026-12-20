package session

// E2E tests that run against a REAL tmux server. They skip cleanly when the
// tmux binary is absent; otherwise they exercise the actual kill-session +
// probe handshake to prove the fix's staging path reaches real tmux, not just
// the mock.

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/internal/sockpath"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// E2E tests that run against a REAL tmux server. They skip cleanly when the
// tmux binary is absent; otherwise they exercise the actual kill-session +
// probe handshake to prove the fix's staging path reaches real tmux, not just
// the mock.

// TestE2E_PendingTabCleanupSweepReapsOrphanOnRealTmux proves the back half of
// the fix against a real tmux server: a staged TabCleanupData handle (as
// closeAbandonedSpawn leaves behind) is visible to RetryPendingTabCleanup, the
// sweep reissues kill-session against the orphan's EXACT name, and retires the
// handle on the confirmed kill. This complements the mock-backed
// TestRetryPendingTabCleanup_ReapsAbandonedSpawnHandle: the mock proves the code
// path; this proves the kill-session + probe actually reaches real tmux.
func TestE2E_PendingTabCleanupSweepReapsOrphanOnRealTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not on PATH; this e2e test requires a real tmux server")
	}
	log.Initialize(false)
	defer log.Close()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())

	// Use a dedicated tmux socket (via TMUX_TMPDIR) so nothing leaks onto the
	// developer's real server and nothing on that server interferes. $TMUX wins
	// over TMUX_TMPDIR in tmux's socket resolution, so clear it too (empty
	// counts as unset): run from inside a tmux pane, this test would otherwise
	// address — and kill sessions on — the surrounding server.
	t.Setenv("TMUX", "")

	// The dir comes from testguard.SocketTempDir, not t.TempDir() (#8497). tmux
	// binds $TMUX_TMPDIR/tmux-<uid>/default, and on darwin t.TempDir() is
	// /var/folders/<2>/<28>/T/ (49 bytes) plus this test's 51-byte name plus a
	// random suffix (up to 10 digits) and "/001" — ~114 bytes before tmux
	// appends its own 17 ("/tmux-501/default"), far past the 103 usable bytes of darwin's 104-byte
	// sun_path, so the server never binds. SocketTempDir roots at /tmp
	// (/private/tmp on darwin: 12 bytes) + "/af-<10 digits>" (14) = 26, and the
	// tmux suffix brings it to ~43, leaving 60 bytes of headroom. The assertion
	// below holds that arithmetic to the portable ceiling on every runner, so a
	// regression fails here with a readable message on Linux too, rather than as
	// a bare tmux bind error on the first Mac.
	socketDir := testguard.SocketTempDir(t)
	tmuxSocket := filepath.Join(socketDir, fmt.Sprintf("tmux-%d", os.Getuid()), "default")
	require.LessOrEqualf(t, len(tmuxSocket), sockpath.Portable,
		"tmux socket path %q is %d bytes, over the %d-byte portable sun_path ceiling",
		tmuxSocket, len(tmuxSocket), sockpath.Portable)
	t.Setenv("TMUX_TMPDIR", socketDir)

	const agentName = "af_e2e_orphan"
	const orphanName = "af_e2e_orphan__shell"

	// Create the agent + orphan sessions on the real tmux server.
	require.NoError(t, exec.Command("tmux", "new-session", "-d", "-s", agentName).Run(),
		"create agent session")
	require.NoError(t, exec.Command("tmux", "new-session", "-d", "-s", orphanName).Run(),
		"create orphan session")

	liveOrphan := func() bool {
		out, err := exec.Command("tmux", "ls").CombinedOutput()
		if err != nil {
			return false
		}
		return strings.Contains(string(out), orphanName)
	}
	require.True(t, liveOrphan(), "fixture: the orphan session must be live before the sweep")

	// Patch restoreTmuxSession to build REAL tmux sessions against the same
	// socket — the sweep rebuilds a TmuxSession from the handle's name through
	// this seam. The default restoreTmuxSession uses the real binary already;
	// the TMUX_TMPDIR env var routes its commands to our dedicated socket.
	pty := persistPtyFactory{t: t, cmdExec: cmd_test.MockCmdExec{
		RunFunc:    func(cmd *exec.Cmd) error { return cmd.Run() },
		OutputFunc: func(cmd *exec.Cmd) ([]byte, error) { return cmd.Output() },
	}}
	prev := restoreTmuxSession
	restoreTmuxSession = func(name, program string) *tmux.TmuxSession {
		exec := cmd_test.MockCmdExec{
			RunFunc:    func(c *exec.Cmd) error { return c.Run() },
			OutputFunc: func(c *exec.Cmd) ([]byte, error) { return c.Output() },
		}
		return tmux.NewTmuxSessionFromSanitizedNameWithDeps(name, program, pty, exec)
	}
	defer func() { restoreTmuxSession = prev }()

	// Build an instance exactly as the daemon would restore one whose abandoned
	// spawn staged a handle (closeAbandonedSpawn): one live agent tab plus a
	// pending-cleanup handle naming the orphan's tmux session.
	inst := &Instance{
		Title:   "e2e-orphan",
		Path:    "/tmp/e2e-orphan-repo",
		Program: "claude",
		Tabs:    []*Tab{newAgentTab(restoreTmuxSession(agentName, ""))},
	}
	inst.SetStartedForTest(true)
	inst.SetPendingTabCleanupForTest([]TabCleanupData{{TmuxName: orphanName}})

	// The sweep must reissue kill-session under the orphan's exact name and
	// retire the handle on the confirmed kill.
	retired, remaining := inst.RetryPendingTabCleanup()
	assert.Equal(t, 1, retired, "the sweep must reap the orphan on a confirmed kill")
	assert.Equal(t, 0, remaining, "no handle should remain after a confirmed reap")
	assert.Empty(t, inst.PendingTabCleanup(), "the handle must be retired after the sweep")

	// The orphan session is now actually gone from the real tmux server.
	time.Sleep(200 * time.Millisecond)
	assert.False(t, liveOrphan(), "the orphan tmux session must be dead after the sweep reaped it")

	// The agent session is untouched — the sweep only targeted the handle's name.
	out, err := exec.Command("tmux", "ls").CombinedOutput()
	require.NoError(t, err)
	assert.Contains(t, string(out), agentName, "the agent session must survive the sweep")

	// Cleanup.
	_ = exec.Command("tmux", "kill-session", "-t", agentName).Run()
}

// TestE2E_NameReservationBlocksReDerivation proves the name-reservation half
// (G3) with pure logic: a staged pendingTabCleanup handle keeps the orphan's
// tmux name reserved, so uniqueTabTmuxNameReserving walks the next spawn to
// "-2" instead of re-deriving the live orphan's exact name (which tmux.Start
// would reject as already existing — the wedge). This mirrors
// TestUniqueTabTmuxNameReserving_ReservesPendingCleanupTokens but is phrased in terms of
// the abandoned-spawn scenario this fix addresses.
func TestE2E_NameReservationBlocksReDerivation(t *testing.T) {
	const agentName = "af_e2e_reserve"
	tabs := []*Tab{{Name: agentTabName, Kind: TabKindAgent}}
	orphan := agentName + tmuxTabSeparator + shellTabName

	// Without the handle (the pre-fix state), the spawn re-derives the orphan's
	// exact name — the wedge.
	assert.Equal(t, orphan, uniqueTabTmuxNameReserving(tabs, nil, nil, agentName, shellTabName),
		"with nothing pending the spawn re-derives the freed token")

	// With a staged handle (as closeAbandonedSpawn leaves behind), the token is
	// reserved and the spawn walks to "shell-2" — exactly as it does around a
	// renamed sibling or a close-path handle.
	pending := []TabCleanupData{{TmuxName: orphan}}
	assert.Equal(t, agentName+tmuxTabSeparator+"shell-2",
		uniqueTabTmuxNameReserving(tabs, pending, nil, agentName, shellTabName),
		"a spawn re-derived the tmux name of a session whose teardown was never confirmed; Start would reject it as already existing")
}

// TestE2E_StagedHandleRoundTripsThroughInstanceData proves the handle is
// durable (G5): it survives an InstanceData JSON marshal/unmarshal round-trip
// (the on-disk format) and the restoredTabCleanup loader, so a daemon restart
// can read and sweep it.
func TestE2E_StagedHandleRoundTripsThroughInstanceData(t *testing.T) {
	log.Initialize(false)
	defer log.Close()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())

	inst, err := NewInstance(InstanceOptions{Title: "rt", Path: t.TempDir(), Program: "claude"})
	require.NoError(t, err)
	inst.SetStartedForTest(true)
	inst.SetPendingTabCleanupForTest([]TabCleanupData{{TmuxName: "af_rt__shell"}})

	data := inst.ToInstanceData()
	require.Len(t, data.PendingTabCleanup, 1)
	assert.Equal(t, "af_rt__shell", data.PendingTabCleanup[0].TmuxName)

	// Round-trip through JSON (the on-disk format).
	raw, err := json.Marshal(data)
	require.NoError(t, err)
	var back InstanceData
	require.NoError(t, json.Unmarshal(raw, &back))
	require.Len(t, back.PendingTabCleanup, 1)
	assert.Equal(t, "af_rt__shell", back.PendingTabCleanup[0].TmuxName,
		"the staged handle must survive a JSON round-trip (the on-disk format)")

	// The zero-TabID form (as closeAbandonedSpawn stages) is tolerated by
	// restoredTabCleanup, which drops only entries with no tmux name.
	restored := restoredTabCleanup(back.PendingTabCleanup)
	require.Len(t, restored, 1)
	assert.Equal(t, "af_rt__shell", restored[0].TmuxName)
}
