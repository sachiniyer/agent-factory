package git

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sachiniyer/agent-factory/internal/pathutil"
)

const cleanupGenerationXattr = "user.agent-factory.cleanup-generation"

var cleanupGenerationInstall = installCleanupGeneration
var cleanupGenerationRead = unix.Fgetxattr

// probeRepoGoneOrigin applies restore's repository-validity rule. Its caller
// supplies a hard outer deadline covering both the context-aware Git probe and
// the affirmative metadata lookup needed to distinguish an absent `.git` entry
// from an unreadable one. A missing or answered non-Git directory is gone; an
// unreadable path or timed-out probe is unknown and must fail closed.
func probeRepoGoneOrigin(ctx context.Context, worktree *GitWorktree) error {
	if worktree.repoPath == "" {
		return fmt.Errorf("%w: repo path is empty", ErrRepoGone)
	}
	commandEnv := append(repositoryPathEnvironment(os.Environ()), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	bare, bareErr := worktree.runGitCommandContextWithEnvironment(
		ctx, worktree.repoPath, commandEnv, "rev-parse", "--is-bare-repository",
	)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if bareErr == nil && strings.TrimSpace(bare) == "true" {
		gitDir, err := worktree.runGitCommandContextWithEnvironment(
			ctx, worktree.repoPath, commandEnv, "rev-parse", "--absolute-git-dir",
		)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		}
		recorded, err := os.Stat(worktree.repoPath)
		if err != nil {
			return fmt.Errorf("inspect recorded bare repository root: %w", err)
		}
		// Git terminates the path record with a newline. Preserve spaces and tabs,
		// which are valid final bytes in a repository directory name.
		resolvedPath := strings.TrimSuffix(gitDir, "\n")
		resolved, err := os.Stat(resolvedPath)
		if err != nil {
			return fmt.Errorf("inspect bare Git repository root %s: %w", resolvedPath, err)
		}
		if !os.SameFile(recorded, resolved) {
			return fmt.Errorf(
				"%w: recorded bare origin %s resolves to metadata at %s",
				ErrRepoGone, worktree.repoPath, resolvedPath,
			)
		}
		return nil
	}
	topLevel, err := worktree.runGitCommandContextWithEnvironment(
		ctx, worktree.repoPath, commandEnv, "rev-parse", "--show-toplevel",
	)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if definitiveMissingRepository(err) {
			return fmt.Errorf("%w: %s: %v", ErrRepoGone, worktree.repoPath, err)
		}
		if definitiveNonGitRepository(err, commandEnv) {
			repoInfo, repoErr := os.Stat(worktree.repoPath)
			switch {
			case errors.Is(repoErr, os.ErrNotExist):
				return fmt.Errorf("%w: %s is no longer present: %v", ErrRepoGone, worktree.repoPath, err)
			case repoErr != nil:
				return errors.Join(err, fmt.Errorf("inspect repository root: %w", repoErr))
			case !repoInfo.IsDir():
				return fmt.Errorf("%w: %s is no longer a directory: %v", ErrRepoGone, worktree.repoPath, err)
			}
			_, metadataErr := os.Lstat(filepath.Join(worktree.repoPath, ".git"))
			switch {
			case errors.Is(metadataErr, os.ErrNotExist):
				return fmt.Errorf("%w: %s is no longer a git repository: %v", ErrRepoGone, worktree.repoPath, err)
			case metadataErr != nil:
				return errors.Join(err, fmt.Errorf("inspect repository metadata: %w", metadataErr))
			}
		}
		return err
	}
	recorded, err := os.Stat(worktree.repoPath)
	if err != nil {
		return fmt.Errorf("inspect recorded repository root: %w", err)
	}
	resolvedPath := strings.TrimSuffix(topLevel, "\n")
	resolved, err := os.Stat(resolvedPath)
	if err != nil {
		return fmt.Errorf("inspect Git repository root %s: %w", resolvedPath, err)
	}
	if !os.SameFile(recorded, resolved) {
		return fmt.Errorf(
			"%w: recorded origin %s resolves through ancestor repository %s",
			ErrRepoGone, worktree.repoPath, resolvedPath,
		)
	}
	return nil
}

// definitiveMissingRepository recognizes only Git's C-locale failure to enter
// the requested root. Permission, safe-directory, command-start and every other
// operational error remain unknown and cannot authorize deletion.
func definitiveMissingRepository(probeErr error) bool {
	var exitErr *exec.ExitError
	if !errors.As(probeErr, &exitErr) {
		return false
	}
	diagnostic := strings.TrimSpace(string(exitErr.Stderr))
	return strings.Contains(diagnostic, "cannot change to") &&
		(strings.HasSuffix(diagnostic, ": No such file or directory") ||
			strings.HasSuffix(diagnostic, ": Not a directory"))
}

