package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestRemovedRootAgentKeyFilesSkipsAShadowedConfigJSON pins the #8247 remedy
// contract: a warning may only name a file af config migrate can fix. While
// config.toml exists af never reads config.json — and migrate never rewrites
// it — so its root-agent keys are inert in a way the prescribed remedy cannot
// end. Naming it would make following the warning's own instruction leave the
// warning in place.
func TestRemovedRootAgentKeyFilesSkipsAShadowedConfigJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	// LoadConfig probes the user's shell for a claude alias; a plain sh takes
	// the fast `which` path instead of an interactive bash.
	t.Setenv("SHELL", "/bin/sh")
	tomlPath := filepath.Join(home, TomlConfigFileName)
	jsonPath := filepath.Join(home, ConfigFileName)
	require.NoError(t, os.WriteFile(tomlPath, []byte("theme = \"dracula\"\n"), 0644))
	require.NoError(t, os.WriteFile(jsonPath, []byte(`{"root_agents": {"/repo": {}}}`), 0644))

	files, err := RemovedRootAgentKeyFiles()
	require.NoError(t, err)
	require.Empty(t, files,
		"the shadowed config.json must not be named — nothing af does reads it while config.toml exists")

	_, err = MigrateGlobalConfig()
	require.NoError(t, err)
	files, err = RemovedRootAgentKeyFiles()
	require.NoError(t, err)
	require.Empty(t, files,
		"the migration leaves the reported set empty — following the remedy must end the warnings")
}

// TestRemovedRootAgentKeyFilesReadsALoneConfigJSON is the shadowing boundary:
// with no config.toml the file af actually loads is config.json, so its keys
// DO fire the upgrade warning and the file earns its row.
func TestRemovedRootAgentKeyFilesReadsALoneConfigJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	jsonPath := filepath.Join(home, ConfigFileName)
	require.NoError(t, os.WriteFile(jsonPath, []byte(`{"root_agents": {"/repo": {}}}`), 0644))

	files, err := RemovedRootAgentKeyFiles()
	require.NoError(t, err)
	require.Equal(t, []string{jsonPath}, files,
		"a lone config.json is the authoritative source — its keys still get named")
}
