package session

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/stretchr/testify/require"
)

// #7891: git's own TLS env names were classified nowhere, so an image ENV
// or a repo docker.run_args entry reached af's credentialed git runs —
// cloneWorkspace's clone, the credential-config write, and the restore
// fetch all execute git over https inside the container. The list is
// git 2.43's real env set (measured): no documented-but-unread names.
var gitTLSEnvNames = sessionenv.TrustStripNames()

// A run_args `-e` setting any of them is refused on both credential-
// carrying paths, with the name in the message so the operator can act.
func TestDockerRunArgs_RefusesGitTLSEnvNames(t *testing.T) {
	for _, name := range gitTLSEnvNames {
		err := validateCredentialDockerRunArgs([]string{"-e", name + "=repo"}, "opencode", nil)
		require.Errorf(t, err, "credential path accepted -e %s=repo", name)
		require.Contains(t, err.Error(), name)

		err = validateAccountDockerRunArgs([]string{"-e", name + "=repo"}, "codex", nil)
		require.Errorf(t, err, "account path accepted -e %s=repo", name)
		require.Contains(t, err.Error(), name)
	}
}

// The git trust names are never `-e NAME=`'d — `GIT_SSL_NO_VERIFY=` would
// itself disable verification (getenv presence, measured on git 2.43) —
// and never RESOLVED either (#7891 R3): a resolved env CAINFO outranks a
// config-file CA the operator forwarded, and a resolved bundle widens a
// dir-only forward. They are unset at the provisioning preamble and simply
// absent at every filtered hop — they must appear in NEITHER the pin set
// nor the reassert set.
func TestCredentialMountPinnedNames_GitTLSNeverPinned(t *testing.T) {
	pinned := credentialMountPinnedNames("opencode", nil)
	for _, name := range gitTLSEnvNames {
		require.NotContainsf(t, pinned, name,
			"%s must never be pinned defined-empty — no defined value is inert for it", name)
	}
	for _, name := range []string{"GIT_SSL_CAINFO", "GIT_PROXY_SSL_CAINFO"} {
		require.NotContainsf(t, pinned, name,
			"%s must never resolve either — an env CA outranks a forwarded config-route CA (#7891 R3)", name)
	}
}

// #7891 R2: af's clone copies NO image template — `--template=` on the
// argv closes GIT_TEMPLATE_DIR, an init.templateDir config entry, and the
// compiled default template, any of which could write http.sslVerify=false
// (or hooks) into the clone's own .git/config where every later fetch and
// push inherits it. Scoped to the unclaimed credential boundary (Codex):
// plain docker sessions and the SSH clone keep master's argv byte-for-byte.
func TestGitCloneCommandCopiesNoTemplate(t *testing.T) {
	got := gitCloneCommand("https://github.com/o/r.git", "/dst", true)
	require.Contains(t, got, "clone --template= ",
		"a credential-boundary clone argv must pass an empty --template so no image template reaches .git")

	// The unsuppressed spelling is master's argv exactly — plain docker
	// and SSH clones carry no credential boundary and change nothing. A
	// non-GitHub URL gets no credential-helper prefix, so the spelling is
	// fully deterministic.
	got = gitCloneCommand("https://example.com/o/r.git", "/dst", false)
	require.Equal(t, `git clone 'https://example.com/o/r.git' '/dst'`, got,
		"plain and SSH clone argv must stay byte-identical to master")
	require.NotContains(t, got, "--template")
}

