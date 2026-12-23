package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #5571 W10.6: default_backend is a preference, global or personal per project,
// never checked in — the repo already chooses with `backend`.
func TestDefaultBackendLayers(t *testing.T) {
	_, repoRoot, project := registeredTestProject(t)

	_, err := SetGlobalConfigValue("default_backend", "sandbox")
	require.NoError(t, err)
	resolved, err := ResolveConfig(repoRoot)
	require.NoError(t, err)
	assert.Equal(t, "sandbox", resolved.DefaultBackend)

	_, err = SetProjectConfigValue(project.ID, "default_backend", "local")
	require.NoError(t, err)
	resolved, err = ResolveConfig(repoRoot)
	require.NoError(t, err)
	assert.Equal(t, "local", resolved.DefaultBackend)
	value := requireResolvedValue(t, resolved, "default_backend")
	require.NotNil(t, value.Winner)
	assert.Equal(t, SourceProjectPersonal.String(), value.Winner.Layer)

	writeInRepoTomlConfig(t, repoRoot, "default_backend = \"docker\"\n")
	_, _, err = LoadInRepoConfig(repoRoot)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"default_backend"`)
}

func TestSetDefaultBackendValidatesTheName(t *testing.T) {
	registeredTestProject(t)
	_, err := SetGlobalConfigValue("default_backend", "fargate")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "default_backend must be one of")
	for _, ok := range append([]string{""}, SupportedBackends...) {
		assert.NoError(t, ValidateDefaultBackend(ok), ok)
	}
}
