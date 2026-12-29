package daemon

import (
	"encoding/json"
	"fmt"
	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/internal/watchlifeline"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	sessiontmux "github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/sachiniyer/agent-factory/task"
)

func TestMain(m *testing.M) {
	// This test binary stands in for af as the watch lifeline (#5329): every
	// watcherSupervisor resolves its own binary as the lifeline executable, so
	// a test's watch command starts under `<daemon.test> __watch-lifeline …`
	// exactly as production starts it under af. First, like main: the shell
	// must inherit the environment the test set, untouched.
	watchlifeline.HandleExec()
	// #8109: mock executors script no session environment, so they model an
	// unmarked tmux session (kept as ours); real executors keep the home check.
	sessiontmux.SetUnmarkedExecutorsForTest(cmd_test.IsMock)
	sessionenv.HandleInternalExec()
	sessiontmux.HandleDedicatedServerExec()
	// A re-exec of this test binary standing in for code-server (see
	// writeFakeVSCodeBinary): serve and exit. It must return BEFORE the tripwires
	// and sandboxing below — it is a child process of a test, not a test run, and
	// it must neither run the suite nor trip the guards its parent armed.
	if os.Getenv(fakeVSCodeEnv) != "" {
		fakeVSCodeServerMain()
		return
	}
	// A re-exec of this test binary standing in for an upgrade-recovery
	// subprocess whose exit-0 path must be driven with test-injected seams
	// (no real supervisor, daemon, or adopt operation). It must return
	// BEFORE the tripwires and sandboxing below for the same reason the
	// fakeVSCode re-exec does: it is a child process of a test, not a test
	// run, and must neither run the suite nor trip the guards its parent
	// armed. See TestRecoveryExit0LogsHintOnDirty in
	// upgrade_recovery_exit_test.go.
	if os.Getenv(recoveryExit0ReexecEnv) != "" {
		recoveryExit0ReexecMain()
		return
	}
	// A re-exec of this test binary standing in for a lock-less af daemon
	// holding a web port (listener_takeover_test.go's spawnHelperDaemon): its
	// argv is a pure [af --daemon] claim, so role selection rides this env
	// intercept, before flag parsing, exactly like the re-execs above.
	if os.Getenv("AF_TAKEOVER_TEST_HELPER") == "1" {
		takeoverHelperDaemonMain()
		return
	}
	// #837: fail the package loudly if any test touches the real config.json.
	verifyRealConfig := testguard.ConfigTripwire()
	// #1056: fail loudly if a test leaks an af_ session onto the ambient tmux
	// server, and default the whole package into a sandboxed
	// AGENT_FACTORY_HOME so stray config/state/log writes land in a temp dir
	// instead of the developer's real one. Sandbox AFTER the tripwires
	// snapshot the real environment, BEFORE logging resolves its file path.
	verifyTmux := testguard.TmuxTripwire()
	restoreHome := testguard.SandboxHome()
	// #1122: default the whole package onto a private tmux server so a test
	// that forgets IsolateTmux can never create or sweep sessions on the
	// developer's real server.
	restoreTmux := testguard.SandboxTmux()
	// #5206: in-process RunDaemon callers must not chdir the test process off
	// its cwd. chdirToNeutralHomeFn's real implementation calls os.Chdir to the
	// AF home, which is a temp dir a test set via t.Setenv and removes on
	// cleanup — leaving later tests' os.Getwd() failing with "no such file or
	// directory". The daemon_cwd_test.go tests exercise the real chdir directly.
	chdirToNeutralHomeFn = func() {}
	// #7439: a stop that abandoned something ends its process holding the home.
	// In-process, that process is this test binary, so record the exit instead;
	// the daemon then unwinds as it always has. Tests that assert on the exit
	// install their own (captureExitHoldingHome).
	exitHoldingHome = recordExitHoldingHome
	// #7474: a returned daemon latches its process's delivery gates closed,
	// since its process then exits. This binary runs daemon after daemon, so
	// each return restores the inert defaults instead; the latch's own tests
	// turn it back off (latchStoppedDaemonForTest).
	daemonReturnRestoresProcessDefaults = true
	// #8235: a task with no stored deliver choice is mailed to a claude or
	// codex target. The package's delivery suites predate that default and
	// pin the paste path into claude fixtures, so they keep typing; the
	// default's own tests restore the real rule (useRealDeliveryDefault).
	resolveDefaultDelivery = func(_, _, _ string, _ int) string { return task.DeliverPrompt }
	// #8753: the limit resume's due-time screen read has no pane in a fixture;
	// an unreadable screen resumes as before. Tests that drive the self-resume
	// rule install a screen (withLimitResumeScreen).
	limitResumeScreen = func(*session.Instance) (string, error) { return "", errNoLimitResumeScreen }
	log.Initialize(false)
	code := m.Run()
	log.Close()
	// The shared empty-commit repo template lives outside any test's TempDir;
	// remove it once the run is over (#4464).
	if controlRepoTemplateDir != "" {
		_ = os.RemoveAll(controlRepoTemplateDir)
	}
	restoreTmux()
	restoreHome()
	if err := verifyRealConfig(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	if err := verifyTmux(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

// processAlive returns true if sending signal 0 to pid succeeds, meaning the process is still
// running and reachable.
func processAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

// TestStopDaemon_DoesNotKillUnrelatedPID verifies that StopDaemon refuses to kill a process whose
// command line does not match an agent-factory daemon. Regression test for issue #264.
func TestStopDaemon_DoesNotKillUnrelatedPID(t *testing.T) {
	// Redirect config dir to a scratch location so we don't touch the user's real daemon.pid.
	tmpHome := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", tmpHome)

	pidFile := filepath.Join(tmpHome, "daemon.pid")

	// Spawn a long-running process that is NOT an agent-factory daemon.
	sleepCmd := exec.Command("sleep", "60")
	if err := sleepCmd.Start(); err != nil {
		t.Fatalf("failed to start sleep process: %v", err)
	}
	victimPID := sleepCmd.Process.Pid
	defer func() {
		// Best-effort cleanup regardless of test outcome.
		_ = sleepCmd.Process.Kill()
		_, _ = sleepCmd.Process.Wait()
	}()

	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d", victimPID)), 0644); err != nil {
		t.Fatalf("failed to write PID file: %v", err)
	}

	stopped, err := StopDaemon()
	if err != nil {
		t.Fatalf("StopDaemon returned error: %v", err)
	}
	if stopped {
		t.Fatalf("StopDaemon reported stopped=true for an unrelated PID; expected false")
	}

	// Give the process a brief moment; if StopDaemon killed it (the bug), it will have exited.
	time.Sleep(100 * time.Millisecond)

	if !processAlive(victimPID) {
		t.Fatalf("StopDaemon killed an unrelated process (PID %d); the vulnerability is still present", victimPID)
	}

	// PID file should have been cleaned up as stale.
	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Fatalf("expected stale PID file to be removed, stat err = %v", err)
	}
}

// TestStopDaemon_NoPIDFile verifies StopDaemon succeeds silently when there is
// no PID file AND reports stopped=false so callers don't claim a phantom
// success (#937). Pre-1.0.69 daemons write no PID file, so this no-op path is
// exactly the case `af reset` must not describe as "daemon has been stopped".
// Hermetic: a fresh temp config dir, no real daemon involved, nothing signaled.
func TestStopDaemon_NoPIDFile(t *testing.T) {
	tmpHome := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", tmpHome)

	stopped, err := StopDaemon()
	if err != nil {
		t.Fatalf("StopDaemon with no PID file should succeed, got: %v", err)
	}
	if stopped {
		t.Fatalf("StopDaemon with no PID file should report stopped=false (did nothing), got true")
	}
}

// TestStopDaemon_NonExistentPID verifies that StopDaemon treats a PID file pointing at a dead
// process as stale and removes it instead of returning an error or killing a reused PID.
func TestStopDaemon_NonExistentPID(t *testing.T) {
	tmpHome := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", tmpHome)
	pidFile := filepath.Join(tmpHome, "daemon.pid")

	// Use a large PID that we're confident isn't in use. On Linux the default pid_max is 32768
	// and on macOS it's 99999; 0x7fffffff is well above both.
	deadPID := 0x7fffffff

	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d", deadPID)), 0644); err != nil {
		t.Fatalf("failed to write PID file: %v", err)
	}

	stopped, err := StopDaemon()
	if err != nil {
		t.Fatalf("StopDaemon returned error for dead PID: %v", err)
	}
	if stopped {
		t.Fatalf("StopDaemon reported stopped=true for a dead PID; expected false")
	}

	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Fatalf("expected stale PID file to be removed, stat err = %v", err)
	}
}

