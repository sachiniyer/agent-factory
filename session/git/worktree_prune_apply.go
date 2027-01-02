package git

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/internal/pathutil"
)

// Deletion-side guards for `af sessions prune --apply` (#5189). They run inside
// the SAME verdict the dry run uses, so a worktree the apply would refuse is
// never listed as reclaimable.

// archiveNonceFile is the af-owned marker stamped into a worktree's registration
// leaf at archive time. A leaf is recreated by `git worktree add`, which cannot
// reproduce a file af wrote into the original, so unlike a path, a branch name or
// a directory mtime the nonce is not a reusable spelling (#5189, Codex round 9).
const archiveNonceFile = "af-archive-nonce"

// legacyPredateMargin is how far BEFORE the archive time a nonce-less (legacy)
// registration leaf must have been created. A filesystem with coarse timestamps
// can give a re-created leaf the SAME mtime as the original, so "not after the
// archive" accepts it; requiring a margin larger than any real timestamp bucket
// (FAT keeps 2 seconds) makes a re-creation after the archive unable to pass.
const legacyPredateMargin = time.Minute

// StampArchiveNonce writes a fresh nonce into the registration leaf of the
// archived worktree and returns it. The caller records the same value on the
// session row.
func StampArchiveNonce(worktreePath string) (string, error) {
	leaf, err := registrationLeaf(worktreePath)
	if err != nil {
		return "", err
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	nonce := hex.EncodeToString(raw[:])
	if err := BoundedMutation("stamping "+leaf, []string{leaf}, func() error {
		return os.WriteFile(filepath.Join(leaf, archiveNonceFile), []byte(nonce+"\n"), 0o600)
	}); err != nil {
		return "", fmt.Errorf("could not stamp the archive occupant nonce: %w", err)
	}
	return nonce, nil
}

func registrationLeaf(worktreePath string) (string, error) {
	return boundedPointerCheckValue("regleaf", worktreePath, func(path string) (string, error) {
		return verifyWorktreePointerShape(path)
	})
}

// VerifyArchiveOccupant proves the worktree at worktreePath is the one that was
// archived. With a recorded nonce the leaf must carry exactly it; without one
// (an archive older than the nonce) the leaf must predate the archive by
// legacyPredateMargin. Either way the answer is an identity-mismatch error, and
// never "unknown ⇒ fine".
func VerifyArchiveOccupant(worktreePath, recordedNonce string, archivedAt time.Time) error {
	leaf, err := registrationLeaf(worktreePath)
	if err != nil {
		return err
	}
	if recordedNonce != "" {
		got, err := boundedReadFile(filepath.Join(leaf, archiveNonceFile))
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			// Unknown, not "no nonce": the read did not answer. Refuses all the same.
			return fmt.Errorf("could not read the archive nonce of %s: %w", worktreePath, err)
		case errors.Is(err, os.ErrNotExist):
			// A conclusive absence is the only "no nonce" verdict: the leaf is
			// provably not the stamped original.
			return worktreeIdentityMismatchf("worktree %s carries no archive nonce (%v) — it is not the archived original", worktreePath, err)
		case err != nil:
			// EIO/ESTALE/EACCES and friends are UNKNOWN, not mismatch — they
			// can heal, and the kill-side caller must keep retrying rather
			// than retiring the row needs-operator (#8265).
			return fmt.Errorf("could not read the archive nonce of %s: %w", worktreePath, err)
		}
		if strings.TrimSpace(string(got)) != recordedNonce {
			return worktreeIdentityMismatchf("worktree %s carries a different archive nonce — it is not the archived original", worktreePath)
		}
		return nil
	}
	st, err := BoundedLstat(leaf)
	if err != nil {
		return fmt.Errorf("could not stat worktree registration %s: %w", leaf, err)
	}
	if bound := archivedAt.Add(-legacyPredateMargin); st.ModTime().After(bound) {
		return worktreeIdentityMismatchf(
			"worktree %s has no archive nonce (archived before af stamped one) and its registration is not at least %s older than the archive, so it cannot be told from a re-created worktree",
			worktreePath, legacyPredateMargin)
	}
	return nil
}

