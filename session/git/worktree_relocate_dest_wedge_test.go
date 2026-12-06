package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// The destination-side stat/mkdir half of the bounded worktree-relocate path.
//
// Bounding the git calls is not enough on its own — the same lesson
// worktree_remove_stat_wedge_test.go pins for RemoveWorktreeDir, and
// branch_prune_stat_wedge_test.go pins for DeleteLocalBranch. Before
// relocateWorktreeTo runs any bounded git, it stats the destination to refuse
// an occupied path, and MkdirAlls the destination parent. On the stalled
// NFS/FUSE mount the git bound exists for, either blocks just as hard, and the
// session wedges forever in its optimistic Archiving/Restoring state before
// any bounded git step can run or report. These tests stall the STAT seam
// (and the parent-creation seam) rather than git, at the destination checks
// that precede the bounded runner — mirroring the established pattern.

// stallLstatAt makes every BoundedLstat of path block until the test ends,
// the way an lstat on a dead mount does. Other paths take the real syscall.
// It mirrors stallStatAt for the Lstat flight table (follow=false).
func stallLstatAt(t *testing.T, path string) {
	t.Helper()
	original := boundedLstatPath
	release := make(chan struct{})
	boundedLstatPath = func(p string) (os.FileInfo, error) {
		if p == path {
			<-release
		}
		return original(p)
	}
	// Registered first so LIFO runs it last, after the drain below; a t.Fatal
	// inside that drain cannot skip a separately registered cleanup (#4160).
	t.Cleanup(func() { boundedLstatPath = original })
	t.Cleanup(func() {
		close(release)
		key := boundedStatKey{path: path}
		deadline := time.Now().Add(5 * time.Second)
		for {
			boundedLstatFlights.Lock()
			flight := boundedLstatFlights.byPath[key]
			boundedLstatFlights.Unlock()
			if flight == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the stalled lstat flight did not drain after release")
			}
			time.Sleep(time.Millisecond)
		}
	})
}

// TestRelocate_DestStatStallDoesNotWedge is the destination-stat regression:
// relocateWorktreeTo stats dest through BoundedStat (not a bare os.Stat) so a
// stalled destination filesystem surfaces a deadline instead of wedging
// teardown. The destination existence probe runs before any bounded git step,
// so an unbounded os.Stat here blocks forever — before the contract (#1917)
// can produce its timeout — and leaves the session permanently wedged in its
// optimistic Archiving/Restoring state. A stall must latch the stalled
// recovery record (so a later Cleanup also refuses) and join
// ErrRelocateStateUnknown exactly as a tripped git deadline does.
func TestRelocate_DestStatStallDoesNotWedge(t *testing.T) {
	gw, _, _ := archiveTestWorktree(t)
	dest := filepath.Join(testguard.CanonicalTempDir(t), "archived", "repoid", "arch")

	// Stall the destination stat. BoundedStat routes through boundedStatPath,
	// the same seam stallStatAt targets.
	stallStatAt(t, dest)
	useRelocationIdentityTimeoutForTest(t, 50*time.Millisecond)

	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- gw.MoveWorktree(dest) }()

	select {
	case err := <-done:
		require.Error(t, err, "a stalled dest stat must surface a timeout, never a silent success")
		require.ErrorIs(t, err, ErrRelocateStateUnknown,
			"a relocation cut off by its deadline must be distinguishable from one that failed cleanly")
		assert.Contains(t, err.Error(), "timed out",
			"the error must name the bound so the operator knows the archive was abandoned, not completed")
		assert.True(t, gw.cleanupHasStalled(),
			"the deadline must latch on the worktree so a later Cleanup also refuses destruction")
		assert.Less(t, time.Since(start), 30*time.Second,
			"the stalled stat must be abandoned at its deadline, not waited on")
	case <-time.After(60 * time.Second):
		t.Fatal("relocateWorktreeTo hung on a stalled dest os.Stat: the session would stay " +
			"wedged in Archiving/Restoring for the daemon's lifetime")
	}
}

