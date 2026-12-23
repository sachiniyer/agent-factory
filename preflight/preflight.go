package preflight

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/envcommand"
	"github.com/sachiniyer/agent-factory/internal/fsprobe"
	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// Program-check outcome sentinels let ProgramError classify a CheckCommand
// failure by kind instead of string-matching. A missing binary is "not
// installed"; a present-but-unrunnable one needs chmod, not a reinstall —
// collapsing the two sends the user to fix the wrong thing (#2010).
var (
	// errProgramNotFound: the executable could not be located — no such file, or
	// absent from PATH.
	errProgramNotFound = errors.New("not installed or not on PATH")
	// errProgramNotExecutable: the executable exists but cannot be run (its
	// permission bits are clear).
	errProgramNotExecutable = errors.New("found but not executable")
)

// ExecutableCandidate is one runnable file a bare-name PATH search found, in
// search order. ViaWorkingDir reports whether that dir entry resolved inside
// the launch directory — the same property PathViaWorkingDir reports for the
// selected match.
type ExecutableCandidate struct {
	Path          string
	ViaWorkingDir bool
}

// ProgramCheck describes the executable a configured agent command resolves to.
type ProgramCheck struct {
	Agent      string
	Command    string
	Executable string
	Path       string
	// ShellExecutable is the token the shell itself launches — the wrapper in
	// `tools/ionice -c 3 claude` — recorded only when it differs from
	// Executable ("" when the shell's executable IS the detected agent, in
	// which case Executable and Path already describe it).
	ShellExecutable string
	// ShellPath is ShellExecutable's resolved absolute path. It stays "" when
	// there is no distinct wrapper or the wrapper could not be resolved — the
	// returned error then describes that failure.
	ShellPath string
	// PathViaWorkingDir reports whether Path's resolution depended on the
	// launch directory: a relative Executable token is joined to it, and a
	// bare name found under a relative or empty PATH entry is resolved inside
	// it — both answer differently from a session worktree's cwd than they do
	// here. An absolute token, a ~ expansion, or a bare name found under an
	// absolute PATH entry resolves the same file from any directory (false).
	// An absolute env -C breaks the dependence the same way: the modeled
	// working dir is then a fixed literal, so a relative token joined to it
	// resolves the same file from any launch directory. On a failed
	// resolution the flag still reports whether the ATTEMPTED lookup depended
	// on the directory — a not-found under a relative PATH entry is true.
	PathViaWorkingDir bool
	// ShellViaWorkingDir is PathViaWorkingDir for ShellPath.
	ShellViaWorkingDir bool
	// PathCandidates lists every PATH location a bare-name search tried, in
	// PATH order — including locations whose file is missing or non-executable
	// in this checkout, which a clean session worktree can still resolve from
	// the committed tree. Path is the first currently-runnable entry. It is
	// empty for a path-form executable (a single-point lookup has no
	// fallbacks) and on failure. A caller proving "would the launch resolve
	// this name" needs the full order: the launch's lookup continues past a
	// missing file exactly the same way.
	PathCandidates []ExecutableCandidate
	// ShellCandidates is PathCandidates for ShellPath's lookup.
	ShellCandidates []ExecutableCandidate
	// LaunchDirKnown reports whether the modeled working dir the agent's
	// resolution anchored at is proven — an opaque prefix (a wrapper, cd)
	// may change the real cwd before exec, leaving WorkingDir filled with
	// the launch dir but unverified. The shell's own lookup is always
	// anchored at the launch dir regardless of this flag.
	LaunchDirKnown bool
}

// CheckTmux verifies that tmux is present and can report its version.
func CheckTmux() (string, error) {
	path, err := exec.LookPath("tmux")
	if err != nil {
		return "", fmt.Errorf("tmux is not installed or not on PATH; install tmux (macOS: brew install tmux; Debian/Ubuntu: sudo apt install tmux) and retry")
	}
	out, err := exec.Command(path, "-V").Output()
	if err != nil {
		return "", fmt.Errorf("tmux is installed at %s but `tmux -V` failed: %w", path, err)
	}
	version := strings.TrimSpace(string(out))
	if version == "" {
		version = path
	}
	return version, nil
}

