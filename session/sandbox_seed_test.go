package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session/git"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingShell struct {
	scripts []string
	stdin   []string
}

func (r *recordingShell) Run(_ time.Duration, script string, stdin io.Reader, _ bool) ([]byte, error) {
	r.scripts = append(r.scripts, script)
	body := ""
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		body = string(b)
	}
	r.stdin = append(r.stdin, body)
	return nil, nil
}

func TestSeedFromBundle(t *testing.T) {
	bundle := filepath.Join(t.TempDir(), "x.bundle")
	require.NoError(t, os.WriteFile(bundle, []byte("BUNDLE"), 0o600))
	sh := &recordingShell{}
	w := &sandboxWorkspace{shell: sh, SessionDir: "/s", spec: ProvisionSpec{
		SeedBundlePath: bundle, SeedRefs: []string{"refs/heads/feat", "refs/af-move/k/snapshot"},
	}}
	require.NoError(t, w.seedFromBundle(time.Second))
	require.Len(t, sh.scripts, 2)
	require.Equal(t, "BUNDLE", sh.stdin[0])
	require.Contains(t, sh.scripts[0], "/s/seed.bundle")
	fetch := sh.scripts[1]
	require.Contains(t, fetch, "git -C '/s/workspace' fetch '/s/seed.bundle'")
	require.Contains(t, fetch, "checkout -q --detach")
	require.Contains(t, fetch, "'refs/heads/feat:refs/heads/feat'")
	require.Contains(t, fetch, "'refs/af-move/k/snapshot:refs/af-move/k/snapshot'")
	// The unborn-HEAD else arm must (a) use --update-head-ok so the fetch into
	// the occupied unborn branch is accepted at all, and (b) conditionally
	// detach + reset --hard after the fetch, so a seed that "borns" the unborn
	// branch does not leave it checked out with a stale empty index. See
	// TestSeedFromBundleIntoUnbornHead for the real-git proof.
	require.Contains(t, fetch, "fetch --update-head-ok '/s/seed.bundle'")
	require.Contains(t, fetch, "reset -q --hard")
	require.True(t, strings.HasSuffix(fetch, "rm -f '/s/seed.bundle'"))
}

func TestSeedFromBundleNoopWithoutBundle(t *testing.T) {
	sh := &recordingShell{}
	w := &sandboxWorkspace{shell: sh, spec: ProvisionSpec{}}
	require.NoError(t, w.seedFromBundle(time.Second))
	require.Empty(t, sh.scripts)
	w.spec.SeedBundlePath = "/nonexistent"
	require.Error(t, w.seedFromBundle(time.Second))
	w.spec.SeedBundlePath = os.DevNull
	require.ErrorContains(t, w.seedFromBundle(time.Second), "no refs")
}

// localShell runs scripts for real, so the generated git command is exercised.
type localShell struct{}

func (localShell) Run(_ time.Duration, script string, stdin io.Reader, _ bool) ([]byte, error) {
	cmd := exec.Command("sh", "-c", script)
	cmd.Stdin = stdin
	return cmd.CombinedOutput()
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return strings.TrimSpace(string(out))
}

// gitErr asserts the git command FAILS and returns its trimmed combined output
// — the mirror of gitIn for commands whose failure is the assertion (e.g.
// `symbolic-ref HEAD` against a detached HEAD, or `rev-parse --verify HEAD`
// against an unborn one).
func gitErr(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "expected git %s to fail, but it succeeded: %s", strings.Join(args, " "), out)
	return strings.TrimSpace(string(out))
}

// gitRun runs a git command and returns its exit error, discarding output. Use
// it for a command whose exit status is not itself the assertion (e.g. a commit
// attempt that is expected to be a no-op once the seed leaves a clean tree).
func gitRun(t *testing.T, dir string, args ...string) error {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Logf("git %s (non-fatal): %s", strings.Join(args, " "), out)
	}
	return err
}

func writeFile(t *testing.T, dir, name, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
}

// assertCleanWorktree asserts the working tree at ws has no staged, unstaged, or
// untracked changes — the invariant the seed must leave behind so a later
// commit cannot silently delete the seeded content.
func assertCleanWorktree(t *testing.T, ws string) {
	t.Helper()
	require.Equal(t, "", gitIn(t, ws, "status", "--porcelain"),
		"seeded workspace must have a clean working tree")
}

// assertDetachedHead asserts HEAD at ws is detached (not symbolic to a branch),
// so the seeded branch is free for the downstream `git worktree add <branch>`.
func assertDetachedHead(t *testing.T, ws string) {
	t.Helper()
	require.Contains(t, gitErr(t, ws, "symbolic-ref", "HEAD"), "not a symbolic ref",
		"expected detached HEAD after seed")
}

// assertWorktreeAddOK asserts `git worktree add <path> <branch>` succeeds
// against the seeded repo — the downstream step (session/git/worktree_ops.go's
// setupFromExistingBranch, which runs without --force) the W7.9 move flow hands
// the seeded branch to. Returns the new worktree's path.
func assertWorktreeAddOK(t *testing.T, repo, branch string) string {
	t.Helper()
	wt := filepath.Join(t.TempDir(), "wt")
	gitIn(t, repo, "worktree", "add", wt, branch)
	return wt
}

// #5685: the seed carries the branch the fresh clone has checked out. The born
// arm detaches HEAD before the fetch, so the seeded branch is never checked out
// in the clone and the downstream `git worktree add <branch>` succeeds.
func TestSeedFromBundleIntoCheckedOutBranch(t *testing.T) {
	origin := t.TempDir()
	gitIn(t, origin, "init", "-q", "-b", "main")
	gitIn(t, origin, "commit", "-q", "--allow-empty", "-m", "base")

	// The session worked directly on main: one extra commit, bundled.
	src := t.TempDir()
	gitIn(t, src, "clone", "-q", origin, ".")
	gitIn(t, src, "commit", "-q", "--allow-empty", "-m", "session work")
	bundle := filepath.Join(t.TempDir(), "s.bundle")
	gitIn(t, src, "bundle", "create", bundle, "refs/heads/main")
	want := gitIn(t, src, "rev-parse", "main")

	sessionDir := t.TempDir()
	gitIn(t, sessionDir, "clone", "-q", origin, "workspace")
	w := &sandboxWorkspace{shell: localShell{}, SessionDir: sessionDir, spec: ProvisionSpec{
		SeedBundlePath: bundle, SeedRefs: []string{"refs/heads/main"},
	}}
	require.NoError(t, w.seedFromBundle(time.Minute))
	ws := filepath.Join(sessionDir, "workspace")
	require.Equal(t, want, gitIn(t, ws, "rev-parse", "refs/heads/main"))
	require.NoFileExists(t, w.SeedBundlePath())

	// HEAD was detached before the fetch, so the seeded branch is not checked
	// out anywhere and the downstream worktree-add on it succeeds.
	assertCleanWorktree(t, ws)
	assertDetachedHead(t, ws)
	assertWorktreeAddOK(t, ws, "main")
}

