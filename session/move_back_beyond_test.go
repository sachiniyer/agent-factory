package session

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// fakeNetworkOrigin is where a fixture's origin points once cloned: a network
// URL nothing fetches from, so that what its tracking refs hold counts as
// pushed. A test that needs them current fetches from the path by hand.
const fakeNetworkOrigin = "https://git.example.invalid/origin.git"

// sandboxRepoFixture lays a repository out as a sandbox does: origin (a
// network URL), its clone (the default branch checked out in the clone's own
// directory), and the session's checkout as a linked worktree on af/s, holding
// a commit, an untracked and an ignored file of its own, which the move carries
// or discards.
//
// Its root is canonical (#8825): git reports a worktree by its resolved path,
// so on macOS, where t.TempDir is under the /var symlink, an expectation built
// from the uncanonical spelling would never match. The subtest that names the
// checkout through a symlink is what holds the product to resolving it.
func sandboxRepoFixture(t *testing.T) (clone, checkout string) {
	t.Helper()
	d := canonicalTempDir(t)
	origin := filepath.Join(d, "origin.git")
	gitIn(t, d, "init", "-q", "--bare", "-b", "main", origin)
	seed := filepath.Join(d, "seed")
	gitIn(t, d, "init", "-q", "-b", "main", seed)
	require.NoError(t, os.WriteFile(filepath.Join(seed, ".gitignore"), []byte("*.log\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(seed, "a.txt"), []byte("a"), 0o644))
	gitIn(t, seed, "add", "-A")
	gitIn(t, seed, "commit", "-q", "-m", "init")
	gitIn(t, seed, "push", "-q", origin, "main")
	clone = filepath.Join(d, "workspace")
	gitIn(t, d, "clone", "-q", origin, clone)
	gitIn(t, clone, "remote", "set-url", "origin", fakeNetworkOrigin)
	checkout = filepath.Join(d, "wt")
	gitIn(t, clone, "worktree", "add", "-q", "-b", "af/s", checkout)
	require.NoError(t, os.WriteFile(filepath.Join(checkout, "work.txt"), []byte("w"), 0o644))
	gitIn(t, checkout, "add", "work.txt")
	gitIn(t, checkout, "commit", "-q", "-m", "session work")
	require.NoError(t, os.WriteFile(filepath.Join(checkout, "untracked.txt"), []byte("u"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(checkout, "run.log"), []byte("l"), 0o644))
	return clone, checkout
}

func moveBackFacts(t *testing.T, clone, checkout string) WorkspaceFacts {
	t.Helper()
	return MeasureWorkspaceFor(checkout, clone, WorkspaceFactsRequest{IncludeIgnored: true})
}

// confirmed is a discard confirmed for exactly what f lists.
func confirmed(f WorkspaceFacts) *WorkspaceFacts { return &WorkspaceFacts{Ignored: f.Ignored} }

// #8656: a move back refuses by layout on what it does not bring here, and
// the sandbox's deletion would destroy: another worktree's presence, a remote
// inside the sandbox, the clone directory's changed, untracked and hidden
// files, and commits no network remote holds. The clone directory's ignored
// files join the one confirmed discard list.
func TestMoveBackRefusesWhatLiesOutsideTheCheckout(t *testing.T) {
	t.Run("baseline: the session's own work moves", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		f := moveBackFacts(t, clone, checkout)
		require.NotNil(t, f.Beyond, "measured, and marked as measured")
		require.Equal(t, MoveBackBeyond{Clone: BeyondClone{Path: clone}}, *f.Beyond)
		require.Equal(t, []string{"run.log"}, f.Ignored)
		require.NoError(t, MoveBackRefusal(f, true, confirmed(f)))
	})

	t.Run("a checkout and clone named through a symlink are still the session's own", func(t *testing.T) {
		// #8825: what a macOS sandbox under /var meets on every move back. The
		// checkout is compared with git's resolved worktree list by its
		// resolved path, so it is not read as another worktree, and the clone
		// is reported as git names it.
		clone, checkout := sandboxRepoFixture(t)
		link := filepath.Join(canonicalTempDir(t), "link")
		require.NoError(t, os.Symlink(filepath.Dir(clone), link))
		viaLink := func(p string) string { return filepath.Join(link, filepath.Base(p)) }
		f := moveBackFacts(t, viaLink(clone), viaLink(checkout))
		require.NotNil(t, f.Beyond)
		require.Equal(t, MoveBackBeyond{Clone: BeyondClone{Path: clone}}, *f.Beyond)
		require.Equal(t, []string{"run.log"}, f.Ignored)
		require.NoError(t, MoveBackRefusal(f, true, confirmed(f)))
	})

	t.Run("another worktree refuses by its presence", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		extra := filepath.Join(filepath.Dir(clone), "extra")
		gitIn(t, clone, "worktree", "add", "-q", "-b", "experiment", extra)
		det := filepath.Join(filepath.Dir(clone), "det")
		gitIn(t, clone, "worktree", "add", "-q", "--detach", det)
		f := moveBackFacts(t, clone, checkout)
		require.ElementsMatch(t, []BeyondWorktree{{Path: extra, Branch: "experiment"}, {Path: det}}, f.Beyond.Worktrees)
		err := MoveBackRefusal(f, true, confirmed(f))
		require.ErrorContains(t, err, "another worktree at "+extra+" (on experiment); commit and push what you need from it, then remove it with git worktree remove")
		require.ErrorContains(t, err, "another worktree at "+det+" (detached)")
	})

	t.Run("a locked or missing worktree names its own way out", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		locked := filepath.Join(filepath.Dir(clone), "locked")
		gitIn(t, clone, "worktree", "add", "-q", "-b", "l", locked)
		gitIn(t, clone, "worktree", "lock", locked)
		gone := filepath.Join(filepath.Dir(clone), "gone")
		gitIn(t, clone, "worktree", "add", "-q", "-b", "g", gone)
		require.NoError(t, os.RemoveAll(gone))
		err := MoveBackRefusal(moveBackFacts(t, clone, checkout), true, nil)
		require.ErrorContains(t, err, "another worktree at "+locked+" (on l), locked; commit and push what you need from it, then git worktree unlock and git worktree remove it")
		require.ErrorContains(t, err, "a worktree registered at "+gone+" (on g) whose directory is gone; run git worktree prune there")
	})

	t.Run("the clone's own directory: a commit, changed and untracked files refuse; ignored files join the list", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		require.NoError(t, os.WriteFile(filepath.Join(clone, "debug.log"), []byte("d"), 0o644))
		f := moveBackFacts(t, clone, checkout)
		require.Equal(t, []string{"run.log", filepath.Join(clone, "debug.log")}, f.Ignored, "one list, the clone's by full path")
		require.ErrorContains(t, MoveBackRefusal(f, false, nil), "ignored files would be lost with the sandbox: run.log, "+filepath.Join(clone, "debug.log"))
		require.NoError(t, MoveBackRefusal(f, true, confirmed(f)), "a confirmed discard covers the clone's ignored files")
		require.ErrorContains(t, MoveBackRefusal(f, true, &WorkspaceFacts{Ignored: []string{"run.log"}}), "changed since they were confirmed (new: "+filepath.Join(clone, "debug.log")+")")

		require.NoError(t, os.WriteFile(filepath.Join(clone, "a.txt"), []byte("edited"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(clone, "notes.md"), []byte("n"), 0o644))
		gitIn(t, clone, "commit", "-q", "--allow-empty", "-m", "unpushed on main")
		f = moveBackFacts(t, clone, checkout)
		require.Equal(t, []string{"a.txt", "notes.md"}, f.Beyond.Clone.Changed)
		require.Equal(t, 1, f.Beyond.Commits)
		require.Equal(t, []string{"main"}, f.Beyond.Refs)
		err := MoveBackRefusal(f, true, confirmed(f))
		require.ErrorContains(t, err, "the clone's own directory "+clone+" holds changed or untracked files: a.txt, notes.md")
		require.ErrorContains(t, err, "1 commit(s) neither on the session's branch nor pushed to a remote outside the sandbox, on main")
	})

	t.Run("hidden entries in the clone refuse when present on disk", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		gitIn(t, clone, "update-index", "--assume-unchanged", "a.txt")
		require.NoError(t, os.WriteFile(filepath.Join(clone, "a.txt"), []byte("hidden edit"), 0o644))
		f := moveBackFacts(t, clone, checkout)
		require.Empty(t, f.Beyond.Clone.Changed, "git status cannot see it")
		require.Equal(t, []string{"a.txt"}, f.Beyond.Clone.Hidden)
		require.ErrorContains(t, MoveBackRefusal(f, true, confirmed(f)), "files flagged assume-unchanged or skip-worktree: a.txt")

		// A sparse exclusion: skip-worktree, the file absent. It holds nothing.
		gitIn(t, clone, "update-index", "--no-assume-unchanged", "a.txt")
		gitIn(t, clone, "checkout", "--", "a.txt")
		gitIn(t, clone, "update-index", "--skip-worktree", "a.txt")
		require.NoError(t, os.Remove(filepath.Join(clone, "a.txt")))
		f = moveBackFacts(t, clone, checkout)
		require.Empty(t, f.Beyond.Clone.Hidden)
		require.NoError(t, MoveBackRefusal(f, true, confirmed(f)))
	})

	t.Run("a remote inside the sandbox refuses by its presence, origin included", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		backup := filepath.Join(filepath.Dir(clone), "backup.git")
		gitIn(t, clone, "init", "-q", "--bare", backup)
		gitIn(t, clone, "remote", "add", "backup", backup)
		f := moveBackFacts(t, clone, checkout)
		require.Equal(t, []BeyondRemote{{Name: "backup", URL: backup}}, f.Beyond.LocalRemotes)
		require.ErrorContains(t, MoveBackRefusal(f, true, confirmed(f)), "the sandbox's remote backup ("+backup+") is not outside the sandbox, so what is pushed there is deleted with it; remove the remote, or push its branches somewhere outside the sandbox")
		gitIn(t, clone, "remote", "remove", "backup")

		for name, configure := range map[string][]string{
			"a local origin":       {"remote", "set-url", "origin", "file://" + backup},
			"a local push URL":     {"remote", "set-url", "--push", "origin", backup},
			"insteadOf to a path":  {"config", "url." + backup + ".insteadOf", fakeNetworkOrigin},
			"a loopback origin":    {"remote", "set-url", "origin", "http://127.0.0.1:9418/repo.git"},
			"a remote helper":      {"remote", "set-url", "origin", "ext::git-upload-pack " + backup},
			"pushInsteadOf a path": {"config", "url." + backup + ".pushInsteadOf", fakeNetworkOrigin},
		} {
			t.Run(name, func(t *testing.T) {
				clone, checkout := sandboxRepoFixture(t)
				gitIn(t, clone, configure...)
				f := moveBackFacts(t, clone, checkout)
				require.Len(t, f.Beyond.LocalRemotes, 1)
				require.Equal(t, "origin", f.Beyond.LocalRemotes[0].Name)
				require.ErrorContains(t, MoveBackRefusal(f, true, confirmed(f)), "the sandbox's remote origin (")
			})
		}
	})

	t.Run("a branch pushed to a network remote moves", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		origin := filepath.Join(filepath.Dir(clone), "origin.git")
		gitIn(t, clone, "branch", "old", "main")
		gitIn(t, clone, "commit", "-q", "--allow-empty", "-m", "pushed")
		gitIn(t, clone, "push", "-q", origin, "main")
		gitIn(t, clone, "fetch", "-q", origin, "+refs/heads/*:refs/remotes/origin/*")
		f := moveBackFacts(t, clone, checkout)
		require.NoError(t, MoveBackRefusal(f, true, confirmed(f)))
	})

	t.Run("commits under refs/worktree and other refs", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		parked := gitIn(t, checkout, "commit-tree", "-p", "HEAD", "-m", "parked", "HEAD^{tree}")
		gitIn(t, checkout, "update-ref", "refs/worktree/af-park", parked)
		f := moveBackFacts(t, clone, checkout)
		require.Equal(t, 1, f.Beyond.Commits)
		require.Equal(t, []string{"refs/worktree/af-park"}, f.Beyond.Refs)
		require.ErrorContains(t, MoveBackRefusal(f, true, confirmed(f)), "on refs/worktree/af-park")

		gitIn(t, checkout, "update-ref", "-d", "refs/worktree/af-park")
		gitIn(t, checkout, "update-ref", "refs/custom/keep", parked)
		require.Equal(t, []string{"refs/custom/keep"}, moveBackFacts(t, clone, checkout).Beyond.Refs)

		// af's own move refs are not work.
		gitIn(t, checkout, "update-ref", "-d", "refs/custom/keep")
		gitIn(t, checkout, "update-ref", "refs/af-move/sandbox/snapshot", parked)
		f = moveBackFacts(t, clone, checkout)
		require.NoError(t, MoveBackRefusal(f, true, confirmed(f)))
	})

	t.Run("a tracking ref whose remote is gone is work", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		orphan := gitIn(t, clone, "commit-tree", "-p", "HEAD", "-m", "only under a gone remote", "HEAD^{tree}")
		gitIn(t, clone, "update-ref", "refs/remotes/old/x", orphan)
		f := moveBackFacts(t, clone, checkout)
		require.Equal(t, 1, f.Beyond.Commits)
		require.Equal(t, []string{"refs/remotes/old/x"}, f.Beyond.Refs)
		require.ErrorContains(t, MoveBackRefusal(f, true, confirmed(f)), "on refs/remotes/old/x")

		// A network remote's own tracking refs are what pushed means.
		gitIn(t, clone, "update-ref", "-d", "refs/remotes/old/x")
		gitIn(t, clone, "update-ref", "refs/remotes/origin/x", orphan)
		f = moveBackFacts(t, clone, checkout)
		require.NoError(t, MoveBackRefusal(f, true, confirmed(f)))
	})

	t.Run("a fetched release tag on no branch moves when this side has it", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		d := filepath.Dir(clone)
		origin := filepath.Join(d, "origin.git")
		seed := filepath.Join(d, "seed")
		gitIn(t, seed, "checkout", "-q", "-b", "release")
		gitIn(t, seed, "commit", "-q", "--allow-empty", "-m", "release 1")
		gitIn(t, seed, "tag", "-a", "-m", "v1", "v1")
		gitIn(t, seed, "push", "-q", origin, "v1") // the tag, not its branch
		gitIn(t, clone, "fetch", "-q", origin, "refs/tags/*:refs/tags/*")
		obj := gitIn(t, clone, "rev-parse", "refs/tags/v1")

		f := moveBackFacts(t, clone, checkout)
		require.Equal(t, []BeyondRef{{Name: "v1", Object: obj}}, f.Beyond.Tags)
		require.Zero(t, f.Beyond.Commits, "a tag is weighed on its own")

		local := filepath.Join(d, "local")
		gitIn(t, d, "clone", "-q", origin, local)
		without := f
		without.Beyond = &MoveBackBeyond{Clone: f.Beyond.Clone, Tags: f.Beyond.Tags}
		DropKnownRefs(&without, local)
		require.NoError(t, MoveBackRefusal(without, true, confirmed(without)), "this side has v1 at the same object")

		// The same name at another object, or none here: refused, by name.
		gitIn(t, local, "tag", "-d", "v1")
		gitIn(t, local, "tag", "v1", "HEAD")
		kept := f
		kept.Beyond = &MoveBackBeyond{Clone: f.Beyond.Clone, Tags: f.Beyond.Tags}
		DropKnownRefs(&kept, local)
		require.Len(t, kept.Beyond.Tags, 1)
		require.ErrorContains(t, MoveBackRefusal(kept, true, confirmed(kept)),
			"the sandbox's tag(s) v1 hold commits no remote outside the sandbox has, and this repository has no such tag at the same object; run git fetch --tags here if it is a published tag, otherwise push it or delete it in the sandbox")
	})

	t.Run("git maintenance's prefetch refs are the remote's state", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		upstream := gitIn(t, clone, "commit-tree", "-p", "refs/remotes/origin/main", "-m", "upstream moved on", "HEAD^{tree}")
		gitIn(t, clone, "update-ref", "refs/prefetch/remotes/origin/main", upstream)
		f := moveBackFacts(t, clone, checkout)
		require.NoError(t, MoveBackRefusal(f, true, confirmed(f)), "fetched from origin: nothing to push")

		// A prefetch ref of a remote that is no longer configured is work.
		gitIn(t, clone, "update-ref", "-d", "refs/prefetch/remotes/origin/main")
		gitIn(t, clone, "update-ref", "refs/prefetch/remotes/old/main", upstream)
		f = moveBackFacts(t, clone, checkout)
		require.Equal(t, []string{"refs/prefetch/remotes/old/main"}, f.Beyond.Refs)
	})

	t.Run("a remote's password never leaves the sandbox", func(t *testing.T) {
		for name, u := range map[string]string{
			"parsed":      "https://user:s3cret@localhost/r.git",
			"unparseable": "https://user:s3cret@local host/r.git",
			"helper":      "gcrypt::https://user:s3cret@host.example/r.git",
			"ext":         `ext::sh -c "git-upload-pack https://u:s3cret@h.example/x"`,
			"query":       "http://localhost/r.git?token=s3cret#s3cret",
		} {
			t.Run(name, func(t *testing.T) {
				clone, checkout := sandboxRepoFixture(t)
				gitIn(t, clone, "remote", "add", "mirror", u)
				f := moveBackFacts(t, clone, checkout)
				require.Len(t, f.Beyond.LocalRemotes, 1)
				raw, err := json.Marshal(f)
				require.NoError(t, err)
				require.NotContains(t, string(raw), "s3cret")
				err = MoveBackRefusal(f, true, confirmed(f))
				require.ErrorContains(t, err, "the sandbox's remote mirror")
				require.NotContains(t, err.Error(), "s3cret")
			})
		}
		require.Equal(t, "https://localhost/r.git", withoutUserinfo("https://user:s3cret@localhost/r.git"))
		require.Equal(t, "", withoutUserinfo("https://user:s3cret@local host/r.git"))
		require.Equal(t, "/srv/r.git", withoutUserinfo("/srv/r.git"))
		require.Equal(t, "gcrypt::", withoutUserinfo("gcrypt::https://user:s3cret@host.example/r.git"))
		require.Equal(t, "ext::", withoutUserinfo(`ext::sh -c "git-upload-pack https://u:s3cret@h.example/x"`))
		require.Equal(t, "http://localhost/r.git", withoutUserinfo("http://localhost/r.git?token=s3cret#s3cret"))
	})

	t.Run("a ref at a tree or a blob refuses by name unless this side has it", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		require.NoError(t, os.WriteFile(filepath.Join(checkout, "wip.txt"), []byte("work in progress\n"), 0o644))
		gitIn(t, checkout, "add", "wip.txt")
		tree := gitIn(t, checkout, "write-tree") // saved work, on no commit
		gitIn(t, checkout, "reset", "-q")
		require.NoError(t, os.Remove(filepath.Join(checkout, "wip.txt")))
		blob := gitIn(t, clone, "hash-object", "-w", "--stdin")
		gitIn(t, clone, "tag", "wip", tree)
		gitIn(t, clone, "tag", "-a", "-m", "saved", "wip-annotated", tree)
		gitIn(t, clone, "update-ref", "refs/keep/blob", blob)
		annotated := gitIn(t, clone, "rev-parse", "refs/tags/wip-annotated")

		f := moveBackFacts(t, clone, checkout)
		require.ElementsMatch(t, []BeyondRef{
			{Name: "refs/keep/blob", Object: blob},
			{Name: "refs/tags/wip", Object: tree},
			{Name: "refs/tags/wip-annotated", Object: annotated},
		}, f.Beyond.NonCommits)
		require.Empty(t, f.Beyond.Tags, "a tag at a tree is weighed as a non-commit, not as a tag")
		err := MoveBackRefusal(f, true, confirmed(f))
		require.ErrorContains(t, err, "the sandbox's ref(s) ")
		require.ErrorContains(t, err, "refs/tags/wip")
		require.ErrorContains(t, err, "point at a tree or a blob, not a commit")

		// This side has two of them at the same object: only the third refuses.
		local := filepath.Join(filepath.Dir(clone), "local")
		gitIn(t, filepath.Dir(clone), "clone", "-q", clone, local)
		gitIn(t, local, "tag", "-f", "wip", tree)
		gitIn(t, local, "update-ref", "refs/keep/blob", blob)
		gitIn(t, local, "tag", "-d", "wip-annotated")
		DropKnownRefs(&f, local)
		require.Equal(t, []BeyondRef{{Name: "refs/tags/wip-annotated", Object: annotated}}, f.Beyond.NonCommits)
	})

	t.Run("submodules: a local remote, unpushed commits, a stash, an unreadable ref", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		subOrigin := filepath.Join(filepath.Dir(clone), "sub.git")
		subSeed := filepath.Join(filepath.Dir(clone), "subseed")
		gitIn(t, filepath.Dir(clone), "init", "-q", "--bare", "-b", "main", subOrigin)
		gitIn(t, filepath.Dir(clone), "init", "-q", "-b", "main", subSeed)
		gitIn(t, subSeed, "commit", "-q", "--allow-empty", "-m", "sub")
		gitIn(t, subSeed, "push", "-q", subOrigin, "main")
		gitIn(t, checkout, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subOrigin, "sub")
		gitIn(t, checkout, "commit", "-q", "-m", "add sub")
		sub := filepath.Join(checkout, "sub")
		f := moveBackFacts(t, clone, checkout)
		require.Equal(t, []string{checkout + ": sub (its remote origin is inside the sandbox)"}, f.Beyond.Submodules)

		gitIn(t, sub, "remote", "set-url", "origin", "git@git.example.invalid:sub.git")
		f = moveBackFacts(t, clone, checkout)
		require.Empty(t, f.Beyond.Submodules, "a pushed submodule moves")
		require.NoError(t, MoveBackRefusal(f, true, confirmed(f)))

		require.NoError(t, os.WriteFile(filepath.Join(sub, "s.txt"), []byte("s"), 0o644))
		gitIn(t, sub, "stash", "push", "-q", "-u", "-m", "sub stash")
		f = moveBackFacts(t, clone, checkout)
		require.Equal(t, []string{checkout + ": sub"}, f.Beyond.Submodules, "a stash in a submodule")
		require.ErrorContains(t, MoveBackRefusal(f, true, confirmed(f)), "submodule(s) "+checkout+": sub hold commits no remote outside the sandbox has")
		// A fetched tag cannot be pushed either, so the refusal names the other way out.
		require.ErrorContains(t, MoveBackRefusal(f, true, confirmed(f)), "if a commit is only on a tag, delete the tag in the sandbox's submodule")
		gitIn(t, sub, "stash", "drop", "-q")

		subTree := gitIn(t, sub, "write-tree")
		gitIn(t, sub, "tag", "wip", subTree)
		f = moveBackFacts(t, clone, checkout)
		require.Equal(t, []string{checkout + ": sub (its ref refs/tags/wip points at a tree or a blob, not a commit)"}, f.Beyond.Submodules)
		gitIn(t, sub, "tag", "-d", "wip")

		gitIn(t, sub, "commit", "-q", "--allow-empty", "-m", "unpushed in sub")
		require.Equal(t, []string{checkout + ": sub"}, moveBackFacts(t, clone, checkout).Beyond.Submodules)
		gitIn(t, sub, "reset", "-q", "--hard", "HEAD^")
		gitIn(t, sub, "reflog", "expire", "--expire=now", "--all")

		// A tracking ref of a remote the submodule no longer has is work too.
		orphan := gitIn(t, sub, "commit-tree", "-p", "HEAD", "-m", "orphan", "HEAD^{tree}")
		gitIn(t, sub, "update-ref", "refs/remotes/old/x", orphan)
		require.Equal(t, []string{checkout + ": sub"}, moveBackFacts(t, clone, checkout).Beyond.Submodules)
		gitIn(t, sub, "update-ref", "-d", "refs/remotes/old/x")

		gitDir := gitIn(t, sub, "rev-parse", "--absolute-git-dir")
		require.NoError(t, os.WriteFile(filepath.Join(gitDir, "refs", "heads", "broken"), []byte("0123456789012345678901234567890123456789\n"), 0o644))
		f = moveBackFacts(t, clone, checkout)
		require.Empty(t, f.Beyond.Submodules)
		require.Contains(t, f.Beyond.Unreadable, "the submodule "+checkout+": sub")
	})

	t.Run("a worktree nested in the clone: refused, and the files beside it listed", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		nested := filepath.Join(clone, ".claude", "worktrees", "x")
		gitIn(t, clone, "worktree", "add", "-q", "--detach", nested)
		require.NoError(t, os.WriteFile(filepath.Join(clone, ".claude", "notes.md"), []byte("n"), 0o644))
		f := moveBackFacts(t, clone, checkout)
		require.Equal(t, []BeyondWorktree{{Path: nested}}, f.Beyond.Worktrees)
		require.Equal(t, []string{".claude/notes.md"}, f.Beyond.Clone.Changed, "untracked beside the nested worktree")

		// The same directory ignored: --directory folds it into one entry,
		// which is listed file by file instead.
		require.NoError(t, os.WriteFile(filepath.Join(clone, ".git", "info", "exclude"), []byte(".claude/\n"), 0o644))
		f = moveBackFacts(t, clone, checkout)
		require.Equal(t, []string{"run.log", filepath.Join(clone, ".claude", "notes.md")}, f.Ignored)
	})

	t.Run("the session's checkout nested in the clone's directory is its own", func(t *testing.T) {
		clone, _ := sandboxRepoFixture(t)
		checkout := filepath.Join(clone, "wt")
		gitIn(t, clone, "worktree", "add", "-q", "-b", "af/n", checkout)
		require.NoError(t, os.WriteFile(filepath.Join(checkout, "mine.txt"), []byte("m"), 0o644))
		gitIn(t, clone, "worktree", "remove", "--force", filepath.Join(filepath.Dir(clone), "wt"))
		gitIn(t, clone, "branch", "-q", "-D", "af/s") // the fixture's own session, gone
		f := moveBackFacts(t, clone, checkout)
		require.Equal(t, MoveBackBeyond{Clone: BeyondClone{Path: clone}}, *f.Beyond)
	})

	t.Run("the session's checkout is the clone's directory", func(t *testing.T) {
		clone, _ := sandboxRepoFixture(t)
		gitIn(t, clone, "worktree", "remove", "--force", filepath.Join(filepath.Dir(clone), "wt"))
		gitIn(t, clone, "branch", "-q", "-D", "af/s") // the fixture's own session, gone
		gitIn(t, clone, "checkout", "-q", "-b", "af/s2")
		require.NoError(t, os.WriteFile(filepath.Join(clone, "a.txt"), []byte("the session's edit"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(clone, "new.txt"), []byte("n"), 0o644))
		gitIn(t, clone, "commit", "-q", "--allow-empty", "-m", "session work")
		f := moveBackFacts(t, clone, clone)
		require.Equal(t, MoveBackBeyond{}, *f.Beyond, "the session's own changes are not the clone's")
		require.NoError(t, MoveBackRefusal(f, true, confirmed(f)))
	})

	t.Run("names with control characters are escaped, not stripped", func(t *testing.T) {
		clone, checkout := sandboxRepoFixture(t)
		require.NoError(t, os.WriteFile(filepath.Join(clone, "new\nline.txt"), []byte("n"), 0o644))
		f := moveBackFacts(t, clone, checkout)
		require.ErrorContains(t, MoveBackRefusal(f, true, confirmed(f)), `changed or untracked files: "new\nline.txt"`)
	})
}

