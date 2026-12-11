package git

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seededCheckoutForTest builds a repo whose own checkout sits on branch — the
// shape a provisioner's seed has when the agent-server binds it. The lease and
// untracked baseline the daemon-side adopt writes live in the git dir, which
// `git rev-parse --absolute-git-dir` names.
func seededCheckoutForTest(t *testing.T, branch string) (repo string, gw *GitWorktree) {
	t.Helper()
	sandboxHome(t)
	repo = createGitRepo(t)
	runGit(t, repo, "config", "user.email", "af@agent-factory.local")
	runGit(t, repo, "config", "user.name", "Agent Factory")
	runGit(t, repo, "commit", "--allow-empty", "-m", "init")
	runGit(t, repo, "checkout", "-b", branch)
	var err error
	gw, err = NewGitWorktreeSeeded(repo, "sess", branch)
	require.NoError(t, err)
	return repo, gw
}

func seedGitDir(t *testing.T, repo string) string {
	t.Helper()
	return strings.TrimSpace(runGitOut(t, repo, "rev-parse", "--absolute-git-dir"))
}

// NewGitWorktreeSeeded binds by contract: the daemon checked the session's
// branch out before launch. A seed whose HEAD moved — a second adoption, or
// anything host-side — must refuse at bind time, the same proof the restart
// re-bind demands (adopt_worktree.go); otherwise setup hooks and the agent
// run on the wrong branch and archive --push publishes it under this
// branch's name (#5571 W11 review P2-3).
func TestNewGitWorktreeSeededRequiresSessionBranch(t *testing.T) {
	sandboxHome(t)
	repo := createGitRepo(t)
	runGit(t, repo, "config", "user.email", "af@agent-factory.local")
	runGit(t, repo, "config", "user.name", "Agent Factory")
	runGit(t, repo, "commit", "--allow-empty", "-m", "init")
	runGit(t, repo, "checkout", "-b", "other/branch")

	gw, err := NewGitWorktreeSeeded(repo, "sess", "sess/branch")
	require.Error(t, err)
	assert.Nil(t, gw)
	assert.Contains(t, err.Error(), "on branch \"other/branch\", not this session's \"sess/branch\"")

	// The matching branch binds fine — the positive arm is exercised by every
	// other test in this file via seededCheckoutForTest.
	gw, err = NewGitWorktreeSeeded(repo, "sess", "other/branch")
	require.NoError(t, err)
	require.NotNil(t, gw)
}

// The seeded cleanup is a LEAVE: checkout, branch and files belong to the
// provisioner's snapshot, so cleanup must remove nothing — but it DOES
// release this session's adoption lease so the snapshot can serve a later
// session (#5571 W11 review P2-1/P3-10).
func TestSeededWorkspaceCleanupLeavesEverythingAndReleasesLease(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/seeded")
	gd := seedGitDir(t, repo)
	lease := filepath.Join(gd, SeedLeaseFileName)
	require.NoError(t, os.WriteFile(lease, []byte("sess/seeded\n"), 0o644))
	// An untracked output and a tracked file both survive cleanup.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "built.o"), []byte("obj"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "src.txt"), []byte("src"), 0o644))
	runGit(t, repo, "add", "src.txt")
	runGit(t, repo, "commit", "-m", "tracked")

	state, err := gw.Cleanup()
	require.NoError(t, err)
	assert.Equal(t, CleanupSettled, state)
	assert.DirExists(t, repo, "the seed's checkout is the provisioner's — never removed")
	assert.FileExists(t, filepath.Join(repo, "built.o"), "untracked outputs stay")
	assert.FileExists(t, filepath.Join(repo, "src.txt"))
	assert.Equal(t, "sess/seeded", strings.TrimSpace(runGitOut(t, repo, "branch", "--show-current")),
		"the session's branch stays checked out for the snapshot's owner")
	assert.NoFileExists(t, lease, "cleanup released this session's lease")

	// A lease naming a DIFFERENT branch is never released under it — the
	// owner could still be live.
	require.NoError(t, os.WriteFile(lease, []byte("other/session\n"), 0o644))
	state, err = gw.Cleanup()
	require.NoError(t, err)
	assert.Equal(t, CleanupSettled, state)
	assert.FileExists(t, lease, "another session's lease is left alone")
}