// WorktreeUnrecoverableContent returns reasons the worktree holds content the
// kept branch cannot restore, or an error when that could not be established
// (callers fail closed on an error). Once a refusal stands it stops looking:
// every remaining check can only add more refusals or fail closed, so skipping
// them cannot change the verdict — and the object-storage walk below is the
// bounded-but-costly one (up to objectStorageScanTimeout) a fleet of refused
// rows would otherwise each pay (#6770). It is the dirty probe plus what
// `git status` cannot see:
//
//   - index entries flagged assume-unchanged (`h`) or skip-worktree (`S`/`s`):
//     status skips their content, so a modified file reads clean. One
//     `ls-files -v` read covers every non-`H` tag, without touching the index.
//   - ANY submodule. A worktree whose index contains a gitlink (mode 160000),
//     initialized or not, nested or not, is refused outright. The kept branch holds
//     only the gitlink's commit hash, while the submodule's objects and local files
//     can live in the tree, in the registration, or nowhere prune can see, and the
//     "is this submodule's content safe to delete" predicate kept meeting new
//     shapes (#5189, three P1s). Supporting submodule worktrees is a separate,
//     separately reviewed change.
//
// listings, when non-nil, is a read-only scan's memo (see WorktreeListings);
// pass nil wherever the answer gates a deletion.
func WorktreeUnrecoverableContent(listings *WorktreeListings, worktreePath string) ([]string, error) {
	var reasons []string
	dirty, dirtySample, err := WorktreeDirtyEntries(worktreePath)
	if err != nil {
		return nil, err
	}
	if dirty > 0 {
		reasons = append(reasons, fmt.Sprintf("%d uncommitted or ignored file(s) that the kept branch does not contain (%s) — commit, move or delete them, then re-run",
			dirty, sampleList(dirtySample, dirty)))
	}
	out, err := runBoundedWorktreeGit(worktreePath, true, "--no-optional-locks", "-c", "core.fsmonitor=", "ls-files", "-v", "-z")
	if err != nil {
		return nil, fmt.Errorf("could not read the index flags of %s: %w", worktreePath, err)
	}
	flagged := 0
	var flaggedSample []string
	for _, rec := range strings.Split(string(out), "\x00") {
		if rec == "" {
			continue
		}
		if len(rec) < 3 || rec[1] != ' ' {
			return nil, fmt.Errorf("git ls-files -v reported an unreadable record for %s: %q", worktreePath, rec)
		}
		if rec[0] != 'H' {
			flagged++
			if len(flaggedSample) < pruneSamplePaths {
				flaggedSample = append(flaggedSample, rec[2:])
			}
		}
	}
	if flagged > 0 {
		reasons = append(reasons, fmt.Sprintf("%d index entr(ies) flagged assume-unchanged or skip-worktree (%s) — git status cannot see their content, so it may not be on the kept branch; clear the flag (git update-index --no-assume-unchanged / --no-skip-worktree) and commit or discard the change",
			flagged, sampleList(flaggedSample, flagged)))
	}
	// ANY submodule is refused outright, and it is named HERE — another cheap
	// index read — rather than after the costly walk: without this a submodule
	// row would report only the object storage its .git happens to place under
	// a deleted root, which does not tell the user what actually must be
	// preserved or removed.
	subs, err := gitlinkPaths(worktreePath)
	if err != nil {
		return nil, err
	}
	if len(subs) > 0 {
		reasons = append(reasons, fmt.Sprintf("the worktree contains %d submodule(s) (%s) — pruning does not support submodules, because their objects and local files are not covered by the kept branch; remove the archive by hand after preserving them",
			len(subs), sampleList(firstN(subs, pruneSamplePaths), len(subs))))
	}
	// Anything a later step would refuse is refused HERE, before any mutation: a
	// locked registration (`git worktree lock`) is one that removal refuses after
	// the rename, which would strand a half-done prune.
	leaf, err := registrationLeaf(worktreePath)
	if err != nil {
		return nil, err
	}
	locked, err := BoundedPathExists(filepath.Join(leaf, "locked"))
	if err != nil {
		return nil, fmt.Errorf("could not tell whether %s is locked: %w", leaf, err)
	}
	if locked {
		reasons = append(reasons, "the worktree is locked (git worktree lock) — unlock it (git worktree unlock) and re-run")
	}
	// The verdict is already decided: everything below can only add refusals or
	// fail closed, never admit the row. Skip the costly evidence — the
	// object-storage walk and the store/gitlink probes — once a refusal stands.
	if len(reasons) > 0 {
		return reasons, nil
	}
	// The principle, not a list of shapes: prune deletes the worktree tree and its
	// registration leaf, so neither may hold ANY git object storage — however it got
	// there (absorbed, non-absorbed, retained after the gitlink was removed, a nested
	// repository). Four P1s were one class: objects hiding under a deleted root.
	storage, err := gitObjectStorageUnder(worktreePath)
	if err != nil {
		return nil, err
	}
	if len(storage) > 0 {
		reasons = append(reasons, fmt.Sprintf("git object storage lives inside what pruning deletes (%s) — its commits may exist nowhere else; pruning does not touch such worktrees, so preserve or relocate that repository first",
			sampleList(firstN(storage, pruneSamplePaths), len(storage))))
		return reasons, nil
	}
	// The same principle stated as a DEPENDENCY: every object store the kept
	// branch's repository depends on — its objects directory and the transitive
	// objects/info/alternates chain — must lie outside both deleted roots, whatever
	// it is named. (The shape scan above cannot see a store referenced by path.)
	deps, err := objectStoresInsideDeletedRoots(listings, worktreePath)
	if err != nil {
		return nil, err
	}
	if len(deps) > 0 {
		reasons = append(reasons, fmt.Sprintf("the kept branch's repository depends on an object store inside what pruning deletes (%s) — its objects would be destroyed; move that store out (or run `git repack -a -d` in the origin to make it self-contained) first",
			sampleList(firstN(deps, pruneSamplePaths), len(deps))))
	}
	return reasons, nil
}