// An empty origin leaves HEAD unborn. When the seed brings the very branch HEAD
// is unborn on (the #5685 case), the --update-head-ok fetch "borns" it: HEAD
// comes to point at the seeded commit while the index and worktree still
// reflect the empty pre-seed state, and the branch is left checked out in the
// clone's own tree. That breaks the downstream `git worktree add <branch>`
// ("'<branch>' is already used by worktree at '.../workspace'") and stages
// every seeded file for deletion, so a later commit silently empties the
// branch. This is the trigger case for that corruption; the seed must detach +
// reset after the fetch so HEAD is detached, the tree is clean, and the branch
// is free.
func TestSeedFromBundleIntoUnbornHead(t *testing.T) {
	src := t.TempDir()
	gitIn(t, src, "init", "-q", "-b", "main")
	writeFile(t, src, "a.txt", "a")
	writeFile(t, src, "b.txt", "b")
	gitIn(t, src, "add", "a.txt", "b.txt")
	gitIn(t, src, "commit", "-q", "-m", "work")
	want := gitIn(t, src, "rev-parse", "main")
	bundle := filepath.Join(t.TempDir(), "s.bundle")
	gitIn(t, src, "bundle", "create", bundle, "refs/heads/main")

	sessionDir := t.TempDir()
	ws := filepath.Join(sessionDir, "workspace")
	gitIn(t, sessionDir, "init", "-q", "-b", "main", ws)
	w := &sandboxWorkspace{shell: localShell{}, SessionDir: sessionDir, spec: ProvisionSpec{
		SeedBundlePath: bundle, SeedRefs: []string{"refs/heads/main"},
	}}
	require.NoError(t, w.seedFromBundle(time.Minute))

	// The ref tip lands and the bundle is reaped.
	require.Equal(t, want, gitIn(t, ws, "rev-parse", "refs/heads/main"))
	require.NoFileExists(t, w.SeedBundlePath())

	// HEAD is detached: the fetch born main, and the cleanup detached so the
	// branch is free for worktree add. Before the fix HEAD stayed symbolic to
	// refs/heads/main and the branch was checked out here.
	assertDetachedHead(t, ws)

	// The index/worktree are synced to the seeded commit — no phantom staged
	// deletions. Before the fix `git status --porcelain` was "D  a.txt\nD  b.txt".
	assertCleanWorktree(t, ws)

	// The seeded files are present in the clone's tree and on disk.
	require.Equal(t, "a.txt\nb.txt", gitIn(t, ws, "ls-tree", "-r", "--name-only", "HEAD"))
	require.FileExists(t, filepath.Join(ws, "a.txt"))
	require.FileExists(t, filepath.Join(ws, "b.txt"))

	// The downstream `git worktree add main` succeeds and checks out the seeded
	// content. Before the fix this failed with "'main' is already used by
	// worktree at '.../workspace'".
	wt := assertWorktreeAddOK(t, ws, "main")
	require.FileExists(t, filepath.Join(wt, "a.txt"))
	require.FileExists(t, filepath.Join(wt, "b.txt"))

	// A commit in the seeded clone must NOT silently delete the seeded content.
	// Before the fix the stale index staged every seeded file for deletion, so
	// `git commit -a` emptied the branch (ls-tree HEAD became empty); with a
	// clean tree the commit is a nothing-to-commit no-op and the tree is
	// unchanged either way.
	_ = gitRun(t, ws, "commit", "-q", "-a", "-m", "probe")
	require.Equal(t, "a.txt\nb.txt", gitIn(t, ws, "ls-tree", "-r", "--name-only", "HEAD"),
		"a commit in the seeded clone must not delete the seeded content")
}

// The non-trigger arm of the unborn-HEAD case: the seed brings a branch the
// clone's HEAD is NOT unborn on. The fetch leaves HEAD unborn, so the cleanup
// must NOT run `checkout --detach` — that fails with "You are on a branch yet
// to be born" — and the seeded branch must still be worktree-addable on its own.
func TestSeedFromBundleIntoUnbornHeadDifferentBranch(t *testing.T) {
	src := t.TempDir()
	gitIn(t, src, "init", "-q", "-b", "af/task")
	writeFile(t, src, "a.txt", "a")
	writeFile(t, src, "b.txt", "b")
	gitIn(t, src, "add", "a.txt", "b.txt")
	gitIn(t, src, "commit", "-q", "-m", "work")
	bundle := filepath.Join(t.TempDir(), "s.bundle")
	gitIn(t, src, "bundle", "create", bundle, "refs/heads/af/task")

	sessionDir := t.TempDir()
	ws := filepath.Join(sessionDir, "workspace")
	gitIn(t, sessionDir, "init", "-q", "-b", "main", ws) // HEAD unborn on main, NOT on af/task
	w := &sandboxWorkspace{shell: localShell{}, SessionDir: sessionDir, spec: ProvisionSpec{
		SeedBundlePath: bundle, SeedRefs: []string{"refs/heads/af/task"},
	}}
	require.NoError(t, w.seedFromBundle(time.Minute))

	// The seeded branch lands; HEAD stays unborn on main (the seed did not
	// bring main, so nothing born it).
	require.Equal(t, gitIn(t, src, "rev-parse", "af/task"), gitIn(t, ws, "rev-parse", "refs/heads/af/task"))
	gitErr(t, ws, "rev-parse", "-q", "--verify", "HEAD")
	require.Equal(t, "refs/heads/main", gitIn(t, ws, "symbolic-ref", "HEAD"))

	// The clone's tree is empty (nothing was checked out) and clean — the
	// pre-seed state the non-trigger case must preserve, which the conditional
	// cleanup must not disturb.
	assertCleanWorktree(t, ws)

	// The seeded branch is free for the downstream `git worktree add` on its
	// own branch.
	wt := assertWorktreeAddOK(t, ws, "af/task")
	require.FileExists(t, filepath.Join(wt, "a.txt"))
	require.FileExists(t, filepath.Join(wt, "b.txt"))
}

// =====================================================================
// #5571 W11: provision_cmd's "workspace_seed" — adopting the pre-seeded
// checkout a provisioned host already holds instead of cold-cloning origin.
//
// The adopt path is exercised against REAL repositories through localShell: a
// scripted remote could only restate the check/adopt scripts, while these
// prove the scripts do what they claim against live git state. Verdicts a
// test cannot stage without root (unwritable) or that name no git state are
// pinned at the verdict parser.
// =====================================================================

// seedRecordingShell runs each script in a real local sh like localShell and
// records it, so an adopt test can prove a refused seed was never fetched
// into.
type seedRecordingShell struct {
	localShell
	scripts []string
}

func (s *seedRecordingShell) Run(timeout time.Duration, script string, stdin io.Reader, combined bool) ([]byte, error) {
	s.scripts = append(s.scripts, script)
	return s.localShell.Run(timeout, script, stdin, combined)
}

// newSeedRepo builds a bare origin plus two clones: a "work" clone the test
// commits through, and the "seed" clone af will be asked to adopt — the
// checkout a provision_cmd record's workspace_seed names.
func newSeedRepo(t *testing.T) (origin, work, seed string) {
	t.Helper()
	root := t.TempDir()
	origin = filepath.Join(root, "origin.git")
	work = filepath.Join(root, "work")
	seed = filepath.Join(root, "seed")
	gitIn(t, root, "init", "--bare", "-b", "main", "origin.git")
	gitIn(t, root, "clone", "origin.git", "work")
	writeFile(t, work, "main.go", "package main\n")
	gitIn(t, work, "add", "main.go")
	gitIn(t, work, "commit", "-q", "-m", "initial")
	gitIn(t, work, "push", "-q", "origin", "main")
	gitIn(t, root, "clone", "origin.git", "seed")
	return origin, work, seed
}

