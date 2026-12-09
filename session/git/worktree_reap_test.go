package git

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/internal/teardownreq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tmux server is shared infrastructure, not a writer owned by the
// worktree. It can nevertheless inherit a cwd inside the worktree from the
// client that first started it. Reaping that process would terminate every
// session on the shared server.
//
// This fixture is deliberately not a real tmux server: it is one disposable
// sleep process with tmux's server argv shape and a cwd in a unique temporary
// directory. The production predicate reads argv, so the fixture exercises the
// real identification and kill-set path without touching the user's tmux.
func TestReapWorktreeWriters_DoesNotKillTmuxServer(t *testing.T) {
	worktree := t.TempDir()
	cmd := exec.Command("sleep", "300")
	cmd.Args[0] = "tmux: server"
	cmd.Dir = worktree
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})

	process, err := proctree.Lookup(cmd.Process.Pid)
	require.NoError(t, err)
	requireEventually(t, 5*time.Second, func() bool {
		_, ok := proctree.WorkingDir(process.PID)
		return ok
	}, "the tmux-server fixture cwd never became observable")

	reapWorktreeWriters(worktree)

	require.True(t, proctree.AliveSame(process),
		"a tmux server whose cwd is inside a removed worktree must not enter the kill set")
}

// A tmux CLIENT parked in the worktree is protected too (#4678). The reaper uses
// proctree.TmuxIdentityOf, not IsTmuxServer: af's own short-lived clients inherit
// the self-matching daemon's cwd, and a client writes nothing into a worktree, so
// killing one would only break the daemon's in-flight tmux command for some
// other session. A client's argv[0] is plain `tmux` — the shape IsTmuxServer now
// refuses — so this pins the reaper to the leave-alone predicate.
func TestReapWorktreeWriters_DoesNotKillTmuxClient(t *testing.T) {
	worktree := t.TempDir()
	cmd := exec.Command("sleep", "300")
	cmd.Args[0] = "tmux"
	cmd.Dir = worktree
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})

	process, err := proctree.Lookup(cmd.Process.Pid)
	require.NoError(t, err)
	requireEventually(t, 5*time.Second, func() bool {
		_, ok := proctree.WorkingDir(process.PID)
		return ok
	}, "the tmux-client fixture cwd never became observable")

	reapWorktreeWriters(worktree)

	require.True(t, proctree.AliveSame(process),
		"a tmux client whose cwd is inside a removed worktree must not enter the kill set")
}

// The scanning process may itself inherit a cwd inside the worktree (the daemon
// does this when an af client auto-starts it there). Selecting that process as a
// root is unsafe even though proctree refuses to signal its own PID: TreeOf also
// selects every daemon child, including processes belonging to other sessions.
func TestReapWorktreeWriters_DoesNotSelectScannerProcessTree(t *testing.T) {
	const helperEnv = "AF_TEST_REAP_WORKTREE_SCANNER"
	if os.Getenv(helperEnv) == "1" {
		outside := os.Getenv(helperEnv + "_OUTSIDE")
		cmd := exec.Command("sleep", "300")
		cmd.Dir = outside
		require.NoError(t, cmd.Start())
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		})
		process, err := proctree.Lookup(cmd.Process.Pid)
		require.NoError(t, err)
		worktree, err := os.Getwd()
		require.NoError(t, err)

		reapWorktreeWriters(worktree)

		require.True(t, proctree.AliveSame(process),
			"matching the scanner itself must not add its unrelated descendants to the kill set")
		return
	}

	worktree := t.TempDir()
	outside := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestReapWorktreeWriters_DoesNotSelectScannerProcessTree$")
	cmd.Dir = worktree
	cmd.Env = append(os.Environ(), helperEnv+"=1", helperEnv+"_OUTSIDE="+outside)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "scanner subprocess failed:\n%s", out)
}

