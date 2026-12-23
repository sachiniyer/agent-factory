package daemon

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
)

// #5571 W10.6: ListBackends reports the default_backend the create path will
// use, why, and — when the repo's own backend overrides it — a note.
func TestListBackends_DefaultBackendSourceAndNote(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repo := setupControlRepo(t)
	addOrigin(t, repo)

	resp := listBackends(t, repo)
	assert.Equal(t, "local", resp.Default)
	assert.Equal(t, "built-in default", resp.DefaultSource)

	_, err := config.SetGlobalConfigValue("sandbox.ssh", "ssh sandbox-host")
	require.NoError(t, err)
	resp = listBackends(t, repo)
	assert.Equal(t, "local", resp.Default, "configuring a remote never changes the default by itself")

	_, err = config.SetGlobalConfigValue("default_backend", "sandbox")
	require.NoError(t, err)
	resp = listBackends(t, repo)
	assert.Equal(t, "sandbox", resp.Default)
	assert.Equal(t, "default_backend (global config)", resp.DefaultSource)
	assert.Empty(t, resp.DefaultNote)

	writeRepoBackendConfig(t, repo, map[string]any{"backend": "local"})
	resp = listBackends(t, repo)
	assert.Equal(t, "local", resp.Default)
	assert.Equal(t, "this repo's `backend` key", resp.DefaultSource)
	assert.Contains(t, resp.DefaultNote, `overrides your default_backend = "sandbox"`)
	assert.Equal(t, resp.DefaultNote, createBackendNote(CreateSessionRequest{RepoPath: repo}, repo),
		"the create's backend_note is the picker's default_note")
}

// An unusable default_backend is reported as an unavailable default naming the
// key, never as local.
func TestListBackends_UnusableDefaultBackendIsUnavailable(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repo := setupControlRepo(t)
	_, err := config.SetGlobalConfigValue("default_backend", "hook")
	require.NoError(t, err)

	resp := listBackends(t, repo)
	assert.Equal(t, "", resp.Default)
	assert.Equal(t, BackendUnavailable, resp.DefaultStatus)
	assert.Contains(t, resp.DefaultReason, "default_backend")
	assert.Contains(t, resp.DefaultReason, "remote_hooks")
}

// Task-started creates never follow default_backend, so setting it cannot move
// an existing task; a user create in the same repo does follow it.
func TestCreateBackendKind_TaskCreatesIgnoreDefaultBackend(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repo := setupControlRepo(t)
	_, err := config.SetGlobalConfigValue("sandbox.ssh", "ssh sandbox-host")
	require.NoError(t, err)
	_, err = config.SetGlobalConfigValue("default_backend", "sandbox")
	require.NoError(t, err)

	kind, err := createBackendKind(CreateSessionRequest{RepoPath: repo, TaskOrigin: true}, repo)
	require.NoError(t, err)
	assert.Equal(t, "local", string(kind))

	kind, err = createBackendKind(CreateSessionRequest{RepoPath: repo}, repo)
	require.NoError(t, err)
	assert.Equal(t, "sandbox", string(kind))
}
