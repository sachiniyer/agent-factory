package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The factory reset's removal path, bounded (#3096).
//
// The asymmetry this closes is the whole report: Cleanup() has run these exact
// git operations under localGitTimeout since #1917 — which documented that
// `git worktree remove -f` genuinely stalls forever on a hung mount — while
// RemoveWorktreeDir, the reset's ONLY removal path, ran them unbounded. The
// codebase's own hardening proved the stall is real; the reset could not use it.
//
// These mirror the #1917 wedge tests deliberately, because the property is the
// same one: on a destructive path, RETURNING AND REPORTING is the guarantee, not
// succeeding. Ctrl-C is not an escape when it leaves a reset half-applied.

// stallingGitFor puts a `git` earlier on PATH that hangs on the given
// subcommand and delegates everything else to the real one. Targeting a SINGLE
// subcommand is what lets these tests separate the three call sites — a blanket
// stall cannot tell "the remove hung" from "the verification probe hung", and
// those two have different correct answers.
//
// The sleep runs in a CHILD, matching stallingGitOnPath: killing only the direct
// git leaves the child holding the inherited capture pipe, so passing requires
// the process-group kill AND the WaitDelay, not just exec.CommandContext.
func stallingGitFor(t *testing.T, subcommand string) {
	t.Helper()
	real, err := findRealGit()
	require.NoError(t, err)
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$a\" = \"" + subcommand + "\" ]; then sleep 300 & wait; fi\n" +
		"done\n" +
		"exec " + real + " \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func findRealGit() (string, error) {
	return exec.LookPath("git")
}

// THE CORE REGRESSION. Unbounded, this call never returns and `af reset` wedges
// with no completion time and no message.
func TestRemoveWorktreeDirDoesNotWedgeOnStalledGit(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	worktreePath := filepath.Join(t.TempDir(), "wt")
	require.NoError(t, os.MkdirAll(worktreePath, 0o755))

	stallingGitFor(t, "remove")
	shortenLocalTimeout(t, 200*time.Millisecond)

	done := make(chan error, 1)
	start := time.Now()
	go func() { _, err := RemoveWorktreeDir(repoRoot, worktreePath); done <- err }()

	select {
	case err := <-done:
		require.Error(t, err, "a stalled removal must surface an error, never silent success")
		assert.Less(t, time.Since(start), 30*time.Second,
			"git must be killed at its deadline, not waited on until the stall clears")

		// RETAIN, not drop. A timeout leaves the registration UNKNOWN, and dropping
		// the session record on an answer nobody got would orphan a possibly-registered
		// worktree and its branch with nothing left to plan a re-run from (#2531).
		assert.True(t, errors.Is(err, ErrWorktreeStillRegistered),
			"a stall must classify as still-registered so reset keeps the record, got %v", err)
		assert.True(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
			"and must be distinguishable from a real lock, so the message does not blame one it never saw")
		assert.Contains(t, err.Error(), worktreePath, "the operator must be told WHICH worktree could not be removed")

		// The directory survives. A stall is not permission to delete: git may still
		// own the path, and the whole ownership rule exists to keep a locked or
		// undetermined worktree's directory in place.
		assert.DirExists(t, worktreePath,
			"a timeout is not an ownership verdict — deleting here is exactly the data loss the gate prevents")
	case <-time.After(60 * time.Second):
		t.Fatal("RemoveWorktreeDir HUNG on a stalled git (#3096): `af reset` becomes unresponsive with no " +
			"bounded completion time, and Ctrl-C leaves the reset half-applied")
	}
}

// THE SUBTLE ONE. `worktree list --porcelain` is the verification read, and a
// bound that let a stalled probe answer "not registered" would convert a hang
// into SILENT DATA LOSS: mayDeleteWorktreeDir would then treat git's own
// worktree as af's to delete. A failed read is not an empty result.
func TestStalledRegistrationProbeIsNotAnAbsence(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	worktreePath := filepath.Join(t.TempDir(), "wt")
	require.NoError(t, os.MkdirAll(worktreePath, 0o755))

	stallingGitFor(t, "list")
	shortenLocalTimeout(t, 200*time.Millisecond)

	// Bounded by a select, so an UNBOUNDED probe fails RED instead of hanging the
	// suite until the whole run is killed. A test that hangs reports nothing, which
	// is the same failure this change is about one level up.
	type probe struct {
		registered bool
		err        error
	}
	got := make(chan probe, 1)
	go func() {
		reg, err := worktreeRegisteredIn(repoRoot, worktreePath, true)
		got <- probe{reg, err}
	}()
	var registered bool
	var err error
	select {
	case p := <-got:
		registered, err = p.registered, p.err
	case <-time.After(30 * time.Second):
		t.Fatal("worktreeRegisteredIn HUNG on a stalled `git worktree list` (#3096): this is the " +
			"verification read on the ERROR path, so an unbounded stall wedges a reset that has " +
			"already decided something went wrong")
	}

	require.Error(t, err, "a probe that could not be asked must ERROR, never answer")
	assert.False(t, registered,
		"the boolean is meaningless on error, which is why every caller checks err first")
	assert.True(t, errors.Is(err, ErrWorktreeRemovalTimedOut), "and the error must say it stalled, got %v", err)

	// The gate must refuse on that error rather than read it as "not ours".
	assert.False(t, mayDeleteWorktreeDir(registered, err == nil, errors.New("git worktree remove failed")),
		"a probe that could not be asked must never resolve to 'not registered, delete it'")
}

