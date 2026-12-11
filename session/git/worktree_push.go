package git

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/log"
)

// archiveSnapshotMessage labels the WIP commit SnapshotAndPushBranch makes for
// uncommitted work at archive time. It is deliberately recognizable so a user
// who restores the session sees why the extra commit exists.
const archiveSnapshotMessage = "af: pre-archive snapshot (uncommitted work)"

// archiveMergeMessage labels the merge commit archive makes when the sandbox HEAD
// and origin's session branch diverged but combine cleanly (#5407).
const archiveMergeMessage = "af: merge origin's session branch into the pre-archive snapshot"

// SnapshotAndPushBranch makes the session's branch durable on origin (#1592
// Phase 4 PR6/PR7) — the archive-side primitive for the disposable off-box
// backends (docker/ssh/hook). Because a sandbox is thrown away on archive and
// re-cloned from GitHub on restore, the branch on origin IS the durable workspace
// (epic decision 4), so archive pushes it there before the sandbox is torn down.
//
// It first snapshots any uncommitted work as a WIP commit so archive preserves
// the working tree, matching the local worktree-move archive's "nothing lost"
// guarantee as closely as the disposable model allows: local archive moves the
// worktree bytes verbatim, but a sandbox has no bytes to move once reaped, so
// the only way its uncommitted work survives is to commit it. The commit is
// clearly labeled (archiveSnapshotMessage) and made with --no-verify so a slow
// or failing pre-commit hook never blocks an archive. A clean tree skips the
// commit entirely.
//
// The snapshot commit lands on whatever the worktree's HEAD currently is, and we
// push that HEAD to the session branch on origin (HEAD:refs/heads/<branch>) — NOT
// a bare `push origin <branch>`. This closes #1721: if an agent switched branches
// inside the sandbox (git checkout -b …) or left HEAD detached, `git commit`
// applies to the current HEAD, so pushing the stored g.branchName would push a
// stale tip that misses the just-committed work and report success — silent data
// loss once the sandbox is reaped. Pushing HEAD makes the actual working-tree
// state durable on the session branch regardless of which branch/HEAD the
// worktree is on. Restore re-clones this branch, so it recovers that state. The
// push is a plain (non-force) push, so origin's history is never overwritten:
// when HEAD and origin's branch have diverged (or HEAD sits behind it and just
// took a snapshot), the two are merged in memory and the merge is pushed as a
// fast-forward, or — on conflicts — HEAD goes to a side branch whose name is
// returned for restore to clone (publishArchiveHead, #5407).
//
// The push runs under the network timeout (a stalled or auth-prompting origin
// must not hang the archive forever). Credentials are the sandbox image's/host's
// responsibility — the same `origin` the sandbox cloned from must be pushable
// (documented in docs/backends.md).
//
// Every git-subprocess failure is annotated with a Go-side write probe over
// the worktree and common-dir filesystems: inside a sandbox these calls are
// subprocesses, so a disk-full failure arrives as an *exec.ExitError whose
// errno survives only as stderr text. The probe re-verifies the environment
// so the archive RPC's error envelope can carry the resource-exhaustion class
// across the wire (#5295 review).
func (g *GitWorktree) SnapshotAndPushBranch() (string, error) {
	if g.externalWorktree {
		return "", fmt.Errorf("cannot push an in-place/external worktree branch (it is user-owned)")
	}
	branch := strings.TrimSpace(g.branchName)
	if branch == "" {
		return "", fmt.Errorf("cannot push worktree %s: branch name is empty", g.worktreePath)
	}

	// Probe the worktree itself — the destination filesystem these git writes
	// actually hit. Probing the parent would read the wrong answer when the
	// worktree is its own mount point, and probing inside the tracked tree is
	// safe because the probe unlinks its file before writing a single byte:
	// the name never coexists with content, so `git add -A` can never stage
	// it (#5295 review).
	probeDir := g.worktreePath

	// One debris edge survives the unlink-before-write contract: on the
	// named-fallback path (no O_TMPFILE) a double unlink failure leaves a
	// .af-add-probe-* name in this tree — the probe reports it in its error
	// text and the file is left alone. It is treated exactly as user
	// content — never deleted on a name match, and snapshotted like any
	// other file: a committed stray is a cosmetic wart, strictly better
	// than discarding user work a name filter cannot distinguish (#5295
	// review).

	// Snapshot uncommitted work so it survives the sandbox teardown. `git status
	// --porcelain` is empty for a clean tree, in which case there is nothing to
	// commit and we push the committed history as-is.
	//
	// --untracked-files=normal is load-bearing (#2101): bare `git status
	// --porcelain` honours status.showUntrackedFiles, and a worktree shares
	// .git/config with its main repo, so a user who set that to `no` made this
	// gate read a tree full of untracked work as clean. The `add -A` below would
	// have staged those files perfectly well — it simply never ran, and the work
	// died with the sandbox. The flag overrides the config, so the gate answers
	// "is there anything to snapshot?" the same way for every user. `normal`
	// rather than `all` because we only need that boolean: `normal` reports an
	// untracked directory as one `?? dir/` entry instead of walking every file
	// beneath it, which is the same answer for less work on a big tree.
	// An adopted seed's image can carry ignore rules af never wrote — a
	// shipped .gitignore or the image builder's own — so a session file that
	// merely MATCHES them would be invisible without --ignored, never reach
	// the add below, and die with the workspace (#8262 delta P2.1).
	// `traditional` keeps ignored dirs collapsed to one `!! dir/` entry —
	// the boolean the gate needs without walking every file. A non-seeded
	// worktree's ignore rules are the user's own intent, so the plain probe
	// stands there.
	statusArgs := []string{"status", "--porcelain", "--untracked-files=normal"}
	if g.seededWorkspace {
		statusArgs = append(statusArgs, "--ignored=traditional")
	}
	status, err := g.runGitCommand(g.worktreePath, statusArgs...)
	if err != nil {
		return "", g.annotateGitWriteError(fmt.Errorf("failed to check worktree status before archive push: %w", err), probeDir)
	}
	if strings.TrimSpace(status) != "" {
		// No name exclusions here: whatever the sweep could not prove it
		// created is user content and must be snapshotted like everything
		// else — filtering probe-shaped names out of `add` would silently
		// drop a user file whose only sin is its name (#5295 review).
		// `add -Af` in the seeded arm: files matching image ignore rules are
		// staged too — the baseline unstage below separates baked outputs
		// from session work by content, so nothing the session wrote can
		// hide behind an image rule.
		//
		// The seeded sweep never stages af's own runtime dirs (#8332): a
		// seed whose worktree contains $HOME/.af-sessions — a home or
		// dotfiles checkout — would otherwise publish the callback tokens
		// and runtime identity af writes there AFTER adoption, which the
		// at-adoption baseline below cannot know about.
		addArgs := []string{"add", "-A"}
		var runtimeExcludes []string
		if g.seededWorkspace {
			runtimeExcludes = seedRuntimeExcludes(g.worktreePath, seedRuntimeRoots())
			addArgs = seedRuntimeAddArgs(runtimeExcludes)
		}
		if _, err := g.runGitCommand(g.worktreePath, addArgs...); err != nil {
			return "", g.annotateGitWriteError(fmt.Errorf("failed to stage uncommitted work before archive push: %w", err), probeDir)
		}
		// The exclusion above keeps the sweep out, but an agent's own
		// `git add` may already have staged a runtime file: unstage those
		// paths too, so the snapshot commit never carries one.
		if len(runtimeExcludes) > 0 {
			env := append(g.gitCommandEnvironment(), "GIT_LITERAL_PATHSPECS=1")
			args := append([]string{"reset", "-q", "--"}, runtimeExcludes...)
			if _, err := g.runGitCommandContextWithEnvironment(
				context.Background(), g.worktreePath, env, args...); err != nil {
				return "", g.annotateGitWriteError(fmt.Errorf("failed to keep af's runtime files out of the archive snapshot: %w", err), probeDir)
			}
		}
		// A seeded workspace's `add -Af` also swept up the IMAGE's untracked
		// outputs — the snapshot's baked node_modules/dist (and anything else
		// .gitignore never covered, possibly baked secrets). Those belong to
		// the provisioner's image, not to this session's branch on origin:
		// unstage the recorded at-adoption baseline before committing so it is
		// never published (#5571 W11 review). The baseline is content-aware:
		// only paths whose bytes still hash to the recorded image value are
		// unstaged — a session edit to an image-shipped file stays staged as
		// work to snapshot (#8262 delta P2.3). A missing baseline — a seed
		// adopted before the marker existed — keeps everything staged, which
		// is the old behavior rather than a new refusal; a baseline with no
		// sibling hash manifest (pre-P2.3 adoption) unstages every path.
		//
		// GIT_LITERAL_PATHSPECS=1 because baseline entries are FILENAMES, not
		// pathspecs: a baked `deps[1].tgz` otherwise glob-matches `deps1.tgz`
		// and unstage a session-created file that was never part of the
		// image, silently dropping it from the snapshot commit.
		if g.seededWorkspace {
			if baseline := g.seedUntrackedBaselinePath(); baseline != "" {
				unchanged, err := g.seedBaselineUnchangedPaths(baseline)
				if err != nil {
					return "", g.annotateGitWriteError(fmt.Errorf("failed to compare the seed's untracked baseline against current content: %w", err), probeDir)
				}
				env := append(g.gitCommandEnvironment(), "GIT_LITERAL_PATHSPECS=1")
				for off := 0; off < len(unchanged); off += 200 {
					end := min(off+200, len(unchanged))
					args := append([]string{"reset", "-q", "--"}, unchanged[off:end]...)
					if _, err := g.runGitCommandContextWithEnvironment(
						context.Background(), g.worktreePath, env, args...); err != nil {
						return "", g.annotateGitWriteError(fmt.Errorf("failed to exclude the seed's pre-existing untracked files from the archive snapshot: %w", err), probeDir)
					}
				}
			}
		}
		// If the only dirt was baseline content, nothing remains staged now —
		// and a commit with no staged changes would fail as a no-op.
		staged, err := g.runGitCommand(g.worktreePath, "diff", "--cached", "--name-only")
		if err != nil {
			return "", g.annotateGitWriteError(fmt.Errorf("failed to check staged work before archive push: %w", err), probeDir)
		}
		if strings.TrimSpace(staged) != "" {
			if _, err := g.runGitCommand(g.worktreePath, "commit", "--no-verify", "-m", archiveSnapshotMessage); err != nil {
				return "", g.annotateGitWriteError(fmt.Errorf("failed to snapshot uncommitted work before archive push: %w", err), probeDir)
			}
		}
	}

	// The snapshot is captured: HEAD now carries the work exactly as the worktree
	// holds it under its CURRENT ignore rules. Everything below only reads and
	// publishes commits — the working tree and index are never rewritten
	// (#5407), because for a sandbox the workspace is destroyed after archive and
	// anything not in the pushed commits is lost.
	return g.publishArchiveHead(branch, probeDir)
}