// definitiveNonGitRepository accepts only Git's stable outside-repository
// answer. The caller separately proves that the recorded root has no `.git`
// entry; the same Git diagnostic is also emitted for unreadable metadata and
// therefore is not sufficient deletion authority by itself.
func definitiveNonGitRepository(probeErr error, commandEnv []string) bool {
	var exitErr *exec.ExitError
	if !errors.As(probeErr, &exitErr) ||
		!(strings.Contains(string(exitErr.Stderr), "not a git repository (or any of the parent directories)") ||
			strings.Contains(string(exitErr.Stderr), "not a git repository (or any parent up to mount point")) ||
		environmentContainsName(commandEnv, "GIT_DIR") {
		return false
	}
	return true
}

func environmentContainsName(environment []string, wanted string) bool {
	for _, entry := range environment {
		name, _, ok := strings.Cut(entry, "=")
		if ok && name == wanted {
			return true
		}
	}
	return false
}

var repoGoneOriginProbe = probeRepoGoneOrigin
var repoGoneOriginProbeAfterUnpublish = func() {}

type repoGoneOriginProbeFlight struct {
	done           chan struct{}
	err            error
	cancel         context.CancelFunc
	afterUnpublish func()
	// timedOut distinguishes a healthy shared in-flight probe from a worker
	// which already exceeded an outer deadline and remains fenced until exit.
	timedOut bool
	waiters  int
}

var repoGoneOriginProbeFlights = struct {
	sync.Mutex
	byPath map[string]*repoGoneOriginProbeFlight
}{byPath: make(map[string]*repoGoneOriginProbeFlight)}

func boundedRepoGoneOriginProbe(worktree *GitWorktree) error {
	flight, err := startRepoGoneOriginProbe(worktree)
	if err != nil {
		return err
	}
	return waitForRepoGoneOriginProbe(worktree.repoPath, flight)
}

// startRepoGoneOriginProbe publishes the per-path probe flight — or joins the
// healthy one already running — and returns it without waiting on it. Starting
// and waiting were always two concerns (waitForRepoGoneOriginProbe has been its
// own function since the fence landed); naming the first half lets a caller
// observe a probe that is genuinely in flight before the deadline that must
// cancel it is armed, which is what the process-cancellation test needs to stop
// racing its own setup (#3759).
func startRepoGoneOriginProbe(worktree *GitWorktree) (*repoGoneOriginProbeFlight, error) {
	repoGoneOriginProbeFlights.Lock()
	if active := repoGoneOriginProbeFlights.byPath[worktree.repoPath]; active != nil {
		if !active.timedOut {
			active.waiters++
			repoGoneOriginProbeFlights.Unlock()
			return active, nil
		}
		repoGoneOriginProbeFlights.Unlock()
		return nil, fmt.Errorf(
			"origin repository check for %s is still running after an earlier deadline: %w",
			worktree.repoPath, context.DeadlineExceeded,
		)
	}
	ctx, cancel := context.WithCancel(context.Background())
	flight := &repoGoneOriginProbeFlight{
		done: make(chan struct{}), cancel: cancel, waiters: 1,
		afterUnpublish: repoGoneOriginProbeAfterUnpublish,
	}
	repoGoneOriginProbeFlights.byPath[worktree.repoPath] = flight
	repoGoneOriginProbeFlights.Unlock()
	probe := repoGoneOriginProbe // seam read at spawn: the flight may be abandoned
	go func() {
		flight.err = probe(ctx, worktree)
		cancel()
		repoGoneOriginProbeFlights.Lock()
		if repoGoneOriginProbeFlights.byPath[worktree.repoPath] == flight {
			delete(repoGoneOriginProbeFlights.byPath, worktree.repoPath)
		}
		close(flight.done)
		repoGoneOriginProbeFlights.Unlock()
		flight.afterUnpublish()
	}()
	return flight, nil
}

func waitForRepoGoneOriginProbe(repoPath string, flight *repoGoneOriginProbeFlight) error {
	timer := time.NewTimer(relocationIdentityTimeout.Load())
	defer timer.Stop()
	select {
	case <-flight.done:
		return flight.err
	case <-timer.C:
		repoGoneOriginProbeFlights.Lock()
		if repoGoneOriginProbeFlights.byPath[repoPath] == flight {
			flight.timedOut = true
			flight.cancel()
			repoGoneOriginProbeFlights.Unlock()
			return fmt.Errorf(
				"timed out after %s while checking origin repository %s: %w",
				relocationIdentityTimeout.Load(), repoPath, context.DeadlineExceeded,
			)
		}
		repoGoneOriginProbeFlights.Unlock()
		<-flight.done
		return flight.err
	}
}

type cleanupPathInspection struct {
	identity   pathIdentity
	generation string
	empty      bool
}

func inspectRelocationCleanupIdentity(path string) (cleanupPathInspection, error) {
	return inspectRelocationCleanupPath(path, false)
}

func inspectFinalizingCleanupIdentity(path string) (cleanupPathInspection, error) {
	return inspectRelocationCleanupPath(path, true)
}