// The bound must not change the ordinary path: a healthy repo still removes and
// deregisters, so this fix costs nothing when nothing is stalled.
func TestRemoveWorktreeDirStillRemovesWhenGitIsHealthy(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	worktreePath := filepath.Join(t.TempDir(), "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "af-3096-healthy", worktreePath)
	require.DirExists(t, worktreePath)

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

	require.NoError(t, err)
	assert.True(t, removed)
	assert.NoDirExists(t, worktreePath)
	stillThere, probeErr := worktreeRegisteredIn(repoRoot, worktreePath, true)
	require.NoError(t, probeErr)
	assert.False(t, stillThere, "the registration must be gone, or the branch delete that follows is blocked")
}

// A DEADLINE ALONE DOES NOT BOUND THIS, which is the trap the first cut of the
// fix fell into. exec.Cmd.Wait blocks on c.Process.Wait() before it consults the
// context or WaitDelay, and waitpid does not return until the process exits — so
// against the issue's own motivating case (git wedged in an uninterruptible
// syscall on a dead mount, SIGKILL delivered but pending) the deadline fires and
// Output() still blocks forever.
//
// Tested at the supervision boundary rather than by simulating D-state, which is
// not creatable portably from userspace: `run` here simply never returns, which
// is exactly what an unreapable child produces.
func TestAwaitCommandAbandonsAChildItCannotReap(t *testing.T) {
	blocked := make(chan struct{})
	t.Cleanup(func() { close(blocked) })

	// A command whose wait never completes, standing in for waitpid on a process
	// that cannot be reaped.
	cmd := exec.Command("sh", "-c", "sleep 300")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })

	start := time.Now()
	done := make(chan bool, 1)
	go func() {
		// Wait on a process nothing is going to kill, with a short abandon limit.
		_, _, reaped := awaitCommand(exec.Command("sh", "-c", "sleep 300"), false, 300*time.Millisecond)
		done <- reaped
	}()

	select {
	case reaped := <-done:
		assert.False(t, reaped, "a child that has not exited must be reported as UNREAPED, not waited on")
		assert.Less(t, time.Since(start), 20*time.Second,
			"the caller must return at its abandon limit rather than block on waitpid")
	case <-time.After(30 * time.Second):
		t.Fatal("awaitCommand BLOCKED on a child that never exits (#3096): Cmd.Wait waits on waitpid " +
			"BEFORE consulting the context or WaitDelay, so a deadline alone cannot make it return — " +
			"which is exactly the D-state case this issue is about")
	}
}

// And the ordinary path still wins: a killable stall must produce the proper
// timeout error, reaped and diagnosed, never the abandon message. The abandon
// grace exceeds gitWaitDelay precisely so this ordering holds.
func TestKillableStallTakesTheOrdinaryTimeoutPath(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	stallingGitFor(t, "list")
	shortenLocalTimeout(t, 200*time.Millisecond)

	_, err := worktreeRegisteredIn(repoRoot, filepath.Join(t.TempDir(), "wt"), true)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "made no progress",
		"a KILLABLE stall must report the ordinary deadline, which reaps and diagnoses properly")
	assert.NotContains(t, err.Error(), "could not be killed",
		"the abandon path is for a child that cannot be reaped, and must not claim that of one that can")
}

// …and that runBoundedWorktreeGit actually USES the supervision. Separate from
// the test above on purpose: a killable child always takes the ordinary deadline
// path, so the abandon branch is unreachable with a real process — and a test of
// awaitCommand alone passes just as well when nothing calls it. That gap was
// real; removing the call site left the direct test green.
func TestRunBoundedWorktreeGitReportsAnUnreapableChild(t *testing.T) {
	prev := awaitCommandFn
	awaitCommandFn = func(*exec.Cmd, bool, time.Duration) ([]byte, error, bool) {
		return nil, nil, false // the child could not be reaped
	}
	t.Cleanup(func() { awaitCommandFn = prev })

	_, err := runBoundedWorktreeGit(t.TempDir(), true, "worktree", "remove", "-f", "/somewhere")

	require.Error(t, err, "an unreapable child must be REPORTED, never waited on")
	assert.True(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
		"and must classify as a stall, so RemoveWorktreeDir retains the record, got %v", err)
	assert.Contains(t, err.Error(), "could not be killed",
		"the message must say the process is still running, not imply a clean failure")
}

