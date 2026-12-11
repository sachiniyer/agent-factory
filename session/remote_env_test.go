package session

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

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

	entries, err := injectRemoteEnv(spec, cfg, nil, "backend=test", nil)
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

	entries, err := injectRemoteEnv(spec, cfg, []string{"AF8236_HOST"}, "backend=test", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(spec.InjectedEnv) != 2 || len(entries) != 2 {
		t.Fatalf("additive merge failed: %+v", spec.InjectedEnv)
	}
}

func TestInjectRemoteEnvDeniedName(t *testing.T) {
	// The _af*/__af* names are the provisioning wall's loader scratch —
	// admitting them would let an injected binding share storage with the
	// frame parser and get overwritten mid-read (Codex round-4 #8236).
	for _, denied := range []string{
		"AF_SESSION", "AF_TOKEN_REF", "TMUX", "AGENT_FACTORY_HOME",
		"_af", "_af_v", "_af_p", "__af_g", "__af_prov",
	} {
		spec := &ProvisionSpec{}
		cfg := &config.ResolvedConfig{}
		cfg.RemoteEnv = config.RemoteEnvConfig{Names: []string{denied}}
		_, err := injectRemoteEnv(spec, cfg, nil, "backend=test", nil)
		if err == nil {
			t.Fatalf("denied name %s accepted", denied)
		}
		if !strings.Contains(err.Error(), denied) || !strings.Contains(err.Error(), "backend=test") {
			t.Fatalf("error %q should name the denied name and the backend label", err)
		}
	}
}

// backend=docker refuses the names af's own docker client reads for engine
// selection: the `docker run` env block is the CLI's selection env AND the
// bare -e lookup, so an injected DOCKER_HOST or DOCKER_CONTEXT would steer
// which engine creates the container — away from the one provision validated
// and pinned — before it ever reached the container (Codex round-4 #8236).
// Every other backend admits the same names as ordinary remote-side values.
func TestInjectRemoteEnvDockerSelectorDenied(t *testing.T) {
	for _, denied := range []string{
		"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_TLS", "DOCKER_TLS_VERIFY",
		"DOCKER_CERT_PATH", "DOCKER_API_VERSION", "DOCKER_CONFIG",
		"DOCKER_DEFAULT_PLATFORM",
	} {
		spec := &ProvisionSpec{}
		cfg := &config.ResolvedConfig{}
		cfg.RemoteEnv = config.RemoteEnvConfig{Names: []string{denied}}
		_, err := injectRemoteEnv(spec, cfg, nil, "backend=docker", remoteenv.DockerSelectorDenial)
		if err == nil {
			t.Fatalf("docker selector %s accepted for injection", denied)
		}
		if !strings.Contains(err.Error(), denied) || !strings.Contains(err.Error(), "engine") {
			t.Fatalf("error %q should name the selector and say it steers engine selection", err)
		}
	}
	// The same names pass on a backend that does not own a docker client —
	// with a source value present, resolve succeeds and the name travels.
	t.Setenv("DOCKER_HOST", "tcp://remote-docker:2375")
	spec := &ProvisionSpec{}
	cfg := &config.ResolvedConfig{}
	cfg.RemoteEnv = config.RemoteEnvConfig{Names: []string{"DOCKER_HOST"}}
	if _, err := injectRemoteEnv(spec, cfg, nil, "backend=ssh", nil); err != nil {
		t.Fatalf("DOCKER_HOST must stay injectable off the docker backend: %v", err)
	}
	if len(spec.InjectedEnv) != 1 || spec.InjectedEnv[0].Value != "tcp://remote-docker:2375" {
		t.Fatalf("DOCKER_HOST must resolve as an ordinary remote-side value off docker: %+v", spec.InjectedEnv)
	}
}

