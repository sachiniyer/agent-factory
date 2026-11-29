package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestCleanupClaimedRepoGone_DoubleFailureRetainsSecuredRoot(t *testing.T) {
	gw, claim, worktree := repoGoneCleanupClaim(t)
	previousAfterClaim := removeTreeAfterEntryClaim
	removeTreeAfterEntryClaim = func(_ *os.File, parentPath, claimedName, originalName string) error {
		if parentPath != filepath.Dir(worktree) {
			return nil
		}
		secured := filepath.Join(parentPath, claimedName)
		if err := os.WriteFile(filepath.Join(secured, "late-work.txt"), []byte("writer survived"), 0o644); err != nil {
			return err
		}
		original := filepath.Join(parentPath, originalName)
		if err := os.Mkdir(original, 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(original, "replacement.txt"), []byte("not ours"), 0o644)
	}
	t.Cleanup(func() { removeTreeAfterEntryClaim = previousAfterClaim })

	state, err := gw.CleanupClaimedRepoGone(claim)
	if state != CleanupStateUnknown || err == nil {
		t.Fatalf("double unlink/restore failure must remain retryable; state=%v err=%v", state, err)
	}
	recovery, retained := gw.GetRelocationRecovery()
	if !retained || recovery.State != RelocationRecoveryCleanupFinalizing || recovery.AlternatePath == "" {
		t.Fatalf("secured root lost its discoverable finalization handle; retained=%v recovery=%+v", retained, recovery)
	}
	if _, err := os.Stat(filepath.Join(worktree, "replacement.txt")); err != nil {
		t.Fatalf("cleanup disturbed the same-path replacement: %v", err)
	}
	if _, err := os.Stat(filepath.Join(recovery.AlternatePath, "late-work.txt")); err != nil {
		t.Fatalf("persisted alternate does not identify the secured archive: %v", err)
	}
	if err := gw.ValidateRelocationCleanupAdmission(); !errors.Is(err, ErrRelocateStateUnknown) {
		t.Fatalf("repopulated secured finalization root must be refused before the kill commit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(worktree, "replacement.txt")); err != nil {
		t.Fatalf("pre-commit refusal disturbed the same-path replacement: %v", err)
	}
	if _, err := os.Stat(filepath.Join(recovery.AlternatePath, "late-work.txt")); err != nil {
		t.Fatalf("pre-commit refusal disturbed the secured archive: %v", err)
	}

	removeTreeAfterEntryClaim = previousAfterClaim
	if err := os.Remove(filepath.Join(recovery.AlternatePath, "late-work.txt")); err != nil {
		t.Fatalf("empty secured root for retry: %v", err)
	}
	if err := gw.ValidateRelocationCleanupAdmission(); err != nil {
		t.Fatalf("empty secured finalization root should pass admission: %v", err)
	}
	retry, err := gw.ClaimRelocationSource()
	if err != nil {
		t.Fatalf("resolve secured finalization root: %v", err)
	}
	state, err = gw.CleanupClaimedRepoGone(retry)
	if state != CleanupSettled || err != nil {
		t.Fatalf("secured-root retry did not settle: state=%v err=%v", state, err)
	}
	if _, err := os.Stat(filepath.Join(worktree, "replacement.txt")); err != nil {
		t.Fatalf("secured-root retry deleted the replacement: %v", err)
	}
}

func TestCleanupClaimedRepoGone_FinalizingGenerationChangeRetainsRecord(t *testing.T) {
	gw, claim, worktree := repoGoneCleanupClaim(t)
	if err := os.Remove(filepath.Join(worktree, "work.txt")); err != nil {
		t.Fatalf("empty finalizing root: %v", err)
	}
	finalizing, err := NewGitWorktreeFromStorage(
		gw.GetRepoPath(), worktree, "repo-gone", "af/repo-gone", "", false, true,
	)
	if err != nil {
		t.Fatalf("restore finalizing worktree: %v", err)
	}
	if err := finalizing.RestoreRelocationRecovery(RelocationRecovery{
		State: RelocationRecoveryCleanupFinalizing, IdentityKnown: true,
		Device: claim.identity.device, Inode: claim.identity.inode, FileType: claim.identity.fileType,
		CleanupGeneration: claim.cleanupGeneration,
	}); err != nil {
		t.Fatalf("restore finalizing recovery: %v", err)
	}
	finalizingClaim, err := finalizing.ClaimRelocationSource()
	if err != nil {
		t.Fatalf("claim finalizing root: %v", err)
	}
	if err := unix.Setxattr(worktree, cleanupGenerationXattr, []byte("changed-after-admission"), 0); err != nil {
		t.Fatalf("change generation after admission: %v", err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "late-work.txt"), []byte("writer survived"), 0o644); err != nil {
		t.Fatalf("repopulate changed-generation root: %v", err)
	}

	state, err := finalizing.CleanupClaimedRepoGone(finalizingClaim)
	if state != CleanupStateUnknown || err == nil {
		t.Fatalf("changed finalizing generation must remain unresolved; state=%v err=%v", state, err)
	}
	if _, err := os.Stat(filepath.Join(worktree, "late-work.txt")); err != nil {
		t.Fatalf("cleanup touched changed-generation work: %v", err)
	}
	recovery, retained := finalizing.GetRelocationRecovery()
	if !retained || recovery.State != RelocationRecoveryCleanupFinalizing {
		t.Fatalf("changed generation lost its finalizing record; retained=%v recovery=%+v", retained, recovery)
	}
}

// awaitOrDump waits for ch and, instead of hanging the package until the go test
// timeout, fails fast with every goroutine's stack (#6128: the only evidence of
// the two earlier hangs was the test goroutine parked in a receive).
func awaitOrDump(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(deadlineObservationBudget):
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		t.Fatalf("timed out after %s waiting for %s; goroutines:\n%s", deadlineObservationBudget, what, buf)
	}
}