// SnapshotAndPushBranch's `add -A` would publish the image's baked outputs —
// anything untracked at adoption that .gitignore never covered — onto the
// session branch on origin. The adopt records that untracked set; archive
// unstages it before committing (#5571 W11 review P3-6).
func TestSnapshotAndPushBranchSeededExcludesBaseline(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/archived")
	gd := seedGitDir(t, repo)

	// The image's baked outputs — untracked at adoption — plus one session-made
	// file that SHOULD be snapshotted.
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "node_modules", "dep"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "node_modules", "dep", "index.js"), []byte("// built\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "baked.js"), []byte("// image\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedBaselineName),
		[]byte("baked.js\x00node_modules/dep/index.js\x00"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "session.go"), []byte("package main\n"), 0o644))

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, repo, "clone", "--bare", "--quiet", repo, bare)
	runGit(t, repo, "remote", "add", "origin", bare)

	got, err := gw.SnapshotAndPushBranch()
	require.NoError(t, err)
	assert.Equal(t, "sess/archived", got)

	pushed := strings.TrimSpace(runGitOut(t, bare, "rev-parse", "refs/heads/sess/archived"))
	tree := runGitOut(t, bare, "ls-tree", "-r", "--name-only", pushed)
	assert.Contains(t, tree, "session.go", "session-made work is snapshotted")
	assert.NotContains(t, tree, "baked.js", "the image's outputs are never published")
	assert.NotContains(t, tree, "index.js", "the image's outputs are never published")
	assert.Equal(t, archiveSnapshotMessage,
		strings.TrimSpace(runGitOut(t, repo, "log", "-1", "--format=%s")),
		"the snapshot commit still carries its label")
	// The baseline files stay in place — excluded, not removed.
	assert.FileExists(t, filepath.Join(repo, "baked.js"))
	assert.FileExists(t, filepath.Join(repo, "node_modules", "dep", "index.js"))
}

// An EMPTY baseline file is not "unstage nothing": feeding it to
// `reset --pathspec-from-file` behaves like a bare `git reset` and unstages
// EVERYTHING add -A staged — the archive would silently push bare HEAD with
// no snapshot. An empty baseline must skip the reset entirely.
func TestSnapshotAndPushBranchSeededEmptyBaseline(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/emptybase")
	gd := seedGitDir(t, repo)
	// The adopt writes an empty file when nothing was untracked at adoption.
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedBaselineName), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "session.go"), []byte("package main\n"), 0o644))

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, repo, "clone", "--bare", "--quiet", repo, bare)
	runGit(t, repo, "remote", "add", "origin", bare)

	got, err := gw.SnapshotAndPushBranch()
	require.NoError(t, err)
	pushed := strings.TrimSpace(runGitOut(t, bare, "rev-parse", "refs/heads/"+got))
	tree := runGitOut(t, bare, "ls-tree", "-r", "--name-only", pushed)
	assert.Contains(t, tree, "session.go",
		"an empty baseline must NOT unstage the session's work — the snapshot commit carries it")
}

// Baseline entries are FILENAMES, not pathspecs: `baked[1].txt` recorded at
// adoption must not glob-match a session-created `baked1.txt` — otherwise the
// reset unstages work that was never the image's and the snapshot commit
// silently drops it. The exclusion runs under GIT_LITERAL_PATHSPECS.
func TestSnapshotAndPushBranchSeededBaselineIsLiteralNotGlob(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/literal")
	gd := seedGitDir(t, repo)
	require.NoError(t, os.WriteFile(filepath.Join(repo, "baked[1].txt"), []byte("// image\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedBaselineName),
		[]byte("baked[1].txt\x00"), 0o600))
	// The session's own file — a glob reading of the baseline entry would
	// match it too.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "baked1.txt"), []byte("session work\n"), 0o644))

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, repo, "clone", "--bare", "--quiet", repo, bare)
	runGit(t, repo, "remote", "add", "origin", bare)

	got, err := gw.SnapshotAndPushBranch()
	require.NoError(t, err)
	pushed := strings.TrimSpace(runGitOut(t, bare, "rev-parse", "refs/heads/"+got))
	tree := runGitOut(t, bare, "ls-tree", "-r", "--name-only", pushed)
	assert.Contains(t, tree, "baked1.txt",
		"a session file whose name the baseline entry merely glob-matches must be snapshotted")
	assert.NotContains(t, tree, "baked[1].txt", "the baked file itself is still excluded")
	assert.Equal(t, archiveSnapshotMessage,
		strings.TrimSpace(runGitOut(t, repo, "log", "-1", "--format=%s")))
}

