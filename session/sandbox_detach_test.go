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

	"github.com/sachiniyer/agent-factory/internal/remoteenv"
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
	assert.Contains(t, launch, "$_af_rt/systemd/private", "the systemd user manager must be probed, not assumed")
	assert.Contains(t, launch, "command -v systemd-run", "systemd-run must be probed, not assumed")
	// The scope arm also requires linger: a non-lingering user manager dies
	// ~10s after the uid's last logind session closes — taking the scope with
	// it — so the marker file or `loginctl ... Linger=yes` must answer.
	assert.Contains(t, launch, "/var/lib/systemd/linger/", "the scope arm must be gated on linger")
	assert.Contains(t, launch, "loginctl show-user -p Linger", "the linger proof is marker-file OR loginctl")
	assert.Contains(t, launch, `= "Linger=yes"`, "the loginctl half asks for an affirmative answer")
	// systemd 258 expands $-words in the child argv by default — the pidfile
	// reporter's `$$` must be defended with --expand-environment=no where the
	// installed systemd-run knows it (feature-detected via --help).
	assert.Contains(t, launch, "--expand-environment=no", "the scope arm defends the payload against expansion")
	assert.Contains(t, launch, "systemd-run --help", "the option is feature-detected, not assumed")
	assert.Contains(t, launch, "command -v setsid", "setsid must be probed, not assumed (macOS has none)")
	assert.Contains(t, launch, "nohup $_af_d ", "the detach prefix rides in front of the agent-server")
	assert.Less(t, strings.Index(launch, "systemd-run --user"), strings.Index(launch, "command -v setsid"),
		"the scope arm precedes the setsid fallback")
	// The scope child reports its own pid through the pidfile; the script's
	// final word is the single pid either arm produced.
	assert.Contains(t, launch, `exec nohup "$@"`)
	assert.True(t, strings.HasSuffix(launch, `echo "$_af_pid"`), "one pid is reported no matter the arm: %s", launch)
	assert.NotContains(t, launch, "echo $!", "the scope arm's $! would name systemd-run, never af")
	assert.Equal(t, "4242", w.RemotePID)
}

// #8236 + W14: the injected env file is sourced INSIDE the detached child's
// own command — a `sh -c` preamble wrapped around the filtered agent-server
// argv — because a `systemd-run --user --scope` unit does not reliably
// inherit the launcher's environment (and whatever it does carry sits in the
// unit's serialized Environment, readable over the user's D-Bus). Inside the
// child the source reaches the agent-server identically under BOTH arms and
// never enters the launching script's environment at all. The replay below
// runs the child's own preamble in a real shell.
func TestInjectedNameSurvivesTheLaunchPreamble(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "af-remote.env")
	require.NoError(t, os.WriteFile(envFile, []byte("d=operator-value\n"), 0o600))
	identityFile := filepath.Join(dir, sshIdentityEnvName)
	require.NoError(t, os.WriteFile(identityFile, []byte("AF_TOKEN_REF='ref'\n"), 0o600))

	var launch string
	p := &sandboxProvisioner{runCommandFn: func(_ time.Duration, script string, _ io.Reader, _ bool) ([]byte, error) {
		launch = script
		return []byte("4242\n"), nil
	}}
	w := &sandboxWorkspace{shell: p, SessionDir: dir, spec: ProvisionSpec{Title: "s",
		InjectedEnv: []remoteenv.Var{{Entry: remoteenv.Entry{Name: "d", Source: remoteenv.SourceFile}, Value: "operator-value"}}}}
	require.NoError(t, w.startAgentServer(time.Second))

	// Both detach arms carry the same child argv, so the inner source lands
	// under the systemd scope AND the setsid fallback — and the env path's
	// first mention sits after the scope arm's exec, i.e. inside the child
	// argv: the launching script itself never sources the file (a scope unit
	// could not see it and would have serialized it for the D-Bus anyway).
	preamble := "set -a && . " + shellQuote(w.RemoteEnvPath()) + " && set +a || exit 1; " +
		"set -a && . " + shellQuote(w.IdentityEnvPath()) + " && set +a || exit 1; exec \"$@\""
	child := "sh -c " + shellQuote(preamble) + " sh "
	assert.Equal(t, 2, strings.Count(launch, child), "the injected-env child wrap must ride BOTH detach arms")
	firstEnv := strings.Index(launch, "af-remote.env")
	require.NotEqual(t, -1, firstEnv)
	assert.Greater(t, firstEnv, strings.Index(launch, `exec nohup "$@"`),
		"the env path's first mention must be inside the detached child's argv, not an outer-script source")

	// Replay the child's own preamble in a real shell with $@ = env: the
	// injected name reaches the exec'd process's environment, and the
	// identity file re-sourced after it still lands its pins.
	out, err := exec.Command("sh", "-c", child+"env").Output()
	require.NoError(t, err)
	assert.Contains(t, string(out), "d=operator-value\n",
		"the injected name must reach the detached child's environment")
	assert.Contains(t, string(out), "AF_TOKEN_REF=ref\n",
		"the identity re-source after the injected file must still land af's pins")

	// Scratch stays namespaced: nothing in the launcher may collide with an
	// injectable name if a future change ever sources inside it again.
	const scratch = `_af_d=; if command -v setsid >/dev/null 2>&1; then _af_d=setsid; fi`
	assert.Contains(t, launch, scratch, "the setsid scratch stays namespaced so injection can never collide with it")
	for _, frag := range []string{"_af_pid=", "_af_expected=", "_af_uid=", "_af_rt=", "_af_sd=", "_af_n=", "_af_i=", "_af_left", "_af_f in", "_af_tp=", "_af_s=$(cat", "_af_linger=", "_af_nx=", "_af_h=$("} {
		assert.Contains(t, launch, frag, "every launch scratch must be namespaced: %s", frag)
	}
}

