package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/pathutil"
	"golang.org/x/sys/unix"
)

// retargetableHome stages the arrangement #3697 is about, and it is deliberately
// the BORING one: an AGENT_FACTORY_HOME that is itself a symlink, holding a
// perfectly ordinary regular config.toml with no link anywhere near it.
//
// That is what makes this a separate defect from #3688. resolveWriteTarget is
// asked about a path whose last component is not a link, so it hands back that
// path unchanged and there is nothing for the file-level pin to pin. Every
// path-based syscall in the operation then resolves the home link afresh —
// including the ones that create the temp file and rename it into place.
func retargetableHome(t *testing.T) (link, home, first, second string) {
	t.Helper()
	root := t.TempDir()
	first = filepath.Join(root, "A")
	second = filepath.Join(root, "B")
	require.NoError(t, os.Mkdir(first, 0o755))
	require.NoError(t, os.Mkdir(second, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(first, TomlConfigFileName), []byte("schema_version = 1\n# A\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(second, TomlConfigFileName), []byte("schema_version = 1\n# B\n"), 0644))
	home = filepath.Join(root, "af-home")
	require.NoError(t, os.Symlink(first, home))
	link = filepath.Join(home, TomlConfigFileName)

	// The premise, asserted rather than assumed: nothing here looks like a
	// symlink to the resolver, so the #3688 pin has no work to do.
	resolved, err := resolveWriteTarget(link)
	require.NoError(t, err)
	require.Equal(t, link, resolved,
		"premise: config.toml is a regular file, so resolveWriteTarget returns the path unchanged")
	return link, home, first, second
}

// retargetHome repoints the home link the way `stow`, `chezmoi`, a branch
// switch in a dotfiles repo, or an operator moving a mount does.
func retargetHome(t *testing.T, home, to string) {
	t.Helper()
	require.NoError(t, os.Remove(home))
	require.NoError(t, os.Symlink(to, home))
}

func entryNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names
}

func readString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

// TestFollowedLockPinsTheDirectoryItLocked is #3697: the same lost update as
// #3688, reached through the parent directory instead of through the file.
//
// The lock resolves the path once and the write resolves it again, so a home
// link repointed in between leaves two af processes rewriting one config while
// each holds a .lock in a different directory. #3696's pin cannot see it — at
// acquisition there was no symlink to pin, and its confirm compares two
// spellings of a path that never changed.
func TestFollowedLockPinsTheDirectoryItLocked(t *testing.T) {
	t.Run("a retarget before the write does not write the unlocked directory", func(t *testing.T) {
		link, home, first, second := retargetableHome(t)

		err := withFollowedFileLock(link, func(target lockedTarget) error {
			retargetHome(t, home, second)
			return target.write([]byte("schema_version = 1\nbranch_prefix = 'wrote/'\n"), 0644)
		})

		require.Error(t, err, "af must not write while the path it was given reaches a directory it holds no lock in")
		assert.Contains(t, err.Error(), pathutil.ResolveForCompare(first), "the refusal names the directory the lock covers")
		assert.Contains(t, err.Error(), pathutil.ResolveForCompare(second), "and the directory the path now reaches")

		assert.NotContains(t, readString(t, filepath.Join(second, TomlConfigFileName)), "wrote/",
			"the write must never land in the directory the home link moved to — nothing holds a lock there")
		assert.NotContains(t, readString(t, filepath.Join(first, TomlConfigFileName)), "wrote/",
			"and a refused write leaves the locked directory alone too")
		assert.FileExists(t, filepath.Join(first, TomlConfigFileName+".lock"),
			"the lock was taken in the directory the home link named at acquisition")
		assert.NoFileExists(t, filepath.Join(second, TomlConfigFileName+".lock"),
			"and nowhere else")
	})

	t.Run("a retarget in the window confirm cannot close still lands in the locked directory", func(t *testing.T) {
		// This one is the difference between pinning the directory and merely
		// checking it. The retarget happens AFTER confirm has passed, in the
		// microseconds before the bytes move — the check-then-act window no
		// sequence of stat calls can close. A path-based stage-and-rename
		// re-resolves the home link there and drops the write into a directory
		// holding somebody else's .lock; an openat/renameat pair against a
		// directory fd cannot be redirected at all.
		link, home, first, second := retargetableHome(t)

		followedWriteRaceHookForTest = func() { retargetHome(t, home, second) }
		t.Cleanup(func() { followedWriteRaceHookForTest = nil })

		require.NoError(t, withFollowedFileLock(link, func(target lockedTarget) error {
			return target.write([]byte("schema_version = 1\nbranch_prefix = 'pinned/'\n"), 0644)
		}))

		assert.Contains(t, readString(t, filepath.Join(first, TomlConfigFileName)), "pinned/",
			"the bytes belong in the directory the lock was taken in")
		assert.NotContains(t, readString(t, filepath.Join(second, TomlConfigFileName)), "pinned/",
			"and must not follow a link that moved after the last thing anyone could check")
	})

	t.Run("a directory replaced under the same name is a move too", func(t *testing.T) {
		// stow -D && stow, or a dotfiles checkout, does not repoint the link:
		// it removes the directory and makes a new one under the same name. The
		// path spells identically before and after, which is why the identity
		// this refuses on is dev/inode rather than a resolved string.
		link, _, first, _ := retargetableHome(t)

		err := withFollowedFileLock(link, func(target lockedTarget) error {
			require.NoError(t, os.RemoveAll(first))
			require.NoError(t, os.Mkdir(first, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(first, TomlConfigFileName), []byte("schema_version = 1\n"), 0644))
			return target.write([]byte("schema_version = 1\nbranch_prefix = 'wrote/'\n"), 0644)
		})

		require.Error(t, err, "a lock held on an unlinked directory excludes nobody, and must not be written under")
		assert.NotContains(t, readString(t, filepath.Join(first, TomlConfigFileName)), "wrote/",
			"the replacement directory is not the one this operation locked")
	})

	t.Run("two holders through a retargeted parent link cannot both proceed", func(t *testing.T) {
		link, home, _, second := retargetableHome(t)

		held := make(chan struct{})
		release := make(chan struct{})
		firstDone := make(chan error, 1)
		go func() {
			firstDone <- withFollowedFileLock(link, func(target lockedTarget) error {
				close(held)
				<-release
				return target.write([]byte("schema_version = 1\nbranch_prefix = 'first/'\n"), 0644)
			})
		}()
		<-held

		// The home link moves while the first holder is inside its critical
		// section. A peer af now reaches a different directory and takes THAT
		// directory's .lock — a different lock file — so it gets all the way in.
		// Nothing here can stop that; what must not happen is both of them
		// rewriting one config.
		retargetHome(t, home, second)
		require.NoError(t, withFollowedFileLock(link, func(target lockedTarget) error {
			return target.write([]byte("schema_version = 1\nbranch_prefix = 'second/'\n"), 0644)
		}), "the peer holds the lock in the directory it reached, and is entitled to write there")

		close(release)
		// assert, not require: the lost update below is the claim, and stopping
		// here would hide it in exactly the run where it happened.
		assert.Error(t, <-firstDone,
			"the holder whose directory no longer answers to that path must refuse rather than write past a peer")

		got := readString(t, filepath.Join(second, TomlConfigFileName))
		assert.Contains(t, got, "second/", "the peer's write is the one that landed")
		assert.NotContains(t, got, "first/",
			"two processes holding two different .lock files must not both rewrite one config — "+
				"that is the lost update this pinning exists to prevent")
	})
}

// TestFollowedLockLeavesTheOrdinaryArrangementsAlone is the other half of the
// decision on #3697, and the reason the directory is pinned by an OPEN FD
// rather than by resolving its path.
//
// Resolving the path string would have moved the .lock — into the dotfiles
// directory for a linked home, and past the AF-home hardening, which
// secureAFHomeForPath applies only to a path at or inside the home. An fd does
// not: openat(dirfd, "config.toml.lock") reaches the inode the kernel was
// already reaching when it resolved the same name through the link. So nobody's
// lock file moves, and that has to stay true.
func TestFollowedLockLeavesTheOrdinaryArrangementsAlone(t *testing.T) {
	t.Run("no links at all: same file, same mode, same lock, nothing extra", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, TomlConfigFileName)
		require.NoError(t, os.WriteFile(path, []byte("schema_version = 1\n"), 0644))

		require.NoError(t, withFollowedFileLock(path, func(target lockedTarget) error {
			assert.Equal(t, path, target.file, "an ordinary path is its own target")
			return target.write([]byte("schema_version = 1\nbranch_prefix = 'plain/'\n"), 0644)
		}))

		assert.Contains(t, readString(t, path), "plain/")
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0644), info.Mode().Perm())
		assert.Equal(t, []string{TomlConfigFileName, TomlConfigFileName + ".lock"}, entryNames(t, dir),
			"the lock sits beside the config exactly where it always has, and no temp file survives")
	})

	t.Run("a symlinked home keeps its lock where the kernel already put it", func(t *testing.T) {
		link, home, first, second := retargetableHome(t)

		require.NoError(t, withFollowedFileLock(link, func(target lockedTarget) error {
			return target.write([]byte("schema_version = 1\nbranch_prefix = 'linked/'\n"), 0644)
		}))

		assert.Contains(t, readString(t, filepath.Join(first, TomlConfigFileName)), "linked/")
		assert.Equal(t, []string{TomlConfigFileName, TomlConfigFileName + ".lock"}, entryNames(t, first),
			"a linked AF home gets its lock in the directory the link resolves to — which is where it "+
				"already was, because the kernel resolved that path at open time long before #3697")
		assert.Equal(t, []string{TomlConfigFileName}, entryNames(t, second),
			"and nothing appears anywhere else")

		info, err := os.Lstat(home)
		require.NoError(t, err)
		assert.NotZero(t, info.Mode()&os.ModeSymlink, "the home link survives as a link")
	})
}