// newSeedRepoWithSubmodule extends the fixture: a second bare repo becomes
// the "mysub" submodule, pushed through work and INITIALIZED in the seed —
// so $seed/.git/modules/mysub carries a real submodule config of its own.
func newSeedRepoWithSubmodule(t *testing.T) (origin, subOrigin, subWork, work, seed string) {
	t.Helper()
	origin, work, seed = newSeedRepo(t)
	root := filepath.Dir(origin)
	subOrigin = filepath.Join(root, "sub.git")
	subWork = filepath.Join(root, "subwork")
	gitIn(t, root, "init", "--bare", "-b", "main", "sub.git")
	gitIn(t, root, "clone", "sub.git", "subwork")
	writeFile(t, subWork, "sub.txt", "v1\n")
	gitIn(t, subWork, "add", "sub.txt")
	gitIn(t, subWork, "commit", "-q", "-m", "sub v1")
	gitIn(t, subWork, "push", "-q", "origin", "main")

	gitIn(t, work, "-c", "protocol.file.allow=always",
		"submodule", "add", subOrigin, "mysub")
	gitIn(t, work, "commit", "-q", "-m", "add mysub")
	gitIn(t, work, "push", "-q", "origin", "main")

	// Re-clone the seed so .gitmodules and the gitlink are part of it, then
	// initialize — this is the state an image built with submodules arrives
	// in.
	require.NoError(t, os.RemoveAll(seed))
	gitIn(t, root, "clone", "origin.git", "seed")
	gitIn(t, seed, "-c", "protocol.file.allow=always",
		"submodule", "update", "--init", "mysub")
	return origin, subOrigin, subWork, work, seed
}

func TestAdoptWorkspaceSeedCreatesSessionBranchAtOriginHead(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	originHead := gitIn(t, origin, "rev-parse", "refs/heads/main")

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second))

	assert.Equal(t, seed, w.seedPath)
	assert.Equal(t, seed, w.WorkspacePath(), "the adopted seed IS the workspace")
	assert.Equal(t, "siyer/w11-seed", gitIn(t, seed, "rev-parse", "--abbrev-ref", "HEAD"),
		"the session branch must be checked out in the seed")
	assert.Equal(t, originHead, gitIn(t, seed, "rev-parse", "HEAD"),
		"created at the default branch head, like the clone it replaces")
	assertCleanWorktree(t, seed)
}

// Build outputs are untracked files — node_modules, dist, the whole reason a
// snapshot seed is worth adopting. They must not count as dirt, and the adopt
// must leave them in place.
func TestAdoptWorkspaceSeedLeavesUntrackedOutputs(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	require.NoError(t, os.MkdirAll(filepath.Join(seed, "node_modules", "dep"), 0o755))
	writeFile(t, filepath.Join(seed, "node_modules", "dep"), "index.js", "// built\n")

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second))
	assert.FileExists(t, filepath.Join(seed, "node_modules", "dep", "index.js"),
		"untracked build outputs survive the adopt — they are what makes the seed worth keeping")
}

func TestAdoptWorkspaceSeedRestoresArchivedBranch(t *testing.T) {
	origin, work, seed := newSeedRepo(t)
	// The archived session branch: one commit past main, pushed to origin.
	gitIn(t, work, "checkout", "-q", "-b", "siyer/w11-archived")
	writeFile(t, work, "session.go", "package main\n")
	gitIn(t, work, "add", "session.go")
	gitIn(t, work, "commit", "-q", "-m", "session work")
	archivedTip := gitIn(t, work, "rev-parse", "HEAD")
	gitIn(t, work, "push", "-q", "origin", "siyer/w11-archived")

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-archived",
			RestoreBranch: "siyer/w11-archived",
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second))
	assert.Equal(t, "siyer/w11-archived", gitIn(t, seed, "rev-parse", "--abbrev-ref", "HEAD"),
		"restore must check out the archived branch, not the default head")
	assert.Equal(t, archivedTip, gitIn(t, seed, "rev-parse", "HEAD"))
	assert.FileExists(t, filepath.Join(seed, "session.go"))
}

// A seed can hold a local branch of the session's name that is strictly
// behind origin's tip (the snapshot predates a push). Adopting fast-forwards
// it rather than refusing or silently staying behind.
func TestAdoptWorkspaceSeedRestoreFastForwardsALaggingLocalBranch(t *testing.T) {
	origin, work, seed := newSeedRepo(t)
	gitIn(t, work, "checkout", "-q", "-b", "siyer/w11-archived")
	writeFile(t, work, "a.go", "package main\n")
	gitIn(t, work, "add", "a.go")
	gitIn(t, work, "commit", "-q", "-m", "first")
	first := gitIn(t, work, "rev-parse", "HEAD")
	gitIn(t, work, "push", "-q", "origin", "siyer/w11-archived")

	// The seed's local copy of the branch sits at the FIRST commit…
	gitIn(t, seed, "fetch", "-q", "origin")
	gitIn(t, seed, "branch", "siyer/w11-archived", first)

	// …while origin has since gained a second.
	writeFile(t, work, "b.go", "package main\n")
	gitIn(t, work, "add", "b.go")
	gitIn(t, work, "commit", "-q", "-m", "second")
	second := gitIn(t, work, "rev-parse", "HEAD")
	gitIn(t, work, "push", "-q", "origin", "siyer/w11-archived")

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-archived",
			RestoreBranch: "siyer/w11-archived",
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second))
	assert.Equal(t, second, gitIn(t, seed, "rev-parse", "HEAD"),
		"a strictly-behind local branch fast-forwards to origin's tip")
	assert.Equal(t, "siyer/w11-archived", gitIn(t, seed, "rev-parse", "--abbrev-ref", "HEAD"))
}

// The one refusal in the restore arm: a seed-side branch tip with commits
// origin lacks is work af cannot account for — never overwritten.
func TestAdoptWorkspaceSeedRestoreRefusesADivergedLocalBranch(t *testing.T) {
	origin, work, seed := newSeedRepo(t)
	gitIn(t, work, "checkout", "-q", "-b", "siyer/w11-archived")
	writeFile(t, work, "a.go", "package main\n")
	gitIn(t, work, "add", "a.go")
	gitIn(t, work, "commit", "-q", "-m", "archived")
	gitIn(t, work, "push", "-q", "origin", "siyer/w11-archived")

	// The seed's local branch carries a commit origin never saw.
	gitIn(t, seed, "fetch", "-q", "origin")
	gitIn(t, seed, "checkout", "-q", "-b", "siyer/w11-archived", "origin/siyer/w11-archived")
	writeFile(t, seed, "local.go", "package main\n")
	gitIn(t, seed, "add", "local.go")
	gitIn(t, seed, "commit", "-q", "-m", "unpushed")
	diverged := gitIn(t, seed, "rev-parse", "HEAD")

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-archived",
			RestoreBranch: "siyer/w11-archived",
		},
	}
	err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "has commits origin/siyer/w11-archived does not contain")
	assert.Equal(t, diverged, gitIn(t, seed, "rev-parse", "siyer/w11-archived"),
		"the diverged commit must survive the refusal untouched")
	assert.Empty(t, w.seedPath)
}

// A leftover local branch with the session's name makes the create-arm
// checkout fail loudly rather than attach to a different session's state.
func TestAdoptWorkspaceSeedCreateRefusesALeftoverBranch(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	gitIn(t, seed, "branch", "siyer/w11-seed")

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	require.Error(t, err)
	assert.Empty(t, w.seedPath, "a failed adopt must not report the seed adopted")
}

