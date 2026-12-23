// The docker provisioner's invocation half: how it names its agent, filters
// the client environment, pins the engine selector, and shells `docker` —
// the seam every provision-time call (info/run/exec/cp/port) passes through.
// Creation lives in backend_docker.go; destruction in backend_docker_reap.go.
package session

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/internal/remoteenv"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// docker runs `docker <args...>` with a timeout and returns its combined
// output, under the provision's pinned DOCKER_CONTEXT when one was resolved —
// absent on paths that never provisioned (reap, teardown), which re-resolve
// the current context as they always did.
//
// On a FAILED call the output is scrubbed of this session's injected values
// before it returns (#8236, Codex): output paired with a nonzero exit is
// diagnostic-grade — every caller embeds it in an error or log — while a
// successful call's output is protocol (inspect payloads, mount tables,
// endpoint answers) and must stay byte-exact. A scrubbed clone stderr like
// `fatal: cannot exec '<GIT_SSH value>'` can then never smuggle the injected
// helper into the error cloneWorkspace returns.
func (p *dockerProvisioner) docker(timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := dockerExec(ctx, p.dockerEnvironment(), args...)
	if err != nil {
		out = remoteenv.ScrubInjectedValues(out, p.spec.InjectedEnv)
	}
	return out, err
}

// dockerRun is docker for the `docker run` call alone — the only CLI
// invocation whose env block may carry injected pairs and synthesized
// twins (the bare `-e NAME` args resolve through it; see
// dockerRunEnvironment). The same failed-call scrub applies: `docker run`'s
// diagnostics can echo the engine's complaint about a container-bound name.
func (p *dockerProvisioner) dockerRun(timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := dockerExec(ctx, p.dockerRunEnvironment(), args...)
	if err != nil {
		out = remoteenv.ScrubInjectedValues(out, p.spec.InjectedEnv)
	}
	return out, err
}

// diagOut renders subprocess output for an error or log line — trimmed and
// scrubbed of the session's injected values (#8236). The failed-call half is
// handled inside docker/dockerRun themselves; this is for the inverse: a
// successful call whose answer was not understood, which embeds the raw
// answer in the refusal.
func (p *dockerProvisioner) diagOut(out []byte) string {
	return string(remoteenv.ScrubInjectedValues(bytes.TrimSpace(out), p.spec.InjectedEnv))
}

func (p *dockerProvisioner) agentName() string {
	// The grant predicate, not the identity classifier: the credential mounts
	// and run_args validation this feeds install operator material, so the
	// agent name must be one af can attribute to the operator. The remote
	// variant is the honest one here — the executable resolves on the image's
	// filesystem, which the host cannot stat; the container's clone lives at
	// dockerWorkspaceDir, so an absolute program path inside it resolves to
	// repository content and earns no grant (#5265).
	agent := sessionenv.GrantAgentForRemoteCommand(p.program, dockerWorkspaceDir)
	if agent == "" && strings.TrimSpace(p.program) == "" {
		return tmux.ProgramClaude
	}
	return agent
}

func (p *dockerProvisioner) dockerEnvironment() []string {
	env := sessionenv.DockerCLIEnvironment(os.Environ(), p.agentName(), p.spec.SessionEnvPassthrough)
	// The provision resolved the operator's selector once (Codex on #7616):
	// when neither DOCKER_HOST nor DOCKER_CONTEXT named one, the env carries
	// none, and every call would re-resolve the CURRENT context — a
	// `docker context use` landing between the engine-ID read and `docker
	// run` would create on an engine the marker never recorded. Materializing
	// the resolved context name pins every later call to the engine the
	// provision chose. A restored reaper never sets it, so the engine-verify
	// on the reap path still reads the operator's live selector.
	if p.dockerContextPin != "" {
		env = append(env, "DOCKER_CONTEXT="+p.dockerContextPin)
	}
	return env
}

// dockerRunEnvironment is the client env for the `docker run` call ALONE —
// the block the bare `-e NAME` args resolve through. The transport env
// (dockerEnvironment) must never carry injected pairs: they are
// container-bound values, so an injected DOCKER_HOST or DOCKER_CONTEXT
// meant for programs inside the container would otherwise steer the
// host-side engine and context selection — resolveDockerEngineEndpoint
// reads DOCKER_HOST out of this env, and ensureDockerEngineLocal would
// refuse a session whose daemon-side Docker config was fine (#8236
// review). The synthesized proxy/selector twins land here for the same
// reason — they exist to give bare `-e` names a value at run time, which
// is also the only place the injected pairs may live.
func (p *dockerProvisioner) dockerRunEnvironment() []string {
	// The operator's injected pairs (#8236) land in the client env last-wins:
	// the bare `-e NAME` runContainer emits resolves HERE, so the value crosses
	// into the container through docker's own name lookup — never as a
	// `-e NAME=value` in argv. File-sourced names are absent from os.Environ()
	// and env-sourced ones carry the same value the daemon already has, so the
	// overlay either appends the pair or re-states it identically.
	env := remoteenv.Overlay(p.dockerEnvironment(), p.spec.InjectedEnv)
	// The resolved context pin must still win LAST inside the run env —
	// injectRemoteEnv already refuses the docker client selectors for this
	// backend, but `docker run` is the one call where the block is both the
	// CLI's engine selection and the -e lookup: re-asserting the pin keeps
	// container creation on the engine provision recorded even if a selector
	// name ever reaches InjectedEnv by another path.
	if p.dockerContextPin != "" {
		env = append(env, "DOCKER_CONTEXT="+p.dockerContextPin)
	}
	if len(p.credentialMounts) == 0 {
		return env
	}
	// The bare `-e NAME` emitted for a normalized proxy twin resolves here:
	// synthesize NAME=<forwarded spelling's host value>. The twin is not in the
	// client's allowlist unless the operator forwarded it, so the synthesized
	// entry is the only one that name can resolve to. Same credential-mount
	// scope as containerEnvironmentNames (#7529 R8). The twin synthesis must
	// resolve the forwarded spelling from the SAME source the container name
	// list uses — os.Environ plus the injected pairs — or a file-only
	// injected proxy would ship HTTP_PROXY yet leave the image's own
	// http_proxy ENV live beside it (#8236 P2).
	_, synth := credentialMountGroupForwarding(p.spec.SessionEnvPassthrough, remoteenv.Overlay(os.Environ(), p.spec.InjectedEnv))
	return append(env, synth...)
}

