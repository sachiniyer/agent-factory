package git

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
// but the failure is not in master's latch set, so the run still reports the
// state master reports: Settled, which is what #478's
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
			"state — master's Settled state is the #478 best-effort contract: want "+
			"CleanupSettled, got %v", state)
	}
}

// TestCleanup_SignalKilledList_DoesNotDeleteTheDirectory pins the #8183
// property for a `git worktree list` that dies to a signal mid-run: it ran,
// and produced no verdict, so it is unanswered and the "validation failed"
// string gate may not authorize the delete — the directory survives. A
// signal kill is not in master's latch set, so the run still reports
// master's Settled state: the record drops the way #478's best-effort kill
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
	state, cleanupErr := gw.Cleanup()

	if _, err := os.Stat(wt); err != nil {
		t.Fatal("a signal-killed list produced no verdict — Cleanup must retain the directory " +
			"even while the record drops (#8183)")
	}
	if state != CleanupSettled {
		t.Fatalf("a killed probe is outside master's latch set — it must not change the "+
			"reported state or the kill is blocked forever: want CleanupSettled, got %v", state)
	}
	// S9: the refusal names the command that could not answer and the path it
	// left in place — a bare "signal: killed" says neither.
	require.Error(t, cleanupErr)
	assert.Contains(t, cleanupErr.Error(), "worktree list --porcelain -z",
		"the refusal must name the failed command, got %v", cleanupErr)
	assert.Contains(t, cleanupErr.Error(), wt,
		"the refusal must name the path left in place, got %v", cleanupErr)
}

// TestCleanup_UnstartedList_DoesNotDeleteTheDirectory pins the #8183 property
// for a `git worktree list` that never started — the fork-EAGAIN /
// binary-EACCES class, faked here by the shell's exec of a binary that does
// not exist: no listing process ever ran, so nothing about the registration
// was asked and the "validation failed" gate may not authorize the delete —
// the directory survives. A spawn failure is not in master's latch set, so
// the run still reports master's Settled state and the record drops (#478).
func TestCleanup_UnstartedList_DoesNotDeleteTheDirectory(t *testing.T) {
	stubGitAnswers(t, map[string]string{
		"remove": `echo 'fatal: validation failed' >&2; exit 128`,
		"list":   `exec /nonexistent-af-git-8183`,
	})
	prev := localGitTimeout
	localGitTimeout = 5 * time.Second // generous: nothing here should ever reach it
	t.Cleanup(func() { localGitTimeout = prev })

	gw, wt := worktreeForCleanup(t)
	state, cleanupErr := gw.Cleanup()

	if _, err := os.Stat(wt); err != nil {
		t.Fatal("a list that never started produced no verdict — Cleanup must retain the " +
			"directory even while the record drops (#8183)")
	}
	if state != CleanupSettled {
		t.Fatalf("an unstarted probe is outside master's latch set — it must not change the "+
			"reported state or the kill is blocked forever: want CleanupSettled, got %v", state)
	}
	// S9: the refusal names the command that could not answer and the path it
	// left in place — a bare "fork/exec …" says neither.
	require.Error(t, cleanupErr)
	assert.Contains(t, cleanupErr.Error(), "worktree list --porcelain -z",
		"the refusal must name the failed command, got %v", cleanupErr)
	assert.Contains(t, cleanupErr.Error(), wt,
		"the refusal must name the path left in place, got %v", cleanupErr)
}

// A REAL Go start failure, not a shell exit: the git binary itself does not
// exist, so exec.Cmd.Start returns a fork/exec error and no git process ever
// runs — the fork-EAGAIN / binary-EACCES class end to end. Every git call
// fails the same way (the remove's error is therefore not the gate's
// "validation failed" string), so this pins the classification rather than
// the gate: the probe produces no verdict, the directory is kept, and the
// run reports master's Settled state.
//
// This cannot be red on master or the pre-fix head: the gate is never
// involved because the remove's error is a spawn failure, not the string it
// weighs. It exists because a shell `exec`-of-missing exit 127 and an
// os.Start error are different error shapes — the classification must hold
// for both.
func TestCleanup_UnstartedGitBinary_DoesNotDeleteTheDirectory(t *testing.T) {
	prev := localGitBinary
	localGitBinary = filepath.Join(t.TempDir(), "definitely-not-git-8183")
	t.Cleanup(func() { localGitBinary = prev })

	gw, wt := worktreeForCleanup(t)
	state, cleanupErr := gw.Cleanup()

	if _, err := os.Stat(wt); err != nil {
		t.Fatal("a git binary that never started produced no verdict — Cleanup must retain " +
			"the directory (#8183)")
	}
	if state != CleanupSettled {
		t.Fatalf("a spawn failure is outside master's latch set — it must not change the "+
			"reported state: want CleanupSettled, got %v", state)
	}
	require.Error(t, cleanupErr, "the failures must surface, not vanish")
	assert.Contains(t, cleanupErr.Error(), "fork/exec",
		"the reported error must name what actually failed — the start failure, not a stall")
}