// A scope launch that was accepted but never reports its pid must not leave an
// untracked child: the half-written record, the forked child and systemd-run
// itself are all reached — the child through a cancel sentinel it re-checks
// after publishing, and through a re-read of BOTH pidfile spellings gated by
// an argv-element identity check (never a bare kill of a number a file held)
// — and the launch refuses rather than fall through to setsid beside it.
func TestStartAgentServerSystemdArmRefusesAnUnprovenScope(t *testing.T) {

	var launch string
	p := &sandboxProvisioner{runCommandFn: func(_ time.Duration, script string, _ io.Reader, _ bool) ([]byte, error) {
		launch = script
		return []byte("4242\n"), nil
	}}
	w := &sandboxWorkspace{shell: p, SessionDir: "/d", spec: ProvisionSpec{Title: "s"}}
	require.NoError(t, w.startAgentServer(time.Second))
	assert.Contains(t, launch, `kill -9 "$_af_sd"`, "a scope whose reporter never fired is torn down")
	assert.Contains(t, launch, "exit 1", "an unproven scope pid refuses the launch")
	assert.Contains(t, launch, ".tmp", "the pid file is published by rename, so a torn child never looks complete")
	assert.Contains(t, launch, "launch-pid-cancel.'$$", "a per-attempt cancel sentinel stops a forked-but-unscheduled child")
	assert.Contains(t, launch, `[ ! -f "$1" ]`, "the child re-checks the sentinel after the mv, before the exec")
	assert.Contains(t, launch, "owns()", "the teardown's kill is session-identity checked, never a bare kill of a file's number")
	assert.Contains(t, launch, "grep -qxF", "the identity is an exact argv ELEMENT, not a substring")
	// The teardown re-reads both spellings — a child mv'd between the success
	// check and the teardown is named by the pidfile, one still mid-echo by
	// the tmp, and only systemd-run's own kill is unguarded.
	assert.Contains(t, launch, "for _af_f in ")

}

// The detach prefix, run through a real POSIX shell, must report the PID of the
// process that carries the agent-server's argv — the reap-side identity check
// depends on it.
func TestSetsidDetachPrefixKeepsTheReportedPID(t *testing.T) {
	if _, err := os.Stat("/proc/self/cmdline"); err != nil {
		t.Skip("needs /proc")
	}
	out, err := exec.Command("sh", "-c",
		`_af_d=; if command -v setsid >/dev/null 2>&1; then _af_d=setsid; fi; nohup $_af_d sleep 30 >/dev/null 2>&1 </dev/null & echo $!`).Output()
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

// fakeSystemdRun writes a systemd-run stand-in into a fresh dir and returns
// its dir plus the file the shim records its whole argv into. --help answers
// helpBody (so a test controls whether --expand-environment= is advertised);
// otherwise the shim records the argv, skips its flags to `--`, then
// fork+execs the command and waits — the semantics --scope has.
func fakeSystemdRun(t *testing.T, helpBody string) (string, string) {
	t.Helper()
	shimDir := t.TempDir()
	argvFile := filepath.Join(shimDir, "argv")
	shim := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--help\" ]; then printf '%s\\n' '" + helpBody + "'; exit 0; fi\n" +
		"printf '%s\\n' \"$@\" > '" + argvFile + "'\n" +
		"while [ \"$1\" != \"--\" ]; do shift; done; shift\n" +
		"\"$@\" &\nc=$!\nwait \"$c\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(shimDir, "systemd-run"), []byte(shim), 0755))
	return shimDir, argvFile
}

// fakeLinger mints the marker file the launch's linger proof accepts; the
// AF_LINGER_FILE override keeps the check off the real /var/lib/systemd.
func fakeLinger(t *testing.T) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "linger-marker")
	require.NoError(t, os.WriteFile(f, []byte(""), 0644))
	return f
}

