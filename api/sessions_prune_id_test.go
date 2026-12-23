package api

import (
	"testing"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSessionsPrune_IDScopesToOneSession: --id reaches the daemon as the only
// scope — no repo resolved, no --all — and an apply binds to that session.
func TestSessionsPrune_IDScopesToOneSession(t *testing.T) {
	setupRepoForCmd(t)
	resetPruneFlags(t)
	repoFlag = ""
	sessionsPruneOlderThanStr = "30d"
	sessionsPruneIDFlag = "id-old"
	sessionsPruneApplyFlag = true
	sessionsPruneYesFlag = true

	var reqs []daemon.PruneSessionsRequest
	stubPruneDaemon(t, func(req daemon.PruneSessionsRequest) (daemon.PruneSessionsResponse, error) {
		reqs = append(reqs, req)
		resp := dryPlan()
		resp.Candidates[0].ID = "id-old"
		if req.Apply {
			resp.Applied = true
			resp.Pruned = []daemon.PrunedEntry{{ID: "id-old", Title: "old"}}
		}
		return resp, nil
	})

	_, err := runCmdCaptureStdout(t, sessionsPruneCmd, nil)
	require.NoError(t, err)
	require.Len(t, reqs, 2)
	for _, req := range reqs {
		assert.Equal(t, "id-old", req.ID)
		assert.Empty(t, req.RepoID)
		assert.False(t, req.All)
	}
	assert.Equal(t, []string{"id-old"}, reqs[1].Only)
}

// TestSessionsPrune_IDSkippedExitsNonZero is the #6316 requirement: a refused
// prune of the named session must not read as success to the cleanup hook. The
// error names the session and the reason; prune without --id keeps exit 0 for
// the same skip (TestSessionsPrune_DryRunListsCandidatesAndSkips).
func TestSessionsPrune_IDSkippedExitsNonZero(t *testing.T) {
	for _, apply := range []bool{false, true} {
		setupRepoForCmd(t)
		resetPruneFlags(t)
		repoFlag = ""
		sessionsPruneOlderThanStr = "30d"
		sessionsPruneIDFlag = "id-dirty"
		sessionsPruneApplyFlag = apply
		sessionsPruneYesFlag = true

		stubPruneDaemon(t, func(req daemon.PruneSessionsRequest) (daemon.PruneSessionsResponse, error) {
			return daemon.PruneSessionsResponse{OK: true, Candidates: []daemon.PruneCandidate{},
				Skipped: []daemon.PruneSkippedEntry{{ID: "id-dirty", Title: "dirty",
					Reason: "archived worktree has uncommitted files: a.txt"}}}, nil
		})

		out, err := runCmdCaptureStdout(t, sessionsPruneCmd, nil)
		require.Error(t, err, "apply=%v", apply)
		assert.Contains(t, err.Error(), "id-dirty")
		assert.Contains(t, err.Error(), "uncommitted files")
		assert.Contains(t, string(out), `"skipped"`, "the JSON result is still printed")
	}
}

// TestSessionsPrune_IDExcludesOtherScopes: --id names a session in any project,
// so pairing it with --all or --repo is refused before any daemon call.
func TestSessionsPrune_IDExcludesOtherScopes(t *testing.T) {
	setupRepoForCmd(t)
	resetPruneFlags(t)
	sessionsPruneOlderThanStr = "30d"
	sessionsPruneIDFlag = "id-old"
	sessionsPruneAllFlag = true
	repoFlag = ""
	stubPruneDaemon(t, func(daemon.PruneSessionsRequest) (daemon.PruneSessionsResponse, error) {
		t.Fatal("the daemon must not be called")
		return daemon.PruneSessionsResponse{}, nil
	})
	_, err := runCmdCaptureStdout(t, sessionsPruneCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--id")
}

// TestSessionsPrune_IDResumedPruneIsNotARefusal: an apply that finishes an
// interrupted prune lists the row as pruned and then, re-judging the tombstone,
// as skipped "already pruned". The run did what was asked, so it exits 0.
func TestSessionsPrune_IDResumedPruneIsNotARefusal(t *testing.T) {
	setupRepoForCmd(t)
	resetPruneFlags(t)
	repoFlag = ""
	sessionsPruneOlderThanStr = "30d"
	sessionsPruneIDFlag = "id-resumed"
	sessionsPruneApplyFlag = true
	sessionsPruneYesFlag = true

	stubPruneDaemon(t, func(req daemon.PruneSessionsRequest) (daemon.PruneSessionsResponse, error) {
		resp := daemon.PruneSessionsResponse{OK: true, Candidates: []daemon.PruneCandidate{},
			Skipped: []daemon.PruneSkippedEntry{{ID: "id-resumed", Title: "resumed",
				Interrupted: !req.Apply, Reason: "a prune of this archive was interrupted"}}}
		if req.Apply {
			resp.Applied = true
			resp.Pruned = []daemon.PrunedEntry{{ID: "id-resumed", Title: "resumed"}}
			resp.Skipped[0].Reason = "already pruned"
		}
		return resp, nil
	})
	_, err := runCmdCaptureStdout(t, sessionsPruneCmd, nil)
	require.NoError(t, err)
}
