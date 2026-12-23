package config

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// mainRepoRoots remembers the git resolution of paths that are themselves the
// main working tree of an ordinary (non-bare, non-submodule) repository
// (#6976). The daemon resolves the same project root many times a second —
// one resolution is three git processes — and that answer cannot change while
// the files git reads to give it are the same: git finds the toplevel by the
// nearest .git, and here that is the path's own. So every hit re-observes:
//   - the path still resolves to itself (no symlinked parent: a project moved
//     and linked back gets git's real path again);
//   - the directory's device, inode and owner (its mtime moves with every file
//     created in the root and would only cause misses);
//   - .git's device, inode, owner and mtime, and that it is a directory;
//   - .git/config's device, inode, size and mtime, so core.bare or
//     core.worktree edited in place is seen;
//   - the PATH git was found on: a different git is asked again.
//
// Only a root this process's uid owns, with a .git it owns, is remembered, so
// git's safe.directory exemption can never be what let a resolution pass.
// Only the git resolution is remembered; config files are still read on every
// call.
var mainRepoRoots sync.Map // cleaned path -> mainRepoRootEntry

type mainRepoRootEntry struct {
	dir, gitDir, config fileIdentity
	path                string
}

type fileIdentity struct {
	dev, ino uint64
	uid      uint32
	size     int64
	mtime    time.Time
	isDir    bool
}

func identityOf(path string) (fileIdentity, bool) {
	info, err := os.Lstat(path)
	if err != nil {
		return fileIdentity{}, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileIdentity{}, false
	}
	return fileIdentity{
		dev: uint64(st.Dev), ino: uint64(st.Ino), //nolint:unconvert // their widths differ by platform
		uid: st.Uid, size: info.Size(), mtime: info.ModTime(), isDir: info.IsDir(),
	}, true
}

func observeMainRepoRoot(path string) (mainRepoRootEntry, bool) {
	if real, err := filepath.EvalSymlinks(path); err != nil || real != path {
		return mainRepoRootEntry{}, false
	}
	dir, ok := identityOf(path)
	if !ok || !dir.isDir {
		return mainRepoRootEntry{}, false
	}
	dir.mtime, dir.size = time.Time{}, 0
	gitDir, ok := identityOf(filepath.Join(path, ".git"))
	if !ok || !gitDir.isDir {
		return mainRepoRootEntry{}, false
	}
	gitDir.size = 0
	config, ok := identityOf(filepath.Join(path, ".git", "config"))
	if !ok {
		return mainRepoRootEntry{}, false
	}
	uid := uint32(os.Getuid()) //nolint:gosec // a uid is never negative on the platforms that have one
	if dir.uid != uid || gitDir.uid != uid {
		return mainRepoRootEntry{}, false
	}
	return mainRepoRootEntry{dir: dir, gitDir: gitDir, config: config, path: os.Getenv("PATH")}, true
}

// mainRepoRootPath returns the cleaned absolute path a "-C <path>" resolution
// is for, or false for any other form (the cwd).
func mainRepoRootPath(pathArgs []string) (string, bool) {
	if len(pathArgs) != 2 || pathArgs[0] != "-C" || !filepath.IsAbs(pathArgs[1]) {
		return "", false
	}
	return filepath.Clean(pathArgs[1]), true
}

// mainRepoRootObservations holds the one observation in flight per path, so
// a stalled mount costs one parked lstat, not one per caller (#6976).
var mainRepoRootObservations sync.Map // cleaned path -> *mainRepoRootObservation

// mainRepoRootObserveHookForTest, when set, runs inside the observation before
// its lstat — tests park it to stand in for a stalled mount.
var mainRepoRootObserveHookForTest func()

type mainRepoRootObservation struct {
	done  chan struct{}
	entry mainRepoRootEntry
	ok    bool
}

// observeMainRepoRootContext is observeMainRepoRoot bounded by ctx, the way
// every git probe of RepoFromPathContext is (#3599): an lstat on a hung mount
// never returns, so it runs on its own goroutine and a caller whose context
// ends first gets an unanswered-probe error instead of hanging. A context that
// cannot end observes inline, as the unbounded callers always did.
func observeMainRepoRootContext(ctx context.Context, path string) (mainRepoRootEntry, bool, error) {
	if ctx.Done() == nil && mainRepoRootObserveHookForTest == nil {
		entry, ok := observeMainRepoRoot(path)
		return entry, ok, nil
	}
	obs := &mainRepoRootObservation{done: make(chan struct{})}
	if actual, loaded := mainRepoRootObservations.LoadOrStore(path, obs); loaded {
		obs = actual.(*mainRepoRootObservation)
	} else {
		go func() {
			if hook := mainRepoRootObserveHookForTest; hook != nil {
				hook()
			}
			obs.entry, obs.ok = observeMainRepoRoot(path)
			// Deleted before waking waiters, so a waiter that re-observes
			// does not consume this observation again.
			mainRepoRootObservations.CompareAndDelete(path, obs)
			close(obs.done)
		}()
	}
	select {
	case <-obs.done:
		return obs.entry, obs.ok, nil
	case <-ctx.Done():
		return mainRepoRootEntry{}, false, &unansweredProbeError{
			err: fmt.Errorf("inspect %s: %w", filepath.Join(path, ".git"), ctx.Err()),
		}
	}
}

// isCachedMainRepoRoot reports whether path is a remembered main working tree
// whose directory and .git are still the files it was resolved from.
func isCachedMainRepoRoot(ctx context.Context, path string) (bool, error) {
	path = filepath.Clean(path)
	cached, ok := mainRepoRoots.Load(path)
	if !ok {
		return false, nil
	}
	now, ok, err := observeMainRepoRootContext(ctx, path)
	if err != nil {
		return false, err
	}
	if ok && now == cached.(mainRepoRootEntry) {
		return true, nil
	}
	mainRepoRoots.CompareAndDelete(path, cached)
	return false, nil
}

// resolveRepoRootsContext resolves pathArgs, answering a remembered main
// working tree without running git.
func resolveRepoRootsContext(ctx context.Context, pathArgs ...string) (repoRootResolution, error) {
	path, cacheable := mainRepoRootPath(pathArgs)
	if !cacheable {
		return resolveRepoRootsUncached(ctx, pathArgs...)
	}
	hit, err := isCachedMainRepoRoot(ctx, path)
	if err != nil {
		return repoRootResolution{}, fmt.Errorf("failed to get git repo root: %w", err)
	}
	if hit {
		return repoRootResolution{identityRoot: path, workspaceRoot: path}, nil
	}
	// Observed BEFORE git runs, so a repository replaced while it ran is
	// remembered under the identity git did not see, and misses next time.
	before, observed, err := observeMainRepoRootContext(ctx, path)
	if err != nil {
		return repoRootResolution{}, fmt.Errorf("failed to get git repo root: %w", err)
	}
	resolved, err := resolveRepoRootsUncached(ctx, pathArgs...)
	if err == nil && observed && resolved.legacyIdentityRoot == "" &&
		resolved.identityRoot == path && resolved.workspaceRoot == path {
		mainRepoRoots.Store(path, before)
	}
	return resolved, err
}