// execSh runs a `sh -c <script>` inside the container as root (0:0). It is the
// provisioning step that operates on root-owned container state — `docker cp`
// lands the `af` binary owned by root, and `chmod +x` on it must run as root
// regardless of the image's default USER. A non-root default USER (a common
// hardening practice on BYO images) cannot chmod a root-owned file, so gating
// the root override on account sessions left the non-account chmod failing with
// "Operation not permitted" on any such image. Running as 0:0 unconditionally
// is a no-op for a root-default image (its default user IS root) and is the
// only thing that works for a non-root one.
func (p *dockerProvisioner) execSh(timeout time.Duration, script string) ([]byte, error) {
	args := []string{"exec", "--user", "0:0", p.containerID, dockerContainerShell, "-c", p.trustPathUnpinnedScript(script)}
	return p.docker(timeout, args...)
}

// forwardedEnvNames returns the passthrough names that carry a VALUE into
// the container: the operator's claims that resolve in the daemon
// environment (DockerForwardNames emits a bare `-e NAME` only for those)
// plus the proxy case-twins af synthesizes from a forwarded sibling. Every
// boundary exemption keys on this set, never on the raw claim — a
// passthrough name the daemon env lacks emits nothing, and exempting the
// claim would let the image's own ENV value through instead (#7891 R6).
func (p *dockerProvisioner) forwardedEnvNames() []string {
	// The boundary's "carries a value" verdict must be computed from the same
	// overlaid source containerEnvironmentNames uses — os.Environ plus the
	// injected pairs. A file-sourced injected name IS delivered to the
	// container (its bare -e resolves through the overlaid client env), so
	// leaving it out here would drop it from the provisioning git env and
	// the AF_GIT_FORWARDED marker while the value itself travels (#8236 P2).
	source := remoteenv.Overlay(os.Environ(), p.spec.InjectedEnv)
	names := sessionenv.DockerForwardNames(source, p.agentName(), p.spec.SessionEnvPassthrough)
	if len(p.credentialMounts) > 0 {
		twins, _ := credentialMountGroupForwarding(p.spec.SessionEnvPassthrough, source)
		names = append(names, twins...)
		// XDG_CONFIG_HOME is never deliverable on this path: af
		// re-asserts it to the session home after run_args, so the
		// operator's value never reaches the container — and a claim
		// here would redirect GIT_CONFIG_GLOBAL at the re-asserted
		// (image-controlled) home's git/config instead (#7891 F15).
		names = slices.DeleteFunc(names, func(n string) bool { return n == "XDG_CONFIG_HOME" })
	}
	return names
}

// containerEnvEmissions returns every `-e` ENTRY af itself emits for the
// container environment in runContainer — bare `NAME` (a host-valued
// forward), `NAME=` (an af-defined-empty pin or blank) and `NAME=value`
// (an af-synthesized or re-asserted value). The provisioning wall carries
// every assignment here into af's own git env exactly as af emits it:
// ambient IS af's value, because a docker -e dominates the image's ENV
// and every af-emitted name is refused to docker.run_args or appended
// after it last-wins. The list mirrors runContainer's emission sites
// deliberately — the exec-coverage test diffs it against the captured
// `docker run` argv, so a new af emitter lands here or fails the test.
// Two emissions are absent because the wall's own legs already carry
// them: PATH (whose image-PATH re-assert needs a docker inspect the wall
// must not pay for) resolves through the ambient keep pass, and HOME the
// same way.
func (p *dockerProvisioner) containerEnvEmissions() []string {
	forwardedNames := p.containerEnvironmentNames()
	entries := []string{"HOME=" + p.sessionHome()}
	entries = append(entries, forwardedNames...)
	for _, name := range p.credentialEnvPins {
		entries = append(entries, name+"=")
	}
	for _, name := range credentialMountPaneBoundaryNamesSorted() {
		entries = append(entries, name+"=")
	}
	// accountEnv and the af-git markers arrive as alternating "-e"/entry
	// pairs — the -e token is argv plumbing, not an assignment.
	for _, arg := range p.accountEnv {
		if arg != "-e" {
			entries = append(entries, arg)
		}
	}
	if p.spec.Account.Dir != "" {
		entries = append(entries, "HOME="+p.sessionHome())
		if !slices.Contains(forwardedNames, "SHELL") {
			entries = append(entries, "SHELL=/bin/sh")
		}
	} else if len(p.credentialMounts) > 0 {
		home := p.sessionHome()
		entries = append(entries,
			"HOME="+home,
			"XDG_DATA_HOME="+home+"/.local/share",
			"XDG_CONFIG_HOME="+home+"/.config",
			"XDG_CACHE_HOME="+home+"/.cache",
			"XDG_STATE_HOME="+home+"/.local/state")
		if !slices.Contains(forwardedNames, "SHELL") {
			entries = append(entries, "SHELL=/bin/sh")
		}
		if !slices.Contains(p.spec.SessionEnvPassthrough, "GIT_CONFIG_GLOBAL") {
			entries = append(entries, "GIT_CONFIG_GLOBAL="+home+"/.gitconfig")
		}
		if !slices.Contains(p.spec.SessionEnvPassthrough, "GIT_CONFIG_SYSTEM") {
			entries = append(entries, "GIT_CONFIG_SYSTEM=/etc/gitconfig")
		}
		// Same overlaid source as containerEnvironmentNames — a file-sourced
		// injected selector (EDITOR via remote_env.file) IS an operator claim,
		// so its sibling's default re-assert (VISUAL=/bin/false) must not
		// clobber the twin synthesized from the injected value (#8236 P2).
		entries = append(entries,
			credentialMountReassertEntries(p.agentName(), p.spec.SessionEnvPassthrough,
				remoteenv.Overlay(os.Environ(), p.spec.InjectedEnv))...)
	}
	if p.spec.Account.Dir != "" || len(p.credentialMounts) > 0 {
		for _, arg := range p.afGitConfigMarkerArgs(forwardedNames) {
			if arg != "-e" {
				entries = append(entries, arg)
			}
		}
	}
	return entries
}

