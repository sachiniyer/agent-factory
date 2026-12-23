package config

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// countGit puts a git shim first on PATH that logs each invocation, and
// returns a function reporting how many ran since the last call.
func countGit(t *testing.T) func() int {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	shim := "#!/bin/sh\necho x >> '" + log + "'\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	seen := 0
	return func() int {
		data, _ := os.ReadFile(log)
		n := strings.Count(string(data), "x\n")
		defer func() { seen = n }()
		return n - seen
	}
}

func initRepoAt(t *testing.T, dir string) {
	t.Helper()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
}

// TestRepoFromPathRunsNoGitForAnUnchangedMainRoot pins #6976: resolving the
// same project root again — the daemon does it many times a second — starts
// no git process while the root and its .git are the same files, and the
// checkout probe's common dir is answered from the same proof.
func TestRepoFromPathRunsNoGitForAnUnchangedMainRoot(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	initRepoAt(t, root)
	calls := countGit(t)
	first, err := RepoFromPath(root)
	if err != nil {
		t.Fatal(err)
	}
	if calls() == 0 {
		t.Fatal("the first resolution ran no git; the shim is not on PATH")
	}
	for range 5 {
		again, err := RepoFromPath(root)
		if err != nil || again.ID != first.ID || again.WorkspacePath() != root {
			t.Fatalf("cached resolution = %+v, %v; want %+v", again, err, first)
		}
		common, err := checkoutCommonDir(context.Background(), root)
		if err != nil || common != filepath.Join(root, ".git") {
			t.Fatalf("checkoutCommonDir = %q, %v", common, err)
		}
	}
	if n := calls(); n != 0 {
		t.Fatalf("repeat resolutions ran %d git processes, want 0", n)
	}
}

// TestRepoFromPathResolvesAfreshWhenTheRepositoryChanges: a remembered root
// whose .git is removed, replaced by a file, or re-created runs git again and
// answers what git answers now.
func TestRepoFromPathResolvesAfreshWhenTheRepositoryChanges(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	initRepoAt(t, root)
	calls := countGit(t)
	if _, err := RepoFromPath(root); err != nil {
		t.Fatal(err)
	}
	calls()

	if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, err := RepoFromPath(root); !errors.Is(err, ErrNotGitRepository) {
		t.Fatalf("resolution after removing .git = %v, want ErrNotGitRepository", err)
	}
	if calls() == 0 {
		t.Fatal("a removed .git was answered from the cache")
	}

	initRepoAt(t, root)
	if _, err := RepoFromPath(root); err != nil {
		t.Fatal(err)
	}
	if calls() == 0 {
		t.Fatal("a re-created .git was answered without git")
	}

	// A .git FILE (a linked worktree's shape) is never remembered.
	if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: /nonexistent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := RepoFromPath(root); err == nil {
		t.Fatal("a .git file pointing nowhere resolved")
	}
	if hit, _ := isCachedMainRepoRoot(context.Background(), root); hit {
		t.Fatal("a .git file is remembered as a main working tree")
	}
}

// TestRepoFromPathSubdirectoryIsNotRemembered: only a path that IS its
// repository's main toplevel is remembered — a subdirectory's answer depends
// on every directory above it.
func TestRepoFromPathSubdirectoryIsNotRemembered(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	initRepoAt(t, root)
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	calls := countGit(t)
	for range 2 {
		repo, err := RepoFromPath(sub)
		if err != nil || repo.WorkspacePath() != root {
			t.Fatalf("RepoFromPath(sub) = %+v, %v", repo, err)
		}
		if calls() == 0 {
			t.Fatal("a subdirectory was answered from the cache")
		}
	}
}

