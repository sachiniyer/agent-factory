package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/pathutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The filesystem-stat half of the bounded worktree-removal path.
//
// Bounding the git calls is not enough on its own — the same lesson
// branch_prune_stat_wedge_test.go pins for DeleteLocalBranch. Before
// RemoveWorktreeDir runs any bounded git, it stats the worktree path to decide
// whether to reap, remove and verify. On the stalled NFS/FUSE mount the git
// bound exists for, that stat blocks just as hard, and `af reset` never reaches
// the bounded git at all. These tests stall the STAT seam (and the resolve seam
// for the reap) rather than git, at each of the observations that precede the
// bounded runner — mirroring branch_prune_stat_wedge_test.go's pattern for the
// sibling branch-deletion stage of the same `af reset` command.

// stallResolveAt makes every boundedResolveForCompare of path block until the
// test ends, the way an EvalSymlinks on a dead mount does. Other paths take the
// real resolver. It mirrors stallStatAt for the resolve flight table.
func stallResolveAt(t *testing.T, path string) {
	t.Helper()
	original := boundedResolvePath
	release := make(chan struct{})
	boundedResolvePath = func(p string) (string, error) {
		if p == path {
			<-release
		}
		return original(p)
	}
	t.Cleanup(func() { boundedResolvePath = original })
	t.Cleanup(func() {
		close(release)
		deadline := time.Now().Add(5 * time.Second)
		for {
			resolveFlights.Lock()
			flight := resolveFlights.byPath[path]
			resolveFlights.Unlock()
			if flight == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the stalled resolve flight did not drain after release")
			}
			time.Sleep(time.Millisecond)
		}
	})
}

// THE CORE REGRESSION. RemoveWorktreeDir's main path stats the worktree path
// BEFORE any bounded git runs. A plain os.Stat on a stalled mount never returns;
// the bounded machinery below is never reached. The stat must go through
// BoundedStat, and a deadline must surface as a fail-closed unknown so the reset
// retains the record — never a hang, never a fabricated absence.
func TestRemoveWorktreeDirStalledStatDoesNotWedgeOrFabricateAbsence(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	worktreePath := filepath.Join(t.TempDir(), "wt")
	require.NoError(t, os.MkdirAll(worktreePath, 0o755))

	stallStatAt(t, worktreePath)
	useRelocationIdentityTimeoutForTest(t, 50*time.Millisecond)

	done := make(chan error, 1)
	start := time.Now()
	go func() { _, err := RemoveWorktreeDir(repoRoot, worktreePath); done <- err }()

	select {
	case err := <-done:
		require.Error(t, err,
			"a stalled stat must surface an error, never a silent removal or a silent no-op")
		assert.Less(t, time.Since(start), 30*time.Second,
			"the stalled stat must be abandoned at its deadline, not waited on")
		// RETAIN, not drop. A timeout leaves the registration UNKNOWN, and
		// dropping the session record on an answer nobody got would orphan a
		// possibly-registered worktree and its branch with nothing left to plan a
		// re-run from (#2531).
		assert.True(t, errors.Is(err, ErrWorktreeStillRegistered),
			"a stall must classify as still-registered so reset keeps the record, got %v", err)
		assert.True(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
			"and must be distinguishable from a real lock, so the message does not blame one it never saw, got %v", err)
		assert.Contains(t, err.Error(), worktreePath,
			"the operator must be told WHICH worktree could not be removed")
		// The directory survives. A stall is not permission to delete: git may
		// still own the path, and the whole ownership rule exists to keep a
		// locked or undetermined worktree's directory in place.
		assert.DirExists(t, worktreePath,
			"a timed-out stat must not delete the directory it could not inspect")
	case <-time.After(60 * time.Second):
		t.Fatal("RemoveWorktreeDir HUNG on a stalled stat of the worktree path before any " +
			"bounded git ran: `af reset` wedges with no completion time and no message")
	}
}