// =============================================================================
// S7 — a gate withheld on an unanswered probe must withhold EVERY destructive
// act in the run, not just the directory delete.
//
// When `git worktree remove -f` fails with the gate's "validation failed"
// string and the registration probe cannot answer, nothing in the run may
// destroy the worktree's state: no prune of its registration leaf, no
// `branch -D` of its ref — destroying those while keeping the directory
// leaves the files with nothing pointing at them, the exact orphaning this
// PR exists to prevent. The reported state keeps parity with master for the
// same run: Unknown in registered-only mode (master reached the latch
// through the string gate's authorized refusal at the
// registered-only arm), Settled in default mode (master's state for the same
// run, and the record drops — but the leaf and branch stay, so the files
// and commits remain findable).
// =============================================================================

// REGISTERED-ONLY MODE (the archived kill, #3278): the remove stub deletes
// the worktree's own .git pointer and answers "validation failed"; the
// flag-gated `list` answers normally until the remove has run — the two
// requireRegisteredBranchMatch probes before it must pass — then dies to
// SIGKILL, so the registration probe produces no verdict.
//
// On master the string gate authorized, the registered-only refusal latched
// unknown, and everything — directory, leaf, branch, record — was retained.
// The pre-fix head withheld the delete but left the latch unarmed: prune and
// branch -D ran, state reported Settled, and the unique commit left no ref.
func TestCleanupRegisteredOnly_UnansweredProbeRetainsDirectoryLeafAndBranch(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, branch := resetRepoWithWorktree(t, "s7-registered-only")

	// A commit that lives ONLY on this branch: if the run deletes the branch,
	// the commit is on no ref.
	require.NoError(t, os.WriteFile(filepath.Join(worktreePath, "unique.txt"), []byte("unique work"), 0o644))
	runGit(t, worktreePath, "add", "unique.txt")
	runGit(t, worktreePath, "commit", "-m", "unique work")
	uniqueCommit := strings.TrimSpace(runGitOut(t, repoRoot, "rev-parse", "refs/heads/"+branch))

	flag := filepath.Join(t.TempDir(), "remove-ran")
	stubGitAnswers(t, map[string]string{
		// The remove half-deletes: the occupant's own .git goes, then git's
		// refusal. After it, `list` can no longer answer.
		"remove": fmt.Sprintf(`rm -f %q; touch %q; echo 'fatal: validation failed' >&2; exit 128`,
			filepath.Join(worktreePath, ".git"), flag),
		"list": fmt.Sprintf(`if [ -f %q ]; then kill -KILL $$; fi`, flag),
	})
	prev := localGitTimeout
	localGitTimeout = 5 * time.Second
	t.Cleanup(func() { localGitTimeout = prev })

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "s7-ro", branch, "", false, true)
	require.NoError(t, err)
	state, _ := gw.CleanupRegisteredOnly()

	assert.DirExists(t, worktreePath, "the withheld gate means the directory survives")
	assert.DirExists(t, worktreeMetadataDir(repoRoot, worktreePath),
		"the registration leaf must survive — the withheld gate withholds the prune too (#8183 S7)")
	if out, verr := exec.Command("git", "-C", repoRoot, "rev-parse", "--verify",
		"refs/heads/"+branch).CombinedOutput(); verr != nil {
		t.Fatalf("the branch must survive — a withheld gate withholds branch -D too, "+
			"or the workspace's unique commits lose their only ref (#8183 S7): %v\n%s", verr, out)
	} else {
		assert.Equal(t, uniqueCommit, strings.TrimSpace(string(out)),
			"the branch must still point at the commit the worktree holds")
	}
	assert.Equal(t, CleanupStateUnknown, state,
		"registered-only mode reports Unknown for a withheld gate — state parity with master")
}