// publishArchiveHead makes HEAD durable on origin without touching the working
// tree, classifying it against origin's current session branch (#5407):
//
//   - origin's branch missing or unreachable, or HEAD ahead of it: a plain
//     fast-forward push of HEAD (the pre-existing path; the push reports its own
//     error, with git's stderr).
//   - HEAD already contained in origin's branch (it sits behind, nothing to
//     snapshot): origin holds every commit, so there is nothing to push, and the
//     branch must not move backwards.
//   - diverged (this includes a behind HEAD that just took a snapshot commit): if
//     HEAD and origin's tip combine cleanly in memory (git merge-tree, no
//     worktree), push that merge as a fast-forward of the session branch;
//     otherwise push HEAD to a side branch (<branch>-af-archive-<utc timestamp>)
//     that nothing else writes, and return THAT name — the caller records the
//     returned branch as the one restore clones back, so the work is found.
//     Only a failing side push fails the archive.
func (g *GitWorktree) publishArchiveHead(branch, probeDir string) (string, error) {
	push := func(src, dst string) error {
		refspec := src + ":refs/heads/" + dst
		if out, err := g.runGitNetworkCommand(g.worktreePath, "push", "origin", refspec); err != nil {
			return g.annotateGitWriteError(fmt.Errorf("failed to push branch %q to origin (archive stores durable state on GitHub): %s: %w",
				dst, strings.TrimSpace(out), err), probeDir)
		}
		return nil
	}

	head, tip := g.revParse("HEAD"), g.fetchOriginTip(branch)
	switch {
	case head == "" || tip == "" || head == tip || g.isAncestor(tip, head):
		// Push HEAD itself so the actual working-tree state is what becomes durable
		// even if the agent left HEAD on a different branch or detached (#1721).
		if err := push("HEAD", branch); err != nil {
			return "", err
		}
		return branch, nil
	case g.isAncestor(head, tip):
		return branch, nil
	}

	if merged, ok := g.mergeCommitWithoutWorktree(head, tip); ok {
		if err := push(merged, branch); err != nil {
			return "", err
		}
		return branch, nil
	}
	side := fmt.Sprintf("%s-af-archive-%s", branch, time.Now().UTC().Format("20060102T150405Z"))
	if err := push("HEAD", side); err != nil {
		return "", err
	}
	log.WarningLog.Printf("archive of %q: HEAD cannot be combined with origin's branch without conflicts; the work was pushed to %q instead and the session will restore from it", branch, side)
	return side, nil
}