// THE COMBINED SHAPE the bound created and left unguarded on the reset side.
//
// `git worktree remove` answers FAST with "validation failed" (the #726
// corrupted-pointer shape the string gate exists for), and the bounded
// `git worktree list` probe that decides whether git still owns the path then
// TIMES OUT on the stalled mount. Before the probe-stall fix the probe's
// timeout reached mayDeleteWorktreeDir only as probeAnswered=false, so the
// gate's `validation failed` string fallback authorized os.RemoveAll on a
// registration nobody determined — destroying the checkout's uncommitted work
// while the unpushed commits survived on the retained branch. The exact shape
// the sibling Cleanup path refused in
// TestCleanup_TimedOutRegistrationProbe_DoesNotDeleteTheDirectory, never
// pinned end-to-end through RemoveWorktreeDir until this test.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: removed=true, the directory is gone, and
// the committed and uncommitted working-tree files are gone with it.
func TestRemoveWorktreeDirStalledProbeWithValidationFailed(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	// A REAL registered worktree carrying committed and uncommitted work, set up
	// BEFORE the fake git goes on PATH (the seam intercepts `worktree add` too,
	// silently exiting 0 and registering nothing).
	worktreePath := filepath.Join(t.TempDir(), "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "af-stall-probe", worktreePath)
	require.DirExists(t, worktreePath)
	committedFile := filepath.Join(worktreePath, "committed.txt")
	require.NoError(t, os.WriteFile(committedFile, []byte("committed work"), 0o644))
	runGit(t, worktreePath, "add", "committed.txt")
	runGit(t, worktreePath, "commit", "-m", "committed work")
	uncommittedFile := filepath.Join(worktreePath, "uncommitted.txt")
	require.NoError(t, os.WriteFile(uncommittedFile, []byte("uncommitted work"), 0o644))

	// stallGitOn installs the same seam the Cleanup regression test uses: the
	// fake git stalls `worktree list` (exec sleep 300) and fast-fails
	// `worktree remove` with "fatal: validation failed" on stderr / exit 128,
	// exiting 0 for everything else, and shrinks localGitTimeout to 300ms.
	stallGitOn(t, `"list"`, `"remove"`)

	type result struct {
		removed bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		removed, err := RemoveWorktreeDir(repoRoot, worktreePath)
		done <- result{removed, err}
	}()

	var removed bool
	var err error
	select {
	case r := <-done:
		removed, err = r.removed, r.err
	case <-time.After(60 * time.Second):
		t.Fatal("RemoveWorktreeDir HUNG on a stalled `git worktree list` probe: the #3096 bound must " +
			"return and report, never wedge `af reset` on the stalled mount")
	}

	require.False(t, removed, "a probe that never answered must not authorize os.RemoveAll")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrWorktreeStillRegistered),
		"a stalled probe leaves the registration UNKNOWN, so reset must retain the session record, got %v", err)
	assert.True(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
		"the message must say the probe stalled, not blame a lock it never observed, got %v", err)
	assert.Contains(t, err.Error(), worktreePath, "the operator must be told WHICH worktree could not be removed")

	// The directory and BOTH working-tree files survive: a stall is not an
	// ownership verdict, and deleting here is exactly the data loss the gate
	// exists to prevent. The uncommitted file has no other copy.
	assert.DirExists(t, worktreePath,
		"a stalled probe is not permission to delete git's own worktree directory")
	assert.FileExists(t, committedFile, "the committed working-tree file must survive with the directory")
	assert.FileExists(t, uncommittedFile, "the uncommitted working-tree file has no other copy and must survive")
}

