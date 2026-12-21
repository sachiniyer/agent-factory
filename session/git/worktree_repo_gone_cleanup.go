package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// repoGoneCleanupRetainedTrees is the seam both cleanup paths run inside a
// deadline-bound worker: this file's repo-gone goroutine, and the plain kill's
// spawned worker in worktree_cleanup.go (#7928). Production always uses the real
// loop; tests substitute it to place a controlled stall inside the worker.
var repoGoneCleanupRetainedTrees = func(worktree *GitWorktree) error {
	return worktree.cleanupRetainedArchiveTrees()
}

// repoGoneCleanupInFlight is the process-local fence behind "at most one
// outstanding repo-gone cleanup worker per claimed root" (#7997 review). A
// worker abandoned at its deadline keeps the entry until it returns — on
// either side of the finalization checkpoint — so a retry cannot claim the
// same root and observe the half-renamed tree the abandoned worker is still
// inside.
//
// It is keyed on the root's directory identity rather than a pathname because
// the worker's own secure rename moves the root to a random private name no
// fence could anticipate; every later claim resolves whichever pathname the
// root currently answers at, and the identity is the one value all of those
// resolutions agree on. That also reaches a GitWorktree rebuilt from storage
// — the ghost path and a restored session both resolve the same durable
// record to the same identity — which an in-memory flag on g never could.
//
// It is deliberately NOT durable: a worker stuck forever in an
// uninterruptible syscall holds its entry until the process ends, which is
// the correct bound — the durable recovery record remains the cross-process
// retry handle either way, the same reasoning the retained-tree fence
// (worktree_archive_cleanup.go) already writes down.
var repoGoneCleanupInFlight = struct {
	sync.Mutex
	roots map[pathIdentity]struct{}
}{roots: make(map[pathIdentity]struct{})}

// repoGoneCleanupRootFenced is the advisory half of the root fence: claim
// resolution uses it to refuse a root an outstanding worker still owns. The
// authoritative half is the registration taken before the worker spawns —
// two claims that both pass this check can never start two workers, because
// the second claim itself is what this check refuses.
func repoGoneCleanupRootFenced(identity pathIdentity) bool {
	if identity == (pathIdentity{}) {
		return false
	}
	repoGoneCleanupInFlight.Lock()
	defer repoGoneCleanupInFlight.Unlock()
	_, ok := repoGoneCleanupInFlight.roots[identity]
	return ok
}

// claimRepoGoneCleanupRoot registers the root's identity for the worker about
// to run. The caller takes it on its own goroutine just before spawning, so
// the fence is armed before the deadline select exists: once armed it outlives
// every release of the claim below. The returned release belongs to the
// spawned worker alone — a caller deadline must not drop the fence, or the
// next retry would start a second worker on the same stalled root.
func claimRepoGoneCleanupRoot(identity pathIdentity) (release func(), fenced bool) {
	if identity == (pathIdentity{}) {
		return func() {}, false
	}
	repoGoneCleanupInFlight.Lock()
	defer repoGoneCleanupInFlight.Unlock()
	if _, ok := repoGoneCleanupInFlight.roots[identity]; ok {
		return nil, true
	}
	repoGoneCleanupInFlight.roots[identity] = struct{}{}
	return func() {
		repoGoneCleanupInFlight.Lock()
		delete(repoGoneCleanupInFlight.roots, identity)
		repoGoneCleanupInFlight.Unlock()
	}, false
}

// repoGoneCleanupRootFencedError is what a fenced claim gets: the root's
// cleanup is still running on a stalled or slow filesystem and a second claim
// of it was refused. It says only what this layer knows — whether and when the
// kill retries is the caller's policy to state.
func repoGoneCleanupRootFencedError(path string) error {
	return fmt.Errorf(
		"the repo-gone cleanup of %s is still running from an earlier attempt on a stalled or slow filesystem; refusing a second claim of the same root in this process",
		path)
}