func TestWorktreeWriterProcesses_PrunesSharedInfrastructureSubtrees(t *testing.T) {
	const (
		ancestorPID    = 10
		infrastructure = 20
		unrelatedChild = 30
		matchingChild  = 40
	)
	root := "/managed/worktree"
	outside := "/somewhere/else"
	snap := map[int]proctree.Process{
		ancestorPID:    {PID: ancestorPID, PPID: 1},
		infrastructure: {PID: infrastructure, PPID: ancestorPID},
		unrelatedChild: {PID: unrelatedChild, PPID: infrastructure},
		matchingChild:  {PID: matchingChild, PPID: infrastructure},
	}
	workingDirs := map[int]string{
		ancestorPID:    root,
		infrastructure: root,
		unrelatedChild: outside,
		matchingChild:  root,
	}
	workingDir := func(pid int) (string, bool) {
		dir, ok := workingDirs[pid]
		return dir, ok
	}

	t.Run("scanner", func(t *testing.T) {
		got := worktreeWriterProcesses(root, snap, infrastructure, workingDir, allNotTmux)
		assert.ElementsMatch(t, []int{ancestorPID, matchingChild}, processPIDs(got),
			"a matching ancestor must not carry the scanner and its unrelated subtree into the kill set")
	})

	t.Run("tmux server", func(t *testing.T) {
		got := worktreeWriterProcesses(root, snap, 99, workingDir, identities(map[int]proctree.TmuxIdentity{infrastructure: proctree.Tmux}))
		assert.ElementsMatch(t, []int{ancestorPID, matchingChild}, processPIDs(got),
			"a matching ancestor must not carry the shared tmux server and its unrelated subtree into the kill set")
	})

	// #7238: a process whose tmux identity cannot be read is protected exactly
	// like a tmux server, wherever the walk meets it.
	t.Run("unknown identity", func(t *testing.T) {
		got := worktreeWriterProcesses(root, snap, 99, workingDir, identities(map[int]proctree.TmuxIdentity{infrastructure: proctree.TmuxUnknown}))
		assert.ElementsMatch(t, []int{ancestorPID, matchingChild}, processPIDs(got),
			"a process whose command line is unreadable might be the shared tmux server: "+
				"neither it nor its unrelated subtree may be carried into the kill set")
	})
}

// The #7238 failure, as a selection. A process with a matching cwd and an
// unreadable command line is never a selected root, so the fixture that failed
// on CI could not be reached at all. Only a positive NotTmux makes a process
// eligible, so the zero value of TmuxIdentity, which is what an identity
// nobody filled in reads as, must exclude it too.
// A pass settles each process's identity once (#7245 review R3). A pid read as
// unknown when it is evaluated as a root, and as not tmux when another root's
// walk reaches it, used to end up both left out as unclassified and in the kill
// set. The survivor warning could then call a process the reap had signalled
// unsignalled. The first answer now holds for the whole pass, in the safe
// direction, just as a tier's answer holds for every later tier.
func TestWorktreeWriterProcesses_SettlesEachIdentityOncePerPass(t *testing.T) {
	const (
		parent = 10
		flaky  = 20 // unknown at its first read, not tmux after
	)
	snap := map[int]proctree.Process{
		parent: {PID: parent, PPID: 1},
		flaky:  {PID: flaky, PPID: parent},
	}
	reads := make(map[int]int)
	identity := func(pid int) proctree.TmuxIdentity {
		reads[pid]++
		if pid == flaky && reads[pid] == 1 {
			return proctree.TmuxUnknown
		}
		return proctree.NotTmux
	}

	procs, unclassified := worktreeWriterProcessesMatching(snap, 99, func(int) bool { return true }, identity, teardownreq.WorktreeTarget("/managed/worktree"))

	assert.ElementsMatch(t, []int{parent}, processPIDs(procs),
		"a pid read as unknown must not be admitted by a later read in the same pass")
	assert.ElementsMatch(t, []int{flaky}, processPIDs(unclassified),
		"it is reported as unclassified exactly once, and never also put in the kill set")
}

