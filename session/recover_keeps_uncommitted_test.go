package session

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// keptWorkspaceRow is a Lost ssh row whose host still answers and holds the
// workspace a signal kept (#8737), with no agent-server to push it: host
// answers each script, and reaps counts the replacement's reap of it.
func keptWorkspaceRow(t *testing.T, host func(script string) ([]byte, error)) (*Instance, *int) {
	t.Helper()
	reaps := 0
	p := &sandboxProvisioner{sessionDir: "/home/u/.af-sessions/s", runCommandFn: func(_ time.Duration, script string, _ io.Reader, _ bool) ([]byte, error) {
		return host(script)
	}}
	fake := fakeRuntime{res: ProvisionResult{
		Backend:  NewFakeBackend(),
		Endpoint: &AgentServerEndpoint{URL: "http://127.0.0.1:9", Token: "tok"},
		Teardown: func() error { return nil },
	}}
	prev := runtimeRegistry[BackendSSH]
	runtimeRegistry[BackendSSH] = func() Runtime { return fake }
	t.Cleanup(func() { runtimeRegistry[BackendSSH] = prev })
	i := &Instance{
		Title: "s", Path: t.TempDir(), Branch: "root/s",
		backend: &sshBackend{provisioner: p}, started: true, liveness: LiveLost,
	}
	i.runtimeTeardown = func() error { reaps++; return nil }
	return i, &reaps
}

// Replacing a sandbox whose kept workspace holds work origin lacks deletes it,
// so it is refused unless the operator forced the replacement, and the refusal
// names the exact command. A host that may still hold it and does not answer
// refuses too; a clean or gone workspace is replaced as before.
func TestRecoverRefusesToReapAKeptWorkspaceWithUnsavedWork(t *testing.T) {
	answer := func(lines ...string) func(string) ([]byte, error) {
		return func(string) ([]byte, error) {
			return []byte(strings.Join(append(lines, keptWorkMarker), "\n") + "\n"), nil
		}
	}
	for name, host := range map[string]func(string) ([]byte, error){
		"uncommitted": answer("UNCOMMITTED /home/u/.af-sessions/s/s-wt"),
		"unpushed":    answer("UNPUSHED /home/u/.af-sessions/s/s-wt 2"),
		"stashed":     answer("STASHED /home/u/.af-sessions/s/workspace"),
		"unreadable":  answer("UNREADABLE /home/u/.af-sessions/s/s-wt"),
	} {
		i, reaps := keptWorkspaceRow(t, host)
		err := recoverSandbox(i)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), strings.ToUpper(name), name)
		assert.Contains(t, err.Error(), "af sessions restore --repo", name)
		assert.Contains(t, err.Error(), "--force-reap -- s", name)
		assert.Zero(t, *reaps, "%s: the kept workspace is not reaped", name)
	}

	var asked string
	i, reaps := keptWorkspaceRow(t, func(script string) ([]byte, error) {
		asked = script
		return []byte("ssh: connect to host h: Connection timed out"), errors.New("exit status 255")
	})
	err := recoverSandbox(i)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "may pass once the host answers")
	assert.Zero(t, *reaps)
	for _, readOnly := range []string{"status --porcelain", "--not --remotes", "refs/stash"} {
		assert.Contains(t, asked, readOnly)
	}

	// Past the guard, this fixture's placement check refuses before any reap,
	// so "replaced as before" is: the guard lets the replacement through.
	passes := func(name string, i *Instance) {
		t.Helper()
		if err := i.refuseReplacingUnsavedWork(); err != nil {
			t.Fatalf("%s: the guard refused: %v", name, err)
		}
	}
	i, _ = keptWorkspaceRow(t, answer("UNCOMMITTED /x"))
	i.SetForceSandboxReplacement(true)
	passes("--force-reap", i)
	i, _ = keptWorkspaceRow(t, answer())
	passes("clean", i)
	i, _ = keptWorkspaceRow(t, answer("GONE"))
	passes("gone", i)
	i, _ = keptWorkspaceRow(t, nil)
	reapedP := i.backend.(*sshBackend).provisioner
	reapedP.reaped = true
	passes("already reaped", i)
}

// The host check itself, run with sh over a real clone with a session
// worktree: each kind of unsaved work is reported, a clean tree reports
// nothing, and a missing workspace reports GONE.
func TestKeptWorkScriptReadsARealWorkspace(t *testing.T) {
	run := func(sessionDir string) string {
		t.Helper()
		out, err := exec.Command("sh", "-c", keptWorkScript(sessionDir)).CombinedOutput()
		require.NoError(t, err, "%s", out)
		require.Contains(t, string(out), keptWorkMarker)
		return string(out)
	}
	origin := initInPlaceRepo(t, "main")
	sessionDir := t.TempDir()
	clone := filepath.Join(sessionDir, sshWorkspaceSubdir)
	gitOut(t, sessionDir, "clone", "-q", origin, clone)
	wt := filepath.Join(sessionDir, "s-wt")
	gitOut(t, clone, "worktree", "add", "-q", "-b", "af/s", wt)
	require.Equal(t, keptWorkMarker, strings.TrimSpace(run(sessionDir)), "a clean workspace reports nothing")

	require.NoError(t, os.WriteFile(filepath.Join(wt, "new.txt"), []byte("x"), 0o644))
	assert.Contains(t, run(sessionDir), "UNCOMMITTED "+wt)

	gitOut(t, wt, "add", "new.txt")
	gitOut(t, wt, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "local")
	out := run(sessionDir)
	assert.NotContains(t, out, "UNCOMMITTED")
	assert.Contains(t, out, "UNPUSHED "+wt+" 1")

	require.NoError(t, os.WriteFile(filepath.Join(wt, "new.txt"), []byte("y"), 0o644))
	gitOut(t, wt, "-c", "user.email=t@t", "-c", "user.name=t", "stash", "-q")
	assert.Contains(t, run(sessionDir), "STASHED "+clone)

	assert.Contains(t, run(filepath.Join(t.TempDir(), "gone")), "GONE")
}