// removeClaimedRepoGoneDirectory removes only the directory identified by the
// recovery claim. The parent and root are opened before the recursive walk, so a
// same-UID rename cannot redirect the walk to a replacement pathname. Every
// descendant and the final root entry use the copy mover's claim-rename-verify-
// unlink primitive; a changed entry is retained rather than reinterpreted.
func removeClaimedRepoGoneDirectory(
	path string,
	expected pathIdentity,
	expectedGeneration string,
	beforeRootRemoval func(string) error,
) error {
	parentPath := filepath.Dir(path)
	name := filepath.Base(path)
	parent, _, err := openDirectoryPathFollowingLinks(parentPath, "repo-gone cleanup parent")
	if err != nil {
		return err
	}
	defer parent.Close()

	directory, _, err := openDirectoryAt(parent, name, path, "repo-gone cleanup root")
	if err != nil {
		return err
	}
	defer directory.Close()
	openedIdentity, err := identityFromFile(directory)
	if err != nil {
		return fmt.Errorf("inspect opened repo-gone cleanup root %s: %w", path, err)
	}
	namedIdentity, err := identityAt(parent, name)
	if err != nil || !expected.same(openedIdentity) || !expected.same(namedIdentity) {
		return unverifiedCleanupError("refusing to remove repo-gone worktree %s because its claimed identity changed", path)
	}
	generation, err := cleanupGenerationFromFile(directory)
	if err != nil || generation != expectedGeneration || expectedGeneration == "" {
		return unverifiedCleanupError("refusing to remove repo-gone worktree %s because its durable generation changed", path)
	}

	repoGoneBeforeWriterReap(path)
	reapClaimedWorktreeWriters(path, expected)
	repoGoneBeforeRecursiveDelete(path)
	manifest, err := snapshotCopiedTree(directory, path)
	if err != nil {
		return recheckCleanupRoot(parent, name, path, expected, err)
	}
	if err := removeCopiedTree(directory, path, manifest, true); err != nil {
		return recheckCleanupRoot(parent, name, path, expected, err)
	}
	return removeCopiedEntryRestoringNameWithCheckpoint(parent, parentPath, copiedEntry{
		name: name, source: expected, directory: &copiedDirectory{},
	}, true, beforeRootRemoval)
}

