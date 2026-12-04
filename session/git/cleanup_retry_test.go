package git

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A relocation timeout latches on the GitWorktree even when a preservation
// fallback establishes a usable destination. Cleanup receives a fresh run, so
// its first destructive git command must consult that worktree-level fact too;
// otherwise it can remove the relocated workspace and only then refuse prune and
// branch deletion, retaining a record whose path no longer exists (#3135 review).
func TestCleanup_PreviousRelocateStallRefusesInitialWorktreeRemoval(t *testing.T) {
	dir := t.TempDir()
	issuedPath := filepath.Join(dir, "issued")
	script := "#!/bin/sh\necho \"$@\" >> \"" + issuedPath + "\"\nexit 0\n"
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake git: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	gw, wt := worktreeForCleanup(t)
	gw.markRelocationStalled(nil)
	previousStat := cleanupWorktreeStat
	statAttempted := false
	cleanupWorktreeStat = func(path string) (os.FileInfo, error) {
		statAttempted = true
		return previousStat(path)
	}
	t.Cleanup(func() { cleanupWorktreeStat = previousStat })
	state, cleanupErr := gw.Cleanup()

	issued, readErr := os.ReadFile(issuedPath)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		t.Fatalf("read issued commands: %v", readErr)
	}
	if strings.Contains(string(issued), "worktree remove") {
		t.Fatal("Cleanup issued its initial destructive worktree removal after relocation had already " +
			"latched this workspace as stalled; later refusals would retain a record pointing at a deleted path")
	}
	if statAttempted {
		t.Fatal("Cleanup probed a workspace path after relocation had already latched it as stalled; " +
			"the same filesystem access can wedge before the destructive-command guard runs")
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("the latched workspace must be retained intact: %v", err)
	}
	if state != CleanupStateUnknown {
		t.Fatalf("a refused cleanup must remain retryable: want CleanupStateUnknown, got %v", state)
	}
	if cleanupErr == nil {
		t.Fatal("the refusal must be reported, not returned as cleanup success")
	}
}

func TestCleanup_PersistedRelocationRecoveryRefusesPathProbe(t *testing.T) {
	gw, _ := worktreeForCleanup(t)
	primary := gw.GetWorktreePath()
	if err := gw.RestoreRelocationRecovery(RelocationRecovery{
		AlternatePath: primary + "-alternate",
		Device:        1,
		Inode:         2,
		FileType:      3,
	}); err != nil {
		t.Fatalf("restore relocation recovery: %v", err)
	}

	previousStat := cleanupWorktreeStat
	statAttempted := false
	cleanupWorktreeStat = func(path string) (os.FileInfo, error) {
		statAttempted = true
		return previousStat(path)
	}
	t.Cleanup(func() { cleanupWorktreeStat = previousStat })

	state, cleanupErr := gw.Cleanup()
	if statAttempted {
		t.Fatal("Cleanup probed an unresolved relocation candidate before establishing its identity")
	}
	if state != CleanupStateUnknown {
		t.Fatalf("unresolved relocation cleanup state = %v, want unknown", state)
	}
	if cleanupErr == nil {
		t.Fatal("unresolved relocation cleanup refusal must be reported")
	}
}

