package api

import (
	"encoding/json"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The shield must hold SIGHUP non-terminating for exactly the wrapped call and
// restore the caller's own disposition afterward — an inherited SIG_IGN
// (nohup) is handed back, not flattened to SIG_DFL.
func TestIgnoreTeardownHangup(t *testing.T) {
	signal.Reset(syscall.SIGHUP)
	undo := ignoreTeardownHangup()
	// A SIGHUP delivered mid-call must not terminate the process — a
	// regression that loses the shield kills this test binary outright, which
	// is the fail-first signal this test exists to provide.
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("self-SIGHUP: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	undo()
	if signal.Ignored(syscall.SIGHUP) {
		t.Fatal("SIGHUP was left ignored after the call; the default disposition must be restored")
	}
}

func TestIgnoreTeardownHangupPreservesInheritedIgnore(t *testing.T) {
	signal.Ignore(syscall.SIGHUP)
	defer signal.Reset(syscall.SIGHUP)
	undo := ignoreTeardownHangup()
	undo()
	if !signal.Ignored(syscall.SIGHUP) {
		t.Fatal("an inherited SIG_IGN must be handed back, not reset to SIG_DFL")
	}
}

// resetSighupForShieldTest restores SIGHUP to the default disposition before a
// command-level shield test. signal.Reset clears any prior Notify/Ignore state
// so the command's shield runs against a clean default (terminating) SIGHUP;
// without the shield the signal the stub sends during the daemon call kills the
// test binary outright — the fail-first signal that proves the shield is active.
func resetSighupForShieldTest(t *testing.T) {
	t.Helper()
	signal.Reset(syscall.SIGHUP)
	t.Cleanup(func() { signal.Reset(syscall.SIGHUP) })
}

// TestSessionsRestoreShieldedFromTeardownHangup verifies that
// sessionsRestoreCmd wraps its daemon RPC in the SIGHUP shield, mirroring the
// kill/archive fix from #5182: a restore run from inside a pane of the session
// being restored has that pane's pty closed under the caller by the rebuild
// teardown (teardownStalePanesForRebuild → CloseAndWaitForPaneExitReportingBlindness),
// and the kernel hangup must not kill the CLI before the reply arrives.
//
// The stub sends a real SIGHUP to the test process during the daemon call.
// Without the shield the process dies and the test fails by not returning —
// the same fail-first signal TestIgnoreTeardownHangup provides at the function
// level, applied here at the command level.
func TestSessionsRestoreShieldedFromTeardownHangup(t *testing.T) {
	setupRepoForCmd(t)
	resetSighupForShieldTest(t)

	prev := restoreSessionViaDaemon
	restoreSessionViaDaemon = func(daemon.RestoreSessionRequest) (string, error) {
		if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
			return "", err
		}
		time.Sleep(200 * time.Millisecond) // let the signal arrive
		return "/worktrees/worker", nil
	}
	t.Cleanup(func() { restoreSessionViaDaemon = prev })

	out, err := runCmdCaptureStdout(t, sessionsRestoreCmd, []string{"worker"})
	require.NoError(t, err, "the SIGHUP shield must let restore survive to read the reply")

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	assert.Equal(t, true, parsed["ok"])
	assert.Equal(t, "/worktrees/worker", parsed["worktree_path"])
}

// TestSessionsKillShieldedFromTeardownHangup is the regression guard for the
// kill verb: the same SIGHUP that the teardown sends to the caller's tty
// session must not kill the CLI.
func TestSessionsKillShieldedFromTeardownHangup(t *testing.T) {
	setupRepoForCmd(t)
	resetSighupForShieldTest(t)

	prev := killSessionViaDaemon
	killSessionViaDaemon = func(daemon.KillSessionRequest) (session.KeptBranch, error) {
		if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
			return session.KeptBranch{}, err
		}
		time.Sleep(200 * time.Millisecond)
		return session.KeptBranch{}, nil
	}
	t.Cleanup(func() { killSessionViaDaemon = prev })

	out, err := runCmdCaptureStdout(t, sessionsKillCmd, []string{"worker"})
	require.NoError(t, err, "the SIGHUP shield must let kill survive to read the reply")

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	assert.Equal(t, true, parsed["ok"])
}

// TestSessionsArchiveShieldedFromTeardownHangup is the regression guard for the
// archive verb: the --self path explicitly exists so archive can be run from
// inside the session, so the shield must be active.
func TestSessionsArchiveShieldedFromTeardownHangup(t *testing.T) {
	setupRepoForCmd(t)
	resetSighupForShieldTest(t)

	prev := archiveSessionViaDaemon
	archiveSessionViaDaemon = func(daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, session.InstanceData, error) {
		if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
			return "", nil, session.InstanceData{}, err
		}
		time.Sleep(200 * time.Millisecond)
		return "/archived/worker", nil,
			session.InstanceData{Title: "worker", Status: session.Archived, Liveness: session.LiveArchived}, nil
	}
	t.Cleanup(func() { archiveSessionViaDaemon = prev })

	out, err := runCmdCaptureStdout(t, sessionsArchiveCmd, []string{"worker"})
	require.NoError(t, err, "the SIGHUP shield must let archive survive to read the reply")

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	assert.Equal(t, "worker", parsed["title"])
	assert.Equal(t, "/archived/worker", parsed["archived_path"])
}
