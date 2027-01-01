package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
)

// workerRow builds a row whose record names wtPath, without touching git.
func workerRow(t *testing.T, repoPath, title, wtPath string) pruneRow {
	t.Helper()
	gw, err := sessiongit.NewGitWorktreeFromStorage(repoPath, wtPath, title, "af/"+title, "", false, true)
	require.NoError(t, err)
	inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: repoPath, Program: "claude"})
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)
	return pruneRow{repoID: "repo", instance: inst}
}

// TestRunPruneVerdicts_BoundsWorkersAndSerializesSharedPaths (#8988): the dry
// run judges at most pruneDryRunWorkers rows at once, judges every row exactly
// once, and judges rows whose records name the same worktree path alone —
// the disk walk's single-flight would refuse the second of two concurrent
// walks of one root.
func TestRunPruneVerdicts_BoundsWorkersAndSerializesSharedPaths(t *testing.T) {
	repo := t.TempDir()
	var rows []pruneRow
	for i := 0; i < 12; i++ {
		rows = append(rows, workerRow(t, repo, fmt.Sprintf("row-%d", i), filepath.Join(repo, fmt.Sprintf("wt-%d", i))))
	}
	shared := filepath.Join(repo, "wt-shared")
	rows = append(rows, workerRow(t, repo, "dup-a", shared), workerRow(t, repo, "dup-b", shared))

	var mu sync.Mutex
	inFlight, peak := 0, 0
	counts := make([]int, len(rows))
	var sharedOverlap atomic.Bool
	judge := func(i int) {
		mu.Lock()
		inFlight++
		peak = max(peak, inFlight)
		counts[i]++
		if i >= 12 && inFlight > 1 {
			sharedOverlap.Store(true)
		}
		mu.Unlock()
		time.Sleep(10 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()
	}

	judged := runPruneVerdicts(context.Background(), pruneDryRunWorkers, rows, judge)
	assert.Equal(t, len(rows), judged)
	for i, n := range counts {
		assert.Equal(t, 1, n, "row %d judged %d times", i, n)
	}
	assert.LessOrEqual(t, peak, pruneDryRunWorkers)
	assert.Greater(t, peak, 1, "the rows were judged in parallel")
	assert.False(t, sharedOverlap.Load(), "rows sharing a worktree path were judged alongside another row")

	// One worker — apply's plan — never overlaps.
	peak = 0
	runPruneVerdicts(context.Background(), 1, rows, judge)
	assert.Equal(t, 1, peak)
}

func TestRunPruneVerdicts_StopsWhenTheContextEnds(t *testing.T) {
	repo := t.TempDir()
	rows := []pruneRow{workerRow(t, repo, "a", filepath.Join(repo, "a")), workerRow(t, repo, "b", filepath.Join(repo, "b"))}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.Equal(t, 0, runPruneVerdicts(ctx, pruneDryRunWorkers, rows, func(int) { t.Error("judged after the context ended") }))
}

// TestPruneSessions_ParallelDryRunMatchesASerialScan (#8988): the dry run's
// parallel verdicts produce exactly the listing a one-at-a-time scan does —
// same candidates, same skips, same order.
func TestPruneSessions_ParallelDryRunMatchesASerialScan(t *testing.T) {
	manager, repoID, repoPath, _, _ := seedPrunableArchive(t, "par-0")
	for i := 1; i < 6; i++ {
		title := fmt.Sprintf("par-%d", i)
		inst, wtPath := registerArchivable(t, manager, repoID, repoPath, title)
		if i%2 == 0 {
			commitFixtureDirty(t, wtPath) // odd rows stay dirty and are refused
		}
		inst.SetBackend(&recoverFakeBackend{FakeBackend: session.NewFakeBackend()})
		_, _, err := manager.ArchiveSession(ArchiveSessionRequest{Title: title, RepoID: repoID})
		require.NoError(t, err)
	}
	time.Sleep(5 * time.Millisecond)
	req := pruneReq(repoID)
	cutoff := time.Now().Add(-time.Millisecond)

	pc, ps, pw, err := manager.pruneCandidates(context.Background(), req, cutoff, pruneDryRunWorkers)
	require.NoError(t, err)
	sc, ss, sw, err := manager.pruneCandidates(context.Background(), req, cutoff, 1)
	require.NoError(t, err)
	assert.Len(t, pc, 3)
	assert.Len(t, ps, 3)
	assert.Equal(t, sc, pc)
	assert.Equal(t, ss, ps)
	assert.ElementsMatch(t, sw, pw)
}