// TestCleanup_RetryAfterStall_StillRefusesTheUnboundedDelete is #1917 round-6
// finding (1): refusing once is not refusing.
//
// The dangerous shape: `git worktree remove` times out AFTER deregistering the
// checkout but BEFORE deleting its files. Attempt 1 correctly refuses the unbounded
// os.RemoveAll. finishUserKill then retries — and the retry's FRESH cleanupRun has
// unknown=false, while `worktree list` now answers "not registered" (it was
// deregistered!), so shouldRemoveWorktreeDir says yes and the unbounded delete runs
// against the same stalled filesystem, wedging the kill guard indefinitely.
//
// The knowledge that this filesystem stalls must outlive the attempt.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: attempt 2 deletes the directory (and against a
// genuinely stalled mount would never return at all).
func TestCleanup_RetryAfterStall_StillRefusesTheUnboundedDelete(t *testing.T) {
	dir := t.TempDir()
	// Attempt 1: `worktree remove` stalls (the deadline trips). Attempt 2: every
	// command answers fast, and `worktree list` reports the path unregistered —
	// exactly what a remove that deregistered-then-stalled leaves behind.
	script := `#!/bin/sh
for a in "$@"; do
  case "$a" in
    remove) if [ -f "` + dir + `/stalled" ]; then exit 128; fi; touch "` + dir + `/stalled"; exec sleep 300 ;;
    list)   exit 0 ;;
  esac
done
exit 0
`
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake git: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	prev := localGitTimeout
	localGitTimeout = 300 * time.Millisecond
	t.Cleanup(func() { localGitTimeout = prev })

	gw, wt := worktreeForCleanup(t)

	// Attempt 1: the remove stalls; the refusal is correct and already covered.
	state1, _ := gw.Cleanup()
	if state1 != CleanupStateUnknown {
		t.Fatalf("setup: attempt 1 must report unknown, got %v", state1)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("setup: attempt 1 must not have deleted the directory: %v", err)
	}

	// Attempt 2 — the retry finishUserKill makes, on the SAME workspace.
	state2, _ := gw.Cleanup()

	if _, err := os.Stat(wt); err != nil {
		t.Fatal("the RETRY ran the unbounded os.RemoveAll against a filesystem already known to " +
			"stall: the knowledge died with attempt 1's run, so the second attempt re-enters the " +
			"exact wedge this PR removes (#1917 round 6). Refusing once is not refusing.")
	}
	if state2 != CleanupStateUnknown {
		t.Fatal("the retry reported a SETTLED cleanup while the directory is still on disk: the " +
			"caller would drop the record and orphan it")
	}
}

// TestCleanup_StalledRemove_DoesNotDeleteTheRetainedWorkspacesBranch is #1917
// round-8 finding (1), and it is the worst outcome in this PR's history: we save
// the files and destroy the only pointer to them.
//
// `git worktree remove -f` times out AFTER deregistering the checkout but BEFORE
// deleting its files. removeDir correctly preserves the directory — and then
// `git branch -D` SUCCEEDS, precisely BECAUSE the checkout is now unregistered, so
// git raises no "branch is checked out" objection. The retained workspace loses its
// only ref and its unique commits become unreachable.
//
// Refusing the file deletion while destroying the metadata is worse than either
// alone: the workspace survives and nothing can find it.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: `branch -D` is issued for a workspace the same
// run just decided to retain.
func TestCleanup_StalledRemove_DoesNotDeleteTheRetainedWorkspacesBranch(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "issued")
	// `remove` stalls (after "deregistering"); every other verb answers instantly,
	// so branch -D would sail through. Each invocation is recorded.
	script := `#!/bin/sh
echo "$@" >> ` + log + `
for a in "$@"; do
  case "$a" in
    remove) exec sleep 300 ;;
  esac
done
exit 0
`
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake git: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	prev := localGitTimeout
	localGitTimeout = 300 * time.Millisecond
	t.Cleanup(func() { localGitTimeout = prev })

	gw, wt := worktreeForCleanup(t)
	state, _ := gw.Cleanup()

	if state != CleanupStateUnknown {
		t.Fatalf("setup: a stalled remove must report unknown, got %v", state)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("setup: the workspace must be retained: %v", err)
	}

	issued, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("read issued log: %v", err)
	}
	if strings.Contains(string(issued), "branch -D") {
		t.Fatal("cleanup deleted the BRANCH of a workspace it had just decided to RETAIN: the " +
			"timed-out remove deregistered the checkout, so branch -D no longer errors and the " +
			"retained files lose their only ref — unique commits become unreachable. Saving the " +
			"files and destroying the pointer to them is worse than either alone (#1917 round 8). " +
			"Unknown must gate EVERY destructive act in the run, not only the file deletion.")
	}
	if strings.Contains(string(issued), "worktree prune") {
		t.Fatal("cleanup pruned worktree metadata for a workspace it had just decided to retain")
	}
}