// TestArgsHaveDaemonFlag verifies that --daemon is matched only as a discrete argv element,
// not as a substring of unrelated flags like --daemonize (#342), and that spaces inside another
// argument (e.g. a spaced binary path in argv[0]) neither fabricate nor hide a match (#1214).
func TestArgsHaveDaemonFlag(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "empty", args: nil, want: false},
		{name: "bare --daemon flag", args: []string{"/usr/local/bin/agent-factory", "--daemon"}, want: true},
		// #7494 item 3: the claim is af's own root-flag parse now, not a
		// token scan — af exits on a flag it does not know and on a
		// non-boolean --daemon= before RunE ever runs.
		{name: "--daemon behind an unknown flag exits", args: []string{"agent-factory", "--verbose", "--daemon"}, want: false},
		{name: "--daemon= with an unparseable value exits", args: []string{"agent-factory", "--daemon=foo"}, want: false},
		{name: "--daemonize substring should not match", args: []string{"/usr/bin/some-tool", "--daemonize"}, want: false},
		{name: "--daemon-mode substring should not match", args: []string{"agent-factory", "--daemon-mode"}, want: false},
		{name: "no daemon flag at all", args: []string{"/usr/bin/sleep", "60"}, want: false},
		// #1214: a spaced binary path in argv[0] must not shred into a false
		// "--daemon" match, and a genuine --daemon still matches alongside it.
		{name: "spaced path, real --daemon", args: []string{"/home/John Smith/.local/bin/af", "--daemon"}, want: true},
		{name: "spaced path, no --daemon", args: []string{"/home/John Smith/.local/bin/af", "serve"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := argsHaveDaemonFlag(tt.args); got != tt.want {
				t.Errorf("argsHaveDaemonFlag(%q) = %v, want %v", tt.args, got, tt.want)
			}
		})
	}
}

// TestArgsAreDaemonBinary verifies the host-wide pgrep scan keeps only
// agent-factory daemon binaries — installed `af` or source-built
// `agent-factory` — so broadening the pgrep pattern to a bare `--daemon` can't
// claim an unrelated `--daemon` process (#937). Pure argv logic; nothing is
// signaled. Spaced argv[0] paths (#1214) are the key regression: filepath.Base
// must see the whole path, not a whitespace-split fragment.
func TestArgsAreDaemonBinary(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "empty", args: nil, want: false},
		{name: "installed af binary", args: []string{"/home/u/.local/bin/af", "--daemon"}, want: true},
		{name: "source-built agent-factory binary", args: []string{"/home/u/src/agent-factory", "--daemon"}, want: true},
		{name: "bare af in PATH", args: []string{"af", "--daemon"}, want: true},
		{name: "bare agent-factory in PATH", args: []string{"agent-factory", "--daemon"}, want: true},
		{name: "unrelated daemon", args: []string{"/usr/bin/dockerd", "--daemon"}, want: false},
		{name: "lookalike suffix", args: []string{"/usr/bin/not-agent-factory", "--daemon"}, want: false},
		// #1214: the spaced-install path must resolve to base "af"/"agent-factory".
		{name: "spaced path af", args: []string{"/home/John Smith/.local/bin/af", "--daemon"}, want: true},
		{name: "spaced path agent-factory", args: []string{"/opt/my tools/agent-factory", "--daemon"}, want: true},
		{name: "spaced path non-af", args: []string{"/opt/John Smith/tools/dockerd", "--daemon"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := argsAreDaemonBinary(tt.args); got != tt.want {
				t.Errorf("argsAreDaemonBinary(%q) = %v, want %v", tt.args, got, tt.want)
			}
		})
	}
}

// TestLooksLikeDaemonArgv is the exported-surface counterpart used by `af
// doctor`'s foreign-daemon scan. It must agree with the daemon's own
// PID-validation rules (#1004) and classify spaced-install paths correctly
// (#1214): both a discrete --daemon token AND an af/agent-factory basename.
func TestLooksLikeDaemonArgv(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "empty", args: nil, want: false},
		{name: "real af daemon", args: []string{"/home/u/.local/bin/af", "--daemon"}, want: true},
		{name: "spaced af daemon", args: []string{"/home/John Smith/.local/bin/af", "--daemon"}, want: true},
		{name: "af without --daemon", args: []string{"/home/u/.local/bin/af", "sessions"}, want: false},
		{name: "non-af with --daemon", args: []string{"sleep", "--daemon", "af-test"}, want: false},
		{name: "--daemonize lookalike", args: []string{"af", "--daemonize"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := LooksLikeDaemonArgv(tt.args); got != tt.want {
				t.Errorf("LooksLikeDaemonArgv(%q) = %v, want %v", tt.args, got, tt.want)
			}
		})
	}
}

// TestIsAgentFactoryDaemon_RequiresBinaryName is the regression test for
// #1004. isAgentFactoryDaemon validates PIDs sourced from the PID file
// (StopDaemon / locateDaemonPID) and previously checked only for a discrete
// "--daemon" token — never the binary name. That let a stale PID file whose
// PID had been reused by an unrelated process carrying "--daemon" in its argv
// be mistaken for our daemon and signaled. It must now require BOTH the
// "--daemon" flag AND an af/agent-factory binary name, mirroring the pgrep
// scan path (pgrepDaemonCandidates). Hermetic: spawns long-lived sleeps and
// reads /proc cmdline; never signals any real daemon.
func TestIsAgentFactoryDaemon_RequiresBinaryName(t *testing.T) {
	// spawn launches a process whose argv is [argv0, "--daemon"]
	// with REAL argv boundaries and waits until that argv is visible in /proc.
	// argv0 may contain spaces (the #1214 spaced-install case).
	spawn := func(argv0 string) int {
		t.Helper()
		cmd := spawnFakeDaemonProc(t, argv0, "sleep 60; :", "--daemon")
		pid := cmd.Process.Pid
		// Wait until the crafted argv is visible: the last element is the
		// --daemon flag itself — af's own parse accepts no positional after
		// it (#7494 item 3). Reading argv (not a joined string) means a
		// spaced argv0 stays intact, which is the whole point of the fix.
		waitForReady(t, fmt.Sprintf("pid=%d post-exec argv visible", pid), func() bool {
			args := daemonArgs(pid)
			return len(args) > 0 && args[len(args)-1] == "--daemon"
		})
		return pid
	}

	// The exact #1004 repro: "--daemon" present but argv[0] base is "sleep",
	// not af/agent-factory. Pre-fix this returned true (the bug); it must now
	// be false so StopDaemon/locateDaemonPID refuse to signal it.
	nonAFPID := spawn("sleep")
	if isAgentFactoryDaemon(nonAFPID) {
		t.Errorf("isAgentFactoryDaemon(pid with argv %q) = true; "+
			"want false — a non-af process carrying --daemon must not be treated as our daemon (#1004)",
			daemonArgs(nonAFPID))
	}

	// A genuine agent-factory daemon (af argv[0] + --daemon) must still
	// validate true, so the fix doesn't break the real stop/reset path.
	afPID := spawn("af")
	if !isAgentFactoryDaemon(afPID) {
		t.Errorf("isAgentFactoryDaemon(pid with argv %q) = false; "+
			"want true — a real af --daemon process must still validate",
			daemonArgs(afPID))
	}

	// #1214: a daemon installed under a path with spaces. Pre-fix, the argv was
	// space-joined and re-split, so filepath.Base saw "John" (not "af") and the
	// daemon was undetectable — breaking `af reset`, health, and foreign-daemon
	// scans for every spaced install path. It must now validate true.
	//
	// This runs on EVERY platform, which is the #1942 fix in one line. It used
	// to be gated on /proc, because #1214's fix only worked where /proc could
	// hand back real argv boundaries; on darwin the `ps -o args=` fallback had
	// already joined them and af's own daemon was genuinely undetectable under
	// a spaced install path. That gate was pointed at the platform where the
	// breaking input is COMMON — /Users/First Last is an ordinary macOS home —
	// so the one place the assertion was skipped is the one place users hit it.
	// daemonArgs now reads real argv on both platforms (#1942), so the
	// assertion holds everywhere and is asserted everywhere.
	spacedPID := spawn("/home/John Smith/.local/bin/af")
	if !isAgentFactoryDaemon(spacedPID) {
		t.Errorf("isAgentFactoryDaemon(pid with argv %q) = false; "+
			"want true — an af daemon installed under a spaced path must validate (#1214, #1942)",
			daemonArgs(spacedPID))
	}

	// A non-af binary under a spaced path carrying --daemon must still be
	// rejected: the space fix must not weaken the binary-name gate (#1004).
	spacedNonAFPID := spawn("/opt/John Smith/tools/notdaemon")
	if isAgentFactoryDaemon(spacedNonAFPID) {
		t.Errorf("isAgentFactoryDaemon(pid with argv %q) = true; "+
			"want false — a non-af spaced-path process carrying --daemon must be rejected (#1004)",
			daemonArgs(spacedNonAFPID))
	}
}

