package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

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
			// A non-bare layout whose config carries core.bare=true answers
			// --is-bare-repository as "true" while --absolute-git-dir resolves
			// to <repoPath>/.git. The metadata never moved: the same repository
			// is present at its recorded path, so treat it as present rather than
			// authorizing deletion of the archived worktree (the only copy of
			// uncommitted work).
			if recorded.IsDir() {
				metadata, metadataErr := repoGoneOriginStat(filepath.Join(worktree.repoPath, ".git"))
				switch {
				case metadataErr == nil && os.SameFile(metadata, resolved):
					return nil
				case metadataErr != nil && !errors.Is(metadataErr, os.ErrNotExist):
					return fmt.Errorf("inspect repository metadata: %w", metadataErr)
				}
			}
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
		// A non-bare layout whose config sets core.worktree to a path
		// outside repoPath answers --show-toplevel with that other path
		// while the repository's metadata, refs and object database remain
		// at repoPath/.git. The metadata never moved: the same repository
		// is present at its recorded path, so treat it as present rather
		// than authorizing deletion of the archived worktree (the only copy
		// of uncommitted work). Confirm via --absolute-git-dir that the
		// metadata root is still repoPath/.git, so a recorded directory
		// whose .git is a gitfile pointing elsewhere stays gone. An
		// inability to run the confirmation must not authorize deletion,
		// so it is reported as an unknown failure that retains the archive.
		if recorded.IsDir() {
			gitDir, gitDirErr := worktree.runGitCommandContextWithEnvironment(
				ctx, worktree.repoPath, commandEnv, "rev-parse", "--absolute-git-dir",
			)
			if gitDirErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				return gitDirErr
			}
			metadata, metadataErr := repoGoneOriginStat(filepath.Join(worktree.repoPath, ".git"))
			switch {
			case metadataErr == nil:
				gitDirResolved, statErr := repoGoneOriginStat(strings.TrimSuffix(gitDir, "\n"))
				if statErr == nil && os.SameFile(metadata, gitDirResolved) {
					return nil
				}
				if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
					return fmt.Errorf("inspect resolved metadata root: %w", statErr)
				}
			case metadataErr != nil && !errors.Is(metadataErr, os.ErrNotExist):
				return fmt.Errorf("inspect repository metadata: %w", metadataErr)
			}
		}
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

// repoGoneOriginStat is the metadata-confirmation stat used by the
// "metadata never moved" recovery blocks of probeRepoGoneOrigin. It is a
// package var so a non-ENOENT stat failure (EACCES/EIO/ESTALE) on a live
// origin can be injected by tests: such a failure must fail closed rather
// than fall through to a deletion-authorizing ErrRepoGone.
var repoGoneOriginStat = os.Stat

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

// CheckRepoPresentForRelocation applies the same bounded, fail-closed
// repository-validity rule used when establishing cleanup authorization. Nil
// means a valid origin, ErrRepoGone means missing or conclusively non-Git, and
// every other error is unknown and must retain the archive.
func CheckRepoPresentForRelocation(repoPath string) error {
	return boundedRepoGoneOriginProbe(&GitWorktree{repoPath: repoPath})
}
