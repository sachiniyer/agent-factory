package git

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// LocalBranchExists reports whether `branch` exists as a local ref in the repo
// at `repoRoot`.
//
// The answer is DETERMINATE only when err is nil: (true, nil) means the ref
// verifiably exists, (false, nil) means it verifiably does not. A non-nil error
// means existence could not be established — UNKNOWN, not absent (#3243). A
// destructive caller that reads a failed probe as "absent" deletes the cleanup
// record that is its only durable pointer to the branch, so callers must treat
// the error as "leave the branch and its record alone".
//
// Determinate absence covers three observations, the last two of which reach
// this wrapper through errNoRepository and are collapsed back to absent
// because a caller that only gates a deletion has nothing to delete where
// git sees no repository:
//
//   - an empty BRANCH names no branch to act on;
//   - the repo root is empty or does not exist — no repo, no local branch;
//   - the root exists but has no .git AND is not a bare metadata layout — the
//     repo was deleted out from under the record, taking its refs with it. A
//     BARE repository legitimately carries no .git child (its metadata — HEAD,
//     objects/, refs/ — lives directly at the root), so a missing .git alone is
//     not absence: the bare layout is recognized by bareMetadataLayout (the
//     same structural check resolveRepoMetadataRoot uses on this path) and
//     falls through to the show-ref probe rather than fabricating absence for
//     a branch that verifiably exists (#5136: af sessions prune over a
//     bare-clone origin; a bare root is a first-class project identity — see
//     config.ResolveMainRepoRoot).
//
// Both filesystem observations are DIRECT, the same rule repoRegistersNothing
// applies for worktrees (#2110): "git errored, so there must be no repo" is
// exactly the inference this function exists to remove. And because they are
// filesystem answers rather than git's, they report through errNoRepository:
// delete-gating callers collapse them to the absent verdict above, while a
// caller that next runs `git -C repoRoot` must refuse — `git -C` on a
// non-repository path discovers an ENCLOSING repo upward of the recorded
// root, answering — or worse, letting `git branch -D` act — on a same-named
// branch AF never addressed (#8037 review, S1).
//
// Everything else is probed with `git show-ref --verify --quiet`, whose exit
// surface git keeps MOSTLY distinct: exit 0 is "exists", a silent exit 1 is
// "no such ref", and operational failures (unreadable packed-refs, corrupt
// metadata, failed discovery) die loudly with another status. The one known
// fold is an unreadable LOOSE ref file, which some git versions report with
// the same silent exit 1 as a missing ref (git ≥2.45 grew `show-ref --exists`
// to separate them, but AF must hold on older gits too) — so a silent exit 1
// is confirmed by direct observation before it counts as absence: no loose
// ref file may exist at the branch's path under the repo's COMMON git dir,
// resolved via `git rev-parse --git-common-dir` because a gitfile root (a
// linked worktree, or --separate-git-dir) keeps its refs elsewhere than
// <root>/.git. A directory at the branch's path is fine (a stale hierarchy
// dir left by deleting a/b can never be a loose ref), and ENOENT/ENOTDIR is
// consistent with absence (no loose file; the reftable stub makes refs/heads
// itself a file); a present file, a failed stat, or a failed common-dir
// resolution returns the error.
// LocalBranchExists reports whether `branch` exists as a local ref in the repo
// at `repoRoot`. See localBranchExists for the determinate-absence contract; this
// wrapper drops the bare-layout flag the destructive path (DeleteLocalBranch)
// reuses to keep its `git branch -D` pinned to the same repo the probe verified.
func LocalBranchExists(repoRoot, branch string) (bool, error) {
	exists, _, err := localBranchExists(repoRoot, branch, os.Environ())
	if errors.Is(err, errNoRepository) {
		// This caller's only follow-through on "absent" is to skip a
		// deletion — a root git cannot see has nothing to delete, so the
		// stat-verdict collapses to the documented determinate absence. The
		// setup path instead refuses it: see errNoRepository.
		return false, nil
	}
	return exists, err
}