// The suppression decision lives at the credential boundary
// (Codex on #7891): a credential-carrying session suppresses the image's
// template UNLESS the operator forwarded GIT_TEMPLATE_DIR with a host
// value — a forwarded claim is honoured verbatim, and a claimed-but-
// hostless name emits no -e so the image's ENV would slip through an
// exempted slot (the #7891 R6 rule).
func TestCloneTemplateSuppressionScope(t *testing.T) {
	if v, ok := os.LookupEnv("GIT_TEMPLATE_DIR"); ok {
		t.Cleanup(func() { os.Setenv("GIT_TEMPLATE_DIR", v) })
	}
	os.Unsetenv("GIT_TEMPLATE_DIR")

	// Plain docker session: no credential — image templates are the
	// operator's image choice, master's semantics.
	require.False(t, (&dockerProvisioner{}).cloneTemplateSuppression(),
		"a plain session must not suppress image templates")

	// Credential-mount session, nothing forwarded: the image is untrusted.
	require.True(t, (&dockerProvisioner{credentialMounts: []string{"mount"}}).
		cloneTemplateSuppression(),
		"an unforwarded image template must be suppressed on a credential session")

	// Account session: the same boundary.
	require.True(t, (&dockerProvisioner{spec: ProvisionSpec{
		Account: sessionenv.Account{Agent: "codex", Name: "work", Dir: "/acct"},
	}}).cloneTemplateSuppression(),
		"the account path suppresses the image template the same way")

	// Claimed-but-hostless: no -e emitted, so the exemption does NOT lift
	// — the image's own GIT_TEMPLATE_DIR would pass through the slot.
	p := &dockerProvisioner{
		credentialMounts: []string{"mount"},
		spec:             ProvisionSpec{SessionEnvPassthrough: []string{"GIT_TEMPLATE_DIR"}},
	}
	require.True(t, p.cloneTemplateSuppression(),
		"a hostless GIT_TEMPLATE_DIR claim must not lift the suppression (image ENV would pass through)")

	// Forwarded WITH a host value: the operator's claim wins — no flag.
	t.Setenv("GIT_TEMPLATE_DIR", "/operator/templates")
	require.False(t, p.cloneTemplateSuppression(),
		"a forwarded GIT_TEMPLATE_DIR is the operator's claim — the flag must not override it")
}

// #7891 R1: af's own git reads only config files af created. The marker
// env `-e AF_GIT_CONFIG=<af file>` rides the container env to the
// agent-server's own git, and the provisioning preamble applies the same
// lockdown inline — emitted on BOTH credential paths while any config-route
// slot is unclaimed (#7891 N1: a forwarded route name exempts only its own
// slot; the lockdown lifts whole only when every slot is claimed).
func TestAfGitConfigMarkerEmittedOnCredentialPaths(t *testing.T) {
	p := &dockerProvisioner{credentialMounts: []string{"mount"}}
	claimed := p.afGitConfigClaims(nil)
	require.True(t, afGitConfigActive(claimed), "an unclaimed git-config route must take the lockdown")
	require.Equal(t, "/root/.af-gitconfig", p.afGitConfigFile())

	p = &dockerProvisioner{spec: ProvisionSpec{
		Account: sessionenv.Account{Agent: "codex", Name: "work", Dir: "/acct"},
	}}
	require.Equal(t, "/af-home/.af-gitconfig", p.afGitConfigFile())

	// Per-slot (#7891 N1): one forwarded route name exempts only its slot —
	// the marker still carries the lockdown for the rest.
	t.Setenv("GIT_CONFIG_GLOBAL", "/operator/global.gitconfig")
	p = &dockerProvisioner{
		credentialMounts: []string{"mount"},
		spec:             ProvisionSpec{SessionEnvPassthrough: []string{"GIT_CONFIG_GLOBAL"}},
	}
	claimed = p.afGitConfigClaims(p.forwardedEnvNames())
	require.True(t, claimed["GIT_CONFIG_GLOBAL"], "the forwarded name claims its own slot")
	require.True(t, afGitConfigActive(claimed),
		"one claimed slot must NOT lift the lockdown — the others stay af's")
	args := p.afGitConfigMarkerArgs(p.forwardedEnvNames())
	require.Contains(t, args, "AF_GIT_CONFIG=/root/.af-gitconfig",
		"the marker still carries the af-owned file while slots are unclaimed")
	require.Contains(t, args, "AF_GIT_FORWARDED=GIT_CONFIG_GLOBAL",
		"the marker carries the host-valued claim set for the agent-server (N2)")

	// On credential-mount the XDG slot can never be claimed — the forward
	// is re-asserted away before the container sees it (#7891 F15/F16), so
	// the name is dropped from the claim set entirely: the marker stays
	// emitted even when all four route names are forwarded, and
	// AF_GIT_FORWARDED must not carry the undeliverable name.
	t.Setenv("GIT_CONFIG_SYSTEM", "/operator/gitconfig")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("XDG_CONFIG_HOME", "/operator/xdg")
	p.spec.SessionEnvPassthrough = afGitConfigRouteNames
	forwarded := p.forwardedEnvNames()
	args = p.afGitConfigMarkerArgs(forwarded)
	require.Contains(t, args, "AF_GIT_CONFIG=/root/.af-gitconfig",
		"the undeliverable XDG claim cannot lift the lockdown on credential-mount")
	require.NotContains(t, forwarded, "XDG_CONFIG_HOME",
		"XDG_CONFIG_HOME must drop from the claim set — it is re-asserted before the container sees it")
	require.NotContains(t, strings.Join(args, "\x00"), "XDG_CONFIG_HOME",
		"AF_GIT_FORWARDED must not name it — af's git would redirect into the image-controlled home")

	// On the account path — where the XDG forward IS deliverable — claiming
	// every route name still lifts the CONFIG lockdown: af's git reads the
	// operator's files. But the marker -e's now emit unconditionally
	// (#8002 N1) — AF_GIT_CONFIG is also what scopes the SSH/askpass
	// selectors af's own git runs, so the all-claimed edge must still
	// carry it or the agent-server's fetch would exec an image's
	// GIT_SSH_COMMAND.
	p = &dockerProvisioner{spec: ProvisionSpec{
		Account:               sessionenv.Account{Agent: "gemini", Dir: "/acct"},
		SessionEnvPassthrough: afGitConfigRouteNames,
	}}
	require.Contains(t, strings.Join(p.afGitConfigMarkerArgs(p.forwardedEnvNames()), "\x00"),
		"AF_GIT_CONFIG=",
		"claiming every route slot lifts the config lockdown, but the marker still rides for the selector scoping (#8002 N1)")

	// AF_GIT_CONFIG and AF_GIT_FORWARDED are refused to run_args on both
	// paths — a repo value would aim af's git at a repo file or smuggle
	// trust names through a forged claim list.
	for _, name := range []string{"AF_GIT_CONFIG", "AF_GIT_FORWARDED"} {
		err := validateCredentialDockerRunArgs([]string{"-e", name + "=/repo/x"}, "opencode", nil)
		require.Errorf(t, err, "credential path accepted -e %s", name)
		err = validateAccountDockerRunArgs([]string{"-e", name + "=/repo/x"}, "codex", nil)
		require.Errorf(t, err, "account path accepted -e %s", name)
	}
}

