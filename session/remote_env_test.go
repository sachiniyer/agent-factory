package session

import (
	"slices"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/remoteenv"
)

// injectRemoteEnv is the resolution seam for every off-box backend — these
// tests pin the merge, the denials, and the no-value-in-errors contract the
// transports rely on.
func TestInjectRemoteEnvResolvesAndMerges(t *testing.T) {
	t.Setenv("AF8236_ALPHA", "alpha-val")
	t.Setenv("AF8236_BETA", "beta-val")
	spec := &ProvisionSpec{SessionEnvPassthrough: []string{"EXISTING_NAME"}}
	cfg := &config.ResolvedConfig{}
	cfg.RemoteEnv = config.RemoteEnvConfig{Names: []string{"AF8236_ALPHA", "AF8236_BETA"}}

	entries, err := injectRemoteEnv(spec, cfg, nil, "backend=test")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(spec.InjectedEnv) != 2 {
		t.Fatalf("InjectedEnv = %+v", spec.InjectedEnv)
	}
	for _, v := range spec.InjectedEnv {
		if v.Source != remoteenv.SourceEnvironment {
			t.Fatalf("%s resolved from %q, want environment", v.Name, v.Source)
		}
	}
	// Entries carry name+source only.
	if len(entries) != 2 || entries[0].Name != "AF8236_ALPHA" {
		t.Fatalf("entries = %+v", entries)
	}
	// The merged name list joins the passthrough filter — that is what admits
	// the names at --session-env, the wrap extras and docker's -e set.
	for _, name := range []string{"EXISTING_NAME", "AF8236_ALPHA", "AF8236_BETA"} {
		if !slices.Contains(spec.SessionEnvPassthrough, name) {
			t.Fatalf("passthrough %v missing %s", spec.SessionEnvPassthrough, name)
		}
	}
}

func TestInjectRemoteEnvPerHostAdditive(t *testing.T) {
	t.Setenv("AF8236_GLOBAL", "g")
	t.Setenv("AF8236_HOST", "h")
	spec := &ProvisionSpec{}
	cfg := &config.ResolvedConfig{}
	cfg.RemoteEnv = config.RemoteEnvConfig{Names: []string{"AF8236_GLOBAL"}}

	entries, err := injectRemoteEnv(spec, cfg, []string{"AF8236_HOST"}, "backend=test")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(spec.InjectedEnv) != 2 || len(entries) != 2 {
		t.Fatalf("additive merge failed: %+v", spec.InjectedEnv)
	}
}

func TestInjectRemoteEnvDeniedName(t *testing.T) {
	for _, denied := range []string{"AF_SESSION", "AF_TOKEN_REF", "TMUX", "AGENT_FACTORY_HOME"} {
		spec := &ProvisionSpec{}
		cfg := &config.ResolvedConfig{}
		cfg.RemoteEnv = config.RemoteEnvConfig{Names: []string{denied}}
		_, err := injectRemoteEnv(spec, cfg, nil, "backend=test")
		if err == nil {
			t.Fatalf("denied name %s accepted", denied)
		}
		if !strings.Contains(err.Error(), denied) || !strings.Contains(err.Error(), "backend=test") {
			t.Fatalf("error %q should name the denied name and the backend label", err)
		}
	}
}

func TestInjectRemoteEnvMissingNamesError(t *testing.T) {
	secret := "af8236-never-echo-me"
	t.Setenv("AF8236_PRESENT", secret)
	spec := &ProvisionSpec{}
	cfg := &config.ResolvedConfig{}
	cfg.RemoteEnv = config.RemoteEnvConfig{Names: []string{"AF8236_PRESENT", "AF8236_ABSENT"}}

	_, err := injectRemoteEnv(spec, cfg, nil, "backend=test")
	if err == nil {
		t.Fatal("missing name accepted")
	}
	if !strings.Contains(err.Error(), "AF8236_ABSENT") {
		t.Fatalf("error %q does not name the missing variable", err)
	}
	// Property 3: an error can name the MISSING variable but never echo the
	// resolved value of any other.
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error %q leaked a resolved value", err)
	}
	if len(spec.InjectedEnv) != 0 {
		t.Fatal("partial set mounted on a failed resolve")
	}
}