func TestAdoptWorkspaceSeedRefusesUncommittedChanges(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	before := gitIn(t, seed, "rev-parse", "HEAD")
	writeFile(t, seed, "main.go", "package main // touched\n")

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "uncommitted changes")
	var fb *seedFallbackError
	assert.True(t, errors.As(err, &fb),
		"a dirty seed is a legitimate-but-unusable state — the provisioner gets the clone")
	assert.Equal(t, before, gitIn(t, seed, "rev-parse", "HEAD"),
		"a declined seed is left exactly as found")
	assert.Empty(t, w.seedPath)
}

func TestAdoptWorkspaceSeedRefusesADifferentOrigin(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	// Repoint the seed at an unrelated remote: the check must compare origins,
	// not just find one.
	gitIn(t, seed, "remote", "set-url", "origin", "https://other.invalid/corp/widgets.git")

	shell := &seedRecordingShell{}
	w := &sandboxWorkspace{
		shell: shell,
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not this session's origin")
	for _, script := range shell.scripts {
		assert.NotContains(t, script, "gitc fetch",
			"a refused seed is never fetched into")
	}
	assert.Empty(t, w.seedPath)
}

// The check must refuse a path INSIDE a work tree — adopting it would switch
// the containing repository's branch while the workspace stayed rooted at the
// subdirectory, which is where the setup payload and hooks would then run.
func TestAdoptWorkspaceSeedRefusesASubdirectory(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	subdir := filepath.Join(seed, "pkg")
	require.NoError(t, os.MkdirAll(subdir, 0o755))

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: subdir,
			Branch:        "siyer/w11-seed",
		},
	}
	err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "checkout's root")
	assert.Contains(t, err.Error(), seed, "the refusal names the root the seed sat inside")
	assert.Empty(t, w.seedPath)
}

// A --single-branch seed's fetch config names only the snapshot branch, so a
// plain `git fetch origin` never materializes the archived session branch.
// The restore arm fetches it by explicit refspec instead.
func TestAdoptWorkspaceSeedRestoresIntoSingleBranchSeed(t *testing.T) {
	origin, work, seed := newSeedRepo(t)
	// Re-create the seed as a --single-branch clone: remote.origin.fetch then
	// names main only.
	require.NoError(t, os.RemoveAll(seed))
	gitIn(t, filepath.Dir(origin), "clone", "-q", "--single-branch", "origin.git", "seed")

	gitIn(t, work, "checkout", "-q", "-b", "siyer/w11-archived")
	writeFile(t, work, "session.go", "package main\n")
	gitIn(t, work, "add", "session.go")
	gitIn(t, work, "commit", "-q", "-m", "session work")
	archivedTip := gitIn(t, work, "rev-parse", "HEAD")
	gitIn(t, work, "push", "-q", "origin", "siyer/w11-archived")

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-archived",
			RestoreBranch: "siyer/w11-archived",
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second))
	assert.Equal(t, "siyer/w11-archived", gitIn(t, seed, "rev-parse", "--abbrev-ref", "HEAD"))
	assert.Equal(t, archivedTip, gitIn(t, seed, "rev-parse", "HEAD"),
		"the explicit refspec fetch must materialize a branch the single-branch config excludes")
}

// A --single-branch seed can also predate an upstream branch rename: its
// configured fetch refspec then names a branch origin no longer has, and a
// configured-refspec fetch dies on the dead ref before the branch af needs
// could be fetched. The adopt must fetch what it needs by explicit refspec
// first and treat the configured fetch as best effort — a fresh clone of the
// renamed remote succeeds, so the seed must too.
func TestAdoptWorkspaceSeedSurvivesARenamedDefaultBranch(t *testing.T) {
	origin, work, seed := newSeedRepo(t)
	// Re-create the seed as a --single-branch clone: remote.origin.fetch
	// names main only.
	require.NoError(t, os.RemoveAll(seed))
	gitIn(t, filepath.Dir(origin), "clone", "-q", "--single-branch", "origin.git", "seed")

	// Origin renames main to develop — the seed's configured ref now resolves
	// to nothing, so `git fetch origin` exits 128 on it.
	gitIn(t, work, "push", "-q", "origin", "main:develop")
	gitIn(t, origin, "update-ref", "-d", "refs/heads/main")
	gitIn(t, origin, "symbolic-ref", "HEAD", "refs/heads/develop")
	devTip := gitIn(t, work, "rev-parse", "main")

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second),
		"a seed whose configured refspec names a renamed-away branch is adopted anyway")
	assert.Equal(t, "siyer/w11-seed", gitIn(t, seed, "rev-parse", "--abbrev-ref", "HEAD"))
	assert.Equal(t, devTip, gitIn(t, seed, "rev-parse", "HEAD"),
		"the session branch is created from the remote's current default, not the dead ref")
}

// If origin is unreachable at adopt time, every remote-tracking ref in the
// seed is unverifiably stale — a create must refuse rather than quietly
// branch the session off the old snapshot commit, which is what a cold
// clone's clone-failure reports.
func TestAdoptWorkspaceSeedRefusesWhenOriginUnreachable(t *testing.T) {
	_, _, seed := newSeedRepo(t)
	// The seed verifies cleanly against its recorded URL, then the remote
	// vanishes before the adopt fetches.
	gone := filepath.Join(t.TempDir(), "missing.git")
	gitIn(t, seed, "remote", "set-url", "origin", gone)
	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      gone,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	require.Error(t, err, "an unreachable origin must not authorize adopting stale refs")
	assert.Contains(t, err.Error(), "cannot reach origin")
	assert.NotEqual(t, "siyer/w11-seed",
		gitIn(t, seed, "rev-parse", "--abbrev-ref", "HEAD"),
		"no session branch was created from the stale snapshot")
}

// A snapshot can carry a tag with the session branch's name. Unqualified revs
// resolve the tag first (refs/tags precedes refs/heads), so the restore arm's
// equality and ancestry checks must name refs/heads and refs/remotes
// explicitly — otherwise a divergent local tip reads as an ancestor of origin
// and the refusal that protects its unpushed commits never fires.
func TestAdoptWorkspaceSeedRestoreIsNotTagShadowed(t *testing.T) {
	origin, work, seed := newSeedRepo(t)
	gitIn(t, work, "checkout", "-q", "-b", "siyer/w11-archived")
	writeFile(t, work, "session.go", "package main\n")
	gitIn(t, work, "add", "session.go")
	gitIn(t, work, "commit", "-q", "-m", "session work")
	gitIn(t, work, "push", "-q", "origin", "siyer/w11-archived")

	// The shadow: a tag of the branch's own name at the shared ancestor, and
	// a local branch tip that carries a commit origin never saw.
	gitIn(t, seed, "tag", "siyer/w11-archived", "origin/main")
	gitIn(t, seed, "checkout", "-q", "-b", "siyer/w11-archived")
	writeFile(t, seed, "unpushed.go", "package seed\n")
	gitIn(t, seed, "add", "unpushed.go")
	gitIn(t, seed, "commit", "-q", "-m", "unpushed divergence")
	divergentTip := gitIn(t, seed, "rev-parse", "HEAD")

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-archived",
			RestoreBranch: "siyer/w11-archived",
		},
	}
	err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	require.Error(t, err,
		"a divergent local tip must refuse even when a same-named tag makes revs ambiguous")
	assert.Contains(t, err.Error(), "does not contain")
	assert.Equal(t, divergentTip, gitIn(t, seed, "rev-parse", "refs/heads/siyer/w11-archived"),
		"the divergent tip is left in place when the restore refuses")
}