// removeFinalizingRepoGoneRoot consumes only the empty root marker described by
// cleanup_finalizing. The descriptor walk had already removed and verified all
// children before that state was persisted. If the name is now absent, the
// original empty marker is gone. A replacement, changed generation, or surviving
// exact marker which has been repopulated remains an unresolved cleanup obligation.
func removeFinalizingRepoGoneRoot(
	path string,
	expected pathIdentity,
	expectedGeneration string,
	beforeRootRemoval func(string) error,
) error {
	parentPath := filepath.Dir(path)
	name := filepath.Base(path)
	parent, _, err := openDirectoryPathFollowingLinks(parentPath, "repo-gone finalization parent")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer parent.Close()

	identity, err := identityAt(parent, name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !expected.same(identity) {
		return unverifiedCleanupError("finalizing root %s no longer has its claimed identity", path)
	}
	directory, _, err := openDirectoryAt(parent, name, path, "repo-gone finalization root")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	generation, generationErr := cleanupGenerationFromFile(directory)
	if generationErr != nil {
		_ = directory.Close()
		return generationErr
	}
	if generation != expectedGeneration || expectedGeneration == "" {
		_ = directory.Close()
		return unverifiedCleanupError("finalizing root %s no longer has its claimed generation", path)
	}
	names, err := directoryNames(directory, path)
	_ = directory.Close()
	if err != nil {
		return err
	}
	if len(names) != 0 {
		return unverifiedCleanupError(
			"refusing to finish repo-gone cleanup because finalizing root %s was repopulated", path,
		)
	}
	return removeCopiedEntryRestoringNameWithCheckpoint(parent, parentPath, copiedEntry{
		name: name, source: expected, directory: &copiedDirectory{},
	}, true, beforeRootRemoval)
}

// CleanupClaimedRepoGone removes an archived worktree using the cleanup-only
// claim authorized before the kill's durable commit. The claim is checked after
// pane teardown, writers are reaped before deletion, and its identity stays
// claimed through an identity-anchored recursive delete. The origin is
// deliberately not probed again here: its absence was the pre-commit admission
// condition, while a returned origin is a separate directory that must not be
// able to strand an already committed kill.
func (g *GitWorktree) CleanupClaimedRepoGone(claim RelocationClaim) (CleanupState, error) {
	state, err, _ := g.cleanupClaimedRepoGone(claim)
	return state, err
}

// CleanupClaimedRepoGoneWithLateResult is the ghost-cleanup form. On a caller
// deadline, lateResult reports the descriptor worker's eventual result so the
// daemon can reconcile the persisted row instead of leaving a completed delete
// fenced forever. A nil channel means no worker outlived the call.
func (g *GitWorktree) CleanupClaimedRepoGoneWithLateResult(
	claim RelocationClaim,
) (CleanupState, error, <-chan error) {
	return g.cleanupClaimedRepoGone(claim)
}

func (g *GitWorktree) cleanupClaimedRepoGone(claim RelocationClaim) (CleanupState, error, <-chan error) {
	completed := false
	defer func() {
		if !completed {
			g.PreserveRelocationClaim(claim)
		}
	}()
	checkpoint := g.repoGoneFinalizationCheckpointSnapshot()
	if claim.cleanupFinalizing {
		// The finalizing root consumption runs inside the same deadline-bound
		// worker contract as the descriptor walk below: removeFinalizingRepoGoneRoot
		// issues raw unbounded syscalls (open/fstatat/fgetxattr/getdents/renameat2/
		// unlinkat) plus a synchronous durable checkpoint write, and a stalled
		// NFS/FUSE mount blocks each one indefinitely. Without a worker the kill
		// goroutine holds killsInFlight and the per-session op lock forever — the
		// #1917 wedge shape — so the caller must return at the deadline and leave
		// a late-result channel for ghost cleanup to reconcile.
		deleteDone := make(chan error, 1)
		// The root fence is armed here on the caller's goroutine, before the
		// deadline select exists: if the deadline below abandons the worker and
		// releases its claim, the fence is already the thing refusing further
		// claims of this root — on either side of the checkpoint.
		release, fenced := claimRepoGoneCleanupRoot(claim.identity)
		if fenced {
			return CleanupStateUnknown, repoGoneCleanupRootFencedError(claim.Path), nil
		}
		go func() {
			var err error
			returned := false
			defer func() {
				// The fence drops on the way out whether the body returned or
				// unwound — a dead worker can never touch the root again. But a
				// result is published only for a body that returned: a panic or
				// Goexit before then carries the zero err, which the caller
				// would read as CleanupSettled while the root is still on disk
				// (#8006 review N4). Abandoned callers fall to their deadline.
				release()
				if returned {
					deleteDone <- err
				}
			}()
			err = func() error {
				if !claim.cleanupRootGone {
					if err := removeFinalizingRepoGoneRoot(
						claim.Path, claim.identity, claim.cleanupGeneration,
						func(securedPath string) error {
							return g.checkpointRepoGoneFinalization(claim, securedPath, checkpoint)
						},
					); err != nil {
						return fmt.Errorf(
							"finish repo-gone cleanup root %s: %w", claim.Path, err,
						)
					}
					return g.completeRemovedRelocationClaim(claim)
				}
				return g.completeRepoGoneFinalization(claim)
			}()
			returned = true
		}()
		deadline, stopDeadline := repoGoneCleanupDeadline()
		defer stopDeadline()
		select {
		case err := <-deleteDone:
			if err != nil {
				return CleanupStateUnknown, err, nil
			}
		case <-deadline:
			// The worker may be stuck in an uninterruptible filesystem syscall and
			// cannot safely be killed. Its opened handles identify only the
			// claimed root, so it may finish in the background; the caller still
			// returns and the durable record remains the retry/recovery handle.
			// The worker keeps the root's process fence until it returns, so a
			// same-process retry is refused rather than admitted onto the tree
			// this worker may still be renaming or unlinking.
			g.markCleanupStalledWithClaim(&claim)
			completed = true
			return CleanupStateUnknown, fmt.Errorf(
				"repo-gone finalizing cleanup of %s did not finish within %s: %w",
				claim.Path, repoGoneCleanupTimeout, context.DeadlineExceeded,
			), deleteDone
		}
		completed = true
		return CleanupSettled, nil, nil
	}

	if err := g.RevalidateRelocationClaim(claim); err != nil {
		return CleanupStateUnknown, fmt.Errorf("cannot authorize repo-gone cleanup: %w", err), nil
	}
	if err := g.cancelAndWaitHooks(); err != nil {
		return CleanupStateUnknown, fmt.Errorf(
			"cannot remove repo-gone worktree while post-worktree hooks may still be writing: %w", err,
		), nil
	}
	deleteDone := make(chan error, 1)
	release, fenced := claimRepoGoneCleanupRoot(claim.identity)
	if fenced {
		return CleanupStateUnknown, repoGoneCleanupRootFencedError(claim.Path), nil
	}
	// Seams read at spawn: the deadline may abandon this worker.
	cleanupRetained, removeDirectory := repoGoneCleanupRetainedTrees, repoGoneRemoveDirectory
	go func() {
		var err error
		returned := false
		defer func() {
			// The fence drops on the way out whether the body returned or
			// unwound — a dead worker can never touch the root again. But a
			// result is published only for a body that returned: a panic or
			// Goexit before then carries the zero err, which the caller would
			// read as CleanupSettled while the root is still on disk (#8006
			// review N4). Abandoned callers fall to their deadline.
			release()
			if returned {
				deleteDone <- err
			}
		}()
		err = func() error {
			// Current archives may carry complete retained source trees for
			// files the published copy could not read. Consume those handles
			// and the primary archive inside one deadline-bound transaction.
			//
			// The retained phase runs under the shared per-tree fence
			// (worktree_archive_cleanup.go): if this worker is itself abandoned
			// at the deadline mid-tree, a later attempt's retained cleanup —
			// this path's own retry or the plain kill's — refuses fast instead
			// of stacking a second worker onto the same stalled tree (#7928
			// review R2).
			if err := runRetainedCleanupClaimed(g, cleanupRetained); err != nil {
				return fmt.Errorf("remove retained archive trees before repo-gone cleanup: %w", err)
			}
			if err := g.RevalidateRelocationClaim(claim); err != nil {
				return fmt.Errorf("repo-gone cleanup identity changed before reaping writers: %w", err)
			}
			if err := removeDirectory(claim.Path, claim.identity, claim.cleanupGeneration, func(securedPath string) error {
				return g.checkpointRepoGoneFinalization(claim, securedPath, checkpoint)
			}); err != nil {
				return err
			}
			return g.completeRemovedRelocationClaim(claim)
		}()
		returned = true
	}()
	deadline, stopDeadline := repoGoneCleanupDeadline()
	defer stopDeadline()
	select {
	case err := <-deleteDone:
		if err != nil {
			revalidationErr := g.RevalidateRelocationClaim(claim)
			return CleanupStateUnknown, errors.Join(
				fmt.Errorf("failed to remove repo-gone worktree %s: %w", claim.Path, err),
				revalidationErr,
			), nil
		}
	case <-deadline:
		// The worker may be stuck in an uninterruptible filesystem syscall and
		// cannot safely be killed. Its opened handles identify only the claimed
		// tree, so it may finish in the background; the caller still returns and
		// the durable record remains the retry/manual-recovery handle. The
		// worker keeps the root's process fence until it returns, so a
		// same-process retry is refused rather than admitted onto the tree
		// this worker may still be renaming or unlinking.
		g.markCleanupStalledWithClaim(&claim)
		completed = true
		return CleanupStateUnknown, fmt.Errorf(
			"repo-gone recursive deletion of %s did not finish within %s: %w",
			claim.Path, repoGoneCleanupTimeout, context.DeadlineExceeded,
		), deleteDone
	}
	completed = true
	return CleanupSettled, nil, nil
}

func reapClaimedWorktreeWriters(path string, expected pathIdentity) {
	repoGoneReapMatching(path, func(pid int) bool {
		cwd, _, ok := repoGoneOpenWorkingDir(pid)
		if !ok {
			return false
		}
		defer cwd.Close()
		return openedDirectoryAtOrUnder(cwd, expected)
	})
}

func openedDirectoryAtOrUnder(directory *os.File, expected pathIdentity) bool {
	current, _, err := openDirectoryAt(directory, ".", "", "process working")
	if err != nil {
		return false
	}
	for {
		identity, err := identityFromFile(current)
		if err != nil {
			_ = current.Close()
			return false
		}
		if expected.same(identity) {
			_ = current.Close()
			return true
		}
		parent, _, err := openDirectoryAt(current, "..", "", "process working parent")
		if err != nil {
			_ = current.Close()
			return false
		}
		parentIdentity, err := identityFromFile(parent)
		_ = current.Close()
		if err != nil {
			_ = parent.Close()
			return false
		}
		if identity.same(parentIdentity) {
			_ = parent.Close()
			return false
		}
		current = parent
	}
}