func inspectRelocationCleanupPath(path string, inspectEmpty bool) (cleanupPathInspection, error) {
	base, err := relocationPathIdentity(path)
	if err != nil {
		return cleanupPathInspection{}, err
	}
	parentPath := filepath.Dir(path)
	name := filepath.Base(path)
	parent, _, err := openDirectoryPathFollowingLinks(parentPath, "cleanup identity parent")
	if err != nil {
		return cleanupPathInspection{}, err
	}
	defer parent.Close()
	directory, _, err := openDirectoryAt(parent, name, path, "cleanup identity root")
	if err != nil {
		return cleanupPathInspection{}, err
	}
	defer directory.Close()
	opened, err := identityFromFile(directory)
	if err != nil {
		return cleanupPathInspection{}, err
	}
	named, err := identityAt(parent, name)
	if err != nil || !base.same(opened) || !base.same(named) {
		return cleanupPathInspection{}, unverifiedCleanupError(
			"cleanup path %s changed while its durable generation was inspected", path,
		)
	}
	generation, err := cleanupGenerationFromFile(directory)
	if err != nil {
		return cleanupPathInspection{}, err
	}
	empty := false
	if inspectEmpty {
		names, err := directoryNames(directory, path)
		if err != nil {
			return cleanupPathInspection{}, err
		}
		empty = len(names) == 0
	}
	return cleanupPathInspection{identity: opened, generation: generation, empty: empty}, nil
}

func boundedRelocationCleanupIdentity(path string) (cleanupPathInspection, error) {
	return boundedRelocationCleanupInspection(path, inspectRelocationCleanupIdentity)
}

func boundedFinalizingCleanupIdentity(path string) (cleanupPathInspection, error) {
	return boundedRelocationCleanupInspection(path, inspectFinalizingCleanupIdentity)
}

// cleanupInspectionFlight dedupes concurrent cleanup-identity inspections of
// one path and latches after a deadline so retries cannot accumulate workers
// against a stalled mount — the same per-path fence boundedRepoGoneOriginProbe
// and boundedPointerCheck carry (#6267). The worker's raw syscalls are not
// context-aware, so the latch — refuse new callers until the stuck worker
// finally returns and unpublishes itself — is the containment.
//
// The two inspection kinds share one map keyed by path alone: their results
// differ only in the `empty` field, which a caller joining the other kind's
// healthy flight may read as "not verified empty" — the fail-closed answer
// for a removal check — while every other field names the same path's
// identity.
type cleanupInspectionFlight struct {
	done       chan struct{}
	inspection cleanupPathInspection
	err        error
	// timedOut distinguishes a healthy shared in-flight probe from a worker
	// which already exceeded an outer deadline and remains fenced until exit.
	timedOut bool
}

var cleanupInspectionFlights = struct {
	sync.Mutex
	byPath map[string]*cleanupInspectionFlight
}{byPath: make(map[string]*cleanupInspectionFlight)}

func boundedRelocationCleanupInspection(
	path string,
	inspect func(string) (cleanupPathInspection, error),
) (cleanupPathInspection, error) {
	cleanupInspectionFlights.Lock()
	if active := cleanupInspectionFlights.byPath[path]; active != nil {
		if active.timedOut {
			cleanupInspectionFlights.Unlock()
			return cleanupPathInspection{}, fmt.Errorf(
				"cleanup identity check at %s is still running after an earlier deadline: %w",
				path, context.DeadlineExceeded,
			)
		}
		cleanupInspectionFlights.Unlock()
		return waitForCleanupInspectionFlight(path, active)
	}
	flight := &cleanupInspectionFlight{done: make(chan struct{})}
	cleanupInspectionFlights.byPath[path] = flight
	cleanupInspectionFlights.Unlock()
	go func() {
		flight.inspection, flight.err = inspect(path)
		cleanupInspectionFlights.Lock()
		if cleanupInspectionFlights.byPath[path] == flight {
			delete(cleanupInspectionFlights.byPath, path)
		}
		close(flight.done)
		cleanupInspectionFlights.Unlock()
	}()
	return waitForCleanupInspectionFlight(path, flight)
}

func waitForCleanupInspectionFlight(path string, flight *cleanupInspectionFlight) (cleanupPathInspection, error) {
	timer := time.NewTimer(relocationIdentityTimeout.Load())
	defer timer.Stop()
	select {
	case <-flight.done:
		return flight.inspection, flight.err
	case <-timer.C:
		cleanupInspectionFlights.Lock()
		if cleanupInspectionFlights.byPath[path] == flight {
			flight.timedOut = true
			cleanupInspectionFlights.Unlock()
			return cleanupPathInspection{}, fmt.Errorf(
				"timed out after %s while checking cleanup identity at %s: %w",
				relocationIdentityTimeout.Load(), path, context.DeadlineExceeded,
			)
		}
		cleanupInspectionFlights.Unlock()
		<-flight.done
		return flight.inspection, flight.err
	}
}

type cleanupGenerationInstallFlight struct {
	done           chan struct{}
	generation     string
	err            error
	afterUnpublish func()
}

var cleanupGenerationInstallFlights = struct {
	sync.Mutex
	byPath map[string]*cleanupGenerationInstallFlight
}{byPath: make(map[string]*cleanupGenerationInstallFlight)}

var cleanupGenerationInstallAfterUnpublish = func() {}