// THE LISTING-MISS + STALLED ABSENCE PROOF, one layer beneath the probe-command
// stall the test above pins. `git worktree list` COMPLETES here with a miss (the
// recorded path is not a registered worktree of this repo), and the miss
// arbitration then calls requireCompleteAbsenceProof — which stalls on the
// metadata filesystem. distinguishListingMiss used to format that deadline with
// %v, stringifying it into the message while dropping it from the error chain:
// probeErr reached RemoveWorktreeDir's pre-gate guard (errors.Is(probeErr,
// context.DeadlineExceeded)) as a wrapper errors.Is could not walk past, the
// guard missed it, and the `validation failed` string gate in the remove error
// authorized os.RemoveAll on a registration the proof never settled — the exact
// data-loss path the PR's guard exists to close. Wrapping with %w (so the chain
// walks back to context.DeadlineExceeded) is what makes the guard catch it.
//
// Deterministic by construction, not by timing: SetOperationBudget installs a
// SPENT operation budget so BoundedFSOp returns context.DeadlineExceeded without
// running the op — no real filesystem stall, no race with a fast fs. Only
// requireCompleteAbsenceProof consults that budget on this path (the git listing
// uses localGitTimeout; the pointer-shape probe is a plain os.Lstat), so the
// listing still answers and the miss is arbitrated before the proof refuses as a
// stall.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: errors.Is(err, context.DeadlineExceeded) is
// false — the deadline was stringified, not chained — so the pre-gate guard
// cannot refuse and the delete path is open.
func TestListingMissThenStalledAbsenceProofKeepsDeadlineReachable(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	// A directory that is NOT a registered worktree of repoRoot, so the real
	// `git worktree list --porcelain -z` COMPLETES with a miss against it, and
	// carries no .git pointer, taking the errOccupantPointerGone arm into
	// requireCompleteAbsenceProof (the exact path the review finding names).
	worktreePath := filepath.Join(t.TempDir(), "af-absenceproof-wt")
	require.NoError(t, os.MkdirAll(worktreePath, 0o755))

	// Spent operation budget: every BoundedFSOp short-circuits as
	// context.DeadlineExceeded immediately, standing in for a stalled metadata
	// filesystem without a real stall.
	clear := SetOperationBudget(time.Now().Add(-time.Hour))
	t.Cleanup(clear)

	_, err := worktreeRegisteredIn(repoRoot, worktreePath, true)
	require.Error(t, err, "a stalled absence-proof must ERROR, never answer")
	assert.True(t, errors.Is(err, context.DeadlineExceeded),
		"a stalled absence-proof's deadline must stay reachable in the error chain so "+
			"RemoveWorktreeDir's pre-gate guard (errors.Is(probeErr, context.DeadlineExceeded)) "+
			"refuses the delete before the `validation failed` string fallback can authorize it, got %v", err)
}

// =============================================================================
// #8183 — an UNANSWERED probe is not "not registered" on the reset path either.
//
// The pre-gate guard above catches only deadlines. The rest of the unknown set
// the sibling Cleanup latches on — a listing that cannot be parsed, and a miss
// the arbitration cannot prove — used to fall THROUGH to the `validation
// failed` string gate and authorize os.RemoveAll on a registration nobody
// determined. These tests put each unanswered shape through RemoveWorktreeDir
// end to end, with `worktree remove` faked to emit the #726 "validation failed"
// string, so the ONLY thing between the worktree and os.RemoveAll is the
// classification this PR adds.
// =============================================================================

// stubGitAnswers puts a `git` earlier on PATH that answers the named ARGUMENT
// (matched against every argv element, the way stallGitOn matches "list") with
// the given shell snippet and delegates everything else to the real git.
//
// Unlike stallGitOn it composes answers per subcommand — the reset's probe
// cases need `remove` to emit "validation failed" AND `list` to answer in a
// chosen shape in the same run.
func stubGitAnswers(t *testing.T, actions map[string]string) {
	t.Helper()
	real, err := findRealGit()
	require.NoError(t, err)
	dir := t.TempDir()
	var sb strings.Builder
	sb.WriteString("#!/bin/sh\nfor a in \"$@\"; do\n  case \"$a\" in\n")
	for arg, action := range actions {
		fmt.Fprintf(&sb, "    %q) %s ;;\n", arg, action)
	}
	sb.WriteString("  esac\ndone\nexec " + real + " \"$@\"\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(sb.String()), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// THE UNREADABLE LISTING. `worktree remove` answers "validation failed" and
// the `worktree list` probe answers with output that is not a porcelain
// listing at all — output a truncated or corrupted `worktree list` produces,
// which requireCompleteWorktreeListing refuses to read as a set of records.
// On master the parse error reaches the gate as probeAnswered=false and the
// string fallback deletes the still-registered checkout.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: removed=true, the directory and its
// uncommitted file are gone.
func TestRemoveWorktreeDirUnreadableListingProbeRefusesTheFallback(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _ := resetRepoWithWorktree(t, "probe-garbage")
	uncommittedFile := filepath.Join(worktreePath, "uncommitted.txt")
	require.NoError(t, os.WriteFile(uncommittedFile, []byte("uncommitted work"), 0o644))

	stubGitAnswers(t, map[string]string{
		"remove": `echo 'fatal: validation failed' >&2; exit 128`,
		// Not a porcelain listing: no `worktree ` anchor, no NUL terminator.
		"list": `echo 'this is not a worktree listing'; exit 0`,
	})

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

	assert.False(t, removed, "a probe that could not be read must not authorize os.RemoveAll")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrWorktreeStillRegistered),
		"an unreadable listing leaves the registration UNKNOWN, so reset must retain the record, got %v", err)
	assert.False(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
		"a parse failure is not a stall — the refusal must not blame a timeout it never saw, got %v", err)
	assert.DirExists(t, worktreePath, "the directory must survive a probe that never answered")
	assert.FileExists(t, uncommittedFile, "the uncommitted working-tree file has no other copy and must survive")
}