// The cleanup deadline is fired by the test once the worker is parked inside the
// delete, not by a 25ms wall-clock timer (#6128). The timer covers the worker's
// whole run, including RevalidateRelocationClaim and the retained-tree step before
// the delete; on a loaded runner it expired first, the stall record then made the
// worker's finalization checkpoint refuse (correctly), the stub returned before
// close(started), and the test parked on <-started forever.
func TestCleanupClaimedRepoGone_LateLiveSuccessRetainsFinalizationFence(t *testing.T) {
	gw, claim, worktree := repoGoneCleanupClaim(t)
	previousRemove := repoGoneRemoveDirectory
	previousDeadline := repoGoneCleanupDeadline
	started := make(chan struct{})
	release := make(chan struct{})
	workerFinished := make(chan struct{})
	fire := make(chan time.Time)
	var workerErr error
	repoGoneCleanupDeadline = func() (<-chan time.Time, func()) { return fire, func() {} }
	repoGoneRemoveDirectory = func(path string, _ pathIdentity, _ string, checkpoint func(string) error) (err error) {
		defer func() { workerErr = err; close(workerFinished) }()
		secured := path + "-secured"
		if err := os.Rename(path, secured); err != nil {
			return err
		}
		if err := checkpoint(secured); err != nil {
			return err
		}
		close(started)
		<-release
		return os.RemoveAll(secured)
	}
	t.Cleanup(func() {
		repoGoneRemoveDirectory = previousRemove
		repoGoneCleanupDeadline = previousDeadline
	})

	type result struct {
		state CleanupState
		err   error
		late  <-chan error
	}
	done := make(chan result, 1)
	go func() {
		// The late-result form: the channel the deadline arm returns is sent
		// after the abandoned worker releases the root fence, so reading it
		// below is the happens-before edge for the retry claim.
		state, err, late := gw.CleanupClaimedRepoGoneWithLateResult(claim)
		done <- result{state: state, err: err, late: late}
	}()
	select {
	case <-started:
	case <-workerFinished:
		t.Fatalf("the delete worker ended before it was parked: %v", workerErr)
	case <-time.After(deadlineObservationBudget):
		close(release)
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		t.Fatalf("the delete worker never reached its parked step; goroutines:\n%s", buf)
	}
	fire <- time.Now()
	var observed result
	select {
	case observed = <-done:
	case <-time.After(deadlineObservationBudget):
		close(release)
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		t.Fatalf("cleanup did not return after its deadline fired; goroutines:\n%s", buf)
	}
	if observed.state != CleanupStateUnknown || !errors.Is(observed.err, context.DeadlineExceeded) {
		close(release)
		awaitOrDump(t, workerFinished, "the delete worker")
		t.Fatalf("live cleanup did not return at its deadline: state=%v err=%v", observed.state, observed.err)
	}
	close(release)
	awaitOrDump(t, workerFinished, "the delete worker to finish")
	select {
	case lateErr := <-observed.late:
		if lateErr != nil {
			t.Fatalf("late descriptor cleanup reported a failure: %v", lateErr)
		}
	case <-time.After(deadlineObservationBudget):
		t.Fatal("the abandoned descriptor worker never reported its late result")
	}

	recovery, retained := gw.GetRelocationRecovery()
	if !retained || recovery.State != RelocationRecoveryCleanupFinalizing {
		t.Fatalf("late live success dropped its durable finalization fence; retained=%v recovery=%+v", retained, recovery)
	}
	retry, err := gw.ClaimRelocationSource()
	if err != nil {
		t.Fatalf("claim late live finalization: %v", err)
	}
	state, err := gw.CleanupClaimedRepoGone(retry)
	if err != nil || state != CleanupSettled {
		t.Fatalf("finalize late live cleanup: state=%v err=%v", state, err)
	}
	if _, err := os.Stat(worktree); !os.IsNotExist(err) {
		t.Fatalf("late live cleanup unexpectedly rematerialized the removed archive: %v", err)
	}
}

