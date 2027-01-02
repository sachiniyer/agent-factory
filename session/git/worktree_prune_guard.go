package git

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
)

// Deletion-boundary guards for `af sessions prune` (#5136 review). Prune
// deletes an archived worktree by the RECORD's pathname, which is not
// identity: an out-of-band move frees the path for an unrelated occupant, and
// a same-repo replacement survives even the bidirectional pointer binding —
// it points into the right metadata root and its registration answers back.
// These helpers add the checks the first cut lacked:
//
//   - the occupant's registered BRANCH must be the session's recorded branch
//     (repo-present mode; a repo-gone row is refused before either check),
//     and
//   - the worktree must carry no uncommitted content — the only copy of that
//     work, which the tombstone's kept-branch promise does not cover. That
//     includes IGNORED files: a gitignored .env in the archive exists nowhere
//     else either (#5136 Codex round 5).

// WorktreeDirtyFiles runs a bounded `git status --porcelain
// --untracked-files=normal --ignored` inside worktreePath and returns how many
// porcelain entries the tree carries. `normal` is the flag SnapshotAndPushBranch
// trusts for the untracked half (#2101): bare --porcelain honors
// status.showUntrackedFiles, and a worktree shares .git/config with its
// origin, so a user who hides untracked files would otherwise read a dirty
// tree as clean. --ignored adds the `!!` entries: an ignored file is still
// the only copy of itself — the kept branch cannot restore what it never
// tracked (#5136 Codex round 5). Any error — a dead gitdir, a stalled mount —
// is returned, so the caller fails closed instead of treating "unknown" as
// "clean".
func WorktreeDirtyFiles(worktreePath string) (int, error) {
	n, _, err := WorktreeDirtyEntries(worktreePath)
	return n, err
}

// pruneSamplePaths is how many offending paths a refusal names: enough to act
// on, not a dump.
const pruneSamplePaths = 3

// WorktreeDirtyEntries is WorktreeDirtyFiles plus the first few porcelain
// entries ("?? .env", "!! node_modules/") so a refusal can say what to clean.
func WorktreeDirtyEntries(worktreePath string) (int, []string, error) {
	// --no-optional-locks makes the probe a pure read: without it `git
	// status` opportunistically rewrites the worktree index's stat cache,
	// which would break slice 1's "af writes nothing anywhere" promise
	// (#5136 — the AF-home/archive byte-identical guarantee extends to the
	// repo's .git too). core.fsmonitor is unset explicitly: the lock
	// hint does NOT stop status consulting a configured fsmonitor hook or
	// builtin daemon, and that consultation can spawn the monitor or write
	// its cookie — a write this probe must not cause (#5136 Codex round 6).
	// --ignore-submodules=none overrides `submodule.<name>.ignore=all`:
	// without it a configured ignore swallows every change inside the
	// submodule, including unrecoverable work the kept branch does not have
	// (#5136 Codex round 7).
	// combined=true folds stderr into the read: an exit-0 status can still
	// print `warning: could not open directory` while leaving its traversal
	// INCOMPLETE — a read this probe must not report as clean (#5136 Codex
	// round 13). Every porcelain line carries the two-char XY field plus a
	// space; anything else is a diagnostic, and it means the answer is
	// unknown — fail closed, not "clean".
	out, err := runBoundedWorktreeGit(worktreePath, true, "--no-optional-locks",
		"-c", "core.fsmonitor=",
		"status", "--porcelain", "--untracked-files=normal", "--ignored",
		"--ignore-submodules=none")
	if err != nil {
		return 0, nil, err
	}
	dirty := 0
	var sample []string
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		if len(line) < 3 || line[2] != ' ' {
			return 0, nil, fmt.Errorf("git status reported an incomplete traversal of %s: %s", worktreePath, line)
		}
		dirty++
		if len(sample) < pruneSamplePaths {
			sample = append(sample, line)
		}
	}
	return dirty, sample, nil
}

// VerifyRegisteredWorktreeOccupantBranch is VerifyRegisteredWorktreeOccupant
// plus the session-identity half that check lacks: the registration binding
// proves the occupant belongs to repoPath, and this additionally requires the
// worktree's registered branch to be expectedBranch — the session record's
// own branch. A same-repo worktree parked at a recycled pathname binds to the
// right metadata but is on a different branch, and prune must refuse it:
// deleting it would destroy another session's checkout (#5136 Codex round 2).
// An empty expectedBranch means the record carries no branch to bind; the
// repo-level binding alone then decides, as before.
//
// listings, when non-nil, supplies the repository's worktree listing from a
// scan-wide memo instead of a fresh `git worktree list` — see WorktreeListings.
// Pass nil wherever the answer gates a deletion.
func VerifyRegisteredWorktreeOccupantBranch(listings *WorktreeListings, worktreePath, repoPath, expectedBranch string) error {
	if err := VerifyRegisteredWorktreeOccupant(worktreePath, repoPath); err != nil {
		return err
	}
	expectedBranch = strings.TrimSpace(expectedBranch)
	if expectedBranch == "" {
		return nil
	}
	out, err := listings.list(repoPath)
	if err != nil {
		return fmt.Errorf("could not list %s's worktrees to bind the occupant's branch: %w", repoPath, err)
	}
	branch, matched, err := worktreeListedBranchBounded(string(out), worktreePath)
	if err != nil {
		return err
	}
	if !matched {
		return worktreeIdentityMismatchf(
			"worktree %s binds into %s's metadata but is not in its registration listing — the occupant cannot be matched to a worktree record",
			worktreePath, repoPath)
	}
	if branch != "refs/heads/"+expectedBranch {
		return worktreeIdentityMismatchf(
			"registered occupant of %s is on branch %s, not this session's %s — the occupant belongs to a different session",
			worktreePath, strings.TrimPrefix(branch, "refs/heads/"), expectedBranch)
	}
	return nil
}