// TestStopDaemon_SIGTERMFirst verifies that StopDaemon sends SIGTERM (giving
// the daemon's signal handler a chance to run SaveInstances) and only
// escalates to SIGKILL after the grace period. Regression test for #571 —
// before the fix this called proc.Kill() unconditionally, bypassing the
// daemon's state-save path.
func TestStopDaemon_SIGTERMFirst(t *testing.T) {
	tmpHome := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", tmpHome)

	// Spawn a process that responds to SIGTERM by exiting (bash re-raises the
	// signal by default) and presents an agent-factory daemon argv: an "af"
	// argv[0] plus a discrete "--daemon" token as a real argv element, so it
	// satisfies both checks isAgentFactoryDaemon requires (#1004, #1214). This
	// is the same recipe used in TestSigtermFallback_KillsPIDFileDaemon.
	cmd := spawnFakeDaemonHomeProc(t, "af", "sleep 60; :", "--daemon")
	pid := cmd.Process.Pid

	// Wait for the post-exec cmdline to be readable. Event-driven with a
	// generous bound so a loaded runner cannot expire the old fixed 2s wait
	// before the exec lands (#878).
	waitForReady(t, fmt.Sprintf("fake daemon pid=%d cmdline exposes --daemon", pid), func() bool {
		return isAgentFactoryDaemon(pid)
	})

	// Reap in a goroutine so /proc/<pid>/cmdline clears once the process
	// exits — otherwise pidLooksAlive keeps seeing the zombie as alive and
	// StopDaemon would wait the full grace period before declaring success.
	exited := make(chan *os.ProcessState, 1)
	go func() {
		state, _ := cmd.Process.Wait()
		exited <- state
	}()

	pidFile := filepath.Join(tmpHome, "daemon.pid")
	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d", pid)), 0600); err != nil {
		t.Fatalf("write PID file: %v", err)
	}

	start := time.Now()
	stopped, err := StopDaemon()
	if err != nil {
		t.Fatalf("StopDaemon: %v", err)
	}
	if !stopped {
		t.Fatalf("StopDaemon reported stopped=false after signaling a live fake daemon; expected true")
	}
	elapsed := time.Since(start)

	// If StopDaemon respected SIGTERM-first, the process exits within the
	// poll cadence — well under the grace period. A near-full-grace duration
	// would mean we're back to the immediate-SIGKILL bug or that the poll
	// never observed the exit.
	if elapsed >= stopDaemonGrace {
		t.Errorf("StopDaemon took %s (>= grace %s); SIGTERM may not have been sent first", elapsed, stopDaemonGrace)
	}

	select {
	case state := <-exited:
		if state == nil {
			t.Fatalf("process state nil")
		}
		ws, ok := state.Sys().(syscall.WaitStatus)
		if !ok {
			t.Fatalf("WaitStatus assertion failed: %T", state.Sys())
		}
		if !ws.Signaled() {
			t.Fatalf("process exited without a signal (status=%v); expected SIGTERM", state)
		}
		if ws.Signal() != syscall.SIGTERM {
			t.Errorf("process exited via signal %v, want SIGTERM (the SIGKILL escalation path fired)", ws.Signal())
		}
	case <-time.After(8 * time.Second):
		t.Fatalf("fake daemon did not exit within 8s of StopDaemon")
	}
}

// TestStopDaemon_EscalatesToSIGKILL verifies the SIGKILL escalation path:
// when the daemon ignores SIGTERM, StopDaemon must wait stopDaemonGrace and
// then SIGKILL the process. Companion to TestStopDaemon_SIGTERMFirst.
func TestStopDaemon_EscalatesToSIGKILL(t *testing.T) {
	tmpHome := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", tmpHome)

	// Shorten the grace so the test runs in ~300ms instead of ~5s.
	origGrace := stopDaemonGrace
	origPoll := stopDaemonPoll
	stopDaemonGrace = 250 * time.Millisecond
	stopDaemonPoll = 25 * time.Millisecond
	defer func() {
		stopDaemonGrace = origGrace
		stopDaemonPoll = origPoll
	}()

	// The fake daemon sets SIGTERM to SIG_IGN via `trap "" TERM` (the
	// empty-string form, which truly ignores the signal) and loops, so it can
	// only be stopped by the SIGKILL escalation. Its argv[0] is an "af" binary
	// name with a discrete "--daemon" token as a real argv element, so it
	// passes both checks isAgentFactoryDaemon requires (#1004, #1214). A
	// ready-file sentinel proves the trap was installed before SIGTERM lands,
	// closing a race where the cmdline becomes visible while bash is still
	// parsing the script.
	readyFile := filepath.Join(tmpHome, "trap-ready")
	// Bounded so an orphaned copy cannot spin forever (#4412); the SIGKILL
	// escalation this test exercises still lands long before the ceiling.
	script := fmt.Sprintf(`trap "" TERM; : > %s; %s`, readyFile,
		testguard.BoundedSpin(time.Second, 5*time.Minute))
	cmd := spawnFakeDaemonHomeProc(t, "af", script, "--daemon")
	pid := cmd.Process.Pid

	// Wait until the trap is installed (sentinel present) AND the rewritten
	// cmdline is visible. Event-driven with a generous bound so a loaded runner
	// cannot expire the old fixed 2s wait before the child is ready (#878).
	waitForReady(t, fmt.Sprintf("trap-ready sentinel + pid=%d cmdline exposes --daemon", pid), func() bool {
		if _, err := os.Stat(readyFile); err != nil {
			return false
		}
		return isAgentFactoryDaemon(pid)
	})

	exited := make(chan *os.ProcessState, 1)
	go func() {
		state, _ := cmd.Process.Wait()
		exited <- state
	}()

	pidFile := filepath.Join(tmpHome, "daemon.pid")
	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d", pid)), 0600); err != nil {
		t.Fatalf("write PID file: %v", err)
	}

	start := time.Now()
	stopped, err := StopDaemon()
	if err != nil {
		t.Fatalf("StopDaemon: %v", err)
	}
	if !stopped {
		t.Fatalf("StopDaemon reported stopped=false after signaling a live fake daemon; expected true")
	}
	elapsed := time.Since(start)

	// Must have waited at least the grace period before escalating. A
	// shorter elapsed time would mean we skipped the SIGTERM grace and
	// went straight to SIGKILL — the pre-#571 behavior.
	if elapsed < stopDaemonGrace {
		t.Errorf("StopDaemon returned in %s, want at least grace %s before SIGKILL", elapsed, stopDaemonGrace)
	}

	select {
	case state := <-exited:
		if state == nil {
			t.Fatalf("process state nil")
		}
		ws, ok := state.Sys().(syscall.WaitStatus)
		if !ok {
			t.Fatalf("WaitStatus assertion failed: %T", state.Sys())
		}
		if !ws.Signaled() {
			t.Fatalf("process exited without a signal (status=%v); expected SIGKILL", state)
		}
		if ws.Signal() != syscall.SIGKILL {
			t.Errorf("process exited via signal %v, want SIGKILL (escalation never fired)", ws.Signal())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("fake daemon did not exit within 5s after StopDaemon")
	}
}

