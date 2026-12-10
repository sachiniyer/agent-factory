//go:build linux

package tmux

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/agentaccount"
	"github.com/sachiniyer/agent-factory/internal/shellquote"
	"github.com/sachiniyer/agent-factory/internal/systemdunit"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// TestFirstDaemonSessionImportsEnvironmentAfterServerBootstrap covers the
// no-server edge where the daemon creates the dedicated server between its
// initial existence probe and new-session. The first client must still extend
// update-environment so agent credentials reach that pane without becoming
// persistent server-global environment.
func TestFirstDaemonSessionImportsEnvironmentAfterServerBootstrap(t *testing.T) {
	testguard.IsolateTmux(t)
	dir := t.TempDir()
	// The agent executable lives outside the session's working directory: an
	// absolute program path INSIDE the workdir is repository content and earns
	// no credential grant under the #5265 predicate.
	binDir := t.TempDir()
	systemdRun := filepath.Join(binDir, "systemd-run")
	script := `#!/bin/sh
set -eu
while [ "$#" -gt 0 ]; do
    case "$1" in
        --user|--scope|--quiet|--collect|--unit=*|--property=*|--expand-environment=*) shift ;;
        --) shift; break ;;
        *) exit 64 ;;
    esac
done
exec "$@"
`
	if err := os.WriteFile(systemdRun, []byte(script), 0o700); err != nil {
		t.Fatalf("write systemd-run shim: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(systemdunit.DaemonMarkerEnv, systemdunit.DaemonUnitName)
	t.Setenv("SYSTEMD_EXEC_PID", strconv.Itoa(os.Getpid()))
	t.Setenv("OPENAI_API_KEY", "bootstrap-secret")
	restore := ConfigureDaemonServer(t.TempDir())
	t.Cleanup(restore)

	markerPath := filepath.Join(dir, "credential-observed")
	agentPath := filepath.Join(binDir, ProgramCodex)
	agent := `#!/bin/sh
test "${OPENAI_API_KEY:-}" = bootstrap-secret || exit 9
: >"$1"
` + testguard.BoundedSpin(time.Second, 5*time.Minute) + `
`
	if err := os.WriteFile(agentPath, []byte(agent), 0o700); err != nil {
		t.Fatalf("write agent shim: %v", err)
	}
	session := NewTmuxSession("first-daemon-environment", strings.Join([]string{
		shellquote.Quote(agentPath), shellquote.Quote(markerPath),
	}, " "))
	if err := session.Start(dir); err != nil {
		t.Fatalf("start first session after dedicated server bootstrap: %v", err)
	}
	t.Cleanup(func() { _, _ = session.CloseAndWaitForPaneExit() })
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(markerPath); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("first pane did not receive its approved OPENAI_API_KEY: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestRealPaneEnvironmentIsFiltered reads variable names from the pane
// process's own /proc environment on the package's private tmux server. It
// covers the full production chain: Start -> tmux -> internal exec shim ->
// agent-named program, including a pre-existing tmux server.
func TestRealPaneEnvironmentIsFiltered(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skipf("tmux not available: %v", err)
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not available: %v", err)
	}
	const (
		customName = "CUSTOM_PROVIDER_TOKEN"
		deniedName = "AF_TEST_UNRELATED_SECRET"
	)
	t.Setenv("ANTHROPIC_API_KEY", "test-value")
	t.Setenv(deniedName, "test-value")
	forceNewSessionEnvMarkers(t, true)

	// Create the private package tmux server before the Codex authentication and
	// explicit pass-through variables enter the client environment. This makes
	// the test exercise the existing-server import path instead of accidentally
	// passing because a fresh server snapshotted the values at startup.
	seedName := "af_session_env_seed"
	seedServer := exec.Command("tmux", "new-session", "-d", "-s", seedName, "sleep", "30")
	if err := seedServer.Run(); err != nil {
		t.Fatal("could not prepare the isolated pre-existing tmux server")
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", "="+seedName).Run() })
	originalUpdateEnvironment, err := exec.Command("tmux", "show-options", "-gv", "update-environment").Output()
	if err != nil {
		t.Fatal("could not read the isolated tmux server environment policy")
	}
	t.Setenv("OPENAI_API_KEY", "test-value")
	t.Setenv(customName, "test-value")

	dir := t.TempDir()
	namesPath := filepath.Join(dir, "environment-names")
	pushMarkerPath := filepath.Join(dir, "push-complete")
	workspacePath := filepath.Join(dir, "workspace")
	remotePath := filepath.Join(dir, "remote.git")
	if err := os.Mkdir(workspacePath, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "--bare", remotePath},
		{"-C", workspacePath, "init"},
	} {
		if err := exec.Command("git", args...).Run(); err != nil {
			t.Fatal("could not prepare the isolated Git push fixture")
		}
	}
	if err := os.WriteFile(filepath.Join(workspacePath, "tracked.txt"), []byte("session environment push\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-C", workspacePath, "add", "tracked.txt"},
		{"-C", workspacePath, "-c", "user.name=Agent Factory Test", "-c", "user.email=test@example.invalid", "commit", "-m", "test session push"},
		{"-C", workspacePath, "remote", "add", "origin", remotePath},
	} {
		if err := exec.Command("git", args...).Run(); err != nil {
			t.Fatal("could not prepare the isolated Git push fixture")
		}
	}
	// The agent executable lives outside the session's working directory: an
	// absolute program path INSIDE the workdir is repository content and earns
	// no credential grant under the #5265 predicate.
	binDir := t.TempDir()
	agentPath := filepath.Join(binDir, ProgramCodex)
	program := "#!/bin/sh\n" +
		"test -n \"$OPENAI_API_KEY\" && test -n \"$CUSTOM_PROVIDER_TOKEN\" || exit 9\n" +
		"tr '\\000' '\\n' < /proc/$$/environ | sed 's/=.*//' | sort > \"$1.partial\" && mv -f \"$1.partial\" \"$1\"\n" +
		"if git -C \"$2\" push origin HEAD:refs/heads/session-env-e2e >/dev/null 2>&1; then : > \"$3\"; fi\n" +
		testguard.BoundedSpin(time.Second, 5*time.Minute) + "\n"
	if err := os.WriteFile(agentPath, []byte(program), 0o700); err != nil {
		t.Fatal(err)
	}

	session := NewTmuxSession("real-env-boundary", strings.Join([]string{
		shellquote.Quote(agentPath), shellquote.Quote(namesPath), shellquote.Quote(workspacePath), shellquote.Quote(pushMarkerPath),
	}, " "))
	if err := session.SetEnvPassthrough([]string{customName}); err != nil {
		t.Fatal(err)
	}
	if err := session.Start(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = session.CloseAndWaitForPaneExit() })
	restoredUpdateEnvironment, err := exec.Command("tmux", "show-options", "-gv", "update-environment").Output()
	if err != nil {
		t.Fatal("could not read the restored tmux server environment policy")
	}
	if string(restoredUpdateEnvironment) != string(originalUpdateEnvironment) {
		t.Fatal("session launch did not restore the existing tmux server environment policy")
	}

	var names []string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(namesPath)
		if err == nil && len(data) > 0 {
			names = strings.Fields(string(data))
			if _, pushErr := os.Stat(pushMarkerPath); pushErr == nil {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(names) == 0 {
		t.Fatal("pane did not report its environment names")
	}
	if _, err := os.Stat(pushMarkerPath); err != nil {
		t.Fatal("pane process could not push with its filtered environment")
	}
	if err := exec.Command("git", "--git-dir", remotePath, "rev-parse", "--verify", "refs/heads/session-env-e2e").Run(); err != nil {
		t.Fatal("pane push did not create the expected remote branch")
	}
	t.Logf("pane environment: count=%d names=%s", len(names), strings.Join(names, ","))
	for _, want := range []string{"PATH", "HOME", "AF_SESSION", "AF_SESSION_GEN", "GH_TOKEN", "OPENAI_API_KEY", customName} {
		if want == "GH_TOKEN" && os.Getenv(want) == "" {
			continue
		}
		if !slices.Contains(names, want) {
			t.Fatalf("pane environment omitted allowed variable %s", want)
		}
	}
	for _, denied := range []string{deniedName, "ANTHROPIC_API_KEY"} {
		if slices.Contains(names, denied) {
			t.Fatalf("pane environment retained disallowed variable %s", denied)
		}
	}
}

// TestAccountScopedShellTabInheritsSelectedCredentials is the #3340 regression:
// a shell tab is a sibling tmux session, but its credential identity belongs to
// the parent agent session. The shell must receive the selected account root and
// must not receive the daemon's ambient API key.
func TestAccountScopedShellTabInheritsSelectedCredentials(t *testing.T) {
	testguard.IsolateTmux(t)
	forceNewSessionEnvMarkers(t, true)
	// This process stands in for the daemon: it owns the capability the new
	// windows claim, and serves the claim socket they connect to (#4731).
	forceLaunchCapabilityOwner(t, true)

	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	accountDir, err := agentaccount.Register(home, ProgramCodex, "work")
	if err != nil {
		t.Fatalf("register fixture account: %v", err)
	}
	ambientHome := filepath.Join(home, "ambient-codex")
	t.Setenv("CODEX_HOME", ambientHome)
	t.Setenv("OPENAI_API_KEY", "ambient-must-not-reach-tab")
	t.Setenv("HOME", home)
	profile := "export CODEX_HOME=" + shellquote.Quote(ambientHome) + "\n" +
		"export OPENAI_API_KEY=ambient-must-not-reach-tab\n"
	if err := os.WriteFile(filepath.Join(home, ".bash_profile"), []byte(profile), 0o600); err != nil {
		t.Fatalf("write ambient login profile: %v", err)
	}

	dir := t.TempDir()
	// The agent executable lives outside the session's working directory: a
	// PATH entry inside the workdir that holds it is repository content and
	// earns no credential grant under the #5265 predicate.
	binDir := t.TempDir()
	agentPath := filepath.Join(binDir, ProgramCodex)
	if err := os.WriteFile(agentPath, []byte("#!/bin/sh\n"+testguard.BoundedSpin(time.Second, 5*time.Minute)+"\n"), 0o700); err != nil {
		t.Fatalf("write agent fixture: %v", err)
	}
	reportPath := filepath.Join(dir, "shell-environment")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	agent := NewTmuxSession("account-tab-parent", ProgramCodex)
	agent.SetAccountForAgent(ProgramCodex, "work")
	if err := agent.Start(dir); err != nil {
		t.Fatalf("start account-scoped parent session: %v", err)
	}
	t.Cleanup(func() { _, _ = agent.CloseAndWaitForPaneExit() })
	assertAccountScopedNewWindow(t, agent, accountDir, dir)
	if output, err := exec.Command(
		"tmux", "set-option", "-t", ExactTarget(agent.SanitizedName()), "default-command", "",
	).CombinedOutput(); err != nil {
		t.Fatalf("clear pre-fix agent default command: %v: %s", err, output)
	}
	for name, value := range map[string]string{
		"CODEX_HOME":     ambientHome,
		"OPENAI_API_KEY": "ambient-must-not-reach-tab",
	} {
		if output, err := exec.Command(
			"tmux", "set-environment", "-t", ExactTarget(agent.SanitizedName()), name, value,
		).CombinedOutput(); err != nil {
			t.Fatalf("install pre-fix agent environment %s: %v: %s", name, err, output)
		}
	}
	restoredAgent := NewTmuxSessionFromSanitizedName(agent.SanitizedName(), ProgramCodex)
	restoredAgent.SetAccountForAgent(ProgramCodex, "work")
	result, err := restoredAgent.RestoreWithResult(dir)
	if err != nil {
		t.Fatalf("restore account-scoped parent session: %v", err)
	}
	if result != RestoreReattached {
		t.Fatalf("restored live agent result = %v, want reattached", result)
	}
	assertAccountScopedNewWindow(t, restoredAgent, accountDir, dir)

	shell, err := agent.NewShellSiblingSession("af_account-tab-shell", "/bin/sh")
	if err != nil {
		t.Fatalf("prepare shell tab: %v", err)
	}
	if err := shell.Start(dir); err != nil {
		t.Fatalf("open shell tab: %v", err)
	}
	t.Cleanup(func() { _, _ = shell.CloseAndWaitForPaneExit() })
	storedEnvironment, err := exec.Command(
		"tmux", "show-environment", "-t", "="+shell.SanitizedName(),
	).Output()
	if err != nil {
		t.Fatalf("inspect shell tab tmux environment: %v", err)
	}
	stored := strings.Split(string(storedEnvironment), "\n")
	if !slices.Contains(stored, "CODEX_HOME="+accountDir) {
		t.Fatalf("tmux did not store the selected account root; environment:\n%s", storedEnvironment)
	}
	for _, line := range stored {
		if strings.HasPrefix(line, "OPENAI_API_KEY=") {
			t.Fatalf("tmux stored the ambient API identity for the account shell: %q", line)
		}
	}
	reportCommand := atomicReport(reportPath,
		"printf 'CODEX_HOME=%s\\n' \"${CODEX_HOME-<unset>}\"; "+
			"if [ \"${OPENAI_API_KEY+x}\" = x ]; then printf 'OPENAI_API_KEY=present\\n'; "+
			"else printf 'OPENAI_API_KEY=absent\\n'; fi") + "\n"
	if err := shell.SendRawKeys([]byte(reportCommand)); err != nil {
		t.Fatalf("inspect account-scoped shell environment: %v", err)
	}

	got := waitForReport(t, "shell tab", reportPath)
	if !strings.Contains(got, "CODEX_HOME="+accountDir+"\n") {
		t.Fatalf("shell tab did not inherit selected account root; report:\n%s", got)
	}
	if strings.Contains(got, "CODEX_HOME="+ambientHome+"\n") {
		t.Fatalf("shell tab inherited ambient credential root; report:\n%s", got)
	}
	if !strings.Contains(got, "OPENAI_API_KEY=absent\n") {
		t.Fatalf("shell tab inherited ambient API credentials; report:\n%s", got)
	}

	assertAccountScopedNewWindow(t, shell, accountDir, dir)

	process := agent.NewSiblingSession("af_account-tab-process", "sleep 30")
	if err := process.Start(dir); err != nil {
		t.Fatalf("open process tab: %v", err)
	}
	t.Cleanup(func() { _, _ = process.CloseAndWaitForPaneExit() })
	assertAccountScopedNewWindow(t, process, accountDir, dir)
}

// TestAccountLoaderNamesKeepIfSetAtThePane is the #7555 end-to-end: the
// keep-if-set names are decided at the pane boundary, where the forwarded
// value actually lives. A forwarded GIT_CONFIG_COUNT reaches the agent's own
// environment with its value; an unforwarded loader name arrives defined-EMPTY
// — never absent, or a repository .env could claim it — and the same answer
// holds in a restored session's tmux-created window, whose pane inherits the
// imported session environment through the same boundary.
func TestAccountLoaderNamesKeepIfSetAtThePane(t *testing.T) {
	testguard.IsolateTmux(t)
	forceNewSessionEnvMarkers(t, true)
	// This process stands in for the daemon: it owns the capability the new
	// windows claim, and serves the claim socket they connect to (#4731).
	forceLaunchCapabilityOwner(t, true)

	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	accountDir, err := agentaccount.Register(home, ProgramGemini, "work")
	if err != nil {
		t.Fatalf("register fixture account: %v", err)
	}
	// The operator's claim: GIT_CONFIG_COUNT forwarded AND set. The indexed
	// pair must exist or git fails the count inside this process's own git
	// calls — af does not soften GIT_CONFIG_* semantics.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "safe.directory")
	t.Setenv("GIT_CONFIG_VALUE_0", "/work")
	// Unforwarded loader names must be genuinely absent from the client env:
	// an ambient value is exactly what the claim test must not mistake.
	for _, name := range []string{
		"CLOUD_SHELL", "GCE_METADATA_IP", "GCE_METADATA_HOST", "GIT_CONFIG_PARAMETERS", "GEMINI_CLI_USE_COMPUTE_ADC",
		"DEBUG_AUTH", "DETECT_GCP_RETRIES", "METADATA_SERVER_DETECTION",
	} {
		_ = os.Unsetenv(name)
	}

	dir := t.TempDir()
	binDir := t.TempDir()
	agentPath := filepath.Join(binDir, ProgramGemini)
	reportPath := filepath.Join(dir, "agent-environment")
	// The fixture reports its own process environment — the agent's, not a
	// shell's — so the assertion reaches the final hop, not an intermediate.
	// The pane command is the bare program name: an account launch proves the
	// pane's argv against af's generated-argument declaration, and a positional
	// report-path argument is not part of that declaration.
	agent := "#!/bin/sh\n" +
		"env | grep -E '^(GIT_CONFIG_COUNT|CLOUD_SHELL|GEMINI_CLI_HOME)=' | sort > " +
		shellquote.Quote(reportPath+".partial") +
		" && mv -f " + shellquote.Quote(reportPath+".partial") + " " + shellquote.Quote(reportPath) + "\n" +
		testguard.BoundedSpin(time.Second, 5*time.Minute) + "\n"
	if err := os.WriteFile(agentPath, []byte(agent), 0o700); err != nil {
		t.Fatalf("write agent fixture: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	session := NewTmuxSession("account-loader-names", ProgramGemini)
	session.SetAccountForAgent(ProgramGemini, "work")
	if err := session.SetEnvPassthrough([]string{"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0"}); err != nil {
		t.Fatal(err)
	}
	if err := session.Start(dir); err != nil {
		t.Fatalf("start account-scoped gemini session: %v", err)
	}
	t.Cleanup(func() { _, _ = session.CloseAndWaitForPaneExit() })

	got := waitForReport(t, "agent pane", reportPath)
	if !strings.Contains(got, "GIT_CONFIG_COUNT=1\n") {
		t.Fatalf("the forwarded value is the operator's claim and must reach the agent; report:\n%s", got)
	}
	if !strings.Contains(got, "CLOUD_SHELL=\n") {
		t.Fatalf("an unforwarded loader name must reach the agent defined-EMPTY so a repository .env cannot claim it; report:\n%s", got)
	}
	if !strings.Contains(got, "GEMINI_CLI_HOME="+accountDir+"\n") {
		t.Fatalf("the account root must reach the agent; report:\n%s", got)
	}

	// The restored session inherits the same boundary: the imported session
	// environment still carries the forwarded value, and the per-pane shim
	// decides keep-if-set identically.
	restored := NewTmuxSessionFromSanitizedName(session.SanitizedName(), ProgramGemini)
	restored.SetAccountForAgent(ProgramGemini, "work")
	if err := restored.SetEnvPassthrough([]string{"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0"}); err != nil {
		t.Fatal(err)
	}
	result, err := restored.RestoreWithResult(dir)
	if err != nil {
		t.Fatalf("restore account-scoped gemini session: %v", err)
	}
	if result != RestoreReattached {
		t.Fatalf("restored session result = %v, want reattached", result)
	}
	assertLoaderScopedNewWindow(t, restored, accountDir, dir)
}

func assertLoaderScopedNewWindow(t *testing.T, session *TmuxSession, accountDir, dir string) {
	t.Helper()
	if output, err := exec.Command("tmux", "set-option", "-t", ExactTarget(session.SanitizedName()), "default-shell", "/bin/bash").CombinedOutput(); err != nil {
		t.Fatalf("select profile-reading default shell: %v: %s", err, output)
	}
	newPane, err := exec.Command(
		"tmux", "new-window", "-dP", "-F", "#{pane_id}", "-t", "="+session.SanitizedName()+":",
	).Output()
	if err != nil {
		t.Fatalf("open tmux-created shell window: %v", err)
	}
	newWindowReport := filepath.Join(dir, session.SanitizedName()+"-loader-window-environment")
	newWindowCommand := atomicReport(newWindowReport,
		"printf 'GIT_CONFIG_COUNT=%s\\nCLOUD_SHELL=%s\\nGEMINI_CLI_HOME=%s\\n' "+
			"\"${GIT_CONFIG_COUNT-<unset>}\" \"${CLOUD_SHELL-<unset>}\" \"${GEMINI_CLI_HOME-<unset>}\"")
	target := strings.TrimSpace(string(newPane))
	if output, err := exec.Command("tmux", "send-keys", "-t", target, "-l", newWindowCommand).CombinedOutput(); err != nil {
		t.Fatalf("write new-window probe: %v: %s", err, output)
	}
	if output, err := exec.Command("tmux", "send-keys", "-t", target, "Enter").CombinedOutput(); err != nil {
		t.Fatalf("submit new-window probe: %v: %s", err, output)
	}
	got := waitForReport(t, "tmux-created window", newWindowReport)
	want := "GIT_CONFIG_COUNT=1\nCLOUD_SHELL=\nGEMINI_CLI_HOME=" + accountDir + "\n"
	if got != want {
		t.Fatalf("restored window did not inherit the keep-if-set boundary; report:\n%s", got)
	}
}

func assertAccountScopedNewWindow(t *testing.T, session *TmuxSession, accountDir, dir string) {
	t.Helper()
	// An unqualified tmux new-window uses the session's default command. It must
	// not fall back to a login shell that can restore ambient credentials from a
	// profile after af established the account boundary.
	if output, err := exec.Command("tmux", "set-option", "-t", ExactTarget(session.SanitizedName()), "default-shell", "/bin/bash").CombinedOutput(); err != nil {
		t.Fatalf("select profile-reading default shell: %v: %s", err, output)
	}
	newPane, err := exec.Command(
		"tmux", "new-window", "-dP", "-F", "#{pane_id}", "-t", "="+session.SanitizedName()+":",
	).Output()
	if err != nil {
		t.Fatalf("open tmux-created shell window: %v", err)
	}
	newWindowReport := filepath.Join(dir, session.SanitizedName()+"-new-window-environment")
	if err := os.Remove(newWindowReport); err != nil && !os.IsNotExist(err) {
		t.Fatalf("clear prior new-window report: %v", err)
	}
	newWindowCommand := atomicReport(newWindowReport,
		"printf 'CODEX_HOME=%s\\nOPENAI_API_KEY=%s\\n' \"${CODEX_HOME-<unset>}\" \"${OPENAI_API_KEY-<unset>}\"")
	target := strings.TrimSpace(string(newPane))
	if output, err := exec.Command("tmux", "send-keys", "-t", target, "-l", newWindowCommand).CombinedOutput(); err != nil {
		t.Fatalf("write new-window probe: %v: %s", err, output)
	}
	if output, err := exec.Command("tmux", "send-keys", "-t", target, "Enter").CombinedOutput(); err != nil {
		t.Fatalf("submit new-window probe: %v: %s", err, output)
	}
	got := waitForReport(t, "tmux-created window", newWindowReport)
	if got != "CODEX_HOME="+accountDir+"\nOPENAI_API_KEY=<unset>\n" {
		t.Fatalf("tmux-created window escaped account scoping; report:\n%s", got)
	}
}

// reportDeadline bounds how long a probe shell has to publish its environment
// report. It is a liveness bound only: with atomicReport doing the writing, no
// value of it can expose a half-written report to waitForReport.
const reportDeadline = 3 * time.Second

// atomicReport renders the shell fragment that runs body and publishes its
// output as the report at path. body writes to a temp file beside path, and a
// rename moves it in — rename(2) within one directory is atomic, so a reader
// watching path sees the finished report or no file at all.
//
// The alternative — write the report in place and have the reader poll for
// "non-empty" — is what #3618 was: a probe that truncated the file, wrote its
// first line, and was read in the gap before its second. The reader took a
// one-line report as the whole thing and the OPENAI_API_KEY assertion fired,
// accusing production of a credential leak it never committed. Publishing by
// rename makes that window unobservable rather than merely unlikely, so no
// poll predicate has to encode where the writer's last line ends.
//
// body is a shell command list with no trailing separator, and must not itself
// redirect stdout. The temp file is truncated on every write, so a leftover
// from an earlier probe cannot be published by a later one.
func atomicReport(path, body string) string {
	partial := shellquote.Quote(path + reportPartialSuffix)
	return "{ " + body + "; } > " + partial + " && mv -f " + partial + " " + shellquote.Quote(path)
}

// reportPartialSuffix names the temp file atomicReport writes before renaming.
// waitForReport reads it when it gives up, because how far the writer got is
// the one thing a stalled probe owes whoever reads the failure.
const reportPartialSuffix = ".partial"

// waitForReport returns the completed report that writer published at path.
//
// Because reports arrive by rename, the file's existence *is* the completion
// condition and this poll cannot hand back a partial one. Missing the deadline
// therefore means exactly one thing — the writer never finished — and the
// failure says so, naming the path and quoting whatever was there instead of
// letting a content assertion downstream read a slow shell as a product defect.
func waitForReport(t *testing.T, writer, path string) string {
	t.Helper()
	var (
		report  []byte
		lastErr error
	)
	deadline := time.Now().Add(reportDeadline)
	for {
		report, lastErr = os.ReadFile(path)
		if lastErr == nil && len(report) > 0 {
			return string(report)
		}
		if !time.Now().Before(deadline) {
			if lastErr == nil {
				t.Fatalf("%s never completed its environment report: %s was published empty within %s (contents %q)",
					writer, path, reportDeadline, report)
			}
			partial, partialErr := os.ReadFile(path + reportPartialSuffix)
			if partialErr != nil {
				t.Fatalf("%s never completed its environment report: neither %s nor its %s temp appeared within %s (%v)",
					writer, path, reportPartialSuffix, reportDeadline, lastErr)
			}
			t.Fatalf("%s never completed its environment report: %s was never renamed into place within %s; the unfinished temp held:\n%s",
				writer, path, reportDeadline, partial)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