// THE REGISTERS-NOTHING SHORTCUT. The shortcut's stat is fenced above by
// proveOccupantRegistrationGone's own BoundedFSOp, but it is still a plain
// os.Stat on the worktree path — a decision probe the codebase's bounding
// discipline classes as must-be-bounded. A bounded stat that does not answer
// must refuse the delete (unknown, fail closed) rather than fall through to
// os.RemoveAll, which would wedge on the same stalled mount.
//
// The setup reaches the shortcut's stat by making repoRegistersNothing true (the
// repo root is gone) and proveOccupantRegistrationGone return nil (the worktree
// path is absent, proven via the real os.Stat inside BoundedFSOp). The shortcut's
// BoundedStat then hits the stalled seam, proving the stat is bounded
// independently of the proof layer's own fence.
func TestRemoveWorktreeDirStalledStatShortcutRefusesDelete(t *testing.T) {
	sandboxHome(t)
	// A repo root that does not exist: repoRegistersNothing returns (true, nil)
	// via its BoundedStat, which uses a path the stall does not target.
	repoRoot := filepath.Join(t.TempDir(), "deleted-repo")
	// A worktree path that does not exist: proveOccupantRegistrationGone's real
	// os.Stat (inside BoundedFSOp) reads it absent and returns nil, so the flow
	// reaches the shortcut's BoundedStat — which the stall targets.
	worktreePath := filepath.Join(t.TempDir(), "wt")

	stallStatAt(t, worktreePath)
	useRelocationIdentityTimeoutForTest(t, 50*time.Millisecond)

	done := make(chan error, 1)
	start := time.Now()
	go func() { _, err := RemoveWorktreeDir(repoRoot, worktreePath); done <- err }()

	select {
	case err := <-done:
		require.Error(t, err,
			"a stalled shortcut stat must surface an error, never a silent no-op that "+
				"fabricates absence from a stat that never answered")
		assert.Less(t, time.Since(start), 30*time.Second,
			"the stalled stat must be abandoned at its deadline, not waited on")
		assert.True(t, errors.Is(err, ErrWorktreeStillRegistered),
			"a stall in the shortcut must refuse the delete and retain the record, got %v", err)
		assert.True(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
			"and must be distinguishable from a real lock, got %v", err)
		assert.Contains(t, err.Error(), worktreePath,
			"the operator must be told WHICH worktree could not be inspected")
		assert.NoDirExists(t, worktreePath,
			"the shortcut must not have created anything; a stalled stat refuses, it does not remove")
	case <-time.After(60 * time.Second):
		t.Fatal("RemoveWorktreeDir HUNG on a stalled stat in the registers-nothing shortcut: " +
			"the unbounded stat wedges before os.RemoveAll, the exact state the bounding work prevents")
	}
}

// THE REAP. reapWorktreeWriters resolved the worktree root through
// normalizeWorktreePath, whose EvalSymlinks walk is documented as unbounded on a
// hung mount. The bounded resolver (boundedResolveForCompare) must be used
// instead, and on a timeout the reap must REPORT that it could not resolve its
// root and return — never hang — so each caller can refuse the way it refuses
// any other deadline on the path (#8126). The report itself is pinned by
// TestReapWorktreeWritersStalledResolveIsReported below.
func TestReapWorktreeWritersStalledResolveDoesNotWedge(t *testing.T) {
	worktreePath := filepath.Join(t.TempDir(), "wt")
	require.NoError(t, os.MkdirAll(worktreePath, 0o755))

	stallResolveAt(t, worktreePath)
	useRelocationIdentityTimeoutForTest(t, 50*time.Millisecond)

	done := make(chan struct{})
	start := time.Now()
	go func() {
		reapWorktreeWriters(worktreePath)
		close(done)
	}()

	select {
	case <-done:
		// The reap returned: the bounded resolver timed out and the reap
		// reported the unresolved root rather than hanging on it.
		assert.Less(t, time.Since(start), 30*time.Second,
			"the stalled resolve must be abandoned at its deadline, not waited on")
	case <-time.After(60 * time.Second):
		t.Fatal("reapWorktreeWriters HUNG on a stalled resolve of the worktree path: the " +
			"unbounded EvalSymlinks walk wedges before the bounded git removal below")
	}
}