func firstN(in []string, n int) []string {
	if len(in) > n {
		return in[:n]
	}
	return in
}

// gitlinkPaths lists the index's gitlink (mode 160000) paths.
func gitlinkPaths(dir string) ([]string, error) {
	out, err := runBoundedWorktreeGit(dir, true, "--no-optional-locks", "-c", "core.fsmonitor=", "ls-files", "-s", "-z")
	if err != nil {
		return nil, fmt.Errorf("could not list the gitlinks of %s: %w", dir, err)
	}
	var paths []string
	for _, rec := range strings.Split(string(out), "\x00") {
		if !strings.HasPrefix(rec, "160000 ") {
			continue
		}
		if _, path, ok := strings.Cut(rec, "\t"); ok {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// WorktreeHeadMatchesBranch proves the worktree's CURRENT HEAD is the kept
// branch's tip: HEAD must resolve to the same object as refs/heads/<branch> in
// the origin. It returns that object id for the intent record.
//
// This is a point-in-time check on HEAD alone: it does NOT prove every commit
// the worktree has ever held is on the kept branch. A commit made on a detached
// HEAD and then abandoned by a checkout back to the branch tip passes this
// guard while its only remaining reachability root (the leaf's logs/HEAD
// reflog) is what prune deletes. VerifyWorktreeHeadReflogRecoverable
// closes that gap.
func WorktreeHeadMatchesBranch(worktreePath, repoRoot, branch string) (string, error) {
	head, err := runBoundedWorktreeGit(worktreePath, false, "--no-optional-locks", "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", fmt.Errorf("could not resolve the worktree's HEAD: %w", err)
	}
	tip, err := runBoundedWorktreeGit(repoRoot, false, "--no-optional-locks", "rev-parse", "--verify", "refs/heads/"+branch)
	if err != nil {
		return "", fmt.Errorf("could not resolve branch %s in %s: %w", branch, repoRoot, err)
	}
	h, t := strings.TrimSpace(string(head)), strings.TrimSpace(string(tip))
	if h != t {
		return "", fmt.Errorf("the worktree is at %s but branch %s is at %s — the kept branch does not hold the worktree's commits", h, branch, t)
	}
	return h, nil
}

// zeroOID is the null object id git records as the old value of a reflog's
// first entry. It is 40 zeros for SHA-1 repos and a prefix of the 64-zero
// SHA-256 value, so a HasPrefix check covers both.
const zeroOID = "0000000000000000000000000000000000000000"

// VerifyWorktreeHeadReflogRecoverable proves the worktree's per-HEAD
// reflog (the registration leaf's logs/HEAD) holds no commit that exists
// only there. A commit made on a detached HEAD and then abandoned by a
// checkout back to the branch tip passes WorktreeHeadMatchesBranch — HEAD
// equals the tip again — while its only remaining reachability root may be
// this reflog, which prune deletes with the leaf; a later gc destroys the
// commit. This guard refuses such rows.
//
// Recoverability after the leaf is deleted rests on every root prune
// preserves: all refs in the repository — branches (the kept branch's tip
// among them), tags, remote-tracking refs and the rest of refs/, none of
// which prune deletes — plus the main worktree's HEAD and every value the
// kept branch's reflog has recorded, since that reflog survives with the
// branch. The leaf's own HEAD is NOT a root: prune deletes it with the
// leaf, so counting it (as `rev-list --all` would, for every worktree's
// HEAD) lets a currently-detached commit vouch for itself. A commit the
// worktree's HEAD merely visited — a detached checkout of main, the onto
// position an aborted rebase recorded — is recoverable from its ref and
// must not block the prune; a commit no root reaches exists only in the
// leaf reflog and still refuses.
//
// A commit dropped by `reset --hard` on the branch is recorded in the
// branch's own reflog (<repo>/.git/logs/refs/heads/<branch>), so it is not
// refused here.
func VerifyWorktreeHeadReflogRecoverable(worktreePath, repoRoot, branch string) error {
	leaf, err := registrationLeaf(worktreePath)
	if err != nil {
		return err
	}
	shas, err := readLeafHeadReflogSHAs(leaf)
	if err != nil {
		return fmt.Errorf("could not read the HEAD reflog of %s: %w", worktreePath, err)
	}
	if len(shas) == 0 {
		return nil
	}
	// A commit made on a detached HEAD and then abandoned is safe to prune
	// only if it is an ancestor of one of the surviving roots — not merely
	// if its exact hash appears in the branch reflog, which would refuse a
	// safe prune when an orphaned D was merged into a later branch tip M
	// that the reflog still records.
	refs, err := survivingRefRoots(repoRoot)
	if err != nil {
		return err
	}
	roots, err := branchReflogRoots(repoRoot, branch)
	if err != nil {
		return err
	}
	lost, err := leafReflogOnlyCommits(repoRoot, shas, refs, roots)
	if err != nil {
		return err
	}
	if len(lost) > 0 {
		return fmt.Errorf("the worktree's HEAD reflog references %s, which no ref reaches and the %s branch's reflog does not contain — commit it onto a branch, or discard it deliberately, then re-run", lost[0], branch)
	}
	return nil
}

// readLeafHeadReflogSHAs reads the registration leaf's per-worktree HEAD reflog
// (logs/HEAD) and returns every object id it records, old and new, deduplicated.
// A missing reflog file is not an error: it holds no entries to check.
func readLeafHeadReflogSHAs(leaf string) ([]string, error) {
	data, err := boundedReadFile(filepath.Join(leaf, "logs", "HEAD"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var shas []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		for _, sha := range fields[:2] {
			if strings.HasPrefix(sha, zeroOID) {
				continue
			}
			if !seen[sha] {
				seen[sha] = true
				shas = append(shas, sha)
			}
		}
	}
	return shas, nil
}

// branchReflogRoots returns the object ids the branch reflog has ever recorded
// as the branch's value (the new id of each entry). Every old value is the new
// value of the preceding entry, so this set covers every value the branch ref
// has ever pointed to — the recoverability roots gc keeps after the leaf is
// gone. The trailing -- keeps the refname a revision: in a bare origin a
// refname that exists as a path under refs/ could otherwise be read as a path
// filter and silently empty the root set (#6906, Codex).
func branchReflogRoots(repoRoot, branch string) ([]string, error) {
	out, err := runBoundedWorktreeGit(repoRoot, true, "--no-optional-locks", "log", "-g", "--format=%H", "refs/heads/"+branch, "--")
	if err != nil {
		return nil, fmt.Errorf("could not read the reflog of branch %s in %s: %w", branch, repoRoot, err)
	}
	var roots []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if len(line) == 40 || len(line) == 64 {
			if !seen[line] {
				seen[line] = true
				roots = append(roots, line)
			}
		}
	}
	return roots, nil
}

// survivingRefRoots returns every ref in the repository — roots gc keeps
// that prune never deletes. It runs in repoRoot, the main worktree, so the
// enumeration sees shared refs and this worktree's own per-worktree refs,
// never the leaf's: the leaf's HEAD and refs/worktree entries die with the
// leaf and must not count. Other worktrees' HEADs are likewise not counted
// — they can be pruned later, so a leaf must hand its commits to keepers
// that cannot be pruned away. Names, not object ids: a ref deleted between
// the listing and the traversal then fails to resolve, an error that
// refuses the row — unknown is never "safe".
func survivingRefRoots(repoRoot string) ([]string, error) {
	out, err := runBoundedWorktreeGit(repoRoot, false, "--no-optional-locks", "for-each-ref", "--format=%(refname)")
	if err != nil {
		return nil, fmt.Errorf("could not enumerate the refs of %s: %w", repoRoot, err)
	}
	var refs []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			refs = append(refs, line)
		}
	}
	return refs, nil
}

// leafReflogOnlyCommits returns the given leaf-reflog commits that exist
// ONLY in that reflog — the ones no surviving root reaches. `git rev-list
// <shas> --not <resolved HEAD> <refs> <reflog roots> --` prints exactly
// those: the main worktree's HEAD (when it resolves), every ref, and each
// kept-branch reflog value count as roots, and a single bounded traversal
// judges the whole reflog at once (one timeout for the verdict) rather
// than one `merge-base --is-ancestor` per SHA. The output is proportional
// to the commits that are actually unrecoverable — a positive `rev-list
// <roots>` would instead enumerate the repository's whole reachable
// history into a set the check then queries (#6903).
//
// Every argument must BE a revision, which is what the trailing --
// guarantees: without it, git reinterprets an argument that does not
// resolve — and everything after it — as path filters, silently narrowing
// the traversal until it reports nothing lost (#6906, Codex). A bare
// origin makes the trap literal: its root holds a HEAD file and a refs/
// tree, so a dangling HEAD or an unlucky object id is a valid path there.
func leafReflogOnlyCommits(repoRoot string, shas, refs, reflogRoots []string) ([]string, error) {
	args := append([]string{"--no-optional-locks", "rev-list"}, shas...)
	args = append(args, "--not")
	// HEAD counts as a root only when it resolves to a commit — a bare
	// origin's HEAD can name a branch nobody ever created — and the resolved
	// object id is passed rather than re-reading HEAD inside the traversal.
	// A HEAD that does not resolve is left out on purpose; passing the token
	// through would either error the whole check (non-bare) or, worse, become
	// the HEAD path filter described above (bare) and hide lost work.
	if head, err := runBoundedWorktreeGit(repoRoot, false,
		"--no-optional-locks", "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err == nil {
		args = append(args, strings.TrimSpace(string(head)))
	}
	args = append(args, refs...)
	args = append(args, reflogRoots...)
	// -- terminates the revision arguments: a leaf sha or reflog root whose
	// object is missing — or a ref deleted since survivingRefRoots listed it —
	// fails the command instead of silently narrowing it into a path filter.
	args = append(args, "--")
	out, err := runBoundedWorktreeGit(repoRoot, false, args...)
	if err != nil {
		return nil, fmt.Errorf("could not judge the reachability of the worktree's HEAD-reflog commits in %s: %w", repoRoot, err)
	}
	var lost []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if len(line) == 40 || len(line) == 64 {
			lost = append(lost, line)
		}
	}
	return lost, nil
}