// The baseline is content-aware (delta P2.3): a path whose bytes still hash
// to the recorded image value is a baked output and unstages, but a session
// EDIT to an image-shipped file is work — it stays staged and is snapshotted.
// A baseline path the session deleted stays staged too: biasing toward
// archiving beats losing work on an uncertain answer.
func TestSnapshotAndPushBranchSeededBaselineContentAware(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/contentaware")
	gd := seedGitDir(t, repo)

	require.NoError(t, os.WriteFile(filepath.Join(repo, "untouched.js"), []byte("// image\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "edited.js"), []byte("// image\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "removed.js"), []byte("// image\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedBaselineName),
		[]byte("untouched.js\x00edited.js\x00removed.js\x00"), 0o600))
	hashes := ""
	for _, p := range []string{"untouched.js", "edited.js", "removed.js"} {
		hashes += "644:" + strings.TrimSpace(runGitOut(t, repo, "hash-object", "--no-filters", p)) + "\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedHashesName), []byte(hashes), 0o600))

	// The session edits one baseline file and deletes another.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "edited.js"), []byte("// session edit\n"), 0o644))
	require.NoError(t, os.Remove(filepath.Join(repo, "removed.js")))

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, repo, "clone", "--bare", "--quiet", repo, bare)
	runGit(t, repo, "remote", "add", "origin", bare)

	got, err := gw.SnapshotAndPushBranch()
	require.NoError(t, err)
	pushed := strings.TrimSpace(runGitOut(t, bare, "rev-parse", "refs/heads/"+got))
	tree := runGitOut(t, bare, "ls-tree", "-r", "--name-only", pushed)
	assert.NotContains(t, tree, "untouched.js", "content-identical to the image: still a baked output")
	assert.Contains(t, tree, "edited.js",
		"a session edit to an image file is work — it must be snapshotted")
	assert.NotContains(t, tree, "removed.js",
		"an unhashable baseline path stays staged — a no-op for a deleted file, and it must not break the batch's other paths")
	assert.Equal(t, "// session edit",
		strings.TrimSpace(runGitOut(t, bare, "show", pushed+":edited.js")),
		"the pushed file carries the session's content, not the image's")
	assert.Equal(t, archiveSnapshotMessage,
		strings.TrimSpace(runGitOut(t, repo, "log", "-1", "--format=%s")))
}

// A symlink's baseline identity is its literal TARGET, not the content the
// link resolves to (Codex #8262): hash-object follows the link, so a session
// retarget to a different file with identical bytes would falsely compare
// unchanged and the new link would be unstaged — silently dropping session
// work. The retargeted link must stay staged and publish.
func TestSnapshotAndPushBranchSeededBaselineSymlinkIdentity(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/linkid")
	gd := seedGitDir(t, repo)

	require.NoError(t, os.WriteFile(filepath.Join(repo, "one.cfg"), []byte("same\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "two.cfg"), []byte("same\n"), 0o644))
	require.NoError(t, os.Symlink("one.cfg", filepath.Join(repo, "active")))
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedBaselineName),
		[]byte("active\x00one.cfg\x00two.cfg\x00"), 0o600))
	fileHash := func(p string) string {
		return "644:" + strings.TrimSpace(runGitOut(t, repo, "hash-object", "--no-filters", p))
	}
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedHashesName),
		[]byte("link:"+hex.EncodeToString([]byte("one.cfg"))+"\n"+fileHash("one.cfg")+"\n"+fileHash("two.cfg")+"\n"), 0o600))

	// The session retargets the link — identical target bytes, different entry.
	require.NoError(t, os.Remove(filepath.Join(repo, "active")))
	require.NoError(t, os.Symlink("two.cfg", filepath.Join(repo, "active")))

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, repo, "clone", "--bare", "--quiet", repo, bare)
	runGit(t, repo, "remote", "add", "origin", bare)

	got, err := gw.SnapshotAndPushBranch()
	require.NoError(t, err)
	pushed := strings.TrimSpace(runGitOut(t, bare, "rev-parse", "refs/heads/"+got))
	tree := runGitOut(t, bare, "ls-tree", "-r", "--name-only", pushed)
	assert.Contains(t, tree, "active",
		"a retargeted symlink is session work — it must not unstage as unchanged")
	assert.Equal(t, "two.cfg",
		strings.TrimSpace(runGitOut(t, bare, "show", pushed+":active")),
		"the pushed link carries the session's new target")
	assert.NotContains(t, tree, "one.cfg")
	assert.NotContains(t, tree, "two.cfg",
		"content-identical baked files still unstage via their own entries")
}