// A stalled resolve that times out must surface as context.DeadlineExceeded, so
// the caller (the reap) can report an unresolved root. This is the resolve
// counterpart of the stat-latch assertion in branch_prune_stat_wedge_test.go.
func TestBoundedResolveForCompareStalledDoesNotWedge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stalled-resolve")
	require.NoError(t, os.MkdirAll(path, 0o755))

	stallResolveAt(t, path)
	useRelocationIdentityTimeoutForTest(t, 50*time.Millisecond)

	done := make(chan struct {
		resolved string
		err      error
	}, 1)
	start := time.Now()
	go func() {
		r, err := boundedResolveForCompare(path)
		done <- struct {
			resolved string
			err      error
		}{r, err}
	}()

	select {
	case r := <-done:
		require.Error(t, r.err, "a stalled resolve must ERROR, never return a settled path")
		assert.True(t, errors.Is(r.err, context.DeadlineExceeded),
			"a stalled resolve must classify as a deadline, got %v", r.err)
		assert.Less(t, time.Since(start), 30*time.Second,
			"the stalled resolve must be abandoned at its deadline, not waited on")
	case <-time.After(60 * time.Second):
		t.Fatal("boundedResolveForCompare HUNG on a stalled path: the unbounded walk never returns")
	}
}

// =============================================================================
// #8126 — an unresolved reap root is UNKNOWN, not empty (B1), and an answered
// but unprovable stat on the reset path runs no prune and no RemoveAll (B3).
// =============================================================================

// statErrorAt makes every BoundedStat of path return err at once — a stat that
// ANSWERED, but with something that proves neither presence nor absence
// (EACCES, EIO, ELOOP and their kin). It mirrors stallStatAt for the
// answerable side of the seam: the caller must not read it as either the
// absent answer or the stall.
func statErrorAt(t *testing.T, path string, err error) {
	t.Helper()
	original := boundedStatPath
	boundedStatPath = func(p string) (os.FileInfo, error) {
		if p == path {
			return nil, err
		}
		return original(p)
	}
	t.Cleanup(func() { boundedStatPath = original })
}

// recordingGitOnPath puts a `git` earlier on PATH that appends each
// invocation's argv to a log file before delegating to the real git — the way
// to prove a step (the repo-wide `worktree prune`) never ran.
func recordingGitOnPath(t *testing.T) string {
	t.Helper()
	real, err := findRealGit()
	require.NoError(t, err)
	dir := t.TempDir()
	logFile := filepath.Join(dir, "git-argv.log")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + logFile + "\n" +
		"exec " + real + " \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logFile
}

// THE REAP'S REPORT (B1). An unresolved reap root is UNKNOWN, not an empty
// kill set: the old lexical fallback spelled no process's kernel cwd on a
// symlinked-ancestor path, so the reap selected nothing and read as "nothing
// to reap" — and the unbounded normalizeWorktreePath before it could never
// report at all. The review's M4 (revert to the unbounded resolve) stayed
// green precisely because nothing pinned the report; this does.
func TestReapWorktreeWritersStalledResolveIsReported(t *testing.T) {
	worktreePath := filepath.Join(t.TempDir(), "wt")
	require.NoError(t, os.MkdirAll(worktreePath, 0o755))

	stallResolveAt(t, worktreePath)
	useRelocationIdentityTimeoutForTest(t, 50*time.Millisecond)

	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- reapWorktreeWriters(worktreePath) }()

	select {
	case err := <-done:
		require.Error(t, err,
			"an unresolved reap root must be REPORTED — a silent answer reads as "+
				"'nothing to reap' and the remove that follows races a live writer")
		assert.True(t, errors.Is(err, context.DeadlineExceeded),
			"the report must carry the deadline cause so callers refuse like any "+
				"other deadline on the path, got %v", err)
		assert.Contains(t, err.Error(), worktreePath,
			"the report must name the path that could not be resolved")
		assert.Less(t, time.Since(start), 30*time.Second,
			"the stalled resolve must be abandoned at its deadline, not waited on")
	case <-time.After(60 * time.Second):
		t.Fatal("reapWorktreeWriters HUNG on a stalled resolve of the worktree path: the " +
			"unbounded EvalSymlinks walk wedges before the bounded git removal below")
	}
}