// pruneNonceFile is stamped into the registration leaf just before prune records
// its intent, so a later resume can prove a leaf is the one prune meant to remove.
const pruneNonceFile = "af-prune-nonce"

// StampPruneNonce writes a fresh prune nonce into the worktree's registration leaf
// and returns the leaf's name (its directory under <repo>/.git/worktrees) and the
// nonce. Both go into the durable intent.
func StampPruneNonce(worktreePath string) (leafName, nonce string, err error) {
	leaf, err := registrationLeaf(worktreePath)
	if err != nil {
		return "", "", err
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", err
	}
	nonce = hex.EncodeToString(raw[:])
	// Creating a file bumps the leaf directory's mtime, and that mtime is the
	// evidence VerifyArchiveOccupant judges a legacy (nonce-less) archive by.
	// Capture it first and put it back, so stamping never alters the proof a later
	// check relies on (a resume that abandons and re-judges, for one). If the time
	// cannot be restored the stamp is withdrawn and prune refuses before touching
	// anything else.
	st, err := BoundedLstat(leaf)
	if err != nil {
		return "", "", fmt.Errorf("could not stat worktree registration %s: %w", leaf, err)
	}
	stamp := filepath.Join(leaf, pruneNonceFile)
	if err := BoundedMutation("stamping "+leaf, []string{leaf, worktreePath}, func() error {
		if err := os.WriteFile(stamp, []byte(nonce+"\n"), 0o600); err != nil {
			return fmt.Errorf("could not stamp the prune nonce: %w", err)
		}
		if err := os.Chtimes(leaf, st.ModTime(), st.ModTime()); err != nil {
			_ = os.Remove(stamp)
			_ = os.Chtimes(leaf, st.ModTime(), st.ModTime())
			return fmt.Errorf("could not preserve the registration's timestamp while stamping: %w", err)
		}
		return nil
	}); err != nil {
		return "", "", err
	}
	return filepath.Base(leaf), nonce, nil
}