// TestRefreshDaemonInstances_SkipsCorruptedRepoAtStartup is the regression
// test for #603. Pre-fix, a single corrupted per-repo instances.json caused
// refreshDaemonInstances(nil) to return (nil, err); NewManager propagated
// that error so the daemon never started, orphaning every live session
// across every repo. The fix logs a WARNING and continues, so valid repos
// still load on startup.
func TestRefreshDaemonInstances_SkipsCorruptedRepoAtStartup(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))

	// Capture warning output so we can assert the corrupted repo was named
	// in the log line — silent skipping would re-introduce a different bug
	// (invisible data drop).
	warnBuf := teeWarnings(t)

	// Stub the session restore so we don't need a live tmux/PTY backend.
	prevFromInstance := fromInstanceDataForRefresh
	fromInstanceDataForRefresh = func(d session.InstanceData, rc *session.RestoreContext) (*session.Instance, error) {
		return &session.Instance{}, nil
	}
	t.Cleanup(func() { fromInstanceDataForRefresh = prevFromInstance })

	validRepoID := "valid-repo-a"
	validData := []session.InstanceData{{Title: "valid-session"}}
	validJSON, err := json.Marshal(validData)
	if err != nil {
		t.Fatalf("marshal valid: %v", err)
	}
	if err := config.SaveRepoInstances(validRepoID, validJSON); err != nil {
		t.Fatalf("save valid repo: %v", err)
	}

	corruptedRepoID := "corrupted-repo-b"
	if err := config.SaveRepoInstances(corruptedRepoID, json.RawMessage("{not valid json")); err != nil {
		t.Fatalf("save corrupted repo: %v", err)
	}

	got, _, _, _, _, err := refreshDaemonInstances(nil)
	if err != nil {
		t.Fatalf("refreshDaemonInstances(nil) returned error on corrupted-repo input — daemon startup would fail and orphan every live session: %v", err)
	}

	validKey := daemonInstanceKey(validRepoID, "valid-session")
	if _, ok := got[validKey]; !ok {
		keys := make([]string, 0, len(got))
		for k := range got {
			keys = append(keys, k)
		}
		t.Fatalf("expected valid repo's session %q to load; got keys: %v", validKey, keys)
	}

	corruptedPrefix := corruptedRepoID + "\x00"
	for k := range got {
		if strings.HasPrefix(k, corruptedPrefix) {
			t.Fatalf("corrupted repo %q must not contribute entries on startup; key=%q", corruptedRepoID, k)
		}
	}

	if !strings.Contains(warnBuf.String(), corruptedRepoID) {
		t.Fatalf("expected warning log to name corrupted repo %q so users can find the bad file; got: %q", corruptedRepoID, warnBuf.String())
	}
}

func TestRefreshDaemonInstances_BackfillsLegacyIDBeforeMaterialize(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	const repoID = "legacy-id-repo"
	const title = "legacy-editor"
	raw, err := json.Marshal([]session.InstanceData{{
		Title: title, Status: session.Archived, Liveness: session.LiveArchived,
		Tabs: []session.TabData{{Name: "editor", Kind: session.TabKindVSCode}},
	}})
	if err != nil {
		t.Fatalf("marshal legacy row: %v", err)
	}
	if err := config.SaveRepoInstances(repoID, raw); err != nil {
		t.Fatalf("save legacy row: %v", err)
	}

	prevFromInstance := fromInstanceDataForRefresh
	fromInstanceDataForRefresh = func(d session.InstanceData, rc *session.RestoreContext) (*session.Instance, error) {
		return &session.Instance{ID: d.ID, Title: d.Title}, nil
	}
	t.Cleanup(func() { fromInstanceDataForRefresh = prevFromInstance })

	got, _, _, _, _, err := refreshDaemonInstances(nil)
	if err != nil {
		t.Fatalf("refresh legacy row: %v", err)
	}
	inst := got[daemonInstanceKey(repoID, title)]
	if inst == nil || inst.ID == "" {
		t.Fatalf("legacy session materialized with stable ID %q; VS Code admission would reject it", func() string {
			if inst == nil {
				return "<missing>"
			}
			return inst.ID
		}())
	}
	persisted, err := config.LoadRepoInstances(repoID)
	if err != nil {
		t.Fatalf("load backfilled row: %v", err)
	}
	var rows []session.InstanceData
	if err := json.Unmarshal(persisted, &rows); err != nil {
		t.Fatalf("decode backfilled row: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != inst.ID {
		t.Fatalf("persisted stable ID = %q, want materialized ID %q", func() string {
			if len(rows) == 0 {
				return "<missing>"
			}
			return rows[0].ID
		}(), inst.ID)
	}
}

func TestRefreshDaemonInstances_DoesNotMaterializeUnpersistedLegacyID(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	const repoID = "legacy-id-write-failure"
	const title = "legacy-editor"
	raw, err := json.Marshal([]session.InstanceData{{
		Title: title, Status: session.Archived, Liveness: session.LiveArchived,
	}})
	if err != nil {
		t.Fatalf("marshal legacy row: %v", err)
	}
	if err := config.SaveRepoInstances(repoID, raw); err != nil {
		t.Fatalf("save legacy row: %v", err)
	}

	prevPersist := persistLegacyInstanceID
	persistLegacyInstanceID = func(string, session.InstanceData) error {
		return fmt.Errorf("forced stable ID persistence failure")
	}
	t.Cleanup(func() { persistLegacyInstanceID = prevPersist })
	materialized := false
	prevFromInstance := fromInstanceDataForRefresh
	fromInstanceDataForRefresh = func(d session.InstanceData, rc *session.RestoreContext) (*session.Instance, error) {
		materialized = true
		return &session.Instance{ID: d.ID, Title: d.Title}, nil
	}
	t.Cleanup(func() { fromInstanceDataForRefresh = prevFromInstance })

	got, _, _, _, _, err := refreshDaemonInstances(nil)
	if err != nil {
		t.Fatalf("refresh should isolate one legacy backfill failure: %v", err)
	}
	if materialized || got[daemonInstanceKey(repoID, title)] != nil {
		t.Fatal("legacy session was materialized after its stable ID could not be persisted")
	}
}

// TestRefreshDaemonInstances_PreservesExistingForCorruptedRepoOnPoll covers
// the polling path (existing != nil). The pre-fix code returned the entire
// `existing` map on any unmarshal error, preserving prior in-memory state.
// The fix replaces that with a per-repo skip — to keep the same "don't drop
// running sessions on a transient corrupt write" guarantee, the skip path
// re-hydrates this repo's prior keys from `existing` into the returned map.
func TestRefreshDaemonInstances_PreservesExistingForCorruptedRepoOnPoll(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))

	silenceWarnings(t)

	prevFromInstance := fromInstanceDataForRefresh
	fromInstanceDataForRefresh = func(d session.InstanceData, rc *session.RestoreContext) (*session.Instance, error) {
		return &session.Instance{}, nil
	}
	t.Cleanup(func() { fromInstanceDataForRefresh = prevFromInstance })

	repoID := "corrupted-repo-c"
	if err := config.SaveRepoInstances(repoID, json.RawMessage("{not valid json")); err != nil {
		t.Fatalf("save corrupted repo: %v", err)
	}

	priorKey := daemonInstanceKey(repoID, "still-running")
	prior := &session.Instance{}
	existing := map[string]*session.Instance{priorKey: prior}

	got, _, _, _, _, err := refreshDaemonInstances(existing)
	if err != nil {
		t.Fatalf("refreshDaemonInstances on poll path errored on corrupted-repo input: %v", err)
	}
	if got[priorKey] != prior {
		t.Fatalf("polling refresh dropped prior in-memory instance for corrupted repo %q; running session would be silently abandoned", repoID)
	}
}

