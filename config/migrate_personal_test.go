package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// personalConfigFile writes a per-project personal config under the fake
// registry and returns its path.
func personalConfigFile(t *testing.T, home, projectID, body string) string {
	t.Helper()
	dir := filepath.Join(home, ProjectRegistryDirName, projectID)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, TomlConfigFileName)
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	return path
}

// TestMigrateProjectPersonalConfigsStripsTheRemovedTable pins the remedy half
// of the #8247 warning: the deprecation notice a personal [root_agent] emits
// names `af config migrate`, so the verb must reach that file — the table is
// excised, the surviving keys are kept, and the warning stops.
func TestMigrateProjectPersonalConfigsStripsTheRemovedTable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	path := personalConfigFile(t, home, "prj_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"[account_handoff]\nmode = 'shadow'\n\n[root_agent]\nenabled = true\nprogram = 'claude --model opus'\n")

	results, err := MigrateProjectPersonalConfigs()
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.NoError(t, err)
	res := results[0]
	require.Empty(t, res.Err)
	require.Equal(t, []string{"root_agent"}, res.Result.Removed)
	assert.False(t, res.Result.DeletedFile)
	assert.NotEmpty(t, res.Result.Backup)

	got := readFile(t, path)
	assert.Contains(t, got, "account_handoff")
	assert.NotContains(t, got, "root_agent")
	// The migrated file still loads through the real personal-config parser.
	if _, err := parseProjectConfig([]byte(got), path); err != nil {
		t.Fatalf("migrated personal config does not parse: %v", err)
	}
}

// TestMigrateProjectPersonalConfigsDeletesAnEmptiedFile covers the other half:
// a personal file whose ONLY content was the removed table is deleted rather
// than stamped — schema_version is not a personal key, so stamping it would
// make the file unloadable (the louder failure). The backup preserves the
// bytes per the personal loader's own emptied-file contract.
func TestMigrateProjectPersonalConfigsDeletesAnEmptiedFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	path := personalConfigFile(t, home, "prj_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		"[root_agent]\nenabled = true\n")

	results, err := MigrateProjectPersonalConfigs()
	require.NoError(t, err)
	require.Len(t, results, 1)
	res := results[0]
	require.Empty(t, res.Err)
	assert.True(t, res.Result.DeletedFile, "a personal file holding only removed keys must be deleted, not stamped")
	assert.NotEmpty(t, res.Result.Backup)

	_, statErr := os.Stat(path)
	assert.True(t, os.IsNotExist(statErr), "emptied personal config should be deleted")
	// The backup holds the original bytes for a restore.
	assert.Contains(t, readFile(t, res.Result.Backup), "root_agent")
}

// TestMigrateProjectPersonalConfigsSymlinkedLinkOnlyRemoval pins the symlink
// policy for an emptied personal file (#8247): migrate deletes or empties
// nothing outside <AF home>/projects/<id>/, so the removal unlinks the
// config.toml PATH itself — the same os.Remove `af config unset --project`
// performs on an emptied file. A config.toml linked to dotfiles/profile.toml
// loses only the link; profile.toml keeps every byte, the stale [root_agent]
// included — af no longer reads it — and the real config.toml sitting beside
// it is untouched too. The backup lands beside the link, inside the registry.
func TestMigrateProjectPersonalConfigsSymlinkedLinkOnlyRemoval(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	t.Setenv("SHELL", "/bin/sh")

	dotfiles := filepath.Join(home, "dotfiles")
	require.NoError(t, os.MkdirAll(dotfiles, 0o755))
	target := filepath.Join(dotfiles, "profile.toml")
	targetBody := "# the dotfiles copy\n[root_agent]\nenabled = true\n"
	require.NoError(t, os.WriteFile(target, []byte(targetBody), 0o644))
	sibling := filepath.Join(dotfiles, TomlConfigFileName)
	siblingBody := "[other]\nx = 1\n"
	require.NoError(t, os.WriteFile(sibling, []byte(siblingBody), 0o644))

	projectID := "prj_cccccccccccccccccccccccccccccccc"
	dir := filepath.Join(home, ProjectRegistryDirName, projectID)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	link := filepath.Join(dir, TomlConfigFileName)
	require.NoError(t, os.Symlink(target, link))

	results, err := MigrateProjectPersonalConfigs()
	require.NoError(t, err)
	require.Len(t, results, 1)
	res := results[0]
	require.Empty(t, res.Err)
	assert.True(t, res.Result.DeletedFile)
	assert.Equal(t, link, res.Result.Path)
	// The result names the untouched target so the report can say so —
	// resolved on both sides, because a TempDir path may spell differently
	// than the lock's resolved one (/var vs /private/var on darwin).
	wantTarget, err := filepath.EvalSymlinks(target)
	require.NoError(t, err)
	gotTarget, err := filepath.EvalSymlinks(res.Result.RemovedLinkTarget)
	require.NoError(t, err)
	assert.Equal(t, wantTarget, gotTarget)

	// Nothing outside the project registry changed: the target AND the
	// lookalike beside it are byte-identical, and the followed lock's .lock
	// file — created beside the target for a write that never came — is gone
	// too. A migrate that writes nothing beside a file leaves nothing beside
	// it (#8247).
	assert.Equal(t, targetBody, readFile(t, target))
	assert.Equal(t, siblingBody, readFile(t, sibling))
	_, lockStatErr := os.Lstat(target + ".lock")
	assert.True(t, os.IsNotExist(lockStatErr), "the link-only delete must not leave a %s.lock behind", target)
	// Only the link went — and the personal layer with it. The backup stays
	// inside the registry too, holding the pre-migration bytes.
	_, statErr := os.Lstat(link)
	assert.True(t, os.IsNotExist(statErr), "the config.toml link should be removed")
	wantDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	gotDir, err := filepath.EvalSymlinks(filepath.Dir(res.Result.Backup))
	require.NoError(t, err)
	assert.Equal(t, wantDir, gotDir)
	assert.Contains(t, readFile(t, res.Result.Backup), "root_agent")
	cfg, lerr := LoadProjectConfig(projectID)
	require.NoError(t, lerr)
	assert.Nil(t, cfg, "a removed personal config.toml must read as an absent layer")
}

