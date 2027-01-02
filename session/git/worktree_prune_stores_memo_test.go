package git

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countStoreListings counts `git count-objects -v` reads for the test's life.
func countStoreListings(t *testing.T) *atomic.Int32 {
	t.Helper()
	var reads atomic.Int32
	prev := readObjectStoreListing
	readObjectStoreListing = func(worktreePath string) ([]byte, error) {
		reads.Add(1)
		return prev(worktreePath)
	}
	t.Cleanup(func() { readObjectStoreListing = prev })
	return &reads
}

// twoPruneWorktrees is one origin with two linked worktrees, which share its
// object store.
func twoPruneWorktrees(t *testing.T) (repo, first, second string) {
	t.Helper()
	repo = newPruneGuardRepo(t)
	first = filepath.Join(tempRoot(t), "first")
	second = filepath.Join(tempRoot(t), "second")
	gitIn(t, repo, "worktree", "add", "-b", "af/first", first)
	gitIn(t, repo, "worktree", "add", "-b", "af/second", second)
	return repo, first, second
}

// TestObjectStoreListingIsReadOncePerStore (#8994): two worktrees of one
// repository share its object store, so a scan-wide memo reads its
// `count-objects -v` once between them, concurrently too; a nil memo — the one
// apply's re-judgment passes — reads it afresh on every call.
func TestObjectStoreListingIsReadOncePerStore(t *testing.T) {
	_, first, second := twoPruneWorktrees(t)
	reads := countStoreListings(t)

	var listings WorktreeListings
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wt := first
			if i%2 == 1 {
				wt = second
			}
			_, errs[i] = objectStoresInsideDeletedRoots(&listings, wt)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, int32(1), reads.Load(), "one listing per object store per scan")

	reads.Store(0)
	for _, wt := range []string{first, second} {
		_, err := objectStoresInsideDeletedRoots(nil, wt)
		require.NoError(t, err)
	}
	assert.Equal(t, int32(2), reads.Load(), "a nil memo reads afresh on every call")
}

// TestObjectStoreListingFailureIsRemembered (#8994): a listing that failed is
// not retried by the next row of the same store; that row refuses with the same
// error.
func TestObjectStoreListingFailureIsRemembered(t *testing.T) {
	_, first, second := twoPruneWorktrees(t)
	var reads atomic.Int32
	prev := readObjectStoreListing
	readObjectStoreListing = func(string) ([]byte, error) {
		reads.Add(1)
		return nil, errors.New("deadline exceeded")
	}
	t.Cleanup(func() { readObjectStoreListing = prev })

	var listings WorktreeListings
	for _, wt := range []string{first, second} {
		_, err := objectStoresInsideDeletedRoots(&listings, wt)
		require.ErrorContains(t, err, "deadline exceeded")
	}
	assert.Equal(t, int32(1), reads.Load())
}

// TestSharedStoreListingStillJudgesEachSessionsOwnRoots (#8994): only the
// listing is shared. The origin's objects are moved into a directory inside the
// FIRST worktree and reached through an alternate, so deleting that worktree
// would destroy them while deleting the second would not. With one memo shared
// by both rows, in either order, the first is still refused and the second is
// not — a memo of the verdict instead of the listing fails one of the orders.
func TestSharedStoreListingStillJudgesEachSessionsOwnRoots(t *testing.T) {
	for _, order := range []string{"second first", "first first"} {
		t.Run(order, func(t *testing.T) {
			repo, first, second := twoPruneWorktrees(t)
			objects := filepath.Join(repo, ".git", "objects")
			store := filepath.Join(first, "moved-objects")
			require.NoError(t, os.Rename(objects, store))
			require.NoError(t, os.MkdirAll(filepath.Join(objects, "info"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(objects, "info", "alternates"), []byte(store+"\n"), 0o644))
			gitIn(t, second, "rev-parse", "--verify", "HEAD") // premise: git reads through the alternate
			reads := countStoreListings(t)

			var listings WorktreeListings
			judge := func(wt string) []string {
				deps, err := objectStoresInsideDeletedRoots(&listings, wt)
				require.NoError(t, err)
				return deps
			}
			var firstDeps, secondDeps []string
			if order == "second first" {
				secondDeps, firstDeps = judge(second), judge(first)
			} else {
				firstDeps, secondDeps = judge(first), judge(second)
			}
			assert.NotEmpty(t, firstDeps, "the store inside the first worktree is refused for it")
			assert.Empty(t, secondDeps, "the same store is outside the second worktree's roots")
			assert.Equal(t, int32(1), reads.Load(), "premise: the two rows shared one listing")
		})
	}
}