// ErrRegistrationNotOurs marks a registration at the recorded leaf that is not
// the one prune recorded (a different worktree now occupies the name).
var ErrRegistrationNotOurs = fmt.Errorf("the registration at the recorded leaf is not the pruned worktree's")

// RemoveArchivedRegistrationLeaf removes the registration leaf prune recorded, and
// ONLY that leaf, and only when it still carries the recorded nonce. `git worktree
// prune` would drop every stale registration in the repository, including other
// sessions'; a path-only match would drop a replacement that now occupies the
// original path. A leaf already gone is success; one that does not match is left
// alone and reported as ErrRegistrationNotOurs; a locked one is refused.
func RemoveArchivedRegistrationLeaf(repoRoot, leafName, nonce string) error {
	if leafName == "" || nonce == "" || leafName != filepath.Base(leafName) {
		return fmt.Errorf("no recorded registration to remove")
	}
	// resolveRepoMetadataRoot does raw Lstat/EvalSymlinks/Stat/reads: bound it whole.
	meta, err := BoundedFSOp("resolving the metadata root of "+repoRoot, func() (string, error) { return resolveRepoMetadataRoot(repoRoot) })
	if err != nil {
		return err
	}
	leaf := filepath.Join(meta, "worktrees", leafName)
	if exists, err := BoundedPathExists(leaf); err != nil {
		return err
	} else if !exists {
		return nil
	}
	got, err := boundedReadFile(filepath.Join(leaf, pruneNonceFile))
	if err != nil || strings.TrimSpace(string(got)) != nonce {
		// An EMPTY directory holds nothing to lose and nothing to prove: a crash
		// (or a failed final rmdir) between removing the nonce and the directory
		// leaves exactly this, and the removal must be finishable. Anything that is
		// not provably empty and not provably ours is left alone.
		if empty, rerr := boundedDirIsEmpty(leaf); rerr != nil {
			return rerr
		} else if empty {
			return BoundedMutationWithin(pruneFSOpTimeout, "removing the empty "+leaf,
				[]string{leaf, LeafMutationKey(repoRoot, leafName)}, func() error { return os.Remove(leaf) })
		}
		return fmt.Errorf("%w (%s)", ErrRegistrationNotOurs, leaf)
	}
	locked, err := BoundedPathExists(filepath.Join(leaf, "locked"))
	if err != nil {
		return err
	}
	if locked {
		return fmt.Errorf("registration %s is locked — refusing to remove it", leaf)
	}
	// Captured by value: the removal may be abandoned at the bound and must not read
	// a package variable afterwards.
	inject := leafRemovalFailure
	return BoundedMutationWithin(10*pruneFSOpTimeout, "removing "+leaf,
		[]string{leaf, LeafMutationKey(repoRoot, leafName)}, func() error { return removeLeafIdentityLast(leaf, inject) })
}