// CheckProgram resolves agent through cfg.program_overrides and verifies the
// command's executable exists. It does not run the command.
func CheckProgram(cfg *config.Config, agent string) (*ProgramCheck, error) {
	command := config.ResolveProgram(cfg, agent)
	check, err := CheckCommand(command)
	if check != nil {
		check.Agent = agent
	}
	if err != nil {
		return check, err
	}
	return check, nil
}

// CheckCommand verifies the shell executable and, when detectable, the agent it
// launches. It handles common shell shapes used in program_overrides: quotes,
// explicit paths, leading VAR=value assignments, env wrappers, and opaque
// wrappers whose own executable is the only command af can prove.
func CheckCommand(command string) (*ProgramCheck, error) {
	return checkCommand(command, "")
}

// CheckCommandAt verifies command in the same cwd and effective environment its
// tmux launch will use. Handoff calls this before stopping the outgoing agent,
// so wrappers, detected agent executables, relative paths, env -C, and PATH
// assignments must be resolved exactly as the incoming process will see them.
func CheckCommandAt(command, workingDir string) (*ProgramCheck, error) {
	return checkCommand(command, workingDir)
}

func checkCommand(command, workingDir string) (*ProgramCheck, error) {
	command = strings.TrimSpace(command)
	check := &ProgramCheck{Command: command}
	if command == "" {
		return check, fmt.Errorf("command is empty")
	}
	words, err := shellWords(command, 12)
	if err != nil {
		return check, err
	}
	shellExe := shellExecutable(words)
	if shellExe == "" {
		return check, fmt.Errorf("could not find an executable in command %q", command)
	}
	launchDir := workingDir
	if launchDir == "" {
		launchDir, err = os.Getwd()
		if err != nil {
			return check, fmt.Errorf("cannot determine launch directory for command preflight: %w", err)
		}
	}
	launch, err := tmux.CommandEnvironmentFromCommand(command, launchDir)
	if err != nil {
		return check, err
	}
	// Bounded (fsprobe, #7287 review R2): the launch dir is a session's
	// worktree on the agent-swap and manual account-swap paths, which may sit
	// on a mount that no longer answers. A stat that does not answer returns
	// the ErrProbeTimedOut + context.DeadlineExceeded pair, which callers
	// read as a look that did not happen.
	info, statErr := fsprobe.Stat(launch.WorkingDir)
	if statErr != nil {
		return check, &launchDirError{dir: launch.WorkingDir, err: statErr}
	}
	if !info.IsDir() {
		return check, fmt.Errorf("launch directory %q is not a directory", launch.WorkingDir)
	}
	exe := launch.Executable
	check.Executable = exe
	// The shell command and the detected agent are independent executable
	// obligations. For `ionice ... codex`, approving codex alone can still lose
	// the handoff to a missing ionice; approving ionice alone repeats the shipped
	// bug and discovers a missing codex only after teardown. Validate both, using
	// the shell prefix for the wrapper and the shared env/cwd model for the
	// target — and record the wrapper's own resolution on the check, because a
	// caller verifying "would a clean worktree contain this program" needs the
	// wrapper's path too, not only the detected agent's (#6792 item 2).
	if shellExe != exe {
		check.ShellExecutable = shellExe
		shellPath, shellVia, shellCandidates, shellErr := resolveShellExecutableAt(words, shellExe, launchDir)
		check.ShellPath = shellPath
		check.ShellViaWorkingDir = shellVia
		check.ShellCandidates = shellCandidates
		if shellErr != nil {
			kind := "command wrapper"
			if isEnvExecutable(shellExe) {
				kind = "env wrapper"
			}
			return check, fmt.Errorf("%s %q cannot be executed: %w", kind, shellExe, shellErr)
		}
	}
	pathValue, pathSet := os.LookupEnv("PATH")
	if override := launch.Override("PATH"); override.Present {
		pathValue, pathSet = override.Value, override.Set
	}
	check.LaunchDirKnown = launch.LaunchDirKnown()
	// The agent's resolution is anchored at the modeled WorkingDir, which
	// derives from the launch dir unless an absolute env -C replaced it with
	// a fixed literal dir. LaunchDirKnown tracks whether that anchor is
	// proven at all — it does not relax the derivation: an opaque wrapper's
	// unmodeled chdir makes the answer unverified, not launch-independent.
	dirDerivesFromLaunch := launch.WorkingDirFromLaunch()
	path, via, candidates, err := resolveExecutableAt(exe, launch.WorkingDir, pathValue, pathSet, dirDerivesFromLaunch)
	check.Path = path
	check.PathViaWorkingDir = via
	check.PathCandidates = candidates
	if err != nil {
		return check, err
	}
	return check, nil
}