// The comparison hashes raw bytes (--no-filters): a session that adds a
// .gitattributes eol rule must not make identical bytes hash differently —
// a filtered comparison would "change" the hash and publish the baked file.
func TestSnapshotAndPushBranchSeededBaselineIgnoresAttributes(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/attrs")
	gd := seedGitDir(t, repo)

	require.NoError(t, os.WriteFile(filepath.Join(repo, "image.env"), []byte("TOKEN=baked\r\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedBaselineName), []byte("image.env\x00"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedHashesName),
		[]byte("644:"+strings.TrimSpace(runGitOut(t, repo, "hash-object", "--no-filters", "image.env"))+"\n"), 0o600))

	// The session adds an attribute rule that would change a FILTERED hash of
	// the identical bytes.
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.env text eol=lf\n"), 0o644))

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, repo, "clone", "--bare", "--quiet", repo, bare)
	runGit(t, repo, "remote", "add", "origin", bare)

	got, err := gw.SnapshotAndPushBranch()
	require.NoError(t, err)
	pushed := strings.TrimSpace(runGitOut(t, bare, "rev-parse", "refs/heads/"+got))
	tree := runGitOut(t, bare, "ls-tree", "-r", "--name-only", pushed)
	assert.NotContains(t, tree, "image.env",
		"identical bytes stay excluded — attributes must not change the comparison")
	assert.Contains(t, tree, ".gitattributes", "the session's own change still publishes")
}

// A session chmod on an image file is work too (Codex #8262): git records
// the owner-exec bit (100755 vs 100644), so a mode-only change must compare
// different and stay staged — unstaging it would silently drop the change
// when the sandbox is reaped.
func TestSnapshotAndPushBranchSeededBaselineExecBit(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/execbit")
	gd := seedGitDir(t, repo)

	require.NoError(t, os.WriteFile(filepath.Join(repo, "image.sh"), []byte("#!/bin/sh\ntrue\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedBaselineName), []byte("image.sh\x00"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedHashesName),
		[]byte("644:"+strings.TrimSpace(runGitOut(t, repo, "hash-object", "--no-filters", "image.sh"))+"\n"), 0o600))

	// Identical bytes, but the session makes it executable.
	require.NoError(t, os.Chmod(filepath.Join(repo, "image.sh"), 0o755))

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, repo, "clone", "--bare", "--quiet", repo, bare)
	runGit(t, repo, "remote", "add", "origin", bare)

	got, err := gw.SnapshotAndPushBranch()
	require.NoError(t, err)
	pushed := strings.TrimSpace(runGitOut(t, bare, "rev-parse", "refs/heads/"+got))
	assert.Contains(t, runGitOut(t, bare, "ls-tree", pushed, "image.sh"), "100755",
		"the mode change is session work — it publishes as 100755, not dropped as unchanged image content")
}

// A manifest shorter than its baseline (a truncated or partial write) must
// not panic the comparison and must not unstage what it cannot vouch for:
// the covered path still unstages, and every path beyond the manifest's
// reach stays staged as uncertain work.
func TestSnapshotAndPushBranchSeededBaselineTruncatedManifest(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/truncmanifest")
	gd := seedGitDir(t, repo)

	require.NoError(t, os.WriteFile(filepath.Join(repo, "covered.js"), []byte("// image\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "beyond.js"), []byte("// image\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedBaselineName),
		[]byte("covered.js\x00beyond.js\x00"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedHashesName),
		[]byte("644:"+strings.TrimSpace(runGitOut(t, repo, "hash-object", "--no-filters", "covered.js"))+"\n"), 0o600))

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, repo, "clone", "--bare", "--quiet", repo, bare)
	runGit(t, repo, "remote", "add", "origin", bare)

	got, err := gw.SnapshotAndPushBranch()
	require.NoError(t, err)
	pushed := strings.TrimSpace(runGitOut(t, bare, "rev-parse", "refs/heads/"+got))
	tree := runGitOut(t, bare, "ls-tree", "-r", "--name-only", pushed)
	assert.NotContains(t, tree, "covered.js",
		"the path the manifest vouches for still unstages")
	assert.Contains(t, tree, "beyond.js",
		"a path beyond the manifest's reach stays staged — uncertain work is archived, not dropped")
}

