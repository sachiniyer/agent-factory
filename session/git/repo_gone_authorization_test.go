package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestPrepareRelocationClaimForCleanup_BoundsGenerationInstall(t *testing.T) {
	root := t.TempDir()
	worktree := filepath.Join(root, "archive")
	if err := os.Mkdir(worktree, 0o755); err != nil {
		t.Fatalf("create archive: %v", err)
	}
	identity, err := inspectRelocationPathIdentity(worktree)
	if err != nil {
		t.Fatalf("inspect archive: %v", err)
	}
	gw, err := NewGitWorktreeFromStorage(
		filepath.Join(root, "missing-repo"), worktree, "repo-gone", "af/repo-gone", "", false, true,
	)
	if err != nil {
		t.Fatalf("restore worktree: %v", err)
	}

	previousInstall := cleanupGenerationInstall
	useRelocationIdentityTimeoutForTest(t, 25*time.Millisecond)
	release := make(chan struct{})
	started := make(chan struct{})
	workerFinished := make(chan struct{}, 1)
	var starts atomic.Int32
	cleanupGenerationInstall = func(string, pathIdentity) (string, error) {
		starts.Add(1)
		defer func() { workerFinished <- struct{}{} }()
		close(started)
		<-release
		return "late-generation", nil
	}
	t.Cleanup(func() {
		cleanupGenerationInstall = previousInstall
	})

	result := make(chan error, 1)
	go func() {
		result <- gw.PrepareRelocationClaimForCleanup(RelocationClaim{Path: worktree, identity: identity})
	}()
	<-started
	select {
	case err := <-result:
		if !errors.Is(err, ErrRelocateStateUnknown) {
			t.Fatalf("generation timeout must fail closed; err=%v", err)
		}
	case <-time.After(3 * relocationIdentityTimeout.Load()):
		close(release)
		<-result
		t.Fatal("generation installation exceeded its outer deadline")
	}
	if _, retryErr := boundedCleanupGenerationInstall(worktree, identity); !errors.Is(retryErr, context.DeadlineExceeded) {
		close(release)
		t.Fatalf("retry did not observe the timed-out generation process fence: %v", retryErr)
	}
	if got := starts.Load(); got != 1 {
		close(release)
		<-workerFinished
		t.Fatalf("generation deadline spawned %d installers, want one process fence", got)
	}
	close(release)
	<-workerFinished
	recovery, retained := gw.GetRelocationRecovery()
	if !retained || recovery.State != RelocationRecoveryClaimStale {
		t.Fatalf("generation timeout lost its unresolved record; retained=%v recovery=%+v", retained, recovery)
	}
}