// TestFollowedLockReadsThroughThePinnedDirectory is the read half of #3697,
// found by review on the first cut of this branch.
//
// Pinning the lock and the write is not enough on its own. A body still reached
// its bytes by path, and under a symlinked home that path is the unresolved
// alias — so a link moved away and moved BACK inside one operation feeds the
// read-modify-write another directory's content and lands the result on the
// locked file, with the confirm on either side of it seeing nothing wrong.
func TestFollowedLockReadsThroughThePinnedDirectory(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")

	t.Run("read answers the locked directory, not the one the path reaches now", func(t *testing.T) {
		link, home, first, second := retargetableHome(t)
		require.NoError(t, os.WriteFile(filepath.Join(first, TomlConfigFileName), []byte("schema_version = 1\nbranch_prefix = 'from-A/'\n"), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(second, TomlConfigFileName), []byte("schema_version = 1\nbranch_prefix = 'from-B/'\n"), 0644))

		require.NoError(t, withFollowedFileLock(link, func(target lockedTarget) error {
			// Away…
			retargetHome(t, home, second)
			data, err := target.read()
			require.NoError(t, err)
			assert.Contains(t, string(data), "from-A/",
				"the read must come from the directory this lock covers")
			assert.NotContains(t, string(data), "from-B/",
				"a link that moved must not be able to feed the body another directory's bytes")
			// …and back, so every confirm still passes and nothing else notices.
			retargetHome(t, home, first)
			return nil
		}))
	})

	t.Run("loadConfigLocked reads the locked directory too", func(t *testing.T) {
		// The method is only worth having if the bodies use it. This drives a
		// real call site rather than the helper.
		link, home, first, second := retargetableHome(t)
		require.NoError(t, os.WriteFile(filepath.Join(first, TomlConfigFileName), []byte("schema_version = 1\nbranch_prefix = 'from-A/'\n"), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(second, TomlConfigFileName), []byte("schema_version = 1\nbranch_prefix = 'from-B/'\n"), 0644))

		require.NoError(t, withFollowedFileLock(link, func(target lockedTarget) error {
			retargetHome(t, home, second)
			cfg, err := loadConfigLocked(target)
			require.NoError(t, err)
			assert.Equal(t, "from-A/", cfg.BranchPrefix,
				"the config read under the lock is the one in the locked directory")
			retargetHome(t, home, first)
			return nil
		}))
	})
}

