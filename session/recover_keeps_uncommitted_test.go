package session

import (
	"context"
	"errors"
	"fmt"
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
		"uncommitted":       answer("UNCOMMITTED /home/u/.af-sessions/s/s-wt"),
		"unpushed":          answer("UNPUSHED /home/u/.af-sessions/s/s-wt 2"),
		"stashed":           answer("STASHED /home/u/.af-sessions/s/workspace"),
		"unreadable":        answer("UNREADABLE /home/u/.af-sessions/s/s-wt"),
		"unpushed-branches": answer("UNPUSHED-BRANCHES /home/u/.af-sessions/s/workspace 1"),
	} {
		i, reaps := keptWorkspaceRow(t, host)
		err := recoverSandbox(i)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), name+" /home/u/.af-sessions/s/", name)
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
	assert.ErrorIs(t, err, ErrKeptWorkspaceUnanswered, "a host that does not answer is a wait, not a failed attempt")
	assert.Zero(t, *reaps)
	for _, readOnly := range []string{"status --porcelain", "--not --remotes", "refs/stash"} {
		assert.Contains(t, asked, readOnly)
	}

	// The check's own budget, named when it runs out.
	i, _ = keptWorkspaceRow(t, func(string) ([]byte, error) {
		return nil, fmt.Errorf("ssh timed out after 2m0s: %w", context.DeadlineExceeded)
	})
	err = i.refuseReplacingUnsavedWork()
	assert.ErrorIs(t, err, ErrKeptWorkspaceUnanswered)
	assert.Contains(t, err.Error(), "ran out of time after")

	// What the host prints is sanitized and capped; a line the check does not
	// know is not an answer.
	var lines []string
	for n := range 20 {
		lines = append(lines, fmt.Sprintf("UNCOMMITTED /wt%d\x1b[31m", n))
	}
	i, _ = keptWorkspaceRow(t, answer(append(lines, "fatal: detected dubious ownership")...))
	err = i.refuseReplacingUnsavedWork()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "\x1b", "control sequences never reach a terminal")
	assert.NotContains(t, err.Error(), "dubious ownership")
	assert.Equal(t, keptWorkFoundCap, strings.Count(err.Error(), "uncommitted /wt"))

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

	// ssh's own warning on a clean, pushed workspace is no reason to refuse
	// (#8741 review): the check reads stdout alone and skips what it does not
	// know.
	var combined []bool
	i, _ = keptWorkspaceRow(t, nil)
	i.backend.(*sshBackend).provisioner.runCommandFn = func(_ time.Duration, _ string, _ io.Reader, c bool) ([]byte, error) {
		combined = append(combined, c)
		return []byte("** WARNING: connection is not using a post-quantum key exchange algorithm.\n" + keptWorkMarker + "\n"), nil
	}
	passes("ssh warning", i)
	assert.Equal(t, []bool{false}, combined, "the check reads stdout only")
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
	wt, err := filepath.EvalSymlinks(wt) // the script names worktrees as git lists them: resolved
	require.NoError(t, err)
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

	// A commit on a branch nobody has checked out counts too.
	gitOut(t, clone, "branch", "side", "af/s")
	gitOut(t, wt, "reset", "-q", "--hard", "HEAD~1")
	gitOut(t, clone, "stash", "clear")
	out = run(sessionDir)
	assert.NotContains(t, out, "UNPUSHED "+wt)
	assert.Contains(t, out, "UNPUSHED-BRANCHES "+clone+" 1")

	assert.Contains(t, run(filepath.Join(t.TempDir(), "gone")), "GONE")
}