// resolveShellExecutableAt models lookup of the command the shell itself starts.
// Only leading shell assignments affect that lookup; an env-internal PATH= value
// applies later to env's child, and an arbitrary wrapper's later operands cannot
// retroactively change how the wrapper was found. The shell always runs in the
// session's launch directory — env -C and the wrapper's own operands apply to
// the child, never to the shell's own lookup — so its anchor derives from the
// launch dir unconditionally.
func resolveShellExecutableAt(words []string, executable, workingDir string) (string, bool, []ExecutableCandidate, error) {
	pathValue, pathSet := os.LookupEnv("PATH")
	for _, word := range words {
		name, value, assignment := strings.Cut(word, "=")
		if !assignment || !isAssignment(word) {
			break
		}
		if name == "PATH" {
			if !envcommand.IsLiteral(value) {
				return "", false, nil, fmt.Errorf("PATH uses shell expansion; use a literal value for launch preflight")
			}
			pathValue, pathSet = value, true
		}
	}
	return resolveExecutableAt(executable, workingDir, pathValue, pathSet, true)
}

// resolveExecutableAt resolves exe against workingDir and pathValue exactly as
// the launch will, and reports whether that answer depended on the session's
// launch directory. dirDerivesFromLaunch says whether workingDir derives from
// it: false when an absolute env -C made the modeled dir a fixed literal —
// resolutions anchored there are then not worktree answers. A relative path
// token is joined to workingDir, and a bare name found under a relative or
// empty PATH entry is resolved inside it — both answer differently from a
// session worktree's cwd than they do here, so their flag is
// dirDerivesFromLaunch. An absolute token, a ~ expansion, or a bare name
// under an absolute PATH entry resolves the same file from any directory
// (false). On failure the flag still describes the ATTEMPTED lookup — a
// not-found under a launch-dependent PATH entry is true — so a caller can
// tell "could not resolve because of the directory" from "could not resolve
// anywhere". For a bare name the returned candidates are EVERY PATH location
// tried, in order — including files missing or non-executable in this
// checkout — with resolved pointing at the first currently-runnable one.
// The launch's lookup reaches the same locations in the same order, so a
// caller must judge each location's launch-time answer, not only the
// checkout's selection.
func resolveExecutableAt(exe, workingDir, pathValue string, pathSet, dirDerivesFromLaunch bool) (string, bool, []ExecutableCandidate, error) {
	if strings.ContainsRune(exe, filepath.Separator) || strings.HasPrefix(exe, "~") {
		path := config.ExpandTilde(exe)
		if filepath.IsAbs(path) {
			resolved, err := resolveExecutable(path)
			return resolved, false, nil, err
		}
		resolved, err := resolveExecutable(filepath.Join(workingDir, path))
		return resolved, dirDerivesFromLaunch, nil, err
	}
	if !pathSet {
		return "", false, nil, fmt.Errorf("%w: executable %q was not found because PATH is unset", errProgramNotFound, exe)
	}
	var notExecutable string
	var notExecutableVia bool
	var candidates []ExecutableCandidate
	resolved := ""
	resolvedVia := false
	sawVia := false
	for _, dir := range filepath.SplitList(pathValue) {
		via := false
		if dir == "" {
			dir = workingDir
			via = dirDerivesFromLaunch
		} else if !filepath.IsAbs(dir) {
			dir = filepath.Join(workingDir, dir)
			via = dirDerivesFromLaunch
		}
		sawVia = sawVia || via
		candidate := filepath.Join(dir, exe)
		candidates = append(candidates, ExecutableCandidate{Path: candidate, ViaWorkingDir: via})
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		if info.Mode().Perm()&0o111 == 0 {
			if notExecutable == "" {
				notExecutable = candidate
				notExecutableVia = via
			}
			continue
		}
		if resolved == "" {
			resolved, resolvedVia = candidate, via
		}
	}
	if resolved != "" {
		return resolved, resolvedVia, candidates, nil
	}
	if notExecutable != "" {
		return "", notExecutableVia, candidates, fmt.Errorf("%w: executable %q is not executable; run: %s", errProgramNotExecutable, exe,
			shellsuggest.Command("chmod", "+x", notExecutable))
	}
	return "", sawVia, candidates, fmt.Errorf("%w: executable %q was not found on PATH", errProgramNotFound, exe)
}