// TestBoundedRelocationCleanupInspection_TimedOutProbeFencesRetry pins #6267:
// the cleanup-identity probe is the one bounded probe on the repo-gone
// teardown path that abandoned its worker on every timeout — each retry
// spawned a fresh goroutine against the same stalled path while the previous
// one stayed blocked, so the 5-minute tombstone retry loop accumulated
// goroutines and the directory descriptors they hold. Like its sibling probes
// in this file, a timed-out call must fence the path: a retry while the worker
// is still in flight is refused, not stacked, and only the worker's exit
// releases the fence.
func TestBoundedRelocationCleanupInspection_TimedOutProbeFencesRetry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cleanup")
	useRelocationIdentityTimeoutForTest(t, 25*time.Millisecond)
	started := make(chan struct{})
	release := make(chan struct{})
	var starts atomic.Int32
	var firstBlock atomic.Bool
	firstBlock.Store(true)
	inspect := func(string) (cleanupPathInspection, error) {
		starts.Add(1)
		if firstBlock.CompareAndSwap(true, false) {
			close(started)
			<-release
		}
		return cleanupPathInspection{}, nil
	}

	result := make(chan error, 1)
	go func() {
		_, err := boundedRelocationCleanupInspection(path, inspect)
		result <- err
	}()
	<-started
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("inspection timeout must fail closed; err=%v", err)
		}
	case <-time.After(3 * relocationIdentityTimeout.Load()):
		close(release)
		<-result
		t.Fatal("cleanup inspection exceeded its outer deadline")
	}
	// The deadline fired but the worker is still blocked on the stalled path:
	// a retry must be refused by the in-flight fence, not spawn a second
	// worker against it.
	if _, retryErr := boundedRelocationCleanupInspection(path, inspect); !errors.Is(retryErr, context.DeadlineExceeded) {
		close(release)
		t.Fatalf("retry did not observe the timed-out inspection fence: %v", retryErr)
	}
	if got := starts.Load(); got != 1 {
		close(release)
		t.Fatalf("inspection deadline spawned %d workers, want one process fence (#6267)", got)
	}
	// The fence's release point is the WORKER's cleanup, not inspect's
	// return: the worker deletes the flight from byPath and only then closes
	// flight.done (worktree_repo_gone_authorization.go). Synchronize on that
	// channel — a retry that merely saw inspect return can still meet the
	// published, timed-out flight (#6564).
	cleanupInspectionFlights.Lock()
	fence := cleanupInspectionFlights.byPath[path]
	cleanupInspectionFlights.Unlock()
	if fence == nil {
		close(release)
		t.Fatal("the timed-out inspection left no published flight to release")
	}
	close(release)
	<-fence.done
	// Once the abandoned worker's fence is unpublished, a retry probes the
	// path again rather than latching a permanent refusal.
	if _, err := boundedRelocationCleanupInspection(path, inspect); err != nil {
		t.Fatalf("retry after the stuck worker exited must probe afresh: %v", err)
	}
	if got := starts.Load(); got != 2 {
		t.Fatalf("post-exit retry reused or skipped the fence: %d workers, want 2", got)
	}
}

func TestInstallCleanupGeneration_DoesNotOverwriteNewerGeneration(t *testing.T) {
	worktree := t.TempDir()
	identity, err := inspectRelocationPathIdentity(worktree)
	if err != nil {
		t.Fatalf("inspect archive: %v", err)
	}
	directory, err := os.Open(worktree)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	defer directory.Close()
	const newerGeneration = "0123456789abcdef0123456789abcdef"
	if err := unix.Fsetxattr(int(directory.Fd()), cleanupGenerationXattr, []byte(newerGeneration), 0); err != nil {
		t.Fatalf("install newer cleanup generation: %v", err)
	}

	observed, err := installCleanupGeneration(worktree, identity)
	if err != nil {
		t.Fatalf("late generation installer must adopt the winner: %v", err)
	}
	if observed != newerGeneration {
		t.Fatalf("late generation installer overwrote a newer generation: got %q want %q", observed, newerGeneration)
	}
	stored, err := cleanupGenerationFromFile(directory)
	if err != nil {
		t.Fatalf("read cleanup generation: %v", err)
	}
	if stored != newerGeneration {
		t.Fatalf("stale installer changed durable generation: got %q want %q", stored, newerGeneration)
	}
}

func TestCleanupGenerationFromFile_RejectsShrinkingValue(t *testing.T) {
	directory, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open cleanup directory: %v", err)
	}
	defer directory.Close()
	previousRead := cleanupGenerationRead
	reads := 0
	cleanupGenerationRead = func(int, string, []byte) (int, error) {
		reads++
		if reads == 1 {
			return 32, nil
		}
		return 0, nil
	}
	t.Cleanup(func() { cleanupGenerationRead = previousRead })

	if _, err := cleanupGenerationFromFile(directory); err == nil {
		t.Fatal("a cleanup generation which shrank between reads was accepted")
	}
}

func TestCleanupGenerationFromFile_RejectsMalformedValue(t *testing.T) {
	directory, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open cleanup directory: %v", err)
	}
	defer directory.Close()
	previousRead := cleanupGenerationRead
	t.Cleanup(func() { cleanupGenerationRead = previousRead })

	for name, value := range map[string][]byte{
		"non utf8":     {0xff, 0xfe, 0xfd},
		"wrong length": []byte("abcdef"),
		"non hex":      []byte("gggggggggggggggggggggggggggggggg"),
		"uppercase":    []byte("ABCDEF0123456789ABCDEF0123456789"),
	} {
		t.Run(name, func(t *testing.T) {
			cleanupGenerationRead = func(_ int, _ string, destination []byte) (int, error) {
				if destination != nil {
					copy(destination, value)
				}
				return len(value), nil
			}
			if generation, err := cleanupGenerationFromFile(directory); err == nil {
				t.Fatalf("malformed cleanup generation %q was accepted", generation)
			}
		})
	}
}

