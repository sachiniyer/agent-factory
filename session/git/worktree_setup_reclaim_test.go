package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/fsprobe"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// #8082, second round: a listing miss runs no `git worktree remove -f`, and a
// positive match covers every registration git itself could select. Each test
// below drives the real Setup against a foreign worktree carrying the only copy
// of some uncommitted work (symlinkVictim) and requires that work to survive.

// setAfterSetupOwnershipGateForTest installs hook between the gate's verdict
// and the first git command acting on it, restoring the no-op on cleanup.
func setAfterSetupOwnershipGateForTest(t *testing.T, hook func(worktreePath string)) *bool {
	t.Helper()
	ran := new(bool)
	previous := afterSetupOwnershipGate
	afterSetupOwnershipGate = func(worktreePath string) {
		*ran = true
		hook(worktreePath)
	}
	t.Cleanup(func() { afterSetupOwnershipGate = previous })
	return ran
}

// plantAfterSetupGateOnce runs plant the first time Setup's gate passes, so an
// occupant appears after the gate and before Setup's git commands. A test
// that needs `worktree add` to fail after `git branch` uses it: since #8082 an
// occupant already there when the gate runs is refused before the branch.
func plantAfterSetupGateOnce(t *testing.T, plant func()) {
	t.Helper()
	planted := false
	setAfterSetupOwnershipGateForTest(t, func(string) {
		if !planted {
			planted = true
			plant()
		}
	})
}

// requireSetupRefusal asserts a definitive gate refusal: the marker, no
// deadline, and a message naming the selected path and each of mentions.
func requireSetupRefusal(t *testing.T, err error, selected string, mentions ...string) {
	t.Helper()
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrSetupRemovalOwnershipUnproven,
		"the refusal must carry the marker, or the failed-create cleanup runs Kill and its "+
			"own `worktree remove -f` does the removal this gate refused")
	assert.False(t, errors.Is(err, context.DeadlineExceeded),
		"a definitive verdict is not an environmental non-answer: %v", err)
	assert.Contains(t, err.Error(), selected, "the refusal must name the path it refused")
	for _, mention := range mentions {
		assert.Contains(t, err.Error(), mention)
	}
}

// requireCaseSensitiveFilesystem skips where dir's filesystem folds case
// (macOS APFS by default): two spellings there name one directory, so a
// case-variant path is the same entry rather than a second registration.
func requireCaseSensitiveFilesystem(t *testing.T, dir string) {
	t.Helper()
	probe := filepath.Join(dir, "case-probe")
	require.NoError(t, os.WriteFile(probe, nil, 0o644))
	defer os.Remove(probe)
	if _, err := os.Lstat(filepath.Join(dir, "CASE-PROBE")); err == nil {
		t.Skip("the temp filesystem folds case; this case needs two distinct spellings")
	}
}

// requireNonRoot skips where permission bits do not restrict the test.
func requireNonRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permission bits")
	}
}