// TestMigrateProjectPersonalConfigsKeepsAPreexistingTargetLock is the other
// half of the cleanup rule (#8247): the delete only removes a .lock migrate
// itself created. One already standing beside the target belongs to whoever
// put it there and must survive the link's removal.
func TestMigrateProjectPersonalConfigsKeepsAPreexistingTargetLock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	t.Setenv("SHELL", "/bin/sh")

	dotfiles := filepath.Join(home, "dotfiles")
	require.NoError(t, os.MkdirAll(dotfiles, 0o755))
	target := filepath.Join(dotfiles, "profile.toml")
	require.NoError(t, os.WriteFile(target, []byte("[root_agent]\nenabled = true\n"), 0o644))
	preexisting := target + ".lock"
	require.NoError(t, os.WriteFile(preexisting, []byte{}, 0o644))

	projectID := "prj_eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	dir := filepath.Join(home, ProjectRegistryDirName, projectID)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.Symlink(target, filepath.Join(dir, TomlConfigFileName)))

	results, err := MigrateProjectPersonalConfigs()
	require.NoError(t, err)
	require.Len(t, results, 1)
	res := results[0]
	require.Empty(t, res.Err)
	assert.True(t, res.Result.DeletedFile)
	assert.Equal(t, "", readFile(t, preexisting), "a .lock migrate did not create must be left alone")
}

// TestMigrateProjectPersonalConfigsValidatesWithPersonalSemantics pins the
// other half of the #8247 personal-file fixes: a personal file is an OVERRIDE
// layer, so it must be parsed and re-validated by the personal parser — whose
// account_handoff checks are per-leaf (unwritten leaves inherit the global
// layer; ordering binds the merged result) — not by the global parser, which
// merges the compiled defaults and runs the cross-field ordering rules on
// what the file alone would mean. wall_percent = 90 under global defaults
// (prefer 85 < move_idle 95 < wall) fails that ordering; as a personal
// override it is a valid file, and anything that loads must also migrate.
func TestMigrateProjectPersonalConfigsValidatesWithPersonalSemantics(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	path := personalConfigFile(t, home, "prj_dddddddddddddddddddddddddddddddd",
		"[account_handoff]\nwall_percent = 90\n\n[root_agent]\nenabled = true\n")

	// The fixture is a valid personal file by the loader's own rules — the
	// ordering refusal belongs to global semantics, which do not apply here.
	if _, err := parseProjectConfig([]byte(readFile(t, path)), path); err != nil {
		t.Fatalf("fixture does not load under the personal parser: %v", err)
	}

	results, err := MigrateProjectPersonalConfigs()
	require.NoError(t, err)
	require.Len(t, results, 1)
	res := results[0]
	require.Empty(t, res.Err, "a personal file that loads must also migrate")
	assert.False(t, res.Result.DeletedFile)

	got := readFile(t, path)
	assert.Contains(t, got, "wall_percent = 90")
	assert.NotContains(t, got, "root_agent")
	if _, err := parseProjectConfig([]byte(got), path); err != nil {
		t.Fatalf("migrated personal config does not parse: %v", err)
	}
}