// afGitConfigFile is the global gitconfig af creates fresh inside the
// container for its own credentialed git — the file af's lockdown points
// GIT_CONFIG_GLOBAL at so no image- or repo-authored config file reaches
// the clone, the credential config, the restore fetch, or the
// agent-server's own fetch/push (#7891 R1). It lives under the session
// home, which the session user can write.
func (p *dockerProvisioner) afGitConfigFile() string {
	return p.sessionHome() + "/.af-gitconfig"
}

// afGitConfigRouteNames are the env names that relocate git's config
// reads: the global file, the system file, the system kill-switch, and the
// XDG base that finds the global file (#7891 R1). A name the operator
// forwarded WITH a host value exempts ONLY its own slot — forwarding
// GIT_CONFIG_NOSYSTEM no longer reopens the image's global file, and
// forwarding GIT_CONFIG_GLOBAL no longer reopens the system file (#7891
// N1, the re-review's per-slot rule).
var afGitConfigRouteNames = []string{
	"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM", "XDG_CONFIG_HOME",
}

// afGitConfigClaims maps each git-config route name to whether the
// operator claimed its slot by forwarding it with a host value — the same
// forwardedEnvNames set every other boundary exemption keys on (#7891 R6).
func (p *dockerProvisioner) afGitConfigClaims(forwarded []string) map[string]bool {
	claimed := make(map[string]bool, len(afGitConfigRouteNames))
	for _, name := range afGitConfigRouteNames {
		claimed[name] = slices.Contains(forwarded, name)
	}
	return claimed
}

// afGitConfigActive reports whether the lockdown has any slot left to own:
// only an operator claiming EVERY route name lifts it whole — the ambient
// environment is then their claim verbatim.
func afGitConfigActive(claimed map[string]bool) bool {
	for _, name := range afGitConfigRouteNames {
		if !claimed[name] {
			return true
		}
	}
	return false
}