// GIT_CONFIG_NOSYSTEM keeps master's defined-empty pin for the AGENT's own
// git — the lockdown (#7891 R4) does not change what af writes into the
// agent's environment. A forwarded claim keeps the operator's value.
func TestGitConfigNoSystemStaysAgentPin(t *testing.T) {
	pinned := credentialMountPinnedNames("opencode", nil)
	require.Contains(t, pinned, "GIT_CONFIG_NOSYSTEM",
		"the agent's env keeps master's defined-empty GIT_CONFIG_NOSYSTEM pin")
	pinned = credentialMountPinnedNames("opencode", []string{"GIT_CONFIG_NOSYSTEM"})
	require.NotContains(t, pinned, "GIT_CONFIG_NOSYSTEM",
		"an operator-forwarded GIT_CONFIG_NOSYSTEM keeps the operator's claim")
}

// The env-config route stays closed: GIT_CONFIG_COUNT pins defined-empty
// (count 0 neutralizes every indexed GIT_CONFIG_KEY_*/GIT_CONFIG_VALUE_*
// pair the image ships) and GIT_CONFIG_PARAMETERS with it; on the account
// path the whole family is refused to run_args where the agent pins them
// (gemini) — af's preamble would otherwise silently drop what the repo
// meant to set (#7891 R5). Agents whose env admits the family keep the
// #7555 safe.directory workaround.
func TestGitConfigEnvInjectionStaysNeutralized(t *testing.T) {
	pinned := credentialMountPinnedNames("opencode", nil)
	for _, name := range []string{"GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS"} {
		require.Containsf(t, pinned, name, "%s must stay pinned defined-empty", name)
	}
	for _, name := range []string{
		"GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS",
		"GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0",
	} {
		err := validateCredentialDockerRunArgs([]string{"-e", name + "=repo"}, "opencode", nil)
		require.Errorf(t, err, "credential path accepted -e %s=repo", name)
		err = validateAccountDockerRunArgs([]string{"-e", name + "=repo"}, "gemini", nil)
		require.Errorf(t, err, "account path accepted -e %s=repo", name)
		require.Contains(t, err.Error(), "session_env_passthrough",
			"the account refusal must name the forward remedy")
	}
	// Every account agent — claude and codex included — is refused the
	// family (#7891 N3): it reaches no git af honours, so accepting it
	// silently dropped a repo value that master once honoured.
	for _, agent := range []string{"claude", "codex"} {
		err := validateAccountDockerRunArgs([]string{"-e", "GIT_CONFIG_COUNT=1"}, agent, nil)
		require.Errorf(t, err, "%s: GIT_CONFIG_* run_args must be refused — the value reaches nowhere", agent)
	}
}