func resolveExecutable(exe string) (string, error) {
	if strings.ContainsRune(exe, filepath.Separator) || strings.HasPrefix(exe, "~") {
		path := config.ExpandTilde(exe)
		info, err := os.Stat(path)
		if err != nil {
			if os.IsNotExist(err) {
				return "", fmt.Errorf("%w: executable %q does not exist", errProgramNotFound, exe)
			}
			return "", fmt.Errorf("executable %q could not be checked: %w", exe, err)
		}
		if info.IsDir() {
			return "", fmt.Errorf("executable %q is a directory, not a program", exe)
		}
		if info.Mode().Perm()&0o111 == 0 {
			return "", fmt.Errorf("%w: executable %q is not executable; run: %s", errProgramNotExecutable, exe, shellsuggest.Command("chmod", "+x", path))
		}
		return path, nil
	}
	path, err := exec.LookPath(exe)
	if err != nil {
		return "", fmt.Errorf("%w: executable %q was not found on PATH", errProgramNotFound, exe)
	}
	return path, nil
}

// LocalSessionPrereqs verifies the prerequisites needed before creating a
// local tmux-backed session. Remote hook sessions intentionally skip this.
func LocalSessionPrereqs(cfg *config.Config, agent string) error {
	return LocalSessionPrereqsAt(cfg, agent, "")
}

// LocalSessionPrereqsAt is LocalSessionPrereqs for a caller that is not the
// process the session launches from — the daemon validating a remote create. A
// relative program_overrides path resolves against the directory the launch
// uses (the session's repo or workspace), never the checking process's own
// working directory (#5779). An empty workingDir checks from this process's
// own working directory.
func LocalSessionPrereqsAt(cfg *config.Config, agent, workingDir string) error {
	return LocalSessionPrereqsConfirmed(cfg, agent, workingDir, nil)
}

// ShellFinds reports whether the shell the pane runs under finds an executable
// by name; answered is false when it could not tell.
type ShellFinds func(name string) (found, answered bool)

// LocalSessionPrereqsConfirmed is LocalSessionPrereqsAt for a checker whose own
// PATH may be older than the pane's — the daemon, whose PATH was captured at
// `af daemon install` (#6404). A not-found bare name is confirmed with confirm
// before it refuses: the create goes ahead unless the shell also answers
// absent. A found agent never starts a shell. A nil confirm refuses on the
// checker's PATH alone.
func LocalSessionPrereqsConfirmed(cfg *config.Config, agent, workingDir string, confirm ShellFinds) error {
	if _, err := CheckTmux(); err != nil {
		return err
	}
	check, err := checkProgramAt(cfg, agent, workingDir)
	if err == nil {
		return nil
	}
	if confirm != nil && isNotFound(err) {
		if name := shellConfirmable(check); name != "" {
			if found, answered := confirm(name); found || !answered {
				return nil
			}
			return fmt.Errorf("%w (Checked the daemon's PATH and your shell's. If you installed the agent after `af daemon install`, run it again so the daemon picks up the new PATH.)",
				MissingProgramError(cfg, agent, workingDir, err))
		}
	}
	return MissingProgramError(cfg, agent, workingDir, err)
}

