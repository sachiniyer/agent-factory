package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// repointablePersonalHome stages the arrangement #8300 is about: an
// AGENT_FACTORY_HOME that is itself a symlink, holding the same per-project
// personal config inside BOTH homes the link can name. The emptied-file delete
// the migration performs must land in the home it locked — never in whichever
// home the symlink happens to point at when the syscall runs.
func repointablePersonalHome(t *testing.T, projectID, aBody, bBody string) (linkHome, first, second, aPath, bPath string) {
	t.Helper()
	root := t.TempDir()
	first = filepath.Join(root, "A")
	second = filepath.Join(root, "B")
	require.NoError(t, os.Mkdir(first, 0o755))
	require.NoError(t, os.Mkdir(second, 0o755))
	aPath = personalConfigFile(t, first, projectID, aBody)
	bPath = personalConfigFile(t, second, projectID, bBody)
	linkHome = filepath.Join(root, "af-home")
	require.NoError(t, os.Symlink(first, linkHome))
	t.Setenv("AGENT_FACTORY_HOME", linkHome)
	t.Setenv("SHELL", "/bin/sh")
	return linkHome, first, second, aPath, bPath
}

// TestMigrateDeleteBackupTakebackCannotFollowAMovedHome is the cleanup half of
// #8300: a home repointed after the backup write but before the refused
// delete's take-back used to send the os.Remove(backupPath) into the OTHER
// home's registry — the path resolved the moved link and removed whatever now
// sat at that name, so another home lost its config.toml.bak to an operation
// whose error says nothing was written. The take-back lands through the pinned
// link-parent fd, in the directory the backup was actually written into.
func TestMigrateDeleteBackupTakebackCannotFollowAMovedHome(t *testing.T) {
	projectID := "prj_01010101010101010101010101010101"
	linkHome, _, second, aPath, bPath := repointablePersonalHome(t, projectID,
		"[root_agent]\nenabled = true\n",       // A: emptied by the migration, so deleted
		"[account_handoff]\nmode = 'shadow'\n") // B: a live personal config af must never touch
	// A backup B already holds — the file a path-based take-back removes.
	bBackup := bPath + ".bak"
	require.NoError(t, os.WriteFile(bBackup, []byte("schema_version = 1\n# B's only backup\n"), 0o644))

	// The repoint lands between the backup write and the confirm — the window
	// migrateWriteRaceHookForTest exists to drive.
	migrateWriteRaceHookForTest = func() { retargetHome(t, linkHome, second) }
	t.Cleanup(func() { migrateWriteRaceHookForTest = nil })

	results, err := MigrateProjectPersonalConfigs()
	require.NoError(t, err)
	require.Len(t, results, 1)
	res := results[0]
	require.NotEmpty(t, res.Err, "the guarded delete must refuse once the directory has moved")

	assert.Equal(t, "schema_version = 1\n# B's only backup\n", readFile(t, bBackup),
		"a backup in a home this operation never locked must survive — the take-back lands through the pinned directory")
	assert.Equal(t, "[account_handoff]\nmode = 'shadow'\n", readFile(t, bPath),
		"and B's active config survives with it")
	assert.FileExists(t, aPath, "a refused delete leaves the locked home's config in place")
	_, bakErr := os.Lstat(aPath + ".bak")
	assert.True(t, os.IsNotExist(bakErr), "a refusal that says nothing was written takes its own backup back out")
}

