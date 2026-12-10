package session

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// W1.4: the agent-server launch prefers a systemd-run --user scope where a
// user manager answers (probed, never assumed), falls back to setsid where it
// exists and to nohup-only where it does not, and every arm must still report
// the agent-server's own PID.
func TestStartAgentServerDetachesWithSystemdOrSetsidWhenAvailable(t *testing.T) {
	var launch string
	p := &sandboxProvisioner{runCommandFn: func(_ time.Duration, script string, _ io.Reader, _ bool) ([]byte, error) {
		launch = script
		return []byte("4242\n"), nil
	}}
	w := &sandboxWorkspace{shell: p, SessionDir: "/d", spec: ProvisionSpec{Title: "s"}}
	require.NoError(t, w.startAgentServer(time.Second))
	assert.Contains(t, launch, "systemd-run --user --scope", "the scope is the preferred detach")
	assert.Contains(t, launch, "$rt/systemd/private", "the systemd user manager must be probed, not assumed")
	assert.Contains(t, launch, "command -v systemd-run", "systemd-run must be probed, not assumed")
	assert.Contains(t, launch, "command -v setsid", "setsid must be probed, not assumed (macOS has none)")
	assert.Contains(t, launch, "nohup $d ", "the detach prefix rides in front of the agent-server")
	assert.Less(t, strings.Index(launch, "systemd-run --user"), strings.Index(launch, "command -v setsid"),
		"the scope arm precedes the setsid fallback")
	// The scope child reports its own pid through the pidfile; the script's
	// final word is the single pid either arm produced.
	assert.Contains(t, launch, `exec nohup "$@"`)
	assert.True(t, strings.HasSuffix(launch, `echo "$af_pid"`), "one pid is reported no matter the arm: %s", launch)
	assert.NotContains(t, launch, "echo $!", "the scope arm's $! would name systemd-run, never af")
	assert.Equal(t, "4242", w.RemotePID)
}

// A scope launch that was accepted but never reports its pid must not leave an
// untracked child: the half-written record and systemd-run itself are killed
// and the launch refuses rather than fall through to setsid beside it.
func TestStartAgentServerSystemdArmRefusesAnUnprovenScope(t *testing.T) {
	var launch string
	p := &sandboxProvisioner{runCommandFn: func(_ time.Duration, script string, _ io.Reader, _ bool) ([]byte, error) {
		launch = script
		return []byte("4242\n"), nil
	}}
	w := &sandboxWorkspace{shell: p, SessionDir: "/d", spec: ProvisionSpec{Title: "s"}}
	require.NoError(t, w.startAgentServer(time.Second))
	assert.Contains(t, launch, `kill -9 "$sd"`, "a scope whose reporter never fired is torn down")
	assert.Contains(t, launch, "exit 1", "an unproven scope pid refuses the launch")
	assert.Contains(t, launch, ".tmp", "the pid file is published by rename, so a torn child never looks complete")
}

// The detach prefix, run through a real POSIX shell, must report the PID of the
// process that carries the agent-server's argv — the reap-side identity check
// depends on it.
func TestSetsidDetachPrefixKeepsTheReportedPID(t *testing.T) {
	if _, err := os.Stat("/proc/self/cmdline"); err != nil {
		t.Skip("needs /proc")
	}
	out, err := exec.Command("sh", "-c",
		`d=; if command -v setsid >/dev/null 2>&1; then d=setsid; fi; nohup $d sleep 30 >/dev/null 2>&1 </dev/null & echo $!`).Output()
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	require.Eventually(t, func() bool {
		cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		return err == nil && strings.HasPrefix(string(cmdline), "sleep\x00")
	}, 3*time.Second, 20*time.Millisecond, "the reported PID must be the exec'd process, not a wrapper")
}

// capturedLaunch returns the launch script startAgentServer generated, with a
// fake `af` script (which execs a harmless sleep) in place of the staged
// binary so a real shell can run the script end to end.
func capturedLaunch(t *testing.T, sessionDir string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, sshAfBinaryName), []byte("#!/bin/sh\nexec sleep 30\n"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, sshIdentityEnvName), []byte("AF_TOKEN_REF='ref'\n"), 0600))
	p := &sandboxProvisioner{runCommandFn: func(_ time.Duration, _ string, _ io.Reader, _ bool) ([]byte, error) {
		return []byte("1\n"), nil
	}}
	w := &sandboxWorkspace{shell: p, SessionDir: sessionDir, spec: ProvisionSpec{Title: "s"}}
	require.NoError(t, w.startAgentServer(time.Second))
	require.NotEmpty(t, w.launchScript)
	return w.launchScript
}