// TestFollowedLockReadsSiblingThroughThePinnedDirectory is the conversion's
// read-half pin, the sibling analog of TestFollowedLockReadsThroughThePinnedDirectory
// for the locked file itself. convertJSONToTOML reads the legacy config.json BESIDE
// the config.toml it locks, so a path-based read re-resolves the home link at open
// time — and a home moved away and back inside one operation could feed the
// conversion another directory's config.json and land the result on the locked
// file, the read half of #3697. readSibling opens through the fd this lock holds,
// which a retarget cannot redirect.
func TestFollowedLockReadsSiblingThroughThePinnedDirectory(t *testing.T) {
	link, home, first, second := retargetableHome(t)
	// retargetableHome seeds config.toml in both directories; give each a
	// config.json sibling with distinguishable contents.
	require.NoError(t, os.WriteFile(filepath.Join(first, ConfigFileName), []byte(`{"default_program":"from-A"}`), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(second, ConfigFileName), []byte(`{"default_program":"from-B"}`), 0644))
	jsonLink := filepath.Join(home, ConfigFileName)

	require.NoError(t, withFollowedFileLock(link, func(target lockedTarget) error {
		// Away: the home link now names B while the lock still covers A.
		retargetHome(t, home, second)
		data, err := target.readSibling(jsonLink)
		require.NoError(t, err)
		assert.Contains(t, string(data), "from-A",
			"the sibling read must come from the directory this lock covers")
		assert.NotContains(t, string(data), "from-B",
			"a moved link must not be able to feed the body another directory's config.json")
		// Back, so the fd is left pointing where the link names it again.
		retargetHome(t, home, first)
		return nil
	}))
}