// remoteEnvScriptBody is the stdin payload of the file-write step — the only
// place values exist as text. Every value must be shell-quoted, because the
// remote shell sources the file.
func TestRemoteEnvScriptBodyQuotesValues(t *testing.T) {
	vars := []remoteenv.Var{
		{Entry: remoteenv.Entry{Name: "PLAIN"}, Value: "simple"},
		{Entry: remoteenv.Entry{Name: "SPACES"}, Value: "a b c"},
		{Entry: remoteenv.Entry{Name: "QUOTE"}, Value: "it's"},
		{Entry: remoteenv.Entry{Name: "META"}, Value: "$(rm -rf ~);`x`#"},
		{Entry: remoteenv.Entry{Name: "MULTILINE"}, Value: "line1\nline2"},
	}
	body := remoteEnvScriptBody(vars)
	for _, v := range vars {
		if !strings.Contains(body, v.Name+"='") {
			t.Fatalf("assignment for %s is not single-quoted: %q", v.Name, body)
		}
	}
	// The metachar value must appear ONLY inside quotes — sourcing must not
	// execute it. Assert the literal quoted form is present.
	if !strings.Contains(body, "META='$(rm -rf ~);`x`#'") {
		t.Fatalf("metachar value not safely quoted: %q", body)
	}
	if !strings.Contains(body, "MULTILINE='line1\nline2'") {
		t.Fatalf("multiline value not quoted intact: %q", body)
	}
}

// Property 3's argv half: the remote write step's whole argv names the file
// path and nothing else. The values travel on stdin only. This test fails if
// anyone ever moves a value into the command string.
func TestRemoteEnvValuesNeverReachArgv(t *testing.T) {
	values := []string{"sk-secret-1", "another secret value", "x'y\nz"}
	vars := make([]remoteenv.Var, len(values))
	for i, v := range values {
		vars[i] = remoteenv.Var{Entry: remoteenv.Entry{Name: "VAR" + string(rune('A'+i))}, Value: v}
	}
	argv := remoteEnvWriteScript("/remote/dir/" + RemoteEnvFileName)
	for _, v := range values {
		if strings.Contains(argv, v) {
			t.Fatalf("value reached argv: %q", argv)
		}
	}
	if !strings.Contains(argv, "umask 077") {
		t.Fatalf("write argv lost the 0600 posture: %q", argv)
	}
}

// The docker transport: a file-sourced name absent from the daemon's process
// environment must still produce a bare `-e NAME` (resolved via the overlaid
// client env) — and dockerEnvironment must carry the pair so docker's own
// name lookup supplies the value.
func TestDockerInjectedNamesTravelBare(t *testing.T) {
	const name = "AF8236_DOCKER_ONLY"
	spec := ProvisionSpec{
		SessionEnvPassthrough: []string{name},
		InjectedEnv:           []remoteenv.Var{{Entry: remoteenv.Entry{Name: name, Source: remoteenv.SourceFile}, Value: "file-supplied"}},
	}
	p := &dockerProvisioner{spec: spec, program: "claude"}

	names := p.containerEnvironmentNames()
	if !slices.Contains(names, name) {
		t.Fatalf("bare -e %s missing from docker argv list: %v", name, names)
	}
	env := p.dockerEnvironment()
	if !slices.Contains(env, name+"=file-supplied") {
		t.Fatalf("client env missing the injected pair: %v", env)
	}
	// And argv stays clean — the names list is what runContainer renders into
	// `docker run`, and it holds bare names only.
	for _, n := range names {
		if strings.Contains(n, "=") {
			t.Fatalf("a NAME=value form reached the -e list: %v", names)
		}
	}
}
