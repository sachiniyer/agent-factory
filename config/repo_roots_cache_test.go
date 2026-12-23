package config

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
	if isCachedMainRepoRoot(root) {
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