func boundedCleanupGenerationInstall(path string, expected pathIdentity) (string, error) {
	cleanupGenerationInstallFlights.Lock()
	if cleanupGenerationInstallFlights.byPath[path] != nil {
		cleanupGenerationInstallFlights.Unlock()
		return "", fmt.Errorf(
			"cleanup generation installation for %s is still running after an earlier deadline: %w",
			path, context.DeadlineExceeded,
		)
	}
	flight := &cleanupGenerationInstallFlight{
		done: make(chan struct{}), afterUnpublish: cleanupGenerationInstallAfterUnpublish,
	}
	cleanupGenerationInstallFlights.byPath[path] = flight
	cleanupGenerationInstallFlights.Unlock()
	install := cleanupGenerationInstall // seam read at spawn: the flight may be abandoned
	go func() {
		flight.generation, flight.err = install(path, expected)
		cleanupGenerationInstallFlights.Lock()
		if cleanupGenerationInstallFlights.byPath[path] == flight {
			delete(cleanupGenerationInstallFlights.byPath, path)
		}
		close(flight.done)
		cleanupGenerationInstallFlights.Unlock()
		flight.afterUnpublish()
	}()
	timer := time.NewTimer(relocationIdentityTimeout.Load())
	defer timer.Stop()
	select {
	case <-flight.done:
		return flight.generation, flight.err
	case <-timer.C:
		cleanupGenerationInstallFlights.Lock()
		if cleanupGenerationInstallFlights.byPath[path] != flight {
			cleanupGenerationInstallFlights.Unlock()
			<-flight.done
			return flight.generation, flight.err
		}
		cleanupGenerationInstallFlights.Unlock()
		return "", fmt.Errorf(
			"timed out after %s while installing cleanup generation at %s: %w",
			relocationIdentityTimeout.Load(), path, context.DeadlineExceeded,
		)
	}
}

func installCleanupGeneration(path string, expected pathIdentity) (string, error) {
	parentPath := filepath.Dir(path)
	name := filepath.Base(path)
	parent, _, err := openDirectoryPathFollowingLinks(parentPath, "cleanup generation parent")
	if err != nil {
		return "", err
	}
	defer parent.Close()
	directory, _, err := openDirectoryAt(parent, name, path, "cleanup generation root")
	if err != nil {
		return "", err
	}
	defer directory.Close()
	opened, err := identityFromFile(directory)
	if err != nil {
		return "", err
	}
	named, err := identityAt(parent, name)
	if err != nil || !expected.same(opened) || !expected.same(named) {
		return "", unverifiedCleanupError("cleanup path %s changed before its generation was installed", path)
	}
	if generation, err := cleanupGenerationFromFile(directory); err == nil {
		if err := directory.Sync(); err != nil {
			return "", fmt.Errorf("make existing cleanup identity durable on %s: %w", path, err)
		}
		return generation, nil
	} else if !isXattrVanished(err) {
		return "", fmt.Errorf("inspect existing cleanup identity on %s: %w", path, err)
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate cleanup identity for %s: %w", path, err)
	}
	generation := hex.EncodeToString(random)
	if err := setCleanupGenerationCreate(int(directory.Fd()), cleanupGenerationXattr, []byte(generation)); err != nil {
		if !errors.Is(err, unix.EEXIST) {
			return "", fmt.Errorf("store cleanup identity on %s: %w", path, err)
		}
	}
	generation, err = cleanupGenerationFromFile(directory)
	if err != nil {
		return "", fmt.Errorf("verify stored cleanup identity on %s: %w", path, err)
	}
	if err := directory.Sync(); err != nil {
		return "", fmt.Errorf("make cleanup identity durable on %s: %w", path, err)
	}
	return generation, nil
}

func cleanupGenerationFromFile(directory *os.File) (string, error) {
	size, err := cleanupGenerationRead(int(directory.Fd()), cleanupGenerationXattr, nil)
	if err != nil {
		return "", fmt.Errorf("read durable cleanup generation: %w", err)
	}
	if size <= 0 || size > 128 {
		return "", fmt.Errorf("durable cleanup generation has invalid size %d", size)
	}
	value := make([]byte, size)
	read, err := cleanupGenerationRead(int(directory.Fd()), cleanupGenerationXattr, value)
	if err != nil {
		return "", fmt.Errorf("read durable cleanup generation: %w", err)
	}
	if read != size || read <= 0 {
		return "", fmt.Errorf(
			"durable cleanup generation changed size while it was read: queried %d bytes, read %d",
			size, read,
		)
	}
	if !validCleanupGeneration(value[:read]) {
		return "", fmt.Errorf("durable cleanup generation is not a 32-character lowercase hexadecimal value")
	}
	return string(value[:read]), nil
}

func validCleanupGeneration(value []byte) bool {
	if len(value) != 32 {
		return false
	}
	for _, digit := range value {
		if (digit < '0' || digit > '9') && (digit < 'a' || digit > 'f') {
			return false
		}
	}
	return true
}

func validatedCleanupPathIdentity(path, expectedGeneration string) (pathIdentity, error) {
	if expectedGeneration == "" {
		return pathIdentity{}, fmt.Errorf("cleanup record has no durable directory generation")
	}
	inspection, err := boundedRelocationCleanupIdentity(path)
	if err != nil {
		return pathIdentity{}, err
	}
	if inspection.generation != expectedGeneration {
		return pathIdentity{}, unverifiedCleanupError(
			"cleanup path %s has a different durable directory generation", path,
		)
	}
	return inspection.identity, nil
}

