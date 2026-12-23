package config

import (
	"context"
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
// the directory and its .git directory are the same files: git finds the
// toplevel by the nearest .git, and here that is the path's own. So each hit is
// re-validated by an lstat of both, comparing device, inode, owner and mtime:
// a replaced or removed repository, a .git turned into a file, a chown (git's
// safe.directory ownership check) or a write to .git/config (through its lock
// file, which moves .git's mtime) all miss and resolve afresh. Only the git
// resolution is remembered; config files are still read on every call.
var mainRepoRoots sync.Map // cleaned path -> mainRepoRootEntry

type mainRepoRootEntry struct {
	dir, gitDir fileIdentity
	// path is the PATH the answering git was found on: a different git is
	// asked again.
	path string
}

type fileIdentity struct {
	dev, ino uint64
	uid      uint32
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
		uid: st.Uid, mtime: info.ModTime(), isDir: info.IsDir(),
	}, true
}

func observeMainRepoRoot(path string) (mainRepoRootEntry, bool) {
	dir, ok := identityOf(path)
	if !ok {
		return mainRepoRootEntry{}, false
	}
	gitDir, ok := identityOf(filepath.Join(path, ".git"))
	if !ok || !gitDir.isDir {
		return mainRepoRootEntry{}, false
	}
	return mainRepoRootEntry{dir: dir, gitDir: gitDir, path: os.Getenv("PATH")}, true
}

// mainRepoRootPath returns the cleaned absolute path a "-C <path>" resolution
// is for, or false for any other form (the cwd).
func mainRepoRootPath(pathArgs []string) (string, bool) {
	if len(pathArgs) != 2 || pathArgs[0] != "-C" || !filepath.IsAbs(pathArgs[1]) {
		return "", false
	}
	return filepath.Clean(pathArgs[1]), true
}

// isCachedMainRepoRoot reports whether path is a remembered main working tree
// whose directory and .git are still the files it was resolved from.
func isCachedMainRepoRoot(path string) bool {
	path = filepath.Clean(path)
	cached, ok := mainRepoRoots.Load(path)
	if !ok {
		return false
	}
	now, ok := observeMainRepoRoot(path)
	if ok && now == cached.(mainRepoRootEntry) {
		return true
	}
	mainRepoRoots.CompareAndDelete(path, cached)
	return false
}

// resolveRepoRootsContext resolves pathArgs, answering a remembered main
// working tree without running git.
func resolveRepoRootsContext(ctx context.Context, pathArgs ...string) (repoRootResolution, error) {
	path, cacheable := mainRepoRootPath(pathArgs)
	if cacheable && isCachedMainRepoRoot(path) {
		return repoRootResolution{identityRoot: path, workspaceRoot: path}, nil
	}
	// Observed BEFORE git runs, so a repository replaced while it ran is
	// remembered under the identity git did not see, and misses next time.
	before, observed := mainRepoRootEntry{}, false
	if cacheable {
		before, observed = observeMainRepoRoot(path)
	}
	resolved, err := resolveRepoRootsUncached(ctx, pathArgs...)
	if err == nil && observed && resolved.legacyIdentityRoot == "" &&
		resolved.identityRoot == path && resolved.workspaceRoot == path {
		mainRepoRoots.Store(path, before)
	}
	return resolved, err
}