// The generated launch, run through a real shell against a fake systemd
// user manager + systemd-run, must report the pid of the process systemd-run
// forked — the value a `$!` on systemd-run could never name.
func TestSystemdScopeLaunchReportsTheForkedChildsPID(t *testing.T) {
	if _, err := os.Stat("/proc/self/cmdline"); err != nil {
		t.Skip("needs /proc")
	}
	runtimeDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(runtimeDir, "systemd"), 0755))
	sock, err := net.Listen("unix", filepath.Join(runtimeDir, "systemd", "private"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sock.Close() })
	// A stand-in systemd-run: skip its own flags up to `--`, then fork+exec the
	// command and wait for it — the semantics --scope has.
	shimDir := t.TempDir()
	shim := "#!/bin/sh\nwhile [ \"$1\" != \"--\" ]; do shift; done; shift\n\"$@\" &\nc=$!\nwait \"$c\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(shimDir, "systemd-run"), []byte(shim), 0755))

	sessionDir := t.TempDir()
	launch := capturedLaunch(t, sessionDir)

	cmd := exec.Command("sh", "-c", launch)
	cmd.Dir = sessionDir
	cmd.Env = append(os.Environ(),
		"PATH="+shimDir+":"+os.Getenv("PATH"),
		"XDG_RUNTIME_DIR="+runtimeDir,
		"HOME="+sessionDir)
	out, err := cmd.Output()
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	require.Eventually(t, func() bool {
		cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		return err == nil && strings.HasPrefix(string(cmdline), "sleep\x00")
	}, 5*time.Second, 20*time.Millisecond,
		"the reported pid must be the scope child (the exec'd af), not the launching shell or systemd-run")
	require.NoFileExists(t, filepath.Join(sessionDir, "agent-server.launch-pid"),
		"the launch consumes its scratch pidfile")
}

// With no user-manager socket answering for the uid the generated launch must
// take the setsid arm even where systemd-run exists: the probe is on the
// socket, not the binary. The fake `id` keeps the lookup off the real
// /run/user so the arm taken is deterministic on any host.
func TestLaunchFallsBackToSetsidWithoutAUserManagerSocket(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("needs setsid")
	}
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("needs /proc")
	}
	shimDir := t.TempDir()
	// systemd-run exists but must never be invoked (no user manager socket).
	require.NoError(t, os.WriteFile(filepath.Join(shimDir, "systemd-run"), []byte("#!/bin/sh\necho INVOKED >&2\nexit 99\n"), 0755))
	// A uid whose /run/user entry cannot exist, so the fallback lookup misses too.
	require.NoError(t, os.WriteFile(filepath.Join(shimDir, "id"), []byte("#!/bin/sh\nif [ \"$1\" = \"-u\" ]; then echo 499999; else exec /usr/bin/id \"$@\"; fi\n"), 0755))

	sessionDir := t.TempDir()
	launch := capturedLaunch(t, sessionDir)

	cmd := exec.Command("sh", "-c", launch)
	cmd.Dir = sessionDir
	cmd.Env = append(os.Environ(),
		"PATH="+shimDir+":"+os.Getenv("PATH"),
		"XDG_RUNTIME_DIR="+t.TempDir(),
		"HOME="+sessionDir)
	out, err := cmd.Output()
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	require.Eventually(t, func() bool {
		cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		return err == nil && strings.HasPrefix(string(cmdline), "sleep\x00")
	}, 5*time.Second, 20*time.Millisecond, "the setsid arm ran the inner command")
	// The setsid arm's process is its own session leader — the detach the
	// systemd-less host relies on.
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	require.NoError(t, err)
	fields := strings.Fields(string(stat[strings.LastIndex(string(stat), ")")+1:]))
	// Past comm: state, ppid, pgrp, session — the session field must be the pid.
	require.GreaterOrEqual(t, len(fields), 4)
	assert.Equal(t, strconv.Itoa(pid), fields[3], "the setsid arm's pid is its own session id")
}
