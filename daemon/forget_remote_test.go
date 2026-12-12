package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// `af sessions kill --forget-record` on an off-box row whose sandbox the operator
// destroyed through its provider (#8339).

func hookTombstone(repoPath, title string, killed bool) session.InstanceData {
	return session.InstanceData{
		ID: "id-" + title, Title: title, Path: repoPath, Program: "claude",
		Status: session.Ready, Liveness: session.LiveReady, BackendType: "remote", UserKilled: killed,
		RuntimeCleanup: &session.RuntimeCleanupData{Hook: &session.HookRuntimeCleanupData{
			DeleteCmd: "/bin/false", Slug: session.Slugify(title), HasKnownHostsDir: true,
			Host: "203.0.113.7", User: "dev", SessionDir: "/home/dev/.af/s1",
		}},
	}
}

func trackHookRow(t *testing.T, m *Manager, repoID string, data session.InstanceData) *session.Instance {
	t.Helper()
	inst, err := session.FromInstanceData(data)
	require.NoError(t, err)
	seedDiskInstanceData(t, repoID, inst.ToInstanceData().ForStorage())
	m.mu.Lock()
	m.instances[daemonInstanceKey(repoID, data.Title)] = inst
	m.mu.Unlock()
	return inst
}

func writeHostPin(t *testing.T, slug string) string {
	t.Helper()
	home, err := config.GetConfigDir()
	require.NoError(t, err)
	dir := filepath.Join(home, session.HookHostsRoot, slug)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, session.HookHostsPinFileName), []byte("203.0.113.7 ssh-ed25519 AAAAfixture\n"), 0o600))
	return dir
}

func TestForgetSessionRecord_DestroyedHookSandbox(t *testing.T) {
	m, logs, repoID, repoPath := newStatusTestManagerCapturingLogs(t)
	trackHookRow(t, m, repoID, hookTombstone(repoPath, "gone", true))
	pin := writeHostPin(t, "gone")

	resolved, info, err := m.ForgetSessionRecord(ForgetSessionRecordRequest{Title: "gone", RepoID: repoID})
	require.NoError(t, err)
	assert.Equal(t, "id-gone", resolved.ID)
	require.NotNil(t, info)
	assert.Equal(t, "203.0.113.7", info.Host)
	assert.Equal(t, "/home/dev/.af/s1/workspace", info.WorkspacePath)
	assert.Equal(t, "gone", info.SandboxLabel)
	assert.Equal(t, "unknown", info.Occupant)
	assert.Equal(t, session.ForgetOffBoxDetail, info.Detail)

	assert.True(t, diskRowGone(t, repoID, "gone"))
	m.mu.Lock()
	_, tracked := m.instances[daemonInstanceKey(repoID, "gone")]
	m.mu.Unlock()
	assert.False(t, tracked)
	assert.NoDirExists(t, pin, "the pin was provably this row's")

	warned := logs.warnings.String()
	for _, want := range []string{"did not verify or remove anything on the remote side", "dev@203.0.113.7", "/home/dev/.af/s1", "sandbox label gone"} {
		assert.Contains(t, warned, want, "the log is the operator's only lasting pointer to the remote state")
	}
}

func TestForgetSessionRecord_LiveHookRowIsStillRefused(t *testing.T) {
	m, _, repoID, repoPath := newStatusTestManagerCapturingLogs(t)
	data := hookTombstone(repoPath, "awake", false)
	inst := trackHookRow(t, m, repoID, data)
	inst.SetStatusForTest(session.Ready)
	pin := writeHostPin(t, "awake")

	_, info, err := m.ForgetSessionRecord(ForgetSessionRecordRequest{Title: "awake", RepoID: repoID})
	require.Error(t, err)
	assert.Nil(t, info)
	assert.Contains(t, err.Error(), "use `af sessions kill`")
	assert.False(t, diskRowGone(t, repoID, "awake"))
	assert.DirExists(t, pin)
}

// Slugs are not unique across projects, so the pin survives any other session
// that could need it, and any inventory that could be hiding one.
func TestForgetSessionRecord_KeepsAPinAnotherSessionMayNeed(t *testing.T) {
	for name, claim := range map[string]func(*testing.T, *Manager){
		"a create in another project": func(_ *testing.T, m *Manager) {
			m.mu.Lock()
			m.pendingCreates[daemonInstanceKey("other", "Shared!")] = session.InstanceData{Title: "Shared!"}
			m.mu.Unlock()
		},
		"a record in another project": func(t *testing.T, _ *Manager) {
			seedDiskInstanceData(t, "other", session.InstanceData{ID: "id-2", Title: "shared"})
		},
		"a record that does not parse": func(t *testing.T, _ *Manager) {
			require.NoError(t, config.SaveRepoInstances("other", []byte(`[{"title":7}]`)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, logs, repoID, repoPath := newStatusTestManagerCapturingLogs(t)
			trackHookRow(t, m, repoID, hookTombstone(repoPath, "shared", true))
			pin := writeHostPin(t, "shared")
			claim(t, m)

			_, info, err := m.ForgetSessionRecord(ForgetSessionRecordRequest{Title: "shared", RepoID: repoID})
			require.NoError(t, err, "the pin is bookkeeping: it never fails the forget")
			require.NotNil(t, info)
			assert.FileExists(t, filepath.Join(pin, session.HookHostsPinFileName))
			assert.Contains(t, logs.warnings.String(), "left its pinned host key in place")
		})
	}
}