func TestBoundedRepoGoneOriginProbe_UnpublishesCompletedFlightBeforeWake(t *testing.T) {
	gw := &GitWorktree{repoPath: filepath.Join(t.TempDir(), "origin")}
	previousProbe := repoGoneOriginProbe
	useRelocationIdentityTimeoutForTest(t, time.Second)
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	repoGoneOriginProbe = func(context.Context, *GitWorktree) error {
		started <- struct{}{}
		<-release
		return nil
	}
	t.Cleanup(func() {
		repoGoneOriginProbe = previousProbe
	})

	result := make(chan error, 1)
	go func() { result <- boundedRepoGoneOriginProbe(gw) }()
	<-started
	repoGoneOriginProbeFlights.Lock()
	close(release)
	select {
	case err := <-result:
		repoGoneOriginProbeFlights.Unlock()
		t.Fatalf("probe woke its caller before removing the completed process fence: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	repoGoneOriginProbeFlights.Unlock()

	if err := <-result; err != nil {
		t.Fatalf("completed origin probe failed after its fence was unpublished: %v", err)
	}
	if err := boundedRepoGoneOriginProbe(gw); err != nil {
		t.Fatalf("immediate authoritative recheck reused a completed flight: %v", err)
	}
}

func TestBoundedRepoGoneOriginProbe_PublishesCompletionBeforeUnfencing(t *testing.T) {
	gw := &GitWorktree{repoPath: filepath.Join(t.TempDir(), "origin")}
	previousProbe := repoGoneOriginProbe
	previousHook := repoGoneOriginProbeAfterUnpublish
	useRelocationIdentityTimeoutForTest(t, 25*time.Millisecond)
	publicationGap := make(chan struct{})
	releaseWorker := make(chan struct{})
	workerFinished := make(chan struct{})
	repoGoneOriginProbe = func(context.Context, *GitWorktree) error { return nil }
	repoGoneOriginProbeAfterUnpublish = func() {
		close(publicationGap)
		<-releaseWorker
		close(workerFinished)
	}
	t.Cleanup(func() {
		repoGoneOriginProbe = previousProbe
		repoGoneOriginProbeAfterUnpublish = previousHook
	})

	result := make(chan error, 1)
	go func() { result <- boundedRepoGoneOriginProbe(gw) }()
	<-publicationGap
	err := <-result
	close(releaseWorker)
	<-workerFinished
	if err != nil {
		t.Fatalf("a completed origin probe was discarded at its publication boundary: %v", err)
	}
}

func TestBoundedCleanupGenerationInstall_PublishesCompletionBeforeUnfencing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive")
	previousInstall := cleanupGenerationInstall
	previousHook := cleanupGenerationInstallAfterUnpublish
	useRelocationIdentityTimeoutForTest(t, 25*time.Millisecond)
	publicationGap := make(chan struct{})
	releaseWorker := make(chan struct{})
	workerFinished := make(chan struct{})
	cleanupGenerationInstall = func(string, pathIdentity) (string, error) {
		return "installed-generation", nil
	}
	cleanupGenerationInstallAfterUnpublish = func() {
		close(publicationGap)
		<-releaseWorker
		close(workerFinished)
	}
	t.Cleanup(func() {
		cleanupGenerationInstall = previousInstall
		cleanupGenerationInstallAfterUnpublish = previousHook
	})

	type result struct {
		generation string
		err        error
	}
	resultC := make(chan result, 1)
	go func() {
		generation, err := boundedCleanupGenerationInstall(path, pathIdentity{})
		resultC <- result{generation: generation, err: err}
	}()
	<-publicationGap
	observed := <-resultC
	close(releaseWorker)
	<-workerFinished
	if observed.err != nil || observed.generation != "installed-generation" {
		t.Fatalf(
			"a completed generation install was discarded at its publication boundary: generation=%q err=%v",
			observed.generation, observed.err,
		)
	}
}

func TestBoundedRepoGoneOriginProbe_SharesHealthyActiveFlight(t *testing.T) {
	gw := &GitWorktree{repoPath: filepath.Join(t.TempDir(), "origin")}
	previousProbe := repoGoneOriginProbe
	useRelocationIdentityTimeoutForTest(t, time.Second)
	started := make(chan struct{})
	release := make(chan struct{})
	var starts atomic.Int32
	repoGoneOriginProbe = func(context.Context, *GitWorktree) error {
		starts.Add(1)
		close(started)
		<-release
		return nil
	}
	t.Cleanup(func() {
		repoGoneOriginProbe = previousProbe
	})

	first := make(chan error, 1)
	second := make(chan error, 1)
	go func() { first <- boundedRepoGoneOriginProbe(gw) }()
	<-started
	go func() { second <- boundedRepoGoneOriginProbe(gw) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		repoGoneOriginProbeFlights.Lock()
		flight := repoGoneOriginProbeFlights.byPath[gw.repoPath]
		joined := flight != nil && flight.waiters == 2
		repoGoneOriginProbeFlights.Unlock()
		if joined {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			<-first
			<-second
			t.Fatal("second restore did not join the healthy active origin probe")
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("first origin probe failed: %v", err)
	}
	if err := <-second; err != nil {
		t.Fatalf("shared origin probe failed: %v", err)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("two restores started %d origin probes, want one shared flight", got)
	}
}

func TestCheckRepoPresentForRelocation_FiltersAmbientGitDir(t *testing.T) {
	repoPath := filepath.Join(t.TempDir(), "non-git-origin")
	if err := os.Mkdir(repoPath, 0o755); err != nil {
		t.Fatalf("create non-Git origin: %v", err)
	}
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "unrelated-git-dir"))

	err := CheckRepoPresentForRelocation(repoPath)
	if !errors.Is(err, ErrRepoGone) {
		t.Fatalf("filtered GIT_DIR obscured a conclusive non-Git origin: %v", err)
	}
}