// TestFollowedLockRenamesSiblingInsideThePinnedDirectory is the conversion's
// rename-half pin, the sibling analog of TestFollowedLockPinsTheDirectoryItLocked
// for the locked-file write. convertJSONToTOML moves the legacy config.json to
// its .bak slot, and a path-based os.Rename resolved both ends through the home
// link — so a home repointed after the config.toml write could land the move in
// the retargeted directory, renaming its active config.json aside with no
// config.toml to replace it. renameSibling renames within the fd this lock holds,
// which cannot be redirected — the move lands in the locked directory whatever
// the link does.
func TestFollowedLockRenamesSiblingInsideThePinnedDirectory(t *testing.T) {
	link, home, first, second := retargetableHome(t)
	require.NoError(t, os.WriteFile(filepath.Join(first, ConfigFileName), []byte(`{"default_program":"from-A"}`), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(second, ConfigFileName), []byte(`{"default_program":"from-B"}`), 0644))
	// A pre-existing .bak in the retargeted directory must survive: the move must
	// not follow the link there and clobber it.
	require.NoError(t, os.WriteFile(filepath.Join(second, ConfigFileName+".bak"), []byte("do not lose me\n"), 0644))
	jsonLink := filepath.Join(home, ConfigFileName)
	bakLink := jsonLink + ".bak"

	require.NoError(t, withFollowedFileLock(link, func(target lockedTarget) error {
		// The link has moved away by the time the rename runs — the exact window a
		// path-based os.Rename used to follow into the retargeted directory.
		retargetHome(t, home, second)
		return target.renameSibling(jsonLink, bakLink)
	}))

	// The move landed in the locked directory: A's config.json is gone, its .bak
	// holds A's content.
	assert.NoFileExists(t, filepath.Join(first, ConfigFileName),
		"the locked directory's config.json was renamed — the move went through the pinned fd")
	assert.Contains(t, readString(t, filepath.Join(first, ConfigFileName+".bak")), "from-A",
		"the .bak beside the locked file holds the locked directory's config.json content")
	// Nothing of the move reached the retargeted directory: B's active config.json
	// and its precious .bak survive verbatim, and no config.json.bak of ours was
	// created there.
	assert.Equal(t, `{"default_program":"from-B"}`, readString(t, filepath.Join(second, ConfigFileName)),
		"B's active config.json must survive untouched — the move never followed the link there")
	assert.Equal(t, "do not lose me\n", readString(t, filepath.Join(second, ConfigFileName+".bak")),
		"B's pre-existing .bak must survive — the move never wrote into the retargeted directory")
	assert.Equal(t, []string{ConfigFileName, ConfigFileName + ".bak", TomlConfigFileName}, entryNames(t, second),
		"nothing of the conversion's move-aside was left in the retargeted directory")
}

// TestMigrationBackupLandsInTheLockedDirectory is the third half of the same
// principle, also from review: `af config migrate` writes a .bak beside the
// config, and that write was still path-based.
//
// A retarget in the window between the confirm and the backup write sent the
// copy into an unlocked directory, where it overwrote an existing .bak; the
// config write then refused and the cleanup deleted that one. The user lost a
// backup they had, to an operation whose error says nothing was written.
func TestMigrationBackupLandsInTheLockedDirectory(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	link, home, first, second := retargetableHome(t)
	require.NoError(t, os.WriteFile(filepath.Join(first, TomlConfigFileName),
		[]byte("schema_version = 1\nlisten_addr = '0.0.0.0:8443'\n"), 0644))

	// The backup B already holds, and the only copy of it.
	precious := filepath.Join(second, TomlConfigFileName+".bak")
	require.NoError(t, os.WriteFile(precious, []byte("schema_version = 1\n# do not lose me\n"), 0644))

	migrateBackupRaceHookForTest = func() { retargetHome(t, home, second) }
	t.Cleanup(func() { migrateBackupRaceHookForTest = nil })

	err := withFollowedFileLock(link, func(target lockedTarget) error {
		_, mErr := migrateConfigFile(target)
		return mErr
	})

	require.Error(t, err, "the guarded config write must refuse once the directory has moved")
	after, readErr := os.ReadFile(precious)
	require.NoError(t, readErr, "the backup B already held is gone: a path-based backup write followed the "+
		"moved link, landed on top of it, and the cleanup for our own failed write then deleted it")
	assert.Equal(t, "schema_version = 1\n# do not lose me\n", string(after),
		"a backup in a directory this operation never locked must survive untouched")
	assert.Equal(t, []string{TomlConfigFileName, TomlConfigFileName + ".bak"}, entryNames(t, second),
		"and nothing of ours is left behind there either")
	assert.Equal(t, []string{TomlConfigFileName, TomlConfigFileName + ".lock"}, entryNames(t, first),
		"the refusal says nothing was written, so our own backup is taken back out of the locked directory")
}

// TestFollowedLockDoesNotRequireAReadableConfigDirectory is the compatibility
// half of the fd pin, and the one arrangement it could plausibly have broken.
//
// A path-based writer created its temp file, its lock and its rename with
// write+execute on the directory alone; opening that directory O_RDONLY needs
// read as well. A config directory deliberately kept unreadable — mode 0300 —
// would have gone from working to failing every global config write.
func TestFollowedLockDoesNotRequireAReadableConfigDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks, so the premise cannot be staged")
	}
	dir := filepath.Join(t.TempDir(), "unreadable")
	require.NoError(t, os.Mkdir(dir, 0o755))
	path := filepath.Join(dir, TomlConfigFileName)
	require.NoError(t, os.WriteFile(path, []byte("schema_version = 1\n"), 0644))
	require.NoError(t, os.Chmod(dir, 0o300))
	// Registered after t.TempDir()'s own cleanup, so it runs BEFORE it (LIFO)
	// and the temp directory can still be removed.
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	// Premise: the ordinary directory open really is refused here. Without this
	// the test passes for the wrong reason on a filesystem or platform that
	// does not enforce it.
	if fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0); err == nil {
		_ = unix.Close(fd)
		t.Skip("this filesystem allows O_RDONLY on a 0300 directory, so there is nothing to fall back from")
	}
	if dirSearchOnlyFlag == 0 {
		// No execute-only directory open here (darwin: POSIX reserves O_SEARCH
		// and it is not defined). The decision on the record is that this
		// refuses rather than dropping back to an unpinned lock and write, so
		// assert the refusal and that it names the way out — an error that
		// leaves the user guessing which permission to add would make the
		// decision indefensible.
		err := withFollowedFileLock(path, func(lockedTarget) error {
			return fmt.Errorf("the body must not run: the directory could not be pinned")
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), dir, "the refusal names the directory")
		assert.Contains(t, err.Error(), "chmod u+r", "and the permission to add")
		return
	}

	require.NoError(t, withFollowedFileLock(path, func(target lockedTarget) error {
		return target.write([]byte("schema_version = 1\nbranch_prefix = 'unreadable/'\n"), 0644)
	}), "a write-and-search-only config directory worked before the pin and must keep working")

	// Read it back through a handle of our own; the directory still cannot be listed.
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(got), "unreadable/")
}