// TestCleanup_FailedRegistrationProbe_DoesNotDeleteTheDirectory pins the
// #8183 property on the Cleanup caller, scoped to the gate: after a
// "validation failed" removal, a `git worktree list` that cannot produce a
// verdict — here a non-zero exit, the same class as a signal kill or a
// command that never started — is a state change between the two commands,
// never the corrupted repo #726 measures (a missing worktree .git lists with
// exit 0 and still deletes through the answered listing —
// TestRemoveWorktreeDir_CorruptedPointerIsCleanedNotDeadEnded pins that).
// The string gate may not authorize the delete — the directory survives —
// but the failure is not in master's latch set, so the run still reports what
// master reports for it: settled-with-error, which is what #478's
// best-effort kill contract needs — the record drops, only the files stay.
func TestCleanup_FailedRegistrationProbe_DoesNotDeleteTheDirectory(t *testing.T) {
	// Every git command fails, instantly. Nothing stalls.
	bin := t.TempDir()
	script := "#!/bin/sh\necho 'fatal: validation failed' >&2\nexit 128\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake git: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	prev := localGitTimeout
	localGitTimeout = 5 * time.Second // generous: nothing here should ever reach it
	t.Cleanup(func() { localGitTimeout = prev })

	gw, wt := worktreeForCleanup(t)
	state, _ := gw.Cleanup()

	if _, err := os.Stat(wt); err != nil {
		t.Fatal("the registration probe could not answer, so the string gate may not run — " +
			"Cleanup must retain the directory even while the record drops (#8183)")
	}
	if state != CleanupSettled {
		t.Fatalf("a probe failure outside master's latch set must not change the reported "+
			"state — master's settled-with-error is the #478 best-effort contract: want "+
			"CleanupSettled, got %v", state)
	}
}

// TestCleanup_SignalKilledList_DoesNotDeleteTheDirectory pins the #8183
// property for a `git worktree list` that dies to a signal mid-run: it ran,
// and produced no verdict, so it is unanswered and the "validation failed"
// string gate may not authorize the delete — the directory survives. A
// signal kill is not in master's latch set, so the run still reports
// settled-with-error: the record drops the way #478's best-effort kill
// contract requires, and only the files are left.
func TestCleanup_SignalKilledList_DoesNotDeleteTheDirectory(t *testing.T) {
	stubGitAnswers(t, map[string]string{
		"remove": `echo 'fatal: validation failed' >&2; exit 128`,
		"list":   `kill -KILL $$`,
	})
	prev := localGitTimeout
	localGitTimeout = 5 * time.Second // generous: nothing here should ever reach it
	t.Cleanup(func() { localGitTimeout = prev })

	gw, wt := worktreeForCleanup(t)
	state, _ := gw.Cleanup()

	if _, err := os.Stat(wt); err != nil {
		t.Fatal("a signal-killed list produced no verdict — Cleanup must retain the directory " +
			"even while the record drops (#8183)")
	}
	if state != CleanupSettled {
		t.Fatalf("a killed probe is outside master's latch set — it must not change the "+
			"reported state or the kill is blocked forever: want CleanupSettled, got %v", state)
	}
}

// TestCleanup_UnstartedList_DoesNotDeleteTheDirectory pins the #8183 property
// for a `git worktree list` that never started — the fork-EAGAIN /
// binary-EACCES class, faked here by the shell's exec of a binary that does
// not exist: no listing process ever ran, so nothing about the registration
// was asked and the "validation failed" gate may not authorize the delete —
// the directory survives. A spawn failure is not in master's latch set, so
// the run still reports settled-with-error and the record drops (#478).
func TestCleanup_UnstartedList_DoesNotDeleteTheDirectory(t *testing.T) {
	stubGitAnswers(t, map[string]string{
		"remove": `echo 'fatal: validation failed' >&2; exit 128`,
		"list":   `exec /nonexistent-af-git-8183`,
	})
	prev := localGitTimeout
	localGitTimeout = 5 * time.Second // generous: nothing here should ever reach it
	t.Cleanup(func() { localGitTimeout = prev })

	gw, wt := worktreeForCleanup(t)
	state, _ := gw.Cleanup()

	if _, err := os.Stat(wt); err != nil {
		t.Fatal("a list that never started produced no verdict — Cleanup must retain the " +
			"directory even while the record drops (#8183)")
	}
	if state != CleanupSettled {
		t.Fatalf("an unstarted probe is outside master's latch set — it must not change the "+
			"reported state or the kill is blocked forever: want CleanupSettled, got %v", state)
	}
}