// A seed-local tag named `origin/HEAD` (tags resolve ahead of remote-tracking
// refs in rev-parse) must not pick the create base: the script names
// refs/remotes/origin/* explicitly, so the session still branches off the tip
// the required fetch just wrote — never off whatever the snapshot tagged.
func TestAdoptWorkspaceSeedCreateIgnoresSeedLocalOriginHeadTag(t *testing.T) {
	origin, work, seed := newSeedRepo(t)
	// Move origin's default ahead of the commit the snapshot will tag.
	gitIn(t, work, "checkout", "-q", "main")
	writeFile(t, work, "newer.go", "package main\n")
	gitIn(t, work, "add", "newer.go")
	gitIn(t, work, "commit", "-q", "-m", "newer default")
	gitIn(t, work, "push", "-q", "origin", "main")
	newTip := gitIn(t, work, "rev-parse", "HEAD")
	// The shadow: a tag spelling the remote-tracking ref's name, at the OLD tip.
	gitIn(t, seed, "tag", "origin/HEAD", "HEAD")

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second))
	assert.Equal(t, newTip, gitIn(t, seed, "rev-parse", "HEAD"),
		"the session branch is created from the fetched default, not the shadowing tag")
}

// "/srv/x" and "/srv/x.git" are different repositories on a filesystem: a seed
// whose origin differs only by the .git suffix must not pass the origin check.
func TestAdoptWorkspaceSeedRefusesAGitSuffixOnlyMismatch(t *testing.T) {
	origin, _, seed := newSeedRepo(t)

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      strings.TrimSuffix(origin, ".git"),
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not this session's origin")
	assert.Empty(t, w.seedPath)
}

func TestAdoptWorkspaceSeedRefusesMissingAndRelativePaths(t *testing.T) {
	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      "/nonexistent/origin.git",
			WorkspaceSeed: "/nonexistent/seed",
			Branch:        "siyer/w11-seed",
		},
	}
	err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no longer exists")
	var fb *seedFallbackError
	assert.True(t, errors.As(err, &fb),
		"a seed the image rotated away gets the clone, not a failed provision")

	w.spec.WorkspaceSeed = "relative/seed"
	err = w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a clean absolute path")
}

// The seed path is handed to a remote shell that resolves it, so only the
// plainly clean absolute form is accepted: no "//" (implementation-defined
// in POSIX), no backslash, no "."/".."/empty segments, no trailing slash —
// nothing af would have normalized away before the host saw it.
func TestAdoptWorkspaceSeedRefusesUncleanPaths(t *testing.T) {
	for _, bad := range []string{
		"", "x", "/", "relative/seed", "//workspace/detail", "/\\workspace",
		"/workspace\\detail", "/workspace/../x", "/workspace/./x",
		"/x//y", "/workspace/detail/",
	} {
		shell := &seedRecordingShell{}
		w := &sandboxWorkspace{
			shell: shell,
			spec: ProvisionSpec{
				CloneURL:      "https://github.com/acme/widgets.git",
				WorkspaceSeed: bad,
				Branch:        "siyer/w11-seed",
			},
		}
		err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
		require.Error(t, err, "seed %q must be refused", bad)
		assert.Contains(t, err.Error(), "not a clean absolute path")
		assert.Empty(t, shell.scripts,
			"seed %q is refused before a single remote command runs", bad)
	}
}

// The verdicts a real host reports but a test cannot stage without root —
// unwritable, not a repo, a plain file, a work tree with no origin — are
// pinned at the parser so each refusal's message stays honest.
func TestWorkspaceSeedCheckVerdictRefusals(t *testing.T) {
	w := &sandboxWorkspace{spec: ProvisionSpec{CloneURL: "https://github.com/acme/widgets.git"}}
	cases := []struct {
		name     string
		verdict  string
		contains string
		fallback bool
	}{
		{"missing", "MISSING\n", "no longer exists", true},
		{"not a directory", "NOTDIR\n", "is not a directory", false},
		{"not a work tree", "NOTREPO\n", "is not a git working tree", false},
		{"not the root", "NOTROOT /srv/seed\n", "checkout's root", false},
		{"not the root, no root", "NOTROOT\n", "checkout's root", false},
		{"unwritable", "NOWRITE\n", "is not writable", false},
		{"leased, named", "LEASED siyer/other-session\n", "already adopted by the live session on branch \"siyer/other-session\"", true},
		{"leased, unnamed", "LEASED\n", "already adopted by a live session", true},
		{"no origin", "NOORIGIN\n", "no origin remote", true},
		{"dirty", "DIRTY\n", "uncommitted changes", true},
		{"linked worktree", "LINKED a linked worktree or redirected gitdir\n", "linked worktree", true},
		{"alternates", "ALTERNATES an objects/info/alternates\n", "objects/info/alternates", true},
		{"shallow", "SHALLOW a shallow clone\n", "shallow clone", true},
		{"mid-operation", "MIDOP a mid-operation state\n", "mid-operation", true},
		{"submodule", "SUBMODULE an initialized .git/modules tree\n", ".git/modules", true},
		{"embedded", "EMBEDDED an embedded checkout in the workspace\n", "embedded checkout", true},
		{"filtered", "FILTERED repo-configured filter drivers\n", "filter drivers", true},
		{"partial", "PARTIAL a partial clone\n", "partial clone", true},
		{"sparse", "SPARSE skip-worktree entries in the index\n", "skip-worktree", true},
		{"symref", "SYMREF a symbolic ref in the snapshot\n", "symbolic ref", true},
		{"garbled", "all your base\n", "was not understood", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := w.workspaceSeedCheckVerdict("/workspace/detail", tc.verdict)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.contains)
			assert.Contains(t, err.Error(), "/workspace/detail",
				"every refusal names the seed path it was asked about")
			var fb *seedFallbackError
			assert.Equal(t, tc.fallback, errors.As(err, &fb),
				"fallback semantics: only the clone-worthy states return seedFallbackError")
			if tc.fallback {
				assert.Contains(t, err.Error(), "falling back to a clean clone")
			}
		})
	}
}