// THE UNPROVABLE MISS. The `worktree list` probe COMPLETES — it just does not
// name the recorded path — while the occupant at that path still binds
// bidirectionally to its live registration: the symlinked-ancestor retarget
// shape distinguishListingMiss exists to refuse. On master the arbitration's
// refusal reached the gate as probeAnswered=false and the string fallback
// deleted the still-registered checkout anyway.
//
// The stub answers `list` with a well-formed listing that names only the repo's
// main worktree — parseable, complete, and missing the registered path — so
// the arbitration runs on the REAL occupant's .git and admin leaf (both
// genuine, set up by resetRepoWithWorktree) and reports the retarget-refusal
// unknown.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: removed=true, the registered worktree's
// directory and uncommitted file are gone while git still owns the path.
func TestRemoveWorktreeDirUnarbitrableMissProbeRefusesTheFallback(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _ := resetRepoWithWorktree(t, "probe-miss")
	uncommittedFile := filepath.Join(worktreePath, "uncommitted.txt")
	require.NoError(t, os.WriteFile(uncommittedFile, []byte("uncommitted work"), 0o644))

	stubGitAnswers(t, map[string]string{
		"remove": `echo 'fatal: validation failed' >&2; exit 128`,
		// A COMPLETE porcelain listing that omits the worktree: entry anchor
		// present, \x00\x00 terminator present, only the main worktree named.
		"list": fmt.Sprintf(`printf 'worktree %s\0HEAD deadbeef\0\0' %q; exit 0`, repoRoot, repoRoot),
	})

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

	assert.False(t, removed, "a miss the arbitration cannot prove must not authorize os.RemoveAll")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrWorktreeStillRegistered),
		"an unarbitrable miss leaves the registration UNKNOWN, so reset must retain the record, got %v", err)
	assert.False(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
		"an arbitration refusal is not a stall — the refusal must not blame a timeout it never saw, got %v", err)
	assert.DirExists(t, worktreePath, "the directory must survive a probe that never answered")
	assert.FileExists(t, uncommittedFile, "the uncommitted working-tree file has no other copy and must survive")
	assert.DirExists(t, worktreeMetadataDir(repoRoot, worktreePath),
		"the live registration leaf must survive too — nothing may be pruned on an answer nobody got")
}

// A NON-ZERO `list` EXIT IS UNANSWERED, NEVER AN ANSWER. After a "validation
// failed" removal, git's own error exit on `worktree list` is not the
// #719/#726 corrupted-repo verdict the string gate was written for — measured
// on real git 2.43: every corruption shape whose remove says "validation
// failed" lists with exit 0, and every shape whose list exits non-zero fails
// remove WITHOUT the string. A `list` that cannot produce a verdict after
// that removal is a state change between the two commands — unknown — so the
// shared classification refuses the delete on BOTH callers: reset refuses
// with ErrWorktreeStillRegistered, and Cleanup withholds the directory AND
// every later destructive act on the unanswered question while reporting
// master's settled-with-error
// (TestCleanup_FailedRegistrationProbe_DoesNotDeleteTheDirectory). The
// corrupted-pointer case #726 measures still deletes through the ANSWERED
// listing — TestRemoveWorktreeDir_CorruptedPointerIsCleanedNotDeadEnded pins
// that.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: removed=true, the directory and its
// uncommitted file are gone.
func TestRemoveWorktreeDirErrorAnsweredListRefusesTheFallback(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _ := resetRepoWithWorktree(t, "probe-err")
	uncommittedFile := filepath.Join(worktreePath, "uncommitted.txt")
	require.NoError(t, os.WriteFile(uncommittedFile, []byte("uncommitted work"), 0o644))

	stubGitAnswers(t, map[string]string{
		"remove": `echo 'fatal: validation failed' >&2; exit 128`,
		"list":   `echo 'fatal: boom' >&2; exit 128`,
	})

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

	assert.False(t, removed, "a list that cannot answer must not authorize os.RemoveAll")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrWorktreeStillRegistered),
		"a failed list leaves the registration UNKNOWN, so reset must retain the record, got %v", err)
	assert.False(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
		"an error exit is not a stall — the refusal must not blame a timeout it never saw, got %v", err)
	assert.DirExists(t, worktreePath, "the directory must survive a probe that never answered")
	assert.FileExists(t, uncommittedFile, "the uncommitted working-tree file has no other copy and must survive")
}

