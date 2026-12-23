package preflight

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

func TestShellWords(t *testing.T) {
	got, err := shellWords(`env FOO=1 '/opt/Claude Code/claude' --flag`, 0)
	if err != nil {
		t.Fatalf("shellWords: %v", err)
	}
	want := []string{"env", "FOO=1", "/opt/Claude Code/claude", "--flag"}
	if len(got) != len(want) {
		t.Fatalf("shellWords len = %d, want %d: %#v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("word %d = %q, want %q (all %#v)", i, got[i], want[i], got)
		}
	}
}

func TestCheckCommand(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "fake-agent")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write executable: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	check, err := CheckCommand("env FOO=1 fake-agent --ready")
	if err != nil {
		t.Fatalf("CheckCommand: %v", err)
	}
	if check.Executable != "fake-agent" || check.Path != exe {
		t.Fatalf("unexpected check: %+v", check)
	}
}

func TestCheckCommandAtUsesLaunchContext(t *testing.T) {
	workDir := t.TempDir()
	binDir := filepath.Join(workDir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	exe := filepath.Join(binDir, "codex")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write executable: %v", err)
	}

	for _, command := range []string{
		"env PATH=bin codex",
		"./bin/codex",
		"env -C bin ./codex",
	} {
		check, err := CheckCommandAt(command, workDir)
		if err != nil {
			t.Fatalf("CheckCommandAt(%q): %v", command, err)
		}
		if check.Path != exe {
			t.Fatalf("CheckCommandAt(%q) path = %q, want %q", command, check.Path, exe)
		}
	}
}

func TestCheckCommandAtRejectsMissingEnvChdir(t *testing.T) {
	if _, err := CheckCommandAt("env -C missing codex", t.TempDir()); err == nil {
		t.Fatal("CheckCommandAt approved an env chdir that will fail before exec")
	}
}

func TestCheckCommandAtUsesShellPathForEnvWrapper(t *testing.T) {
	workDir := t.TempDir()
	binDir := filepath.Join(workDir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write codex: %v", err)
	}

	command := "PATH=bin env codex"
	if _, err := CheckCommandAt(command, workDir); err == nil || !strings.Contains(err.Error(), "env wrapper") {
		t.Fatalf("CheckCommandAt(%q) = %v, want missing env wrapper on the shell-assigned PATH", command, err)
	}

	if err := os.WriteFile(filepath.Join(binDir, "env"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write env: %v", err)
	}
	check, err := CheckCommandAt(command, workDir)
	if err != nil {
		t.Fatalf("CheckCommandAt(%q): %v", command, err)
	}
	if check.Path != filepath.Join(binDir, "codex") {
		t.Fatalf("CheckCommandAt(%q) path = %q, want %q", command, check.Path, filepath.Join(binDir, "codex"))
	}
}

func TestCheckCommandAtAllowsOpaqueWrapperWithoutAgentToken(t *testing.T) {
	workDir := t.TempDir()
	wrapper := filepath.Join(workDir, "my-agent-wrapper")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}

	check, err := CheckCommandAt(wrapper+" --ready", workDir)
	if err != nil {
		t.Fatalf("CheckCommandAt rejected a runnable opaque wrapper: %v", err)
	}
	if check.Executable != wrapper || check.Path != wrapper {
		t.Fatalf("opaque wrapper check = %+v, want executable and path %q", check, wrapper)
	}
}

