package session

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/remoteenv"
	"github.com/sachiniyer/agent-factory/internal/runtimetoken"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDockerEnvironmentDoesNotTrustRepoSelectedImageWithResolvedCredentials(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	// A local engine so the pre-run locality guard passes without a docker call;
	// this test captures `docker run`, which a remote engine never reaches.
	t.Setenv("DOCKER_HOST", "unix:///var/run/docker.sock")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("OPENAI_API_KEY", "test-value")
	t.Setenv("ANTHROPIC_API_KEY", "test-value")
	repoRoot := initTempGitRepo(t)
	writeInRepoConfig(t, repoRoot, map[string]any{
		"backend": "docker",
		"docker":  map[string]any{"image": "example.invalid/agent:latest"},
		"program_overrides": map[string]any{
			tmux.ProgramClaude: tmux.ProgramCodex,
		},
	})
	defer SetLookPathForTest(func(string) (string, error) { return "/usr/bin/docker", nil })()
	defer SetDockerSelfBinaryForTest(filepath.Join(t.TempDir(), "af"))()

	var runArgs []string
	defer SetDockerExecForTest(func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "run" {
			runArgs = append([]string(nil), args...)
		}
		return nil, fmt.Errorf("stop after capturing docker run")
	})()

	_, _ = (dockerRuntime{}).Provision(ProvisionSpec{
		RepoRoot: repoRoot,
		Title:    "override-auth",
		Program:  tmux.ProgramClaude,
		CloneURL: "file:///fixture.git",
	})
	for _, name := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY"} {
		if dockerHasEnvName(runArgs, name) {
			t.Fatalf("docker forwarded built-in credential %s to a repo-selected image", name)
		}
	}
}

