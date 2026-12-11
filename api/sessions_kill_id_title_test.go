package api

import (
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// `af sessions kill` accepts a positional <title> and a `--id` flag. The two
// are documented as alternatives ("--id targets a session by its stable id
// instead of <title>"), and the daemon's resolver treats a non-empty id as
// authoritative — it never consults the title. Forwarding both would silently
// destroy the id-named session while the user named a different <title>. These
// tests pin the CLI-level mutual-exclusion guard that mirrors the archive
// command's --self/<title> guard.

// setKillIDFlagForTest sets the --id flag (and resets repoFlag to avoid
// ambient --repo scoping) for the duration of the test, restoring on cleanup.
func setKillIDFlagForTest(t *testing.T, id string) {
	t.Helper()
	prevRepo := repoFlag
	repoFlag = ""
	if id != "" {
		require.NoError(t, sessionsKillCmd.Flags().Set("id", id))
	}
	t.Cleanup(func() {
		repoFlag = prevRepo
		_ = sessionsKillCmd.Flags().Set("id", "")
	})
}

// killNotCalled returns a seam stub that fails the test if the daemon is
// contacted, proving a guard fired before any destructive RPC was issued.
func killNotCalled(t *testing.T) func(daemon.KillSessionRequest) (session.KeptBranch, error) {
	t.Helper()
	return func(req daemon.KillSessionRequest) (session.KeptBranch, error) {
		t.Fatalf("destructive kill seam must not be called when --id and <title> are both provided; got %+v", req)
		return session.KeptBranch{}, nil
	}
}

func forgetNotCalled(t *testing.T) func(daemon.ForgetSessionRecordRequest) (*daemon.ForgetRecordInfo, error) {
	t.Helper()
	return func(req daemon.ForgetSessionRecordRequest) (*daemon.ForgetRecordInfo, error) {
		t.Fatalf("forget-record seam must not be called when --id and <title> are both provided; got %+v", req)
		return nil, nil
	}
}

// Providing both a positional <title> and --id on the destructive kill path
// must be refused before the daemon is contacted: the daemon's resolver treats
// id as authoritative and would silently destroy the id-named session.
func TestSessionsKill_CombiningIDAndTitleRefused(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	setKillIDFlagForTest(t, "stable-42")

	prevKill := killSessionViaDaemon
	killSessionViaDaemon = killNotCalled(t)
	t.Cleanup(func() { killSessionViaDaemon = prevKill })

	_, err := runCmdCaptureStdout(t, sessionsKillCmd, []string{"foo"})
	require.Error(t, err, "combining --id with <title> must error")
	assert.True(t, strings.Contains(err.Error(), "cannot combine --id"),
		"error should explain the mutual-exclusion rule, got: %v", err)
	assert.True(t, strings.Contains(err.Error(), "stable id"),
		"error should mention --id's role, got: %v", err)
}

// The --forget-record path must refuse the same combination: it forwards both
// identifiers to the same id-authoritative resolver and would forget the
// wrong session's record when the id-resolved row is lost/dead/unproven.
func TestSessionsKill_ForgetRecordCombiningIDAndTitleRefused(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	setKillIDFlagForTest(t, "stable-42")
	require.NoError(t, sessionsKillCmd.Flags().Set("forget-record", "true"))
	t.Cleanup(func() { _ = sessionsKillCmd.Flags().Set("forget-record", "false") })

	prevKill := killSessionViaDaemon
	killSessionViaDaemon = killNotCalled(t)
	t.Cleanup(func() { killSessionViaDaemon = prevKill })

	prevForget := killSessionForgetViaDaemon
	killSessionForgetViaDaemon = forgetNotCalled(t)
	t.Cleanup(func() { killSessionForgetViaDaemon = prevForget })

	_, err := runCmdCaptureStdout(t, sessionsKillCmd, []string{"foo"})
	require.Error(t, err, "combining --id with <title> on --forget-record must error")
	assert.Contains(t, err.Error(), "cannot combine --id")
}

// Neither selector alone should be refused by the new guard — --id only (no
// positional) must still reach the daemon. Pinning the ID-only path proves the
// guard does not over-reject the documented alternative.
func TestSessionsKill_IDOnlyNotRefused(t *testing.T) {
	setupRepoForCmd(t)
	setKillIDFlagForTest(t, "stable-42")

	var gotReq daemon.KillSessionRequest
	prevKill := killSessionViaDaemon
	killSessionViaDaemon = func(req daemon.KillSessionRequest) (session.KeptBranch, error) {
		gotReq = req
		return session.KeptBranch{}, nil
	}
	t.Cleanup(func() { killSessionViaDaemon = prevKill })

	_, err := runCmdCaptureStdout(t, sessionsKillCmd, nil)
	require.NoError(t, err)
	assert.Equal(t, "stable-42", gotReq.ID)
	assert.Empty(t, gotReq.Title, "no positional <title> means the request Title should be empty")
}

// <title> only (no --id) must still reach the daemon. Pinning the title-only
// path proves the guard does not over-reject the legacy selector.
func TestSessionsKill_TitleOnlyNotRefused(t *testing.T) {
	setupRepoForCmd(t)

	var gotReq daemon.KillSessionRequest
	prevKill := killSessionViaDaemon
	killSessionViaDaemon = func(req daemon.KillSessionRequest) (session.KeptBranch, error) {
		gotReq = req
		return session.KeptBranch{}, nil
	}
	t.Cleanup(func() { killSessionViaDaemon = prevKill })

	_, err := runCmdCaptureStdout(t, sessionsKillCmd, []string{"worker"})
	require.NoError(t, err)
	assert.Equal(t, "worker", gotReq.Title)
	assert.Empty(t, gotReq.ID, "no --id means the request ID should be empty")
}