// THE REAP'S REPORT ON THE RESET PATH (B1). With the stat answered and the
// resolve stalled, the old lexical fallback let `git worktree remove -f` race
// a writer it could not see. The refusal keeps the directory, the
// registration and the record — the same verdict the stalled stat above
// produces, reached through a different probe.
func TestRemoveWorktreeDirStalledReapResolveRefuses(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _ := resetRepoWithWorktree(t, "reap-stalled")

	stallResolveAt(t, worktreePath)
	useRelocationIdentityTimeoutForTest(t, 50*time.Millisecond)

	done := make(chan error, 1)
	go func() { _, err := RemoveWorktreeDir(repoRoot, worktreePath); done <- err }()

	select {
	case err := <-done:
		require.Error(t, err,
			"an unresolved reap root must refuse the removal, never remove around it")
		assert.True(t, errors.Is(err, ErrWorktreeStillRegistered),
			"the refusal must classify as still-registered so reset keeps the record, got %v", err)
		assert.True(t, errors.Is(err, ErrWorktreeRemovalTimedOut),
			"the refusal must carry the timed-out classification, got %v", err)
		assert.DirExists(t, worktreePath,
			"a refused removal must not delete the directory the reap could not clear")
		registered, probeErr := worktreeRegisteredIn(repoRoot, worktreePath, false)
		require.NoError(t, probeErr)
		assert.True(t, registered,
			"a refused removal must leave the registration it could not protect intact")
	case <-time.After(60 * time.Second):
		t.Fatal("RemoveWorktreeDir HUNG on a stalled reap resolve: the unbounded " +
			"EvalSymlinks walk wedges `af reset` before the bounded git removal below")
	}
}

// THE UNPROVABLE STAT — MAIN PATH (B3). A stat error that proves neither
// presence nor absence authorizes NOTHING: it is not the absent leaf that may
// fall through to prune-and-verify, and it is not the deadline the stall arm
// owns. On the old fall-through the repo-wide `git worktree prune` ran first
// — and a prune that cannot stat the worktree drops its registration — which
// is the half-applied state the verify exists to prevent. The refusal must
// come first: no prune, no RemoveAll, record kept.
func TestRemoveWorktreeDirUnprovableStatRunsNoPruneNoRemoveAll(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _ := resetRepoWithWorktree(t, "unprovable")

	gitLog := recordingGitOnPath(t)
	statErrorAt(t, worktreePath, &os.PathError{
		Op: "stat", Path: worktreePath, Err: syscall.EACCES,
	})

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

	assert.False(t, removed, "an unprovable stat removes nothing")
	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"the refusal must stay classifiable so reset PRESERVES the session record")
	assert.NotErrorIs(t, err, ErrWorktreeRemovalTimedOut,
		"an answered-but-unprovable stat is not a stall — the message must not blame one")
	assert.Contains(t, err.Error(), worktreePath,
		"the refusal names the path that could not be inspected")
	assert.DirExists(t, worktreePath,
		"the checkout must survive — no RemoveAll may run on a stat that proved nothing")

	if out, readErr := os.ReadFile(gitLog); readErr == nil {
		assert.NotContains(t, string(out), "worktree prune",
			"an unprovable stat must run NO prune — on the real failure the repo-wide "+
				"prune drops the registration it cannot inspect before the verify refuses")
	}
	registered, probeErr := worktreeRegisteredIn(repoRoot, worktreePath, false)
	require.NoError(t, probeErr)
	assert.True(t, registered,
		"the registration must survive untouched — dropping it was the old code's damage")
}