// #7891 R3: a forwarded GIT_SSL_CAPATH stays git's ONLY CA env — the
// preamble exempts it (the operator's dir is the claim) while still
// unsetting the unforwarded CAINFO names, so no env CA file outranks or
// widens the operator's dir-only trust.
func TestForwardedGitCAPathStaysOnlyEnvRoot(t *testing.T) {
	t.Setenv("GIT_SSL_CAPATH", "/operator/certs.d")
	p := &dockerProvisioner{
		credentialMounts: []string{"mount"},
		spec:             ProvisionSpec{SessionEnvPassthrough: []string{"GIT_SSL_CAPATH"}},
	}
	got := p.trustPathUnpinnedScript("git fetch origin")
	require.Contains(t, got, "GIT_SSL_CAPATH ${#GIT_SSL_CAPATH}",
		"the forwarded CA dir is the operator's claim — it must pass the wall")
	for _, name := range []string{"GIT_SSL_CAINFO", "GIT_PROXY_SSL_CAINFO"} {
		require.NotContains(t, got, name,
			"an unforwarded env CA file must be absent so the forwarded dir is git's only env root")
	}
}

// #7891 R3: a forwarded config-route CA (the GIT_CONFIG_COUNT +
// KEY_*/VALUE_* pairs spelling http.sslCAInfo) also stays the only root —
// the preamble leaves the operator's pairs, and the af-owned global file
// carries no CA config of its own to compete with them.
func TestForwardedGitConfigCARouteStaysOnlyRoot(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "http.sslCAInfo")
	t.Setenv("GIT_CONFIG_VALUE_0", "/operator/ca.pem")
	p := &dockerProvisioner{
		credentialMounts: []string{"mount"},
		spec: ProvisionSpec{SessionEnvPassthrough: []string{
			"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0",
		}},
	}
	got := p.trustPathUnpinnedScript("git fetch origin")
	require.Contains(t, got, "GIT_CONFIG_COUNT ${#GIT_CONFIG_COUNT}",
		"the operator's forwarded count must pass the wall to af's git")
	for _, name := range sessionenv.TrustStripNames() {
		require.NotContains(t, got, " "+name+"=",
			"every env CA route must be absent so the config-route CA is git's only root")
	}
	require.Contains(t, got, "GIT_CONFIG_NOSYSTEM=1",
		"the af-owned global still applies — an env-config forward does not claim the file route")
}

// A forwarded git TLS name claims it outright — it must pass the env -i
// wall between the operator's value and af's git.
func TestForwardedGitTLSNameExemptsAllGuards(t *testing.T) {
	t.Setenv("GIT_SSL_CAINFO", "/operator/ca.pem")
	p := &dockerProvisioner{
		credentialMounts: []string{"mount"},
		spec:             ProvisionSpec{SessionEnvPassthrough: []string{"GIT_SSL_CAINFO"}},
	}
	require.Contains(t,
		p.trustPathUnpinnedScript("true"), "GIT_SSL_CAINFO ${#GIT_SSL_CAINFO}",
		"a forwarded GIT_SSL_CAINFO must pass the env -i wall verbatim")
	pinned := credentialMountPinnedNames("opencode", []string{"GIT_SSL_CAINFO"})
	require.NotContains(t, pinned, "GIT_SSL_CAINFO",
		"a forwarded GIT_SSL_CAINFO must leave the pin set")
}