func TestCheckRepoPresentForRelocation_AcceptsBareRepository(t *testing.T) {
	repoPath := filepath.Join(t.TempDir(), "origin.git")
	if out, err := exec.Command("git", "init", "--bare", repoPath).CombinedOutput(); err != nil {
		t.Fatalf("create bare origin repository: %v (%s)", err, out)
	}

	if err := CheckRepoPresentForRelocation(repoPath); err != nil {
		t.Fatalf("bare repository identity must be a valid relocation origin: %v", err)
	}
}

func TestCheckRepoPresentForRelocation_PreservesBarePathTrailingWhitespace(t *testing.T) {
	for name, suffix := range map[string]string{"space": " ", "tab": "\t"} {
		t.Run(name, func(t *testing.T) {
			repoPath := filepath.Join(t.TempDir(), "origin.git"+suffix)
			if out, err := exec.Command("git", "init", "--bare", repoPath).CombinedOutput(); err != nil {
				t.Fatalf("create bare origin repository: %v (%s)", err, out)
			}

			if err := CheckRepoPresentForRelocation(repoPath); err != nil {
				t.Fatalf("valid trailing whitespace changed the bare origin identity: %v", err)
			}
		})
	}
}

func TestCheckRepoPresentForRelocation_AcceptsHybridBareConfigRepository(t *testing.T) {
	repoPath := filepath.Join(t.TempDir(), "hybrid")
	if out, err := exec.Command("git", "init", repoPath).CombinedOutput(); err != nil {
		t.Fatalf("create origin repository: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "config", "user.email", "a@b.c").CombinedOutput(); err != nil {
		t.Fatalf("set author email: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "config", "user.name", "test").CombinedOutput(); err != nil {
		t.Fatalf("set author name: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "commit", "--allow-empty", "-m", "init").CombinedOutput(); err != nil {
		t.Fatalf("seed commit: %v (%s)", err, out)
	}
	// `git config core.bare true` on a non-bare layout keeps metadata at
	// repoPath/.git while rev-parse --is-bare-repository answers "true". The
	// probe must recognize the same repository at its recorded path rather than
	// issuing a deletion-authorizing ErrRepoGone.
	if out, err := exec.Command("git", "-C", repoPath, "config", "core.bare", "true").CombinedOutput(); err != nil {
		t.Fatalf("set core.bare: %v (%s)", err, out)
	}

	if err := CheckRepoPresentForRelocation(repoPath); err != nil {
		t.Fatalf("hybrid core.bare=true repository must be a valid relocation origin: %v", err)
	}
}

// TestCheckRepoPresentForRelocation_StillGoneWhenBareMetadataRelocated guards
// the hybrid-layout acceptance above against over-broadening: when the resolved
// Git metadata is neither the recorded path itself nor a `.git` entry inside
// it (here a `recorded/.git` gitfile pointing at an external bare repository
// whose config carries core.bare=true), the probe must still classify the
// recorded origin as conclusively gone.
func TestCheckRepoPresentForRelocation_StillGoneWhenBareMetadataRelocated(t *testing.T) {
	root := t.TempDir()
	externalBare := filepath.Join(root, "real")
	if out, err := exec.Command("git", "init", "--bare", externalBare).CombinedOutput(); err != nil {
		t.Fatalf("create external bare repository: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", externalBare, "config", "core.bare", "true").CombinedOutput(); err != nil {
		t.Fatalf("set core.bare: %v (%s)", err, out)
	}
	recorded := filepath.Join(root, "recorded")
	if err := os.Mkdir(recorded, 0o755); err != nil {
		t.Fatalf("create recorded origin directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(recorded, ".git"), []byte("gitdir: "+externalBare+"\n"), 0o644); err != nil {
		t.Fatalf("write gitfile: %v", err)
	}

	err := CheckRepoPresentForRelocation(recorded)
	if !errors.Is(err, ErrRepoGone) {
		t.Fatalf("relocated bare metadata must remain a gone origin: %v", err)
	}
}

// TestValidateRelocationCleanupAdmission_HybridBareOriginRefusesKill exercises
// the kill-time consequence chain end-to-end at the layer that consumes the
// probe verdict: a cleanup-ready archived session whose recorded origin is a
// live repository in a non-bare layout with core.bare=true. Before the fix the
// probe returned ErrRepoGone for this intact origin, so admission admitted the
// kill and CleanupClaimedRepoGone would delete the archive — the only copy of
// uncommitted work. With the fix the probe reports the origin present, so
// admission must refuse the kill ("origin repo exists again") and retain both
// the archived worktree and the cleanup authorization for a later retry.
func TestValidateRelocationCleanupAdmission_HybridBareOriginRefusesKill(t *testing.T) {
	gw, claim, worktree := repoGoneCleanupClaim(t)
	gw.PreserveRelocationClaim(claim)
	repoPath := gw.GetRepoPath()
	if out, err := exec.Command("git", "init", repoPath).CombinedOutput(); err != nil {
		t.Fatalf("create origin repository: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "config", "user.email", "a@b.c").CombinedOutput(); err != nil {
		t.Fatalf("set author email: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "config", "user.name", "test").CombinedOutput(); err != nil {
		t.Fatalf("set author name: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "commit", "--allow-empty", "-m", "init").CombinedOutput(); err != nil {
		t.Fatalf("seed commit: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "config", "core.bare", "true").CombinedOutput(); err != nil {
		t.Fatalf("set core.bare: %v (%s)", err, out)
	}

	err := gw.ValidateRelocationCleanupAdmission()
	if err == nil {
		t.Fatalf("a present hybrid origin must refuse kill admission; the archive (only copy of uncommitted work) would be deleted")
	}
	if errors.Is(err, ErrRepoGone) {
		t.Fatalf("a present hybrid origin must not be classified conclusively gone: %v", err)
	}
	if !strings.Contains(err.Error(), "exists again") {
		t.Fatalf("admission must report the origin exists again, got: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(worktree, "work.txt")); statErr != nil {
		t.Fatalf("refused admission must retain the archived worktree: %v", statErr)
	}
	if recovery, ok := gw.GetRelocationRecovery(); !ok || recovery.State != RelocationRecoveryCleanupReady {
		t.Fatalf("refused admission must retain cleanup authorization for retry; ok=%v recovery=%+v", ok, recovery)
	}
}

// TestCheckRepoPresentForRelocation_AcceptsNonBareCoreWorktreeRedirect pins
// the mirror-image of the bare-branch hybrid fix: a non-bare layout whose
// config sets core.worktree to a path outside repoPath answers
// --show-toplevel with that other path while the repository's metadata, refs
// and object database remain at repoPath/.git. The metadata never moved, so
// the probe must classify the origin as present (nil) rather than issuing the
// deletion-authorizing ErrRepoGone — which would let a subsequent kill delete
// the archived worktree, the only copy of uncommitted work.
func TestCheckRepoPresentForRelocation_AcceptsNonBareCoreWorktreeRedirect(t *testing.T) {
	root := t.TempDir()
	repoPath := filepath.Join(root, "origin")
	if out, err := exec.Command("git", "init", repoPath).CombinedOutput(); err != nil {
		t.Fatalf("create origin repository: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "config", "user.email", "a@b.c").CombinedOutput(); err != nil {
		t.Fatalf("set author email: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "config", "user.name", "test").CombinedOutput(); err != nil {
		t.Fatalf("set author name: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "commit", "--allow-empty", "-m", "init").CombinedOutput(); err != nil {
		t.Fatalf("seed commit: %v (%s)", err, out)
	}
	// core.worktree must point to a path that exists, otherwise the probe
	// fails closed at os.Stat(resolvedPath) rather than reaching the
	// --absolute-git-dir fallback exercised here.
	redirect := filepath.Join(root, "elsewhere")
	if err := os.Mkdir(redirect, 0o755); err != nil {
		t.Fatalf("create redirect target: %v", err)
	}
	if out, err := exec.Command("git", "-C", repoPath, "config", "core.worktree", redirect).CombinedOutput(); err != nil {
		t.Fatalf("set core.worktree: %v (%s)", err, out)
	}

	if err := CheckRepoPresentForRelocation(repoPath); err != nil {
		t.Fatalf("non-bare core.worktree redirect repository must be a valid relocation origin: %v", err)
	}
}

// TestCheckRepoPresentForRelocation_StillGoneWhenNonBareGitfileRelocated guards
// the core.worktree acceptance above against over-broadening: a recorded
// directory whose .git is a gitfile pointing at relocated metadata is NOT the
// same repository at its recorded path. The probe confirms via
// --absolute-git-dir that the metadata root is still repoPath/.git; here the
// resolved git-dir is the external metadata, which a strict same-file
// comparison rejects, so the recorded origin must stay conclusively gone.
func TestCheckRepoPresentForRelocation_StillGoneWhenNonBareGitfileRelocated(t *testing.T) {
	root := t.TempDir()
	external := filepath.Join(root, "external")
	if out, err := exec.Command("git", "init", external).CombinedOutput(); err != nil {
		t.Fatalf("create external repository: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", external, "config", "user.email", "a@b.c").CombinedOutput(); err != nil {
		t.Fatalf("set author email: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", external, "config", "user.name", "test").CombinedOutput(); err != nil {
		t.Fatalf("set author name: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", external, "commit", "--allow-empty", "-m", "init").CombinedOutput(); err != nil {
		t.Fatalf("seed commit: %v (%s)", err, out)
	}
	// Set core.worktree on the external repo so --show-toplevel resolves off
	// the recorded path, exercising the non-bare mismatch branch (a plain
	// gitfile would keep --show-toplevel at the recorded worktree).
	redirect := filepath.Join(root, "elsewhere")
	if err := os.Mkdir(redirect, 0o755); err != nil {
		t.Fatalf("create redirect target: %v", err)
	}
	if out, err := exec.Command("git", "-C", external, "config", "core.worktree", redirect).CombinedOutput(); err != nil {
		t.Fatalf("set core.worktree: %v (%s)", err, out)
	}
	recorded := filepath.Join(root, "recorded")
	if err := os.Mkdir(recorded, 0o755); err != nil {
		t.Fatalf("create recorded origin directory: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(recorded, ".git"), []byte("gitdir: "+filepath.Join(external, ".git")+"\n"), 0o644,
	); err != nil {
		t.Fatalf("write gitfile: %v", err)
	}

	err := CheckRepoPresentForRelocation(recorded)
	if !errors.Is(err, ErrRepoGone) {
		t.Fatalf("relocated non-bare gitfile metadata must remain a gone origin: %v", err)
	}
}

// TestValidateRelocationCleanupAdmission_NonBareCoreWorktreeOriginRefusesKill
// exercises the kill-time consequence chain end-to-end at the layer that
// consumes the probe verdict: a cleanup-ready archived session whose recorded
// origin is a live non-bare repository whose config sets core.worktree to a
// path outside repoPath. Before the fix the probe returned ErrRepoGone for this
// intact origin, so admission admitted the kill and CleanupClaimedRepoGone
// would delete the archive — the only copy of uncommitted work. With the fix
// the probe reports the origin present, so admission must refuse the kill
// ("origin repo exists again") and retain both the archived worktree and the
// cleanup authorization for a later retry.
func TestValidateRelocationCleanupAdmission_NonBareCoreWorktreeOriginRefusesKill(t *testing.T) {
	gw, claim, worktree := repoGoneCleanupClaim(t)
	gw.PreserveRelocationClaim(claim)
	repoPath := gw.GetRepoPath()
	if out, err := exec.Command("git", "init", repoPath).CombinedOutput(); err != nil {
		t.Fatalf("create origin repository: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "config", "user.email", "a@b.c").CombinedOutput(); err != nil {
		t.Fatalf("set author email: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "config", "user.name", "test").CombinedOutput(); err != nil {
		t.Fatalf("set author name: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "commit", "--allow-empty", "-m", "init").CombinedOutput(); err != nil {
		t.Fatalf("seed commit: %v (%s)", err, out)
	}
	redirect := filepath.Join(filepath.Dir(repoPath), "elsewhere")
	if err := os.Mkdir(redirect, 0o755); err != nil {
		t.Fatalf("create redirect target: %v", err)
	}
	if out, err := exec.Command("git", "-C", repoPath, "config", "core.worktree", redirect).CombinedOutput(); err != nil {
		t.Fatalf("set core.worktree: %v (%s)", err, out)
	}

	err := gw.ValidateRelocationCleanupAdmission()
	if err == nil {
		t.Fatalf("a present non-bare core.worktree origin must refuse kill admission; the archive (only copy of uncommitted work) would be deleted")
	}
	if errors.Is(err, ErrRepoGone) {
		t.Fatalf("a present non-bare core.worktree origin must not be classified conclusively gone: %v", err)
	}
	if !strings.Contains(err.Error(), "exists again") {
		t.Fatalf("admission must report the origin exists again, got: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(worktree, "work.txt")); statErr != nil {
		t.Fatalf("refused admission must retain the archived worktree: %v", statErr)
	}
	if recovery, ok := gw.GetRelocationRecovery(); !ok || recovery.State != RelocationRecoveryCleanupReady {
		t.Fatalf("refused admission must retain cleanup authorization for retry; ok=%v recovery=%+v", ok, recovery)
	}
}

func TestProbeRepoGoneOrigin_IgnoresHookRepositoryOverrides(t *testing.T) {
	repoPath := filepath.Join(t.TempDir(), "origin")
	if err := exec.Command("git", "init", repoPath).Run(); err != nil {
		t.Fatalf("create origin repository: %v", err)
	}
	gw, err := NewGitWorktreeFromStorage(
		repoPath, filepath.Join(t.TempDir(), "archive"), "repo-gone", "af/repo-gone", "", false, true,
	)
	if err != nil {
		t.Fatalf("restore worktree: %v", err)
	}
	if err := gw.SetHookEnvironment([]string{"GIT_WORK_TREE"}); err != nil {
		t.Fatalf("configure hook environment: %v", err)
	}
	t.Setenv("GIT_WORK_TREE", t.TempDir())

	if err := probeRepoGoneOrigin(context.Background(), gw); err != nil {
		t.Fatalf("hook repository override changed origin classification: %v", err)
	}
}

func TestCheckRepoPresentForRelocation_RejectsAncestorRepository(t *testing.T) {
	root := t.TempDir()
	if err := exec.Command("git", "init", root).Run(); err != nil {
		t.Fatalf("create ancestor repository: %v", err)
	}
	repoPath := filepath.Join(root, "recorded-origin")
	if err := os.Mkdir(repoPath, 0o755); err != nil {
		t.Fatalf("create recorded non-Git origin: %v", err)
	}

	err := CheckRepoPresentForRelocation(repoPath)
	if !errors.Is(err, ErrRepoGone) {
		t.Fatalf("ancestor repository replaced the recorded origin classification: %v", err)
	}
}

func TestDefinitiveMissingRepository_IgnoresReasonWordsInsidePath(t *testing.T) {
	probeErr := &exec.ExitError{Stderr: []byte(
		"fatal: cannot change to '/tmp/Not a directory/repo': Permission denied\n",
	)}
	if definitiveMissingRepository(probeErr) {
		t.Fatal("a reason phrase inside the quoted pathname authorized deletion despite the terminal permission error")
	}
}

// TestDefinitiveNonGitRepository_RecognizesBothOutsideRepositoryVariants pins
// that deletion authority accepts BOTH of Git's semantically equivalent
// outside-repository diagnostics: the ceiling message searched to root, and
// the mount-point message stopped at a filesystem boundary (tmpfs /tmp). Git
// sets *nongit_ok=1 for both in setup.c, so both must authorize
// repo-gone cleanup.
func TestDefinitiveNonGitRepository_RecognizesBothOutsideRepositoryVariants(t *testing.T) {
	env := append(repositoryPathEnvironment(os.Environ()), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	for name, stderr := range map[string]string{
		"ceiling":     "fatal: not a git repository (or any of the parent directories): .git\n",
		"mount-point": "fatal: not a git repository (or any parent up to mount point /)\nStopping at filesystem boundary (GIT_DISCOVERY_ACROSS_FILESYSTEM not set).\n",
	} {
		t.Run(name, func(t *testing.T) {
			probeErr := &exec.ExitError{Stderr: []byte(stderr)}
			if !definitiveNonGitRepository(probeErr, env) {
				t.Fatalf("outside-repository diagnostic did not authorize repo-gone: stderr=%q", stderr)
			}
		})
	}
}

// TestDefinitiveNonGitRepository_FiltersUnrelatedAndGitDirErrors keeps the
// fail-closed contract: an unrelated git error or a GIT_DIR environment override
// must never authorize deletion — for either outside-repository variant.
func TestDefinitiveNonGitRepository_FiltersUnrelatedAndGitDirErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		stderr string
		env    []string
	}{
		"unrelated-error": {
			stderr: "fatal: not our message at all\n",
			env:    append(repositoryPathEnvironment(os.Environ()), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"),
		},
		"git-dir-set-ceiling": {
			stderr: "fatal: not a git repository (or any of the parent directories): .git\n",
			env:    append(append(repositoryPathEnvironment(os.Environ()), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"), "GIT_DIR=/tmp/unrelated"),
		},
		"git-dir-set-mount-point": {
			stderr: "fatal: not a git repository (or any parent up to mount point /)\n",
			env:    append(append(repositoryPathEnvironment(os.Environ()), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"), "GIT_DIR=/tmp/unrelated"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			probeErr := &exec.ExitError{Stderr: []byte(tc.stderr)}
			if definitiveNonGitRepository(probeErr, tc.env) {
				t.Fatalf("a non-matching or GIT_DIR-overridden diagnostic authorized deletion: stderr=%q", tc.stderr)
			}
		})
	}
}