func requireCleanupPathIdentity(path string, expected pathIdentity, expectedGeneration string) error {
	identity, err := validatedCleanupPathIdentity(path, expectedGeneration)
	if err != nil {
		return err
	}
	if !expected.same(identity) {
		return unverifiedCleanupError("cleanup path %s has a different filesystem identity", path)
	}
	return nil
}

// CheckRepoPresentForRelocation applies the same bounded, fail-closed
// repository-validity rule used when establishing cleanup authorization. Nil
// means a valid origin, ErrRepoGone means missing or conclusively non-Git, and
// every other error is unknown and must retain the archive.
func CheckRepoPresentForRelocation(repoPath string) error {
	return boundedRepoGoneOriginProbe(&GitWorktree{repoPath: repoPath})
}

// archivedWorktreePointerMaxSize bounds the .git pointer read. A linked
// worktree's pointer file is one short line; anything larger is not one.
const archivedWorktreePointerMaxSize = 1 << 16

// VerifyArchivedWorktreePointer checks that the directory occupying
// worktreePath carries a linked-worktree `.git` pointer file — the identity
// evidence the archive itself wrote at creation time and both archive move
// variants preserve. A record-free direct kill authorizes deletion from the
// current pathname occupant, so this is what separates the archived worktree
// from an unrelated directory later created at the same path (#3278 review).
//
// The pointer's repository half is deliberately not compared against the
// recorded origin: the origin is conclusively gone when this runs, so its
// canonical form cannot be resolved, and the recorded path and git's stored
// gitdir may differ only by symlink resolution (macOS TMPDIR). The check binds
// to the pointer's structure — a gitdir line naming a `.git/worktrees/<name>`
// metadata directory — which an unrelated replacement directory does not have.
// Absence, unreadability, or any other shape refuses: deletion authority must
// not fall back to pathname trust.
//
// Bounded like every other filesystem probe on this path (#3278 review): the
// caller holds the session operation lock, and a stalled FUSE/NFS mount would
// otherwise hang the kill on a plain open, fstat, read, or lstat. A tripped
// deadline is an unknown, fail-closed answer — and it latches: a retry while
// the stuck worker is still in flight is refused instead of stacking another
// goroutine and descriptor against the same stalled path, mirroring
// boundedRepoGoneOriginProbe's per-path flight.
func VerifyArchivedWorktreePointer(worktreePath string) error {
	return boundedPointerCheck("archived", worktreePath, verifyArchivedWorktreePointer)
}

// VerifyRegisteredWorktreeOccupant checks that the directory currently
// occupying worktreePath carries a linked-worktree `.git` pointer INTO
// repoPath's metadata (#3278 review). A worktree registration is repo-side
// metadata and keeps reporting the recorded path and branch after the worktree
// was moved aside — git merely marks the entry prunable — so the listing alone
// is stale evidence about the OCCUPANT; and a genuine foreign repository's
// worktree parked at the path satisfies the generic pointer shape, so the
// pointer must additionally resolve into THIS origin's metadata root. Both
// sides exist in this repo-present mode, so symlink-resolved comparison is
// sound (macOS TMPDIR included). This is the repo-present sibling of
// VerifyArchivedWorktreePointer.
func VerifyRegisteredWorktreeOccupant(worktreePath, repoPath string) error {
	return boundedPointerCheck("occupant\x00"+repoPath, worktreePath, func(path string) error {
		target, err := verifyWorktreePointerShape(path)
		if err != nil {
			return pointerGoneIsIdentityMismatch(path, err)
		}
		// The origin's REAL metadata directory, not the `.git` pathname: a
		// separate-git-dir origin redirects it, and comparing against the
		// redirect file's path would refuse every ordinary kill of such an
		// archived session (#3278 review).
		expectedRoot, err := resolveRepoMetadataRoot(repoPath)
		if err != nil {
			return err
		}
		targetRoot := filepath.Dir(filepath.Dir(target))
		if pathutil.ResolveForCompare(targetRoot) != pathutil.ResolveForCompare(expectedRoot) {
			return worktreeIdentityMismatchf(
				"worktree pointer under %s resolves into %s, not this origin's metadata %s — the occupant belongs to a different repository",
				path, targetRoot, expectedRoot,
			)
		}
		// Bidirectional binding (#3278 review): the registration leaf the
		// occupant names must exist and its gitdir backpointer must name the
		// occupant back. A stale pointer into a removed sibling leaf, or a
		// copied worktree whose leaf points at some other checkout, both fail
		// here — the occupant must be THE worktree its registration describes,
		// not merely one under the right metadata root.
		backpointer, err := readWorktreeBackpointer(target)
		if errors.Is(err, os.ErrNotExist) {
			// A leaf that exists but carries no gitdir backpointer is not a
			// live registration, so the occupant's pointer binds nothing —
			// conclusive, provided the leaf itself resolved (#8265).
			if _, serr := os.Stat(target); serr == nil {
				return worktreeIdentityMismatchf(
					"worktree registration %s carries no gitdir backpointer — it is not a live registration: %v",
					target, err,
				)
			}
		}
		if err != nil {
			return err
		}
		occupantPointer := filepath.Join(path, ".git")
		if pathutil.ResolveForCompare(backpointer) != pathutil.ResolveForCompare(occupantPointer) {
			return worktreeIdentityMismatchf(
				"worktree registration %s points back at %s, not this occupant's %s — the occupant is not the worktree its registration describes",
				target, backpointer, occupantPointer,
			)
		}
		return nil
	})
}