// finalizingRepoGoneClaim returns a worktree handle whose durable record is
// already cleanup_finalizing over an empty root — the shape a descriptor walk
// leaves after checkpointing an emptied archive and dying before the root
// unlink — claimed and ready for the finalizing consumption path.
func finalizingRepoGoneClaim(t *testing.T) (*GitWorktree, RelocationClaim, string) {
	t.Helper()
	gw, claim, worktree := repoGoneCleanupClaim(t)
	if err := os.Remove(filepath.Join(worktree, "work.txt")); err != nil {
		t.Fatalf("empty the finalizing root: %v", err)
	}
	finalizing, err := NewGitWorktreeFromStorage(
		gw.GetRepoPath(), worktree, "repo-gone", "af/repo-gone", "", false, true,
	)
	if err != nil {
		t.Fatalf("restore finalizing worktree: %v", err)
	}
	if err := finalizing.RestoreRelocationRecovery(RelocationRecovery{
		State: RelocationRecoveryCleanupFinalizing, IdentityKnown: true,
		Device: claim.identity.device, Inode: claim.identity.inode, FileType: claim.identity.fileType,
		CleanupGeneration: claim.cleanupGeneration,
	}); err != nil {
		t.Fatalf("restore finalizing recovery: %v", err)
	}
	finalizingClaim, err := finalizing.ClaimRelocationSource()
	if err != nil {
		t.Fatalf("claim finalizing root: %v", err)
	}
	return finalizing, finalizingClaim, worktree
}

// repoGoneCleanupResult is one repo-gone cleanup call's full return: the
// settled/unknown state, its error, and the late-result channel a deadline
// leaves for reconciliation.
type repoGoneCleanupResult struct {
	state CleanupState
	err   error
	late  <-chan error
}

// awaitRepoGoneCleanupResult waits for a cleanup call that a deadline has
// already fired at. Every handoff in these tests is bounded so a regression
// fails here with this message inside deadlineObservationBudget instead of
// hanging the package to -timeout (#7997 review P3).
func awaitRepoGoneCleanupResult(t *testing.T, done <-chan repoGoneCleanupResult, what string) repoGoneCleanupResult {
	t.Helper()
	select {
	case observed := <-done:
		return observed
	case <-time.After(deadlineObservationBudget):
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		t.Fatalf("timed out after %s waiting for %s; goroutines:\n%s", deadlineObservationBudget, what, buf)
		return repoGoneCleanupResult{}
	}
}