// DEFAULT MODE twin: same withheld gate, but Cleanup reports the state
// master reports — Settled — while the directory, the registration leaf
// and the branch all stay. The record drops (the #478 best-effort kill
// contract), but files and commits stay findable through the live leaf and
// ref. On the pre-fix head the directory survived while the leaf was pruned
// and the branch deleted — the commits' only ref gone.
func TestCleanup_UnansweredProbeRetainsRegistrationAndBranch(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, branch := resetRepoWithWorktree(t, "s7-default")

	require.NoError(t, os.WriteFile(filepath.Join(worktreePath, "unique.txt"), []byte("unique work"), 0o644))
	runGit(t, worktreePath, "add", "unique.txt")
	runGit(t, worktreePath, "commit", "-m", "unique work")
	uniqueCommit := strings.TrimSpace(runGitOut(t, repoRoot, "rev-parse", "refs/heads/"+branch))

	stubGitAnswers(t, map[string]string{
		// The same half-delete the measured case used: the occupant's own
		// .git goes (so git's "used by worktree" check cannot keep the branch
		// alive by accident), then git's refusal.
		"remove": fmt.Sprintf(`rm -f %q; echo 'fatal: validation failed' >&2; exit 128`,
			filepath.Join(worktreePath, ".git")),
		"list": `kill -KILL $$`,
	})
	prev := localGitTimeout
	localGitTimeout = 5 * time.Second
	t.Cleanup(func() { localGitTimeout = prev })

	gw, err := NewGitWorktreeFromStorage(repoRoot, worktreePath, "s7-def", branch, "", false, true)
	require.NoError(t, err)
	state, cleanupErr := gw.Cleanup()

	assert.DirExists(t, worktreePath, "the withheld gate means the directory survives")
	assert.DirExists(t, worktreeMetadataDir(repoRoot, worktreePath),
		"the registration leaf must survive — the withheld gate withholds the prune too (#8183 S7)")
	if out, verr := exec.Command("git", "-C", repoRoot, "rev-parse", "--verify",
		"refs/heads/"+branch).CombinedOutput(); verr != nil {
		t.Fatalf("the branch must survive — a withheld gate withholds branch -D too, "+
			"or the workspace's unique commits lose their only ref (#8183 S7): %v\n%s", verr, out)
	} else {
		assert.Equal(t, uniqueCommit, strings.TrimSpace(string(out)),
			"the branch must still point at the commit the worktree holds")
	}
	assert.Equal(t, CleanupSettled, state,
		"default mode reports master's Settled state for the same run")
	require.Error(t, cleanupErr)
	assert.Contains(t, cleanupErr.Error(), "worktree list",
		"the refusal must name the command that could not answer (#8183 S9)")
	assert.Contains(t, cleanupErr.Error(), worktreePath,
		"the refusal must name the path it left in place (#8183 S9)")
}

// S10: a withhold must never suppress a latch master's run would set. The
// workspace stall latch lands DURING the registration probe — `list` sleeps,
// and markCleanupStalled fires while it runs — so by the time the withheld
// prune is reached, master's stall arm would have latched the run unknown.
// The withheld step must still mark it: the withhold only ADDS refusals.
// On the pre-fix head the withhold arm returned before the stall arm was
// consulted, so the run reported Settled where master reports Unknown.
func TestCleanup_StallDuringUnansweredProbe_StillReportsUnknown(t *testing.T) {
	stubGitAnswers(t, map[string]string{
		"remove": `echo 'fatal: validation failed' >&2; exit 128`,
		// The probe takes a beat so the workspace stall lands mid-run, after
		// the "validation failed" removal and before the withheld prune.
		"list": `sleep 1; echo 'fatal: listing failed' >&2; exit 128`,
	})
	prev := localGitTimeout
	localGitTimeout = 5 * time.Second
	t.Cleanup(func() { localGitTimeout = prev })

	gw, wt := worktreeForCleanup(t)
	time.AfterFunc(300*time.Millisecond, func() { gw.markCleanupStalled() })
	state, _ := gw.Cleanup()

	assert.DirExists(t, wt, "the withheld gate means the directory survives")
	assert.Equal(t, CleanupStateUnknown, state,
		"a workspace stall marked mid-run still latches — master's stall arm reported "+
			"Unknown for this exact run, so this run must too (#8183 S10)")
}