// TestRefreshDaemonInstances_PreservesInstancesForMissingRepoDirectory covers
// #736: when a repo's instances directory is deleted externally while the
// daemon is running, config.LoadAllRepoInstances no longer returns that repo,
// so the polling refresh must preserve its in-memory instances (parallel to
// the corrupted-JSON path) and log a warning naming the missing repo. Dropping
// them would silently abandon a running session.
func TestRefreshDaemonInstances_PreservesInstancesForMissingRepoDirectory(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))

	warnBuf := teeWarnings(t)

	prevFromInstance := fromInstanceDataForRefresh
	fromInstanceDataForRefresh = func(d session.InstanceData, rc *session.RestoreContext) (*session.Instance, error) {
		return &session.Instance{}, nil
	}
	t.Cleanup(func() { fromInstanceDataForRefresh = prevFromInstance })

	// A repo that stays on disk — proves we don't over-preserve and that the
	// normal load path still works alongside a vanished repo.
	presentRepoID := "present-repo"
	presentJSON, err := json.Marshal([]session.InstanceData{{Title: "present-session"}})
	if err != nil {
		t.Fatalf("marshal present: %v", err)
	}
	if err := config.SaveRepoInstances(presentRepoID, presentJSON); err != nil {
		t.Fatalf("save present repo: %v", err)
	}

	// A repo whose directory we delete out from under the daemon.
	missingRepoID := "missing-repo"
	missingJSON, err := json.Marshal([]session.InstanceData{{Title: "running-session"}})
	if err != nil {
		t.Fatalf("marshal missing: %v", err)
	}
	if err := config.SaveRepoInstances(missingRepoID, missingJSON); err != nil {
		t.Fatalf("save missing repo: %v", err)
	}

	// In-memory state as if both sessions had already been loaded.
	presentKey := daemonInstanceKey(presentRepoID, "present-session")
	missingKey := daemonInstanceKey(missingRepoID, "running-session")
	presentInst := &session.Instance{}
	missingInst := &session.Instance{}
	existing := map[string]*session.Instance{
		presentKey: presentInst,
		missingKey: missingInst,
	}

	// Remove the missing repo's directory entirely (not just the file), as an
	// external `rm -rf` of the repo's storage would.
	missingPath, err := config.RepoInstancesPath(missingRepoID)
	if err != nil {
		t.Fatalf("resolve missing repo path: %v", err)
	}
	if err := os.RemoveAll(filepath.Dir(missingPath)); err != nil {
		t.Fatalf("remove missing repo dir: %v", err)
	}

	got, _, _, _, _, err := refreshDaemonInstances(existing)
	if err != nil {
		t.Fatalf("refreshDaemonInstances returned error: %v", err)
	}

	if got[missingKey] != missingInst {
		t.Fatalf("running session for missing repo %q was dropped; in-memory instance must be preserved", missingRepoID)
	}
	if got[presentKey] != presentInst {
		t.Fatalf("session for present repo %q should still be loaded", presentRepoID)
	}
	if !strings.Contains(warnBuf.String(), missingRepoID) {
		t.Fatalf("expected warning naming missing repo %q; got: %q", missingRepoID, warnBuf.String())
	}
}

// TestRefreshDaemonInstances_StartupDoesNotInventMissingRepos guards the
// startup path (existing == nil): there is no prior in-memory state to
// preserve, so a missing repo must contribute nothing and not panic.
func TestRefreshDaemonInstances_StartupDoesNotInventMissingRepos(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	silenceWarnings(t)

	got, _, _, _, _, err := refreshDaemonInstances(nil)
	if err != nil {
		t.Fatalf("startup refresh errored: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected empty map at startup with no repos, got %d entries", len(got))
	}
}

// TestFindInstanceDataByTitle_NamesCorruptedRepoOnNotFound covers the all-repo
// scan path (#730): a corrupted repo must be logged and named in the returned
// error instead of silently skipped, so a title that could be hidden in the
// bad file doesn't surface as a bare "not found."
func TestFindInstanceDataByTitle_NamesCorruptedRepoOnNotFound(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))

	warnBuf := teeWarnings(t)

	corruptedRepoID := "corrupted-repo"
	if err := config.SaveRepoInstances(corruptedRepoID, json.RawMessage("{not valid json")); err != nil {
		t.Fatalf("save corrupted repo: %v", err)
	}

	_, _, err := findInstanceDataByTitle("ghost-title", "")
	if err == nil {
		t.Fatalf("expected error when title missing and a repo is corrupted")
	}
	if !strings.Contains(err.Error(), corruptedRepoID) {
		t.Fatalf("expected error to name corrupted repo %q; got: %v", corruptedRepoID, err)
	}
	if !strings.Contains(warnBuf.String(), corruptedRepoID) {
		t.Fatalf("expected warning naming corrupted repo %q; got: %q", corruptedRepoID, warnBuf.String())
	}
}

// TestStopDaemon_RefusesSelfPID verifies that StopDaemon refuses to kill the current test process
// even if the PID file points at it.
func TestStopDaemon_RefusesSelfPID(t *testing.T) {
	tmpHome := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", tmpHome)
	pidFile := filepath.Join(tmpHome, "daemon.pid")

	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d", os.Getpid())), 0644); err != nil {
		t.Fatalf("failed to write PID file: %v", err)
	}

	// If StopDaemon killed us, the test binary would exit with signal: killed.
	stopped, err := StopDaemon()
	if err != nil {
		t.Fatalf("StopDaemon returned error: %v", err)
	}
	if stopped {
		t.Fatalf("StopDaemon reported stopped=true for our own PID; expected false")
	}

	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Fatalf("expected PID file to be removed, stat err = %v", err)
	}
}