// TestCleanupClaimedRepoGone_PostCheckpointDeadlineFencesSecondClaim pins the
// fence half of the repo-gone deadline contract (#7997 review): a finalizing
// worker abandoned after its checkpoint keeps cleanup_finalizing rather than
// cleanup_stalled, so CleanupRetryPending reads false — yet the abandoned
// worker may still be inside its rename/unlink tail. Every further claim of
// the same root must be refused while that worker is outstanding, or a second
// worker can find the secured alternate absent after the first worker restores
// the primary name and report settled while the root is back at its primary
// path. The fence comes from the deadline itself, not from the record.
func TestCleanupClaimedRepoGone_PostCheckpointDeadlineFencesSecondClaim(t *testing.T) {
	finalizing, claim, worktree := finalizingRepoGoneClaim(t)

	previousDeadline := repoGoneCleanupDeadline
	previousAfter := removeTreeAfterEntryClaim
	fire := make(chan time.Time, 1)
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseWorker := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseWorker()
	var once sync.Once
	var mu sync.Mutex
	first := true
	repoGoneCleanupDeadline = func() (<-chan time.Time, func()) { return fire, func() {} }
	removeTreeAfterEntryClaim = func(directory *os.File, path, claimedName, entryName string) error {
		mu.Lock()
		park := first && path == filepath.Dir(worktree)
		if park {
			first = false
		}
		mu.Unlock()
		if park {
			once.Do(func() { close(started) })
			<-release
		}
		return nil
	}
	t.Cleanup(func() {
		repoGoneCleanupDeadline = previousDeadline
		removeTreeAfterEntryClaim = previousAfter
	})

	done := make(chan repoGoneCleanupResult, 1)
	go func() {
		state, err, late := finalizing.CleanupClaimedRepoGoneWithLateResult(claim)
		done <- repoGoneCleanupResult{state, err, late}
	}()
	// The park lands after the checkpoint and the secure rename, inside the
	// unlink tail: the abandoned worker below is the exact interleaving a
	// stale mount produces there.
	awaitOrDump(t, started, "the finalizing worker parked after its root rename")
	fire <- time.Now()
	observed := awaitRepoGoneCleanupResult(t, done, "the finalizing cleanup to return at its deadline")
	if observed.state != CleanupStateUnknown || !errors.Is(observed.err, context.DeadlineExceeded) || observed.late == nil {
		t.Fatalf("finalizing cleanup did not time out into the late-result contract: %+v", observed)
	}
	if recovery, retained := finalizing.GetRelocationRecovery(); !retained ||
		recovery.State != RelocationRecoveryCleanupFinalizing {
		t.Fatalf("post-checkpoint deadline lost the durable finalizing fence: retained=%v recovery=%+v", retained, recovery)
	}

	// While the first worker is still parked inside the tail, the same root's
	// next claim must be refused — by the deadline-armed process fence, not by
	// the record reading cleanup_stalled (it deliberately still reads
	// cleanup_finalizing, so CleanupRetryPending cannot be the guard).
	if _, err := finalizing.ClaimRelocationSource(); err == nil {
		t.Fatal("a second claim was granted the root while its abandoned worker was still inside the rename/unlink tail")
	}

	releaseWorker()
	select {
	case lateErr := <-observed.late:
		if lateErr != nil {
			t.Fatalf("late finalizing cleanup reported a failure: %v", lateErr)
		}
	case <-time.After(deadlineObservationBudget):
		t.Fatal("the abandoned finalizing worker never reported its late result")
	}

	// Once the late result has arrived the fence lifts: the root is gone, the
	// finalizing record resolves to a root-gone claim, and cleanup settles.
	repoGoneCleanupDeadline = previousDeadline
	retry, err := finalizing.ClaimRelocationSource()
	if err != nil {
		t.Fatalf("claim after the abandoned worker's late result: %v", err)
	}
	state, err := finalizing.CleanupClaimedRepoGone(retry)
	if err != nil || state != CleanupSettled {
		t.Fatalf("cleanup after the abandoned worker's late result did not settle: state=%v err=%v", state, err)
	}
	if _, err := os.Stat(worktree); !os.IsNotExist(err) {
		t.Fatalf("the removed finalizing root rematerialized at %s: %v", worktree, err)
	}
}