// TestMigrateDeleteCannotFollowAMovedHome is #8300 itself: the emptied-file
// delete's own unlink. A home repointed between the last confirm and the
// remove used to send os.Remove(locked.link) through the moved link — deleting
// whichever config.toml the OTHER home kept at that registry path while the
// one the lock was taken on survived, and the result still reported the locked
// file deleted. The unlink lands through the link parent's pinned fd, in the
// directory the lock was taken on.
func TestMigrateDeleteCannotFollowAMovedHome(t *testing.T) {
	projectID := "prj_02020202020202020202020202020202"
	linkHome, first, second, aPath, bPath := repointablePersonalHome(t, projectID,
		"[root_agent]\nenabled = true\n",       // A: emptied by the migration, so deleted
		"[account_handoff]\nmode = 'shadow'\n") // B: a live personal config af must never touch

	// The repoint lands after the last confirm — the check-then-act window no
	// confirm can close — via the hook placed immediately before the unlink.
	migrateDeleteRaceHookForTest = func() { retargetHome(t, linkHome, second) }
	t.Cleanup(func() { migrateDeleteRaceHookForTest = nil })

	results, err := MigrateProjectPersonalConfigs()
	require.NoError(t, err)
	require.Len(t, results, 1)
	res := results[0]
	require.Empty(t, res.Err)
	assert.True(t, res.Result.DeletedFile)

	_, statErr := os.Lstat(aPath)
	assert.True(t, os.IsNotExist(statErr), "the locked home's emptied config.toml is the one removed")
	assert.Equal(t, []string{"config.toml.bak", "config.toml.lock"},
		entryNames(t, filepath.Join(first, ProjectRegistryDirName, projectID)),
		"the backup stays in the home the delete ran against")
	assert.Equal(t, "[account_handoff]\nmode = 'shadow'\n", readFile(t, bPath),
		"the other home's config.toml survives — the unlink cannot follow a moved home")
	assert.Equal(t, []string{"config.toml"},
		entryNames(t, filepath.Join(second, ProjectRegistryDirName, projectID)),
		"nothing of this operation reached the other home's registry")
}

// TestMigrateDeleteLinkOnlyCannotFollowAMovedHome is the same race with the
// link's last component itself a symlink — the dotfiles arrangement the
// link-parent pin exists for. The lock covers the TARGET in its own directory;
// the delete removes the LINK inside the project registry, and neither the
// repointed home nor the target's directory may redirect it.
func TestMigrateDeleteLinkOnlyCannotFollowAMovedHome(t *testing.T) {
	projectID := "prj_03030303030303030303030303030303"
	linkHome, first, second, _, bPath := repointablePersonalHome(t, projectID,
		"",                                     // A's registry file is a link, seeded below
		"[account_handoff]\nmode = 'shadow'\n") // B: a live personal config af must never touch

	// A's config.toml is a symlink out of its registry into A's own dotfiles
	// directory — the shape where the link's parent is not the lock's dirFD.
	dotfiles := filepath.Join(first, "dotfiles")
	require.NoError(t, os.MkdirAll(dotfiles, 0o755))
	target := filepath.Join(dotfiles, "profile.toml")
	targetBody := "# the dotfiles copy\n[root_agent]\nenabled = true\n"
	require.NoError(t, os.WriteFile(target, []byte(targetBody), 0o644))
	aLink := filepath.Join(first, ProjectRegistryDirName, projectID, TomlConfigFileName)
	require.NoError(t, os.Remove(aLink))
	require.NoError(t, os.Symlink(target, aLink))

	migrateDeleteRaceHookForTest = func() { retargetHome(t, linkHome, second) }
	t.Cleanup(func() { migrateDeleteRaceHookForTest = nil })

	results, err := MigrateProjectPersonalConfigs()
	require.NoError(t, err)
	require.Len(t, results, 1)
	res := results[0]
	require.Empty(t, res.Err)
	assert.True(t, res.Result.DeletedFile)
	wantTarget, err := filepath.EvalSymlinks(target)
	require.NoError(t, err)
	gotTarget, err := filepath.EvalSymlinks(res.Result.RemovedLinkTarget)
	require.NoError(t, err)
	assert.Equal(t, wantTarget, gotTarget)

	_, statErr := os.Lstat(aLink)
	assert.True(t, os.IsNotExist(statErr), "the locked home's config.toml link is the one removed")
	assert.Equal(t, []string{"config.toml.bak"},
		entryNames(t, filepath.Join(first, ProjectRegistryDirName, projectID)),
		"the backup stays in the home the delete ran against, and no stray lock is left in the registry")
	assert.Equal(t, targetBody, readFile(t, target),
		"the link's dotfiles target is untouched")
	_, lockStatErr := os.Lstat(target + ".lock")
	assert.True(t, os.IsNotExist(lockStatErr),
		"the .lock the followed lock created beside the target is taken back out (#8247)")
	assert.Equal(t, "[account_handoff]\nmode = 'shadow'\n", readFile(t, bPath),
		"the other home's config.toml survives — the unlink cannot follow a moved home")
}