// pointerCheckFlight dedupes concurrent pointer verifications of one path per
// check kind and latches after a deadline so retries cannot accumulate workers
// against a stalled mount. No cancel: the worker's raw syscalls are not
// context-aware, so the latch — refuse new callers until the stuck worker
// finally returns and unpublishes itself — is the containment.
type pointerCheckFlight struct {
	done     chan struct{}
	value    string // the check's result, shared with every caller that joins
	err      error
	timedOut bool
}

var pointerCheckFlights = struct {
	sync.Mutex
	byKey map[string]*pointerCheckFlight
}{byKey: map[string]*pointerCheckFlight{}}

func boundedPointerCheck(kind, worktreePath string, check func(string) error) error {
	_, err := boundedPointerCheckValue(kind, worktreePath, func(path string) (string, error) { return "", check(path) })
	return err
}

// boundedPointerCheckValue is boundedPointerCheck for a check that also produces
// a result (the resolved registration leaf). The result is part of the flight, so a
// caller that joins one in progress receives it along with the error instead of an
// empty value beside a nil error.
func boundedPointerCheckValue(kind, worktreePath string, check func(string) (string, error)) (string, error) {
	key := kind + "\x00" + worktreePath
	pointerCheckFlights.Lock()
	if active := pointerCheckFlights.byKey[key]; active != nil {
		if active.timedOut {
			pointerCheckFlights.Unlock()
			return "", fmt.Errorf(
				"worktree pointer check under %s is still running after an earlier deadline: %w",
				worktreePath, context.DeadlineExceeded,
			)
		}
		pointerCheckFlights.Unlock()
		return waitForPointerCheckFlight(key, worktreePath, active)
	}
	flight := &pointerCheckFlight{done: make(chan struct{})}
	pointerCheckFlights.byKey[key] = flight
	pointerCheckFlights.Unlock()
	go func() {
		flight.value, flight.err = check(worktreePath)
		pointerCheckFlights.Lock()
		if pointerCheckFlights.byKey[key] == flight {
			delete(pointerCheckFlights.byKey, key)
		}
		close(flight.done)
		pointerCheckFlights.Unlock()
	}()
	return waitForPointerCheckFlight(key, worktreePath, flight)
}

func waitForPointerCheckFlight(key, worktreePath string, flight *pointerCheckFlight) (string, error) {
	timer := time.NewTimer(relocationIdentityTimeout.Load())
	defer timer.Stop()
	select {
	case <-flight.done:
		return flight.value, flight.err
	case <-timer.C:
		pointerCheckFlights.Lock()
		if pointerCheckFlights.byKey[key] == flight {
			flight.timedOut = true
			pointerCheckFlights.Unlock()
			return "", fmt.Errorf(
				"timed out after %s while verifying worktree pointer under %s: %w",
				relocationIdentityTimeout.Load(), worktreePath, context.DeadlineExceeded,
			)
		}
		pointerCheckFlights.Unlock()
		<-flight.done
		return flight.value, flight.err
	}
}

// readGitdirPointerFile reads a `gitdir:` redirect file — a worktree's `.git`
// pointer or a separate-git-dir repository's `.git` file — and returns the
// cleaned, absolute target. One descriptor, opened without following links,
// carries every check and the read (#3278 review): a separate stat-then-read
// pair could be raced by a same-UID process swapping in a symlink or a special
// file between the two lookups, and an unbounded read of a swapped-in file
// could stall or exhaust memory on the kill path. O_NONBLOCK keeps the open
// itself from blocking on a FIFO; the fstat below rejects every non-regular
// file before any read, and regular-file reads ignore the flag.
func readGitdirPointerFile(label, pointerPath, baseDir string) (string, error) {
	line, err := readBoundedPointerLine(label, pointerPath)
	if err != nil {
		return "", err
	}
	return parseGitdirPointerLine(label, pointerPath, baseDir, line)
}