// retargetablePersonalHome stages the #8247 delete hazard under a symlinked AF
// home: a per-project personal config that holds only removed keys (so migrate's
// delete branch fires), under a home link a stow/chezmoi run can repoint in the
// confirm-to-delete window the pinned delete must survive.
//
// Both real homes carry a config.toml for the same project id under their own
// registry: the doomed [root_agent]-only file in the first, and an active
// personal config in the second — the file a path-based os.Remove would unlink
// instead of ours after a retarget. It returns the config link (the path
// through the home symlink migrate is given), the home link, and the two real
// home directories.
func retargetablePersonalHome(t *testing.T, projectID, doomedBody string) (configLink, home, first, second string) {
	t.Helper()
	root := t.TempDir()
	first = filepath.Join(root, "A")
	second = filepath.Join(root, "B")
	for _, dir := range []string{first, second} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ProjectRegistryDirName, projectID), 0o755))
	}
	require.NoError(t, os.WriteFile(
		filepath.Join(first, ProjectRegistryDirName, projectID, TomlConfigFileName),
		[]byte(doomedBody), 0o644))
	require.NoError(t, os.WriteFile(
		filepath.Join(second, ProjectRegistryDirName, projectID, TomlConfigFileName),
		[]byte("[other]\nx = 1\n"), 0o644))
	home = filepath.Join(root, "af-home")
	require.NoError(t, os.Symlink(first, home))
	configLink = filepath.Join(home, ProjectRegistryDirName, projectID, TomlConfigFileName)
	// The premise, asserted rather than assumed: config.toml is a regular file,
	// so resolveWriteTarget returns the path unchanged and the #3688 file-level
	// pin has nothing to pin — only the directory pin can catch a move.
	resolved, err := resolveWriteTarget(configLink)
	require.NoError(t, err)
	require.Equal(t, configLink, resolved,
		"premise: config.toml is a regular file, so resolveWriteTarget returns the path unchanged")
	return configLink, home, first, second
}

// retargetablePersonalSymlink is the symlinked-config variant of the same
// hazard: the per-project config.toml is itself a symlink into a dotfiles
// directory, so the lock's dirFD pins the TARGET's directory (dotfiles) while
// the link the delete removes lives in the project registry. A path-based
// os.Remove(locked.link) after a home repoint would resolve through the moved
// home and unlink the OTHER home's config; removeLink through linkDirFD cannot.
func retargetablePersonalSymlink(t *testing.T, projectID, doomedBody string) (configLink, home, first, second, target string) {
	t.Helper()
	root := t.TempDir()
	first = filepath.Join(root, "A")
	second = filepath.Join(root, "B")
	dotfiles := filepath.Join(root, "dotfiles")
	for _, dir := range []string{first, second} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ProjectRegistryDirName, projectID), 0o755))
	}
	target = filepath.Join(dotfiles, "profile.toml")
	require.NoError(t, os.MkdirAll(dotfiles, 0o755))
	require.NoError(t, os.WriteFile(target, []byte(doomedBody), 0o644))
	// The other home's active config — a regular file a path-based delete would
	// unlink after a retarget.
	require.NoError(t, os.WriteFile(
		filepath.Join(second, ProjectRegistryDirName, projectID, TomlConfigFileName),
		[]byte("[other]\nx = 1\n"), 0o644))
	home = filepath.Join(root, "af-home")
	require.NoError(t, os.Symlink(first, home))
	configLink = filepath.Join(home, ProjectRegistryDirName, projectID, TomlConfigFileName)
	require.NoError(t, os.Symlink(target, filepath.Join(first, ProjectRegistryDirName, projectID, TomlConfigFileName)))
	return configLink, home, first, second, target
}

