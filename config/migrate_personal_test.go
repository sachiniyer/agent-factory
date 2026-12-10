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