func TestCheckCommandAtValidatesDetectedAgentBehindWrapper(t *testing.T) {
	workDir := t.TempDir()
	binDir := filepath.Join(workDir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	for _, name := range []string{"ionice"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	t.Setenv("PATH", binDir)

	command := "ionice -c 3 codex"
	if _, err := CheckCommandAt(command, workDir); err == nil || !strings.Contains(err.Error(), "codex") {
		t.Fatalf("CheckCommandAt(%q) = %v, want the missing detected agent to fail preflight", command, err)
	}

	codex := filepath.Join(binDir, "codex")
	if err := os.WriteFile(codex, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write codex: %v", err)
	}
	check, err := CheckCommandAt(command, workDir)
	if err != nil {
		t.Fatalf("CheckCommandAt(%q): %v", command, err)
	}
	if check.Executable != "codex" || check.Path != codex {
		t.Fatalf("wrapped agent check = %+v, want detected agent at %q", check, codex)
	}
}

func TestCheckCommandParsesAndValidatesAbsoluteEnvWrapper(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "env")
	if err := os.WriteFile(envPath, []byte("#!/bin/sh\nexec /usr/bin/env \"$@\"\n"), 0o755); err != nil {
		t.Fatalf("write env wrapper: %v", err)
	}

	missingTarget := filepath.Join(dir, "missing-codex")
	check, err := CheckCommand(envPath + " FOO=1 " + missingTarget)
	if err == nil {
		t.Fatalf("absolute env wrapper approved missing command %q", missingTarget)
	}
	if check.Executable != missingTarget {
		t.Fatalf("checked executable = %q, want env's command %q", check.Executable, missingTarget)
	}

	validTarget := filepath.Join(dir, "codex")
	if err := os.WriteFile(validTarget, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write target: %v", err)
	}
	missingEnv := filepath.Join(t.TempDir(), "env")
	if _, err := CheckCommand(missingEnv + " " + validTarget); err == nil {
		t.Fatalf("approved command whose env wrapper %q does not exist", missingEnv)
	}
}

func TestCheckCommandRejectsNonExecutablePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if _, err := CheckCommand(path); err == nil {
		t.Fatal("expected non-executable path to fail")
	}
}

func TestProgramErrorDisplaysAmp(t *testing.T) {
	err := ProgramError(tmux.ProgramAmp, "amp", errProgramNotFound)
	if !strings.Contains(err.Error(), "Amp is not installed") {
		t.Fatalf("ProgramError() = %q, want Amp display name", err.Error())
	}
}

// TestProgramErrorClassifiesNotExecutable is the #2010 regression lock: a
// present-but-non-executable binary is a permission problem, and the error must
// point the user at chmod, NOT at reinstalling. Collapsing this into "not
// installed or not on PATH" sends them to fix the wrong thing.
func TestProgramErrorClassifiesNotExecutable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fake-agent")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	_, cause := CheckCommand(path)
	if cause == nil {
		t.Fatal("CheckCommand should reject a non-executable path")
	}
	msg := ProgramError(tmux.ProgramClaude, path, cause).Error()
	if strings.Contains(msg, "not installed") {
		t.Errorf("ProgramError() = %q, must NOT say \"not installed\" for a permission error", msg)
	}
	if !strings.Contains(msg, "not executable") {
		t.Errorf("ProgramError() = %q, want a \"not executable\" message", msg)
	}
	if !strings.Contains(msg, "chmod") {
		t.Errorf("ProgramError() = %q, want the chmod remediation", msg)
	}
}

// TestProgramErrorClassifiesMissing pins the other half: a genuinely-absent
// binary still reports "not installed or not on PATH" (via both a resolved path
// that does not exist and a bare name absent from PATH).
func TestProgramErrorClassifiesMissing(t *testing.T) {
	t.Run("absolute path does not exist", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "definitely-absent")
		_, cause := CheckCommand(path)
		if cause == nil {
			t.Fatal("CheckCommand should reject an absent path")
		}
		msg := ProgramError(tmux.ProgramClaude, path, cause).Error()
		if !strings.Contains(msg, "not installed or not on PATH") {
			t.Errorf("ProgramError() = %q, want the not-installed message", msg)
		}
	})

	t.Run("bare name not on PATH", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		_, cause := CheckCommand("definitely-absent-agent")
		if cause == nil {
			t.Fatal("CheckCommand should reject a bare name absent from PATH")
		}
		msg := ProgramError(tmux.ProgramClaude, "definitely-absent-agent", cause).Error()
		if !strings.Contains(msg, "not installed or not on PATH") {
			t.Errorf("ProgramError() = %q, want the not-installed message", msg)
		}
	})
}