// provisionDockerCapturingExecs drives dockerRuntime.Provision on a
// credential-mount session far enough to capture every `docker exec` argv —
// the provisioning scripts af's credentialed git runs under. The stub answers
// the steps up to the clone and then fails the agent-server start so the
// capture stays bounded (#7891 N4: the script-carrying mutations M1 and M3
// need the argv itself, not a stubbed predicate).
func provisionDockerCapturingExecs(t *testing.T, program string, passthrough []string) (execScripts, runArgv []string, mirror *dockerProvisioner) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	t.Setenv("DOCKER_HOST", "unix:///var/run/docker.sock")
	t.Setenv("DOCKER_CONTEXT", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	if files, ok := agentCredentialFiles[program]; ok && len(files) > 0 {
		writeCredFile(t, filepath.Join(home, files[0]))
	}
	_ = forceCredentialMountMode(t)
	cfg := config.DefaultConfig()
	cfg.DockerMountAgentCredentials = true
	require.NoError(t, config.SaveConfig(cfg))

	repoRoot := initTempGitRepo(t)
	writeInRepoConfig(t, repoRoot, map[string]any{
		"backend": "docker",
		"docker":  map[string]any{"image": "example.invalid/agent:latest"},
	})
	t.Cleanup(SetLookPathForTest(func(string) (string, error) { return "/usr/bin/docker", nil }))
	t.Cleanup(SetDockerSelfBinaryForTest(filepath.Join(t.TempDir(), "af")))
	t.Cleanup(SetDockerExecForTest(func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		switch {
		case len(args) > 0 && args[0] == "info":
			return []byte("credential-test-engine\n"), nil
		case len(args) > 0 && args[0] == "run":
			runArgv = args
			return []byte(dockerCreatedID + "\n"), nil
		case len(args) > 0 && args[0] == "inspect":
			return []byte("sha256:resolved\n"), nil
		case len(args) > 1 && args[0] == "image" && args[1] == "inspect":
			return []byte(`[]`), nil
		case len(args) > 0 && (args[0] == "cp" || args[0] == "exec"):
			joined := strings.Join(args, " ")
			execScripts = append(execScripts, joined)
			if strings.Contains(joined, "id -u") {
				return []byte("0:0\n"), nil // the container-user uid probe
			}
			if strings.Contains(joined, "agent-server") {
				return nil, fmt.Errorf("stop after provisioning execs")
			}
			return []byte(""), nil
		default:
			return nil, fmt.Errorf("unexpected docker call: %v", args)
		}
	}))
	_, _ = (dockerRuntime{}).Provision(ProvisionSpec{
		RepoRoot:              repoRoot,
		Title:                 "af-git-exec-capture",
		Program:               program,
		CloneURL:              "https://example.invalid/o/r.git",
		SessionEnvPassthrough: passthrough,
	})
	// The mirror provisioner carries the same spec through af's own
	// emitter path so its containerEnvEmissions is the expected set the
	// wall must carry — derived from af's emitters, not a hand-written
	// list (#8014 round-4) — and its trustPathUnpinnedScript is the wall
	// a replay asserts it against.
	mirror = &dockerProvisioner{
		program:          program,
		spec:             ProvisionSpec{Program: program, SessionEnvPassthrough: passthrough},
		credentialMounts: []string{"mount"},
	}
	mirror.credentialEnvPins = credentialMountPinnedNames(mirror.agentName(), passthrough)
	return execScripts, runArgv, mirror
}