// TestMigratePersonalConfigDeleteIsPinnedAgainstARepointedHome is the #8247 fix:
// the emptied personal config's delete goes through the pinned link directory fd,
// so a home symlink repointed in the confirm-to-delete window the confirm guard
// cannot close cannot redirect the unlink into another home's active config the
// way the path-based os.Remove this replaced did.
//
// Every other window in this machinery has a race hook; this one had none, which
// is why it could not be tested. migrateDeleteRaceHookForTest drives the window
// between the final confirm and the delete.
func TestMigratePersonalConfigDeleteIsPinnedAgainstARepointedHome(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	const projectID = "prj_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const doomed = "[root_agent]\nenabled = true\n"

	t.Run("a regular file under a repointed home deletes the locked file, not the retarget", func(t *testing.T) {
		configLink, home, first, second := retargetablePersonalHome(t, projectID, doomed)

		migrateDeleteRaceHookForTest = func() { retargetHome(t, home, second) }
		t.Cleanup(func() { migrateDeleteRaceHookForTest = nil })

		target, release, err := pinFollowedTarget(configLink)
		require.NoError(t, err)
		t.Cleanup(release)

		result, err := migrateConfigFileWithPolicy(target, migrateDocPersonal)
		require.NoError(t, err)
		require.True(t, result.DeletedFile)
		assert.Empty(t, result.RemovedLinkTarget, "a regular file is not a link, even after a retarget")

		// The pinned delete removed the FIRST home's config — the one the lock
		// covers — and left the retargeted home's active config alone. The
		// path-based os.Remove this replaced resolved <home> through `second`
		// and would have deleted THAT config while `first`'s survived.
		assertRegularFileGone(t, filepath.Join(first, ProjectRegistryDirName, projectID, TomlConfigFileName),
			"the locked home's emptied personal config must be deleted through the pinned fd")
		assert.FileExists(t, filepath.Join(second, ProjectRegistryDirName, projectID, TomlConfigFileName),
			"another home's active personal config must survive — the path-based delete this replaced would have unlinked it")
		assert.Equal(t, "[other]\nx = 1\n",
			readString(t, filepath.Join(second, ProjectRegistryDirName, projectID, TomlConfigFileName)),
			"and it must be byte-identical, not emptied or rewritten")

		// The backup landed beside the link in the LOCKED directory, never in
		// the retarget. A path-based backup write would have resolved the home
		// through `second` and clobbered a file there.
		assert.FileExists(t, filepath.Join(first, ProjectRegistryDirName, projectID, TomlConfigFileName+".bak"),
			"the delete-branch backup lands in the locked directory")
		assert.NoFileExists(t, filepath.Join(second, ProjectRegistryDirName, projectID, TomlConfigFileName+".bak"),
			"and nothing of the backup reached the retargeted home")
		assert.Contains(t,
			readString(t, filepath.Join(first, ProjectRegistryDirName, projectID, TomlConfigFileName+".bak")),
			"root_agent", "the backup holds the pre-migration bytes")
	})

	t.Run("a symlinked config under a repointed home deletes the link, not the retarget", func(t *testing.T) {
		configLink, home, first, second, target := retargetablePersonalSymlink(t, projectID, doomed)
		targetBody := readString(t, target)

		migrateDeleteRaceHookForTest = func() { retargetHome(t, home, second) }
		t.Cleanup(func() { migrateDeleteRaceHookForTest = nil })

		target2, release, err := pinFollowedTarget(configLink)
		require.NoError(t, err)
		t.Cleanup(release)

		result, err := migrateConfigFileWithPolicy(target2, migrateDocPersonal)
		require.NoError(t, err)
		require.True(t, result.DeletedFile)

		// linkWasSymlink comes from the PIN (locked.file != locked.link), not a
		// post-confirm Lstat that would stats `second`'s regular config and
		// report false. The RemovedLinkTarget and the lock-file cleanup both
		// depend on this classification.
		require.NotEmpty(t, result.RemovedLinkTarget,
			"linkWasSymlink is the acquisition's pinned classification, not a post-confirm Lstat of the (now retargeted) path")
		wantTarget, err := filepath.EvalSymlinks(target)
		require.NoError(t, err)
		gotTarget, err := filepath.EvalSymlinks(result.RemovedLinkTarget)
		require.NoError(t, err)
		assert.Equal(t, wantTarget, gotTarget, "RemovedLinkTarget names the symlink's pinned target")

		// The LINK was unlinked from the locked directory (first's registry),
		// not the retarget's. os.Remove would have resolved <home> through
		// `second` and deleted THAT config.toml (a regular file).
		assertRegularFileGone(t, filepath.Join(first, ProjectRegistryDirName, projectID, TomlConfigFileName),
			"the locked home's config.toml link must be removed through the pinned fd")
		assert.FileExists(t, filepath.Join(second, ProjectRegistryDirName, projectID, TomlConfigFileName),
			"another home's active personal config must survive the pinned link delete")
		// The link's target — the dotfiles file the link pointed at — keeps
		// every byte: migrate deletes the link, never the target it points at.
		assert.Equal(t, targetBody, readString(t, target),
			"the symlink's target is untouched")
		// The backup sits beside the link in the locked registry directory.
		assert.FileExists(t, filepath.Join(first, ProjectRegistryDirName, projectID, TomlConfigFileName+".bak"),
			"the delete-branch backup lands beside the link in the locked directory")
		assert.NoFileExists(t, filepath.Join(second, ProjectRegistryDirName, projectID, TomlConfigFileName+".bak"),
			"and nothing reached the retargeted home")
	})
}