// TestProgramErrorDisplaysOpencode pins opencode's display name to the LOWERCASE
// "opencode". The project styles itself that way, so title-casing it to "OpenCode"
// would be wrong copy — and the default arm of agentDisplayName happens to return
// the same string, which is exactly why the explicit case is easy to "tidy away".
// This test makes that a failure rather than a silent copy regression.
//
// It also asserts opencode takes the SUPPORTED-agent branch of ProgramError: the
// remediation must name program_overrides.opencode. If opencode ever fell out of
// tmux.SupportedPrograms, isSupportedAgent would send it to the generic
// `program "opencode" is not installed` fallback, which offers no fix — so this
// doubles as the first-class-agent lock.
func TestProgramErrorDisplaysOpencode(t *testing.T) {
	err := ProgramError(tmux.ProgramOpencode, "opencode", errProgramNotFound)

	if !strings.Contains(err.Error(), "opencode is not installed") {
		t.Fatalf("ProgramError() = %q, want lowercase opencode display name", err.Error())
	}
	for _, wrong := range []string{"OpenCode", "Opencode", "OPENCODE"} {
		if strings.Contains(err.Error(), wrong) {
			t.Errorf("ProgramError() = %q, must style the agent as lowercase %q, not %q",
				err.Error(), "opencode", wrong)
		}
	}
	if !strings.Contains(err.Error(), "program_overrides.opencode") {
		t.Errorf("ProgramError() = %q, want the supported-agent remediation naming program_overrides.opencode", err.Error())
	}
	if strings.Contains(err.Error(), `program "opencode" is not installed`) {
		t.Errorf("ProgramError() = %q, took the unsupported-agent fallback — opencode must be in tmux.SupportedPrograms", err.Error())
	}
}

// #6792 item 2: the check must expose the resolved shell-WRAPPER path beside
// the detected agent's — a relative wrapper is what a worktree qualification
// needs to qualify, not only the agent. `tools/ionice -c 3 codex` carries two
// executable obligations, and ShellExecutable/ShellPath record the first.
func TestCheckCommandAtRecordsShellWrapperPath(t *testing.T) {
	workDir := t.TempDir()
	tools := filepath.Join(workDir, "tools")
	if err := os.MkdirAll(tools, 0o755); err != nil {
		t.Fatalf("mkdir tools: %v", err)
	}
	wrapper := filepath.Join(tools, "ionice")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write codex: %v", err)
	}
	t.Setenv("PATH", binDir)

	check, err := CheckCommandAt("tools/ionice -c 3 codex", workDir)
	if err != nil {
		t.Fatalf("CheckCommandAt: %v", err)
	}
	if check.Executable != "codex" || check.Path != filepath.Join(binDir, "codex") {
		t.Fatalf("agent fields = %q / %q, want codex / %q", check.Executable, check.Path, filepath.Join(binDir, "codex"))
	}
	if check.ShellExecutable != "tools/ionice" || check.ShellPath != wrapper {
		t.Fatalf("wrapper fields = %q / %q, want tools/ionice / %q", check.ShellExecutable, check.ShellPath, wrapper)
	}
	if !check.ShellViaWorkingDir {
		t.Fatal("a relative wrapper token resolves via the working directory — ShellViaWorkingDir must be true")
	}
	if check.PathViaWorkingDir {
		t.Fatal("the agent resolved under an absolute PATH entry — PathViaWorkingDir must be false")
	}
}