// TestCleanupClaimedRepoGone_DescriptorDeadlineFencesSecondClaim pins the same
// fence on the descriptor-walk tail, which had the window on master before the
// finalizing path ever ran in a worker: a worker parked after the root's
// checkpoint+rename abandons at the deadline, and a second claim of the same
// root must refuse until the abandoned worker's late result arrives.
func TestCleanupClaimedRepoGone_DescriptorDeadlineFencesSecondClaim(t *testing.T) {
	gw, claim, worktree := repoGoneCleanupClaim(t)
	previousDeadline := repoGoneCleanupDeadline
	previousAfter := removeTreeAfterEntryClaim
	previousReap := repoGoneReapMatching
	repoGoneReapMatching = func(string, func(int) bool) {}
	fire := make(chan time.Time, 1)
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseWorker := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseWorker()
	var once sync.Once
	var mu sync.Mutex
	first := true
	repoGoneCleanupDeadline = func() (<-chan time.Time, func()) { return fire, func() {} }
	removeTreeAfterEntryClaim = func(directory *os.File, path, claimedName, entryName string) error {
		mu.Lock()
		park := first && path == filepath.Dir(worktree)
		if park {
			first = false
		}
		mu.Unlock()
		if park {
			once.Do(func() { close(started) })
			<-release
		}
		return nil
	}
	t.Cleanup(func() {
		repoGoneCleanupDeadline = previousDeadline
		removeTreeAfterEntryClaim = previousAfter
		repoGoneReapMatching = previousReap
	})

	done := make(chan repoGoneCleanupResult, 1)
	go func() {
		state, err, late := gw.CleanupClaimedRepoGoneWithLateResult(claim)
		done <- repoGoneCleanupResult{state, err, late}
	}()
	// The descriptor worker is parked between the root's secure rename and
	// its unlink — after the checkpoint wrote cleanup_finalizing.
	awaitOrDump(t, started, "the descriptor worker parked after the root rename")
	fire <- time.Now()
	observed := awaitRepoGoneCleanupResult(t, done, "the descriptor cleanup to return at its deadline")
	if observed.state != CleanupStateUnknown || !errors.Is(observed.err, context.DeadlineExceeded) || observed.late == nil {
		t.Fatalf("descriptor cleanup did not time out into the late-result contract: %+v", observed)
	}
	if recovery, retained := gw.GetRelocationRecovery(); !retained ||
		recovery.State != RelocationRecoveryCleanupFinalizing {
		t.Fatalf("descriptor deadline lost the durable finalizing fence: retained=%v recovery=%+v", retained, recovery)
	}

	if _, err := gw.ClaimRelocationSource(); err == nil {
		t.Fatal("a second claim was granted the root while its abandoned descriptor worker was still inside the rename/unlink tail")
	}

	releaseWorker()
	select {
	case lateErr := <-observed.late:
		if lateErr != nil {
			t.Fatalf("late descriptor cleanup reported a failure: %v", lateErr)
		}
	case <-time.After(deadlineObservationBudget):
		t.Fatal("the abandoned descriptor worker never reported its late result")
	}

	repoGoneCleanupDeadline = previousDeadline
	retry, err := gw.ClaimRelocationSource()
	if err != nil {
		t.Fatalf("claim after the abandoned descriptor worker's late result: %v", err)
	}
	state, err := gw.CleanupClaimedRepoGone(retry)
	if err != nil || state != CleanupSettled {
		t.Fatalf("cleanup after the abandoned worker's late result did not settle: state=%v err=%v", state, err)
	}
	if _, err := os.Stat(worktree); !os.IsNotExist(err) {
		t.Fatalf("the removed descriptor root rematerialized at %s: %v", worktree, err)
	}
}