// TestRelocate_DestParentMkdirStallDoesNotWedge is the destination-parent
// creation regression: ensureWorktreeParent runs os.MkdirAll (plus the home
// presence stat) against the destination parent, and on a stalled mount that
// blocks just as hard as os.Stat. The bounded worker must surface a deadline
// (latched and joined into ErrRelocateStateUnknown) instead of wedging
// teardown. The stat of dest itself is left unstalled so the flow reaches the
// parent-creation step — isolating the MkdirAll bound from the stat bound.
func TestRelocate_DestParentMkdirStallDoesNotWedge(t *testing.T) {
	gw, _, _ := archiveTestWorktree(t)
	dest := filepath.Join(testguard.CanonicalTempDir(t), "archived", "repoid", "arch")

	// Stall the destination parent creation. A real stalled NFS/FUSE mount
	// blocks os.MkdirAll exactly this way.
	previousEnsure := ensureWorktreeParentForRelocation
	release := make(chan struct{})
	workerReturned := make(chan struct{}, 1)
	ensureWorktreeParentForRelocation = func(worktreePath string) error {
		defer func() {
			select {
			case workerReturned <- struct{}{}:
			default:
			}
		}()
		<-release
		return previousEnsure(worktreePath)
	}
	t.Cleanup(func() { ensureWorktreeParentForRelocation = previousEnsure })
	t.Cleanup(func() {
		close(release)
		// The released worker finishes with a real MkdirAll under the test's
		// temp dir, whose RemoveAll cleanup was registered earlier and so
		// runs next: no test may end, and no temp dir may be removed, while
		// a worker it stalled can still write. Awaiting workerReturned is
		// what stalls the flight-table drain gives the stat stalls — the
		// signal lands only after the worker's real syscall returned, and a
		// spawned-but-unscheduled worker still counts, so this wait is
		// unconditional. The bound keeps a worker that never comes back a
		// test failure rather than a hung cleanup.
		select {
		case <-workerReturned:
		case <-time.After(30 * time.Second):
			t.Error("the released ensureWorktreeParent worker did not return; it may still write under the test's temp dir")
		}
	})

	useRelocationIdentityTimeoutForTest(t, 50*time.Millisecond)

	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- gw.MoveWorktree(dest) }()

	select {
	case err := <-done:
		require.Error(t, err, "a stalled MkdirAll must surface a timeout, never a silent success")
		require.ErrorIs(t, err, ErrRelocateStateUnknown,
			"a relocation cut off by its deadline must be distinguishable from one that failed cleanly")
		assert.Contains(t, err.Error(), "timed out",
			"the error must name the bound so the operator knows the archive was abandoned, not completed")
		assert.True(t, gw.cleanupHasStalled(),
			"the deadline must latch on the worktree so a later Cleanup also refuses destruction")
		assert.Less(t, time.Since(start), 30*time.Second,
			"the stalled MkdirAll must be abandoned at its deadline, not waited on")
	case <-time.After(60 * time.Second):
		t.Fatal("relocateWorktreeTo hung on a stalled ensureWorktreeParent: the session would stay " +
			"wedged in Archiving/Restoring for the daemon's lifetime")
	}
}

// TestRelocate_DestUnprovableStatRefusesAsOccupied pins the fail-closed
// behavior the unbounded pathExists already had: a stat that ANSWERED but
// proved neither presence nor absence (EACCES, EIO, ...) must read as
// "destination exists" so an unreadable destination is never clobbered. It is
// NOT a stall and must NOT latch the stalled record or join
// ErrRelocateStateUnknown — the operation was never cut off, the filesystem
// answered, and the refusal is an ordinary answered failure the daemon may
// retry.
func TestRelocate_DestUnprovableStatRefusesAsOccupied(t *testing.T) {
	gw, _, _ := archiveTestWorktree(t)
	dest := filepath.Join(testguard.CanonicalTempDir(t), "archived", "repoid", "arch")

	statErrorAt(t, dest, &os.PathError{
		Op: "stat", Path: dest, Err: syscall.EACCES,
	})

	err := gw.MoveWorktree(dest)
	require.Error(t, err,
		"an unprovable dest stat must refuse the move, never treat the path as free")
	assert.Contains(t, err.Error(), "already exists",
		"an unprovable dest stat must read as occupied (fail-closed), never as free or as a stall")
	assert.NotErrorIs(t, err, ErrRelocateStateUnknown,
		"an answered-but-unprovable stat is not a stall — the operation was never cut off")
	assert.False(t, gw.cleanupHasStalled(),
		"an answered stat must not latch the stalled record — only a deadline does")
}

// TestFirstFreeWorktreePathStalledLstatDoesNotWedge is the placement
// regression: firstFreeWorktreePath's collision loop runs on the restore/create
// placement path under the daemon's per-session guards, and a bare os.Lstat on
// a stalled mount blocks forever — wedging the restore route even EARLIER than
// the engine's dest stat probe. BoundedLstat surfaces the stall as a deadline
// the caller already classifies as a placement timeout, so a stalled mount
// refuses instead of hanging.
func TestFirstFreeWorktreePathStalledLstatDoesNotWedge(t *testing.T) {
	basePath := filepath.Join(t.TempDir(), "wt")

	stallLstatAt(t, basePath)
	useRelocationIdentityTimeoutForTest(t, 50*time.Millisecond)

	done := make(chan struct {
		path string
		err  error
	}, 1)
	start := time.Now()
	go func() {
		p, err := firstFreeWorktreePath(basePath)
		done <- struct {
			path string
			err  error
		}{p, err}
	}()

	select {
	case r := <-done:
		require.Error(t, r.err, "a stalled lstat must surface an error, never hang")
		assert.Less(t, time.Since(start), 30*time.Second,
			"the stalled lstat must be abandoned at its deadline, not waited on")
		assert.True(t, errors.Is(r.err, context.DeadlineExceeded),
			"a stalled lstat must classify as a deadline, got %v", r.err)
		assert.Contains(t, r.err.Error(), basePath,
			"the error must name the path that could not be checked")
	case <-time.After(60 * time.Second):
		t.Fatal("firstFreeWorktreePath HUNG on a stalled os.Lstat: restore/create placement " +
			"would wedge before the relocate engine ever runs")
	}
}