// THE STAT DEADLINE THAT USED TO READ AS AN ANSWER (#8183 defect 2). The
// probe's environment build stats <repo>/.git through BoundedStat; on a
// deadline worktreeGitEnvironment used to swallow it into a GIT_DIR=<repo>
// pin, so `git worktree list` then failed FAST with "not a git repository" —
// an answered error the gate weighed, and with "validation failed" in the
// remove error it deleted a registered checkout. The fix returns the deadline
// instead of pinning, so the probe ERRORS with a deadline and the pre-gate
// stall arm refuses.
//
// On master the stat error is pinned only for the probe's env build by
// construction — the stub `remove` answers "validation failed" no matter what
// its environment says, while `list` delegates to the REAL git, which then
// fails "not a git repository" under the pin — exactly the fast-failure-as-
// answer the defect describes.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: removed=true, the directory is deleted.
func TestRemoveWorktreeDirEnvBuildDeadlineRefusesTheFallback(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _ := resetRepoWithWorktree(t, "env-deadline")
	uncommittedFile := filepath.Join(worktreePath, "uncommitted.txt")
	require.NoError(t, os.WriteFile(uncommittedFile, []byte("uncommitted work"), 0o644))

	statErrorAt(t, filepath.Join(repoRoot, ".git"), context.DeadlineExceeded)
	stubGitAnswers(t, map[string]string{
		"remove": `echo 'fatal: validation failed' >&2; exit 128`,
	})

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

	assert.False(t, removed, "a deadline the env build swallows must not authorize os.RemoveAll")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrWorktreeStillRegistered),
		"the deadline leaves the registration unknown, so reset retains the record, got %v", err)
	assert.True(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
		"and it must surface as a deadline — never a pinned fast failure that reads as an answer, got %v", err)
	assert.DirExists(t, worktreePath, "the directory must survive a probe that never answered")
	assert.FileExists(t, uncommittedFile, "the uncommitted working-tree file has no other copy and must survive")
}

// THE LEAF-GONE ARM, PINNED END TO END. distinguishListingMiss's
// errRegistrationLeafGone arm wraps its absence-proof deadline with %w, and
// this test drives that arm through RemoveWorktreeDir itself — the directory
// the occupant's .git names is deleted, so git lists the worktree no longer,
// and the spent operation budget makes the completeness proof's BoundedFSOp
// return context.DeadlineExceeded. The reset must refuse with
// ErrWorktreeRemovalTimedOut in the chain, the directory in place.
func TestRemoveWorktreeDirLeafGoneProofDeadlineKeepsTheSentinel(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _ := resetRepoWithWorktree(t, "leaf-gone")
	uncommittedFile := filepath.Join(worktreePath, "uncommitted.txt")
	require.NoError(t, os.WriteFile(uncommittedFile, []byte("uncommitted work"), 0o644))

	// Delete the admin leaf the occupant's .git names: git then lists the
	// worktree no longer (a genuine miss) while the occupant still names a
	// leaf that is gone — the errRegistrationLeafGone arm.
	require.NoError(t, os.RemoveAll(worktreeMetadataDir(repoRoot, worktreePath)))

	// Spent operation budget: the completeness proof's BoundedFSOp returns
	// context.DeadlineExceeded immediately — a stalled metadata filesystem
	// with no real stall.
	clear := SetOperationBudget(time.Now().Add(-time.Hour))
	t.Cleanup(clear)

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

	assert.False(t, removed, "a deadline inside the miss arbitration must not authorize os.RemoveAll")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrWorktreeStillRegistered), "reset must retain the record, got %v", err)
	assert.True(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
		"the leaf-gone arm's %w must keep the deadline reachable all the way out, got %v", err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded), "and the raw deadline too, got %v", err)
	assert.DirExists(t, worktreePath, "the directory must survive a probe that never answered")
	assert.FileExists(t, uncommittedFile, "the uncommitted working-tree file has no other copy and must survive")
}

// THE POST-REMOVE VERIFY'S OWN DEADLINE (#8183 defect 4). The real
// `git worktree remove` succeeds — the directory and its registration leaf
// are gone — and then the verification probe's absence proof hits its bound.
// Before this fix that probe error returned unwrapped: DeadlineExceeded was in
// the chain but ErrWorktreeRemovalTimedOut was not, so a verify-time stall
// classified differently from an identical remove-time stall. Every
// deadline-caused reset error must carry the one sentinel.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: errors.Is(err, ErrWorktreeRemovalTimedOut)
// is false.
func TestRemoveWorktreeDirVerifyDeadlineKeepsTheSentinel(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _ := resetRepoWithWorktree(t, "verify-stall")

	// Spent operation budget: the verify probe's requireCompleteAbsenceProof
	// short-circuits as context.DeadlineExceeded — the post-remove miss is
	// real (the worktree is gone) but its deregistration proof cannot run.
	clear := SetOperationBudget(time.Now().Add(-time.Hour))
	t.Cleanup(clear)

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

	assert.True(t, removed, "git's own remove succeeded — the directory is gone")
	require.Error(t, err, "a verify that could not run must still be reported")
	assert.True(t, errors.Is(err, ErrWorktreeStillRegistered),
		"the verify could not prove deregistration, so reset retains the record, got %v", err)
	assert.True(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
		"a verify-time deadline carries the same sentinel a remove-time deadline does, got %v", err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded), "and the raw deadline too, got %v", err)
	assert.NoDirExists(t, worktreePath, "the remove itself is unaffected — only the verdict is unknown")
}