// THE UNPROVABLE STAT, FOR REAL (B3). The end-to-end version: chmod 000 on the
// worktree's parent makes the stat genuinely EACCES while the repo stays
// readable — the shape the review measured, where the repo-wide prune under
// the old fall-through dropped the live registration before the verify
// refused. Guarded on a non-root uid: root ignores the mode bits.
func TestRemoveWorktreeDirUnprovableStatKeepsRegistrationAndDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod-based EACCES is bypassed by root; this scenario needs a non-root uid")
	}
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")

	// The worktree's parent — and only it — goes unreadable, so the repo
	// itself stays inspectable and the prune-damage mechanism is live.
	wtParent := t.TempDir()
	worktreePath := filepath.Join(wtParent, "wt")
	runGit(t, repoRoot, "worktree", "add", "-b", "af-unprovable", worktreePath)
	require.NoError(t, os.Chmod(wtParent, 0o000))
	t.Cleanup(func() { _ = os.Chmod(wtParent, 0o755) })

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

	assert.False(t, removed, "an unprovable stat removes nothing")
	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"the refusal must stay classifiable so reset PRESERVES the session record")

	require.NoError(t, os.Chmod(wtParent, 0o755))
	assert.DirExists(t, worktreePath,
		"the checkout the stat could not inspect must survive")
	registered, probeErr := worktreeRegisteredIn(repoRoot, worktreePath, false)
	require.NoError(t, probeErr)
	assert.True(t, registered,
		"the registration must survive — the old fall-through's repo-wide prune dropped it")
}

// THE UNPROVABLE STAT — REGISTERS-NOTHING SHORTCUT (B3). With the leaf the
// occupant's .git names proven gone, the proof admits the delete — and the
// shortcut's own stat is the last word before os.RemoveAll. An error there
// that is neither absence nor a deadline used to fall through to that
// unbounded RemoveAll; it must refuse and keep the record instead.
func TestRemoveWorktreeDirUnprovableStatShortcutRunsNoRemoveAll(t *testing.T) {
	sandboxHome(t)
	root, worktreePath, leaf := bareLinkedDeGittedRootRepo(t, func(t *testing.T, root string) {
		require.NoError(t, os.Remove(filepath.Join(root, ".git")))
	})
	require.NoError(t, os.RemoveAll(leaf))

	statErrorAt(t, worktreePath, &os.PathError{
		Op: "stat", Path: worktreePath, Err: syscall.EACCES,
	})

	removed, err := RemoveWorktreeDir(root, worktreePath)

	assert.False(t, removed, "an unprovable stat removes nothing")
	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"a stat that proves nothing must keep the record — the old fall-through ran os.RemoveAll")
	assert.NotErrorIs(t, err, ErrWorktreeRemovalTimedOut,
		"an answered-but-unprovable stat is not a stall")
	assert.DirExists(t, worktreePath,
		"the checkout the unprovable stat could not inspect must survive")
	assert.FileExists(t, filepath.Join(worktreePath, "uncommitted-work.txt"),
		"the checkout's contents must survive")
}

// =============================================================================
// #8126 — the NON-DEADLINE unresolved reap root. The tests above drive the
// failure through stallResolveAt, which can only ever trip the flight timer
// (context.DeadlineExceeded) — the one flavor the bounded wrapper already
// reported. The resolver used to swallow every other lookup failure (a dangling
// symlink ancestor, a transient EIO/ESTALE/EACCES) as a guessed lexical path
// with err=<nil>, so the reap selected nothing and read "no writers" while the
// guessed root spelled no process's kernel cwd. These tests produce the
// non-deadline unresolved root directly and pin that the resolver REPORTS it,
// the reap REPORTS it, and each of the three callers (reset, Cleanup,
// relocation) refuses the destructive step.
// =============================================================================