// fakeSystemdRuntime points a fake user manager's private socket at a new dir.
func fakeSystemdRuntime(t *testing.T) string {
	t.Helper()
	runtimeDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(runtimeDir, "systemd"), 0755))
	sock, err := net.Listen("unix", filepath.Join(runtimeDir, "systemd", "private"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sock.Close() })
	return runtimeDir
}

// The generated launch, run through a real shell against a fake systemd
// user manager + systemd-run, must report the pid of the process systemd-run
// forked — the value a `$!` on systemd-run could never name.
func TestSystemdScopeLaunchReportsTheForkedChildsPID(t *testing.T) {
	if _, err := os.Stat("/proc/self/cmdline"); err != nil {
		t.Skip("needs /proc")
	}
	runtimeDir := fakeSystemdRuntime(t)
	shimDir, argvFile := fakeSystemdRun(t, "systemd-run: --expand-environment=")

	sessionDir := t.TempDir()
	launch := capturedLaunch(t, sessionDir)

	cmd := exec.Command("sh", "-c", launch)
	cmd.Dir = sessionDir
	cmd.Env = append(os.Environ(),
		"PATH="+shimDir+":"+os.Getenv("PATH"),
		"XDG_RUNTIME_DIR="+runtimeDir,
		"AF_LINGER_FILE="+fakeLinger(t),
		"HOME="+sessionDir)
	out, err := cmd.Output()
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	require.FileExists(t, argvFile,
		"the scope arm must have run — a silent setsid fallback would make every assertion below vacuous")
	require.Eventually(t, func() bool {
		cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		return err == nil && strings.HasPrefix(string(cmdline), "sleep\x00")
	}, 5*time.Second, 20*time.Millisecond,
		"the reported pid must be the scope child (the exec'd af), not the launching shell or systemd-run")
	require.NoFileExists(t, filepath.Join(sessionDir, "agent-server.launch-pid"),
		"the launch consumes its scratch pidfile")
}

// The scope child keeps its `$$` payload only where systemd's expansion is
// off: the flag must reach systemd-run's argv exactly when the installed
// binary's --help advertises it — omitted entirely on a pre-254 systemd-run
// that would reject an unknown option.
func TestSystemdScopeLaunchPassesExpandEnvironmentOff(t *testing.T) {
	for _, tc := range []struct {
		name    string
		help    string
		wantArg bool
	}{
		{"flag advertised", "run: --expand-environment=BOOL", true},
		{"flag unknown", "run: --user --scope", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := os.Stat("/proc/self/cmdline"); err != nil {
				t.Skip("needs /proc")
			}
			runtimeDir := fakeSystemdRuntime(t)
			shimDir, argvFile := fakeSystemdRun(t, tc.help)

			sessionDir := t.TempDir()
			launch := capturedLaunch(t, sessionDir)

			cmd := exec.Command("sh", "-c", launch)
			cmd.Dir = sessionDir
			cmd.Env = append(os.Environ(),
				"PATH="+shimDir+":"+os.Getenv("PATH"),
				"XDG_RUNTIME_DIR="+runtimeDir,
				"AF_LINGER_FILE="+fakeLinger(t),
				"HOME="+sessionDir)
			out, err := cmd.Output()
			require.NoError(t, err)
			pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
			require.NoError(t, err)
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			// The scope arm was taken only if the shim recorded an argv.
			argv, err := os.ReadFile(argvFile)
			require.NoError(t, err, "the scope arm never ran")
			assert.Equal(t, tc.wantArg, strings.Contains(string(argv), "--expand-environment=no"),
				"systemd-run argv:\n%s", argv)
			// And whatever the flag state, the reporter still published the
			// child's own pid.
			require.Eventually(t, func() bool {
				cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
				return err == nil && strings.HasPrefix(string(cmdline), "sleep\x00")
			}, 5*time.Second, 20*time.Millisecond, "the reported pid is the scope child")
		})
	}
}