// A SIGNAL-KILLED `list` IS UNANSWERED. The probe's `git worktree list` dies
// to SIGKILL mid-run — it ran, and produced no verdict. On master the probe
// error reached the gate as probeAnswered=false and the "validation failed"
// string fallback deleted the still-registered checkout; under the shared
// property every probe outcome short of a completed exit-0 listing that
// settled is unanswered, so reset refuses and retains the record — the same
// refusal the sibling Cleanup now makes
// (TestCleanup_SignalKilledList_DoesNotDeleteTheDirectory).
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: removed=true, the directory and its
// uncommitted file are gone.
func TestRemoveWorktreeDirSignalKilledListRefusesTheFallback(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _ := resetRepoWithWorktree(t, "probe-signal")
	uncommittedFile := filepath.Join(worktreePath, "uncommitted.txt")
	require.NoError(t, os.WriteFile(uncommittedFile, []byte("uncommitted work"), 0o644))

	stubGitAnswers(t, map[string]string{
		"remove": `echo 'fatal: validation failed' >&2; exit 128`,
		// The list process dies to a signal — no output, no exit code git chose.
		"list": `kill -KILL $$`,
	})

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

	assert.False(t, removed, "a signal-killed list must not authorize os.RemoveAll")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrWorktreeStillRegistered),
		"a killed probe leaves the registration UNKNOWN, so reset must retain the record, got %v", err)
	assert.False(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
		"a signal kill is not a stall — the refusal must not blame a timeout it never saw, got %v", err)
	assert.DirExists(t, worktreePath, "the directory must survive a probe that never answered")
	assert.FileExists(t, uncommittedFile, "the uncommitted working-tree file has no other copy and must survive")
}

// A `list` THAT NEVER RAN GIT IS UNANSWERED. The probe's `worktree list`
// execs a binary that does not exist — the command never started (the fork-
// EAGAIN / binary-EACCES class), so nothing about the registration was asked.
// On master the error reached the gate as probeAnswered=false and the
// "validation failed" string fallback deleted the still-registered checkout;
// the shared property refuses it —
// TestCleanup_UnstartedList_DoesNotDeleteTheDirectory pins the sibling caller.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: removed=true, the directory and its
// uncommitted file are gone.
func TestRemoveWorktreeDirUnstartedListRefusesTheFallback(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _ := resetRepoWithWorktree(t, "probe-nostart")
	uncommittedFile := filepath.Join(worktreePath, "uncommitted.txt")
	require.NoError(t, os.WriteFile(uncommittedFile, []byte("uncommitted work"), 0o644))

	stubGitAnswers(t, map[string]string{
		"remove": `echo 'fatal: validation failed' >&2; exit 128`,
		// git never ran: the shell's exec of the real binary fails (127) before
		// any worktree-listing process exists.
		"list": `exec /nonexistent-af-git-8183`,
	})

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

	assert.False(t, removed, "a list that never started must not authorize os.RemoveAll")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrWorktreeStillRegistered),
		"a probe that never ran leaves the registration UNKNOWN, so reset must retain the record, got %v", err)
	assert.False(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
		"a spawn failure is not a stall — the refusal must not blame a timeout it never saw, got %v", err)
	assert.DirExists(t, worktreePath, "the directory must survive a probe that never answered")
	assert.FileExists(t, uncommittedFile, "the uncommitted working-tree file has no other copy and must survive")
}