// The docker client reads generic names too — HOME for its config, PATH for
// credential helpers, the *_PROXY set and ssh-agent vars for engine traffic,
// LD_* for the process itself — so an injected value in the `docker run` env
// steers the host-side client before it can ever reach the container (#8236
// credential review). backend=docker refuses them by name with the
// in-image/docker.run_args remedy; other backends admit them.
func TestInjectRemoteEnvDockerClientSteeringDenied(t *testing.T) {
	for _, denied := range []string{
		"HOME", "PATH", "SSH_AUTH_SOCK", "HTTPS_PROXY", "no_proxy",
		"SSL_CERT_FILE", "LD_PRELOAD", "TMPDIR",
	} {
		spec := &ProvisionSpec{}
		cfg := &config.ResolvedConfig{}
		cfg.RemoteEnv = config.RemoteEnvConfig{Names: []string{denied}}
		_, err := injectRemoteEnv(spec, cfg, nil, "backend=docker", remoteenv.DockerSelectorDenial)
		if err == nil {
			t.Fatalf("client-steering name %s accepted for injection on docker", denied)
		}
		if !strings.Contains(err.Error(), denied) || !strings.Contains(err.Error(), "docker.run_args") {
			t.Fatalf("error %q should name the variable and offer the in-image/run_args remedy", err)
		}
	}
	// The same names resolve fine off docker — they are ordinary
	// remote-side values where no af-owned client reads them.
	t.Setenv("AF8236_STEER_OK", "yes")
	spec := &ProvisionSpec{}
	cfg := &config.ResolvedConfig{}
	cfg.RemoteEnv = config.RemoteEnvConfig{Names: []string{"AF8236_STEER_OK"}}
	if _, err := injectRemoteEnv(spec, cfg, nil, "backend=ssh", nil); err != nil {
		t.Fatalf("non-steering name refused off docker: %v", err)
	}
}

func TestInjectRemoteEnvMissingNamesError(t *testing.T) {
	secret := "af8236-never-echo-me"
	t.Setenv("AF8236_PRESENT", secret)
	spec := &ProvisionSpec{}
	cfg := &config.ResolvedConfig{}
	cfg.RemoteEnv = config.RemoteEnvConfig{Names: []string{"AF8236_PRESENT", "AF8236_ABSENT"}}

	_, err := injectRemoteEnv(spec, cfg, nil, "backend=test", nil)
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

// A docker account/credential-mount boundary decides which names "carry a
// value" from the same source the container list uses — the injected pairs
// overlaid on os.Environ — or a file-only injected name would travel into the
// container while being dropped from the provisioning git env and the
// AF_GIT_FORWARDED marker (#8236 P2).
func TestDockerForwardedNamesIncludeInjected(t *testing.T) {
	const name = "AF8236_FILE_ONLY_BOUNDARY"
	p := &dockerProvisioner{spec: ProvisionSpec{
		SessionEnvPassthrough: []string{name},
		InjectedEnv: []remoteenv.Var{{
			Entry: remoteenv.Entry{Name: name, Source: remoteenv.SourceFile},
			Value: "file-supplied",
		}},
	}}
	if !slices.Contains(p.forwardedEnvNames(), name) {
		t.Fatalf("injected name %s missing from the boundary's forwarded set: %v", name, p.forwardedEnvNames())
	}
}

// The per-host set rides the RECORDED transport on an adoption — the listed
// entry's remote_env applies only while it still resolves to the machine the
// workspace's transport reaches (#8236 P1). A repointed entry must refuse,
// never send the new machine's values to the old one.
func TestSSHAdoptedRemoteEnvBindsRecordedTransport(t *testing.T) {
	adopt := &AdoptSpec{Transport: &RecordedTransport{
		SSHCmd: "ssh -o BatchMode=yes old.example.com",
		SSH: &SSHRuntimeCleanupData{
			Config:   config.SSHConfig{Host: "old.example.com"},
			HostName: "box",
		},
	}}

	// Repointed: the entry now names a different machine — the per-host set
	// must be refused by name.
	spec := &ProvisionSpec{Host: "box", Adopt: adopt}
	cfg := &config.ResolvedConfig{}
	cfg.Hosts = map[string]config.HostConfig{
		"box": {Host: "new.example.com", RemoteEnv: []string{"HOST_TOKEN"}},
	}
	_, _, err := sshProvisionHost(spec, cfg)
	if err == nil {
		t.Fatal("a repointed host entry's remote_env set proceeded on the recorded transport")
	}
	for _, want := range []string{"box", "old.example.com", "new.example.com", "remote_env"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not name %q", err, want)
		}
	}

	// Still resolving: the entry names the recorded machine — the set applies.
	cfg.Hosts = map[string]config.HostConfig{
		"box": {Host: "old.example.com", RemoteEnv: []string{"HOST_TOKEN"}},
	}
	_, listed, err := sshProvisionHost(spec, cfg)
	if err != nil {
		t.Fatalf("same-machine entry refused: %v", err)
	}
	if listed == nil {
		t.Fatal("listed host dropped on a still-resolving adoption")
	}

	// Unprovable: a record with no SSH identity cannot name its machine, so
	// the set is refused rather than delivered blind.
	spec.Adopt = &AdoptSpec{Transport: &RecordedTransport{SSHCmd: "ssh old.example.com"}}
	cfg.Hosts = map[string]config.HostConfig{
		"box": {Host: "old.example.com", RemoteEnv: []string{"HOST_TOKEN"}},
	}
	if _, _, err := sshProvisionHost(spec, cfg); err == nil {
		t.Fatal("remote_env set proceeded with an unverifiable recorded transport")
	}

	// No per-host set, no check: a repointed entry with no remote_env leaf
	// still adopts through the recorded transport as before.
	spec.Adopt = adopt
	cfg.Hosts = map[string]config.HostConfig{
		"box": {Host: "new.example.com"},
	}
	if _, _, err := sshProvisionHost(spec, cfg); err != nil {
		t.Fatalf("empty per-host set blocked the adoption: %v", err)
	}

	// Fresh provision: no recorded transport, so the current entry's set
	// applies unconditionally.
	spec.Adopt = nil
	cfg.Hosts = map[string]config.HostConfig{
		"box": {Host: "new.example.com", RemoteEnv: []string{"HOST_TOKEN"}},
	}
	if _, listed, err := sshProvisionHost(spec, cfg); err != nil || listed == nil {
		t.Fatalf("fresh provision refused or dropped the host: %v %+v", err, listed)
	}
}

