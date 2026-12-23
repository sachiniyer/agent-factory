package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The archive cleanup hook runs a command on the daemon host (#6316), so only
// the operator's global config may set either key: a checked-in file and a
// personal per-project file must both fail to load.
func TestArchiveCleanupKeysAreGlobalOnly(t *testing.T) {
	for _, key := range []string{"archive_cleanup_command", "archive_cleanup_after"} {
		require.True(t, inRepoGlobalOnlyKeys[key], "%s must be a global-only manifest key", key)
		require.False(t, isProjectPersonalKey(key), "%s must not be a personal-project key", key)

		t.Run(key+"/in-repo", func(t *testing.T) {
			t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
			repoRoot := t.TempDir()
			dir := filepath.Join(repoRoot, InRepoConfigDirName)
			require.NoError(t, os.MkdirAll(dir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(key+" = \"1d\"\n"), 0o644))
			_, _, err := LoadInRepoConfig(repoRoot)
			require.Error(t, err)
			assert.Contains(t, err.Error(), key)
		})
		t.Run(key+"/personal", func(t *testing.T) {
			t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
			_, err := parseProjectConfig([]byte(key+" = \"1d\"\n"), filepath.Join(t.TempDir(), "config.toml"))
			require.Error(t, err)
			assert.Contains(t, err.Error(), key)
		})
	}
}

func TestArchiveCleanupAfterDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{"": 0, " ": 0, "30d": 30 * 24 * time.Hour, "2w": 14 * 24 * time.Hour, "720h": 720 * time.Hour} {
		got, err := (&Config{ArchiveCleanupAfter: in}).ArchiveCleanupAfterDuration()
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
		require.NoError(t, validateArchiveCleanupAfter(in))
	}
	for _, bad := range []string{"0", "0s", "-1d", "soon", "1mo"} {
		_, err := (&Config{ArchiveCleanupAfter: bad}).ArchiveCleanupAfterDuration()
		require.Error(t, err, bad)
		require.Error(t, validateArchiveCleanupAfter(bad), bad)
	}
}