// The origin comparison ignores the spellings that do not change which
// repository a URL names — and never treats an unclassifiable answer as a
// match.
func TestSameGitRemoteURL(t *testing.T) {
	for _, tc := range []struct {
		a, b  string
		equal bool
	}{
		{"https://github.com/acme/widgets.git", "git@github.com:acme/widgets.git", true},
		{"https://github.com/acme/widgets", "git@github.com:acme/widgets", true},
		{"ssh://git@github.com/acme/widgets.git", "https://github.com/acme/widgets", true},
		{"git@github.com:acme/widgets.git", "git@github.com:acme/widgets/", true},
		// The e2e shape: a record's file:// clone source vs the absolute path
		// `git clone` recorded as origin inside the container.
		{"file:///repo.git", "/repo.git", true},
		{"file:///srv/checkouts/widgets.git", "/srv/checkouts/widgets.git", true},
		{"file:///srv/checkouts/widgets/", "/srv/checkouts/widgets", true},
		// On a FILESYSTEM ".git" is not a cosmetic suffix: /srv/x and
		// /srv/x.git can be two repositories, so they must never match
		// (hosted-URL equivalence does not apply to paths).
		{"/srv/checkouts/widgets.git", "file:///srv/checkouts/widgets", false},
		{"/srv/checkouts/widgets", "/srv/checkouts/widgets.git", false},
		// Case-insensitive repository identities fold on the services that
		// document it — GitHub/GitLab/Bitbucket — spelling the same repo
		// "Org/Repo" two ways must not refuse a legitimate seed.
		{"https://github.com/ACME/Widgets.git", "git@github.com:acme/widgets.git", true},
		{"https://gitlab.com/Acme/Widgets.git", "git@gitlab.com:acme/widgets", true},
		{"git@bitbucket.org:ACME/widgets.git", "https://bitbucket.org/acme/widgets.git", true},
		// On a generic HTTP or SSH remote the path is a LITERAL filesystem
		// path: case and ".git" distinguish different repositories, and
		// folding them would authorize adopting the wrong checkout.
		{"https://git.internal/ORIGIN.git", "https://git.internal/origin.git", false},
		{"git@git.internal:ORG/repo.git", "git@git.internal:org/repo.git", false},
		{"git@git.internal:org/repo", "git@git.internal:org/repo.git", false},
		{"https://git.internal/org/repo", "https://git.internal/org/repo.git", false},
		// Host case still folds everywhere — DNS is case-insensitive — and
		// so does a trailing slash on the literal path.
		{"https://GIT.internal/org/repo.git", "https://git.internal/org/repo.git", true},
		{"git@GIT.internal:org/repo/", "git@git.internal:org/repo", true},
		// On a GENERIC ssh host, scp's home-relative and the absolute
		// spellings are DIFFERENT repositories server-side — upload-pack
		// 'repo.git' vs '/repo.git' — so they must never compare equal
		// (Codex #8262); on a hosted service the path is a slug and the
		// equivalence stays.
		{"git@git.internal:repo.git", "ssh://git@git.internal/repo.git", false},
		{"git@git.internal:/repo.git", "ssh://git@git.internal/repo.git", true},
		{"git@git.internal:repo.git", "git@git.internal:/repo.git", false},
		{"git@git.internal:repo.git", "https://git.internal/repo.git", false},
		{"git@github.com:acme/widgets.git", "ssh://git@github.com/acme/widgets.git", true},
		// The home spellings DO fold with each other: "~/x", "./x" and
		// scp's bare path all land in the caller's own home; "~u/x" is a
		// different user's home and keeps its qualifier. And the LOGIN
		// user is part of a relative path's identity — alice@h:r and
		// bob@h:r resolve under different homes (Codex #8262).
		{"git@git.internal:~/repo.git", "git@git.internal:repo.git", true},
		{"git@git.internal:./repo.git", "git@git.internal:repo.git", true},
		{"git@git.internal:repo.git", "ssh://git@git.internal/~/repo.git", true},
		{"git@git.internal:~ops/repo.git", "ssh://git@git.internal/~ops/repo.git", true},
		{"git@git.internal:~ops/repo.git", "git@git.internal:repo.git", false},
		{"alice@git.internal:repo.git", "bob@git.internal:repo.git", false},
		{"alice@git.internal:repo.git", "ssh://alice@git.internal/~/repo.git", true},
		{"alice@git.internal:repo.git", "ssh://bob@git.internal/~/repo.git", false},
		// "~u/x" overrides the connection user — it names u's home
		// whoever logs in, so it matches u's own bare scp path.
		{"alice@git.internal:~bob/repo.git", "bob@git.internal:repo.git", true},
		{"git@git.internal:repo.git", "ssh://git.internal/~/repo.git", false},
		{"git@github.com:acme/widgets.git", "git@gitlab.com:acme/widgets.git", false},
		{"https://github.com/acme/widgets.git", "https://github.com/acme/other.git", false},
		{"", "https://github.com/acme/widgets.git", false},
		{"", "", false},
	} {
		assert.Equal(t, tc.equal, sameGitRemoteURL(tc.a, tc.b), "%q vs %q", tc.a, tc.b)
	}
}

// seedPipeline drives provisionHost end to end with a scripted remote: every
// remote command is dispatched on its content, answered with the response its
// step's contract expects, and recorded so the test can assert which steps
// ran — or provably did not, since "no clone ran" is a property of the whole
// stream.
type seedPipeline struct {
	scripts      []string
	launchScript string
	token        string
}

// newSeedPipeline wires a hookProvisioner through the newHookSandboxProvisioner
// seam so provisionHost runs the REAL pipeline — prereqs, session dir,
// workspace, git identity, binary stage, runtime identity, agent-server
// launch, banner, tunnel — against this scriptable host.
func newSeedPipeline(t *testing.T, spec ProvisionSpec, verdict string) (*hookProvisioner, *seedPipeline) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)

	// A stand-in for the daemon's own af binary; the staged-binary check
	// answers with its real sha so the stream is skipped like a cache hit.
	afBin := filepath.Join(t.TempDir(), "af")
	require.NoError(t, os.WriteFile(afBin, []byte("fake-af-binary-for-tests"), 0o755))
	wantSHA, err := sha256File(afBin)
	require.NoError(t, err)
	prevSelf := sshSelfBinary
	sshSelfBinary = func() (string, error) { return afBin, nil }
	t.Cleanup(func() { sshSelfBinary = prevSelf })
	// verifyRemoteBinary gates on the daemon's own version string: pin it so a
	// version another test in the package left set cannot fail this provision.
	prevVersion := DaemonVersion()
	SetDaemonVersion("0.0.0-seedtest")
	t.Cleanup(func() { SetDaemonVersion(prevVersion) })

	pipe := &seedPipeline{}
	prev := newHookSandboxProvisioner
	newHookSandboxProvisioner = func(spec ProvisionSpec, sshCmd, afBin, program string) *sandboxProvisioner {
		sp := prev(spec, sshCmd, afBin, program)
		sp.runCommandFn = func(_ time.Duration, script string, stdin io.Reader, _ bool) ([]byte, error) {
			pipe.scripts = append(pipe.scripts, script)
			switch {
			case strings.HasPrefix(script, "if command -v git"):
				return []byte("git=ok\ntmux=tmux 3.4\ngh=ok\n"), nil
			case strings.Contains(script, "--is-inside-work-tree"):
				// The seed CHECK — the test's verdict is what the host
				// reports. Checked BEFORE pwd -P: the check script itself
				// runs `pwd -P` to prove the seed is at its repo root.
				return []byte(verdict), nil
			case strings.Contains(script, "gitc fetch"):
				// The seed ADOPT — checked BEFORE mktemp -d AND pwd -P:
				// the adopt's scrub allocates a mktemp -d dir and its
				// canonicalization probe uses `pwd -P` too, so neither
				// generic answer may claim it.
				return nil, nil
			case strings.Contains(script, "mktemp -d"):
				return []byte("/remote/session\n"), nil
			case strings.Contains(script, "pwd -P"):
				return []byte("/remote/session\n"), nil
			case strings.Contains(script, "credential.") && strings.Contains(script, "config --local"):
				return nil, nil
			case strings.Contains(script, "clone "):
				return nil, nil // a clone — recorded, asserted absent/present by the test
			case strings.Contains(script, "config --local user.email"):
				return nil, nil
			case strings.HasPrefix(script, "uname -s; uname -m"):
				// Answer with THIS host's platform so the pipeline stages
				// the daemon's own (fake) binary and its sha check reads as a
				// cache hit — a foreign answer sends it to fetch the fake
				// v0.0.0-seedtest release artifact, which 404s.
				uname := map[string]string{"linux": "Linux", "darwin": "Darwin"}[runtime.GOOS]
				mach := map[string]string{"amd64": "x86_64", "arm64": "arm64"}[runtime.GOARCH]
				return []byte(uname + "\n" + mach + "\n"), nil
			case strings.Contains(script, "sha256sum"):
				return []byte(wantSHA + "\n"), nil
			case strings.HasPrefix(script, "ln -sfn"):
				return nil, nil
			case strings.HasSuffix(strings.TrimSpace(script), " version"):
				return []byte("agent-factory version 0.0.0-seedtest\n"), nil
			case strings.Contains(script, "nohup"):
				// The agent-server launch. Checked BEFORE the file cases: the
				// same script sources af-identity.env and names the banner file
				// in its redirects, so it contains those markers too.
				pipe.launchScript = script
				return []byte("4242\n"), nil
			case strings.Contains(script, "af-server-token") || strings.Contains(script, "af-identity.env"):
				if stdin != nil {
					body, _ := io.ReadAll(stdin)
					if strings.Contains(script, "af-server-token") {
						pipe.token = strings.TrimSpace(string(body))
					}
				}
				return nil, nil
			case strings.Contains(script, "agent-server.json"):
				return []byte(fmt.Sprintf(
					`{"addr":"127.0.0.1:5001","token":%q,"title":"seed","version":"v0"}`+"\n%s\n",
					pipe.token, remoteProcAlive)), nil
			case strings.Contains(script, "AF_CAPACITY"):
				return []byte("AF_CAPACITY_OK\n"), nil
			default:
				// The failure-path reap: answer the remote challenge transformed.
				return []byte(strings.ToUpper(script)), nil
			}
		}
		sp.startTunnelFn = func(remoteAddr string) (*AgentServerEndpoint, error) {
			return &AgentServerEndpoint{URL: "http://127.0.0.1:1"}, nil
		}
		return sp
	}
	t.Cleanup(func() { newHookSandboxProvisioner = prev })

	record := `{"host":"10.0.0.7","host_key":"` + provisionKey + `"}`
	if spec.WorkspaceSeed != "" {
		record = `{"host":"10.0.0.7","host_key":"` + provisionKey + `","workspace_seed":"` + spec.WorkspaceSeed + `"}`
	}
	h := newHookState(t, "printf '%s' '"+record+"'\n", "")
	p := newHookProvisioner(h, t.Name())
	p.hooks.LaunchCmd = ""
	p.hooks.ProvisionCmd = h.launch
	p.spec = spec
	return p, pipe
}