// failResolveAt is the non-deadline counterpart of stallResolveAt: every
// boundedResolveForCompare of path ANSWERS at once with err — a resolution
// that completed but could not establish the root's spelling. stallResolveAt
// can only produce context.DeadlineExceeded (the walk that never returns);
// failResolveAt produces the answered-but-unresolved class the #8126 pin tests
// never exercised and the resolver stack used to swallow as a guessed lexical
// path. The stat of path is left untouched, so a caller that stats-then-reaps
// (RemoveWorktreeDir, Cleanup, ArchiveWorktree) reaches the reap and finds its
// root unresolved rather than reading the unresolvable stat as the refusal's
// owner. The resolved string is the cleaned lexical spelling, matching what
// pathutil.ResolveForCompareWith returns alongside its error: the walk always
// returns a path, and the error says whether that path is an answer.
func failResolveAt(t *testing.T, path string, err error) {
	t.Helper()
	original := boundedResolvePath
	boundedResolvePath = func(p string) (string, error) {
		if p == path {
			return filepath.Clean(p), err
		}
		return original(p)
	}
	t.Cleanup(func() { boundedResolvePath = original })
}

// failResolveAsUnresolved is failResolveAt with the error a real dangling
// symlink ancestor produces — pathutil.ErrUnresolvedComponent wrapped in an
// os.PathError, the shape unprovenAbsence returns when lstat still sees a
// component whose resolution said absent while the link's target is gone. It is
// the faithful non-deadline reproduction of "the worktree path became
// temporarily unresolvable" inside the stat-to-reap window, with the path
// itself intact so the stat still succeeds and the flow reaches the reap.
func failResolveAsUnresolved(t *testing.T, path string) {
	t.Helper()
	failResolveAt(t, path, &os.PathError{
		Op: "resolve", Path: path, Err: pathutil.ErrUnresolvedComponent,
	})
}

// danglingAncestorWorktreePath builds a path whose named ancestor is a dangling
// symlink, matching the #8126 reproduction: a worktree spelled through a
// symlinked directory whose target disappeared in the stat-to-reap window. The
// "wt" leaf never existed, so the whole path is unresolvable — the walk falls
// back past the dangling link and ErrUnresolvedComponent is the verdict the
// resolver must REPORT rather than guess the lexical spelling at.
func danglingAncestorWorktreePath(t *testing.T) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err, "canonicalize the temp dir so a symlinked TMPDIR does not mask the test")
	realDir := filepath.Join(base, "real")
	require.NoError(t, os.Mkdir(realDir, 0o755))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(realDir, link))
	// Remove the target so `link` is a dangling symlink ancestor of the
	// worktree path: lstat still sees the link, but its target is gone.
	require.NoError(t, os.RemoveAll(realDir))
	return filepath.Join(link, "wt")
}