// A `.git` STAT THAT COULD NOT ANSWER IS "COULD NOT ASK", NEVER A PIN (S1).
// The probe's environment build stats <repo>/.git through BoundedStat; an EIO
// (or ESTALE, EACCES, …) is not ENOENT, so it earns no GIT_DIR pin — only a
// proven-absent .git may pin, the same rule localBranchExists requires. On
// master every non-deadline stat error pinned GIT_DIR=<repo> anyway, so the
// probe's `list` failed FAST with "not a git repository" — an answered error
// the gate weighed, and "validation failed" deleted a checkout nobody probed.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: removed=true, the directory and its
// uncommitted file are gone.
func TestRemoveWorktreeDirEnvBuildStatErrorRefusesTheFallback(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _ := resetRepoWithWorktree(t, "env-eio")
	uncommittedFile := filepath.Join(worktreePath, "uncommitted.txt")
	require.NoError(t, os.WriteFile(uncommittedFile, []byte("uncommitted work"), 0o644))

	statErrorAt(t, filepath.Join(repoRoot, ".git"), syscall.EIO)
	stubGitAnswers(t, map[string]string{
		"remove": `echo 'fatal: validation failed' >&2; exit 128`,
	})

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

	assert.False(t, removed, "a .git stat that could not answer must not pin GIT_DIR or authorize os.RemoveAll")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrWorktreeStillRegistered),
		"the uninspectable .git leaves the registration unknown, so reset retains the record, got %v", err)
	assert.False(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
		"an EIO is not a stall — the refusal must not blame a timeout it never saw, got %v", err)
	// The pin rule itself (S8): the error must name the inspection that
	// failed — "could not inspect" — and must NEVER read "not a git
	// repository", which is the verdict a substitute GIT_DIR pin would have
	// produced by running `list` against <repo> as if it were the git dir.
	assert.Contains(t, err.Error(), "could not inspect",
		"the refusal must name the failed inspection, got %v", err)
	assert.NotContains(t, err.Error(), "not a git repository",
		"no git command may run under a GIT_DIR pinned for an uninspected .git, got %v", err)
	assert.DirExists(t, worktreePath, "the directory must survive a probe that never answered")
	assert.FileExists(t, uncommittedFile, "the uncommitted working-tree file has no other copy and must survive")
}

// THE `.git` STAT DEADLINE THAT ARRIVES ONLY AFTER `remove` RAN (S4). Unlike
// TestRemoveWorktreeDirEnvBuildDeadlineRefusesTheFallback — whose unconditional
// stat wedge refuses at the remove's own stall arm — this wedge answers
// normally until the stub `remove` has run, then starts expiring the stat:
// the probe's env-build hits the deadline first, the env error carries
// ErrWorktreeRemovalTimedOut, and the pre-gate stall arm refuses with the
// directory in place.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: removed=true — the probe's pin turns the
// real `list`'s fast "not a git repository" into an answered error and the
// gate deletes.
func TestRemoveWorktreeDirEnvDeadlineAfterRemoveRanKeepsTheSentinel(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _ := resetRepoWithWorktree(t, "env-deadline-after")
	uncommittedFile := filepath.Join(worktreePath, "uncommitted.txt")
	require.NoError(t, os.WriteFile(uncommittedFile, []byte("uncommitted work"), 0o644))

	flag := filepath.Join(t.TempDir(), "remove-ran")
	dotGit := filepath.Join(repoRoot, ".git")
	original := boundedStatPath
	boundedStatPath = func(p string) (os.FileInfo, error) {
		if p == dotGit {
			if _, ferr := os.Stat(flag); ferr == nil {
				return nil, context.DeadlineExceeded
			}
		}
		return original(p)
	}
	t.Cleanup(func() { boundedStatPath = original })

	stubGitAnswers(t, map[string]string{
		// The remove runs BEFORE the stat starts expiring — the probe's
		// env-build deadline is what the test isolates, not the remove's.
		"remove": fmt.Sprintf(`touch %q; echo 'fatal: validation failed' >&2; exit 128`, flag),
	})

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

	assert.False(t, removed, "a post-remove env deadline must not authorize os.RemoveAll")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrWorktreeStillRegistered),
		"the deadline leaves the registration unknown, so reset retains the record, got %v", err)
	assert.True(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
		"a .git stat deadline carries the sentinel, not a pinned fast failure that reads as an answer, got %v", err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded), "and the raw deadline too, got %v", err)
	assert.DirExists(t, worktreePath, "the directory must survive a probe that never answered")
	assert.FileExists(t, uncommittedFile, "the uncommitted working-tree file has no other copy and must survive")
}

// THE REGISTERS-NOTHING SHORTCUT'S OWN DEADLINE (S6). When the recorded repo
// registers nothing, proveOccupantRegistrationGone's occupant check runs
// under the operation budget; a deadline there wrapped plain err — the raw
// DeadlineExceeded walked the chain but the ErrWorktreeRemovalTimedOut
// sentinel every other deadline-caused reset error carries was missing.
// The same pin shape TestProveOccupantRegistrationGone_StalledCheckKeepsTheSentinel
// uses: the wrap this closes lives inside the function, so a direct call is
// the honest level to pin it.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: errors.Is(err, ErrWorktreeRemovalTimedOut)
// is false.
func TestRegistersNothingOccupantProofDeadlineKeepsTheSentinel(t *testing.T) {
	clear := SetOperationBudget(time.Now().Add(-time.Hour))
	t.Cleanup(clear)

	err := proveOccupantRegistrationGone(filepath.Join(t.TempDir(), "wt"))

	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrWorktreeStillRegistered),
		"the occupant's registration is unproven, so reset retains the record, got %v", err)
	assert.True(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
		"the registers-nothing shortcut's deadline carries the same sentinel every other reset deadline does, got %v", err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded), "and the raw deadline too, got %v", err)
}