// TestStopDaemon_ForeignHomePIDFileNotKilled is the cross-home regression for
// StopDaemon's happy path. A stale daemon.pid in THIS home (AG=home H1) points
// at a live `af --daemon` serving a DIFFERENT AGENT_FACTORY_HOME (H2) — the PID
// the kernel recycled onto H2's daemon. isAgentFactoryDaemon passes (it IS an
// af daemon), so the pre-fix code SIGTERM'd it and reported stopped=true,
// taking down an unrelated daemon (possibly another user's on a shared host).
// With the home binding (pidBelongsToThisHome), StopDaemon must treat the PID
// as stale: remove the PID file, report stopped=false, and leave the foreign
// daemon alive. The two PID-validation paths (StopDaemon and locateDaemonPID)
// must agree (#1004).
func TestStopDaemon_ForeignHomePIDFileNotKilled(t *testing.T) {
	if _, err := os.Stat("/proc"); err != nil {
		t.Skip("scoping by AF home needs /proc")
	}
	tmpHome := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", tmpHome)

	// The OTHER home's daemon: a live `af --daemon` serving a different
	// AGENT_FACTORY_HOME. Its PID is what the stale daemon.pid names.
	otherHome := testguard.SocketTempDir(t)
	foreignPID := spawnFakeDaemonWithHome(t, otherHome)

	pidFile := filepath.Join(tmpHome, "daemon.pid")
	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d", foreignPID)), 0600); err != nil {
		t.Fatalf("failed to write PID file: %v", err)
	}

	stopped, err := StopDaemon()
	if err != nil {
		t.Fatalf("StopDaemon returned error: %v", err)
	}
	if stopped {
		t.Fatalf("StopDaemon reported stopped=true for a foreign home's daemon pid=%d; expected false "+
			"(the home binding should have kept it from signaling a daemon serving %q)", foreignPID, otherHome)
	}

	// The foreign home's daemon MUST still be alive — the home binding kept
	// StopDaemon from SIGTERM-ing a daemon serving a different AGENT_FACTORY_HOME.
	if !pidLooksAlive(foreignPID) {
		t.Fatalf("StopDaemon killed a foreign home's daemon (pid=%d serving %q); the stale PID file "+
			"bypassed the home binding", foreignPID, otherHome)
	}

	// PID file should have been cleaned up as stale.
	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Fatalf("expected stale PID file to be removed, stat err = %v", err)
	}
}

// TestStopDaemon_UnverifiableHomePIDFileIsNotSignaledAndNotOrphaned is the
// inconclusive-binding companion to TestStopDaemon_ForeignHomePIDFileNotKilled.
// A stale daemon.pid in THIS home points at a live `af --daemon` whose
// AGENT_FACTORY_HOME the caller cannot RESOLVE: "~other" is a "~user" form
// config.ConfigDirFor rejects, so verifyScopedDaemon classifies the candidate
// daemonUnverifiable rather than daemonForeign. StopDaemon must fail closed on
// the kill — do not SIGTERM a PID that might be another home's daemon (#4793) —
// but it must NOT fail open by deleting the PID file: that orphans the live
// daemon the file names, and every later recovery loses its handle to it. So it
// leaves the PID file in place, returns stopped=false with an error that tells
// the caller why, and leaves the candidate daemon untouched. The two
// PID-validation paths must still agree (#1004): locateDaemonPID falls through
// to the pgrep ambiguity guard on the same inconclusive binding.
func TestStopDaemon_UnverifiableHomePIDFileIsNotSignaledAndNotOrphaned(t *testing.T) {
	if _, err := os.Stat("/proc"); err != nil {
		t.Skip("scoping by AF home needs /proc")
	}
	tmpHome := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", tmpHome)

	// A candidate whose AGENT_FACTORY_HOME the caller cannot resolve: "~other"
	// is a "~user" form config.ConfigDirFor rejects, so the home binding is
	// inconclusive (daemonUnverifiable), the case the bool pidBelongsToThisHome
	// collapses into "not ours". Its binary lives outside /tmp/Test* (fakeBinDir),
	// so it is not rejected as a Go test binary before the home check runs.
	const unresolvableHome = "~other"
	unverifiable := spawnFakeDaemonWithHome(t, unresolvableHome)

	pidFile := filepath.Join(tmpHome, "daemon.pid")
	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d", unverifiable)), 0600); err != nil {
		t.Fatalf("failed to write PID file: %v", err)
	}

	stopped, err := StopDaemon()
	if err == nil {
		t.Fatalf("StopDaemon returned nil error for an unresolvable home binding; expected to be told "+
			"why it could not bind pid=%d", unverifiable)
	}
	if stopped {
		t.Fatalf("StopDaemon reported stopped=true for an unverifiable-home pid=%d; expected false "+
			"(no signal on an inconclusive binding)", unverifiable)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("%d", unverifiable)) {
		t.Errorf("StopDaemon error %q does not name the unverifiable pid=%d", err.Error(), unverifiable)
	}

	// The PID file MUST still be there — deleting it on an inconclusive binding
	// orphans the live daemon the file names.
	if _, err := os.Stat(pidFile); err != nil {
		t.Fatalf("StopDaemon removed the PID file on an inconclusive binding; the live daemon pid=%d is "+
			"now orphaned from its handle: %v", unverifiable, err)
	}

	// The candidate daemon MUST still be alive — StopDaemon did not signal a
	// PID it could not prove to bind to this home.
	if !pidLooksAlive(unverifiable) {
		t.Fatalf("StopDaemon signaled the unverifiable-home daemon pid=%d; an inconclusive binding is "+
			"not a license to kill a PID that may be another home's daemon", unverifiable)
	}
}

// TestRemovePIDFileIfStillNames_KeepsReplacementFile pins the TOCTOU narrowing on
// StopDaemon's foreign-PID removal. stopDaemonUntil read a stale foreign PID
// and proved the process it names serves another home; in the window between
// that read and the unlink, a same-home daemon may have started and atomically
// rewritten daemon.pid with its own PID. The removal must re-read and leave that
// valid replacement in place — otherwise the new daemon is live but no longer
// discoverable by StopDaemon, the untracked-daemon state the PID file exists to
// prevent. The genuine stale case (file unchanged) is still removed.
func TestRemovePIDFileIfStillNames_KeepsReplacementFile(t *testing.T) {
	t.Run("unchanged stale PID file is removed", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "daemon.pid")
		const stale = 99999
		if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d", stale)), 0600); err != nil {
			t.Fatalf("write stale PID file: %v", err)
		}
		removePIDFileIfStillNames(pidFile, stale, time.Time{})
		if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
			t.Fatalf("expected stale PID file naming %d to be removed, stat err=%v", stale, err)
		}
	})

	t.Run("replacement PID file is kept", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "daemon.pid")
		const stale, fresh = 99999, 88888
		if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d", stale)), 0600); err != nil {
			t.Fatalf("write stale PID file: %v", err)
		}
		// A newly-started same-home daemon rewrote daemon.pid with its own PID
		// after stopDaemonUntil read the stale foreign one (atomic write).
		if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d", fresh)), 0600); err != nil {
			t.Fatalf("write replacement PID file: %v", err)
		}
		removePIDFileIfStillNames(pidFile, stale, time.Time{})
		data, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("replacement PID file was removed; a newly-started daemon's handle is lost: %v", err)
		}
		if got := strings.TrimSpace(string(data)); got != fmt.Sprintf("%d", fresh) {
			t.Fatalf("PID file = %q, want the replacement %d preserved", got, fresh)
		}
	})

	t.Run("missing file is a no-op", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "daemon.pid")
		removePIDFileIfStillNames(missing, 99999, time.Time{})
		if _, err := os.Stat(missing); !os.IsNotExist(err) {
			t.Fatalf("removePIDFileIfStillNames created or touched %q, stat err=%v", missing, err)
		}
	})
}