// THE RESOLVER. The #8126 fix's whole foundation: the reap's resolver,
// boundedResolveForCompareReported, must REPORT an unresolved root rather than
// swallow the error and hand back the lexical spelling as an answer.
// stallResolveAt could only ever produce context.DeadlineExceeded, the one
// flavor the wrapper already surfaced; the dangling-symlink-ancestor class used
// to read as a guessed path with err=<nil>, so the reap matched zero writers
// against a spelling no kernel cwd carries. This pins the real failure directly
// against the real resolver stack (no seam): a symlinked ancestor whose target
// disappeared.
func TestBoundedResolveForCompare_DanglingAncestorIsReportedNotGuessed(t *testing.T) {
	worktreePath := danglingAncestorWorktreePath(t)

	resolved, err := boundedResolveForCompareReported(worktreePath)

	require.Error(t, err, "a dangling-symlink ancestor must be REPORTED, never guessed at")
	assert.True(t, errors.Is(err, pathutil.ErrUnresolvedComponent),
		"the report must carry the unresolved-component cause the kernel spelling went through, got %v", err)
	assert.False(t, errors.Is(err, context.DeadlineExceeded),
		"a dangling ancestor is an answered failure, not a walk deadline — the one flavor the old stall tests covered")
	// The walk always returns a path; the error says it is not an answer. It must
	// be the lexical spelling through the dangling link, never a resolution that
	// pretends the link's target is still there.
	assert.NotEmpty(t, resolved, "the lexical spelling is preserved alongside the error")
	assert.Contains(t, resolved, "wt", "the missing leaf is preserved in the lexical spelling")
}

// THE REAP. reapWorktreeWriters resolves its root through boundedResolveForCompare;
// before the #8126 fix the resolver swallowed non-deadline failures and the reap
// returned nil — "no writers" — while the guessed lexical root spelled no live
// process's kernel cwd. A dangling-symlink ancestor (the reproduction) must now
// surface as a reported error so every caller refuses the destructive step, the
// contract the stallResolveAt-only tests could not pin for the non-deadline class.
func TestReapWorktreeWritersUnresolvedRootIsReportedNotGuessed(t *testing.T) {
	worktreePath := danglingAncestorWorktreePath(t)

	err := reapWorktreeWriters(worktreePath)

	require.Error(t, err, "an unresolved reap root must be REPORTED, never guessed at as 'no writers'")
	assert.True(t, errors.Is(err, pathutil.ErrUnresolvedComponent),
		"the reap must surface the resolver's unresolved-component cause so callers refuse, got %v", err)
	assert.False(t, errors.Is(err, context.DeadlineExceeded),
		"a dangling ancestor is not a walk deadline — the one class the old stall tests covered")
	assert.Contains(t, err.Error(), worktreePath,
		"the report must name the path that could not be resolved")
}

// THE REAP'S REPORT ON THE RESET PATH — NON-DEADLINE. The stall test above pins
// the deadline flavor; this pins the dangling-ancestor / transient-lookup flavor
// the resolver used to swallow. With the stat answered and the resolve answering
// unresolved, the old lexical fallback let `git worktree remove -f` race a writer
// it could not see. The refusal keeps the directory, the registration and the
// record — the same verdict the stalled resolve produces, reached through a
// failure class the #8126 tests never covered, and NOT a stall so the message
// must not blame one.
func TestRemoveWorktreeDirUnresolvedReapRootRefuses(t *testing.T) {
	sandboxHome(t)
	repoRoot, worktreePath, _ := resetRepoWithWorktree(t, "reap-unresolved")

	failResolveAsUnresolved(t, worktreePath)

	removed, err := RemoveWorktreeDir(repoRoot, worktreePath)

	assert.False(t, removed, "an unresolved reap root removes nothing")
	require.Error(t, err,
		"an unresolved reap root must refuse the removal, never remove around it")
	require.ErrorIs(t, err, ErrWorktreeStillRegistered,
		"the refusal must classify as still-registered so reset keeps the record, got %v", err)
	assert.NotErrorIs(t, err, ErrWorktreeRemovalTimedOut,
		"a non-deadline resolution failure is not a stall — the message must not blame one, got %v", err)
	assert.Contains(t, err.Error(), worktreePath,
		"the operator must be told WHICH worktree could not be removed")
	assert.DirExists(t, worktreePath,
		"a refused removal must not delete the directory the reap could not clear")
	registered, probeErr := worktreeRegisteredIn(repoRoot, worktreePath, false)
	require.NoError(t, probeErr)
	assert.True(t, registered,
		"a refused removal must leave the registration it could not protect intact")
}