func sampleList(sample []string, total int) string {
	out := strings.Join(sample, ", ")
	if total > len(sample) {
		out += fmt.Sprintf(", … +%d more", total-len(sample))
	}
	return out
}

// gitObjectStorageUnder reports git object storage inside either root prune
// deletes — the worktree tree and its registration leaf — at any depth:
//
//   - a git directory (a directory holding HEAD and an objects/ directory),
//   - a nested .git directory,
//   - a gitfile (.git file) whose target resolves inside either root.
//
// The worktree's own root .git pointer is exempt: it is the link to the main
// repository's object store (commondir), which prune does not touch. The walk
// follows no symlinks, containment is judged after EvalSymlinks, and any read error
// refuses (it is returned, and the caller fails closed).
func gitObjectStorageUnder(worktreePath string) ([]string, error) {
	type result struct {
		found []string
		err   error
	}
	done := make(chan result, 1)
	// The bounds and the test seam are read ONCE, here, and handed to the walk by
	// value. The walk goroutine can outlive this call (a directory read parked on a
	// stalled mount cannot be interrupted, so the bound abandons it), and it must
	// never read a package variable a later caller or test may change. The leak is
	// acceptable only because it is bounded by that stalled syscall: the goroutine
	// ends when the read returns, and holds nothing but its own copy of the limits.
	limits := objectStorageScanLimits{
		timeout:    objectStorageScanTimeout,
		maxEntries: objectStorageScanMaxEntries,
		hook:       objectStorageScanHook,
	}
	limits.deadline = time.Now().Add(limits.timeout)
	go func() {
		found, err := scanGitObjectStorage(worktreePath, limits)
		done <- result{found, err}
	}()
	select {
	case r := <-done:
		return r.found, r.err
	case <-time.After(limits.timeout):
		// A directory read parked on a stalled mount cannot be interrupted; the
		// answer is UNKNOWN, and unknown refuses.
		return nil, fmt.Errorf("scanning %s for git object storage did not finish within %s — the filesystem may be stalled", worktreePath, limits.timeout)
	}
}