// TestCleanupClaimedRepoGone_PreCheckpointDeadlineLeavesSettlingRecord pins
// the durable-evidence half of the repo-gone deadline contract (#7997 review):
// a deadline that lands before the worker's checkpoint must leave a record
// from which the root's later absence still settles. Demoting the claim to
// cleanup_stalled would be restored as cleanup_ready on the next daemon, and
// an absent empty root would then refuse every claim with "cannot resolve
// stalled worktree path", leaving the session undeletable.
func TestCleanupClaimedRepoGone_PreCheckpointDeadlineLeavesSettlingRecord(t *testing.T) {
	finalizing, claim, worktree := finalizingRepoGoneClaim(t)

	previousDeadline := repoGoneCleanupDeadline
	previousBefore := removeTreeBeforeEntryClaim
	fire := make(chan time.Time, 1)
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseWorker := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseWorker()
	var once sync.Once
	repoGoneCleanupDeadline = func() (<-chan time.Time, func()) { return fire, func() {} }
	removeTreeBeforeEntryClaim = func(directory *os.File, path string) error {
		if path == filepath.Dir(worktree) {
			once.Do(func() { close(started) })
			<-release
		}
		return nil
	}
	t.Cleanup(func() {
		repoGoneCleanupDeadline = previousDeadline
		removeTreeBeforeEntryClaim = previousBefore
	})

	done := make(chan repoGoneCleanupResult, 1)
	go func() {
		state, err, late := finalizing.CleanupClaimedRepoGoneWithLateResult(claim)
		done <- repoGoneCleanupResult{state, err, late}
	}()
	// removeTreeBeforeEntryClaim runs before the rename and before the
	// checkpoint write inside it, so this deadline lands pre-checkpoint.
	awaitOrDump(t, started, "the finalizing worker parked before its checkpoint")
	fire <- time.Now()
	observed := awaitRepoGoneCleanupResult(t, done, "the finalizing cleanup to return at its deadline")
	if observed.state != CleanupStateUnknown || !errors.Is(observed.err, context.DeadlineExceeded) || observed.late == nil {
		t.Fatalf("finalizing cleanup did not time out into the late-result contract: %+v", observed)
	}
	recovery, retained := finalizing.GetRelocationRecovery()
	if !retained || recovery.State != RelocationRecoveryCleanupFinalizing {
		t.Fatalf("pre-checkpoint deadline demoted the durable finalizing record; retained=%v recovery=%+v", retained, recovery)
	}

	releaseWorker()
	select {
	case lateErr := <-observed.late:
		// The deadline released ownership before the worker reached the
		// checkpoint, so the late result is the checkpoint refusal — the
		// durable finalizing record remains the retry handle.
		if lateErr == nil {
			t.Fatal("late finalizing cleanup should report the checkpoint refusal after the deadline released ownership")
		}
	case <-time.After(deadlineObservationBudget):
		t.Fatal("the abandoned finalizing worker never reported its late result")
	}

	// The empty root is then removed outside af — by hand, or by the released
	// worker itself — and the durable record must still settle its absence.
	if err := os.Remove(worktree); err != nil {
		t.Fatalf("remove the emptied finalizing root: %v", err)
	}
	repoGoneCleanupDeadline = previousDeadline

	// In-process: the surviving finalizing record resolves absence to a
	// root-gone claim and settles.
	retry, err := finalizing.ClaimRelocationSource()
	if err != nil {
		t.Fatalf("claim over the deadline's durable record: %v", err)
	}
	state, err := finalizing.CleanupClaimedRepoGone(retry)
	if err != nil || state != CleanupSettled {
		t.Fatalf("the durable record left by the deadline did not settle an absent root: state=%v err=%v", state, err)
	}
	if _, retained := finalizing.GetRelocationRecovery(); retained {
		t.Fatal("settling the absent root left a recovery record behind")
	}

	// Across a restart the same record restores as cleanup_finalizing — never
	// the cleanup_ready that a cleanup_stalled demotion would produce — and
	// resolves the absent root the same way.
	reloaded, err := NewGitWorktreeFromStorage(
		finalizing.GetRepoPath(), worktree, "repo-gone", "af/repo-gone", "", false, true,
	)
	if err != nil {
		t.Fatalf("recreate worktree handle after restart: %v", err)
	}
	if err := reloaded.RestoreRelocationRecovery(recovery); err != nil {
		t.Fatalf("restore the deadline's durable record after restart: %v", err)
	}
	if _, restored, ok := reloaded.RelocationSnapshot(); !ok ||
		restored.State != RelocationRecoveryCleanupFinalizing {
		t.Fatalf("the durable record did not survive a restart as finalizing: ok=%v recovery=%+v", ok, restored)
	}
	retry, err = reloaded.ClaimRelocationSource()
	if err != nil {
		t.Fatalf("claim over the restored durable record: %v", err)
	}
	state, err = reloaded.CleanupClaimedRepoGone(retry)
	if err != nil || state != CleanupSettled {
		t.Fatalf("the restored durable record did not settle an absent root: state=%v err=%v", state, err)
	}
}

