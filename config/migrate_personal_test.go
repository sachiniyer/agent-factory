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

// TestMigrateProjectPersonalConfigsSymlinkedTargetDelete pins the symlink
// policy for an emptied personal file (#8247): the link is followed and the
// RESOLVED file is unlinked through the pinned directory — never a basename
// re-derived inside it. A config.toml linked to dotfiles/profile.toml deletes
// profile.toml, and the real config.toml sitting beside it — the file a
// by-name derivation would hit — is byte-for-byte untouched. The link is left
// dangling: the loader reads ENOENT as "no personal config", which is what
// ends the warning, and `af config set --project` recreates the target if the
// user wants the arrangement back.
func TestMigrateProjectPersonalConfigsSymlinkedTargetDelete(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	t.Setenv("SHELL", "/bin/sh")

	dotfiles := filepath.Join(home, "dotfiles")
	require.NoError(t, os.MkdirAll(dotfiles, 0o755))
	target := filepath.Join(dotfiles, "profile.toml")
	require.NoError(t, os.WriteFile(target, []byte("# the dotfiles copy\n[root_agent]\nenabled = true\n"), 0o644))
	// The lookalike a basename-derived delete would hit instead.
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

	// The sibling a basename-derived delete would have hit is untouched.
	assert.Equal(t, siblingBody, readFile(t, sibling))
	// The file that held [root_agent] is the resolved target — it is gone,
	// and its bytes are preserved by the backup written beside it.
	_, statErr := os.Stat(target)
	assert.True(t, os.IsNotExist(statErr), "the emptied resolved target should be deleted")
	assert.Equal(t, filepath.Dir(target), filepath.Dir(res.Result.Backup))
	assert.Contains(t, readFile(t, res.Result.Backup), "root_agent")
	// The dangling link is load-clean: ENOENT reads as no personal config.
	if _, lerr := os.Lstat(link); lerr != nil {
		t.Fatalf("the config.toml link should remain in place, dangling: %v", lerr)
	}
	cfg, lerr := LoadProjectConfig(projectID)
	require.NoError(t, lerr)
	assert.Nil(t, cfg, "a dangling personal config.toml must read as an absent layer")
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
