package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// TestRefreshDaemonInstances_AdoptsAMasterFormatRootRowInPlace pins #8247's
// upgrade-in-place property: a daemon running the post-removal code starts
// over an instances.json written by the release BEFORE the root agent was
// removed — a LIVE in-place root session (title "root", is_root true, created
// by the old root code at the repo root) — and adopts that row as an ordinary
// in-place session titled "root":
//
//   - no kill, no respawn, no record replacement and no re-create: the row
//     materializes exactly once, through the same fromInstanceDataForRefresh
//     seam every adopted session uses, carrying its own durable id;
//   - the same conversation id and the same tabs carry over;
//   - status and activity carry over exactly as for any reattached session;
//   - the is_root marker decodes into the inert field and is never acted on
//     (the feature is gone), and an unknown field from the old record is
//     ignored rather than fatal.
//
// Adoption is asserted at the materialize seam: a kill would drop the row, a
// re-create would mint a new id, and a respawn would run through a backend —
// the stubbed materialize is the only path that can produce the instance here.
func TestRefreshDaemonInstances_AdoptsAMasterFormatRootRowInPlace(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)

	// The durable record exactly as a pre-removal master wrote it: every field
	// the old root code persisted for an in-place root, including the two
	// root-specific keys (`is_root`, `root_recreate_context`) and one unknown
	// field the last release that ever saw this file did not know.
	masterRow := map[string]any{
		"id":      "inst_legacy_root",
		"title":   "root",
		"path":    repoPath,
		"branch":  "main",
		"program": "claude",
		"status":  1, // session.Ready serializes as its int value
		"worktree": map[string]any{
			"repo_path":         repoPath,
			"worktree_path":     repoPath,
			"session_name":      "af_root",
			"branch_name":       "main",
			"external_worktree": true,
		},
		"is_root":               true,
		"root_recreate_context": "unknown",
		"agent_conversation": map[string]any{
			"agent": "claude",
			"id":    "conv-legacy-root",
		},
		"tabs": []map[string]any{
			{"id": "tab_agent", "name": "Agent", "kind": session.TabKindAgent},
			{"id": "tab_shell", "name": "shell", "kind": session.TabKindShell, "command": "sh"},
		},
		"future_root_heal_state": "survives-as-unknown",
	}
	raw, err := json.Marshal([]map[string]any{masterRow})
	require.NoError(t, err)
	require.NoError(t, config.SaveRepoInstances(repo.ID, raw))

	type materialized struct {
		data session.InstanceData
	}
	var calls []materialized
	prevFromInstance := fromInstanceDataForRefresh
	fromInstanceDataForRefresh = func(d session.InstanceData, rc *session.RestoreContext) (*session.Instance, error) {
		calls = append(calls, materialized{data: d})
		return &session.Instance{ID: d.ID, Title: d.Title}, nil
	}
	t.Cleanup(func() { fromInstanceDataForRefresh = prevFromInstance })

	got, _, _, _, _, err := refreshDaemonInstances(nil)
	require.NoError(t, err)

	// Exactly one materialization: the adoption path, not a kill+recreate
	// (which would materialize a NEW row with a different id) and not a drop
	// (which would leave the map empty).
	require.Len(t, calls, 1, "the legacy root row must be adopted, not killed and re-created")
	decoded := calls[0].data
	assert.Equal(t, "inst_legacy_root", decoded.ID, "the durable session id survives adoption")
	assert.Equal(t, "root", decoded.Title)
	assert.Equal(t, repoPath, decoded.Path)
	assert.True(t, decoded.IsRoot,
		"the fixture must exercise the marker — it decodes into the record type; "+
			"FromInstanceData (inside the real materialize path this stub replaces) "+
			"then drops it before anything can act on it")
	require.NotNil(t, decoded.AgentConversation)
	assert.Equal(t, "conv-legacy-root", decoded.AgentConversation.ID,
		"the same conversation id carries over")
	require.Len(t, decoded.Tabs, 2, "the same tabs carry over")
	assert.Equal(t, "tab_agent", decoded.Tabs[0].ID)
	assert.Equal(t, "tab_shell", decoded.Tabs[1].ID)
	assert.Equal(t, session.Ready, decoded.Status, "status carries over")
	assert.True(t, decoded.Worktree.ExternalWorktree, "the in-place flag survives")

	inst, ok := got[daemonInstanceKey(repo.ID, "root")]
	require.True(t, ok, "the adopted root session is published like any other")
	assert.Equal(t, "inst_legacy_root", inst.ID, "no record replacement: the id is the row's own")
}

// TestRefreshDaemonInstances_RootAgentKeysCreateNothing pins #8247's core
// removal: the daemon never creates, re-creates or heals a session because of
// root_agents or [root_agent]. With both keys set in the global config and no
// "root" session on disk, refresh materializes nothing and the published set
// holds no root row — the keys decode as inert configuration, never as an
// instruction to build a session.
func TestRefreshDaemonInstances_RootAgentKeysCreateNothing(t *testing.T) {
	home := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("schema_version = 1\n\n[root_agent]\nenabled = true\n\n[root_agents.'"+home+"']\nprogram = 'claude'\n"), 0o644))

	var calls int
	prevFromInstance := fromInstanceDataForRefresh
	fromInstanceDataForRefresh = func(d session.InstanceData, rc *session.RestoreContext) (*session.Instance, error) {
		calls++
		return &session.Instance{ID: d.ID, Title: d.Title}, nil
	}
	t.Cleanup(func() { fromInstanceDataForRefresh = prevFromInstance })

	got, _, _, _, _, err := refreshDaemonInstances(nil)
	require.NoError(t, err)
	for key := range got {
		assert.False(t, strings.HasSuffix(key, "root"),
			"a root-agent config key must never materialize a session: %q", key)
	}
	assert.Zero(t, calls, "no disk row and a stale root-agent config must materialize nothing")
}

// TestRestoreLostSessions_LostRootTitleGetsGenericRecovery pins #8247's other
// half of "the daemon never heals root": a Lost session that happens to be
// TITLED "root" — the exact shape a converted root agent row decays into when
// its tmux dies — gets exactly the recovery any other Lost session gets, and
// nothing more. The restore loop admits it through the shared
// lostSessionWantsRestore gate and runs the ordinary backend Recover path;
// the old code would instead have routed it into the root-agent re-create
// machinery that this change deletes.
func TestRestoreLostSessions_LostRootTitleGetsGenericRecovery(t *testing.T) {
	manager, _, repoID, repoPath := newStatusTestManagerCapturingLogs(t)
	backend := &diesOnSpawnBackend{FakeBackend: session.NewFakeBackend()}
	inst := registerStarted(t, manager, repoID, repoPath, "root", backend, true, session.Lost)
	zeroRestoreBackoff(t)

	require.True(t, lostSessionWantsRestore(inst.LifecycleView()),
		"the shared lost-restore gate must admit a Lost session titled \"root\"")

	manager.RestoreLostSessions()
	assert.Equal(t, 1, backend.recoverCount(),
		"a Lost session titled \"root\" takes the ordinary Recover path")
}