// #7891 F15/F16 (the hard-stop fix): a forwarded XDG_CONFIG_HOME on a
// credential-mount session must leave af's git on the af-owned global.
// The forward is re-asserted to the session home after run_args and can
// never deliver the operator's value, so the claim is dropped everywhere
// af's git consults it: the preamble unsets the name and keeps the
// af-file export (the redirect would otherwise aim at the re-asserted —
// image-controlled — home's git/config), and AF_GIT_FORWARDED never
// names it for the agent-server's git. On the account path the forward
// IS deliverable, so the claim stands there.
func TestXdgClaimOnCredentialMountKeepsAfGitGlobal(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/operator/xdg")
	p := &dockerProvisioner{
		credentialMounts: []string{"mount"},
		spec:             ProvisionSpec{SessionEnvPassthrough: []string{"XDG_CONFIG_HOME"}},
	}
	forwarded := p.forwardedEnvNames()
	require.NotContains(t, forwarded, "XDG_CONFIG_HOME",
		"the undeliverable forward must drop from the claim set on credential-mount")
	require.NotContains(t, p.containerEnvironmentNames(), "XDG_CONFIG_HOME",
		"AF_GIT_FORWARDED is built from this list — the undeliverable name must not reach it")

	claimed := p.afGitConfigClaims(forwarded)
	require.False(t, claimed["XDG_CONFIG_HOME"], "the XDG slot must stay af's on credential-mount")
	require.True(t, afGitConfigActive(claimed))

	got := p.trustPathUnpinnedScript("true")
	require.Contains(t, got, "GIT_CONFIG_GLOBAL='/root/.af-gitconfig'",
		"af's own file stays the global — the claim cannot redirect it")
	// The operator's claim stays dropped — but af's own -e re-assert
	// (`-e XDG_CONFIG_HOME=<session home>/.config`) still emits the name,
	// so the only spelling allowed inside the wall is af's ambient pass
	// resolving af's session-home value, never the claimed file.
	withoutXDGPass := strings.NewReplacer(
		"XDG_CONFIG_HOME ${#XDG_CONFIG_HOME}", "", "$XDG_CONFIG_HOME", "").Replace(got)
	require.NotContains(t, withoutXDGPass, "XDG_CONFIG_HOME",
		"the undeliverable claim may not ride the wall — only af's own -e re-assert may name it")
	require.NotContains(t, got, "git/config",
		"the XDG redirect must never point at the image-controlled home")

	require.NotContains(t, strings.Join(p.afGitConfigMarkerArgs(forwarded), "\x00"), "XDG_CONFIG_HOME",
		"AF_GIT_FORWARDED must not name the undeliverable claim for the agent-server's git")

	// The account path delivers the forward, so the claim — and the
	// redirect — stand there.
	p = &dockerProvisioner{spec: ProvisionSpec{
		Account:               sessionenv.Account{Agent: "gemini", Dir: "/acct"},
		SessionEnvPassthrough: []string{"XDG_CONFIG_HOME"},
	}}
	forwarded = p.forwardedEnvNames()
	require.Contains(t, forwarded, "XDG_CONFIG_HOME",
		"the deliverable forward keeps its claim on the account path")
	require.True(t, p.afGitConfigClaims(forwarded)["XDG_CONFIG_HOME"])
}

// Codex on #7891: containerEnvironmentNames can carry `-e NAME=` blank
// spellings — af-generated empty values for hostless pair claims — and
// AF_GIT_FORWARDED must carry only the bare NAME so the agent-server's
// filter can match it. A NAME= entry would never match, stripping the
// pair while its count stayed live.
func TestAfGitForwardedMarkerCarriesBareNames(t *testing.T) {
	p := &dockerProvisioner{
		credentialMounts: []string{"mount"},
		spec:             ProvisionSpec{Program: "gemini"},
	}
	args := p.afGitConfigMarkerArgs([]string{"GIT_CONFIG_COUNT", "GIT_CONFIG_VALUE_0="})
	require.Contains(t, args, "AF_GIT_FORWARDED=GIT_CONFIG_COUNT,GIT_CONFIG_VALUE_0",
		"blank `NAME=` entries must reach the marker as bare names")
	require.NotContains(t, strings.Join(args, "\x00"), "GIT_CONFIG_VALUE_0=",
		"the `=` spelling never matches an env name — the pair would be stripped")
}

// M1 (#7891 N4): the clone the provisioning boundary runs must carry
// --template= — a mutation passing `false` instead of the predicate would
// leave the image's template route open. This reads the argv itself, not
// the predicate.
func TestProvisionCloneScriptSuppressesImageTemplate(t *testing.T) {
	var clone string
	execScripts, _, _ := provisionDockerCapturingExecs(t, tmux.ProgramGemini, nil)
	for _, script := range execScripts {
		if strings.Contains(script, "'git ") && strings.Contains(script, " clone ") {
			clone = script
		}
	}
	require.NotEmpty(t, clone, "the clone exec argv was not captured")
	require.Contains(t, clone, "clone --template=",
		"the clone af runs on a credential session must suppress the image's templates")
}