// The global remote_env set crosses only to a target the OPERATOR chose —
// a listed host. listed == nil means the repository's own [ssh] table picks
// the machine, and repo-only config never chooses where operator
// credentials land (#8236): the set is refused by name with the remedy,
// never resolved and never sent.
func TestSSHRepoTargetRefusesGlobalRemoteEnv(t *testing.T) {
	cfg := &config.ResolvedConfig{}
	cfg.RemoteEnv.Names = []string{"NPM_TOKEN"}

	// Repo-chosen [ssh] target + a configured global set: refused before any
	// host contact, naming the remedy.
	spec := &ProvisionSpec{}
	_, _, err := sshProvisionHost(spec, cfg)
	if err == nil {
		t.Fatal("global remote_env proceeded toward a repository-chosen [ssh] target")
	}
	for _, want := range []string{"remote_env", "[ssh]", "[hosts.<name>]", "operator"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not name %q", err, want)
		}
	}

	// Nothing configured on a repo target: the provision path is unblocked.
	cfg.RemoteEnv.Names = nil
	if _, listed, err := sshProvisionHost(spec, cfg); err != nil {
		t.Fatalf("no remote_env configured blocked a repo-target provision: %v", err)
	} else if listed != nil {
		t.Fatal("listed host appeared where none was named")
	}

	// A listed host is the operator's own target — the global set applies.
	cfg.RemoteEnv.Names = []string{"NPM_TOKEN"}
	cfg.Hosts = map[string]config.HostConfig{"box": {Host: "box.example.com"}}
	spec.Host = "box"
	if _, listed, err := sshProvisionHost(spec, cfg); err != nil || listed == nil {
		t.Fatalf("operator-chosen listed host refused the global set: %v", err)
	}
}