// lockDirectory removes every permission from dir until the test ends.
func lockDirectory(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.Chmod(dir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
}

// TestSetupRefusesCaseFoldedForeignRegistration is S1: under
// core.ignorecase=true git's removal compares paths with strcasecmp, so on a
// case-sensitive filesystem `remove -f repo-Victim` removes the registration
// at repo-victim. The gate must find it the way git does.
func TestSetupRefusesCaseFoldedForeignRegistration(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	v := newSymlinkVictim(t, root)
	runGit(t, v.repoRoot, "config", "core.ignorecase", "true")
	selected := filepath.Join(root, "repo-Victim")

	gw, err := NewGitWorktreeFromStorage(v.repoRoot, selected, "Victim", "af/Victim", "", false, false)
	require.NoError(t, err)

	requireSetupRefusal(t, gw.Setup(), selected, v.branch, v.path)
	v.requireIntact(t)
}

// TestSetupProceedsPastCaseVariantWithoutIgnoreCase is S1's control: without
// core.ignorecase git compares exactly, so the case variant is a different,
// free path and the create must go ahead as it always has.
func TestSetupProceedsPastCaseVariantWithoutIgnoreCase(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	requireCaseSensitiveFilesystem(t, root)
	v := newSymlinkVictim(t, root)
	selected := filepath.Join(root, "repo-Victim")

	gw, err := NewGitWorktreeFromStorage(v.repoRoot, selected, "Victim", "af/Victim", "", false, false)
	require.NoError(t, err)

	require.NoError(t, gw.Setup())
	v.requireIntact(t)
	assert.True(t, worktreeRegistered(t, realGitPath(t), v.repoRoot, selected))
}

// TestSetupProceedsPastNonASCIICaseVariant: git runs under LC_ALL=C, where
// strcasecmp folds only ASCII letters, so with core.ignorecase on, a name that
// differs from a foreign registration only in a non-ASCII letter's case is a
// different path to git, and the create must go ahead.
func TestSetupProceedsPastNonASCIICaseVariant(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	requireCaseSensitiveFilesystem(t, root)
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	runGit(t, repoRoot, "config", "core.ignorecase", "true")
	v := symlinkVictim{repoRoot: repoRoot, path: filepath.Join(root, "repo-caf\u00e9"), branch: "af/cafe-lower",
		onlyCopy: symlinkVictimOnlyCopy}
	runGit(t, repoRoot, "worktree", "add", "-b", v.branch, v.path)
	v.uncommitted = filepath.Join(v.path, "only-copy.txt")
	require.NoError(t, os.WriteFile(v.uncommitted, []byte(v.onlyCopy), 0o644))
	selected := filepath.Join(root, "repo-caf\u00c9")
	if _, err := os.Lstat(selected); err == nil {
		t.Skip("the temp filesystem folds non-ASCII case")
	}

	gw, err := NewGitWorktreeFromStorage(repoRoot, selected, "cafe-upper", "af/cafe-upper", "", false, false)
	require.NoError(t, err)

	require.NoError(t, gw.Setup())
	v.requireIntact(t)
	assert.True(t, worktreeRegistered(t, realGitPath(t), repoRoot, selected))
}

// TestSetupRefusesRegistrationWhoseOwnPathLinksOntoTheSelectedPath is S2: the
// victim's registered path is now a symlink onto the selected directory, which
// holds the victim's checkout. No listing entry names the selected path, but
// git's realpath rule selects the victim's registration and then deletes
// recursively through its link.
func TestSetupRefusesRegistrationWhoseOwnPathLinksOntoTheSelectedPath(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	v := newSymlinkVictim(t, root)
	selected := filepath.Join(root, "repo-selected")
	require.NoError(t, os.Rename(v.path, selected))
	require.NoError(t, os.Symlink(selected, v.path))

	gw, err := NewGitWorktreeFromStorage(v.repoRoot, selected, "attacker", "af/attacker", "", false, false)
	require.NoError(t, err)

	requireSetupRefusal(t, gw.Setup(), selected, v.branch, v.path)
	v.requireIntact(t)
}

// TestSetupLinkPlantedAfterTheGateIsNotRemovedThrough is S3 on a listing miss:
// the gate proves the selected path empty, then a link onto the victim appears
// before Setup's git commands run. A miss authorizes no removal, so nothing
// resolves through it; the `worktree add` that follows refuses the occupied
// path.
func TestSetupLinkPlantedAfterTheGateIsNotRemovedThrough(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	v := newSymlinkVictim(t, root)
	selected := filepath.Join(root, "repo-attacker")
	ran := setAfterSetupOwnershipGateForTest(t, func(string) {
		require.NoError(t, os.Symlink(v.path, selected))
	})

	gw, err := NewGitWorktreeFromStorage(v.repoRoot, selected, "attacker", "af/attacker", "", false, false)
	require.NoError(t, err)

	require.Error(t, gw.Setup(), "the add must refuse the link that appeared at the path")
	require.True(t, *ran, "fixture: the link must be planted after the gate")
	v.requireIntact(t)
}

// TestSetupReclaimIsAimedAtTheProvenRegistration is S3 on a positive match,
// in the darwin shape: the selected path reaches this create's own stale
// registration through a symlinked ancestor. After the gate, the ancestor is
// re-pointed so the selected spelling now resolves onto the victim. The
// removal must still act on the registration the gate proved, by git's own
// spelling of it, not on whatever the selected spelling resolves to now.
func TestSetupReclaimIsAimedAtTheProvenRegistration(t *testing.T) {
	root := testguard.CanonicalTempDir(t)
	v := newSymlinkVictim(t, root)
	own := filepath.Join(root, "repo-own")
	runGit(t, v.repoRoot, "worktree", "add", "-b", "af/own", own)
	elsewhere := testguard.CanonicalTempDir(t)
	require.NoError(t, os.Symlink(v.path, filepath.Join(elsewhere, "repo-own")))
	alias := filepath.Join(testguard.CanonicalTempDir(t), "alias")
	require.NoError(t, os.Symlink(root, alias))
	selected := filepath.Join(alias, "repo-own")
	ran := setAfterSetupOwnershipGateForTest(t, func(string) {
		require.NoError(t, os.Remove(alias))
		require.NoError(t, os.Symlink(elsewhere, alias))
	})

	gw, err := NewGitWorktreeFromStorage(v.repoRoot, selected, "own", "af/own", "", false, false)
	require.NoError(t, err)

	require.Error(t, gw.Setup(), "the add must refuse the re-pointed path")
	require.True(t, *ran, "fixture: the ancestor must be re-pointed after the gate")
	v.requireIntact(t)
}

// TestSetupReclaimsOwnStaleWorktree pins that the reclaim the gate exists to
// allow still happens through the real Setup: this create's own stale
// worktree, still registered on its branch at the selected path, is removed
// and the path re-added — directly, through a symlinked ancestor (macOS
// /var -> /private/var), and with its directory already gone, each with and
// without core.ignorecase (macOS repositories set it).
func TestSetupReclaimsOwnStaleWorktree(t *testing.T) {
	type shape struct {
		name     string
		selected func(root string) string
		prepare  func(t *testing.T, own string)
	}
	shapes := []shape{
		{name: "direct", selected: func(root string) string { return filepath.Join(root, "repo-own") }},
		{name: "symlinked ancestor", selected: func(root string) string {
			alias := filepath.Join(testguard.CanonicalTempDir(t), "alias")
			require.NoError(t, os.Symlink(root, alias))
			return filepath.Join(alias, "repo-own")
		}},
		{
			name:     "directory gone",
			selected: func(root string) string { return filepath.Join(root, "repo-own") },
			prepare:  func(t *testing.T, own string) { require.NoError(t, os.RemoveAll(own)) },
		},
	}
	for _, ignoreCase := range []bool{false, true} {
		for _, s := range shapes {
			t.Run(s.name+map[bool]string{false: "", true: " ignorecase"}[ignoreCase], func(t *testing.T) {
				sandboxHome(t)
				repoRoot := createGitRepo(t)
				runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
				if ignoreCase {
					runGit(t, repoRoot, "config", "core.ignorecase", "true")
				}
				root := testguard.CanonicalTempDir(t)
				own := filepath.Join(root, "repo-own")
				runGit(t, repoRoot, "worktree", "add", "-b", "af/own", own)
				stale := filepath.Join(own, "stale.txt")
				require.NoError(t, os.WriteFile(stale, []byte("left by a failed attempt"), 0o644))
				if s.prepare != nil {
					s.prepare(t, own)
				}
				selected := s.selected(root)

				gw, err := NewGitWorktreeFromStorage(repoRoot, selected, "own", "af/own", "", false, false)
				require.NoError(t, err)
				require.NoError(t, gw.Setup(), "this create's own stale registration must be reclaimed")

				realGit := realGitPath(t)
				assert.True(t, worktreeRegistered(t, realGit, repoRoot, selected))
				assert.Equal(t, "af/own", gitOut(t, realGit, selected, "rev-parse", "--abbrev-ref", "HEAD"))
				assert.NoFileExists(t, stale, "the reclaim replaces the stale checkout, as it always has")
			})
		}
	}
}

// TestSetupRefusesUnregisteredOccupant: on a listing miss the selected path
// must hold nothing. Whatever is there is left exactly as it was.
func TestSetupRefusesUnregisteredOccupant(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	selected := filepath.Join(testguard.CanonicalTempDir(t), "repo-occupied")
	require.NoError(t, os.Mkdir(selected, 0o755))
	occupant := filepath.Join(selected, "work.txt")
	require.NoError(t, os.WriteFile(occupant, []byte("not af's"), 0o644))

	gw, err := NewGitWorktreeFromStorage(repoRoot, selected, "occupied", "af/occupied", "", false, false)
	require.NoError(t, err)

	requireSetupRefusal(t, gw.Setup(), selected, "directory already exists")
	got, err := os.ReadFile(occupant)
	require.NoError(t, err)
	assert.Equal(t, "not af's", string(got))
	assert.False(t, branchExists(t, realGitPath(t), repoRoot, "af/occupied"),
		"the refusal comes before the create's branch is made")
}

// TestSetupAcceptsEmptyDirectory: an empty real directory at the selected
// path holds no one's content and `git worktree add` accepts it, so a create,
// or a rebuild at a recorded path that left one behind, goes ahead through
// it. Setup never removes it: the add fills it.
func TestSetupAcceptsEmptyDirectory(t *testing.T) {
	for _, how := range []string{"Setup", "RebuildFromExistingBranch"} {
		t.Run(how, func(t *testing.T) {
			sandboxHome(t)
			repoRoot := createGitRepo(t)
			runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
			selected := filepath.Join(testguard.CanonicalTempDir(t), "repo-empty")
			require.NoError(t, os.Mkdir(selected, 0o755))
			if how == "RebuildFromExistingBranch" {
				runGit(t, repoRoot, "branch", "af/empty")
			}

			gw, err := NewGitWorktreeFromStorage(repoRoot, selected, "empty", "af/empty", "", false, false)
			require.NoError(t, err)
			run := map[string]func() error{"Setup": gw.Setup, "RebuildFromExistingBranch": gw.RebuildFromExistingBranch}[how]
			require.NoError(t, run(), "an empty directory must not strand the %s", how)
			assert.True(t, worktreeRegistered(t, realGitPath(t), repoRoot, selected))
		})
	}
}

// TestSetupRefusesOccupantOtherThanAnEmptyDirectory: only an empty real
// directory passes. A file, or a symlink even onto an empty directory, is
// refused and left in place. (A non-empty directory: the test above.)
func TestSetupRefusesOccupantOtherThanAnEmptyDirectory(t *testing.T) {
	for _, occupant := range []string{"file", "symlink to an empty directory"} {
		t.Run(occupant, func(t *testing.T) {
			sandboxHome(t)
			repoRoot := createGitRepo(t)
			runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
			root := testguard.CanonicalTempDir(t)
			selected := filepath.Join(root, "repo-occupied")
			want := "file already exists"
			if occupant == "file" {
				require.NoError(t, os.WriteFile(selected, []byte("not af's"), 0o644))
			} else {
				empty := filepath.Join(root, "empty")
				require.NoError(t, os.Mkdir(empty, 0o755))
				require.NoError(t, os.Symlink(empty, selected))
				want = "symbolic link"
			}
			before, err := os.Lstat(selected)
			require.NoError(t, err)

			gw, err := NewGitWorktreeFromStorage(repoRoot, selected, "occupied", "af/occupied", "", false, false)
			require.NoError(t, err)
			requireSetupRefusal(t, gw.Setup(), selected, want)
			after, err := os.Lstat(selected)
			require.NoError(t, err, "the refused entry must be left in place")
			assert.Equal(t, before.Mode(), after.Mode())
		})
	}
}

// TestSetupRefusesUnreadableSelectedPath is S4 for EACCES and ELOOP on the
// selected path: an answer the gate cannot read refuses with the marker.
func TestSetupRefusesUnreadableSelectedPath(t *testing.T) {
	t.Run("EACCES", func(t *testing.T) {
		requireNonRoot(t)
		sandboxHome(t)
		repoRoot := createGitRepo(t)
		runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
		parent := filepath.Join(testguard.CanonicalTempDir(t), "locked")
		require.NoError(t, os.Mkdir(parent, 0o755))
		selected := filepath.Join(parent, "repo-attacker")
		lockDirectory(t, parent)

		gw, err := NewGitWorktreeFromStorage(repoRoot, selected, "attacker", "af/attacker", "", false, false)
		require.NoError(t, err)
		err = gw.Setup()
		requireSetupRefusal(t, err, selected)
		assert.ErrorIs(t, err, syscall.EACCES)
	})
	t.Run("ELOOP", func(t *testing.T) {
		sandboxHome(t)
		repoRoot := createGitRepo(t)
		runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
		selected := filepath.Join(testguard.CanonicalTempDir(t), "repo-loop")
		require.NoError(t, os.Symlink("repo-loop", selected))

		gw, err := NewGitWorktreeFromStorage(repoRoot, selected, "loop", "af/loop", "", false, false)
		require.NoError(t, err)
		requireSetupRefusal(t, gw.Setup(), selected, "symbolic link")
	})
}

// ownStaleReclaim is a repository holding a foreign victim (symlinkVictim)
// and this create's own stale registration at selected, on af/own: the state
// in which the gate authorizes `git worktree remove -f`.
type ownStaleReclaim struct {
	v        symlinkVictim
	selected string
}

func newOwnStaleReclaim(t *testing.T, root, victimRoot string) ownStaleReclaim {
	t.Helper()
	v := newSymlinkVictim(t, victimRoot)
	selected := filepath.Join(root, "repo-own")
	runGit(t, v.repoRoot, "worktree", "add", "-b", "af/own", selected)
	return ownStaleReclaim{v: v, selected: selected}
}

func (r ownStaleReclaim) setup(t *testing.T) error {
	t.Helper()
	gw, err := NewGitWorktreeFromStorage(r.v.repoRoot, r.selected, "own", "af/own", "", false, false)
	require.NoError(t, err)
	return gw.Setup()
}

// requireNotReclaimed asserts the refused reclaim removed nothing.
func (r ownStaleReclaim) requireNotReclaimed(t *testing.T) {
	t.Helper()
	assert.True(t, worktreeRegistered(t, realGitPath(t), r.v.repoRoot, r.selected),
		"a refused reclaim must not have removed the registration")
}

// TestSetupRefusesReclaimPastUnresolvableRegistration is S5 at the one
// decision it can change: about to force-remove this create's own stale
// registration, the gate refuses while another registration, or the selected
// path, cannot be resolved — git's realpath rule might select it instead. The
// error-dropping resolver the gate used to call returned a lexical guess.
func TestSetupRefusesReclaimPastUnresolvableRegistration(t *testing.T) {
	t.Run("ELOOP registration", func(t *testing.T) {
		root := testguard.CanonicalTempDir(t)
		r := newOwnStaleReclaim(t, root, root)
		require.NoError(t, os.Rename(r.v.path, r.v.path+"-moved"))
		require.NoError(t, os.Symlink(filepath.Base(r.v.path), r.v.path))

		// filepath.EvalSymlinks reports the loop with its own error rather
		// than syscall.ELOOP, so the registration it names is the assertion.
		requireSetupRefusal(t, r.setup(t), r.selected, r.v.path)
		r.requireNotReclaimed(t)
	})
	t.Run("EACCES registration", func(t *testing.T) {
		requireNonRoot(t)
		root := testguard.CanonicalTempDir(t)
		locked := filepath.Join(root, "locked")
		require.NoError(t, os.Mkdir(locked, 0o755))
		r := newOwnStaleReclaim(t, root, locked)
		lockDirectory(t, locked)

		err := r.setup(t)
		requireSetupRefusal(t, err, r.selected, r.v.path)
		assert.ErrorIs(t, err, syscall.EACCES)
		r.requireNotReclaimed(t)
	})
	t.Run("selected path", func(t *testing.T) {
		root := testguard.CanonicalTempDir(t)
		r := newOwnStaleReclaim(t, root, root)
		t.Cleanup(fsprobe.SetEvalSymlinksForTest(func(path string) (string, error) {
			if path == r.selected {
				return "", &os.PathError{Op: "lstat", Path: path, Err: syscall.EIO}
			}
			return filepath.EvalSymlinks(path)
		}))

		err := r.setup(t)
		requireSetupRefusal(t, err, r.selected)
		assert.ErrorIs(t, err, syscall.EIO)
		r.requireNotReclaimed(t)
	})
}

// TestSetupCreateProceedsPastUnresolvableRegistration: on a listing miss no
// forced removal runs, so a registration elsewhere in the repository that
// cannot be resolved — a worktree deleted out of band behind a dangling or
// looping link, a stalled mount — must not block a normal create. The `worktree
// add` that follows is git's own check against every registration.
func TestSetupCreateProceedsPastUnresolvableRegistration(t *testing.T) {
	for _, shape := range []string{"ELOOP registration", "stalled registration", "unresolvable selected path"} {
		t.Run(shape, func(t *testing.T) {
			root := testguard.CanonicalTempDir(t)
			v := newSymlinkVictim(t, root)
			selected := filepath.Join(root, "repo-new")
			switch shape {
			case "ELOOP registration":
				require.NoError(t, os.Rename(v.path, v.path+"-moved"))
				require.NoError(t, os.Symlink(filepath.Base(v.path), v.path))
			case "stalled registration":
				release := make(chan struct{})
				t.Cleanup(fsprobe.SetProbeTimeoutForTest(100 * time.Millisecond))
				t.Cleanup(fsprobe.SetEvalSymlinksForTest(func(path string) (string, error) {
					if path == v.path {
						<-release
					}
					return filepath.EvalSymlinks(path)
				}))
				t.Cleanup(func() { close(release) })
			case "unresolvable selected path":
				t.Cleanup(fsprobe.SetEvalSymlinksForTest(func(path string) (string, error) {
					if path == selected {
						return "", &os.PathError{Op: "lstat", Path: path, Err: syscall.EIO}
					}
					return filepath.EvalSymlinks(path)
				}))
			}

			gw, err := NewGitWorktreeFromStorage(v.repoRoot, selected, "new", "af/new", "", false, false)
			require.NoError(t, err)
			require.NoError(t, gw.Setup(), "a miss removes nothing, so an unresolvable registration must not block it")
			assert.True(t, worktreeRegistered(t, realGitPath(t), v.repoRoot, selected))
		})
	}
}

// requireEnvironmentalRefusal asserts a stalled check refused with the marker
// AND kept its deadline, which is what the restore loop reads as an
// environmental non-answer rather than a session defect.
func requireEnvironmentalRefusal(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrSetupRemovalOwnershipUnproven)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

// TestSetupStalledResolveKeepsDeadline is S4 for a resolution that never
// answers while a reclaim is pending, on the selected path and on another
// registration.
func TestSetupStalledResolveKeepsDeadline(t *testing.T) {
	for _, stalled := range []string{"selected path", "registration"} {
		t.Run(stalled, func(t *testing.T) {
			root := testguard.CanonicalTempDir(t)
			r := newOwnStaleReclaim(t, root, root)
			wedged := map[string]string{"selected path": r.selected, "registration": r.v.path}[stalled]
			release := make(chan struct{})
			t.Cleanup(fsprobe.SetProbeTimeoutForTest(100 * time.Millisecond))
			t.Cleanup(fsprobe.SetEvalSymlinksForTest(func(path string) (string, error) {
				if path == wedged {
					<-release
				}
				return filepath.EvalSymlinks(path)
			}))
			t.Cleanup(func() { close(release) })

			err := r.setup(t)
			requireEnvironmentalRefusal(t, err)
			assert.ErrorIs(t, err, fsprobe.ErrProbeTimedOut)
			r.requireNotReclaimed(t)
			r.v.requireIntact(t)
		})
	}
}

// TestSetupStalledLstatKeepsDeadline is S4 for the selected path's lstat.
func TestSetupStalledLstatKeepsDeadline(t *testing.T) {
	sandboxHome(t)
	repoRoot := createGitRepo(t)
	runGit(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	selected := filepath.Join(testguard.CanonicalTempDir(t), "repo-attacker")
	original := boundedLstatPath
	release := make(chan struct{})
	boundedLstatPath = func(p string) (os.FileInfo, error) {
		if p == selected {
			<-release
		}
		return original(p)
	}
	t.Cleanup(func() { boundedLstatPath = original })
	t.Cleanup(func() { close(release) })
	useRelocationIdentityTimeoutForTest(t, 50*time.Millisecond)

	gw, err := NewGitWorktreeFromStorage(repoRoot, selected, "attacker", "af/attacker", "", false, false)
	require.NoError(t, err)
	requireEnvironmentalRefusal(t, gw.Setup())
}

// TestGitPathMatchRules pins the two comparisons git's removal uses to pick a
// registration, as setupRemovalMatches reproduces them.
func TestGitPathMatchRules(t *testing.T) {
	cases := []struct {
		listed, arg string
		ignoreCase  bool
		suffix      bool
	}{
		{"/w/repo-a", "/w/repo-a", false, true},
		{"/w/repo-a", "/w/repo-A", false, false},
		{"/w/repo-a", "/w/repo-A", true, true},
		{"/w/repo-ab", "/w/repo-a", true, false},
		{"/x//w/repo-a", "/w/repo-a", false, true},
		{"/xw/repo-a", "/w/repo-a", false, false},
		// git runs under LC_ALL=C, where strcasecmp folds A-Z only.
		{"/w/r\xc3\xa9po", "/w/r\xc3\x89po", true, false},
		{"/w/repo", "", false, false},
	}
	for _, c := range cases {
		assert.Equal(t, c.suffix, gitSuffixMatches(c.listed, c.arg, c.ignoreCase),
			"listed %q, arg %q, ignorecase %v", c.listed, c.arg, c.ignoreCase)
	}
}