func TestWorktreeWriterProcesses_NeverSelectsAnUnclassifiableRoot(t *testing.T) {
	const (
		unreadable = 10
		ordinary   = 20
	)
	root := "/managed/worktree"
	snap := map[int]proctree.Process{
		unreadable: {PID: unreadable, PPID: 1},
		ordinary:   {PID: ordinary, PPID: 1},
	}
	workingDir := func(int) (string, bool) { return root, true }

	got := worktreeWriterProcesses(root, snap, 99, workingDir, identities(map[int]proctree.TmuxIdentity{unreadable: proctree.TmuxUnknown}))
	assert.ElementsMatch(t, []int{ordinary}, processPIDs(got),
		"a matching process whose command line is unreadable must not be selected; the control must be")

	var zero proctree.TmuxIdentity
	got = worktreeWriterProcesses(root, snap, 99, workingDir, func(int) proctree.TmuxIdentity { return zero })
	assert.Empty(t, processPIDs(got),
		"TmuxIdentity's zero value must mean unknown, never not-tmux")

	// #7242 review R6: the process spared ONLY for its unknown identity is
	// handed back, so the reap can report it if it is still alive afterwards.
	// The control is not, because it was not spared at all.
	matches := func(int) bool { return true }
	procs, unclassified := worktreeWriterProcessesMatching(snap, 99, matches,
		identities(map[int]proctree.TmuxIdentity{unreadable: proctree.TmuxUnknown}), teardownreq.WorktreeTarget(root))
	assert.ElementsMatch(t, []int{ordinary}, processPIDs(procs))
	assert.ElementsMatch(t, []int{unreadable}, processPIDs(unclassified),
		"the process left out only for an unknown identity must be reported as such")
}

// allNotTmux classifies every process as positively not tmux: the injected
// identity for tests whose subject is something else.
func allNotTmux(int) proctree.TmuxIdentity { return proctree.NotTmux }

// identities answers from known, and NotTmux for every other pid.
func identities(known map[int]proctree.TmuxIdentity) func(int) proctree.TmuxIdentity {
	return func(pid int) proctree.TmuxIdentity {
		if id, ok := known[pid]; ok {
			return id
		}
		return proctree.NotTmux
	}
}

// A process cwd'd inside the worktree that is the teardown's own requester
// (#5182) is alive there for the best possible reason — it is blocked on the
// reply this teardown owes it — so the writer reaper must spare it. It stays
// IN the candidate set regardless: the per-signal recheck exempts it only
// while its registration holds, so a reprieve that lapses mid-reap is
// reconsidered by the next tier instead of escaping permanently (Codex on
// #5186). The identity match is (pid, start-stamp): a same-pid process with
// a different start stamp is a recycled slot and stays reapable.
func TestWorktreeWriterProcesses_RetainsTeardownRequester(t *testing.T) {
	root := "/managed/worktree"
	outside := "/somewhere/else"
	snap := map[int]proctree.Process{
		10: {PID: 10, PPID: 1, StartID: 111},  // writer root
		20: {PID: 20, PPID: 10, StartID: 222}, // the requester, under the root
		30: {PID: 30, PPID: 10, StartID: 333}, // a genuine writer sibling
		// The requester's own spawned writer, chdir'd OUT of the worktree:
		// reachable only through the requester's subtree, and still this
		// session's to reap (Codex on #5186).
		40: {PID: 40, PPID: 20, StartID: 444},
	}
	workingDirs := map[int]string{10: root, 20: root, 30: root, 40: outside}
	workingDir := func(pid int) (string, bool) { d, ok := workingDirs[pid]; return d, ok }
	noTmux := allNotTmux

	untrack := teardownreq.Track(snap[20], teardownreq.WorktreeTarget(root))
	defer untrack()

	got := worktreeWriterProcesses(root, snap, 99, workingDir, noTmux)
	assert.ElementsMatch(t, []int{10, 20, 30, 40}, processPIDs(got),
		"the requester stays a candidate — the reaper spares it per-signal while tracked, "+
			"and its writer child plus the genuine writer stay selected")

	untrack()
	got = worktreeWriterProcesses(root, snap, 99, workingDir, noTmux)
	assert.ElementsMatch(t, []int{10, 20, 30, 40}, processPIDs(got),
		"once the handler returns, the same process is a writer again")

	untrack = teardownreq.Track(snap[20], teardownreq.WorktreeTarget(root))
	defer untrack()
	recycled := map[int]proctree.Process{
		10: snap[10],
		20: {PID: 20, PPID: 10, StartID: 999}, // pid reused by another process
	}
	got = worktreeWriterProcesses(root, recycled, 99, workingDir, noTmux)
	assert.ElementsMatch(t, []int{10, 20}, processPIDs(got),
		"a recycled pid must not inherit the requester exemption")
}