func seedPipelineSpec() ProvisionSpec {
	return ProvisionSpec{
		Title:         "seeded-session",
		CloneURL:      "https://github.com/acme/widgets.git",
		Branch:        "siyer/w11-seed",
		WorkspaceSeed: "/workspace/detail",
	}
}

// scriptRunsAClone reports whether a provision script invokes `git clone` —
// looking only at command lines, so a shell comment or a quoted decline
// reason that mentions cloning (the probe and adopt scripts explain
// themselves in clone terms) cannot read as a clone.
func scriptRunsAClone(script string) bool {
	for _, line := range strings.Split(script, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			continue
		}
		if i := strings.Index(line, " #"); i >= 0 {
			line = line[:i]
		}
		if strings.Contains(line, "git ") && strings.Contains(line, " clone ") {
			return true
		}
	}
	return false
}

// The headline: a provision_cmd that names workspace_seed is adopted, and the
// clone that would otherwise run provably never does.
func TestHookProvisionAdoptsTheSeedAndNeverClones(t *testing.T) {
	p, pipe := newSeedPipeline(t, seedPipelineSpec(),
		// The seed's origin in ssh spelling — the same repo as the https
		// CloneURL after normalization, which is what allows the adopt.
		"OK git@github.com:acme/widgets.git\n")

	res, err := p.provisionHost()
	require.NoError(t, err)
	require.NotNil(t, res.Backend)

	var checked, adopted, cloned bool
	for _, script := range pipe.scripts {
		checked = checked || strings.Contains(script, "--is-inside-work-tree")
		adopted = adopted || strings.Contains(script, "gitc fetch")
		cloned = cloned || scriptRunsAClone(script)
	}
	assert.True(t, checked, "the seed must be verified on the host before adoption")
	assert.True(t, adopted, "the seed must be fetched and checked out in place")
	assert.False(t, cloned, "a named seed replaces the clone entirely")

	assert.Contains(t, pipe.launchScript, "--seed-worktree /workspace/detail",
		"the agent-server binds the seed as its worktree, not only as its repo")
	assert.Contains(t, pipe.launchScript, "--repo /workspace/detail",
		"WorkspacePath() reports the seed to every downstream step")
}

// Each refusal aborts the provision BEFORE the adopt — the host's checkout is
// never fetched into, and no clone stands in for it either.
func TestHookProvisionRefusesUnadoptableSeeds(t *testing.T) {
	for _, tc := range []struct {
		name        string
		verdict     string
		seed        string
		errContains string
	}{
		{"relative path", "", "workspace/detail", "not a clean absolute path"},
		{"not a directory", "NOTDIR\n", "/workspace/detail", "is not a directory"},
		{"not a work tree", "NOTREPO\n", "/workspace/detail", "is not a git working tree"},
		{"unwritable", "NOWRITE\n", "/workspace/detail", "is not writable"},
		{"origin mismatch", "OK git@gitlab.com:acme/widgets.git\n", "/workspace/detail", "not this session's origin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := seedPipelineSpec()
			spec.WorkspaceSeed = tc.seed
			p, pipe := newSeedPipeline(t, spec, tc.verdict)

			_, err := p.provisionHost()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.errContains)
			for _, script := range pipe.scripts {
				assert.NotContains(t, script, "gitc fetch",
					"a refused seed is never fetched into")
				assert.False(t, scriptRunsAClone(script),
					"a refused seed fails the provision — it is not silently replaced by a clone")
			}
		})
	}
}

// A seed is only an optimisation: any verdict naming state af cannot cheaply
// prove safe — the whole decline probe — or a legitimate-but-unusable answer
// (missing, dirty, no origin, another session's live lease) declines into the
// cold clone the record would have produced anyway: the provision succeeds,
// the adopt never runs, and the workspace is af's own clone.
func TestHookProvisionFallsBackToCloneOnADeclinedSeed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		verdict string
	}{
		{"submodule state", "SUBMODULE an initialized .git/modules tree\n"},
		{"sparse index", "SPARSE skip-worktree entries in the index (a sparse checkout)\n"},
		{"symbolic ref", "SYMREF a symbolic ref in the snapshot\n"},
		{"linked worktree", "LINKED a linked worktree or redirected gitdir\n"},
		{"alternates", "ALTERNATES an objects/info/alternates\n"},
		{"shallow clone", "SHALLOW a shallow clone\n"},
		{"mid-operation", "MIDOP a mid-operation state (merge, cherry-pick or rebase in progress)\n"},
		{"missing", "MISSING\n"},
		{"dirty", "DIRTY\n"},
		{"no origin", "NOORIGIN\n"},
		{"leased", "LEASED siyer/other\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, pipe := newSeedPipeline(t, seedPipelineSpec(), tc.verdict)

			res, err := p.provisionHost()
			require.NoError(t, err, "a declined seed falls back to the clone, not a failure")
			require.NotNil(t, res.Backend)

			var adopted, cloned bool
			for _, script := range pipe.scripts {
				adopted = adopted || strings.Contains(script, "gitc fetch")
				cloned = cloned || scriptRunsAClone(script)
			}
			assert.False(t, adopted, "a declined seed is never fetched into")
			assert.True(t, cloned, "the cold clone stands in for it")
			assert.Contains(t, pipe.launchScript, "--repo /remote/session/workspace",
				"the workspace is the clone, not the declined seed")
			assert.NotContains(t, pipe.launchScript, "--seed-worktree")
		})
	}
}