// TestRemovePIDFileIfStillNames_CoordinatesWithWriterLock pins the lock the
// stale-PID removal takes against the daemon PID-file writer. The removal's
// read-compare-unlink must NOT interleave with a same-home daemon's atomic
// temp-then-rename; if it did, the unlink could delete a freshly-written
// replacement PID file and orphan the new daemon. With the writer holding the
// PID-file lock (the same lock writeDaemonPIDFile takes), the removal blocks
// until the writer releases, and only then unlinks the still-stale file. The
// lock is a sidecar flock (daemon.pid.lock), so holding it from an independent
// file description must stall removePIDFileIfStillNames exactly as a real
// concurrent write would.
func TestRemovePIDFileIfStillNames_CoordinatesWithWriterLock(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "daemon.pid")
	const stale = 13579
	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d", stale)), 0600); err != nil {
		t.Fatalf("write stale PID file: %v", err)
	}

	// Simulate a same-home daemon's writer holding the PID-file lock.
	held, err := os.OpenFile(pidFile+".lock", os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		t.Fatalf("open lock: %v", err)
	}
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatalf("flock: %v", err)
	}

	done := make(chan struct{})
	go func() {
		removePIDFileIfStillNames(pidFile, stale, time.Time{})
		close(done)
	}()

	// While the writer holds the lock, the removal must not return and must
	// not unlink the file.
	select {
	case <-done:
		t.Fatalf("removePIDFileIfStillNames removed the PID file while the writer held the lock; the removal is not coordinated with the PID-file writer")
	case <-time.After(150 * time.Millisecond):
	}
	if _, err := os.Stat(pidFile); err != nil {
		t.Fatalf("PID file removed while the writer lock was held: %v", err)
	}

	// Releasing the writer's lock lets the removal proceed and unlink the
	// still-stale file.
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	held.Close()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("removePIDFileIfStillNames did not complete after the writer lock was released")
	}
	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Fatalf("expected the stale PID file to be removed once the writer lock was released, stat err=%v", err)
	}
}

// TestStopDaemon_ForeignPIDFileCleanupLockIsBounded pins the bounded stop-side
// cleanup: public StopDaemon carries no caller deadline, so when its foreign-PID
// branch reaches removePIDFileIfStillNames while another writer is suspended or
// stalled on daemon.pid.lock, the lock acquisition must NOT block forever in
// LOCK_EX (which would hang StopDaemon — and with it upgrade recovery and
// autostart handoff). pidLockCleanupDeadline floors the zero deadline at
// stopDaemonPIDLockBudget so the best-effort cleanup is abandoned within the
// budget and StopDaemon returns, leaving the foreign daemon untouched.
func TestStopDaemon_ForeignPIDFileCleanupLockIsBounded(t *testing.T) {
	if _, err := os.Stat("/proc"); err != nil {
		t.Skip("scoping by AF home needs /proc")
	}
	tmpHome := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", tmpHome)

	otherHome := testguard.SocketTempDir(t)
	foreignPID := spawnFakeDaemonWithHome(t, otherHome)

	pidFile := filepath.Join(tmpHome, "daemon.pid")
	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d", foreignPID)), 0600); err != nil {
		t.Fatalf("failed to write PID file: %v", err)
	}

	// Simulate a writer suspended/stalled on the sidecar PID-file lock so the
	// foreign-PID cleanup cannot acquire it.
	held, err := os.OpenFile(pidFile+".lock", os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		t.Fatalf("open lock: %v", err)
	}
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatalf("flock: %v", err)
	}
	defer held.Close()

	orig := stopDaemonPIDLockBudget
	stopDaemonPIDLockBudget = 50 * time.Millisecond
	t.Cleanup(func() { stopDaemonPIDLockBudget = orig })

	start := time.Now()
	stopped, err := StopDaemon()
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("StopDaemon returned error: %v", err)
	}
	if stopped {
		t.Fatalf("StopDaemon reported stopped=true for a foreign home's daemon pid=%d; expected false", foreignPID)
	}
	// A bounded acquisition abandons within ~budget; an unbounded one blocks
	// forever. Assert an upper bound well below the production budget so a
	// regression to the old indefinite wait fails fast.
	if elapsed > time.Second {
		t.Fatalf("StopDaemon blocked for %s on a contended PID-file lock; the zero-deadline "+
			"cleanup acquisition is not bounded", elapsed)
	}
	if !pidLooksAlive(foreignPID) {
		t.Fatalf("StopDaemon killed a foreign home's daemon (pid=%d serving %q); the home binding "+
			"must keep a foreign daemon alive even when its PID-file cleanup is bounded", foreignPID, otherHome)
	}
}

// TestRemovePIDFileIfStillNames_RefusesSymlinkedPIDFile pins the #3672 policy on
// the foreign-PID cleanup path: a daemon.pid that is a SYMLINK (a user
// arrangement af did not author, since writeDaemonPIDFile refuses to write
// through one) must be left in place — the cleanup neither reads its target
// through the link to decide whether to unlink it nor unlinks the link. This
// matches removeStaleDaemonPIDFile, the stop-side sibling bfc69cac added for the
// other stale-PID branches.
func TestRemovePIDFileIfStillNames_RefusesSymlinkedPIDFile(t *testing.T) {
	dir := t.TempDir()
	const stale = 99999
	target := filepath.Join(t.TempDir(), "daemon.pid.target")
	if err := os.WriteFile(target, []byte(fmt.Sprintf("%d", stale)), 0600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	link := filepath.Join(dir, "daemon.pid")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	removePIDFileIfStillNames(link, stale, time.Time{})

	info, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("symlink was removed (Lstat err=%v); the foreign-PID cleanup unlinked a managed-file "+
			"symlink af did not author", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("daemon.pid is no longer a symlink (mode=%v); the cleanup replaced the user's link", info.Mode())
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("target removed (ReadFile err=%v)", err)
	}
	if want := fmt.Sprintf("%d", stale); string(got) != want {
		t.Fatalf("target content changed to %q; want %q — the cleanup must not act on a symlink's target",
			string(got), want)
	}
}

// TestRemovePIDFileIfStillNames_SkipsUntrustedFilesystem pins the untrusted-FS
// guard (#4793 review): the sidecar daemon.pid.lock that serializes the
// read-compare-unlink against the writer's temp-then-rename is only real on a
// filesystem whose flock can be trusted (see lockFSReliable in singleton_lock).
// On NFS, SMB, 9p, or FUSE a successful flock may silently no-op, so the
// writer's atomic rename can land between the removal's re-read and its unlink
// and have its freshly-written PID file deleted — the race the lock is there to
// prevent. removePIDFileIfStillNames skips the conditional removal on an
// untrusted filesystem and leaves the stale file; a PID file is best-effort
// (readers re-verify it via cmdline + the home binding), so a stale file left in
// place is safe and the writer's fresh file is preserved. forceReliableFS forces
// the untrusted verdict without a real network mount.
func TestRemovePIDFileIfStillNames_SkipsUntrustedFilesystem(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "daemon.pid")
	const stale = 99999
	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d", stale)), 0600); err != nil {
		t.Fatalf("write stale PID file: %v", err)
	}

	forceReliableFS(t, false)
	removePIDFileIfStillNames(pidFile, stale, time.Time{})

	if _, err := os.Stat(pidFile); err != nil {
		t.Fatalf("removePIDFileIfStillNames removed the stale PID file on a filesystem whose flock is "+
			"untrusted; the conditional removal must be skipped so the writer's atomic rename is not raced, "+
			"orphaning a same-home daemon's fresh file: %v", err)
	}
}