// TestCleanupClaimedRepoGone_AbnormalWorkerExitPublishesNothing pins the
// abnormal-exit half of the deadline-worker contract (#8006 review N4): a
// worker publishes a result only if its body returned. If the body unwinds
// without returning — a panic in the daemon's checkpoint persist callback or
// anything else on its stack, modeled deterministically by runtime.Goexit,
// which runs the same defers without killing the test binary — the deferred
// send must publish nothing: the zero err it was carrying would otherwise be
// read by the caller as CleanupSettled while the root is still on disk. With
// nothing sent the caller exits only through its deadline, reporting Unknown;
// release() stays deferred, so the dead worker's root fence still drops on
// the way out.
func TestCleanupClaimedRepoGone_AbnormalWorkerExitPublishesNothing(t *testing.T) {
	// awaitAbnormalDeadline drives the assertion shared by both workers: the
	// seam has already made the worker body Goexit, so once the unwind's
	// deferred release drops the fence, an unconditional deferred send — the
	// shape under test — has already delivered its nil result or never will.
	awaitAbnormalDeadline := func(
		t *testing.T,
		gw *GitWorktree, claim RelocationClaim, worktree string,
		started <-chan struct{}, fire chan<- time.Time,
		done <-chan repoGoneCleanupResult,
		expectedRecovery RelocationRecoveryState,
	) {
		t.Helper()
		awaitOrDump(t, started, "the cleanup worker to reach its Goexit seam")
		fenceDeadline := time.Now().Add(deadlineObservationBudget)
		for repoGoneCleanupRootFenced(claim.identity) {
			if time.Now().After(fenceDeadline) {
				t.Fatal("the aborted worker never released the root fence")
			}
			time.Sleep(5 * time.Millisecond)
		}
		// The fence is down, so the deferred send decision is already made; a
		// bounded grace receive separates "published" from "published nothing"
		// before the deadline is armed.
		select {
		case early := <-done:
			t.Fatalf(
				"an abnormal worker exit published a result the caller read as state=%v err=%v while the root is still on disk at %s",
				early.state, early.err, worktree,
			)
		case <-time.After(2 * time.Second):
		}
		fire <- time.Now()
		observed := awaitRepoGoneCleanupResult(t, done, "the cleanup call to return at its deadline")
		if observed.state != CleanupStateUnknown || !errors.Is(observed.err, context.DeadlineExceeded) {
			t.Fatalf(
				"an abnormal worker exit must leave the caller to its deadline, not publish a result: state=%v err=%v",
				observed.state, observed.err,
			)
		}
		if _, err := os.Stat(worktree); err != nil {
			t.Fatalf("the aborted worker must leave the root on disk: %v", err)
		}
		if recovery, retained := gw.GetRelocationRecovery(); !retained || recovery.State != expectedRecovery {
			t.Fatalf("the deadline's durable record is %+v retained=%v, want state %s", recovery, retained, expectedRecovery)
		}
	}

	t.Run("finalizing worker", func(t *testing.T) {
		finalizing, claim, worktree := finalizingRepoGoneClaim(t)
		previousDeadline := repoGoneCleanupDeadline
		previousBefore := removeTreeBeforeEntryClaim
		fire := make(chan time.Time, 1)
		started := make(chan struct{})
		var once sync.Once
		repoGoneCleanupDeadline = func() (<-chan time.Time, func()) { return fire, func() {} }
		removeTreeBeforeEntryClaim = func(directory *os.File, path string) error {
			if path == filepath.Dir(worktree) {
				once.Do(func() { close(started) })
				runtime.Goexit()
			}
			return nil
		}
		t.Cleanup(func() {
			repoGoneCleanupDeadline = previousDeadline
			removeTreeBeforeEntryClaim = previousBefore
		})
		done := make(chan repoGoneCleanupResult, 1)
		go func() {
			state, err, late := finalizing.CleanupClaimedRepoGoneWithLateResult(claim)
			done <- repoGoneCleanupResult{state, err, late}
		}()
		awaitAbnormalDeadline(
			t, finalizing, claim, worktree, started, fire, done,
			RelocationRecoveryCleanupFinalizing,
		)
	})

	t.Run("descriptor worker", func(t *testing.T) {
		gw, claim, worktree := repoGoneCleanupClaim(t)
		previousDeadline := repoGoneCleanupDeadline
		previousRetained := repoGoneCleanupRetainedTrees
		previousReap := repoGoneReapMatching
		repoGoneReapMatching = func(string, func(int) bool) {}
		fire := make(chan time.Time, 1)
		started := make(chan struct{})
		var once sync.Once
		repoGoneCleanupDeadline = func() (<-chan time.Time, func()) { return fire, func() {} }
		// The first call inside the descriptor worker's body.
		repoGoneCleanupRetainedTrees = func(*GitWorktree) error {
			once.Do(func() { close(started) })
			runtime.Goexit()
			return nil
		}
		t.Cleanup(func() {
			repoGoneCleanupDeadline = previousDeadline
			repoGoneCleanupRetainedTrees = previousRetained
			repoGoneReapMatching = previousReap
		})
		done := make(chan repoGoneCleanupResult, 1)
		go func() {
			state, err, late := gw.CleanupClaimedRepoGoneWithLateResult(claim)
			done <- repoGoneCleanupResult{state, err, late}
		}()
		awaitAbnormalDeadline(
			t, gw, claim, worktree, started, fire, done,
			RelocationRecoveryCleanupStalled,
		)
	})
}