// TestMigratePersonalConfigDeleteBackupLandsInTheLockedDirectory is the
// delete-branch backup's counterpart to TestMigrationBackupLandsInTheLockedDirectory
// for the rewrite path: the .bak is written through the pinned link directory,
// so a home repointed between the confirm and the backup write cannot land the
// copy beside another home's config — where the cleanup for a refused delete
// would then take it out.
func TestMigratePersonalConfigDeleteBackupLandsInTheLockedDirectory(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	const projectID = "prj_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const doomed = "[root_agent]\nenabled = true\n"
	configLink, home, first, second := retargetablePersonalHome(t, projectID, doomed)

	// The backup the retargeted home already holds — the only copy of it.
	precious := filepath.Join(second, ProjectRegistryDirName, projectID, TomlConfigFileName+".bak")
	require.NoError(t, os.WriteFile(precious, []byte("# do not lose me\n"), 0o644))

	migrateBackupRaceHookForTest = func() { retargetHome(t, home, second) }
	t.Cleanup(func() { migrateBackupRaceHookForTest = nil })

	err := withFollowedFileLock(configLink, func(locked lockedTarget) error {
		_, mErr := migrateConfigFileWithPolicy(locked, migrateDocPersonal)
		return mErr
	})

	require.Error(t, err, "the confirm after the retarget must refuse the delete — the home no longer names the locked directory")
	// The retargeted home's precious backup survived: a path-based backup write
	// would have resolved the home through `second`, landed on top of it, and the
	// cleanup for the refused delete would have deleted it.
	assert.Equal(t, "# do not lose me\n", readString(t, precious),
		"a backup in a directory this operation never locked must survive untouched")
	assert.Equal(t, []string{TomlConfigFileName, TomlConfigFileName + ".bak"}, entryNames(t, filepath.Join(second, ProjectRegistryDirName, projectID)),
		"and nothing of ours is left behind there either")
	// The refusal takes our own backup back out of the locked directory; the
	// original config and the lock this acquisition created are all that remain.
	assert.Equal(t, []string{TomlConfigFileName, TomlConfigFileName + ".lock"}, entryNames(t, filepath.Join(first, ProjectRegistryDirName, projectID)),
		"the refusal says nothing was written, so our own backup is taken back out of the locked directory")
}

func assertRegularFileGone(t *testing.T, path, msg string) {
	t.Helper()
	_, err := os.Lstat(path)
	assert.True(t, os.IsNotExist(err), "%s: %v", msg, err)
}

// TestMigratePersonalConfigDeleteRefusesAMismatchedLinkDir is the #8247 review
// finding: if the home link moves A→B in the window between pinning dirFD (the
// target's directory) and pinning linkDirFD (the link's), and returns to A
// before confirm runs, linkDirFD stays pinned to B while every other pin and
// confirm reports A. The delete would then back A's bytes into B and unlink B's
// config — silently combining directories from different homes. confirmLinkDir
// extends the identity confirmation to the link directory so this acquisition is
// refused loudly instead.
func TestMigratePersonalConfigDeleteRefusesAMismatchedLinkDir(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	const projectID = "prj_ccccccccccccccccccccccccccccc"
	const doomed = "[root_agent]\nenabled = true\n"
	configLink, home, first, second, target := retargetablePersonalSymlink(t, projectID, doomed)

	// Repoint the home A→B between the dirFD and linkDirFD opens, so linkDirFD
	// pins B's registry while dirFD pins the dotfiles target.
	pinLinkDirRaceHookForTest = func() { retargetHome(t, home, second) }
	t.Cleanup(func() { pinLinkDirRaceHookForTest = nil })

	locked, release, err := pinFollowedTarget(configLink)
	require.NoError(t, err)
	t.Cleanup(release)

	// Return the home to A: every confirm that does not cover the link directory
	// passes, which is exactly the trap confirmLinkDir exists to spring.
	retargetHome(t, home, first)

	_, err = migrateConfigFileWithPolicy(locked, migrateDocPersonal)
	require.Error(t, err, "the link directory af pinned (B) differs from the one the home now names (A); the delete must be refused rather than combine two homes")
	assert.Contains(t, err.Error(), "different directory",
		"the refusal names the link-directory mismatch confirmLinkDir catches")

	// B's active config survived: a delete that combined linkDirFD=B with
	// dirFD=A would have unlinked it and backed A's bytes into it.
	assert.FileExists(t, filepath.Join(second, ProjectRegistryDirName, projectID, TomlConfigFileName),
		"another home's active personal config must survive a mismatched linkDirFD")
	assert.Equal(t, "[other]\nx = 1\n",
		readString(t, filepath.Join(second, ProjectRegistryDirName, projectID, TomlConfigFileName)),
		"and byte-identical, not overwritten or emptied by the doomed config's backup")
	// A's link survived: the unlink never ran once the link directory check failed.
	assert.FileExists(t, filepath.Join(first, ProjectRegistryDirName, projectID, TomlConfigFileName),
		"the locked home's config link must survive a refused delete")
	// The symlink's target is untouched (migrate deletes the link, never it — and here neither ran).
	assert.Equal(t, doomed, readString(t, target),
		"the symlink's target is untouched")
	// No backup reached B, and nothing was written there at all.
	assert.NoFileExists(t, filepath.Join(second, ProjectRegistryDirName, projectID, TomlConfigFileName+".bak"),
		"no backup reached the mismatched link directory")
}