// shellConfirmable is the bare name a not-found check may ask the shell about,
// or "" when the miss is not a PATH question (a path-qualified command).
func shellConfirmable(check *ProgramCheck) string {
	name := check.Executable
	if check.ShellExecutable != "" && check.ShellPath == "" {
		name = check.ShellExecutable // the wrapper is what was missing
	}
	if name == "" || strings.ContainsRune(name, filepath.Separator) || strings.HasPrefix(name, "~") {
		return ""
	}
	return name
}

// checkProgramAt runs the program check a local create runs for agent.
func checkProgramAt(cfg *config.Config, agent, workingDir string) (*ProgramCheck, error) {
	command := config.ResolveProgram(cfg, agent)
	if workingDir == "" {
		return CheckCommand(command)
	}
	return CheckCommandAt(command, workingDir)
}

// ProgramNotFound reports whether a local create of agent would be refused
// because its executable is absent — only that. Any other failure (a launch
// directory that did not answer, an unparsable override) is not proof the agent
// is missing, so it reports false (#6427). confirm is applied to a miss exactly
// as LocalSessionPrereqsConfirmed applies it, so the answer matches the create's.
func ProgramNotFound(cfg *config.Config, agent, workingDir string, confirm ShellFinds) bool {
	check, err := checkProgramAt(cfg, agent, workingDir)
	if !isNotFound(err) {
		return false
	}
	if name := shellConfirmable(check); confirm != nil && name != "" {
		found, answered := confirm(name)
		return !found && answered
	}
	return true
}

// MissingProgramError is ProgramError for a local create whose check failed
// with cause. When the agent is not installed it also names the supported
// agents that are, and how to choose one (#6404, #6427). It only suggests:
// nothing is switched and no config is written.
func MissingProgramError(cfg *config.Config, agent, workingDir string, cause error) error {
	command := config.ResolveProgram(cfg, agent)
	if !isNotFound(cause) {
		return ProgramError(agent, command, cause)
	}
	installed := []string{}
	for _, other := range tmux.SupportedPrograms {
		if other == agent {
			continue
		}
		if _, err := checkProgramAt(cfg, other, workingDir); err == nil {
			installed = append(installed, other)
		}
	}
	return programError(agent, command, cause, installed)
}

// ProgramError renders the actionable user-facing error for an agent that
// failed its preflight check. It classifies the cause so the lead line points
// at the real fix: a missing binary says "not installed or not on PATH" (fix:
// install), a present-but-non-executable one says "found but not executable"
// with a chmod hint (fix: chmod +x, NOT reinstall), and anything else reports
// the actual error rather than a misleading not-installed message (#2010).
func ProgramError(agent, command string, cause error) error {
	return programError(agent, command, cause, nil)
}

// programError is ProgramError with the supported agents found installed, for
// a not-found cause: nil when they were not looked for.
func programError(agent, command string, cause error, installed []string) error {
	name := agentDisplayName(agent)
	supported := isSupportedAgent(agent)

	// subject and remediation are the supported/unsupported dimension, which is
	// orthogonal to the failure kind below.
	subject := name
	remediation := fmt.Sprintf("set program_overrides.%s in ~/.agent-factory/config.toml", agent)
	if !supported {
		subject = fmt.Sprintf("program %q", agent)
		remediation = "fix the command in config"
	}

	var launchDir *launchDirError
	switch {
	case errors.As(cause, &launchDir) && errors.Is(cause, fsprobe.ErrProbeTimedOut):
		// The launch directory did not answer: nothing is wrong with the
		// program, and the fix is the mount (#7292).
		return fmt.Errorf("the launch directory %s did not answer, so %s was not checked (resolved command: %q); check that its mount (NFS, FUSE, sshfs) is responding, then retry. Details: %v",
			launchDir.dir, subject, command, cause)
	case isNotExecutable(cause):
		return fmt.Errorf("%s was found but is not executable (resolved command: %q). Make it executable (chmod +x), choose another agent, or %s. Details: %v",
			subject, command, remediation, cause)
	case isNotFound(cause):
		installWord := name
		if !supported {
			installWord = "it"
		}
		switch {
		case installed == nil:
			return fmt.Errorf("%s is not installed or not on PATH (resolved command: %q). Install %s, choose another agent, or %s. Details: %v",
				subject, command, installWord, remediation, cause)
		case len(installed) == 0:
			return fmt.Errorf("%s is not installed or not on PATH (resolved command: %q), and no other supported agent (%s) was found either. Install %s, or %s. Details: %v",
				subject, command, tmux.SupportedProgramsString(), installWord, remediation, cause)
		default:
			return fmt.Errorf("%s is not installed or not on PATH (resolved command: %q). Installed: %s. Choose one for this session, or make it your default: af config set default_program %s. Or install %s, or %s. Details: %v",
				subject, command, strings.Join(installed, ", "), installed[0], installWord, remediation, cause)
		}
	default:
		return fmt.Errorf("%s could not be started (resolved command: %q). Choose another agent, or %s. Details: %v",
			subject, command, remediation, cause)
	}
}