func parseGitdirPointerLine(label, pointerPath, baseDir, line string) (string, error) {
	// The parse must resolve exactly the leaf git would resolve from the same
	// bytes (#8003 M1): git's read_gitfile_gently requires the literal
	// "gitdir: " prefix — separator space included — and strips EVERY
	// trailing CR and LF from the buffer before using the path. Content git
	// reads differently from af, or rejects outright (a "gitdir:" with no
	// space is "invalid gitfile format" to git), is uninspectable and
	// refuses: it must never be resolved into a leaf af then proves gone.
	target, ok := strings.CutPrefix(line, "gitdir: ")
	if !ok {
		if strings.HasPrefix(line, "gitdir:") {
			return "", worktreeIdentityMismatchf(
				"%s %s carries a 'gitdir:' line with no space after the colon, which git rejects as an invalid gitfile",
				label, pointerPath)
		}
		return "", worktreeIdentityMismatchf("%s %s does not begin with a gitdir line", label, pointerPath)
	}
	// git's trim: while (len && (buf[len-1]=='\n'||buf[len-1]=='\r')) len--.
	// Trailing CR and LF are the format's line terminators; a newline INSIDE
	// the path still survives literally, exactly as git resolves it (#3278
	// review: paths may contain real newlines).
	target = strings.TrimRight(target, "\r\n")
	if target == "" {
		return "", worktreeIdentityMismatchf("%s %s names no gitdir", label, pointerPath)
	}
	// A relative target resolves the way git resolves it on access — against
	// the KERNEL's spelling of the .git file's directory (every ancestor
	// symlink resolved), then joined — never lexically: a `..` climbs the
	// resolved ancestry, not the spelled one (#8003 F2). A lexical join over a
	// symlinked parent lands on a sibling path that reads absent while the
	// live leaf holds, and "absent" authorizes a delete of a live
	// registration's checkout. A base the kernel cannot spell — the .git file
	// was read through it, so it must have resolved moments ago — is
	// uninspectable and refuses, never a lexical guess.
	if !filepath.IsAbs(target) {
		resolved, err := pathutil.ResolveRelativeTarget(baseDir, target, filepath.EvalSymlinks)
		if err != nil {
			return "", fmt.Errorf("%s %s: relative gitdir target %q is uninspectable: %w",
				label, pointerPath, target, err)
		}
		target = resolved
	}
	return filepath.Clean(target), nil
}

// readWorktreeBackpointer reads a registration leaf's `gitdir` file — a raw
// single-line path naming the worktree's `.git` pointer — through the same
// single-descriptor bounded reader.
func readWorktreeBackpointer(registrationLeaf string) (string, error) {
	backpointerPath := filepath.Join(registrationLeaf, "gitdir")
	line, err := readBoundedPointerLine("worktree registration backpointer", backpointerPath)
	if err != nil {
		return "", err
	}
	// The backpointer file is the raw path plus a terminating newline; the
	// path itself is preserved literally, whitespace included.
	target := line
	if target == "" {
		return "", worktreeIdentityMismatchf("worktree registration backpointer %s is empty", backpointerPath)
	}
	// The same relative rule git applies: the leaf's `gitdir` backpointer
	// resolves against the kernel spelling of the leaf directory itself
	// (#8003 F2) — a leaf reached through a symlinked ancestor resolves the
	// `..` over its real ancestry, never the spelled one.
	if !filepath.IsAbs(target) {
		resolved, err := pathutil.ResolveRelativeTarget(registrationLeaf, target, filepath.EvalSymlinks)
		if err != nil {
			return "", fmt.Errorf("worktree registration backpointer %s: relative target %q is uninspectable: %w",
				backpointerPath, target, err)
		}
		target = resolved
	}
	return filepath.Clean(target), nil
}

func readBoundedPointerLine(label, pointerPath string) (string, error) {
	f, err := os.OpenFile(pointerPath, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", fmt.Errorf("%s %s could not be opened without following links: %w", label, pointerPath, err)
	}
	defer f.Close()
	return readBoundedPointerLineFd(f, label, pointerPath)
}

// readBoundedPointerLineFd performs the checks and the bounded read against a
// descriptor the caller already opened without following links — by path, or
// by openat relative to a held directory descriptor — so both anchoring styles
// share the same regular-file, size-cap and newline handling.
func readBoundedPointerLineFd(f *os.File, label, displayPath string) (string, error) {
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("%s %s could not be inspected: %w", label, displayPath, err)
	}
	if !info.Mode().IsRegular() {
		return "", worktreeIdentityMismatchf("%s %s is not a regular file", label, displayPath)
	}
	content, err := io.ReadAll(io.LimitReader(f, archivedWorktreePointerMaxSize+1))
	if err != nil {
		return "", fmt.Errorf("%s %s could not be read: %w", label, displayPath, err)
	}
	if len(content) > archivedWorktreePointerMaxSize {
		return "", worktreeIdentityMismatchf("%s %s is too large to be a pointer file", label, displayPath)
	}
	// Strip only the single terminating newline (#3278 review): git writes
	// filesystem paths literally, so a newline INSIDE the recorded path must
	// survive the parse — cutting at the first newline truncated genuine
	// pointers for newline-bearing repository or worktree-parent paths.
	return strings.TrimSuffix(string(content), "\n"), nil
}

// verifyWorktreePointerShape performs the occupant-side structural check
// shared by both pointer verifications: a regular, bounded `.git` file whose
// gitdir line names a `.git/worktrees/<name>`-shaped metadata directory (the
// leaf lives under a "worktrees" parent for every layout, separate git dirs
// included). It returns the cleaned, absolute gitdir target for the caller's
// own target rules.
func verifyWorktreePointerShape(worktreePath string) (string, error) {
	pointerPath := filepath.Join(worktreePath, ".git")
	target, err := readGitdirPointerFile("archived worktree pointer", pointerPath, worktreePath)
	if err != nil {
		return "", err
	}
	return requireWorktreesLeafGitdir(pointerPath, target)
}