// PathViaWorkingDir marks exactly the resolutions that answer differently from
// a different cwd: relative tokens joined to the launch dir, and bare names
// found under relative PATH entries. Absolute tokens and absolute PATH entries
// resolve the same file from anywhere. The shell fields stay empty when the
// shell's executable IS the detected agent.
func TestCheckCommandAtPathViaWorkingDir(t *testing.T) {
	workDir := t.TempDir()
	binDir := filepath.Join(workDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write codex: %v", err)
	}

	rel, err := CheckCommandAt("bin/codex", workDir)
	if err != nil {
		t.Fatalf("CheckCommandAt(bin/codex): %v", err)
	}
	if !rel.PathViaWorkingDir {
		t.Fatal("a relative token resolves via the working directory")
	}
	if rel.ShellExecutable != "" || rel.ShellPath != "" {
		t.Fatalf("shell fields = %q / %q, want empty when the shell's executable is the agent", rel.ShellExecutable, rel.ShellPath)
	}

	relViaPath, err := CheckCommandAt("env PATH=bin codex", workDir)
	if err != nil {
		t.Fatalf("CheckCommandAt(env PATH=bin codex): %v", err)
	}
	if !relViaPath.PathViaWorkingDir {
		t.Fatal("a bare name found under a relative PATH entry resolves via the working directory")
	}

	abs, err := CheckCommandAt(filepath.Join(binDir, "codex"), workDir)
	if err != nil {
		t.Fatalf("CheckCommandAt(abs): %v", err)
	}
	if abs.PathViaWorkingDir {
		t.Fatal("an absolute token resolves the same file from any directory")
	}
}