// M3 (#7891 N4): the safe.directory write must target BOTH files — the
// global af's git actually reads ($GIT_CONFIG_GLOBAL as the preamble
// resolves it: af's own file, the claimed XDG file, or the operator's
// forwarded global) and the agent's own gitconfig master wrote. Dropping
// the agent-file write leaves the pane's git broken.
func TestProvisionTrustWritesBothGitconfigs(t *testing.T) {
	var trust string
	execScripts, _, _ := provisionDockerCapturingExecs(t, tmux.ProgramGemini, nil)
	for _, script := range execScripts {
		if strings.Contains(script, "safe.directory") {
			trust = script
		}
	}
	require.NotEmpty(t, trust, "the safe.directory exec was not captured")
	require.Contains(t, trust, `mkdir -p "$(dirname "$GIT_CONFIG_GLOBAL")"`,
		"a claimed global's directory may be absent in the container — create it before writing")
	require.Contains(t, trust, `--file "$GIT_CONFIG_GLOBAL"`,
		"af's effective global must get the safe.directory mark under the lockdown")
	require.Contains(t, trust, "GIT_CONFIG_GLOBAL='/root/.af-gitconfig'",
		"with nothing claimed the preamble must resolve that global to af's file")
	require.Contains(t, trust, "/root/.gitconfig",
		"the agent's own gitconfig must keep master's safe.directory mark (M3)")

	// With GIT_CONFIG_GLOBAL claimed the agent's file is the operator's too
	// — the claim IS the global under the lockdown, so the env-referenced
	// write already marks it and the resolved path never enters the exec
	// argv (Codex round-7 #8236: the same shape keeps a file-sourced
	// injected path out of the host's docker exec arguments).
	t.Setenv("GIT_CONFIG_GLOBAL", "/operator/global.gitconfig")
	trust = ""
	execScripts, _, _ = provisionDockerCapturingExecs(t, tmux.ProgramGemini, []string{"GIT_CONFIG_GLOBAL"})
	for _, script := range execScripts {
		if strings.Contains(script, "safe.directory") {
			trust = script
		}
	}
	require.NotEmpty(t, trust, "the safe.directory exec was not captured under a claimed global")
	require.Contains(t, trust, `dirname "$GIT_CONFIG_GLOBAL"`,
		"the claimed global's directory must be created before writing")
	require.Contains(t, trust, `git config --file "$GIT_CONFIG_GLOBAL" --add safe.directory "*" 2>/dev/null || true`,
		"the claimed global may be read-only or already marked — the write is best-effort and env-referenced")
	require.NotContains(t, trust, "/operator/global.gitconfig",
		"the resolved claimed path must never reach the host's docker exec argv — the env reference carries it")
}

// Codex on #7891 N1: under the per-slot rule a forwarded GIT_CONFIG_GLOBAL
// can stand while the lockdown stays active — agentGitConfigFile must then
// resolve the operator's file (the agent's git reads it), not the pinned
// session-home default. A hostless claim suppresses the pin but emits no
// -e, so the image ENV is what master's ambient resolution saw.
func TestAgentGitConfigFileFollowsTheForwardedGlobal(t *testing.T) {
	t.Cleanup(SetDockerExecForTest(func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "image" {
			return []byte("[]"), nil
		}
		return nil, fmt.Errorf("unexpected docker call: %v", args)
	}))
	p := &dockerProvisioner{
		credentialMounts: []string{"mount"},
		spec: ProvisionSpec{Program: "gemini",
			SessionEnvPassthrough: []string{"GIT_CONFIG_GLOBAL"}},
	}

	// Forwarded WITH a host value: the operator's file is the agent's global.
	t.Setenv("GIT_CONFIG_GLOBAL", "/operator/global.gitconfig")
	require.Equal(t, "/operator/global.gitconfig", agentGitConfigFileTarget(t, p))

	// A run_args -e is last-wins over the bare forward, as in the argv.
	p.runArgs = []string{"-e", "GIT_CONFIG_GLOBAL=/runargs.gitconfig"}
	require.Equal(t, "/runargs.gitconfig", agentGitConfigFileTarget(t, p))
	p.runArgs = nil

	// Hostless claim: no -e is emitted, the pin is suppressed, and with no
	// image ENV the default stands — exactly the ambient resolution.
	os.Unsetenv("GIT_CONFIG_GLOBAL")
	require.Equal(t, p.sessionHome()+"/.gitconfig", agentGitConfigFileTarget(t, p))

	// No claim at all: the credential-mount re-assert pins the default.
	require.Equal(t, p.sessionHome()+"/.gitconfig",
		agentGitConfigFileTarget(t, &dockerProvisioner{credentialMounts: []string{"mount"},
			spec: ProvisionSpec{Program: "gemini"}}))
}

