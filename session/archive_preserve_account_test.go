package session

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// preservedSessionWithAccount is an ssh session whose "host" is a local temp
// dir: a workspace with a file in it, and an account synced into <dir>/account.
func preservedSessionWithAccount(t *testing.T, run func(time.Duration, string, io.Reader, bool) ([]byte, error)) (inst *Instance, dir, registryCred string) {
	t.Helper()
	acct := writeAccount(t, "claude", testSecretA)
	dir = t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "workspace"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "workspace", "work.txt"), []byte("unpushed work"), 0o644))

	p := &sandboxProvisioner{sessionDir: dir}
	if run == nil {
		run = func(d time.Duration, script string, stdin io.Reader, combined bool) ([]byte, error) {
			return localShell{}.Run(d, script, stdin, combined)
		}
	}
	p.runCommandFn = run
	w := &sandboxWorkspace{shell: p, SessionDir: dir, spec: ProvisionSpec{Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target}}
	require.NoError(t, w.syncAccountIn(time.Minute))
	p.account = w

	b := &sshBackend{provisioner: p, cleanup: &SSHRuntimeCleanupData{SessionDir: dir}}
	inst = &Instance{Title: "t", backend: b, started: true, Host: "box1", Tabs: []*Tab{newRemoteAgentTab()}}
	attachStoppableAgent(t, inst, false)
	return inst, dir, filepath.Join(acct.Dir, ".credentials.json")
}

// W8.5 x W7.3: a preserving archive keeps the workspace on its host, but not the
// synced credentials — and a refresh the agent wrote there is written back first.
func TestArchivePreserveRemovesSyncedAccountAfterWritingItBack(t *testing.T) {
	wholeCopySync(t)
	inst, dir, registryCred := preservedSessionWithAccount(t, nil)
	require.DirExists(t, filepath.Join(dir, "account"), "premise: the account is synced")
	// The agent rotated its token on the host before the archive.
	rotated := fakeClaudeCred("rotated-before-archive", "acct-A")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "account", ".credentials.json"), []byte(rotated), 0o600))

	loc, err := inst.ArchiveSandboxPreserving()
	require.NoError(t, err)
	assert.Equal(t, dir, loc.Dir)

	assert.FileExists(t, filepath.Join(dir, "workspace", "work.txt"), "the workspace is preserved intact")
	assert.NoDirExists(t, filepath.Join(dir, "account"), "an archive that keeps the workspace must not keep the credentials")
	got, _ := os.ReadFile(registryCred)
	assert.Equal(t, rotated, string(got), "the refresh is written back before the credentials are removed")
	assert.NotNil(t, inst.ArchivedWorkspace(), "the row records where the workspace lives")
}

// Best-effort, like the reap: a host that cannot be reached for the write-back
// never blocks the archive.
func TestArchivePreserveSucceedsWhenTheAccountTeardownFails(t *testing.T) {
	inst, _, _ := preservedSessionWithAccount(t, nil)
	b := inst.currentBackend().(*sshBackend)
	b.provisioner.runCommandFn = func(time.Duration, string, io.Reader, bool) ([]byte, error) {
		return nil, errors.New("ssh: connection refused")
	}
	loc, err := inst.ArchiveSandboxPreserving()
	require.NoError(t, err, "a failed account teardown must not block the archive")
	assert.NotEmpty(t, loc.Dir)
	assert.NotNil(t, inst.ArchivedWorkspace())
}

// Codex on the #8236 credential review: a provisioner rebuilt after a daemon
// restart carries no spec.InjectedEnv — durable records persist the injected
// NAMES, never the values — so the env-file delete cannot gate on the set
// being in memory. Archiving a restored session must still remove the
// plaintext file the original provision staged.
func TestArchivePreserveRemovesInjectedEnvFileAfterRestart(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "af-remote.env")
	require.NoError(t, os.WriteFile(envFile, []byte("NPM_TOKEN=op-value\n"), 0o600))

	// The restored shape: sessionDir and the cleanup row survived the
	// restart; spec.InjectedEnv is empty.
	p := &sandboxProvisioner{sessionDir: dir}
	p.runCommandFn = func(d time.Duration, script string, stdin io.Reader, combined bool) ([]byte, error) {
		return localShell{}.Run(d, script, stdin, combined)
	}
	b := &sshBackend{provisioner: p, cleanup: &SSHRuntimeCleanupData{SessionDir: dir}}
	inst := &Instance{Title: "t", backend: b, started: true, Tabs: []*Tab{newRemoteAgentTab()}}
	attachStoppableAgent(t, inst, false)

	require.Empty(t, p.spec.InjectedEnv, "premise: the restored provisioner carries no injected values")
	loc, err := inst.ArchiveSandboxPreserving()
	require.NoError(t, err)
	assert.Equal(t, dir, loc.Dir)
	assert.NoFileExists(t, envFile, "the plaintext env file must not survive the archive")
}

// A session with no synced account is archived exactly as before — the only
// remote command the archive issues is the unconditional af-remote.env rm
// (a no-op for a session that injected nothing).
func TestArchivePreserveWithoutAnAccountTouchesNoAccountState(t *testing.T) {
	dir := t.TempDir()
	var scripts []string
	p := &sandboxProvisioner{sessionDir: dir, runCommandFn: func(_ time.Duration, script string, _ io.Reader, _ bool) ([]byte, error) {
		scripts = append(scripts, script)
		return nil, nil
	}}
	b := &sshBackend{provisioner: p, cleanup: &SSHRuntimeCleanupData{SessionDir: dir}}
	inst := &Instance{Title: "t", backend: b, started: true, Tabs: []*Tab{newRemoteAgentTab()}}
	attachStoppableAgent(t, inst, false)
	_, err := inst.ArchiveSandboxPreserving()
	require.NoError(t, err)
	require.Len(t, scripts, 1, "no account teardown may run — only the env-file rm")
	require.Contains(t, scripts[0], "af-remote.env", "the one permitted command is the env-file removal")
}