// A restore provision names the archived branch the checkpoint recorded; the
// adopt must fetch it and check it out in the seed.
func TestHookProvisionRestoreChecksOutTheArchivedBranchInTheSeed(t *testing.T) {
	spec := seedPipelineSpec()
	spec.Branch = "siyer/w11-archived"
	spec.RestoreBranch = "siyer/w11-archived"
	p, pipe := newSeedPipeline(t, spec, "OK git@github.com:acme/widgets.git\n")

	_, err := p.provisionHost()
	require.NoError(t, err)

	adopt := ""
	for _, script := range pipe.scripts {
		if strings.Contains(script, "gitc fetch") {
			adopt = script
		}
	}
	require.NotEmpty(t, adopt, "the adopt must run for a restore too")
	assert.Contains(t, adopt, "br='siyer/w11-archived'",
		"the archived branch is bound once, shell-quoted")
	assert.Contains(t, adopt, `"+refs/heads/$br:refs/remotes/origin/$br"`,
		"the restore arm verifies the archived ref exists on origin")
	assert.Contains(t, adopt, `gitc checkout -q -b "$br" "refs/remotes/origin/$br"`,
		"and checks the archived branch out in the seed")
	assert.Contains(t, adopt, "--no-recurse-submodules",
		"no af git call during adoption ever recurses into submodules")
	assert.Contains(t, adopt, "rev_submod_why",
		"a submodule-bearing fetched revision declines into the clone fallback")
}

// Without workspace_seed the record is today's record: the pipeline cold-clones
// into the session dir exactly as before.
func TestHookProvisionWithoutSeedClonesAsBefore(t *testing.T) {
	spec := seedPipelineSpec()
	spec.WorkspaceSeed = ""
	p, pipe := newSeedPipeline(t, spec, "")

	_, err := p.provisionHost()
	require.NoError(t, err)

	var cloned, checked bool
	for _, script := range pipe.scripts {
		cloned = cloned || scriptRunsAClone(script)
		checked = checked || strings.Contains(script, "--is-inside-work-tree")
	}
	assert.True(t, cloned, "absent workspace_seed keeps the cold clone")
	assert.False(t, checked)
	assert.Contains(t, pipe.launchScript, "--repo /remote/session/workspace")
	assert.NotContains(t, pipe.launchScript, "--seed-worktree")
}

// The hook lane's cleanup record must persist the DERIVED seed lease branch —
// not the raw `seedLeaseBranch` field, which is only ever assigned at restore.
// #8264 regressed this by storing the raw field, so every live hook provision
// that adopted a seed persisted `seed_lease_branch: ""` (dropped by omitempty);
// after a daemon restart the rebuilt release guard compared the on-disk lease
// against ” and could never remove it, leaving the seed declining every later
// session handed the same workspace_seed on a persistent host — defeating the
// adoption the lease exists to protect.
//
// Mirrors TestSandboxReapScriptReleasesOnlyAClaimedSeedLease's restore-record
// case, but driven end to end through the REAL hook provision path: it runs
// provisionHost, asserts the persisted record carries the derived branch,
// round-trips the cleanup record through JSON (where omitempty dropped the
// empty branch under the bug), restores a teardown-only provisioner from the
// serialized form, and proves its release script actually removes the on-disk
// lease the adopt wrote.
func TestHookProvisionPersistsDerivedSeedLeaseBranchForRestartReap(t *testing.T) {
	// A real git repo at the seed path: the restore's release fragment runs
	// `git -C <seed> rev-parse --absolute-git-dir` against it, so the path must
	// resolve. newSeedPipeline stubs the provision's remote steps, so this repo
	// is NOT mutated by provisionHost — only the restored release fragment at
	// the end touches it.
	_, _, seed := newSeedRepo(t)
	spec := seedPipelineSpec()
	spec.WorkspaceSeed = seed
	p, _ := newSeedPipeline(t, spec, "OK git@github.com:acme/widgets.git\n")

	res, err := p.provisionHost()
	require.NoError(t, err)
	require.NotNil(t, res.Backend)

	hb, ok := res.Backend.(*HookBackend)
	require.True(t, ok, "a provision_cmd session records as a HookBackend")
	require.NotNil(t, hb.sandbox, "the inner sandboxProvisioner is retained for teardown")
	require.True(t, hb.sandbox.seedLeaseHeld,
		"the OK verdict adopts the seed and claims the lease")

	// THE regression assertion: the record carries the DERIVED branch (what
	// seedLeaseBranchOf() returns from spec.Branch), not the empty in-memory
	// field the live provision leaves — matching the sandbox lane's
	// p.seedLeaseBranchOf() persistence in backend_sandbox.go.
	assert.Equal(t, "siyer/w11-seed", hb.cleanup.SeedLeaseBranch,
		"the hook lane must persist the derived branch so a restart can rebuild the release guard")
	assert.Equal(t, seed, hb.cleanup.WorkspaceSeed)
	assert.True(t, hb.cleanup.SeedLeaseHeld)

	// Simulate a daemon restart: marshal the cleanup record and reload it. This
	// is the round-trip omitempty used to drop the empty branch under the bug,
	// so it is the load-bearing serialization, not a restatement.
	data := hb.runtimeCleanupData()
	require.NotNil(t, data, "a seeded hook provision persists a cleanup handle")
	raw, err := json.Marshal(data)
	require.NoError(t, err)
	var roundTripped RuntimeCleanupData
	require.NoError(t, json.Unmarshal(raw, &roundTripped))
	assert.Equal(t, "siyer/w11-seed", roundTripped.Hook.SeedLeaseBranch,
		"the serialized record carries the branch; omitempty no longer drops it")

	// Rebuild a teardown-only backend exactly as a restarted daemon does.
	backend, _, err := restoreRuntimeCleanup(spec.Title, "remote", &roundTripped)
	require.NoError(t, err)
	restored, ok := backend.(*HookBackend)
	require.True(t, ok)
	require.NotNil(t, restored.sandbox, "the restored backend retains the inner provisioner")
	// The restored spec has NO Branch/RestoreBranch (the rebuild carries only
	// identity fields), so the branch must come from the persisted record. With
	// the bug this returned "" — the exact empty the release guard compared
	// against and could never satisfy.
	assert.Equal(t, "siyer/w11-seed", restored.sandbox.seedLeaseBranchOf(),
		"the restored provisioner re-derives the branch the lease names from the persisted record")

	// Plant the on-disk lease the adopt wrote on the provisioned host, content
	// exactly as the adopt's `printf '%s\n' <branch>` leaves it. The release
	// guard must content-match THIS session's branch and remove it — the
	// end-to-end behavior the empty-branch regression broke.
	gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
	lease := filepath.Join(gd, git.SeedLeaseFileName)
	require.NoError(t, os.WriteFile(lease, []byte("siyer/w11-seed\n"), 0o644))

	script := restored.sandbox.seedLeaseReleaseScript()
	require.NotEmpty(t, script, "a held lease and a seed path produce a release fragment")
	// The fragment starts with `;` — it is designed to follow the reap's rm of
	// the session dir (see backend_sandbox_reap.go's removeAndConfirm), so a
	// leading `true` stands in for the command that precedes it in production.
	out, runErr := exec.Command("sh", "-c", "true "+script).CombinedOutput()
	require.NoError(t, runErr, "release script exited non-zero: %s", out)
	assert.NoFileExists(t, lease,
		"the restored release guard matches the lease to this session's branch and removes it — "+
			"the seed is free for the next session handed this workspace_seed")
}