// A baseline with no sibling hash manifest is a pre-P2.3 adoption: every
// recorded path unstages exactly as before.
func TestSnapshotAndPushBranchSeededBaselineNoHashManifest(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/nomanifest")
	gd := seedGitDir(t, repo)
	require.NoError(t, os.WriteFile(filepath.Join(repo, "baked.js"), []byte("// image\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedBaselineName), []byte("baked.js\x00"), 0o600))
	// The session edits the image file — with no manifest there is nothing to
	// compare against, so the old all-or-nothing unstage stands.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "baked.js"), []byte("// session edit\n"), 0o644))

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, repo, "clone", "--bare", "--quiet", repo, bare)
	runGit(t, repo, "remote", "add", "origin", bare)

	got, err := gw.SnapshotAndPushBranch()
	require.NoError(t, err)
	pushed := strings.TrimSpace(runGitOut(t, bare, "rev-parse", "refs/heads/"+got))
	tree := runGitOut(t, bare, "ls-tree", "-r", "--name-only", pushed)
	assert.NotContains(t, tree, "baked.js",
		"a pre-manifest baseline unstages every recorded path — the old behavior")
}

// A seed's image can carry ignore rules af never wrote (delta P2.1): a
// session file that merely MATCHES the image's .gitignore is invisible to a
// plain status probe and to `add -A` — it must still reach the snapshot.
func TestSnapshotAndPushBranchSeededStagesIgnoredSessionFiles(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/ignored")
	gd := seedGitDir(t, repo)

	// The image ships a .gitignore covering dist/, and a baked dist output —
	// recorded in the baseline so the image's own file still unstages.
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("dist/\n"), 0o644))
	runGit(t, repo, "add", ".gitignore")
	runGit(t, repo, "commit", "-q", "-m", "image gitignore")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "dist"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "dist", "image.js"), []byte("// baked\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedBaselineName), []byte("dist/image.js\x00"), 0o600))

	// The session writes its own file under the ignored dir.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "dist", "app.js"), []byte("// session\n"), 0o644))

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, repo, "clone", "--bare", "--quiet", repo, bare)
	runGit(t, repo, "remote", "add", "origin", bare)

	got, err := gw.SnapshotAndPushBranch()
	require.NoError(t, err)
	pushed := strings.TrimSpace(runGitOut(t, bare, "rev-parse", "refs/heads/"+got))
	tree := runGitOut(t, bare, "ls-tree", "-r", "--name-only", pushed)
	assert.Contains(t, tree, "dist/app.js",
		"session work must not hide behind an image ignore rule")
	assert.NotContains(t, tree, "dist/image.js",
		"the image's own ignored output still unstages via the baseline")
}

// When every dirty path was already untracked at adoption, nothing remains
// staged after the baseline exclusion — the push must still carry the
// committed HEAD rather than fail on a nothing-to-commit snapshot.
func TestSnapshotAndPushBranchSeededBaselineOnlyDirt(t *testing.T) {
	repo, gw := seededCheckoutForTest(t, "sess/clean")
	gd := seedGitDir(t, repo)
	require.NoError(t, os.WriteFile(filepath.Join(repo, "baked.js"), []byte("// image\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(gd, SeedUntrackedBaselineName), []byte("baked.js\x00"), 0o600))

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, repo, "clone", "--bare", "--quiet", repo, bare)
	runGit(t, repo, "remote", "add", "origin", bare)

	head := strings.TrimSpace(runGitOut(t, repo, "rev-parse", "HEAD"))
	got, err := gw.SnapshotAndPushBranch()
	require.NoError(t, err)
	assert.Equal(t, "sess/clean", got)
	assert.Equal(t, head, strings.TrimSpace(runGitOut(t, bare, "rev-parse", "refs/heads/sess/clean")),
		"no snapshot commit was needed — the pushed tip is the session's HEAD")
}