// Codex's reopen of the P1 finding on the #8236 credential review: the
// recorded-transport comparison ran only when the selected entry carried its
// own remote_env leaf, so a GLOBAL set slipped the check — a session first
// provisioned on a repo-chosen [ssh] target, preserved, and adopted under a
// config that selects a listed host kept listed != nil and rode its recorded
// transport back to the repository's machine with the operator's values.
// Every configured remote_env — the leaf OR the global set — must bind the
// recorded destination before anything resolves or is sent.
func TestSSHAdoptedGlobalRemoteEnvBindsRecordedTransport(t *testing.T) {
	cfg := &config.ResolvedConfig{}
	cfg.RemoteEnv.Names = []string{"NPM_TOKEN"}
	cfg.Hosts = map[string]config.HostConfig{
		"box": {Host: "box.example.com"},
	}

	// Repo-born: the recorded transport reaches the [ssh] target the
	// repository chose; the listed entry resolves elsewhere. The global set
	// must be refused, naming both machines — before any resolution or send.
	spec := &ProvisionSpec{Host: "box", Adopt: &AdoptSpec{Transport: &RecordedTransport{
		SSHCmd: "ssh -o BatchMode=yes repo-target.internal",
		SSH: &SSHRuntimeCleanupData{
			Config: config.SSHConfig{Host: "repo-target.internal"},
		},
	}}}
	_, _, err := sshProvisionHost(spec, cfg)
	if err == nil {
		t.Fatal("global remote_env rode a recorded transport to a repo-chosen machine")
	}
	for _, want := range []string{"remote_env", "repo-target.internal", "box.example.com"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not name %q", err, want)
		}
	}

	// The entry resolving to the recorded machine makes the destination
	// provable — the global set applies.
	cfg.Hosts["box"] = config.HostConfig{Host: "repo-target.internal"}
	if _, _, err := sshProvisionHost(spec, cfg); err != nil {
		t.Fatalf("recorded-machine entry refused the global set: %v", err)
	}

	// A transport that cannot name its machine proves nothing — refused.
	spec.Adopt = &AdoptSpec{Transport: &RecordedTransport{SSHCmd: "ssh repo-target.internal"}}
	if _, _, err := sshProvisionHost(spec, cfg); err == nil {
		t.Fatal("global remote_env proceeded on an unverifiable recorded transport")
	}

	// No remote_env configured anywhere: a repointed entry rides through the
	// recorded transport as before — nothing to bind.
	cfg.RemoteEnv.Names = nil
	cfg.Hosts["box"] = config.HostConfig{Host: "box.example.com"}
	spec.Adopt = &AdoptSpec{Transport: &RecordedTransport{
		SSHCmd: "ssh -o BatchMode=yes repo-target.internal",
		SSH: &SSHRuntimeCleanupData{
			Config: config.SSHConfig{Host: "repo-target.internal"},
		},
	}}
	if _, _, err := sshProvisionHost(spec, cfg); err != nil {
		t.Fatalf("empty remote_env blocked the adoption: %v", err)
	}
}