// The scan is bounded in time and in entries; exceeding either is "unknown", which
// refuses. Vars so tests can exercise the bounds.
var (
	objectStorageScanTimeout    = 2 * time.Minute
	objectStorageScanMaxEntries = 5_000_000
	objectStorageScanHook       func()
)

// objectStorageScanLimits is everything the walk goroutine reads besides its
// arguments, captured by value when the scan starts.
type objectStorageScanLimits struct {
	timeout    time.Duration
	deadline   time.Time
	maxEntries int
	hook       func()
}

func scanGitObjectStorage(worktreePath string, limits objectStorageScanLimits) ([]string, error) {
	leaf, err := registrationLeaf(worktreePath)
	if err != nil {
		return nil, err
	}
	var roots []string
	for _, p := range []string{worktreePath, leaf} {
		real, err := boundedEvalSymlinks(p)
		if err != nil {
			return nil, fmt.Errorf("could not resolve %s: %w", p, err)
		}
		roots = append(roots, real)
	}
	var found []string
	entries := 0
	for _, root := range roots {
		rootPointer := filepath.Join(roots[0], ".git")
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if limits.hook != nil {
				limits.hook()
			}
			entries++
			if entries > limits.maxEntries {
				return fmt.Errorf("more than %d entries", limits.maxEntries)
			}
			if time.Now().After(limits.deadline) {
				return fmt.Errorf("deadline passed")
			}
			name := d.Name()
			switch {
			case d.IsDir() && name == ".git":
				found = append(found, path)
				return filepath.SkipDir
			case d.IsDir() && name == "objects":
				isGitDir, err := BoundedPathExists(filepath.Join(filepath.Dir(path), "HEAD"))
				if err != nil {
					return err
				}
				if isGitDir {
					found = append(found, filepath.Dir(path))
					return filepath.SkipDir
				}
			case !d.IsDir() && name == ".git" && path != rootPointer:
				target, err := gitfileTarget(path)
				if err != nil {
					return err
				}
				for _, r := range roots {
					if within(target, r) {
						found = append(found, path+" → "+target)
						break
					}
				}
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("could not scan %s for git object storage: %w", root, err)
		}
	}
	return found, nil
}