// TestRemovePIDFileIfStillNames_RecycledPIDNotUnlinked pins the recycled-PID
// hazard the number-only compare misses (#4793 review). The stale PID file names
// a live `af --daemon` serving THIS home — the number was recycled from a
// foreign/unverifiable process to a same-home daemon that wrote the same number
// to daemon.pid. A number-only compare treats the file as the stale entry and
// unlinks it, orphaning the new same-home daemon; the same home binding the
// PID-file path already uses to gate the kill (pidBelongsToThisHome) re-validates
// the live PID under the lock and leaves the file when the PID is now this
// home's daemon, so the recycled number is not mistaken for the stale foreign
// entry. The genuine stale case (a dead or foreign PID) is still removed.
func TestRemovePIDFileIfStillNames_RecycledPIDNotUnlinked(t *testing.T) {
	if _, err := os.Stat("/proc"); err != nil {
		t.Skip("scoping by AF home needs /proc")
	}
	home := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", home)

	// A same-home daemon whose PID was recycled onto a stale entry's number.
	// pidBelongsToThisHome(ourPID) is true, so the recycled file is this home's
	// daemon's handle, not the stale foreign entry to unlink.
	ours := spawnFakeDaemonWithHome(t, home)
	pidFile := filepath.Join(home, "daemon.pid")
	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d", ours)), 0600); err != nil {
		t.Fatalf("write PID file: %v", err)
	}

	// The file names the same PID value as this home's live daemon; the
	// number-only compare would treat it as the stale entry and unlink it. The
	// home binding re-validates the live PID under the lock and leaves the file.
	removePIDFileIfStillNames(pidFile, ours, time.Time{})

	if _, err := os.Stat(pidFile); err != nil {
		t.Fatalf("removePIDFileIfStillNames removed the PID file when the PID it names is this home's "+
			"own live daemon (pid=%d); the number was recycled onto it, so unlinking it orphans the new "+
			"daemon — the same home binding the PID-file path uses must leave the file: %v", ours, err)
	}

	// The genuine stale case (a PID that is NOT this home's daemon) is still
	// removed: a foreign PID the kernel has not recycled onto our own daemon.
	foreignHome := testguard.SocketTempDir(t)
	foreign := spawnFakeDaemonWithHome(t, foreignHome)
	staleFile := filepath.Join(home, "stale-foreign.pid")
	if err := os.WriteFile(staleFile, []byte(fmt.Sprintf("%d", foreign)), 0600); err != nil {
		t.Fatalf("write stale foreign PID file: %v", err)
	}
	removePIDFileIfStillNames(staleFile, foreign, time.Time{})
	if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
		t.Fatalf("removePIDFileIfStillNames left a stale PID file (pid=%d) that names a FOREIGN home's "+
			"daemon; the home binding must not keep a foreign entry: stat err=%v", foreign, err)
	}
}

// TestRemovePIDFileIfStillNames_UnverifiableReplacementNotUnlinked pins the
// inconclusive-binding half of the recycled-PID recheck in removePIDFileIfStillNames.
// The stale PID file names a value the kernel recycled onto a live `af --daemon`
// whose AGENT_FACTORY_HOME the caller cannot resolve: "~other" is a "~user" form
// config.ConfigDirFor rejects, so classifyDaemonHome returns daemonUnverifiable
// (the case the bool pidBelongsToThisHome collapses into "not ours"). Pre-fix the
// recheck treated every non-daemonOurs result as removable and unlinked the file,
// orphaning a live daemon whose freshly-written daemon.pid this recycle landed on
// and contradicting the daemonUnverifiable policy stopDaemonUntil applies. The
// recheck must retain the file unless the current process is PROVEN foreign (or
// dead, which classifies foreign): an inconclusive binding is neither signalled
// nor deleted, the same way stopDaemonUntil neither signals nor orphans an
// unverifiable PID.
func TestRemovePIDFileIfStillNames_UnverifiableReplacementNotUnlinked(t *testing.T) {
	if _, err := os.Stat("/proc"); err != nil {
		t.Skip("scoping by AF home needs /proc")
	}
	home := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", home)

	// A live `af --daemon` whose AGENT_FACTORY_HOME the caller cannot resolve:
	// "~other" is a "~user" form config.ConfigDirFor rejects, so
	// classifyDaemonHome classifies it daemonUnverifiable. Its binary lives
	// outside /tmp/Test* (fakeBinDir) so it is not rejected as a Go test binary
	// before the home check runs.
	const unresolvableHome = "~other"
	unverifiable := spawnFakeDaemonWithHome(t, unresolvableHome)
	if scope := classifyDaemonHome(unverifiable); scope != daemonUnverifiable {
		t.Fatalf("classifyDaemonHome(unverifiable pid=%d) = %v; want daemonUnverifiable — the test "+
			"fixture must produce an inconclusive binding for the recheck to exercise", unverifiable, scope)
	}

	// The PID file names this live unverifiable daemon's PID. The number-only
	// compare would treat it as the stale entry and unlink it; the recheck must
	// classify the live PID and, on an inconclusive binding, retain the file.
	pidFile := filepath.Join(home, "daemon.pid")
	if err := os.WriteFile(pidFile, []byte(fmt.Sprintf("%d", unverifiable)), 0600); err != nil {
		t.Fatalf("write PID file: %v", err)
	}

	removePIDFileIfStillNames(pidFile, unverifiable, time.Time{})

	if _, err := os.Stat(pidFile); err != nil {
		t.Fatalf("removePIDFileIfStillNames removed the PID file when the PID it names is a live "+
			"daemon whose home binding is unverifiable (pid=%d); the recycled number may be this home's "+
			"own daemon whose /proc frame was unreadable in this moment, so unlinking it orphans the live "+
			"daemon — an inconclusive binding is neither signalled nor deleted: %v", unverifiable, err)
	}

	// The genuine stale case (a PID that is PROVEN foreign) is still removed, so
	// the unverifiable retention does not widen into keeping a foreign entry.
	foreignHome := testguard.SocketTempDir(t)
	foreign := spawnFakeDaemonWithHome(t, foreignHome)
	staleFile := filepath.Join(home, "stale-foreign.pid")
	if err := os.WriteFile(staleFile, []byte(fmt.Sprintf("%d", foreign)), 0600); err != nil {
		t.Fatalf("write stale foreign PID file: %v", err)
	}
	removePIDFileIfStillNames(staleFile, foreign, time.Time{})
	if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
		t.Fatalf("removePIDFileIfStillNames left a stale PID file (pid=%d) that names a FOREIGN home's "+
			"daemon; a proven-foreign PID must still be unlinked: stat err=%v", foreign, err)
	}
}

// TestWithDaemonPIDLock_RefusesSymlinkedLock pins the sidecar-lock symlink
// refusal (#4793 review). os.OpenFile FOLLOWS a pre-existing daemon.pid.lock
// symlink, so a symlinked sidecar is not a stable coordination object: a
// holder swapped between the remover acquiring its lock and a new daemon
// acquiring its own would let the remover hold the old inode (reading the
// stale PID) while the writer holds the replacement inode and atomically
// writes a fresh PID file — the remover then unlinks that fresh file,
// reopening the read/compare/unlink race the sidecar lock closes.
// withDaemonPIDLock opens with O_NOFOLLOW so a symlink at the lock path is
// refused atomically (ELOOP), the same policy writeDaemonPIDFile and
// removeDaemonPIDFile take against a symlinked daemon.pid (#3672): the link is
// left in place and the protected body does not run.
func TestWithDaemonPIDLock_RefusesSymlinkedLock(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "daemon.pid")
	// A pre-existing daemon.pid.lock that is a symlink — a user arrangement af
	// did not author (writeDaemonPIDFile created the sidecar, so a link is not
	// af's to open through).
	target := filepath.Join(t.TempDir(), "daemon.pid.lock.target")
	if err := os.WriteFile(target, []byte{}, 0600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	link := pidFile + ".lock"
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	ran := false
	err := withDaemonPIDLock(pidFile, time.Time{}, func() error { ran = true; return nil })
	if err == nil {
		t.Fatalf("withDaemonPIDLock succeeded through a symlinked lock; the sidecar must refuse a " +
			"symlink so the lock inode cannot be swapped out from under a holder")
	}
	if ran {
		t.Fatalf("withDaemonPIDLock ran the protected body through a symlinked lock; the sidecar " +
			"must refuse the symlink before acquiring the lock")
	}
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("symlinked lock removed (Lstat err=%v); withDaemonPIDLock must not unlink a user's "+
			"link it refused to open", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("daemon.pid.lock is no longer a symlink (mode=%v); withDaemonPIDLock replaced the "+
			"user's link instead of refusing it", info.Mode())
	}
}