// The sandbox backend's authorized destination is the global sandbox.ssh
// command itself: an adoption's recorded transport is licensed for the
// remote_env set only while it is that very command. A repointed sandbox.ssh
// leaves the recorded invocation reaching a machine the config no longer
// selects — the operator's values must not follow it (#8236, Codex's reopen
// of the P1 finding).
func TestSandboxAdoptedRemoteEnvBindsRecordedTransport(t *testing.T) {
	cfg := &config.ResolvedConfig{}
	cfg.RemoteEnv.Names = []string{"NPM_TOKEN"}
	cfg.SandboxSSH = "ssh -o BatchMode=yes sandbox.example.com"

	// Repointed: sandbox.ssh now names a different command than the recorded
	// transport — the global set is refused, naming both.
	spec := ProvisionSpec{Adopt: &AdoptSpec{Transport: &RecordedTransport{
		SSHCmd: "ssh -o BatchMode=yes old-sandbox.example.com",
	}}}
	err := sandboxAdoptedRemoteEnvError(spec, cfg)
	if err == nil {
		t.Fatal("global remote_env rode a recorded transport sandbox.ssh no longer names")
	}
	for _, want := range []string{"remote_env", "old-sandbox.example.com", "sandbox.example.com"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not name %q", err, want)
		}
	}

	// The recorded command still matching sandbox.ssh: the destination is the
	// authorized one, so the set applies (whitespace differences are the same
	// command).
	spec.Adopt.Transport.SSHCmd = "  ssh -o BatchMode=yes sandbox.example.com  "
	if err := sandboxAdoptedRemoteEnvError(spec, cfg); err != nil {
		t.Fatalf("the recorded sandbox.ssh refused the global set: %v", err)
	}

	// No remote_env configured: a repointed sandbox.ssh adopts through the
	// recorded transport as before.
	cfg.RemoteEnv.Names = nil
	spec.Adopt.Transport.SSHCmd = "ssh -o BatchMode=yes old-sandbox.example.com"
	if err := sandboxAdoptedRemoteEnvError(spec, cfg); err != nil {
		t.Fatalf("empty remote_env blocked the adoption: %v", err)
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
	env := p.dockerRunEnvironment()
	if !slices.Contains(env, name+"=file-supplied") {
		t.Fatalf("docker run env missing the injected pair: %v", env)
	}
	transport := p.dockerEnvironment()
	if slices.Contains(transport, name+"=file-supplied") {
		t.Fatalf("the injected pair must not reach the host-side transport env — it would redirect engine selection: %v", transport)
	}
	// And argv stays clean — the names list is what runContainer renders into
	// `docker run`, and it holds bare names only.
	for _, n := range names {
		if strings.Contains(n, "=") {
			t.Fatalf("a NAME=value form reached the -e list: %v", names)
		}
	}
}

// A file-sourced injected selector claims its whole precedence group at the
// credential-mount boundary: the re-assert sites must read the SAME overlaid
// env the -e list uses, or the unforwarded sibling's af-default re-assert
// (`GIT_SSH_COMMAND=ssh`) lands after the synthesized twin and clobbers the
// injected value's reach (#8236 review — the dockerEnvironment re-assert and
// the runContainer tail both took raw os.Environ, blind to file-sourced
// claims).
func TestDockerReassertSeesInjectedSelectorClaim(t *testing.T) {
	const name = "GIT_SSH"
	if old, had := os.LookupEnv(name); had {
		// The claim must come from the FILE source alone — an ambient
		// GIT_SSH would mask a missing overlay.
		t.Cleanup(func() { os.Setenv(name, old) })
	}
	os.Unsetenv(name)
	p := &dockerProvisioner{
		program:          "claude",
		credentialMounts: []string{"mount"},
		spec: ProvisionSpec{
			SessionEnvPassthrough: []string{name},
			InjectedEnv: []remoteenv.Var{{
				Entry: remoteenv.Entry{Name: name, Source: remoteenv.SourceFile},
				Value: "/operator/ssh-wrapper",
			}},
		},
	}
	entries := p.containerEnvEmissions()
	if slices.Contains(entries, "GIT_SSH_COMMAND=ssh") {
		t.Fatalf("the injected %s claim must exempt the whole selector group — the sibling's default re-assert stands: %v", name, entries)
	}
	if !slices.Contains(entries, "GIT_SSH_COMMAND") {
		t.Fatalf("the reseated twin GIT_SSH_COMMAND must still emit a bare -e for the injected claim: %v", entries)
	}
}

