// The docker provisioner's invocation half: how it names its agent, filters
// the client environment, pins the engine selector, and shells `docker` —
// the seam every provision-time call (info/run/exec/cp/port) passes through.
// Creation lives in backend_docker.go; destruction in backend_docker_reap.go.
package session

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// docker runs `docker <args...>` with a timeout and returns its combined
// output, under the provision's pinned DOCKER_CONTEXT when one was resolved —
// absent on paths that never provisioned (reap, teardown), which re-resolve
// the current context as they always did.
func (p *dockerProvisioner) docker(timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return dockerExec(ctx, p.dockerEnvironment(), args...)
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
	// The bare `-e NAME` emitted for a normalized proxy twin resolves here:
	// synthesize NAME=<forwarded spelling's host value>. The twin is not in the
	// client's allowlist unless the operator forwarded it, so the synthesized
	// entry is the only one that name can resolve to. Same credential-mount
	// scope as containerEnvironmentNames (#7529 R8).
	if len(p.credentialMounts) == 0 {
		return env
	}
	_, synth := credentialMountGroupForwarding(p.spec.SessionEnvPassthrough, os.Environ())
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
	source := os.Environ()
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
	switch value, state := dockerRunArgsEnvValue(p.runArgs, "GIT_CONFIG_GLOBAL", p.dockerEnvironment()); state {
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
	// no-target collapse as a defined-empty run_args value.
	if slices.Contains(p.forwardedEnvNames(), "GIT_CONFIG_GLOBAL") {
		if value := os.Getenv("GIT_CONFIG_GLOBAL"); value != "" {
			return value, true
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

// afProvisionScopedGitNames are the env names — beyond the trust,
// config-route and template names the preamble already handles — that let
// a container-env value choose which program, directory or proxy af's OWN
// provisioning git uses (#8002). af's provisioning execs inherit the raw
// container env, so a repo's `docker run -e` entry or the repo-chosen
// image's ENV reaches them unfiltered. Each member was verified on git
// 2.43 with `env -i`, stub programs and a throwaway repository (no
// network):
//   - GIT_EXEC_PATH resolves every helper git spawns — ssh,
//     git-remote-https, git-upload-pack — from its directory first.
//   - GIT_DIR/GIT_COMMON_DIR substitute the repository dir the restore
//     fetch and checkout --detach open; the substitute dir's local config
//     (core.sshCommand) never passed through af's lockdown.
//   - GIT_WORK_TREE redirects where the restore's checkout and reset
//     --hard write — a repo can point it at /af-account.
//   - GIT_INDEX_FILE relocates the index file those commands write — a
//     file write to a repo-chosen path.
//   - GIT_OBJECT_DIRECTORY/GIT_ALTERNATE_OBJECT_DIRECTORIES relocate the
//     object store the fetch writes and the checkout reads.
//   - GIT_QUARANTINE_PATH is honored by the fetch's object staging.
//   - GIT_PROXY_COMMAND is exec'd verbatim as the connect proxy for
//     git:// origins.
//
// The second half is the file-write family (#8012 N2): every
// GIT_TRACE*/GIT_TRACE2* sink treats a non-boolean value as a PATH git
// creates or appends — measured on git 2.43, `git status` under `env -i`
// wrote files for GIT_TRACE, GIT_TRACE_SETUP, GIT_TRACE_PERFORMANCE,
// GIT_TRACE_REFS, GIT_TRACE2, GIT_TRACE2_EVENT and GIT_TRACE2_PERF, and
// GIT_TRACE2_EVENT additionally accepts a directory target (numbered
// trace2event-*.jsonl files inside it) and an af_unix: socket that
// exfiltrates ref names. A repo `-e GIT_TRACE_PACKET=/af-account/CLAUDE.md`
// plants a persistent instruction file as the owner of the account mount.
// GIT_REDIRECT_* name stdio files git opens for the children it spawns —
// created wherever a spawn lacks an explicit fd assignment. Non-path
// toggles in the same prefix (GIT_TRACE_REDACT, the *_BRIEF/*_MAX_FILES
// knobs, GIT_TRACE2_PARENT_*, the filter lists) stay waived — they name
// no file.
//
// af's provisioning git needs none of them — it uses `git -C`, the
// af-owned config file and the image's own binaries — so each is UNSET in
// the preamble rather than refused in the run_args guards: the repo's
// `-e` keeps working for everything else that reads the container env,
// and an operator who needs the name inside af's git forwards it through
// session_env_passthrough. Names verified unable to redirect a program,
// directory or proxy for these commands stay waived (GIT_CONFIG errors
// out rather than redirecting; GIT_CEILING_DIRECTORIES bounds discovery;
// GIT_NAMESPACE relocates refs inside the git dir; GIT_SHALLOW_FILE and
// GIT_GRAFT_FILE are read-only inputs af's git never writes).
var afProvisionScopedGitNames = []string{
	"GIT_EXEC_PATH",
	"GIT_DIR",
	"GIT_COMMON_DIR",
	"GIT_WORK_TREE",
	"GIT_INDEX_FILE",
	"GIT_OBJECT_DIRECTORY",
	"GIT_ALTERNATE_OBJECT_DIRECTORIES",
	"GIT_QUARANTINE_PATH",
	"GIT_PROXY_COMMAND",
	"GIT_TRACE",
	"GIT_TRACE2",
	"GIT_TRACE_BARE",
	"GIT_TRACE_CURL",
	"GIT_TRACE_CURL_NO_DATA",
	"GIT_TRACE_FSMONITOR",
	"GIT_TRACE_PACKFILE",
	"GIT_TRACE_PACK_ACCESS",
	"GIT_TRACE_PACKET",
	"GIT_TRACE_PERFORMANCE",
	"GIT_TRACE_REFS",
	"GIT_TRACE_SETUP",
	"GIT_TRACE_SHALLOW",
	"GIT_TRACE_WORKING_TREE_ENCODING",
	"GIT_TRACE2_EVENT",
	"GIT_TRACE2_PERF",
	"GIT_REDIRECT_STDIN",
	"GIT_REDIRECT_STDOUT",
	"GIT_REDIRECT_STDERR",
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

// trustPathUnpinnedScript prefixes a provisioning script on a
// credential-carrying session (credential-mount or account) with the env
// fixups af's credentialed children need (#7889, #7891). Provisioning
// execs inherit the RAW container env — no FilterForCommand hop — so this
// is the one boundary where the unsets are load-bearing. Everything else
// af spawns (pane shims, the agent-server wrap, its children) is filtered:
// a name that is neither allowlisted nor forwarded never survives, which
// is why no other hop needs to strip these names.
//
// Six groups, each skipped for names carrying a forwarded VALUE
// (forwardedEnvNames — never the bare claim, #7891 R6):
//   - SSL_CERT_FILE/SSL_CERT_DIR: the pinned trust names a defined-empty
//     value empties the trust store for; unset falls them back to the
//     compiled platform store, sibling-guarded where the empty slot
//     contributes nothing beside a forwarded sibling (#7889).
//   - The git trust names (sessionenv.TrustStripNames): UNSET, never
//     resolved — `GIT_SSL_NO_VERIFY=` itself disables verification, an
//     env CAINFO outranks a config-file CA the operator forwarded, and a
//     resolved bundle widens a dir-only forward (#7891 R3).
//   - GIT_CONFIG_COUNT/GIT_CONFIG_PARAMETERS: an image ENV count animates
//     whatever indexed pairs the image ships, spelling http.sslVerify=false
//     for af's credentialed git.
//   - afProvisionScopedGitNames: the program/directory/proxy selectors
//     (GIT_EXEC_PATH, GIT_DIR, GIT_WORK_TREE, GIT_PROXY_COMMAND, …) AND
//     the file-write sinks (every GIT_TRACE*/GIT_TRACE2* path-valued
//     name, GIT_REDIRECT_*) af's provisioning git must never inherit —
//     UNSET (#8002, #8012 N2).
//   - afProvisionSelectorPairs: the SSH-transport and askpass precedence
//     pairs get af's own defaults — or the operator's claim, with the
//     unclaimed siblings unset so an image value cannot outrank it
//     (#8002's backstop).
//   - The git-config lockdown, PER SLOT (#7891 R1/N1): af's own git reads
//     only files af created — GIT_CONFIG_NOSYSTEM=1 plus GIT_CONFIG_GLOBAL
//     pointed at the fresh af-owned file, with GIT_CONFIG_SYSTEM and
//     XDG_CONFIG_HOME dropped. A route name the operator forwarded with a
//     host value exempts only ITS slot; every other slot stays af's. A
//     claimed GIT_CONFIG_SYSTEM additionally needs ambient NOSYSTEM
//     dropped or the pin would defeat the claimed file.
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
// spawns children of its own (#7889 R1, #7895).
//
// Plain sessions keep image TLS config verbatim: with no credential
// carried the image's own CA setup is the operator's choice.
func (p *dockerProvisioner) trustPathUnpinnedScript(script string) string {
	if len(p.credentialMounts) == 0 && p.spec.Account.Dir == "" {
		return script
	}
	forwarded := p.forwardedEnvNames()
	var clauses []string
	for _, name := range sessionenv.TrustPathPinNames() {
		if slices.Contains(forwarded, name) {
			continue
		}
		if sibling, paired := sessionenv.TrustPathSibling(name); paired {
			clauses = append(clauses, fmt.Sprintf(`[ -n "$%s" ] || unset %s`, sibling, name))
			continue
		}
		clauses = append(clauses, "unset "+name)
	}
	for _, name := range sessionenv.TrustStripNames() {
		if slices.Contains(forwarded, name) {
			continue
		}
		clauses = append(clauses, "unset "+name)
	}
	for _, name := range []string{"GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS"} {
		if slices.Contains(forwarded, name) {
			continue
		}
		clauses = append(clauses, "unset "+name)
	}
	for _, name := range afProvisionScopedGitNames {
		if slices.Contains(forwarded, name) {
			continue
		}
		clauses = append(clauses, "unset "+name)
	}
	for _, pair := range afProvisionSelectorPairs {
		claimed0 := slices.Contains(forwarded, pair[0])
		claimed1 := slices.Contains(forwarded, pair[1])
		if claimed0 || claimed1 {
			// An operator's claim on either member must win whichever
			// name git consults first — drop the unclaimed members so
			// an image value cannot outrank it.
			for i, name := range pair {
				if claimed := []bool{claimed0, claimed1}[i]; !claimed {
					clauses = append(clauses, "unset "+name)
				}
			}
			continue
		}
		for _, name := range pair {
			def, _ := sessionenv.GitSelectorDefault(name)
			clauses = append(clauses, "export "+name+"="+shellQuote(def))
		}
	}
	claimed := p.afGitConfigClaims(forwarded)
	if afGitConfigActive(claimed) {
		if !claimed["GIT_CONFIG_SYSTEM"] {
			clauses = append(clauses, "unset GIT_CONFIG_SYSTEM")
		}
		if !claimed["XDG_CONFIG_HOME"] {
			clauses = append(clauses, "unset XDG_CONFIG_HOME")
		}
		switch {
		case !claimed["GIT_CONFIG_NOSYSTEM"] && !claimed["GIT_CONFIG_SYSTEM"]:
			clauses = append(clauses, "export GIT_CONFIG_NOSYSTEM=1")
		case claimed["GIT_CONFIG_SYSTEM"] && !claimed["GIT_CONFIG_NOSYSTEM"]:
			// A claimed system file still loses to an ambient or pinned
			// NOSYSTEM — drop it so the operator's file is read.
			clauses = append(clauses, "unset GIT_CONFIG_NOSYSTEM")
		}
		switch {
		case claimed["GIT_CONFIG_GLOBAL"]:
			// The operator's file is af's global — keep it.
		case claimed["XDG_CONFIG_HOME"]:
			// GIT_CONFIG_GLOBAL replaces the XDG global too, so an
			// XDG-only claim would deliver nothing under af's own file —
			// point the redirect at the claimed file instead, which also
			// keeps the image's ~/.gitconfig shadowed (Codex on #7891 N1).
			clauses = append(clauses, `export GIT_CONFIG_GLOBAL="${XDG_CONFIG_HOME%/}/git/config"`)
		default:
			clauses = append(clauses, "export GIT_CONFIG_GLOBAL="+shellQuote(p.afGitConfigFile()))
		}
	}
	if len(clauses) == 0 {
		return script
	}
	return strings.Join(clauses, "; ") + "; " + script
}

func (p *dockerProvisioner) shortID() string {
	if len(p.containerID) > 12 {
		return p.containerID[:12]
	}
	return p.containerID
}
