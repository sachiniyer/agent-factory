package api

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// `af sessions kill --forget-record` (#8265): the CLI half. The flag must
// route to the forget seam (never the destructive kill seam), forward title /
// --id / --repo scope, and print the left-in-place report — workspace path,
// occupant and note — in both output modes.

func setKillForgetFlagForTest(t *testing.T, id string) {
	t.Helper()
	prevRepo := repoFlag
	repoFlag = ""
	require.NoError(t, sessionsKillCmd.Flags().Set("forget-record", "true"))
	if id != "" {
		require.NoError(t, sessionsKillCmd.Flags().Set("id", id))
	}
	t.Cleanup(func() {
		repoFlag = prevRepo
		_ = sessionsKillCmd.Flags().Set("forget-record", "false")
		_ = sessionsKillCmd.Flags().Set("id", "")
	})
}

func TestSessionsKill_ForgetRecordRoutesToForgetSeam(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	setKillForgetFlagForTest(t, "")

	killCalled := false
	prevKill := killSessionViaDaemon
	killSessionViaDaemon = func(daemon.KillSessionRequest) (session.KeptBranch, error) {
		killCalled = true
		return session.KeptBranch{}, nil
	}
	t.Cleanup(func() { killSessionViaDaemon = prevKill })

	var gotReq daemon.ForgetSessionRecordRequest
	prev := killSessionForgetViaDaemon
	killSessionForgetViaDaemon = func(req daemon.ForgetSessionRecordRequest) (*daemon.ForgetRecordInfo, error) {
		gotReq = req
		return &daemon.ForgetRecordInfo{
			WorkspacePath: "/home/u/repo-wt",
			Occupant:      "unregistered",
			Note:          "left in place — inspect and remove by hand",
			Detail:        "git does not register it as a worktree",
		}, nil
	}
	t.Cleanup(func() { killSessionForgetViaDaemon = prev })

	out, err := runCmdCaptureStdout(t, sessionsKillCmd, []string{"unprovable"})
	require.NoError(t, err)
	assert.False(t, killCalled, "--forget-record must never reach the destructive kill seam")
	assert.Equal(t, "unprovable", gotReq.Title)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	assert.Equal(t, true, parsed["ok"])
	assert.Equal(t, "/home/u/repo-wt", parsed["workspace_path"])
	assert.Equal(t, "unregistered", parsed["occupant"])
	assert.Equal(t, "left in place — inspect and remove by hand", parsed["note"])
	assert.Equal(t, "git does not register it as a worktree", parsed["detail"])
}

// --id targets the forget by stable id: the request carries the id and no
// title, so the daemon resolves the ghost row af cannot materialize.
func TestSessionsKill_ForgetRecordByID(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	setKillForgetFlagForTest(t, "stable-123")

	var gotReq daemon.ForgetSessionRecordRequest
	prev := killSessionForgetViaDaemon
	killSessionForgetViaDaemon = func(req daemon.ForgetSessionRecordRequest) (*daemon.ForgetRecordInfo, error) {
		gotReq = req
		return &daemon.ForgetRecordInfo{WorkspacePath: "/wt", Occupant: "unregistered", Note: "left in place — inspect and remove by hand"}, nil
	}
	t.Cleanup(func() { killSessionForgetViaDaemon = prev })

	_, err := runCmdCaptureStdout(t, sessionsKillCmd, nil)
	require.NoError(t, err)
	assert.Equal(t, "stable-123", gotReq.ID)
	assert.Empty(t, gotReq.Title)
}