// The requester exemption is per-identity, not per-subtree: a requester that
// is itself a matching root still walks its children into the kill set —
// exempting the subtree would let a requester-spawned writer escape the reap
// (Codex on #5186).
func TestWorktreeWriterProcesses_RequesterRootKeepsChildrenEligible(t *testing.T) {
	root := "/managed/worktree"
	outside := "/somewhere/else"
	snap := map[int]proctree.Process{
		50: {PID: 50, PPID: 1, StartID: 555},  // the requester, a standalone root
		60: {PID: 60, PPID: 50, StartID: 666}, // its writer, chdir'd out
	}
	workingDirs := map[int]string{50: root, 60: outside}
	workingDir := func(pid int) (string, bool) { d, ok := workingDirs[pid]; return d, ok }

	untrack := teardownreq.Track(snap[50], teardownreq.WorktreeTarget(root))
	defer untrack()

	got := worktreeWriterProcesses(root, snap, 99, workingDir, allNotTmux)
	assert.ElementsMatch(t, []int{50, 60}, processPIDs(got),
		"the matching requester is retained for the per-signal recheck, and its chdir'd-out writer child is still selected")
}

func processPIDs(processes []proctree.Process) []int {
	pids := make([]int, 0, len(processes))
	for _, process := range processes {
		pids = append(pids, process.PID)
	}
	return pids
}