// afGitConfigMarkerArgs returns the `-e` pairs carrying the lockdown into
// the container env: AF_GIT_CONFIG names the af-owned global file and
// AF_GIT_FORWARDED names the forwarded-with-value set the agent-server's
// own git must admit through (the host-valued claims — a claimed-but-
// hostless passthrough name would otherwise deliver the image's value to
// af's credentialed git, #7891 N2). Emitted on EVERY credential-carrying
// session — the callers already gate on the account/credential-mount
// shapes — including the edge where the operator claimed every config
// route slot: the marker no longer only means "config lockdown" but
// activates afGitScopedEnvironment, which is also what scopes the
// SSH-transport/askpass selectors af's own git runs (#8002 N1). Skipping
// it on the all-claimed edge would leave the agent-server's own fetch
// executing an image's GIT_SSH_COMMAND. The agent-server resolves the
// per-slot exemptions itself from AF_GIT_FORWARDED (#7891 N1). The claim
// list carries BARE env
// names — containerEnvironmentNames can hold `-e NAME=` blank entries
// (af-generated empties for hostless pair claims), and a NAME= in the
// marker would never match its env name, stripping the pair while its
// GIT_CONFIG_COUNT stayed live (Codex on #7891).
func (p *dockerProvisioner) afGitConfigMarkerArgs(forwarded []string) []string {
	args := []string{"-e", "AF_GIT_CONFIG=" + p.afGitConfigFile()}
	if len(forwarded) > 0 {
		// An empty AF_GIT_FORWARDED= would be the defined-empty pin shape
		// the classification forbids — and the agent-server reads an absent
		// marker as the empty set anyway (the strictest rule), so the name
		// is emitted only when it carries a claim. Entries arrive as BARE
		// names: containerEnvironmentNames can carry `-e NAME=` blank
		// spellings (af-generated empty values for hostless pair claims),
		// and a NAME= entry in the marker would never match the env name
		// — the pair would be stripped while its count stayed live (Codex
		// on #7891). An af-blanked entry IS the claim to admit: its env
		// value is empty, never an image value.
		names := make([]string, 0, len(forwarded))
		seen := make(map[string]bool, len(forwarded))
		for _, entry := range forwarded {
			name, _, _ := strings.Cut(entry, "=")
			if name != "" && !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
		args = append(args, "-e", "AF_GIT_FORWARDED="+strings.Join(names, ","))
	}
	return args
}

// agentGitConfigFile resolves the global gitconfig the AGENT's own git
// reads on this session — the file trustWorkspaceDirectories appends
// safe.directory to so the pane's git keeps working in the bind-mounted
// workspace exactly as on master (#7891 R4). It reports ("", false) when
// the container's GIT_CONFIG_GLOBAL is defined-empty: git then reads NO
// global file at all — `git config --get-all` ignores $HOME/.gitconfig and
// `--global` fails writing to the empty path (measured on 2.43) — so no
// global target exists and reporting a path would name a file the agent
// never reads (#7949 review R2). On the credential-mount path af
// re-asserts GIT_CONFIG_GLOBAL to the session home's .gitconfig UNLESS
// the operator passthrough-claimed it — and under the per-slot rule the
// lockdown can stay active while exactly that claim stands, so the claim
// must resolve here too (Codex on #7891 N1): a run_args -e is last-wins
// over the bare forward's host value, then the image ENV — the same
// ambient resolution master's `git config --global` write followed. On
// the account path the ambient name survives, so the same run_args →
// image ENV chain applies without the claim check.
func (p *dockerProvisioner) agentGitConfigFile() (string, bool) {
	def := p.sessionHome() + "/.gitconfig"
	if p.spec.Account.Dir == "" &&
		!slices.Contains(p.spec.SessionEnvPassthrough, "GIT_CONFIG_GLOBAL") {
		return def, true
	}
	// The run_args layer resolves exactly as docker's env merge does: a
	// bare -e the CLI environment cannot fill changes no earlier value —
	// moby's ReplaceOrAppendEnvValues removes a bare key only from the
	// built-in defaults (PATH, HOSTNAME, TERM, link env), and runc keeps
	// the last valued entry — but it still NAMES the variable for the
	// daemon's merge, so the image ENV fallback is suppressed whether or
	// not a valued entry set the name (#7949 review R1). A name-only
	// presence therefore resolves to unset; a defined-empty result names
	// no global file git reads at all.
	switch value, state := dockerRunArgsEnvValue(p.runArgs, "GIT_CONFIG_GLOBAL", p.dockerRunEnvironment()); state {
	case dockerRunArgsEnvSet:
		if value == "" {
			return "", false
		}
		return value, true
	case dockerRunArgsEnvUnset:
		return def, true
	}
	// The bare -e forward af emits for a host-valued claim resolves in the
	// same CLI environment, so a forwarded-but-host-empty claim pins the
	// name defined-empty rather than falling to the image ENV — the same
	// no-target collapse as a defined-empty run_args value. The lookup is
	// the run env (dockerEnvironment plus the injected overlay): an
	// injected GIT_CONFIG_GLOBAL resolves to the operator's file just as a
	// daemon-env one would (#8236).
	if slices.Contains(p.forwardedEnvNames(), "GIT_CONFIG_GLOBAL") {
		for _, entry := range p.dockerRunEnvironment() {
			if value, ok := strings.CutPrefix(entry, "GIT_CONFIG_GLOBAL="); ok && value != "" {
				return value, true
			}
		}
		return "", false
	}
	for _, entry := range p.dockerImageEnv() {
		if value, ok := strings.CutPrefix(entry, "GIT_CONFIG_GLOBAL="); ok {
			if value == "" {
				return "", false
			}
			return value, true
		}
	}
	return def, true
}

// dockerRunArgsEnvState is the container state docker's env merge leaves a
// name in once docker.run_args has applied: SET to the last value a
// NAME=value spelling assigns (a defined-empty value counts, and a bare
// -e NAME the CLI env fills substitutes its value), UNSET when run_args
// named it only through bare -e NAME spellings the CLI env cannot fill —
// the daemon's merge drops the image ENV for any name the user env
// mentions, but no entry assigns it a value — or ABSENT, meaning
// run_args never named it.
type dockerRunArgsEnvState int

const (
	dockerRunArgsEnvAbsent dockerRunArgsEnvState = iota
	dockerRunArgsEnvSet
	dockerRunArgsEnvUnset
)

// dockerRunArgsEnvValue resolves the LAST state a docker.run_args env
// spelling leaves name in, mirroring the docker engine's resolution:
// NAME=value entries assign value and last wins across every spelling the
// validators accept, while a bare `-e NAME`/`--env NAME` resolves against
// cliEnv — the environment af hands the docker CLI (dockerEnvironment), not
// the daemon's raw os.Environ — the way docker/cli's ValidateEnv reads the
// CLI's own environment: a name present there substitutes its value (a
// defined-empty CLI value resolves to ""), and a name absent there keeps
// the entry bare.
//
// A bare entry the CLI env cannot fill changes no value an earlier entry
// set (#7949 review R1 — the earlier "unset clears earlier values" reading
// was wrong): moby's ReplaceOrAppendEnvValues removes a bare key only from
// the built-in defaults (PATH, HOSTNAME, TERM, link env) — appended user
// entries are never in its removal cache — and runc keeps the LAST valued
// entry, so `-e NAME=/x -e NAME` still delivers /x. The bare mention's
// only effect is suppressing the image ENV fallback: the daemon's merge
// drops an image ENV entry whenever the user env names the key at all, so
// a name with no valued entry at all is unset in the container.
//
// Shares the validators' pflag walk (dockerRunArgsEnvEntries) so every
// spelling the validators accept — separate, =value, attached, -e=, and
// combined short clusters (-te NAME=v, -teNAME=v) — resolves here too, and
// the resolver cannot drift from the validators. The resolver is the sole
// decider of where agentGitConfigFile writes safe.directory, so a spelling
// the validators pass but this walk misses leaves the mark in the wrong
// gitconfig while the agent's git reads another (#7891 R4).
func dockerRunArgsEnvValue(args []string, name string, cliEnv []string) (string, dockerRunArgsEnvState) {
	cli := make(map[string]string, len(cliEnv))
	for _, entry := range cliEnv {
		if n, v, ok := strings.Cut(entry, "="); ok {
			cli[n] = v
		}
	}
	value := ""
	state := dockerRunArgsEnvAbsent
	dockerRunArgsEnvEntries(args, func(entry string) {
		if n, v, ok := strings.Cut(entry, "="); ok {
			if n == name {
				value, state = v, dockerRunArgsEnvSet
			}
			return
		}
		if entry != name {
			return
		}
		if v, ok := cli[name]; ok {
			value, state = v, dockerRunArgsEnvSet
		} else if state == dockerRunArgsEnvAbsent {
			state = dockerRunArgsEnvUnset
		}
	})
	return value, state
}

// cloneTemplateSuppression reports whether af's clone argv suppresses
// image templates (`git clone --template=`, #7891 R2): only where the
// clone's environment is untrusted — a credential-carrying session — AND
// the operator has not claimed the template route by forwarding
// GIT_TEMPLATE_DIR with a host value. Plain docker sessions and the SSH
// clone keep master's argv byte-for-byte: their git config is the
// operator's own, and a forwarded GIT_TEMPLATE_DIR is a claim the flag
// would silently override (Codex on #7891).
func (p *dockerProvisioner) cloneTemplateSuppression() bool {
	if len(p.credentialMounts) == 0 && p.spec.Account.Dir == "" {
		return false
	}
	return !slices.Contains(p.forwardedEnvNames(), "GIT_TEMPLATE_DIR")
}

// afProvisionSelectorPairs are the precedence pairs af's provisioning git
// consults for its SSH transport and askpass programs (#8002's backstop):
// git runs GIT_SSH_COMMAND before GIT_SSH and GIT_ASKPASS before
// SSH_ASKPASS. On the credential-mount path runContainer already
// re-asserts every member after run_args — and the twin forwarding
// reseats an unforwarded member to the operator's value — but the account
// path had neither, so an image ENV GIT_SSH_COMMAND reached af's clone.
// Scoped to the preamble instead: when the operator forwarded a member
// (forwardedEnvNames — host-valued claims only), each unforwarded member
// is unset so no image value can outrank the claim; when nothing is
// forwarded af exports the same defaults the credential-mount re-assert
// uses. EDITOR/VISUAL/PAGER stay out of the pair list: af's provisioning
// git never spawns an editor or pager (verified — the clone is quiet and
// non-interactive), so those names keep their agent-facing guard posture
// unchanged. The table is the sessionenv-shared one so the agent-server's
// own scoped git env (afGitScopedEnvironment, #8002 N1) reads the same
// pairs the preamble installs.
var afProvisionSelectorPairs = sessionenv.GitTransportSelectorPairs

// afProvisionKeepNames are the ambient names af's provisioning execs pass
// VERBATIM into the allowlisted environment — the runtime's own process
// state, never a repository claim. Everything else reaching the exec is
// either an af-computed value or an operator-forwarded name; any third
// origin (an image ENV, a run_args `-e` the guards let through) is
// dropped. PATH is refused to repo run_args on both guards, so its
// ambient value is the image's own — the same trust every provisioning
// command already relies on to resolve `git` and `env`.
var afProvisionKeepNames = []string{"PATH", "HOME"}

// trustPathUnpinnedScript re-execs a provisioning script on a
// credential-carrying session (credential-mount or account) under an
// ALLOWLISTED environment (#8014 N6): the exec wraps itself in
// `env -i`, so the only names af's children see are af's own values,
// the names the operator forwarded with a host value, and the
// afProvisionKeepNames ambient set. Provisioning execs inherit the RAW
// container env — no FilterForCommand hop — so this is the one boundary
// where environment hygiene is load-bearing, and a denylist could never
// be complete: git 2.43's release builds honor GIT_TEST_FSMONITOR as the
// core.fsmonitor hook the moment they read the index (measured: four
// executions on the real restore script), and the OPENSSL_*/KRB5_*/
// CURL_* names af's git loads are library-read, outside git's own
// variable list entirely. The allowlist covers the whole class — an
// env name that is not kept simply is not there — while the repo's `-e`
// or the image's ENV value still stands for every OTHER in-container
// consumer (the agent's panes keep the image's environment).
//
// What the re-exec carries, by leg:
//   - afProvisionKeepNames verbatim: PATH and HOME (the exec's -e or the
//     image's runtime values — never a repo name; PATH is refused to
//     run_args).
//   - af's pins: LC_ALL=C, GIT_TERMINAL_PROMPT=0, the SSH-transport and
//     askpass selector defaults (afProvisionSelectorPairs, only when the
//     pair carries no operator claim — a claimed member passes below and
//     the unclaimed siblings are simply absent, so no image value
//     outranks the claim), and the git-config lockdown PER SLOT (#7891
//     R1/N1): GIT_CONFIG_NOSYSTEM=1 plus GIT_CONFIG_GLOBAL pointed at the
//     fresh af-owned file unless the operator claimed the slot — an XDG
//     claim redirects the export at the claimed base so the image's
//     ~/.gitconfig stays shadowed.
//   - Every name the operator forwarded with a host value
//     (forwardedEnvNames — never the bare claim, #7891 R6): passed with
//     its ambient value, which on this boundary IS the operator's —
//     af emitted it into the container env itself.
//   - SSL_CERT_FILE/SSL_CERT_DIR survivors: the trust-pin pair keeps
//     master's ambient-value-dependent semantics, kept deliberately
//     (#8017 N9 documents the rule rather than tightening it — an
//     image's own trust root is free power it already has, since it can
//     rewrite its own CA store, and dropping it would break corporate-CA
//     images the operator cannot fix: passthrough forwards a HOST value
//     and the bundle lives inside the image). The sibling-guarded unset
//     clauses run before the re-exec — a member whose sibling is empty
//     or absent is unset — and a name still defined after them passes
//     with its ambient value (the operator's forward, the defined-empty
//     pin, or the account path's image setting).
//
// Everything else is gone for af's children: the program/directory/proxy
// selectors (#8002), the file-write trace and redirect sinks (#8012 N2),
// the GIT_TEST_* knobs, the TLS strip names, the indexed config
// machinery, and every non-git name the linked libraries would read
// (#8014 N6/N7).
//
// HOW the ambient-valued legs travel changed on review (#8236): `env -i`
// can only re-add a name through its argv, and argv is inspectable, so a
// value — forwarded or injected — must never ride it. Literal legs stay
// in the argv; every `NAME=$NAME` expansion is written into a heredoc on
// fd 3 (`exec 3<<` — a redirection on the special builtin, so no
// command's argv sees the data), and a `sh -c` loader inside the wall
// `export`s each staged pair before exec'ing the real script.
//
// The other container `sh -c` execs af issues bypass this preamble on
// purpose — each is inert by CONTENT, an af-composed probe or bookkeeping
// script that spawns no TLS-reading child (#7895):
//   - prepareNonAccountUser's `id` probe and the mkdir+chown step strings
//     prepareAccountUser/prepareNonAccountUser hand prepareWithMountGuard,
//     and reportSkippedMount's `test`-builtin writability probe
//     (backend_docker_account.go, backend_docker_account_chown.go);
//   - readMountTable/readMountTableFor's mkdir + pwd -P + mountinfo read
//     (backend_docker_account_chown.go);
//   - payloadDeliveryConfirmed's `test`/`wc -c` size check and
//     verifyWriteTargets' cd + pwd -P + mountinfo + `test -L` read
//     (backend_docker_staging.go);
//   - probeResolvedDestinations' throwaway `docker run --entrypoint
//     /bin/sh` probe container — a run, not an exec, on a container af
//     never provisions (backend_docker_staging.go);
//   - readBanner's `cat`/`kill -0` poll (backend_docker_agentserver.go).
//
// The one bypassing exec that is NOT inert is startAgentServer's detached
// launch — the child it spawns is the agent-server itself, which runs the
// startup neutralize gated on its --session-env-empty names before it
// spawns children of its own (#7889 R1, #7895). Its git children get the
// same allowlist shape from the other side: the agent-server's env is
// built by FilterForCommand, which admits only commonNames plus the
// operator's forwarded names, and afGitScopedEnvironment narrows that to
// the same rule as this wall (#8193): a name reaches af's own git only if
// the operator forwarded it with a host value or it is on that function's
// short ambient allowlist (PATH, HOME, commit identity). A hostless claim
// on an image value — GIT_TRACE, LD_PRELOAD, an image ENV HTTPS_PROXY —
// is dropped there as here.
//
// Plain sessions keep image TLS config verbatim: with no credential
// carried the image's own CA setup is the operator's choice.
func (p *dockerProvisioner) trustPathUnpinnedScript(script string) string {
	if len(p.credentialMounts) == 0 && p.spec.Account.Dir == "" {
		return script
	}
	forwarded := p.forwardedEnvNames()
	var clauses []string
	// The trust pin pair's ambient mutations run BEFORE the re-exec: the
	// unset-vs-defined rule depends on the ambient values themselves.
	// Each clause is written with `case` — a shell reserved word, never
	// function-dispatched — rather than `[ -n ... ]`, because on a
	// bash-as-sh image an ENV-exported BASH_FUNC_[ function shadows the
	// regular `[` builtin and would run image-defined code before the
	// wall (#8017 N12). `unset` and `set`/`exec` below are special
	// builtins for the same reason.
	for _, name := range sessionenv.TrustPathPinNames() {
		if slices.Contains(forwarded, name) {
			continue
		}
		if sibling, paired := sessionenv.TrustPathSibling(name); paired {
			clauses = append(clauses, fmt.Sprintf(`case $%s in "") unset %s;; esac`, sibling, name))
			continue
		}
		clauses = append(clauses, "unset "+name)
	}
	// Every leg splits by VALUE ORIGIN, not by name class: `env -i` can
	// re-add a name only through its own argv — and argv is inspectable
	// (/proc/<pid>/cmdline inside the container, the host's exec-audit).
	// Af-authored literals (pins, selector defaults, the af-owned
	// GIT_CONFIG_GLOBAL path, defined-empty blanks) carry no operator or
	// ambient value, so argv can hold them; anything that EXPANDS an
	// ambient name — the keep pass, the forwarded names, the valued
	// emissions, the trust-pin survivors, the XDG redirect — is staged
	// through the heredoc on fd 3 instead (#8236 review: an injected
	// secret must never reach any command line, in-container included).
	//
	// The staging frame is TWO lines per name — `NAME ${#NAME}` then the
	// value's line(s) — never one `NAME=$NAME`: a value containing a
	// newline would otherwise split into a fake second assignment, and
	// multiline values are part of the contract (remoteEnvScriptBody
	// shell-quotes them for the same reason). The loader reads the name
	// and byte length, then accumulates lines until the staged value is
	// whole; the leading `LC_ALL=C` clause and the env -i literal pin
	// the same locale on both sides, so ${#} counts bytes identically
	// where the frame is expanded and where it is read. emitted records
	// every name a leg already spoke for so a later leg can never shadow
	// it — within `env`'s argv duplicate NAME= args resolve last-wins,
	// and across the fd frames the loader's exports apply in order; the
	// first leg to claim a name stays its only writer.
	emitted := make(map[string]bool)
	var argvKeep, envLines []string
	stage := func(name, lenExp, valExp string) {
		envLines = append(envLines, name+" "+lenExp, valExp)
		emitted[name] = true
	}
	// `NAME ${#NAME}` + `$NAME` — an unconditional ambient pass: an
	// undefined name stages length 0 and exports NAME=, exactly as the
	// old `NAME=$NAME` leg emitted `NAME=`.
	stageAmbient := func(name string) { stage(name, "${#"+name+"}", "$"+name) }
	// `NAME ${NAME+${#NAME}}` + `$NAME` — the trust-pin survivor's
	// define-or-absent rule: an undefined name stages an EMPTY length
	// the loader skips; defined-empty stages 0 and exports `NAME=` — the
	// old `case ${NAME+x}` leg, verbatim.
	stageSurvivor := func(name string) {
		stage(name, "${"+name+"+${#"+name+"}}", "$"+name)
	}
	// The literals the keep list may carry — a name the operator
	// forwarded must not also appear as an af literal (duplicate NAME=
	// args resolve inconsistently across env implementations).
	for _, pin := range [][2]string{{"LC_ALL", "C"}, {"GIT_TERMINAL_PROMPT", "0"}} {
		if !slices.Contains(forwarded, pin[0]) {
			argvKeep = append(argvKeep, pin[0]+"="+pin[1])
			emitted[pin[0]] = true
		}
	}
	// A forwarded LC_ALL is the operator's locale claim — capture the
	// ambient value into a scratch BEFORE the framing pin below overwrites
	// it, so the staged value (at the tail) is theirs rather than the C
	// the ${#} byte agreement needs (Codex round-6 #8236).
	lcAllForwarded := slices.Contains(forwarded, "LC_ALL")
	if lcAllForwarded {
		clauses = append(clauses, "__af_lc=${LC_ALL-}")
	}
	for _, pair := range afProvisionSelectorPairs {
		if slices.Contains(forwarded, pair[0]) || slices.Contains(forwarded, pair[1]) {
			// An operator's claim on either member wins whichever name
			// git consults first — the forwarded members pass below and
			// the unclaimed ones are simply absent.
			continue
		}
		for _, name := range pair {
			def, _ := sessionenv.GitSelectorDefault(name)
			argvKeep = append(argvKeep, name+"="+shellQuote(def))
			emitted[name] = true
		}
	}
	claimed := p.afGitConfigClaims(forwarded)
	if afGitConfigActive(claimed) {
		if !claimed["GIT_CONFIG_NOSYSTEM"] && !claimed["GIT_CONFIG_SYSTEM"] {
			argvKeep = append(argvKeep, "GIT_CONFIG_NOSYSTEM=1")
			emitted["GIT_CONFIG_NOSYSTEM"] = true
		}
		switch {
		case claimed["GIT_CONFIG_GLOBAL"]:
			// The operator's file is af's global — it passes below.
		case claimed["XDG_CONFIG_HOME"]:
			// GIT_CONFIG_GLOBAL replaces the XDG global too, so an
			// XDG-only claim would deliver nothing under af's own file —
			// point the redirect at the claimed file instead, which also
			// keeps the image's ~/.gitconfig shadowed (Codex on #7891 N1).
			// The value is a synthesized expansion, not an ambient name —
			// stage it through a preamble temp so its byte length rides
			// the frame; env -i drops the temp inside.
			clauses = append(clauses, `__af_g=${XDG_CONFIG_HOME%/}/git/config`)
			stage("GIT_CONFIG_GLOBAL", "${#__af_g}", "$__af_g")
		default:
			argvKeep = append(argvKeep, "GIT_CONFIG_GLOBAL="+shellQuote(p.afGitConfigFile()))
			emitted["GIT_CONFIG_GLOBAL"] = true
		}
	}
	for _, name := range afProvisionKeepNames {
		stageAmbient(name)
	}
	var deferredLocale []string
	for _, name := range forwarded {
		if emitted[name] {
			continue
		}
		// Locale names stage LAST: an exported LC_ALL/LANG/LC_* inside the
		// loader changes what ${#} counts for every frame after it, so the
		// frame goes to the tail where nothing is left to miscount.
		if name == "LC_ALL" || name == "LANG" || strings.HasPrefix(name, "LC_") {
			deferredLocale = append(deferredLocale, name)
			continue
		}
		stageAmbient(name)
	}
	// Every env assignment af itself emits -e for rides the wall — the
	// container-env boundary af built is af's own, so an ambient pass or
	// an empty literal carries af's value and nothing else can reach it.
	// A defined-empty `NAME=` emission becomes a literal argv arg —
	// provably af's empty whatever an image ENV or a shadowing spelling
	// left ambient (the account loader's GIT_CONFIG_VALUE_0= blank a
	// forwarded count needs, Codex round-3 on #8014). Any other af
	// emission — the synthesized proxy twins, the valued re-asserts, the
	// af markers — passes ambient, which IS af's value because docker -e
	// dominates the image's ENV and every af-emitted name is refused to
	// docker.run_args or appended after it last-wins (Codex round-4: the
	// blank-only leg still dropped the loader's nonempty
	// `http_proxy=<operator value>`, so HTTP clones bypassed the
	// forwarded proxy). A name already emitted — an argv literal or an fd
	// line — is never re-argued, and neither is the trust-pin pair: its
	// -e NAME= blanks must not ride in as literals either (a
	// defined-empty SSL_CERT_FILE is a broken CA file to openssl) — the
	// sibling-guarded unset above and the survivor lines below are its
	// only legs (#8017 N9 keeps the master's ambient semantics: an
	// image's own pair is free power the image already had — it can
	// rewrite its own CA store — and an operator forward wins over it).
	trustPins := sessionenv.TrustPathPinNames()
	var emptyPins []string
	for _, entry := range p.containerEnvEmissions() {
		name, value, hasEq := strings.Cut(entry, "=")
		if !hasEq {
			continue // bare NAME — a host-valued forward; the pass above owns it
		}
		if emitted[name] || slices.Contains(trustPins, name) {
			continue
		}
		emitted[name] = true
		if value == "" {
			emptyPins = append(emptyPins, name+"=")
		} else {
			stageAmbient(name)
		}
	}
	// The survivors' define-or-absent rule rides the frame's conditional
	// length — `${NAME+${#NAME}}` yields the length only when NAME is
	// defined (defined-empty still yields 0 and exports `NAME=`),
	// matching the old `case ${NAME+x}` leg exactly. No test builtin
	// runs in either spelling — the heredoc needs none at all (#8017
	// N12).
	for _, name := range sessionenv.TrustPathPinNames() {
		if slices.Contains(forwarded, name) {
			continue // the forwarded pass above already carried it
		}
		stageSurvivor(name)
	}
	// The deferred locale frames go last: the loader's byte counting stays
	// under the C pin for every earlier frame, and the operator's locale
	// still lands for the exec'd payload. LC_ALL's ambient value was
	// captured into __af_lc before the framing pin overwrote it (Codex
	// round-6 #8236).
	for _, name := range deferredLocale {
		if name == "LC_ALL" {
			stage("LC_ALL", "${#__af_lc}", "$__af_lc")
			continue
		}
		stageAmbient(name)
	}
	// `exec 3<<` is a bare redirection on the special builtin — it opens
	// the heredoc as fd 3 of THIS shell with the expansions applied at
	// read time, so no command's argv ever carries a value. The
	// preceding `LC_ALL=C` makes ${#} count bytes on this side of the
	// wall — the loader pins the same literal inside — so a staged
	// length is a byte count both shells agree on. `env -i` inherits
	// the fd untouched, and the loader inside the wall exports each
	// staged value via `export` — a special builtin, so no
	// image-exported BASH_FUNC_ can interpose (same N12 constraint as
	// the unsets).
	clauses = append(clauses, "LC_ALL=C", "export LC_ALL")
	out := strings.Join(clauses, "; ")
	out += "; exec 3<<__AF_PROV_ENV__\n" + strings.Join(envLines, "\n") + "\n__AF_PROV_ENV__\n"
	argv := append(append([]string{"env", "-i"}, argvKeep...), emptyPins...)
	out += "exec " + strings.Join(argv, " ") + " " +
		dockerContainerShell + " -c " + shellQuote(afProvisionEnvLoader) + " _af " +
		dockerContainerShell + " -c " + shellQuote(script)
	return out
}

// afProvisionEnvLoader runs INSIDE the env -i wall as `sh -c <loader>
// _af <cmd...>`: fd 3 carries one frame per staged ambient value — a
// `NAME LEN` header line then the value's own line(s) — which argv
// could not carry (#8236 review). The byte-length prefix makes the
// staging lossless: a value containing newlines occupies more than one
// line, so the loader accumulates until ${#_af_v} reaches the count
// (LC_ALL=C on both sides of the wall makes ${#} count bytes). An empty
// or non-numeric length skips the name — the trust-pin survivor's
// define-or-absent rule — while the unconditional first `read` still
// consumes the frame's single value line. `read`, `export`, `exec` and
// `case` are builtins or reserved words, the loader's own $@ IS the
// command, and the staged text is runtime data to `export` — never
// re-parsed, so metacharacters stay inert. Every read pins its own IFS —
// an injected IFS would otherwise persist through export and resplit the
// space-separated headers: the header read fixes the ' ' split, the value
// reads fix ” so whitespace survives verbatim.
const afProvisionEnvLoader = `while IFS=' ' read -r _af_n _af_l; do
	IFS= read -r _af_v || _af_v=
	case $_af_l in ''|*[!0-9]*) continue;; esac
	while [ "${#_af_v}" -lt "$_af_l" ]; do
		IFS= read -r _af_p || break
		_af_v="$_af_v
$_af_p"
	done
	export "$_af_n=$_af_v"
done <&3; exec 3<&-; exec "$@"`

func (p *dockerProvisioner) shortID() string {
	if len(p.containerID) > 12 {
		return p.containerID[:12]
	}
	return p.containerID
}