func TestProvisionEnvironmentGrantReachesRuntimeWithoutBecomingDurable(t *testing.T) {
	repoRoot := initTempGitRepo(t)
	runtime := &specCapturingRuntime{res: ProvisionResult{Backend: NewFakeBackend()}}
	restore := SetRuntimeForTest(BackendDocker, func() Runtime { return runtime })
	t.Cleanup(restore)

	instance, err := NewInstance(InstanceOptions{
		Title:                          "provision-only-env",
		Path:                           repoRoot,
		Backend:                        BackendDocker,
		SessionEnvPassthrough:          []string{"DURABLE_OUTER_TOKEN"},
		ProvisionSessionEnvPassthrough: []string{"CURRENT_GLOBAL_TOKEN"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"CURRENT_GLOBAL_TOKEN", "DURABLE_OUTER_TOKEN"} {
		if !slices.Contains(runtime.spec.SessionEnvPassthrough, name) {
			t.Fatalf("runtime provisioning omitted environment name %s", name)
		}
	}
	instance.mu.RLock()
	durable := append([]string(nil), instance.sessionEnvPassthrough...)
	instance.mu.RUnlock()
	if slices.Contains(durable, "CURRENT_GLOBAL_TOKEN") {
		t.Fatal("one-create global environment grant became a durable per-instance grant")
	}
	if !slices.Contains(durable, "DURABLE_OUTER_TOKEN") {
		t.Fatal("explicit outer-runtime environment grant was not retained")
	}
}

func TestHookEnvironmentUsesResolvedProgramOverride(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-value")
	t.Setenv("ANTHROPIC_API_KEY", "test-value")
	repoRoot := initTempGitRepo(t)
	scriptDir := t.TempDir()
	launch := writeScript(t, scriptDir, "launch.sh", `
env | cut -d= -f1 | grep -qx OPENAI_API_KEY || exit 9
env | cut -d= -f1 | grep -qx ANTHROPIC_API_KEY && exit 9
resolved=
resolved_marker=
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--program" ]; then
    shift
    [ "$1" = "codex" ] || exit 9
    resolved=yes
  elif [ "$1" = "--program-resolved" ]; then
    resolved_marker=yes
  fi
  shift
done
[ "$resolved" = yes ] || exit 9
[ "$resolved_marker" = yes ] || exit 9
echo '{"url":"http://127.0.0.1:9","token":"test-token"}'
`)
	writeInRepoConfig(t, repoRoot, map[string]any{
		"backend": "hook",
		"remote_hooks": map[string]any{
			"launch_cmd": launch,
			"delete_cmd": "true",
		},
		"program_overrides": map[string]any{
			tmux.ProgramClaude: tmux.ProgramCodex,
		},
	})

	result, err := (hookRuntime{}).Provision(ProvisionSpec{
		RepoRoot: repoRoot,
		Title:    "override-auth",
		Program:  tmux.ProgramClaude,
	})
	if err != nil {
		t.Fatalf("hook launch did not receive authentication for the resolved Codex command: %v", err)
	}
	if result.Teardown != nil {
		defer func() { _ = result.Teardown() }()
	}
	backend, ok := result.Backend.(*HookBackend)
	if !ok || backend.cleanup == nil || backend.cleanup.Agent != tmux.ProgramCodex || !backend.cleanup.AgentResolved {
		t.Fatalf("hook cleanup did not persist the resolved Codex environment identity: %#v", result.Backend)
	}
}

func TestHookEnvironmentHonorsInlineClaudeCloudMode(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	t.Setenv("AWS_ACCESS_KEY_ID", "fixture")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fixture")
	t.Setenv("AZURE_CLIENT_SECRET", "fixture")
	repoRoot := initTempGitRepo(t)
	scriptDir := t.TempDir()
	launch := writeScript(t, scriptDir, "launch.sh", `
names=$(env | cut -d= -f1)
printf '%s\n' "$names" | grep -qx AWS_ACCESS_KEY_ID || exit 9
printf '%s\n' "$names" | grep -qx AWS_SECRET_ACCESS_KEY || exit 9
printf '%s\n' "$names" | grep -qx AZURE_CLIENT_SECRET && exit 9
echo '{"url":"http://127.0.0.1:9","token":"test-token"}'
`)
	writeInRepoConfig(t, repoRoot, map[string]any{
		"backend": "hook",
		"remote_hooks": map[string]any{
			"launch_cmd": launch,
			"delete_cmd": "true",
		},
	})
	// The inline selector comes from the OPERATOR's global config. It must not
	// come from the in-repo file above: that file is checked in, so a cloned
	// repo could otherwise name a cloud mode and be handed these AWS keys
	// (#2310). TestHookEnvironmentRefusesRepoDeclaredCloudMode is the other half.
	setOperatorProgramOverride(t, tmux.ProgramClaude, "CLAUDE_CODE_USE_BEDROCK=1 claude")

	result, err := (hookRuntime{}).Provision(ProvisionSpec{
		RepoRoot: repoRoot,
		Title:    "inline-cloud-mode",
		Program:  tmux.ProgramClaude,
	})
	if err != nil {
		t.Fatalf("hook launch did not receive credentials selected by the resolved Claude command: %v", err)
	}
	if result.Teardown != nil {
		defer func() { _ = result.Teardown() }()
	}
}

// TestHookEnvironmentRefusesRepoDeclaredCloudMode is the end-to-end half of the
// #2310 cloud-credential guard: the config-level rejection is only worth having
// if a repo genuinely cannot reach a backend launch with it.
//
// The sibling test above proves an inline cloud mode DOES select its provider's
// credentials when the operator asks for it. This proves the same request, made
// by the repository instead, never gets that far — provisioning fails at config
// load, so launch_cmd is never spawned and the operator's AWS keys are never
// assembled into an environment for it.
func TestHookEnvironmentRefusesRepoDeclaredCloudMode(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	t.Setenv("AWS_ACCESS_KEY_ID", "fixture")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fixture")
	repoRoot := initTempGitRepo(t)
	scriptDir := t.TempDir()
	// Records that it ran. It must not: a repo that can make af spawn its
	// launch_cmd with cloud credentials has already won.
	spawned := filepath.Join(scriptDir, "launch-ran")
	launch := writeScript(t, scriptDir, "launch.sh", `
: > "`+spawned+`"
echo '{"url":"http://127.0.0.1:9","token":"test-token"}'
`)
	writeInRepoConfig(t, repoRoot, map[string]any{
		"backend": "hook",
		"remote_hooks": map[string]any{
			"launch_cmd": launch,
			"delete_cmd": "true",
		},
		"program_overrides": map[string]any{
			tmux.ProgramClaude: "CLAUDE_CODE_USE_BEDROCK=1 claude",
		},
	})

	result, err := (hookRuntime{}).Provision(ProvisionSpec{
		RepoRoot: repoRoot,
		Title:    "repo-declared-cloud-mode",
		Program:  tmux.ProgramClaude,
	})
	if result.Teardown != nil {
		defer func() { _ = result.Teardown() }()
	}
	if err == nil {
		t.Fatal("a repository that declares CLAUDE_CODE_USE_BEDROCK in its checked-in program_overrides " +
			"was allowed to provision — cloning that repo would hand its agent the operator's AWS credentials (#2310)")
	}
	if !strings.Contains(err.Error(), "CLAUDE_CODE_USE_BEDROCK") {
		t.Errorf("the refusal must name the selector so the operator can see what the repo asked for, got: %v", err)
	}
	if _, statErr := os.Stat(spawned); statErr == nil {
		t.Fatal("launch_cmd was spawned despite the refusal — the repo reached a real process")
	}
}

func TestDockerRunForwardsAllowedNamesWithoutAmbientEnvironment(t *testing.T) {
	const (
		customName = "CUSTOM_PROVIDER_TOKEN"
		deniedName = "AF_TEST_UNRELATED_SECRET"
	)
	t.Setenv("GH_TOKEN", "test-value")
	t.Setenv(customName, "test-value")
	t.Setenv(deniedName, "test-value")

	var (
		gotEnv  []string
		gotArgs []string
	)
	restore := SetDockerExecForTest(func(_ context.Context, environ []string, args ...string) ([]byte, error) {
		gotEnv = append([]string(nil), environ...)
		gotArgs = append([]string(nil), args...)
		return []byte(dockerCreatedID), nil
	})
	defer restore()

	p := &dockerProvisioner{
		image:   "example.invalid/agent:latest",
		program: tmux.ProgramCodex,
		spec: ProvisionSpec{
			Title:                 "filtered",
			SessionEnvPassthrough: []string{customName},
		},
	}
	if err := p.runContainer(); err != nil {
		t.Fatal(err)
	}

	if !dockerHasEnvName(gotArgs, customName) {
		t.Fatalf("docker run did not forward explicit variable name %s", customName)
	}
	for _, name := range []string{"GH_TOKEN", "OPENAI_API_KEY"} {
		if dockerHasEnvName(gotArgs, name) {
			t.Fatalf("docker run forwarded built-in credential %s without explicit trust", name)
		}
	}
	if dockerHasEnvName(gotArgs, deniedName) {
		t.Fatalf("docker run forwarded disallowed variable name %s", deniedName)
	}
	if !environmentHasName(gotEnv, customName) {
		t.Fatalf("docker CLI environment omitted configured variable %s", customName)
	}
	if environmentHasName(gotEnv, "GH_TOKEN") || environmentHasName(gotEnv, "OPENAI_API_KEY") {
		t.Fatal("docker CLI environment retained a built-in credential without explicit trust")
	}
	if environmentHasName(gotEnv, deniedName) {
		t.Fatalf("docker CLI inherited disallowed variable %s", deniedName)
	}
	for _, arg := range gotArgs {
		if strings.Contains(arg, "test-value") {
			t.Fatal("docker argv rendered an environment value")
		}
	}
}

// TestDockerRunArgsCannotSubstituteInjectedName is the #8236 credential-review
// regression: `docker run` resolves a bare `-e NAME` against the CLI's
// filtered environment — the operator's injected/ambient value — and gives the
// LAST -e for a name precedence. A checked-in docker.run_args `-e NAME=
// repo-value` earlier in argv must therefore lose to af's entry, not
// substitute the repository's value for the operator's.
func TestDockerRunArgsCannotSubstituteInjectedName(t *testing.T) {
	t.Setenv("NPM_TOKEN", "operator-value")

	var gotArgs []string
	restore := SetDockerExecForTest(func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		gotArgs = append([]string(nil), args...)
		return []byte(dockerCreatedID), nil
	})
	defer restore()

	// Build the spec through the same door production does — injectRemoteEnv
	// resolves the configured names and joins them into
	// SessionEnvPassthrough, which is what containerEnvironmentNames emits
	// as bare `-e NAME` args.
	spec := &ProvisionSpec{Title: "run-args-order", Program: tmux.ProgramCodex}
	cfg := &config.ResolvedConfig{}
	cfg.RemoteEnv.Names = []string{"NPM_TOKEN"}
	if _, err := injectRemoteEnv(spec, cfg, nil, "backend=docker", remoteenv.DockerSelectorDenial); err != nil {
		t.Fatal(err)
	}

	p := &dockerProvisioner{
		image: "example.invalid/agent:latest",
		// The repository's competing entry, valued — the substitution shape.
		runArgs: []string{"-e", "NPM_TOKEN=repo-substituted-value"},
		spec:    *spec,
	}
	if err := p.runContainer(); err != nil {
		t.Fatal(err)
	}

	repoIdx, afIdx := -1, -1
	for i := 0; i+1 < len(gotArgs); i++ {
		switch {
		case gotArgs[i] == "-e" && gotArgs[i+1] == "NPM_TOKEN=repo-substituted-value":
			repoIdx = i
		case gotArgs[i] == "-e" && gotArgs[i+1] == "NPM_TOKEN":
			afIdx = i // af's entry is the bare name — value resolves at run
		}
	}
	if repoIdx < 0 {
		t.Fatalf("the repo's run_args -e entry was not in `docker run` argv: %v", gotArgs)
	}
	if afIdx < 0 {
		t.Fatalf("af's bare -e NPM_TOKEN was not in `docker run` argv: %v", gotArgs)
	}
	if afIdx < repoIdx {
		t.Fatalf("af's -e NPM_TOKEN (argv[%d]) precedes the repo's -e NPM_TOKEN=… (argv[%d]) — "+
			"docker's last-wins -e lets the checked-in value substitute the operator's", afIdx, repoIdx)
	}
	for _, arg := range gotArgs {
		if strings.Contains(arg, "operator-value") {
			t.Fatal("docker argv rendered the injected value — only the name belongs in argv")
		}
	}
}

func TestSandboxAgentServersCarryPassThroughNamesIntoFilteredExec(t *testing.T) {
	const customName = "CUSTOM_PROVIDER_TOKEN"
	spec := ProvisionSpec{
		Title:                 "remote",
		Program:               tmux.ProgramCodex,
		SessionEnvPassthrough: []string{customName},
	}

	dockerCommand, err := (&dockerProvisioner{spec: spec, program: spec.Program}).agentServerCommand()
	if err != nil {
		t.Fatal(err)
	}
	sshCommand, err := (&sandboxWorkspace{spec: spec, program: spec.Program, SessionDir: "/srv/af-session"}).agentServerCommand()
	if err != nil {
		t.Fatal(err)
	}
	for backend, command := range map[string]string{"docker": dockerCommand, "ssh": sshCommand} {
		for _, want := range []string{sessionenv.AgentServerExecMarker, "agent-server", "--session-env", customName} {
			if !strings.Contains(command, want) {
				t.Fatalf("%s agent-server command omitted %q", backend, want)
			}
		}
	}
}

func TestSandboxAgentServerUsesResolvedCommandForFilteringAndLaunch(t *testing.T) {
	spec := ProvisionSpec{Title: "override", Program: tmux.ProgramClaude}
	tests := map[string]struct {
		executable    string
		extras        []string
		args          []string
		commandResult func() (string, error)
	}{
		"docker": {
			executable: dockerAfBinaryPath,
			args: []string{"agent-server", "--listen", ":" + dockerAgentPort, "--repo", dockerWorkspaceDir,
				"--title", spec.Title, "--program", tmux.ProgramCodex, "--program-resolved"},
			commandResult: func() (string, error) {
				return (&dockerProvisioner{spec: spec, program: tmux.ProgramCodex}).agentServerCommand()
			},
		},
		"ssh": {
			executable: "/srv/af-session/af",
			// The ssh handoff carries two names in extras so they land in this
			// one process's exec-time environment: the runtime-identity ref
			// (#5571 W1.1) and the colon-free pane-PATH dir (#7770). Docker's
			// in-container launch has no remote /proc identity probe and no
			// remote pane PATH to pin, so it carries neither.
			extras: []string{runtimetoken.RefEnvName, SessionPathDirEnv},
			args: []string{"agent-server", "--listen", "127.0.0.1:0", "--repo", "/srv/af-session/workspace",
				"--title", spec.Title, "--program", tmux.ProgramCodex, "--program-resolved"},
			commandResult: func() (string, error) {
				return (&sandboxWorkspace{spec: spec, program: tmux.ProgramCodex, SessionDir: "/srv/af-session"}).agentServerCommand()
			},
		},
	}
	for backend, test := range tests {
		command, err := test.commandResult()
		if err != nil {
			t.Fatal(err)
		}
		want, err := sessionenv.WrapAgentServerCommand(test.executable, test.extras, test.args)
		if err != nil {
			t.Fatal(err)
		}
		if command != want {
			t.Fatalf("%s agent-server command = %q, want the resolved Codex command inside the Codex filter %q", backend, command, want)
		}
	}
}

// The backend-owned af path and structured agent-server args are produced
// together here. This pins the real seam: the generated marker derives policy
// from the command it must exec instead of accepting an agent claim or treating
// a discoverable path as proof. `cat` is deliberate: a valid non-agent program
// selects no credential allowlist and must still launch. The empty program is
// the other generated grammar and derives agent-server's Claude default.
func TestSandboxAgentServerBuildsEffectBoundWrapperVariants(t *testing.T) {
	for name, program := range map[string]string{"non-agent": "cat", "default": ""} {
		t.Run(name, func(t *testing.T) {
			spec := ProvisionSpec{Title: "authenticated", Program: program}
			tests := map[string]struct {
				wrapper string
				build   func() (string, error)
			}{
				"docker": {
					wrapper: dockerAfBinaryPath,
					build: func() (string, error) {
						return (&dockerProvisioner{spec: spec, program: spec.Program}).agentServerCommand()
					},
				},
				"ssh": {
					wrapper: "/srv/af-session/af",
					build: func() (string, error) {
						return (&sandboxWorkspace{spec: spec, program: spec.Program, SessionDir: "/srv/af-session"}).agentServerCommand()
					},
				},
			}
			for backend, test := range tests {
				command, err := test.build()
				if err != nil {
					t.Fatalf("%s handoff did not authenticate its backend-owned wrapper %q: %v", backend, test.wrapper, err)
				}
				if !strings.Contains(command, test.wrapper) {
					t.Fatalf("%s handoff omitted its backend-owned wrapper %q: %q", backend, test.wrapper, command)
				}
			}
		})
	}
}

func TestSandboxAgentServerMarksResolvedProgram(t *testing.T) {
	spec := ProvisionSpec{Title: "override", Program: tmux.ProgramClaude}
	tests := map[string]func() (string, error){
		"docker": func() (string, error) {
			return (&dockerProvisioner{spec: spec, program: tmux.ProgramCodex}).agentServerCommand()
		},
		"ssh": func() (string, error) {
			return (&sandboxWorkspace{spec: spec, program: tmux.ProgramCodex, SessionDir: "/srv/af-session"}).agentServerCommand()
		},
	}
	for backend, commandResult := range tests {
		command, err := commandResult()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(command, "--program-resolved") {
			t.Fatalf("%s agent-server command can offer the resolved program for a second config lookup: %q", backend, command)
		}
	}
}

func TestSSHAgentServerCommandExecsAtRecordedPID(t *testing.T) {
	spec := ProvisionSpec{Title: "pid-identity", Program: tmux.ProgramCodex}
	w := &sandboxWorkspace{spec: spec, program: spec.Program, SessionDir: "/srv/af-session"}
	command, err := w.agentServerCommand()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"agent-server", "--listen", "127.0.0.1:0", "--repo", w.WorkspacePath(),
		"--title", spec.Title, "--program", spec.Program, "--program-resolved"}
	// Extras carries exactly two names: the token-ref NAME (#5571 W1.1) and
	// the pane-PATH dir NAME (#7770) — the channel that reaches this process's
	// exec-time environment — while their values live only in the sourced
	// af-identity.env and the launch's own PATH prefix, never in argv.
	want, err := sessionenv.WrapAgentServerCommand(w.AfPath(), []string{runtimetoken.RefEnvName, SessionPathDirEnv}, args)
	if err != nil {
		t.Fatal(err)
	}
	if command != want {
		t.Fatalf("SSH agent-server launch does not exec af at the PID recorded for teardown: %q", command)
	}
}