// seedUntrackedBaselinePath returns the path of the untracked-at-adoption
// baseline the adopt script recorded in the seed's git directory, or "" when
// there is none (unreadable git dir, or a seed adopted before the marker
// existed).
func (g *GitWorktree) seedUntrackedBaselinePath() string {
	gd, err := g.runGitCommand(g.worktreePath, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return ""
	}
	baseline := filepath.Join(strings.TrimSpace(gd), SeedUntrackedBaselineName)
	// An EMPTY baseline is not a no-op pathspec: `reset --pathspec-from-file`
	// on an empty file behaves like a bare `git reset` and unstages
	// EVERYTHING — the whole add -A the archive is about to snapshot. Zero
	// baseline paths means "unstage nothing", so report no baseline at all.
	if info, err := os.Stat(baseline); err != nil || info.Size() == 0 {
		return ""
	}
	return baseline
}

// seedBaselineUnchangedPaths reduces a recorded untracked baseline to the
// paths whose current ENTRY is still exactly what the image carried. The
// sibling hash manifest (`<baseline>` + "-hashes" — one token per baseline
// path, same order) is the comparison. Each line is the path's
// type-qualified identity, matching what the adopt writes:
//
//   - symlink       -> "link:" + hex of the literal target. Content alone
//     cannot be the identity: hash-object FOLLOWS a link, so a session
//     retarget to a different file with identical bytes would falsely
//     compare unchanged and the new link would be unstaged as baked
//     (Codex #8262).
//   - regular file  -> "755:"/"644:" + `git hash-object --no-filters` —
//     raw bytes, so a session-added .gitattributes eol= rule cannot make
//     identical bytes hash differently and publish a baked file, plus the
//     owner-exec bit (S_IXUSR — the same bit the adopt probes with find
//     -perm -0100), because git records 100755 vs 100644 and a session
//     chmod +x on an image script is work to archive (Codex #8262).
//   - anything else -> unset: matches nothing, stays staged. The adopt
//     writes AF_UNHASHABLE for it.
//
// A path whose entry now computes differently — edited file, retargeted
// link — is session work and must stay staged for the snapshot commit
// rather than be unstaged as a baked output. Missing hashes (a seed
// adopted before the manifest existed) unstage everything — the
// pre-manifest behavior. A path that can no longer be resolved — deleted
// by the session, unreadable — also stays staged, as does one whose
// recorded line is AF_UNHASHABLE: biasing toward archiving beats losing
// work on an uncertain answer.
func (g *GitWorktree) seedBaselineUnchangedPaths(baseline string) ([]string, error) {
	raw, err := os.ReadFile(baseline)
	if err != nil {
		return nil, err
	}
	paths := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	hashesRaw, err := os.ReadFile(baseline + "-hashes")
	if errors.Is(err, os.ErrNotExist) {
		return paths, nil // adopted before the hash manifest existed
	}
	if err != nil {
		return nil, err
	}
	recorded := strings.Split(strings.TrimSpace(string(hashesRaw)), "\n")
	unchanged := make([]string, 0, len(paths))
	const chunk = 200
	for off := 0; off < len(paths); off += chunk {
		end := min(off+chunk, len(paths))
		if off >= len(recorded) {
			break // paths beyond the manifest's count stay staged
		}
		// Resolve every path to its identity token in one pass: symlinks
		// and non-regular files are answered in-process (a fifo's hash-object
		// would BLOCK on read, so it must never reach the batch); regular
		// files share one batched hash-object per chunk.
		tokens := make([]string, end-off)
		fileIdx := make([]int, 0, end-off)
		modes := make([]string, end-off)
		for i, p := range paths[off:end] {
			abs := filepath.Join(g.worktreePath, p)
			info, lerr := os.Lstat(abs)
			switch {
			case lerr != nil:
			case info.Mode()&os.ModeSymlink != 0:
				if target, rerr := os.Readlink(abs); rerr == nil {
					tokens[i] = "link:" + hex.EncodeToString([]byte(target))
				}
			case info.Mode().IsRegular():
				fileIdx = append(fileIdx, i)
				modes[i] = "644:"
				if info.Mode().Perm()&0o100 != 0 {
					modes[i] = "755:"
				}
			}
		}
		if len(fileIdx) > 0 {
			filePaths := make([]string, 0, len(fileIdx))
			for _, i := range fileIdx {
				filePaths = append(filePaths, paths[off+i])
			}
			args := append([]string{"hash-object", "--no-filters", "--"}, filePaths...)
			out, herr := g.runGitCommand(g.worktreePath, args...)
			got := strings.Split(strings.TrimSpace(out), "\n")
			if herr == nil && len(got) == len(fileIdx) {
				for j, h := range got {
					tokens[fileIdx[j]] = modes[fileIdx[j]] + strings.TrimSpace(h)
				}
			} else {
				// A batch can fail on one deleted file — isolate per path so
				// the rest still unstage and the failure's path stays staged.
				for _, i := range fileIdx {
					h, e := g.runGitCommand(g.worktreePath, "hash-object", "--no-filters", "--", paths[off+i])
					if e == nil {
						tokens[i] = modes[i] + strings.TrimSpace(h)
					}
				}
			}
		}
		for i := range tokens {
			if off+i >= len(recorded) {
				break // a truncated manifest answers for nothing beyond it
			}
			if tokens[i] != "" && tokens[i] == strings.TrimSpace(recorded[off+i]) {
				unchanged = append(unchanged, paths[off+i])
			}
		}
	}
	return unchanged, nil
}