// Codex on the #8236 credential review: a remote helper that echoes an
// injected value in its complaint — `fatal: cannot exec '<GIT_SSH value>'` —
// must not carry the value back inside the returned output or the stderr an
// error type carries: the ssh/sandbox transport's Run and RunLimited scrub
// every failed command's captured output and its error-attached stderr.
// A successful command's output is protocol and stays byte-exact.
func TestSandboxRunScrubsInjectedValuesFromFailedCommand(t *testing.T) {
	const planted = "provider-token-SECRET-17"
	injected := []remoteenv.Var{{
		Entry: remoteenv.Entry{Name: "PROVIDER_TOKEN", Source: remoteenv.SourceFile},
		Value: planted,
	}}
	p := &sandboxProvisioner{
		spec: ProvisionSpec{InjectedEnv: injected},
		runCommandFn: func(_ time.Duration, _ string, _ io.Reader, _ bool) ([]byte, error) {
			return []byte("fatal: cannot exec '" + planted + "'"), errors.New("exit status 128")
		},
	}

	out, err := p.Run(time.Second, "git clone origin", nil, false)
	if err == nil {
		t.Fatal("the seeded failure must return")
	}
	if strings.Contains(string(out), planted) {
		t.Fatalf("a failed command's output echoed the injected value: %s", out)
	}
	if !strings.Contains(string(out), remoteenv.ScrubMarker) {
		t.Fatalf("the injected value was dropped rather than marked: %s", out)
	}

	// The stderr channel an *exec.ExitError or capturedStderrError carries —
	// the bytes accountReadBackStderr and the chown error text read back —
	// is scrubbed too.
	ee := dockerExecExitErr(1)
	ee.Stderr = []byte("remote helper refused: " + planted)
	p.runCommandFn = func(_ time.Duration, _ string, _ io.Reader, _ bool) ([]byte, error) {
		return nil, ee
	}
	_, err = p.Run(time.Second, "true", nil, false)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("the ExitError must survive the scrub: %v", err)
	}
	if strings.Contains(string(exitErr.Stderr), planted) {
		t.Fatalf("error-carried stderr echoed the injected value: %s", exitErr.Stderr)
	}

	// RunLimited holds the same contract over both return paths.
	p.runCommandFn = func(_ time.Duration, _ string, _ io.Reader, _ bool) ([]byte, error) {
		return []byte("denied by " + planted), errors.New("exit status 1")
	}
	lim, err := p.RunLimited(time.Second, "true", nil, 1<<20)
	if err == nil {
		t.Fatal("the seeded failure must return")
	}
	if strings.Contains(string(lim), planted) {
		t.Fatalf("RunLimited echoed the injected value on failure: %s", lim)
	}

	// Protocol stays byte-exact: a successful command whose answer happens to
	// contain the value is NOT rewritten — the scrub is diagnostic-only.
	p.runCommandFn = func(_ time.Duration, _ string, _ io.Reader, _ bool) ([]byte, error) {
		return []byte("answer containing " + planted + "\n"), nil
	}
	ok, err := p.Run(time.Second, "pwd -P", nil, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(string(ok), planted) {
		t.Fatalf("successful output is protocol and must stay byte-exact: %s", ok)
	}
}

// Codex on the #8236 scrub: readBanner's failure arms cat the agent-server's
// startup log into the returned error — a SUCCESSFUL read (err == nil) that
// bypasses the Run scrubber even though the log describes a failed startup.
// diagOut on the embed covers both the dead-process and the timeout arm.
func TestReadBannerScrubsInjectedValuesFromTheStartupLog(t *testing.T) {
	const planted = "banner-helper-SECRET-33"
	w := &sandboxWorkspace{
		SessionDir: "/d/af-session",
		RemotePID:  "4242",
		spec:       ProvisionSpec{InjectedEnv: []remoteenv.Var{{Entry: remoteenv.Entry{Name: "GIT_SSH", Source: remoteenv.SourceFile}, Value: planted}}},
		shell:      deadProcShell{log: "af: agent-server: fatal: cannot exec '" + planted + "': No such file or directory\n"},
	}
	_, err := w.readBanner(50*time.Millisecond, time.Millisecond, 50*time.Millisecond)
	if err == nil {
		t.Fatal("a dead process must return the startup-log error")
	}
	if strings.Contains(err.Error(), planted) {
		t.Fatalf("a startup log read that succeeds still carries the injected value into the error: %v", err)
	}
	if !strings.Contains(err.Error(), remoteenv.ScrubMarker) {
		t.Fatalf("the injected value was dropped rather than marked: %v", err)
	}
}

// deadProcShell answers every banner poll with the dead marker and every log
// cat with the seeded startup text.
type deadProcShell struct{ log string }

func (s deadProcShell) Run(_ time.Duration, script string, _ io.Reader, _ bool) ([]byte, error) {
	if strings.Contains(script, "kill -0") {
		return []byte(remoteProcDead + "\n"), nil
	}
	return []byte(s.log), nil
}