func TestIsNetworkURL(t *testing.T) {
	for u, want := range map[string]bool{
		"https://github.com/o/r.git":  true,
		"ssh://git@host/r.git":        true,
		"git://host/r.git":            true,
		"git@github.com:o/r.git":      true,
		"host:r.git":                  true,
		"[git@host]:r.git":            true,
		"/srv/mirror/r.git":           false,
		"../r.git":                    false,
		"./a:b":                       false,
		"/x/a:b":                      false,
		"file:///srv/r.git":           false,
		"http://localhost:8080/r.git": false,
		"https://127.0.0.2/r.git":     false,
		"ssh://[::1]/r.git":           false,
		"git@localhost:r.git":         false,
		"ext::ssh -i key host %S r":   false,
		"git@[2001:db8::1]:o/r.git":   true,
		"[2001:db8::1]:o/r.git":       true,
		"fd::3":                       false,
		"custom-helper://host/r.git":  false,
		"ssh://0.0.0.0/r.git":         false,
	} {
		require.Equal(t, want, isNetworkURL(u), u)
	}
	if own, err := os.Hostname(); err == nil {
		require.False(t, isNetworkURL("ssh://"+own+"/r.git"), "the host's own name")
	}
}

// An agent-server that predates the measurement answers without it: that is
// never "nothing there", at admission or after the stop.
func TestMoveBackRefusesAnUnmeasuredSandbox(t *testing.T) {
	var f WorkspaceFacts
	require.NoError(t, json.Unmarshal([]byte(`{"exists":true,"dirty_files":3,"unpushed_commits":2,"ignored":[".env"]}`), &f))
	require.Nil(t, f.Beyond)
	for _, discard := range []bool{false, true} {
		require.ErrorContains(t, MoveBackRefusal(f, discard, &WorkspaceFacts{Ignored: []string{".env"}}),
			"cannot say what it holds outside the session's checkout, which the move would delete; upgrade the sandbox's af")
	}
	measured := MeasureWorkspaceFor(t.TempDir(), "", WorkspaceFactsRequest{})
	require.Nil(t, measured.Beyond, "only a move back's request measures it")
}