// TestRepoFromPathContextBoundsAStalledRootObservation: the lstat that
// validates a remembered root runs under the caller's deadline like every git
// probe (#3599) — a hung mount returns an unanswered probe, not a hang — and
// callers arriving while it is parked share that one observation instead of
// each parking another.
func TestRepoFromPathContextBoundsAStalledRootObservation(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	initRepoAt(t, root)
	if _, err := RepoFromPath(root); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	var started atomic.Int32
	mainRepoRootObserveHookForTest = func() {
		started.Add(1)
		<-release
	}
	t.Cleanup(func() {
		close(release)
		mainRepoRootObserveHookForTest = nil
	})
	for range 5 {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		begin := time.Now()
		_, err := RepoFromPathContext(ctx, root)
		cancel()
		if !errors.Is(err, ErrRepoProbeUnanswered) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stalled observation = %v, want an unanswered probe naming the deadline", err)
		}
		if waited := time.Since(begin); waited > 5*time.Second {
			t.Fatalf("the caller waited %s past its 50ms deadline", waited)
		}
	}
	if n := started.Load(); n != 1 {
		t.Fatalf("%d observations parked on one stalled root, want 1", n)
	}
}

// resolvedBy returns what git itself answers for root, bypassing the cache.
func resolvedBy(t *testing.T, root string) repoRootResolution {
	t.Helper()
	got, err := resolveRepoRootsUncached(context.Background(), "-C", root)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// TestRepoRootsCacheFollowsAParentTurnedSymlink (#8751 review P2): a project
// whose parent directory is moved and linked back keeps every inode and mtime,
// but git now answers the real path. The cache must answer the same.
func TestRepoRootsCacheFollowsAParentTurnedSymlink(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(base, "code")
	root := filepath.Join(parent, "repo")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	initRepoAt(t, root)
	if _, err := resolveRepoRootsContext(context.Background(), "-C", root); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(base, "data")
	if err := os.Rename(parent, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, parent); err != nil {
		t.Fatal(err)
	}
	got, err := resolveRepoRootsContext(context.Background(), "-C", root)
	if err != nil {
		t.Fatal(err)
	}
	if want := resolvedBy(t, root); got != want {
		t.Fatalf("cached resolution %+v, git answers %+v", got, want)
	}
}

// TestRepoRootsCacheSeesAnInPlaceConfigEdit (#8751 review P3): core.bare
// appended to .git/config in place moves no .git mtime; the config's own
// identity is in the key.
func TestRepoRootsCacheSeesAnInPlaceConfigEdit(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	initRepoAt(t, root)
	if _, err := resolveRepoRootsContext(context.Background(), "-C", root); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(root, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("[core]\n\tbare = true\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := resolveRepoRootsContext(context.Background(), "-C", root)
	if err != nil {
		t.Fatal(err)
	}
	if want := resolvedBy(t, root); got != want {
		t.Fatalf("cached resolution %+v, git answers %+v", got, want)
	}
}

// TestRepoRootsCacheHitsWhileTheRootChanges: files created in the root move
// its mtime, which says nothing about the repository; the hit stands.
func TestRepoRootsCacheHitsWhileTheRootChanges(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	initRepoAt(t, root)
	calls := countGit(t)
	if _, err := RepoFromPath(root); err != nil {
		t.Fatal(err)
	}
	calls()
	if err := os.WriteFile(filepath.Join(root, "new-file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := RepoFromPath(root); err != nil {
		t.Fatal(err)
	}
	if n := calls(); n != 0 {
		t.Fatalf("a file created in the root cost %d git processes, want 0", n)
	}
}

// TestRepoRootsCacheRemembersOnlyOwnedRoots (#8751 review P3): a root another
// uid owns may have resolved only through a safe.directory exemption that can
// be withdrawn, so it is never remembered.
func TestRepoRootsCacheRemembersOnlyOwnedRoots(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to chown a repository to another uid")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	initRepoAt(t, root)
	if err := os.Chown(root, 1234, 1234); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(filepath.Join(root, ".git"), 1234, 1234); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "safe.directory")
	t.Setenv("GIT_CONFIG_VALUE_0", "*")
	if _, err := RepoFromPath(root); err != nil {
		t.Fatal(err)
	}
	if hit, _ := isCachedMainRepoRoot(context.Background(), root); hit {
		t.Fatal("a root owned by another uid was remembered")
	}
}