// gitfileTarget resolves the directory a gitfile points at ("gitdir: <path>"),
// relative to the gitfile's own directory, with symlinks resolved when the target
// exists.
func gitfileTarget(path string) (string, error) {
	head, err := boundedReadHead(path, 4096)
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace(string(head))
	rest, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return "", fmt.Errorf("%s is a .git file but not a gitdir pointer", path)
	}
	target := strings.TrimSpace(rest)
	// A relative target resolves the way git resolves it on access — against
	// the kernel's spelling of the gitfile's own directory, never lexically
	// (#8003 F2). The bounded eval keeps the resolution inside this scan's own
	// deadline discipline rather than an unbounded walk.
	if !filepath.IsAbs(target) {
		resolved, rerr := pathutil.ResolveRelativeTarget(filepath.Dir(path), target, boundedEvalSymlinks)
		if rerr != nil {
			return "", fmt.Errorf("%s names a relative gitdir %q but its directory cannot be resolved to its kernel spelling: %w", path, target, rerr)
		}
		target = resolved
	}
	target = filepath.Clean(target)
	if real, err := boundedEvalSymlinks(target); err == nil {
		return real, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return target, nil
}

// within reports whether path is dir or lies beneath it.
func within(path, dir string) bool {
	path, dir = filepath.Clean(path), filepath.Clean(dir)
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

// leafRemovalFailure is a test seam: called with each entry about to be removed,
// a non-nil return simulates the removal failing there.
var leafRemovalFailure func(entry string) error

// removeLeafIdentityLast deletes a registration leaf so that the evidence proving
// it is ours (the prune nonce) is removed LAST: everything else under the leaf
// goes first, then the nonce, then the empty directory. A removal that fails
// partway therefore leaves a leaf that still carries its identity, and a resume
// can prove it again and finish — a plain RemoveAll can delete the nonce early and
// strand the row incomplete forever (the fail-closed resume could not re-prove it).
func removeLeafIdentityLast(leaf string, inject func(entry string) error) error {
	entries, err := os.ReadDir(leaf)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == pruneNonceFile {
			continue
		}
		if inject != nil {
			if err := inject(e.Name()); err != nil {
				return err
			}
		}
		if err := os.RemoveAll(filepath.Join(leaf, e.Name())); err != nil {
			return err
		}
	}
	if inject != nil {
		if err := inject(pruneNonceFile); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(leaf, pruneNonceFile)); err != nil && !os.IsNotExist(err) {
		return err
	}
	if inject != nil {
		if err := inject("."); err != nil { // between the nonce and the final rmdir
			return err
		}
	}
	return os.Remove(leaf)
}
