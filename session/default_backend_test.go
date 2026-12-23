package session

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
)

// #5571 W10.6: default_backend is explicit only, sits below an explicit
// selection and the repo's checked-in `backend`, and an unusable value fails the
// create naming the key — never a silent local.
func TestResolveBackendChoice_DefaultBackend(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repoRoot := initTempGitRepo(t)

	// Unset: exactly today's behaviour, and hosts/sandbox.ssh alone change nothing.
	_, err := config.SetGlobalConfigValue("sandbox.ssh", "ssh sandbox-host")
	require.NoError(t, err)
	choice, err := ResolveBackendChoice(InstanceOptions{}, repoRoot)
	require.NoError(t, err)
	assert.Equal(t, BackendChoice{Kind: BackendLocal, Source: "built-in default"}, choice)

	// Set globally: a create naming no backend follows it, and says why.
	_, err = config.SetGlobalConfigValue("default_backend", "sandbox")
	require.NoError(t, err)
	choice, err = ResolveBackendChoice(InstanceOptions{}, repoRoot)
	require.NoError(t, err)
	assert.Equal(t, BackendSandbox, choice.Kind)
	assert.Equal(t, "default_backend (global config)", choice.Source)

	// An explicit backend, local included, always wins.
	choice, err = ResolveBackendChoice(InstanceOptions{Backend: BackendLocal}, repoRoot)
	require.NoError(t, err)
	assert.Equal(t, BackendLocal, choice.Kind)

	// Task-started creates never follow it.
	choice, err = ResolveBackendChoice(InstanceOptions{IgnoreDefaultBackend: true}, repoRoot)
	require.NoError(t, err)
	assert.Equal(t, BackendLocal, choice.Kind)

	// The personal project layer outranks the global one.
	_, err = config.RegisterProject(repoRoot)
	require.NoError(t, err)
	_, err = config.SetProjectConfigValue(repoRoot, "default_backend", "local")
	require.NoError(t, err)
	choice, err = ResolveBackendChoice(InstanceOptions{}, repoRoot)
	require.NoError(t, err)
	assert.Equal(t, BackendLocal, choice.Kind)
	assert.Equal(t, "default_backend (personal project config)", choice.Source)
}

func TestResolveBackendChoice_UnusableDefaultFailsNamingTheKey(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repoRoot := initTempGitRepo(t)

	for _, tc := range []struct{ backend, missing string }{
		{"hook", "remote_hooks"},
		{"docker", "docker.image"},
		{"sandbox", "sandbox.ssh"},
		{"ssh", "ssh.host"},
	} {
		_, err := config.SetGlobalConfigValue("default_backend", tc.backend)
		require.NoError(t, err)
		_, err = ResolveBackendChoice(InstanceOptions{}, repoRoot)
		require.Error(t, err, tc.backend)
		assert.True(t, errors.Is(err, ErrDefaultBackendUnusable), tc.backend)
		assert.Contains(t, err.Error(), `default_backend = "`+tc.backend+`"`)
		assert.Contains(t, err.Error(), tc.missing)
		got, kerr := resolveBackendKind(InstanceOptions{}, repoRoot)
		require.Error(t, kerr)
		assert.NotEqual(t, BackendLocal, got, "never a silent fallback to local")
	}
}

// The repo's checked-in `backend` outranks default_backend, and the choice says
// so when it overrode a default the user set.
func TestResolveBackendChoice_RepoBackendOverridesDefaultWithNote(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repoRoot := initTempGitRepo(t)
	writeInRepoConfig(t, repoRoot, map[string]any{"backend": "local"})
	_, err := config.SetGlobalConfigValue("sandbox.ssh", "ssh sandbox-host")
	require.NoError(t, err)
	_, err = config.SetGlobalConfigValue("default_backend", "sandbox")
	require.NoError(t, err)

	choice, err := ResolveBackendChoice(InstanceOptions{}, repoRoot)
	require.NoError(t, err)
	assert.Equal(t, BackendLocal, choice.Kind)
	assert.Equal(t, "this repo's `backend` key", choice.Source)
	assert.Contains(t, choice.Note, `overrides your default_backend = "sandbox"`)
	assert.Contains(t, choice.Note, "--backend sandbox")

	// No note when the repo agrees with the default, or no default is set.
	_, err = config.SetGlobalConfigValue("default_backend", "local")
	require.NoError(t, err)
	choice, err = ResolveBackendChoice(InstanceOptions{}, repoRoot)
	require.NoError(t, err)
	assert.Empty(t, choice.Note)
}