// launchDirError is a launch directory the preflight could not use: its stat
// failed, or did not answer within its bound.
type launchDirError struct {
	dir string
	err error
}

func (e *launchDirError) Error() string {
	return fmt.Sprintf("launch directory %q cannot be used: %v", e.dir, e.err)
}

func (e *launchDirError) Unwrap() error { return e.err }

// isNotExecutable reports whether cause is a present-but-unrunnable binary — a
// permission problem that chmod, not a reinstall, fixes.
func isNotExecutable(cause error) bool {
	return errors.Is(cause, errProgramNotExecutable) || errors.Is(cause, fs.ErrPermission)
}

// isNotFound reports whether cause is a genuinely-absent binary, whether from a
// resolved path that does not exist or a bare name absent from PATH.
func isNotFound(cause error) bool {
	return errors.Is(cause, errProgramNotFound) ||
		errors.Is(cause, fs.ErrNotExist) ||
		errors.Is(cause, exec.ErrNotFound)
}

func agentDisplayName(agent string) string {
	switch agent {
	case tmux.ProgramClaude:
		return "Claude Code"
	case tmux.ProgramCodex:
		return "Codex"
	case tmux.ProgramAider:
		return "Aider"
	case tmux.ProgramGemini:
		return "Gemini"
	case tmux.ProgramAmp:
		return "Amp"
	case tmux.ProgramOpencode:
		// Lowercase on purpose: the project styles itself "opencode", and its
		// binary and docs render it that way. Listed explicitly even though the
		// default arm would return the same string, so this reads as a decision
		// rather than an omission a later reader "fixes" to "OpenCode".
		return "opencode"
	case tmux.ProgramDevin:
		return "Devin"
	default:
		if agent == "" {
			return "the configured agent"
		}
		return agent
	}
}

func isSupportedAgent(agent string) bool {
	for _, p := range tmux.SupportedPrograms {
		if agent == p {
			return true
		}
	}
	return false
}

func shellWords(input string, limit int) ([]string, error) {
	var words []string
	var b strings.Builder
	var quote rune
	escaped := false
	inWord := false

	flush := func() {
		if inWord {
			words = append(words, b.String())
			b.Reset()
			inWord = false
		}
	}

	for _, r := range input {
		if escaped {
			b.WriteRune(r)
			inWord = true
			escaped = false
			continue
		}
		switch quote {
		case '\'':
			if r == '\'' {
				quote = 0
			} else {
				b.WriteRune(r)
				inWord = true
			}
			continue
		case '"':
			switch r {
			case '"':
				quote = 0
			case '\\':
				escaped = true
			default:
				b.WriteRune(r)
				inWord = true
			}
			continue
		}

		switch {
		case unicode.IsSpace(r):
			flush()
			if limit > 0 && len(words) >= limit {
				return words, nil
			}
		case r == '\'' || r == '"':
			quote = r
			inWord = true
		case r == '\\':
			escaped = true
		default:
			b.WriteRune(r)
			inWord = true
		}
	}
	if escaped {
		b.WriteRune('\\')
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote in command %q", input)
	}
	flush()
	return words, nil
}