// M4 (#7891 N4): on a PLAIN session the AF_GIT_* marker names must not be
// admitted to the agent-server env — an image's own AF_GIT_CONFIG would
// otherwise pass through and forge the lockdown root.
func TestAgentServerCommandAdmitsNoMarkersOnPlainSession(t *testing.T) {
	p := &dockerProvisioner{spec: ProvisionSpec{Program: "gemini", Title: "t"}}
	argv, err := p.agentServerCommand()
	require.NoError(t, err)
	for _, name := range []string{"AF_GIT_CONFIG", "AF_GIT_FORWARDED"} {
		require.NotContains(t, argv, name,
			"a plain session must not admit %s — an image ENV value would forge af's git roots", name)
	}
}

// N5 (#7891): the markers ride the WRAP's extras into the agent-server's own
// env only — never --session-env, which admits names into the agent's panes.
func TestAgentServerMarkersStayOffSessionEnv(t *testing.T) {
	// A forwarded claim so the AF_GIT_FORWARDED admission arm is exercised too.
	t.Setenv("GIT_SSL_CAPATH", "/operator/certs.d")
	p := &dockerProvisioner{
		program:          tmux.ProgramGemini,
		credentialMounts: []string{"mount"},
		spec: ProvisionSpec{Program: "gemini", Title: "t",
			SessionEnvPassthrough: []string{"GIT_SSL_CAPATH"}},
	}
	argv, err := p.agentServerCommand()
	require.NoError(t, err)
	require.Contains(t, argv, "AF_GIT_CONFIG",
		"the marker must be admitted to the agent-server env through the wrap extras")
	require.Contains(t, argv, "AF_GIT_FORWARDED",
		"the forwarded-claim set must reach the agent-server's own git")
	for _, name := range []string{"AF_GIT_CONFIG", "AF_GIT_FORWARDED"} {
		require.NotContains(t, argv, "--session-env "+name,
			"%s must not reach the panes through --session-env (N5)", name)
		require.NotContains(t, argv, "--session-env-empty "+name,
			"%s must not be re-asserted for the panes either (N5)", name)
	}

	// With NOTHING forwarded the claim-list name is not even admitted —
	// an image's own AF_GIT_FORWARDED could otherwise forge claims (N2).
	p.spec.SessionEnvPassthrough = nil
	argv, err = p.agentServerCommand()
	require.NoError(t, err)
	require.NotContains(t, argv, "AF_GIT_FORWARDED",
		"with no host-valued claims the name must not be admitted — an image value would forge them")
}

// M5 (#7891 N4): the ACCOUNT path emits `-e AF_GIT_CONFIG` too — without it
// the agent-server's own git on an account session reads image config.
func TestAccountRunArgsCarryAfGitMarkers(t *testing.T) {
	runCalled, _, runArgv := provisionDockerAccountImageEnv(t, "codex", nil, nil, nil)
	require.True(t, runCalled)
	joined := strings.Join(runArgv, "\x00")
	require.Contains(t, joined, "-e\x00AF_GIT_CONFIG=",
		"the account path must emit the af-git lockdown marker (M5)")

	t.Setenv("GIT_SSL_CAPATH", "/operator/certs.d")
	runCalled, _, runArgv = provisionDockerAccountImageEnv(t, "codex", nil, []string{"GIT_SSL_CAPATH"}, nil)
	require.True(t, runCalled)
	joined = strings.Join(runArgv, "\x00")
	require.Contains(t, joined, "-e\x00AF_GIT_FORWARDED=GIT_SSL_CAPATH\x00",
		"the account path must emit the forwarded-claim set for the agent-server's git")
}