// The measurement runs no git process per ref (#8785 P2-1): a sandbox with
// thousands of tags is measured with as many git processes as one with none,
// counted rather than timed, so this cannot flake.
func TestMoveBackMeasurementDoesNotScaleWithRefs(t *testing.T) {
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	wrap := t.TempDir()
	calls := filepath.Join(wrap, "calls")
	require.NoError(t, os.WriteFile(filepath.Join(wrap, "git"),
		[]byte("#!/bin/sh\necho x >> "+calls+"\nexec "+realGit+" \"$@\"\n"), 0o755))
	clone, checkout := sandboxRepoFixture(t)
	count := func() int {
		require.NoError(t, os.WriteFile(calls, nil, 0o644))
		t.Setenv("PATH", wrap+string(os.PathListSeparator)+os.Getenv("PATH"))
		moveBackFacts(t, clone, checkout)
		raw, err := os.ReadFile(calls)
		require.NoError(t, err)
		return strings.Count(string(raw), "x\n")
	}
	none := count()
	require.Positive(t, none, "the wrapper sees the measurement's git")

	// 3000 tags at once, half on a pushed commit, half on an unpushed one.
	pushed := gitIn(t, clone, "rev-parse", "refs/remotes/origin/main")
	unpushed := gitIn(t, checkout, "commit-tree", "-p", "HEAD", "-m", "tagged only", "HEAD^{tree}")
	var refs strings.Builder
	for i := 0; i < 3000; i++ {
		at := pushed
		if i%2 == 1 {
			at = unpushed
		}
		fmt.Fprintf(&refs, "create refs/tags/t%04d %s\n", i, at)
	}
	cmd := exec.Command("git", "-C", clone, "update-ref", "--stdin")
	cmd.Stdin = strings.NewReader(refs.String())
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	require.Equal(t, none, count(), "git processes with 3000 tags, as with none")
	f := moveBackFacts(t, clone, checkout)
	require.Len(t, f.Beyond.Tags, 1500, "each tag on the unpushed commit, once")

	// This side holds all 1500: dropped with one git, not one per tag.
	local := filepath.Join(filepath.Dir(clone), "local")
	gitIn(t, filepath.Dir(clone), "clone", "-q", "--mirror", clone, local)
	require.NoError(t, os.WriteFile(calls, nil, 0o644))
	t.Setenv("PATH", wrap+string(os.PathListSeparator)+os.Getenv("PATH"))
	DropKnownRefs(&f, local)
	raw, err := os.ReadFile(calls)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(raw), "x\n"), "one git on this side for 1500 tags")
	require.Empty(t, f.Beyond.Tags)
}