// pointerGoneIsIdentityMismatch maps the shared shape check's .git ENOENT, or
// ENOTDIR from a non-directory occupant, to the identity class — but only when
// the occupant itself resolved, so a conclusive "not a linked worktree" is
// told apart from the same errno reporting a dangling ancestor while it is
// dead (a failed observation, not absence — #8003 F2, #8265). It is a
// per-verifier rule rather than living in verifyWorktreePointerShape because
// the listing-miss arbiter (probeMissedOccupantRegistration) reads the same
// ENOENT as errOccupantPointerGone — ambiguous evidence its absence proof
// resolves — and must keep seeing it.
func pointerGoneIsIdentityMismatch(worktreePath string, err error) error {
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, unix.ENOTDIR) {
		return err
	}
	info, serr := os.Stat(worktreePath)
	if serr != nil || (errors.Is(err, unix.ENOTDIR) && info.IsDir()) {
		return err
	}
	return worktreeIdentityMismatchf(
		"the occupant at %s carries no .git worktree pointer — it is not a linked worktree: %v",
		worktreePath, err,
	)
}

func requireWorktreesLeafGitdir(pointerPath, target string) (string, error) {
	name := filepath.Base(target)
	if name == "" || name == "." || name == string(filepath.Separator) ||
		filepath.Base(filepath.Dir(target)) != "worktrees" {
		return "", worktreeIdentityMismatchf(
			"archived worktree pointer %s names gitdir %s, which is not a linked-worktree metadata directory",
			pointerPath, target,
		)
	}
	return target, nil
}

// bareMetadataLayout is the structural bare-layout check over a caller-chosen
// stat. It follows symlinks, as os.Stat does. The answer is determinate for
// every observation the probe makes:
//   - a genuinely missing entry (ENOENT) or a structural mismatch (a file
//     where a directory is expected, or vice versa) is determinate "not bare";
//   - any OTHER failed observation (EIO, ESTALE, EACCES, ELOOP, a deadline, …)
//     is a failed probe and is returned as an error, never "not bare": a
//     caller that reads "not bare" as determinate absence (localBranchExists,
//     the gate of DeleteLocalBranch) must not fabricate absence from an
//     observation that proved nothing (#3243). resolveRepoMetadataRoot takes
//     the error as a failed identification: "not bare" there is not absence —
//     it is "the root could not be positively identified" (#8003).
func bareMetadataLayout(repoPath string, stat func(string) (os.FileInfo, error)) (bool, error) {
	for _, entry := range []struct {
		name string
		dir  bool
	}{
		{name: "HEAD"},
		{name: "config"},
		{name: "objects", dir: true},
		{name: "refs", dir: true},
	} {
		path := filepath.Join(repoPath, entry.name)
		info, err := stat(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return false, nil // a genuinely missing entry is determinate "not bare"
			}
			return false, fmt.Errorf("stat %s: %w", path, err)
		}
		if info.IsDir() != entry.dir {
			return false, nil // structural mismatch remains determinate "not bare"
		}
	}
	return true, nil
}

func verifyArchivedWorktreePointer(worktreePath string) error {
	target, err := verifyWorktreePointerShape(worktreePath)
	if err != nil {
		return pointerGoneIsIdentityMismatch(worktreePath, err)
	}
	pointerPath := filepath.Join(worktreePath, ".git")
	// A gitdir that still exists cannot be told apart from a live foreign
	// repository's: a genuine separate-git-dir origin's surviving metadata
	// and a foreign separate-git-dir/bare repository's worktree leaf present
	// identical evidence — git writes no origin backlink into the external
	// metadata, and `git worktree move` gives a parked foreign worktree a
	// matching backpointer (#3368 review, which also demonstrated that
	// core.worktree is normally absent). Deletion authority therefore refuses
	// every surviving target; the surviving-separate-metadata case recovers
	// through the restore route, which validates the origin directly and
	// never consults the pointer.
	if _, err := os.Lstat(target); err == nil {
		return worktreeIdentityMismatchf(
			"archived worktree pointer %s names gitdir %s, which still exists — the occupant belongs to a live repository, or the origin kept a separate git dir that outlived it; run a restore first: a failed repo-gone restore installs the cleanup authorization kill needs",
			pointerPath, target,
		)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf(
			"archived worktree pointer %s: could not establish the state of gitdir %s: %w",
			pointerPath, target, err,
		)
	}
	// The leaf's ENOENT is proven absence only when every component above the
	// admin directory resolved — the same ENOENT reports a dangling ancestor:
	// an origin.git link to an unmounted volume reads absent through the dead
	// link while the registry it names may hold the live leaf on that volume.
	// The proof therefore goes through the shared proveAdminLeafGone — the
	// archived-pointer twin of the listing-miss and occupant-gate proofs the
	// M2 guard already covers (#8003).
	if err := proveAdminLeafGone(target); err != nil {
		return fmt.Errorf("archived worktree pointer %s: %w", pointerPath, err)
	}
	return nil
}