// localBranchExists is the probe LocalBranchExists wraps. It returns the
// existence verdict, the bare-layout flag the probe computed (`bare` is true only
// when the repoRoot had no .git child and bareMetadataLayout recognized the
// bare layout, so the probe pinned GIT_DIR to repoRoot), and any error. The
// `bare` flag is preserved for DeleteLocalBranch so the deletion runs against the
// same repo the probe verified instead of recomputing the layout — a recompute
// is fail-open (a bare root that loses HEAD/objects/refs between probe and
// delete would read as non-bare and let `git -C` discover an enclosing repo).
//
// `environ` is the pre-sanitization environment the probe's git commands
// inherit: repoLocalGitEnvironment strips the repository-local selectors out
// of it and re-applies operator-forwarded config routes, the same env pipeline
// every other af git command runs. The reset/prune callers pass os.Environ();
// the worktree SETUP path passes the worktree's scoped command environment
// (gitCommandEnvironment) so an image's own global or system git config cannot
// change the answer or make the probe fail where the rest of setup succeeds
// (#8037, and the #8045 regression that routing the probe through this
// function's old os.Environ() base introduced).
//
// Every filesystem observation here is bounded, not just the git calls: on the
// stalled mount the git bound exists for, a raw stat of the root, of .git or of
// the bare layout blocks just as hard, and the reset would never reach the
// bounded git at all. The stats go through BoundedStat (it follows symlinks as
// os.Stat does: a root may be a symlink, as macOS /tmp is, and .git may be a
// symlink or a gitfile) and the loose-ref check through BoundedLstat. A stat
// that hits its deadline is UNKNOWN and returns ErrBranchDeletionTimedOut, the
// same class a stalled git gets; ENOENT arms return errNoRepository — the
// stat-verified "no repository here" verdict described there, never git's
// own answer.
//
// errNoRepository marks the verdicts where git itself answered NOTHING about
// the root: it does not exist, or it exists with no .git child and no bare
// layout. Both are reported by filesystem observation, not by git — and that
// distinction decides what a caller may do with them. A caller that only
// gates a deletion it then never runs on the absent answer (the reset/prune
// paths) may collapse it to absent: a root git cannot see has nothing to
// delete. A caller whose follow-through runs `git -C repoRoot` (the worktree
// setup path) must read it as a refusal, never an absence: `git -C` on a
// non-repository path resolves UPWARD into an enclosing repository, so an
// absent verdict there would authorize git commands against a repository af
// never addressed — including `git branch -D` of a same-named branch it
// holds (#8037 review, S1).
var errNoRepository = errors.New("no repository exists at that root")