// WorktreeCommitsBeyondRepo counts commits reachable from the worktree's HEAD
// that are not reachable from the repo's current HEAD — the "did an agent
// already commit work here" question for a leftover whose recorded base commit
// af never persisted (#5503). The merge-base with the repo's HEAD stands in for
// the unrecorded cut point: a worktree still exactly where the create left it
// counts zero, one whose agent committed counts the new work, and one whose
// base moved out from under it (rebase, force-push) counts more than zero and
// therefore errs toward preservation. Every failure is an error out — the
// caller fails closed rather than reading "could not count" as "clean".
func WorktreeCommitsBeyondRepo(repoRoot, worktreePath string) (int, error) {
	head, err := runBoundedWorktreeGit(repoRoot, false, "--no-optional-locks", "rev-parse", "--verify", "HEAD")
	if err != nil {
		return 0, fmt.Errorf("could not resolve %s's HEAD: %w", repoRoot, err)
	}
	base, err := runBoundedWorktreeGit(worktreePath, true, "--no-optional-locks",
		"merge-base", "HEAD", strings.TrimSpace(string(head)))
	if err != nil {
		return 0, fmt.Errorf("could not merge-base %s against %s's HEAD: %w", worktreePath, repoRoot, err)
	}
	out, err := runBoundedWorktreeGit(worktreePath, true, "--no-optional-locks",
		"rev-list", "--count", strings.TrimSpace(string(base))+"..HEAD", "--")
	if err != nil {
		return 0, fmt.Errorf("could not count commits in %s beyond its merge-base: %w", worktreePath, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("could not parse commit count for %s: %w", worktreePath, err)
	}
	return n, nil
}

// WorktreeListings memoizes, for a read-only scan, the two git listings whose
// cost grows with the repository rather than with the row being judged: one
// `git worktree list --porcelain -z` per repository (#8988) and one
// `git count-objects -v` per object store (#8994). The worktree listing walks
// every registered worktree, so reading it once per judged row made a prune dry
// run cost rows × worktrees; count-objects checks every loose object against
// every pack — 16 s in a repository with 7,412 packs — and ran once per row
// although every worktree of a repository shares its object store.
//
// A memoized listing is a snapshot taken when the scan first needs it, so it is
// only fit for answers that are re-judged before anything irreversible happens —
// the dry run, and apply's plan, which re-judges every row under its own lock
// with a nil memo. A failed listing is remembered too: every row that needs it
// refuses with the same error instead of retrying a listing that already hit its
// deadline.
//
// The zero value is ready to use and safe for concurrent use: the dry run
// judges rows on several workers, and the first to need a listing reads it while
// the others that need the same one wait for that one answer; different
// listings read in parallel. A nil *WorktreeListings reads a fresh listing on
// every call.
type WorktreeListings struct {
	mu      sync.Mutex
	byRepo  map[string]*memoListing
	byStore map[string]*memoListing
}

type memoListing struct {
	once sync.Once
	out  []byte
	err  error
}

// memo returns the listing remembered under key in *table, reading it with read
// the first time. The map lock is held only to find the entry; the read runs
// under the entry's own Once, so one slow store does not hold up another.
func (l *WorktreeListings) memo(table *map[string]*memoListing, key string, read func() ([]byte, error)) ([]byte, error) {
	l.mu.Lock()
	if *table == nil {
		*table = map[string]*memoListing{}
	}
	entry, ok := (*table)[key]
	if !ok {
		entry = &memoListing{}
		(*table)[key] = entry
	}
	l.mu.Unlock()
	entry.once.Do(func() { entry.out, entry.err = read() })
	return entry.out, entry.err
}

func (l *WorktreeListings) list(repoPath string) ([]byte, error) {
	if l == nil {
		return readWorktreeListing(repoPath)
	}
	return l.memo(&l.byRepo, repoPath, func() ([]byte, error) { return readWorktreeListing(repoPath) })
}

// storeListing returns `git count-objects -v` for the object store at objects,
// run in worktreePath. The memo is keyed by the store, not by the worktree: the
// alternate lines it is read for are a function of the store alone, because
// relative entries of objects/info/alternates resolve against the store that
// lists them, GIT_ALTERNATE_OBJECT_DIRECTORIES and GIT_OBJECT_DIRECTORY are
// stripped from every bounded git (repositoryPathEnvironment), and no config key
// — per-worktree or not — adds an alternate. Only the listing is shared: the
// caller still walks every store path against its own session's roots.
func (l *WorktreeListings) storeListing(objects, worktreePath string) ([]byte, error) {
	if l == nil {
		return readObjectStoreListing(worktreePath)
	}
	return l.memo(&l.byStore, objects, func() ([]byte, error) { return readObjectStoreListing(worktreePath) })
}

// readObjectStoreListing is a var so a test can count the listings a scan reads.
var readObjectStoreListing = func(worktreePath string) ([]byte, error) {
	return runBoundedWorktreeGit(worktreePath, true, "--no-optional-locks", "-c", "core.quotePath=false", "count-objects", "-v")
}

// readWorktreeListing is a var so a test can count the listings a scan reads.
var readWorktreeListing = func(repoPath string) ([]byte, error) {
	return runBoundedWorktreeGit(repoPath, false, "--no-optional-locks", "worktree", "list", "--porcelain", "-z")
}
