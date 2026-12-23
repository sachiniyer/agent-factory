package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// TestListPrograms_DoesNotMarkWhenTheAgentRunsElsewhere: a repo whose sessions
// run off the daemon's host gets no marks — its agent is not on this PATH by
// design — and neither does a request with no repo. The install check answers
// "missing" for everything, so any mark that appears is one that should not.
func TestListPrograms_DoesNotMarkWhenTheAgentRunsElsewhere(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repo := setupControlRepo(t)
	dir := filepath.Join(repo, config.InRepoConfigDirName)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	blob, err := json.Marshal(map[string]any{"backend": "docker", "docker": map[string]any{"image": "example/agent:latest"}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), blob, 0o644))

	const noneOfThem = "not-an-agent" // installed list that matches no program
	require.NotContains(t, tmux.SupportedPrograms, noneOfThem)
	for _, path := range []string{repo, ""} {
		for _, p := range listPrograms(t, nil, path, noneOfThem).Programs {
			assert.False(t, p.NotFound, "repo %q program %s", path, p.Name)
		}
	}
}