func (g *GitWorktree) revParse(rev string) string {
	out, err := g.runGitCommand(g.worktreePath, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// fetchOriginTip fetches origin's session branch (best effort, under the network
// timeout) and returns its tip, or "" when it cannot be fetched or resolved.
// Fetching writes only objects and FETCH_HEAD, never the worktree.
func (g *GitWorktree) fetchOriginTip(branch string) string {
	if _, err := g.runGitNetworkCommand(g.worktreePath, "fetch", "origin", "refs/heads/"+branch); err != nil {
		return ""
	}
	return g.revParse("FETCH_HEAD")
}

func (g *GitWorktree) isAncestor(ancestor, descendant string) bool {
	_, err := g.runGitCommand(g.worktreePath, "merge-base", "--is-ancestor", ancestor, descendant)
	return err == nil
}

// mergeCommitWithoutWorktree merges head and tip entirely in the object
// database (git merge-tree --write-tree, git >= 2.38) and returns a merge commit
// with parents head and tip, or ok=false on conflicts, on an older git, or on any
// error. The working tree and index are not read or written.
func (g *GitWorktree) mergeCommitWithoutWorktree(head, tip string) (string, bool) {
	out, err := g.runGitCommand(g.worktreePath, "merge-tree", "--write-tree", head, tip)
	if err != nil {
		return "", false
	}
	tree, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	tree = strings.TrimSpace(tree)
	if tree == "" {
		return "", false
	}
	commit, err := g.runGitCommand(g.worktreePath, "commit-tree", tree, "-p", head, "-p", tip, "-m", archiveMergeMessage)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(commit), true
}