// A host whose user manager answers but will NOT linger must not take the
// scope arm: logind stops user@UID ~10s after the last session closes — the
// teardown the whole detach exists to survive — so the socket answering is
// not enough. No linger marker and no Linger=yes answer means setsid.
func TestLaunchFallsBackToSetsidWithoutLinger(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("needs setsid")
	}
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("needs /proc")
	}
	runtimeDir := fakeSystemdRuntime(t) // the socket answers; linger does not
	shimDir, argvFile := fakeSystemdRun(t, "run: --expand-environment=")
	// loginctl answers nothing — no Linger=yes and no marker (AF_LINGER_FILE
	// points at a file that does not exist).
	require.NoError(t, os.WriteFile(filepath.Join(shimDir, "loginctl"), []byte("#!/bin/sh\nexit 1\n"), 0755))

	sessionDir := t.TempDir()
	launch := capturedLaunch(t, sessionDir)

	cmd := exec.Command("sh", "-c", launch)
	cmd.Dir = sessionDir
	cmd.Env = append(os.Environ(),
		"PATH="+shimDir+":"+os.Getenv("PATH"),
		"XDG_RUNTIME_DIR="+runtimeDir,
		"AF_LINGER_FILE="+filepath.Join(t.TempDir(), "no-such-linger-marker"),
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
	_, statErr := os.Stat(argvFile)
	assert.True(t, os.IsNotExist(statErr), "a non-lingering host must never invoke systemd-run")
	// And the fallback is still a real detach: its own session leader.
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	require.NoError(t, err)
	fields := strings.Fields(string(stat[strings.LastIndex(string(stat), ")")+1:]))
	require.GreaterOrEqual(t, len(fields), 4)
	assert.Equal(t, strconv.Itoa(pid), fields[3], "the fallback pid is its own session id")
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
	// The marker file — not stderr, which the caller never sees — is the
	// proof: the assertions below pass identically whether or not the shim
	// ran unless its execution leaves evidence.
	invoked := filepath.Join(shimDir, "invoked")
	require.NoError(t, os.WriteFile(filepath.Join(shimDir, "systemd-run"),
		[]byte("#!/bin/sh\necho ran > '"+invoked+"'\nexit 99\n"), 0755))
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
	assert.NoFileExists(t, invoked, "with no user-manager socket the systemd arm must not even probe systemd-run")
	// The setsid arm's process is its own session leader — the detach the
	// systemd-less host relies on.
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	require.NoError(t, err)
	fields := strings.Fields(string(stat[strings.LastIndex(string(stat), ")")+1:]))
	// Past comm: state, ppid, pgrp, session — the session field must be the pid.
	require.GreaterOrEqual(t, len(fields), 4)
	assert.Equal(t, strconv.Itoa(pid), fields[3], "the setsid arm's pid is its own session id")
}

// The refusal path, driven for real: the shim forks the payload child but
// holds it off the CPU for a second, so the pidfile poll expires while a
// LIVE, never-yet-scheduled scope child exists — the forked-child case a
// bare `kill -9 "$_af_sd"` could never reach (killing the systemd-run client
// does not propagate into the scope). The launch must refuse AND no process
// naming this session dir may be left standing: the straggler either found
// the cancel sentinel or was identity-killed off the pidfile it published.
func TestSystemdArmTeardownLeavesNoSurvivingChild(t *testing.T) {
	if _, err := os.Stat("/proc/self/cmdline"); err != nil {
		t.Skip("needs /proc")
	}
	runtimeDir := fakeSystemdRuntime(t)
	shimDir := t.TempDir()
	// systemd-run: linger/expand probes pass through, then it forks the real
	// payload — behind a 1s delay so the poll expires with the child forked
	// but not yet run — and stays alive waiting for it (sd_live stays true,
	// which is what selects the refusal branch over the clean one).
	shim := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--help\" ]; then exit 0; fi\n" +
		"while [ \"$1\" != \"--\" ]; do shift; done; shift\n" +
		"sh -c 'sleep 1; exec \"$@\"' delayed \"$@\" &\n" +
		"wait \"$!\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(shimDir, "systemd-run"), []byte(shim), 0755))

	sessionDir := t.TempDir()
	launch := capturedLaunch(t, sessionDir)

	cmd := exec.Command("sh", "-c", launch)
	cmd.Dir = sessionDir
	cmd.Env = append(os.Environ(),
		"PATH="+shimDir+":"+os.Getenv("PATH"),
		"XDG_RUNTIME_DIR="+runtimeDir,
		"AF_LINGER_FILE="+fakeLinger(t),
		"AF_LAUNCH_PID_POLL=3", // 0.3s < the child's 1s delay → the refusal arm
		"HOME="+sessionDir)
	err := cmd.Run()
	require.Error(t, err, "an unproven scope must refuse the launch, not report a pid")

	// Let the delayed child wake and run its payload — then prove nothing
	// carrying this session's dir in its argv survived. Any leaked `af` or
	// `sleep` shows the sessionDir path in its cmdline either way.
	require.Eventually(t, func() bool {
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return false
		}
		for _, e := range entries {
			name := e.Name()
			if name[0] < '0' || name[0] > '9' {
				continue
			}
			cmdline, err := os.ReadFile(filepath.Join("/proc", name, "cmdline"))
			if err == nil && strings.Contains(string(cmdline), sessionDir) {
				return false
			}
		}
		return true
	}, 5*time.Second, 50*time.Millisecond,
		"a forked scope child survived the teardown as an untracked agent-server")
}