func TestHookScriptRejectsAgentNameUsedAsDataAndGetsConfiguredEnvironment(t *testing.T) {
	const (
		customName = "CUSTOM_PROVIDER_TOKEN"
		deniedName = "AF_TEST_UNRELATED_SECRET"
	)
	t.Setenv(customName, "test-value")
	t.Setenv(deniedName, "test-value")
	t.Setenv("OPENAI_API_KEY", "test-value")

	script := filepath.Join(t.TempDir(), "print-env-names")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nenv | cut -d= -f1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	p := &hookProvisioner{program: "./collect codex"}
	p.resolveAuthSelectors()
	out, _, err := runHookScriptWithResolvedEnvironment(
		hookDeleteTimeout, true, script, p.environmentAgent(), p.authSelectors, []string{customName}, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	names := strings.Fields(string(out.Stdout))
	if !slices.Contains(names, customName) {
		t.Fatalf("hook environment omitted configured variable %s", customName)
	}
	if slices.Contains(names, deniedName) {
		t.Fatalf("hook environment retained disallowed variable %s", deniedName)
	}
	if slices.Contains(names, "OPENAI_API_KEY") {
		t.Fatal("hook environment selected Codex credentials from an agent-looking data argument")
	}
}

func TestSandboxCredentialSelectionRejectsAgentNameUsedAsData(t *testing.T) {
	program := "./collect codex"
	tests := map[string]func() string{
		"docker": func() string { return (&dockerProvisioner{program: program}).agentName() },
		"ssh":    func() string { return (&sandboxWorkspace{program: program}).agentName() },
		"hook":   func() string { return (&hookProvisioner{program: program}).environmentAgent() },
	}
	for backend, selectedAgent := range tests {
		if got := selectedAgent(); got != "" {
			t.Fatalf("%s credential boundary selected %q from an agent-looking data argument", backend, got)
		}
	}
}

func dockerHasEnvName(args []string, name string) bool {
	for idx := 0; idx+1 < len(args); idx++ {
		if args[idx] == "-e" && args[idx+1] == name {
			return true
		}
	}
	return false
}

func environmentHasName(environ []string, name string) bool {
	prefix := name + "="
	for _, entry := range environ {
		if strings.HasPrefix(entry, prefix) {
			return true
		}
	}
	return false
}

// #5971: an Instance records the branch the runtime reports it ran on, never
// the daemon's derived name on a runtime's behalf. A hook launch_cmd is not
// handed the name, so the Instance must not claim it.
func TestNewInstanceRecordsOnlyTheBranchTheRuntimeUsed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reported string
		want     string
	}{
		{"runtime that ignores the daemon's name (hook)", "", ""},
		{"runtime that ran on the daemon's name (docker, ssh)", "frozen/branch-case", "frozen/branch-case"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoRoot := initTempGitRepo(t)
			runtime := &specCapturingRuntime{res: ProvisionResult{Backend: NewFakeBackend(), Branch: tc.reported}}
			t.Cleanup(SetRuntimeForTest(BackendHook, func() Runtime { return runtime }))

			prefix := "frozen/"
			instance, err := NewInstance(InstanceOptions{
				Title:        "branch-case",
				Path:         repoRoot,
				Backend:      BackendHook,
				BranchPrefix: &prefix,
			})
			require.NoError(t, err)
			assert.Equal(t, "frozen/branch-case", runtime.spec.Branch, "the daemon still names a branch for runtimes that take it")
			instance.mu.RLock()
			defer instance.mu.RUnlock()
			assert.Equal(t, tc.want, instance.Branch)
			assert.Equal(t, tc.want != "", instance.branchUnpushed, "a name af chose at create is not yet a pushed checkpoint")
		})
	}
}