// TestMigratePersonalConfigDeleteTakebackCannotFollowAMovedHome is the refused
// delete's take-back half of the pinned delete: the repoint lands between the
// backup write and the confirm — after the locked home's registry already
// holds the new .bak. The path-based os.Remove(backupPath) this replaced
// resolved the moved home and unlinked whatever then sat at that name — here,
// the OTHER home's only backup, deleted by an operation whose error says
// nothing was written. The take-back lands through the pinned link directory,
// in the directory the backup was actually written into.
func TestMigratePersonalConfigDeleteTakebackCannotFollowAMovedHome(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	const projectID = "prj_dddddddddddddddddddddddddddddddd"
	const doomed = "[root_agent]\nenabled = true\n"
	configLink, home, first, second := retargetablePersonalHome(t, projectID, doomed)

	// The backup the retargeted home already holds — the file a path-based
	// take-back removes once the home link no longer names first's registry.
	precious := filepath.Join(second, ProjectRegistryDirName, projectID, TomlConfigFileName+".bak")
	require.NoError(t, os.WriteFile(precious, []byte("# do not lose me\n"), 0o644))

	// The repoint lands between the delete branch's backup write and its
	// confirm — the window migrateWriteRaceHookForTest exists to drive.
	migrateWriteRaceHookForTest = func() { retargetHome(t, home, second) }
	t.Cleanup(func() { migrateWriteRaceHookForTest = nil })

	err := withFollowedFileLock(configLink, func(locked lockedTarget) error {
		_, mErr := migrateConfigFileWithPolicy(locked, migrateDocPersonal)
		return mErr
	})
	require.Error(t, err, "the confirm after the retarget must refuse the delete — the home no longer names the locked directory")

	assert.Equal(t, "# do not lose me\n", readString(t, precious),
		"a backup in a home this operation never locked must survive — the take-back lands through the pinned directory")
	// The locked home keeps its config and the lock this acquisition created;
	// our own backup was taken back out of the directory it was written into.
	assert.Equal(t, []string{TomlConfigFileName, TomlConfigFileName + ".lock"},
		entryNames(t, filepath.Join(first, ProjectRegistryDirName, projectID)),
		"a refusal that says nothing was written takes its own backup back out of the locked directory")
	assert.Equal(t, []string{TomlConfigFileName, TomlConfigFileName + ".bak"},
		entryNames(t, filepath.Join(second, ProjectRegistryDirName, projectID)),
		"and nothing of the delete reached the retargeted home")
}

// TestMigratePersonalConfigDeleteLinkOnlyTakesBackItsLock drives the repointed-
// home delete for a symlinked config through withFollowedFileLock, the layer
// the pinFollowedTarget callers above bypass — so the .lock the followed lock
// creates beside the symlink's TARGET is really there to be taken back. A
// delete that removes only the link must leave the target's directory as it
// found it: <target>.lock was created for a write that never came, and the
// link-only path takes it back out (#8247), while the registry keeps nothing
// but the delete's own backup.
func TestMigratePersonalConfigDeleteLinkOnlyTakesBackItsLock(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	const projectID = "prj_eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	const doomed = "[root_agent]\nenabled = true\n"
	configLink, home, first, second, target := retargetablePersonalSymlink(t, projectID, doomed)
	targetBody := readString(t, target)

	migrateDeleteRaceHookForTest = func() { retargetHome(t, home, second) }
	t.Cleanup(func() { migrateDeleteRaceHookForTest = nil })

	var result *MigrationResult
	err := withFollowedFileLock(configLink, func(locked lockedTarget) error {
		res, mErr := migrateConfigFileWithPolicy(locked, migrateDocPersonal)
		result = res
		return mErr
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.DeletedFile)

	// The link is gone from the locked home's registry — through linkDirFD,
	// not the moved home — and only its backup remains there: the followed
	// lock put its .lock beside the TARGET, not in the registry.
	assert.Equal(t, []string{TomlConfigFileName + ".bak"},
		entryNames(t, filepath.Join(first, ProjectRegistryDirName, projectID)),
		"the registry holds the delete's backup and nothing else")
	assert.Equal(t, targetBody, readString(t, target),
		"the link's dotfiles target keeps every byte")
	assert.NoFileExists(t, target+".lock",
		"the .lock the followed lock created beside the target for a write that never came is taken back out (#8247)")
	assert.Equal(t, []string{TomlConfigFileName},
		entryNames(t, filepath.Join(second, ProjectRegistryDirName, projectID)),
		"the retargeted home's registry is untouched")
	assert.Equal(t, "[other]\nx = 1\n",
		readString(t, filepath.Join(second, ProjectRegistryDirName, projectID, TomlConfigFileName)),
		"and its active config is byte-identical")
}