func localBranchExists(repoRoot, branch string, environ []string) (exists, bare bool, err error) {
	if branch == "" {
		return false, false, nil
	}
	if repoRoot == "" {
		return false, false, fmt.Errorf("%w: the recorded repository root is empty", errNoRepository)
	}
	// Resolve a relative repoRoot against the daemon's launch cwd BEFORE the
	// filesystem probes below — the same resolution every git runner in this
	// package applies to its `-C` argument (runGitCommandContextWithEnvironment,
	// runBoundedWorktreeGit, runBoundedBranchGit). Without it the bounded stats
	// observe the path relative to the process's current cwd — the post-chdir
	// AF home for a daemon — while the git commands below target the
	// launch-cwd spelling, so a stat ENOENT fabricates determinate absence for
	// a repo, and a branch, that verifiably exists while a caller's
	// destructive follow-through still reaches the real repository (#8037
	// review). Empty daemonLaunchCwd (tests, non-daemon callers) leaves the
	// pre-chdir behavior untouched.
	if !filepath.IsAbs(repoRoot) && daemonLaunchCwd != "" {
		repoRoot = filepath.Join(daemonLaunchCwd, repoRoot)
	}
	if _, err := BoundedStat(repoRoot); err != nil {
		if os.IsNotExist(err) {
			return false, false, fmt.Errorf("%w: %s does not exist", errNoRepository, repoRoot)
		}
		return false, false, branchProbeStall(fmt.Errorf("stat repo %s: %w", repoRoot, err))
	}
	// .git is a directory in a main worktree and a file in a linked one; Stat
	// accepts either. A bare repository has NO .git child — its metadata lives
	// directly at the root (HEAD, objects/, refs/) — so a missing .git is
	// determinate absence only when the root is not a bare layout; otherwise
	// fall through to the show-ref probe (bareMetadataLayout is the same
	// structural check resolveRepoMetadataRoot uses on this path).
	//
	// bareMetadataLayout is STRUCTURAL: it proves the layout git clones
	// produce, not that git accepts this directory as a bare repo. A de-git'd
	// directory that happens to carry HEAD/config/objects/refs would satisfy
	// it, and `git -C repoRoot` could then walk upward to discover an
	// ENCLOSING repo and answer — or let the caller's `git branch -D` act — on
	// a same-named branch AF never created. Pin Git to repoRoot with GIT_DIR
	// on the fall-through so discovery cannot escape it; a directory git does
	// not accept as bare then errors (a failed probe, never absence) instead of
	// reaching a parent.
	gitPath := filepath.Join(repoRoot, ".git")
	if _, err := BoundedStat(gitPath); err != nil {
		if !os.IsNotExist(err) {
			return false, false, branchProbeStall(fmt.Errorf("stat %s: %w", gitPath, err))
		}
		// A stalled layout probe is an error, never "not bare": read as
		// "not bare", it would make a missing .git determinate absence.
		isBare, err := bareMetadataLayout(repoRoot, BoundedStat)
		if err != nil {
			return false, false, branchProbeStall(fmt.Errorf("inspect bare layout of %s: %w", repoRoot, err))
		}
		if !isBare {
			return false, false, fmt.Errorf("%w: %s has no .git child and is not a bare repository layout",
				errNoRepository, repoRoot)
		}
		// Bare origin: refs live at the root; fall through to show-ref.
		bare = true
	}
	// Repository-selector variables (GIT_DIR, GIT_WORK_TREE, …) inherited from
	// a daemon launched inside a hook would redirect the probe at a foreign
	// repository — the same reason the bounded runner sanitizes its env
	// (worktree_remove_bounded.go). A foreign repo coincidentally holding the
	// branch would fabricate a recovery handle that does not exist here.
	repoEnv := append(repoLocalGitEnvironment(environ), "GIT_TERMINAL_PROMPT=0")
	if bare {
		// repositoryPathEnvironment stripped any inherited GIT_DIR; pin Git to
		// repoRoot so the bare fall-through probes exactly this directory and
		// cannot discover an enclosing repo. Pin to an ABSOLUTE path: a relative
		// repoRoot (the relative-path handling in worktree_git.go supports one)
		// combined with `git -C repoRoot` would resolve a relative GIT_DIR under
		// the -C directory, looking up `<repoRoot>/<repoRoot>` and failing the
		// probe for a branch that verifiably exists.
		absRepoRoot, err := filepath.Abs(repoRoot)
		if err != nil {
			return false, bare, fmt.Errorf("resolve repo root %s: %w", repoRoot, err)
		}
		repoEnv = append(repoEnv, "GIT_DIR="+absRepoRoot)
	}
	// Bounded (#3096-equivalent for the branch-prune path): a stalled filesystem
	// must surface as a timeout, not an unbounded hang. The show-ref probe is the
	// existence gate for the destructive `git branch -D` that follows; an
	// unbounded stall here wedges `af reset` with no completion time and no
	// message. Output (not CombinedOutput) so the caller can read exit code and
	// stderr separately: a silent exit 1 is determinate absence, a loud non-zero
	// exit is a failed probe, and the two must not be collapsed (#3243).
	_, err = runBoundedBranchGit(repoRoot, repoEnv, false, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if err == nil {
		return true, bare, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && len(exitErr.Stderr) == 0 {
		// The loose ref lives under the COMMON git dir, which is <root>/.git only
		// when that is a directory. When .git is a gitfile — a linked worktree, or
		// a main worktree made with --separate-git-dir — the refs live wherever it
		// (and, for a linked worktree, its commondir indirection) points, so an
		// Lstat under the gitfile would report ENOTDIR for every branch and
		// "confirm" any silent exit 1 as absence. Let git resolve the indirection;
		// a failed resolution is itself a failed probe, never absence.
		//
		// Bounded like the show-ref probe above: a stalled rev-parse must not
		// wedge the reset, and a stalled loose-ref stat must not fabricate
		// absence. Both surface as errors so the caller retains the record.
		commonOut, commonErr := runBoundedBranchGit(repoRoot, repoEnv, false, "rev-parse", "--git-common-dir")
		if commonErr != nil {
			var commonExitErr *exec.ExitError
			var detail string
			if errors.As(commonErr, &commonExitErr) {
				detail = strings.TrimSpace(string(commonExitErr.Stderr))
			}
			return false, bare, fmt.Errorf("git rev-parse --git-common-dir in %s: %w: %s",
				repoRoot, commonErr, detail)
		}
		// Strip ONLY the terminating newline: a --separate-git-dir path may
		// legitimately end in whitespace, and TrimSpace would point the loose-ref
		// observation at a nonexistent trimmed path, whose ENOENT then fabricates
		// exactly the confirmed absence this arm exists to prevent.
		commonDir := strings.TrimSuffix(string(commonOut), "\n")
		if !filepath.IsAbs(commonDir) {
			// Relative output is relative to the -C directory.
			commonDir = filepath.Join(repoRoot, commonDir)
		}
		loose := filepath.Join(commonDir, "refs", "heads", filepath.FromSlash(branch))
		fi, statErr := BoundedLstat(loose)
		switch {
		case statErr == nil && fi.IsDir():
			return false, bare, nil
		case statErr == nil:
			return false, bare, fmt.Errorf("git reports no ref refs/heads/%s in %s, but a loose ref file is present at %s and could not be read as a ref", branch, repoRoot, loose)
		case os.IsNotExist(statErr) || errors.Is(statErr, syscall.ENOTDIR):
			return false, bare, nil
		default:
			return false, bare, branchProbeStall(fmt.Errorf("stat %s: %w", loose, statErr))
		}
	}
	var stderrDetail string
	if exitErr != nil {
		stderrDetail = strings.TrimSpace(string(exitErr.Stderr))
	}
	return false, bare, fmt.Errorf("git show-ref refs/heads/%s in %s: %w: %s",
		branch, repoRoot, err, stderrDetail)
}

// DeleteLocalBranch force-deletes the local branch `branch` in the repo at
// `repoRoot`, but only if it verifiably exists. It reports whether a branch was
// actually deleted.
//
// It is the SOLE branch-deletion path of the factory reset (`af reset`, #1736):
// reset removes worktree directories via RemoveWorktreeDir, which deletes no
// branches, and then deletes branches ONLY through here. The caller
// enumerates exactly the branches AF created for its own sessions — live and
// archived — gated on GitWorktreeData.BranchCreatedByUs, so the user's own
// branches (master/main/their feature branches, and any branch a session merely
// reused) are never touched, even for a session whose worktree was still
// registered with git.
//
// A DETERMINATELY missing branch is not an error (idempotent: a second
// `af reset` is a clean no-op), and neither is a missing or de-git'd repo path —
// there is simply nothing left to prune. But a failed existence probe is
// returned as an error, never read as absence (#3243): the caller holds the
// only durable record naming this branch, and must retain it whenever the
// branch could not be confirmed gone. `git branch -D` force-deletes regardless
// of merge state, which is intended: AF session branches may be unmerged work
// the reset is deliberately discarding.
func DeleteLocalBranch(repoRoot, branch string) (bool, error) {
	// Reuse the probe's bare-layout determination rather than recomputing it
	// here: a second stat of <repoRoot>/.git + bare-layout probe pass
	// is fail-open if the bare metadata is lost between the probe and the
	// delete (HEAD/objects/refs renamed or removed), which would drop the
	// GIT_DIR pin and let `git -C repoRoot branch -D` discover an enclosing
	// repo and force-delete a same-named parent branch while the intended bare
	// ref survives. The probe already established the repo's layout; preserve
	// that identity for the deletion.
	exists, bare, err := localBranchExists(repoRoot, branch, os.Environ())
	if errors.Is(err, errNoRepository) {
		// Same collapse as LocalBranchExists: the deletion this gates only
		// runs on a verified exists, so a root git cannot see is the
		// documented "nothing left to prune", not an error.
		exists, bare, err = false, false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot establish whether branch %s exists in %s: %w", branch, repoRoot, err)
	}
	if !exists {
		return false, nil
	}
	// The deletion must run with the same sanitized environment as the
	// existence probe above: repoLocalGitEnvironment strips an inherited
	// GIT_DIR (a hook-launched daemon could otherwise redirect `git branch -D`
	// at a foreign repo and delete a same-named branch there while the intended
	// branch sits untouched), and a bare root pins GIT_DIR (absolute, matching
	// the probe) so the deletion acts on the bare root and not an enclosing
	// repo. A bare root has no .git child, so `git -C repoRoot branch -D`
	// without the pin would discover an enclosing repo and delete there.
	delEnv := append(repoLocalGitEnvironment(os.Environ()), "GIT_TERMINAL_PROMPT=0")
	if bare {
		absRepoRoot, err := filepath.Abs(repoRoot)
		if err != nil {
			return false, fmt.Errorf("resolve repo root %s: %w", repoRoot, err)
		}
		delEnv = append(delEnv, "GIT_DIR="+absRepoRoot)
	}
	// Bounded (#3096-equivalent for the branch-prune path): the same stalled-
	// filesystem hazard the worktree-removal half of this flow already bounds.
	// An unbounded `git branch -D` on a dead mount wedges `af reset` with no
	// completion time and no message; a bounded one fails clearly and the caller
	// (commands/reset.go) retains the session record in unverifiedBranches so a
	// re-run can revisit the branch. CombinedOutput so the error message carries
	// git's own diagnostic, matching the pre-fix error shape.
	if out, err := runBoundedBranchGit(repoRoot, delEnv, true, "branch", "-D", branch); err != nil {
		return false, fmt.Errorf("git branch -D %s in %s: %w: %s", branch, repoRoot, err, strings.TrimSpace(string(out)))
	}
	return true, nil
}
