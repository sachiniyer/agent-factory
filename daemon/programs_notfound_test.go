package daemon

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// pathWithOnly points PATH at a fresh directory holding git (the repo lookup
// needs it) and a stub for each named agent, so no agent installed on the test
// host leaks into the answer.
func pathWithOnly(t *testing.T, agents ...string) {
	t.Helper()
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	bin := t.TempDir()
	require.NoError(t, os.Symlink(git, filepath.Join(bin, "git")))
	for _, a := range agents {
		require.NoError(t, os.WriteFile(filepath.Join(bin, a), []byte("#!/bin/sh\n"), 0o755))
	}
	t.Setenv("PATH", bin)
}

// TestListPrograms_MarksAgentsNotFoundForALocalRepo pins #6427: with only codex
// installed, the catalog marks every other agent not found — and still offers
// it, since a mark is never a block.
func TestListPrograms_MarksAgentsNotFoundForALocalRepo(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repo := setupControlRepo(t)
	pathWithOnly(t, tmux.ProgramCodex)

	resp := listPrograms(t, nil, repo)
	require.Equal(t, tmux.SupportedPrograms, programNames(resp), "every agent is still offered")
	for _, p := range resp.Programs {
		assert.Equal(t, p.Name != tmux.ProgramCodex, p.NotFound, "program %s", p.Name)
	}
}

// TestListPrograms_DoesNotMarkWhenTheAgentRunsElsewhere: a repo whose sessions
// run off the daemon's host gets no marks — its agent is not on this PATH by
// design — and neither does a request with no repo.
func TestListPrograms_DoesNotMarkWhenTheAgentRunsElsewhere(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repo := setupControlRepo(t)
	dir := filepath.Join(repo, config.InRepoConfigDirName)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	blob, err := json.Marshal(map[string]any{"backend": "docker", "docker": map[string]any{"image": "example/agent:latest"}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), blob, 0o644))
	pathWithOnly(t)

	for _, path := range []string{repo, ""} {
		for _, p := range listPrograms(t, nil, path).Programs {
			assert.False(t, p.NotFound, "repo %q program %s", path, p.Name)
		}
	}
}