// TestCleanup_ReapsSurvivingWriterBeforeRemoval is the #2025 fail-first
// regression: a session whose agent left a live process writing into the
// worktree orphans the tree, because teardown removes the worktree WITHOUT first
// ensuring the session's descendant processes are dead.
//
// The observable orphan (`git worktree remove -f` then the os.RemoveAll fallback
// both failing "directory not empty") is a genuine filesystem race — `git
// worktree remove -f` drains most of the tree before failing, so the fallback
// os.RemoveAll then usually wins against the near-empty remainder. What is NOT a
// race, and is the actual defect, is that a process still cwd'd in the worktree
// SURVIVES the kill: on current code nothing reaps it, so it is still alive after
// Cleanup returns and can (and on the maintainer's box did) win the removal race
// on a later attempt. This test asserts that deterministic invariant — teardown
// must have reaped the survivor — and then that the tree is fully removed.
//
// Every guard is a HARD cap so the writer can never wedge CI: the shell loop
// self-terminates after a finite iteration count; it truncates a single recurring
// file so it never fills the disk; exec.CommandContext SIGKILLs it at a deadline;
// t.Cleanup SIGKILLs its whole process group and reaps it.
func TestCleanup_ReapsSurvivingWriterBeforeRemoval(t *testing.T) {
	// Runs on darwin as of #2050: proctree grew a working-directory backend
	// (proc_info(PROC_PIDVNODEPATHINFO)), so the cwd-based writer reap is live on
	// macOS rather than no-opping. This test is the only thing that exercises that
	// backend against a REAL process — the decode has unit coverage on every
	// platform, but "the kernel actually returns this pid's cwd" can only be
	// observed on a Mac. If it fails here, suspect the syscall path in
	// proctree_darwin.go before suspecting the reap.
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	worktreePath := filepath.Join(t.TempDir(), "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "af-reap-2025", worktreePath)
	require.DirExists(t, worktreePath)

	// A node_modules-style untracked tree gives the removal real work to do, so a
	// surviving writer has a window to race it — the shape the bug needs.
	seedLargeUntrackedTree(t, filepath.Join(worktreePath, "packages", "node_modules"))

	// A real, detached (own process group) survivor whose cwd is the worktree,
	// standing in for an installer/dev-server that outlived the session kill. It
	// keeps writing into the worktree AND beats a heartbeat to an absolute path
	// OUTSIDE it. The heartbeat is what makes the test sound: it means the writer
	// can only ever exit by being SIGNALLED, never by "its files vanished" — so a
	// closed exit channel unambiguously means teardown reaped it, not that Cleanup
	// deleted the tree out from under a shell that then self-terminated.
	heartbeat := filepath.Join(t.TempDir(), "heartbeat")
	exited := startWorktreeWriter(t, worktreePath, heartbeat)

	// Prove the writer is actually alive and running before Cleanup starts, so a
	// pass can only mean the reap killed a LIVE writer — not that we raced an idle
	// one that had already exited.
	requireEventually(t, 5*time.Second, func() bool {
		_, err := os.Stat(heartbeat)
		return err == nil
	}, "the survivor never started running")

	// Long enough that real git never trips it, short enough to keep the test fast.
	shortenLocalTimeout(t, 30*time.Second)

	gw := &GitWorktree{
		repoPath:          repoRoot,
		worktreePath:      worktreePath,
		branchName:        "af-reap-2025",
		branchCreatedByUs: true,
	}

	state, err := gw.Cleanup()

	// THE fail-first assertion: teardown must have reaped the survivor. On current
	// code nothing kills a process merely cwd'd in the worktree, so it is still
	// looping here and this wait times out. The bound is generous versus the reap's
	// SIGTERM→SIGKILL escalation yet finite, so a red test fails fast, never hangs.
	select {
	case <-exited:
		// Reaped — the writer process exited during teardown.
	case <-time.After(5 * time.Second):
		t.Fatal("teardown did not reap the surviving writer (#2025): a process still " +
			"cwd'd in the worktree outlived the kill and can race the worktree removal")
	}

	// With the writer gone, the removal is no longer racing anything, so it must
	// have fully succeeded and left no orphan.
	require.NoError(t, err, "with the writer reaped, Cleanup must remove the tree cleanly")
	require.Equal(t, CleanupSettled, state, "a reaped-then-removed teardown establishes its outcome")
	assert.NoDirExists(t, worktreePath,
		"the worktree must be fully removed once the surviving writer has been reaped (#2025)")
}

// TestCleanup_StalledReapResolveRefusesAndRetainsWorktree pins #8126 on the kill
// path: when the writer reap cannot resolve the worktree root, Cleanup treats
// the report like any deadline on the path — the run is latched unknown and
// refused, because the lexical fallback spelling matches no process's kernel
// cwd on a symlinked-ancestor path and would read as "nothing to reap" while a
// live writer is still positioned in the tree. The directory, the
// registration and the branch all survive for the retry that keeps the
// session record.
func TestCleanup_StalledReapResolveRefusesAndRetainsWorktree(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	worktreePath := filepath.Join(t.TempDir(), "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "af-reap-stall", worktreePath)
	require.DirExists(t, worktreePath)

	stallResolveAt(t, worktreePath)
	useRelocationIdentityTimeoutForTest(t, 50*time.Millisecond)
	shortenLocalTimeout(t, 30*time.Second)

	gw := &GitWorktree{
		repoPath:          repoRoot,
		worktreePath:      worktreePath,
		branchName:        "af-reap-stall",
		branchCreatedByUs: true,
	}

	done := make(chan struct {
		state CleanupState
		err   error
	}, 1)
	go func() {
		s, e := gw.Cleanup()
		done <- struct {
			state CleanupState
			err   error
		}{s, e}
	}()

	select {
	case got := <-done:
		require.Error(t, got.err,
			"an unresolved reap root must refuse the cleanup, never remove around it")
		assert.Equal(t, CleanupStateUnknown, got.state,
			"an unresolved reap root is UNKNOWN — the run must latch it so the record is kept")
		assert.DirExists(t, worktreePath,
			"a refused cleanup must not delete the directory the reap could not clear")
		registered, probeErr := worktreeRegisteredIn(repoRoot, worktreePath, false)
		require.NoError(t, probeErr)
		assert.True(t, registered,
			"a refused cleanup must leave the registration it could not protect intact")
		assert.True(t, refExists(t, repoRoot, "af-reap-stall"),
			"the branch must survive for the retry")
	case <-time.After(60 * time.Second):
		t.Fatal("Cleanup HUNG on a stalled reap resolve: the unbounded EvalSymlinks walk " +
			"wedges the kill before the bounded git removal below")
	}
}

// TestCleanup_UnresolvedReapRootRefusesAndRetainsWorktree pins #8126 on the kill
// path for the NON-DEADLINE class the stallResolveAt-only test above never
// covered: a resolution that ANSWERED but could not establish the root's
// spelling — a dangling symlink ancestor, a transient EIO/ESTALE/EACCES during
// the walk — which the resolver used to swallow as a guessed lexical path with
// err=<nil>. With the stat answered and the resolve answering unresolved, the
// reap reports the root it could not resolve, and Cleanup latches the run
// unknown and refuses — the same verdict the stalled resolve produces — so the
// directory, the registration and the branch all survive for the retry. This
// is NOT a stall, so the refusal stays distinct from a walk deadline.
func TestCleanup_UnresolvedReapRootRefusesAndRetainsWorktree(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	worktreePath := filepath.Join(t.TempDir(), "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "af-reap-unresolved", worktreePath)
	require.DirExists(t, worktreePath)

	failResolveAsUnresolved(t, worktreePath)
	shortenLocalTimeout(t, 30*time.Second)

	gw := &GitWorktree{
		repoPath:          repoRoot,
		worktreePath:      worktreePath,
		branchName:        "af-reap-unresolved",
		branchCreatedByUs: true,
	}

	state, err := gw.Cleanup()

	require.Error(t, err,
		"an unresolved reap root must refuse the cleanup, never remove around it")
	assert.Equal(t, CleanupStateUnknown, state,
		"an unresolved reap root is UNKNOWN — the run must latch it so the record is kept")
	assert.DirExists(t, worktreePath,
		"a refused cleanup must not delete the directory the reap could not clear")
	registered, probeErr := worktreeRegisteredIn(repoRoot, worktreePath, false)
	require.NoError(t, probeErr)
	assert.True(t, registered,
		"a refused cleanup must leave the registration it could not protect intact")
	assert.True(t, refExists(t, repoRoot, "af-reap-unresolved"),
		"the branch must survive for the retry")
}

// seedLargeUntrackedTree fills dir with enough small files that a recursive
// delete has measurable work to do — the window a racing writer needs.
func seedLargeUntrackedTree(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	for i := 0; i < 16; i++ {
		sub := filepath.Join(dir, "d"+strconv.Itoa(i))
		require.NoError(t, os.MkdirAll(sub, 0o755))
		for j := 0; j < 256; j++ {
			require.NoError(t, os.WriteFile(filepath.Join(sub, "f"+strconv.Itoa(j)), []byte("x"), 0o644))
		}
	}
}

// startWorktreeWriter launches a background process whose working directory is
// worktreeDir. Each iteration it (1) writes a heartbeat to the absolute path
// heartbeat, OUTSIDE the worktree, which always succeeds, and (2) writes into the
// worktree, which may fail once Cleanup deletes it. Both use `echo` — a REGULAR
// built-in, so a redirection error only sets $? and the shell keeps looping; it
// never self-terminates when the worktree vanishes. It returns a channel closed
// when the process exits, so the caller can assert whether teardown reaped it.
// Aggressively self-bounding — see the guards in the test doc.
func startWorktreeWriter(t *testing.T, worktreeDir, heartbeat string) <-chan struct{} {
	t.Helper()
	// Bounded iteration count so it self-terminates even if every other guard
	// failed. No external command per iteration (echo is a built-in), so it loops
	// fast enough to keep the worktree genuinely busy for the removal race, while
	// the absolute heartbeat guarantees it never dies just because its cwd/target
	// disappeared.
	loop := `i=0
while [ "$i" -lt 2000000000 ]; do
  echo x > "` + heartbeat + `" 2>/dev/null || true
  echo x > .af-writer-keepalive 2>/dev/null || true
  i=$((i + 1))
done`

	// The context deadline is the outermost hard cap: even if every other guard
	// failed, the writer is SIGKILLed here. Comfortably longer than the reap
	// escalation and the removal, short enough to never hang CI.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	cmd := exec.CommandContext(ctx, "sh", "-c", loop)
	cmd.Dir = worktreeDir
	// Own process group so the whole writer tree can be reaped as a group and so it
	// mimics a detached survivor that escaped the pane's foreground group.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// On context cancel, kill the GROUP, not just the shell.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second

	require.NoError(t, cmd.Start())
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		<-exited
	})
	return exited
}

// requireEventually polls cond until it is true or timeout elapses, failing with
// msg otherwise. Bounded, so it can never hang the test.
func requireEventually(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(msg)
}