// An ABSOLUTE env -C breaks the launch-dir dependence: `env -C <abs>
// bin/claude` resolves the same file no matter which directory the session
// starts in, so the resolved path is not worktree content. A RELATIVE -C
// joins onto the launch dir and stays dependent. (PR #6923 review.)
func TestCheckCommandAtEnvChdirAbsolute_NotViaWorkingDir(t *testing.T) {
	workDir := t.TempDir()
	sub := filepath.Join(workDir, "sub")
	binDir := filepath.Join(sub, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	target := filepath.Join(binDir, "claude")
	if err := os.WriteFile(target, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write: %v", err)
	}

	abs, err := CheckCommandAt("env -C "+sub+" bin/claude", workDir)
	if err != nil {
		t.Fatalf("CheckCommandAt(abs -C): %v", err)
	}
	if abs.Path != target || abs.PathViaWorkingDir {
		t.Fatalf("abs -C: Path=%q via=%v, want %q via=false — a -C literal resolves the same file from any launch dir",
			abs.Path, abs.PathViaWorkingDir, target)
	}

	rel, err := CheckCommandAt("env -C sub bin/claude", workDir)
	if err != nil {
		t.Fatalf("CheckCommandAt(rel -C): %v", err)
	}
	if rel.Path != target || !rel.PathViaWorkingDir {
		t.Fatalf("rel -C: Path=%q via=%v, want %q via=true — a relative -C joins the launch dir",
			rel.Path, rel.PathViaWorkingDir, target)
	}
}

// PathCandidates records EVERY PATH location the search tried, in order —
// including locations whose file is missing or non-executable in this
// checkout — so a caller can judge each location's launch-time answer: a
// clean worktree can still resolve a committed file this checkout deleted.
// Path is the first currently-runnable match.
func TestCheckCommandAtCollectsPathCandidates(t *testing.T) {
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	first := filepath.Join(dir1, "codex")
	second := filepath.Join(dir2, "codex")
	for _, p := range []string{first, second} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	t.Setenv("PATH", dir1+string(os.PathListSeparator)+dir2)

	check, err := CheckCommandAt("codex", t.TempDir())
	if err != nil {
		t.Fatalf("CheckCommandAt: %v", err)
	}
	if len(check.PathCandidates) != 2 ||
		check.PathCandidates[0].Path != first || check.PathCandidates[1].Path != second {
		t.Fatalf("PathCandidates = %+v, want [%s %s] in PATH order", check.PathCandidates, first, second)
	}
	if check.Path != first {
		t.Fatalf("Path = %q, want the first match %q", check.Path, first)
	}
}

// A PATH location whose file does not exist in this checkout is still a
// candidate — a clean session worktree can resolve it from the committed
// tree — and Path skips it to the first runnable match.
func TestCheckCommandAt_PathCandidatesKeepMissingLocations(t *testing.T) {
	dir1 := t.TempDir() // intentionally no codex in dir1
	dir2 := t.TempDir()
	second := filepath.Join(dir2, "codex")
	if err := os.WriteFile(second, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write %s: %v", second, err)
	}
	t.Setenv("PATH", dir1+string(os.PathListSeparator)+dir2)

	check, err := CheckCommandAt("codex", t.TempDir())
	if err != nil {
		t.Fatalf("CheckCommandAt: %v", err)
	}
	if len(check.PathCandidates) != 2 ||
		check.PathCandidates[0].Path != filepath.Join(dir1, "codex") ||
		check.PathCandidates[1].Path != second {
		t.Fatalf("PathCandidates = %+v, want the missing location retained ahead of %s",
			check.PathCandidates, second)
	}
	if check.Path != second {
		t.Fatalf("Path = %q, want the first runnable match %q", check.Path, second)
	}
}

// #5779: a relative program override resolves against the session's directory,
// not the checking process's cwd.
func TestLocalSessionPrereqsAtResolvesRelativeOverrideInWorkdir(t *testing.T) {
	if _, err := CheckTmux(); err != nil {
		t.Skip("tmux not available")
	}
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "bin"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bin", "claude"), []byte("#!/bin/sh\n"), 0o755))
	cfg := &config.Config{ProgramOverrides: map[string]string{"claude": "bin/claude"}}

	require.NoError(t, LocalSessionPrereqsConfirmed(cfg, "claude", dir, nil))
	require.Error(t, LocalSessionPrereqsConfirmed(cfg, "claude", t.TempDir(), nil), "a directory without bin/claude must be refused")
}

// TestMissingProgramErrorNamesInstalledAgents pins #6404/#6427: a create whose
// agent is not installed says which supported agents are, and how to pick one,
// without switching anything — and says so plainly when none is.
func TestMissingProgramErrorNamesInstalledAgents(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	cfg := &config.Config{}

	_, cause := CheckProgram(cfg, tmux.ProgramClaude)
	require.Error(t, cause)
	require.True(t, ProgramNotFound(cfg, tmux.ProgramClaude, "", nil))
	msg := MissingProgramError(cfg, tmux.ProgramClaude, "", cause).Error()
	require.Contains(t, msg, "Claude Code is not installed or not on PATH")
	require.Contains(t, msg, "no other supported agent ("+tmux.SupportedProgramsString()+") was found")

	for _, name := range []string{"codex", "devin"} {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"), 0o755))
	}
	require.False(t, ProgramNotFound(cfg, tmux.ProgramCodex, "", nil))
	msg = MissingProgramError(cfg, tmux.ProgramClaude, "", cause).Error()
	require.Contains(t, msg, "Installed: codex, devin.")
	require.Contains(t, msg, "af config set default_program codex")
	require.Less(t, strings.Index(msg, "Installed:"), strings.Index(msg, "Details:"),
		"the alternatives must come before the details a banner truncates")

	// An override counts by the same check a create runs: a wrapper that exists
	// makes its agent installed, one that does not takes it away.
	require.NoError(t, os.WriteFile(filepath.Join(bin, "my-gemini"), []byte("#!/bin/sh\n"), 0o755))
	cfg.ProgramOverrides = map[string]string{tmux.ProgramGemini: "my-gemini --yolo", tmux.ProgramDevin: "absent-devin"}
	require.Contains(t, MissingProgramError(cfg, tmux.ProgramClaude, "", cause).Error(), "Installed: codex, gemini.")

	// A failure that is not "absent" is not dressed up as a missing install.
	notExec := filepath.Join(bin, "aider")
	require.NoError(t, os.WriteFile(notExec, []byte("#!/bin/sh\n"), 0o644))
	require.False(t, ProgramNotFound(cfg, tmux.ProgramAider, "", nil))
}

// TestLocalSessionPrereqsConfirmed pins the #6404 review fix: the daemon's PATH
// can be older than the pane's shell, so a miss is confirmed by the shell before
// it refuses, and only a miss starts one.
func TestLocalSessionPrereqsConfirmed(t *testing.T) {
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not available")
	}
	bin := t.TempDir()
	require.NoError(t, os.Symlink(tmuxPath, filepath.Join(bin, "tmux")))
	t.Setenv("PATH", bin)
	cfg := &config.Config{}
	dir := t.TempDir()

	var asked []string
	shell := func(found, answered bool) ShellFinds {
		return func(name string) (bool, bool) {
			asked = append(asked, name)
			return found, answered
		}
	}

	// Found only by the shell: the create goes ahead.
	require.NoError(t, LocalSessionPrereqsConfirmed(cfg, tmux.ProgramClaude, dir, shell(true, true)))
	require.Equal(t, []string{"claude"}, asked)

	// The shell cannot tell (hung, failed): the create goes ahead.
	require.NoError(t, LocalSessionPrereqsConfirmed(cfg, tmux.ProgramClaude, dir, shell(false, false)))

	// Absent in both: refused, naming the daemon-install fix.
	err = LocalSessionPrereqsConfirmed(cfg, tmux.ProgramClaude, dir, shell(false, true))
	require.ErrorContains(t, err, "Claude Code is not installed or not on PATH")
	require.ErrorContains(t, err, "af daemon install")

	// A found agent never starts a shell.
	require.NoError(t, os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"), 0o755))
	asked = nil
	require.NoError(t, LocalSessionPrereqsConfirmed(cfg, tmux.ProgramClaude, dir, shell(false, true)))
	require.Empty(t, asked)

	// A path-qualified command is not a PATH question: refused without a shell.
	cfg.ProgramOverrides = map[string]string{tmux.ProgramCodex: filepath.Join(dir, "absent-codex")}
	require.Error(t, LocalSessionPrereqsConfirmed(cfg, tmux.ProgramCodex, dir, shell(true, true)))
	require.Empty(t, asked)
}

// TestProgramNotFoundConfirmed pins that the not-found mark asks the shell
// exactly as a create does (#6404): the catalog must not call an agent missing
// that a create would accept.
func TestProgramNotFoundConfirmed(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	cfg := &config.Config{}
	var asked []string
	shell := func(found, answered bool) ShellFinds {
		return func(name string) (bool, bool) {
			asked = append(asked, name)
			return found, answered
		}
	}

	require.False(t, ProgramNotFound(cfg, tmux.ProgramClaude, "", shell(true, true)), "found by the shell: a create accepts it")
	require.Equal(t, []string{"claude"}, asked)
	require.False(t, ProgramNotFound(cfg, tmux.ProgramClaude, "", shell(false, false)), "the shell cannot tell: a create goes ahead")
	require.True(t, ProgramNotFound(cfg, tmux.ProgramClaude, "", shell(false, true)), "absent in both")
	require.True(t, ProgramNotFound(cfg, tmux.ProgramClaude, "", nil), "no confirmation: the checker's PATH alone")

	// A path-qualified command is not a PATH question: no shell is asked.
	asked = nil
	cfg.ProgramOverrides = map[string]string{tmux.ProgramCodex: filepath.Join(t.TempDir(), "absent-codex")}
	require.True(t, ProgramNotFound(cfg, tmux.ProgramCodex, "", shell(true, true)))
	require.Empty(t, asked)
}