// A daemon refusal (live or killable row, unproven verdict) passes through as
// the command's error — the row keeps its record and the exit is non-zero.
func TestSessionsKill_ForgetRecordRefusalPassesThrough(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	setKillForgetFlagForTest(t, "")

	prev := killSessionForgetViaDaemon
	killSessionForgetViaDaemon = func(daemon.ForgetSessionRecordRequest) (*daemon.ForgetRecordInfo, error) {
		return nil, errors.New(`kill --forget-record of session "live" refused: the session is live — use ` + "`af sessions kill`")
	}
	t.Cleanup(func() { killSessionForgetViaDaemon = prev })

	_, err := runCmdCaptureStdout(t, sessionsKillCmd, []string{"live"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refused")
}

// prune's --forget-record flag reaches the daemon request on the dry run and
// is carried into the apply the plan confirmation re-sends.
func TestSessionsPrune_ForgetRecordFlagReachesDaemon(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	prevAll, prevOlder, prevForget := sessionsPruneAllFlag, sessionsPruneOlderThanStr, sessionsPruneForgetRecordFlag
	sessionsPruneAllFlag, sessionsPruneOlderThanStr, sessionsPruneForgetRecordFlag = true, "720h", true
	t.Cleanup(func() {
		sessionsPruneAllFlag, sessionsPruneOlderThanStr, sessionsPruneForgetRecordFlag = prevAll, prevOlder, prevForget
	})

	var gotReq daemon.PruneSessionsRequest
	prev := pruneSessionsViaDaemon
	pruneSessionsViaDaemon = func(req daemon.PruneSessionsRequest) (daemon.PruneSessionsResponse, error) {
		gotReq = req
		return daemon.PruneSessionsResponse{OK: true, Candidates: []daemon.PruneCandidate{}}, nil
	}
	t.Cleanup(func() { pruneSessionsViaDaemon = prev })

	_, err := runCmdCaptureStdout(t, sessionsPruneCmd, nil)
	require.NoError(t, err)
	assert.True(t, gotReq.All)
}

// The apply request keeps forget-record AND binds the confirmed plan through
// the two operation-scoped sets: candidates bind into Only (deletion) while
// forgettable skips bind into ForgetOnly (record removal) — NEVER merged, so
// a forget-confirmed row cannot become a worktree deletion (#8286 Codex).
func TestApplyPrunePlan_ForgetRecordCarriedWithBoundPlan(t *testing.T) {
	prevYes := sessionsPruneYesFlag
	sessionsPruneYesFlag = true
	t.Cleanup(func() { sessionsPruneYesFlag = prevYes })

	var gotReq daemon.PruneSessionsRequest
	prev := pruneSessionsViaDaemon
	pruneSessionsViaDaemon = func(req daemon.PruneSessionsRequest) (daemon.PruneSessionsResponse, error) {
		gotReq = req
		return daemon.PruneSessionsResponse{OK: true, Candidates: []daemon.PruneCandidate{}}, nil
	}
	t.Cleanup(func() { pruneSessionsViaDaemon = prev })

	plan := daemon.PruneSessionsResponse{
		Candidates: []daemon.PruneCandidate{{ID: "cand-1", Title: "old"}},
		Skipped: []daemon.PruneSkippedEntry{
			{ID: "skip-1", Title: "unverifiable", Forgettable: true},
		},
	}
	_, err := applyPrunePlan(sessionsPruneCmd,
		daemon.PruneSessionsRequest{RepoID: "r1", OlderThan: "720h", ForgetRecord: true}, plan)
	require.NoError(t, err)
	assert.True(t, gotReq.Apply)
	assert.True(t, gotReq.ForgetRecord, "the apply must carry forget_record so the daemon drops the marked records")
	assert.Equal(t, []string{"cand-1"}, gotReq.Only,
		"deletion-confirmed ids bind into Only")
	assert.Equal(t, []string{"skip-1"}, gotReq.ForgetOnly,
		"forget-confirmed ids bind into ForgetOnly — merged into Only they would authorize worktree deletion")
}

// A plan holding ONLY forgettable skips still binds a non-empty ForgetOnly
// (#8286 Codex): an apply carrying neither set is an unrestricted
// plan-and-apply on the daemon, which could delete archives that became
// prunable after the confirmation the operator never gave.
func TestApplyPrunePlan_OnlyForgettableSkipsBindOnly(t *testing.T) {
	prevYes := sessionsPruneYesFlag
	sessionsPruneYesFlag = true
	t.Cleanup(func() { sessionsPruneYesFlag = prevYes })

	var gotReq daemon.PruneSessionsRequest
	prev := pruneSessionsViaDaemon
	pruneSessionsViaDaemon = func(req daemon.PruneSessionsRequest) (daemon.PruneSessionsResponse, error) {
		gotReq = req
		return daemon.PruneSessionsResponse{OK: true}, nil
	}
	t.Cleanup(func() { pruneSessionsViaDaemon = prev })

	plan := daemon.PruneSessionsResponse{
		Skipped: []daemon.PruneSkippedEntry{
			{ID: "forget-1", Title: "identity-refused", Forgettable: true},
			{ID: "keep-1", Title: "dirty-worktree"},
		},
	}
	_, err := applyPrunePlan(sessionsPruneCmd,
		daemon.PruneSessionsRequest{RepoID: "r1", OlderThan: "720h", ForgetRecord: true}, plan)
	require.NoError(t, err)
	assert.True(t, gotReq.Apply)
	assert.Empty(t, gotReq.Only, "no deletions were confirmed")
	assert.Equal(t, []string{"forget-1"}, gotReq.ForgetOnly,
		"a forget-only plan must still bind ForgetOnly — both sets empty means unrestricted to the daemon")
}
