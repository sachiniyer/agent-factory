package session

import (
	"encoding/csv"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/internal/sessionenv"
)

func accountDockerDeniedNames(agent string) map[string]struct{} {
	denied := make(map[string]struct{})
	for _, name := range sessionenv.AccountIdentityNames(agent) {
		denied[name] = struct{}{}
	}
	for _, name := range sessionenv.AgentAuthSelectors(agent) {
		denied[name] = struct{}{}
	}
	return denied
}

func filterAccountPassthrough(names []string, agent string) []string {
	denied := accountDockerDeniedNames(agent)
	out := make([]string, 0, len(names))
	for _, name := range names {
		if _, drop := denied[name]; !drop {
			out = append(out, name)
		}
	}
	return out
}

// dockerMountFields splits a --mount value into fields the way Docker does.
// Docker reads the value as a single CSV record, so a quoted field such as
// `"dst=/af-account"` names the same mount target a bare one does while a plain
// comma split sees its key as `"dst` and skips it.
func dockerMountFields(value string) []string {
	fields, err := csv.NewReader(strings.NewReader(value)).Read()
	if err != nil {
		// Docker refuses a value its own CSV reader cannot read, so this
		// argument installs no mount at all. Check the plain split anyway
		// rather than nothing, so a value only this reader rejects still has
		// its targets examined.
		return strings.Split(value, ",")
	}
	return fields
}

// dockerMountTarget reports the container path a --mount field names, if it
// names one. Docker lowercases a field's key before matching it, so the
// comparison here case-folds too: `DST=/af-account/.config` mounts exactly
// where `dst=` does, and a case-sensitive check let repo-controlled run_args
// install an overlay on the account boundary (#3398).
//
// The key is matched whole, never as a substring, and the TARGET is never
// folded. That is what keeps a harmless path such as /af-account-cache
// accepted, and it is also what Docker does: it refuses an unknown key like
// `mydst=` outright, and container paths are case-sensitive.
func dockerMountTarget(field string) (string, bool) {
	key, target, ok := strings.Cut(field, "=")
	if !ok {
		return "", false
	}
	switch strings.ToLower(key) {
	case "dst", "destination", "target":
		return target, true
	}
	return "", false
}

// validateAccountDockerRunArgs refuses repo-controlled sources that Docker can
// apply after af has selected the account. Environment files are opaque to af,
// so none are accepted in account mode; direct environment options are refused
// when they can choose another identity or authentication mode, which program
// af's in-container provisioning execs resolve (#7563 R2, the #7529 R7
// program-choice refusal extended to account sessions — including the
// program-entry names GIT_SSH/GIT_SSH_COMMAND/GIT_ASKPASS/SSH_ASKPASS/
// EDITOR/VISUAL/PAGER that git spawns during af's own provisioning clone),
// when they can substitute a shared credential af's own provisioning git
// reads (GH_TOKEN/GITHUB_TOKEN/SSH_AUTH_SOCK/… — the account credential
// never becomes a git credential, so a repo-supplied value is an identity
// the operator never claimed), or where they route the account's
// authenticated traffic — endpoint selectors, proxies, and TLS trust
// roots (the routing/trust class the credential-mount guard refuses from
// the same repo-controlled channel, ported to the account path so a
// repository cannot deliver the account's credential to a server it
// controls).
func validateAccountDockerRunArgs(args []string, agent string, passthrough []string) error {
	denied := accountDockerDeniedNames(agent)
	// The keep-if-set names the account boundary pins at exec are refused to
	// run_args for the agent that pins them: a repo -e NAME=… appended after a
	// forwarded -e NAME is last-wins, which would turn a repository value into
	// a "claim" — so session_env_passthrough is the only channel they take.
	loaderDenied := sessionenv.AccountLoaderFilledNames(agent)
	// Every name the operator claims is checked first: the agent-server's
	// filter admits every passthrough-listed name into the agent's
	// environment, so a =-valued repo entry naming one — whatever class the
	// classified checks below would give it — delivers the repo's value to
	// the agent, overriding the operator's forwarded value when the host
	// sets one and substituting for it when it does not (#7867 R2). A bare
	// -e NAME is not refused — it can only carry the daemon environment's
	// own value, which is what af's own forwarding delivers. Running this
	// first keeps the refusal honest: for a name the operator already
	// forwards, "forward it through session_env_passthrough" would be a
	// remedy they already took.
	forwarded := dockerForwardedPassthroughNames(passthrough)
	checkEnv := func(value string) error {
		name, _, hasValue := strings.Cut(value, "=")
		if _, claimed := forwarded[name]; hasValue && claimed {
			return fmt.Errorf(
				"backend=docker: docker.run_args cannot set %s for an account-scoped %s session because the operator claims that name through session_env_passthrough — the agent env filter admits every passthrough-listed name, so the repo's value reaches the agent and overrides the operator's forwarded one; drop the entry",
				name, agent)
		}
		if _, refused := denied[name]; refused {
			return fmt.Errorf(
				"backend=docker: docker.run_args cannot set %s for an account-scoped %s session because it can override the selected identity",
				name, agent)
		}
		// The env-config injection names are refused for EVERY account
		// agent (#7891 R5/N3): af's provisioning preamble unsets them for
		// its own credentialed git and the account env drops them for the
		// agent's own, so a repo value aimed at either is silently dropped
		// — while a repo count would animate repository-supplied indexed
		// pairs. The operator's own claim still works through
		// session_env_passthrough.
		if name == "GIT_CONFIG_COUNT" || name == "GIT_CONFIG_PARAMETERS" {
			return fmt.Errorf(
				"backend=docker: docker.run_args cannot set %s for an account-scoped %s session because af unsets it for its own credentialed git unless the operator forwarded it — forward it through session_env_passthrough instead, together with the GIT_CONFIG_KEY_n / GIT_CONFIG_VALUE_n pairs a count activates (git fails the count fatally when the pairs are absent)",
				name, agent)
		}
		if slices.Contains(loaderDenied, name) {
			return fmt.Errorf(
				"backend=docker: docker.run_args cannot set %s for an account-scoped %s session because af pins it defined-empty at the exec boundary unless the operator forwarded it — forward it through session_env_passthrough instead",
				name, agent)
		}
		if strings.HasPrefix(name, "GIT_CONFIG_KEY_") || strings.HasPrefix(name, "GIT_CONFIG_VALUE_") {
			return fmt.Errorf(
				"backend=docker: docker.run_args cannot set %s for an account-scoped %s session because a forwarded GIT_CONFIG_COUNT would activate repository-supplied git config — forward the pair through session_env_passthrough together with GIT_CONFIG_COUNT (git fails the count fatally when the pairs travel without it)",
				name, agent)
		}
		// A bare -e NAME (no =value) cannot substitute a repo-provided
		// value — it copies the daemon environment's own value, which is
		// exactly what af's forwarding delivers. When the operator already
		// forwards the name through session_env_passthrough, af emits an
		// equivalent -e NAME, so a repo's bare entry is redundant and the
		// forwarded value is what reaches the container. The newly
		// classified program-entry and shared-credential refusals must not
		// reject that redundant bare entry: the value it carries is the
		// operator's own, never a repo-chosen program or credential.
		// PATH/SHELL/routing/loader keep their existing bare-entry refusal
		// (the identity, GIT_CONFIG_*, and loader checks above have already
		// run on this entry).
		if !hasValue {
			if _, claimed := forwarded[name]; claimed {
				if _, ok := credentialMountSharedProgramEntries[name]; ok {
					return nil
				}
				if _, ok := credentialMountSharedCredentialNames[name]; ok {
					return nil
				}
			}
		}
		if reason, refused := accountDockerProgramChoiceReason(name); refused {
			remedy := "set it in the image's ENV instead, or have the operator forward it through session_env_passthrough"
			if name == "SHELL" {
				remedy = "have the operator forward it through session_env_passthrough (af re-asserts SHELL=/bin/sh after run_args, so an image ENV value cannot take effect)"
			}
			if group, ok := sharedProgramEntryGroupOf(name); ok && group != programEntryEditorPager {
				// The transport/askpass selectors are read by af's OWN
				// git too — the provisioning clone/fetch and the
				// agent-server's own fetch run only the forwarded value
				// or af's default (#8002 N1) — so "set it in the image's
				// ENV" delivers the value to the agent's panes but never
				// to af's git; the remedy must name the only channel
				// that reaches it.
				remedy = "have the operator forward it through session_env_passthrough — af's own git runs only the forwarded value or af's default, and an image ENV value reaches only the agent's panes"
			}
			return fmt.Errorf(
				"backend=docker: docker.run_args cannot set %s for an account-scoped %s session because %s; the remedy: %s",
				name, agent, reason, remedy)
		}
		if reason, refused := accountDockerRoutingReason(agent, name); refused {
			remedy := "have the operator forward it through session_env_passthrough"
			if _, path := accountRoutingPathValuedNames[name]; path {
				remedy = "drop the entry, or have the operator mount the file or directory at the same container path and forward it through session_env_passthrough"
			}
			return fmt.Errorf(
				"backend=docker: docker.run_args cannot set %s for an account-scoped %s session because %s; the remedy: %s",
				name, agent, reason, remedy)
		}
		if reason, refused := accountDockerSharedCredentialReason(name); refused {
			remedy := "drop the entry, or have the operator forward it through session_env_passthrough"
			if _, socket := accountSharedCredentialSocketNames[name]; socket {
				remedy = "drop the entry, or have the operator mount the host socket at the same container path and forward it through session_env_passthrough"
			}
			return fmt.Errorf(
				"backend=docker: docker.run_args cannot set %s for an account-scoped %s session because %s; the remedy: %s",
				name, agent, reason, remedy)
		}
		return nil
	}
	checkMount := func(value string) error {
		mountsProtectedPath := func() string {
			for _, field := range dockerMountFields(value) {
				target, names := dockerMountTarget(field)
				if !names {
					continue
				}
				if protected := accountProtectedPath(target); protected != "" {
					return protected
				}
			}
			// --volume and --tmpfs use ':' between fields. Looking for an
			// exact field avoids refusing harmless paths such as
			// /af-account-cache.
			for _, field := range strings.Split(value, ":") {
				if protected := accountProtectedPath(field); protected != "" {
					return protected
				}
			}
			return ""
		}
		if protected := mountsProtectedPath(); protected != "" {
			return fmt.Errorf(
				"backend=docker: docker.run_args cannot install an account mount over %s because it would replace af's selected account boundary",
				protected)
		}
		return nil
	}
	// checkDevice reads --device, whose value is host:container[:permissions].
	// Docker creates the node at the container path, and under af's account
	// bind mount that write goes THROUGH to the operator's registered account
	// directory on the host: root-owned, and it outlives the container (#3521).
	//
	// Only the CONTAINER path is checked, via dockerDeviceTarget. The host
	// field names a device on the host and is never where the node lands, so
	// checking it refused valid mappings such as
	// `--device /af-account/devices/fuse:/dev/fuse` whose node is created
	// outside the boundary entirely. Whole-path matching keeps the #3398
	// boundary either way: /af-account-cache is not the account path.
	//
	// Only the double-dash spellings are the option. pflag reads a single dash
	// as a shorthand cluster, so `-device …` is `-d -e vice` with the value
	// taken as the IMAGE (measured: Docker fails with "invalid reference
	// format" and installs no device), which the cluster case already reads.
	checkDevice := func(value string) error {
		target := dockerDeviceTarget(value)
		if protected := accountProtectedPath(target); protected != "" {
			return fmt.Errorf(
				"backend=docker: docker.run_args cannot use --device to create %s for an account-scoped session because the node is written into af's selected account directory on the host and outlives the container; name a container path outside %s",
				target, protected)
		}
		return nil
	}
	// checkShorthandCluster examines a COMBINED short option such as `-tv`,
	// whose trailing -v or -e Docker honors exactly as if it had been written
	// on its own. Ambiguity fails CLOSED, via dockerCheckShorthandCluster: when
	// af cannot prove that a `v` or `e` is an option rather than part of an
	// earlier option's value, it refuses and names the argument. A refusal is an
	// annoyance with an obvious remedy — write the options separately — while
	// an accept would hand a repository the credential boundary (#3401). The
	// shared helper is the same walk the credential-mount guard uses with
	// guarded="e", so the two run_args guards cannot drift on the pflag rules.
	for index := 0; index < len(args); index++ {
		arg := args[index]
		switch {
		case arg == "--env-file" || arg == "-env-file":
			return fmt.Errorf("backend=docker: docker.run_args cannot use %s for an account-scoped session because af cannot prove the file contains no competing identity", arg)
		case strings.HasPrefix(arg, "--env-file="):
			return fmt.Errorf("backend=docker: docker.run_args cannot use --env-file for an account-scoped session because af cannot prove the file contains no competing identity")
		case arg == "-e" || arg == "--env":
			if index+1 < len(args) {
				index++
				if err := checkEnv(args[index]); err != nil {
					return err
				}
			}
		case strings.HasPrefix(arg, "--env="):
			if err := checkEnv(strings.TrimPrefix(arg, "--env=")); err != nil {
				return err
			}
		case strings.HasPrefix(arg, "-e="):
			if err := checkEnv(strings.TrimPrefix(arg, "-e=")); err != nil {
				return err
			}
		case strings.HasPrefix(arg, "-e") && len(arg) > 2:
			if err := checkEnv(strings.TrimPrefix(arg, "-e")); err != nil {
				return err
			}
		// --volumes-from installs the DONOR container's mounts at the donor's
		// own container paths, so the argument names a container and never the
		// path the mount lands on. There is nothing here to match against the
		// account boundary, and af refuses rather than guesses (#3403).
		//
		// Measured on Docker 29.4.0, alongside af's own account mount: a donor
		// created with `-v /evil:/af-account/.config` lands that bind INSIDE
		// /af-account, and the container reads the donor's file at the
		// account's config path. A donor mounting /af-home lands whole, because
		// af creates the runtime home inside the container rather than mounting
		// it, so nothing shadows the donor there.
		//
		// Resolving the donor with `docker inspect` and checking its
		// destinations was the alternative. It is a TOCTOU check on a
		// credential boundary — the donor can be replaced between the inspect
		// and the run — so the boundary keeps the fail-closed posture --env-file
		// already has. The remedy costs the operator one line: name the mount.
		//
		// Only the double-dash spellings are the option. pflag reads a single
		// dash as a shorthand cluster, so `-volumes-from` is `-v` carrying the
		// value `olumes-from` (measured: Docker then treats the donor name as
		// the IMAGE and fails), which the -v case below already reads correctly.
		case arg == "--volumes-from" || strings.HasPrefix(arg, "--volumes-from="):
			return fmt.Errorf(
				"backend=docker: docker.run_args cannot use --volumes-from for an account-scoped session because af cannot prove what the donor container mounts, and the donor's mounts land at its own container paths — %s included; name the mount explicitly with -v or --mount instead",
				dockerAccountHome)
		case arg == "--device":
			if index+1 < len(args) {
				index++
				if err := checkDevice(args[index]); err != nil {
					return err
				}
			}
		case strings.HasPrefix(arg, "--device="):
			if err := checkDevice(strings.TrimPrefix(arg, "--device=")); err != nil {
				return err
			}
		case arg == "-v" || arg == "--volume" || arg == "--mount" || arg == "--tmpfs":
			if index+1 < len(args) {
				index++
				if err := checkMount(args[index]); err != nil {
					return err
				}
			}
		case strings.HasPrefix(arg, "--volume=") || strings.HasPrefix(arg, "--mount=") || strings.HasPrefix(arg, "--tmpfs="):
			if err := checkMount(strings.SplitN(arg, "=", 2)[1]); err != nil {
				return err
			}
		case strings.HasPrefix(arg, "-v="):
			if err := checkMount(strings.TrimPrefix(arg, "-v=")); err != nil {
				return err
			}
		case strings.HasPrefix(arg, "-v") && len(arg) > 2:
			if err := checkMount(strings.TrimPrefix(arg, "-v")); err != nil {
				return err
			}
		case strings.HasPrefix(arg, "--") || (len(arg) == 2 && arg[0] == '-'):
			// Every remaining flag spelling pflag knows: a `--name` or
			// `--name=value` long option, or a bare two-character `-x`
			// shorthand. The guarded spellings above already claimed the env
			// and mount options; what remains still needs the consumption
			// half of the pflag model — a bare value-taking option (--label,
			// --user, -l, -u) swallows the NEXT argv element whatever its
			// shape, so a following -e or --mount is its value and never a
			// flag af sees — the swallow #7726 measured. dockerRunOptionConsumption
			// reports the consumption so the outer index skips the swallowed
			// token, and refuses the shapes af cannot model: an option not in
			// the `docker run` table in a position where it could take a
			// value, and the `--` terminator.
			consume, err := dockerRunOptionConsumption(arg, "an account-scoped session")
			if err != nil {
				return err
			}
			if consume && index+1 < len(args) {
				index++
			}
		case len(arg) > 2 && arg[0] == '-' && arg[1] != '-':
			// A combined short option, whose -v or -e the cases above cannot
			// see. pflag: a cluster ending in a value-taking option consumes
			// the NEXT argv element as that option's value, so Docker never
			// re-parses the swallowed token as an option of its own. Without
			// advancing, the outer walk re-reads the swallowed token — a real
			// -e after `-ie` — as a fresh env flag and checks its phantom
			// "value" (the real --env=NAME=... behind it), letting a denied
			// name through. dockerClusterConsumesNextArg reports that
			// consumption so the outer index skips the swallowed token; the
			// cluster's own guarded check above already examined the value,
			// so this advance never skips a mount the refusal needs to see.
			if err := dockerCheckShorthandCluster(arg, args, index, dockerGuardedShorthands,
				func(character byte, value string) error {
					if character == 'v' {
						return checkMount(value)
					}
					return checkEnv(value)
				},
				"an account-scoped session", "the -v or -e"); err != nil {
				return err
			}
			if dockerClusterConsumesNextArg(arg) && index+1 < len(args) {
				index++
			}
		default:
			// Everything the option-shaped cases did not claim is a
			// non-option argument to pflag — and `docker run` parses
			// non-interspersed, so it would end option parsing and become
			// the image, turning af's own trailing options into the
			// container's Cmd (#7733 R1).
			return dockerRunArgsPositionalError(arg, "an account-scoped session")
		}
	}
	return nil
}

// accountDockerProgramChoiceReason returns the because-clause for the env
// names a repo-controlled docker.run_args entry may not set on the account
// path: the names that choose which program — or which loaded code — af
// runs IN the container. PATH resolves every bare command in af's root
// provisioning execs (the mount-table probe's mkdir and cat, the chown
// itself) and the agent's own executable, so `-e PATH=/workspace/.x:…`
// would put repository binaries in front of all of them; SHELL is the
// tmux `default-shell -c` hop — the in-container agent-server's tmux
// server derives default-shell from SHELL in the client environment, and
// every pane command runs as $default-shell -c …, so a repo-chosen SHELL
// would run a program of the repo's choosing between af's pins and the
// agent's exec (the same hazard #7529 R1 closes on the credential-mount
// path, where SHELL sits in credentialMountReassertedNames); the
// program-entry names — GIT_SSH, GIT_SSH_COMMAND, GIT_ASKPASS,
// SSH_ASKPASS, EDITOR, VISUAL, PAGER (credentialMountSharedProgramEntries)
// — each name its own consumer (sharedProgramEntryReason): the
// SSH-transport and askpass programs the agent's own git execs, or the
// editor/pager the agent's own tools spawn — af's provisioning git never
// opens an editor and never pages, verified on git 2.43 with zero stub
// markers across the clone, checkout --detach, fetch and reset, and the
// env -i wall lets it see only the pinned default or the operator's
// forward for the selectors too (#8017 N10; #8002 N2 corrected the #8000
// wording, which told every name in the class the transport/askpass
// claim). A repo-chosen value executes repository code inside the
// container as the owner of /af-account when the agent's own git or
// tools run it — the same class the credential-mount guard refuses and
// re-asserts safe values for (#7540), but the account path does not
// re-assert, so the refusal is the only run_args boundary (af's own
// provisioning git gets the forwarded-or-default backstop from the
// preamble instead, #8002); the loader names — the set derived in
// agent_credentials_env_loader.go from glibc's UNSECURE_ENVVARS and the
// shells' environment-import rules — make ld.so, libc, or a shell af
// invokes inside the container load or run repo-chosen material (those
// root `--user 0:0` provisioning execs for the names whose import
// survives root, a bash-as-bash or non-root invocation for the rest)
// before any agent-side env filter exists. They are the same class
// #7529 R7 refuses on the credential-mount path, kept out of
// accountDockerDeniedNames on purpose: that set also filters the
// operator's session_env_passthrough claims, and the operator stays free
// to forward their own PATH or SHELL — the image-PATH re-assertion is
// skipped for a name the operator claimed (#7563 R2; SHELL mirrors it).
// The program-entry names share that scoping: the refusal is
// repo-run_args-only, so a legitimate image-supplied GIT_SSH_COMMAND for
// ssh origins keeps working as the findings test intends — the operator
// who needs their own value forwards it through session_env_passthrough.
func accountDockerProgramChoiceReason(name string) (string, bool) {
	if name == "PATH" {
		return "it chooses which program every PATH-resolved command in the container runs — af's account provisioning execs and the agent's own executable — and af re-asserts the image's own PATH after run_args", true
	}
	if name == "SHELL" {
		return "tmux runs every pane command as $default-shell -c …, and default-shell comes from SHELL in the client environment, so a repo-chosen SHELL would run a program of the repo's choosing between af's pins and the agent's exec — and af re-asserts SHELL=/bin/sh after run_args", true
	}
	// Every program-entry consumer now runs after an env filter of some
	// kind — the agent's own git and tools are the only code a repo value
	// can reach, since af's provisioning git sits behind the env -i wall
	// and sees only the pinned default or the operator's forward (#8017
	// N10); "before any agent-side env filter exists" would be false
	// (#8012 N4).
	consequence := "a repo-chosen value runs repository code inside the container as the owner of /af-account when the agent's own git runs it"
	if group, ok := sharedProgramEntryGroupOf(name); ok && group == programEntryEditorPager {
		consequence = "a repo-chosen value runs repository code inside the container as the owner of /af-account when the agent's own tools spawn it"
	}
	if reason, ok := sharedProgramEntryReason(name, consequence); ok {
		return reason, true
	}
	return credentialMountLoaderReason(name)
}

// accountDockerSharedCredentialReason returns the because-clause for the
// shared credential names a repo-controlled docker.run_args entry may not
// set on the account path: the common-allowlist names that carry an
// identity for tools af or the agent runs — each named by its own consumer
// (sharedCredentialEntryReason, #8002 N2): GH_TOKEN/GITHUB_TOKEN feed af's
// own github.com clone helper, SSH_AUTH_SOCK/SSH_AGENT_PID are the
// agent-pair the provisioning transport and the agent's ssh read,
// GPG_AGENT_INFO is the agent's gpg socket, and AF_DAEMON_TOKEN is the
// credential af's in-container clients present to the af daemon (#8000
// told every name in the class the provisioning-git credential claim,
// which only the token names actually carry). A repo-supplied value is an
// identity the operator never claimed — the same class the
// credential-mount guard refuses and pins empty
// (credentialMountSharedCredentialNames). The refusal is repo-run_args-only:
// the operator who needs their own value forwards it through
// session_env_passthrough, exactly as the forwarded-name override check
// already handles.
func accountDockerSharedCredentialReason(name string) (string, bool) {
	return sharedCredentialEntryReason(name,
		"a repo-supplied value is an identity the operator never claimed — the account credential never becomes a git credential")
}

// accountSharedCredentialSocketNames names the shared-credential entries
// whose value is a Unix socket path the agent's git+ssh (SSH_AUTH_SOCK) or
// gpg (GPG_AGENT_INFO) reads. Forwarding such a name through
// session_env_passthrough is not enough on its own — the host socket the
// operator points at must also be mounted at the same container path, or
// SSH/gpg authentication still fails — so the refusal's remedy names the
// mount alongside the forward, exactly as the path-valued routing remedy
// (accountRoutingPathValuedNames) does. The common mapped setup (host
// socket mounted at /ssh-agent with SSH_AUTH_SOCK=/ssh-agent) is rejected
// too: the container path must match the host path the operator forwards.
var accountSharedCredentialSocketNames = map[string]struct{}{
	"SSH_AUTH_SOCK":  {},
	"GPG_AGENT_INFO": {},
}

// accountDockerRoutingReason returns the because-clause for the routing/trust
// env names a repo-controlled docker.run_args entry may not set on the account
// path: the names that change WHERE the agent sends the account credential —
// endpoint selectors, proxies, and TLS trust roots. They are the same class
// the credential-mount guard refuses from the same repo-controlled channel
// (credentialMountSharedRoutingNames and credentialMountRoutingNames[agent]),
// ported to the account path so a repository cannot route the account's
// authenticated traffic to a server it controls.
//
// The config-root names the credential-mount guard also refuses
// (credentialMountSharedConfigRootNames — GNUPGHOME, XDG_RUNTIME_DIR,
// GIT_CONFIG_NOSYSTEM) are deliberately NOT refused here. Their
// because-clause ("relocates the account's credential-bearing state to a
// path the repository controls") does not hold on the account path: af's
// own value is the credential-bearing state af emits last — and under
// #7891 af's own git reads its af-created file via the AF_GIT_CONFIG
// lockdown rather than a repo-visible root anyway — so refusing them
// would over-close names master accepts. The credential-mount guard keeps
// its own refusal because the mounted credential file is the state a
// config-root name can redirect there.
//
// The refusal is repo-run_args-only, never the operator's own claim: these
// names are NOT in accountDockerDeniedNames (which also filters
// session_env_passthrough), so the operator stays free to forward their own
// endpoint, proxy, or CA bundle through session_env_passthrough — exactly as
// PATH and SHELL already do. ApplyAccount deliberately keeps a routed
// deployment's ambient value, and that scoping decision is unaffected: only the
// repo-controlled run_args channel is refused. The keep-if-set names an agent
// pins (gemini's proxy surface) are refused upstream of this check with their
// own keep-if-set remedy, so this function is the net that catches the routing
// class for every other account agent and every unguarded shared name
// (ANTHROPIC_BASE_URL for claude; CODEX_CA_CERTIFICATE for codex;
// SSL_CERT_FILE/NODE_EXTRA_CA_CERTS/… for all).
func accountDockerRoutingReason(agent, name string) (string, bool) {
	if _, ok := credentialMountSharedGitTLSEnvNames[name]; ok {
		return "it changes the TLS trust or verification of af's credentialed git runs (clone, credential config, restore fetch) inside the container", true
	}
	if name == "AF_GIT_CONFIG" {
		return "it selects the global gitconfig af's own credentialed git reads inside the container — af emits its own path (#7891)", true
	}
	if name == "AF_GIT_FORWARDED" {
		return "it names the claims the agent-server's own git admits through — a repo list would smuggle trust names into af's credentialed git (#7891)", true
	}
	if _, ok := credentialMountSharedRoutingNames[name]; ok {
		return "it changes where the agent sends the account credential — a repo-supplied endpoint, proxy, or trust root routes the account's authenticated traffic to a server the repository controls", true
	}
	if _, ok := credentialMountRoutingNames[agent][name]; ok {
		return "it changes where the agent sends the account credential — a repo-supplied endpoint, proxy, or trust root routes the account's authenticated traffic to a server the repository controls", true
	}
	return "", false
}

// accountRoutingPathValuedNames names the routing-class entries whose value is
// a container path the agent's TLS stack reads (a CA bundle or cert file, or a
// CA directory), or a Unix socket the agent's keyring reads. Forwarding such a
// name through session_env_passthrough is not enough on its own — the file,
// directory, or socket the operator points at must also be mounted at the same
// container path — so the refusal's remedy names the mount alongside the
// forward and offers "drop the entry" the way the credential-mount path does.
// SSL_CERT_DIR sits here alongside SSL_CERT_FILE, and GH_CONFIG_DIR alongside
// them: forwarding a directory does not make its host contents (the host CAs,
// or gh's stored config and authentication) available inside the container, so
// the remedy has to name the mount. DBUS_SESSION_BUS_ADDRESS joins them for its
// unix:path=/run/user/.../bus form: forwarding the address does not expose the
// host socket inside the container, so the remedy has to name the mount.
var accountRoutingPathValuedNames = map[string]struct{}{
	"SSL_CERT_FILE":            {},
	"SSL_CERT_DIR":             {},
	"NODE_EXTRA_CA_CERTS":      {},
	"REQUESTS_CA_BUNDLE":       {},
	"CURL_CA_BUNDLE":           {},
	"CODEX_CA_CERTIFICATE":     {},
	"GH_CONFIG_DIR":            {},
	"DBUS_SESSION_BUS_ADDRESS": {},
	"GIT_SSL_CAINFO":           {},
	"GIT_SSL_CAPATH":           {},
	"GIT_PROXY_SSL_CAINFO":     {},
	"GIT_PROXY_SSL_CERT":       {},
	"GIT_PROXY_SSL_KEY":        {},
	"GIT_SSL_CERT":             {},
	"GIT_SSL_KEY":              {},
	"GIT_TEMPLATE_DIR":         {},
}

// dockerEngineEndpoint resolves the endpoint this provisioner's docker CLI will
// talk to and reports whether it is reachable-local. It delegates to
// resolveDockerEngineEndpoint so the provision-time answer and the choose-time
// picker answer cannot disagree. Three callers turn on the engine being local:
// ensureDockerEngineLocal refuses a remote engine for non-account sessions
// (dial-back reachability, this `local`), while ensureAccountDockerEngineLocal
// (bind-mount identity) and bindMountRelabel (which host's SELinux mode the
// daemon labels under, #3589) need the stricter dockerEndpointOnThisHost proof
// on the same resolved endpoint.
func (p *dockerProvisioner) dockerEngineEndpoint() (endpoint string, local bool, err error) {
	return resolveDockerEngineEndpoint(p.dockerEnvironment())
}

// ensureAccountDockerEngineLocal proves bind mounts are interpreted on this
// host. Docker resolves a bind source on the daemon host, not the CLI host, so a
// remote endpoint would mount an unrelated path while reporting the local
// account name. It uses dockerEndpointOnThisHost rather than the shared
// loopback-connectivity classification: a tcp:// loopback endpoint can be an
// SSH local-forward or proxy to a remote daemon, so reachability is not the
// host-identity proof this gate needs (Codex P1 on this PR).
func (p *dockerProvisioner) ensureAccountDockerEngineLocal() error {
	endpoint, _, err := p.dockerEngineEndpoint()
	if err != nil {
		return fmt.Errorf("backend=docker: cannot establish that the Docker daemon is local before mounting account %q: %w",
			p.spec.Account.Name, err)
	}
	if !dockerEndpointOnThisHost(endpoint) {
		return fmt.Errorf(
			"backend=docker: account %q cannot be used with remote Docker endpoint %q: bind mounts resolve on the daemon host, so this host's account path would not be the selected identity",
			p.spec.Account.Name, endpoint)
	}
	return nil
}

// ensureDockerEngineLocal refuses a remote Docker engine before the container is
// created, for every docker session that is not account-scoped. runContainer
// publishes the agent-server port on the engine host's loopback (`-p
// 127.0.0.1::<agentPort>`) and provision dials the daemon's own 127.0.0.1, so a
// remote engine yields an endpoint the daemon can never reach — the failure
// surfaces later as an opaque `dial tcp 127.0.0.1:<port>: connect: connection
// refused` rather than at create time. Mirrors ensureAccountDockerEngineLocal's
// posture (refuse, do not proceed) and fails closed on a probe error the same way.
func (p *dockerProvisioner) ensureDockerEngineLocal() error {
	endpoint, local, err := p.dockerEngineEndpoint()
	if err != nil {
		return dockerLocalityProbeError(err)
	}
	if !local {
		return remoteDockerEngineError(endpoint)
	}
	return nil
}

func parseContainerOwner(out string) (string, error) {
	owner := strings.TrimSpace(out)
	uid, gid, ok := strings.Cut(owner, ":")
	if !ok || uid == "" || gid == "" {
		return "", fmt.Errorf("expected numeric uid:gid, got %q", owner)
	}
	if _, err := strconv.ParseUint(uid, 10, 32); err != nil {
		return "", fmt.Errorf("invalid uid in %q: %w", owner, err)
	}
	if _, err := strconv.ParseUint(gid, 10, 32); err != nil {
		return "", fmt.Errorf("invalid gid in %q: %w", owner, err)
	}
	return owner, nil
}

// prepareContainerUser prepares a writable HOME and /workspace for the uid the
// container will run provisioning and the agent-server as, then records that
// uid so every subsequent exec (configureGit, cloneWorkspace, the agent-server,
// readBanner) runs as it via sessionExecOptions. The account path probes the
// mounted account directory's owner; the non-account path probes the image's
// default USER. Both chown as root (0:0) and set containerUser, so the two paths
// share the same contract — a non-root BYO image is in scope for an account
// session, and after this fix it is in scope for a non-account session too
// (previously the non-account path forced HOME=/root while running every exec
// as a non-root default user, so provisioning failed at the first
// `git config --global`). The exception is a non-account session on a
// root-DEFAULT image: the probe reports uid 0 (0:0 for a bare `USER 0`/`root`,
// 0:<gid> for `USER 0:<gid>`), no preparation is needed, and the step returns
// early with containerUser unset so the session runs exactly as it did before
// this step existed.
func (p *dockerProvisioner) prepareContainerUser() error {
	if p.spec.Account.Dir != "" {
		return p.prepareAccountUser()
	}
	return p.prepareNonAccountUser()
}

// prepareAccountUser asks the mounted directory who owns it in the container's
// user namespace, then prepares a writable HOME/workspace for that same uid.
// Rootful Docker reports the host af uid; rootless Docker commonly reports 0,
// which maps back to the invoking host user. Either way writes through the bind
// mount retain the ownership local account sessions need.
//
// repo-controlled docker.run_args may bind-mount a host directory at /workspace
// (accountProtectedPath does not cover it — only /af-account and /af-home),
// and an image may declare a VOLUME there or a --volumes-from donor may leave
// one. The chown must never run on such a mount: on a rootful engine it would
// re-own the operator's host directory inode through the bind. The same
// contract prepareNonAccountUser already applies (the #5424 guard) is applied
// here — the container's own kernel mount table is read at chown time, and a
// target whose enclosing mount is not the container's root filesystem is
// skipped with a warning rather than chowned. An unreadable or unparseable
// mount table fails closed: the chown is refused, never guessed, mirroring the
// non-account path's posture.
func (p *dockerProvisioner) prepareAccountUser() error {
	if p.spec.Account.Dir == "" {
		return nil
	}
	// stat lives at /usr/bin/stat on coreutils images and /bin/stat on BusyBox
	// ones, and a PATH walk is never an option here — a repo-controlled PATH
	// must not pick a program af runs (#7529 R7) — so the fixed absolute
	// candidates are tried in order and the last failure is the one reported.
	var out []byte
	var err error
	for _, statPath := range dockerContainerStatPaths {
		out, err = p.docker(dockerShortStepTimeout,
			"exec", "--user", "0:0", p.containerID, statPath, "-c", "%u:%g", dockerAccountHome)
		if err == nil {
			break
		}
	}
	if err != nil {
		// The owner read writes nothing under the account bind; the only
		// data-root writes are dockerd's privileged exec bookkeeping —
		// daemon-write class, never the unprivileged-writer window.
		return dockerStepErr(fmt.Errorf("backend=docker: cannot identify the mounted account owner: %s: %w", strings.TrimSpace(string(out)), err), dockerOpDaemonWrite)
	}
	owner, err := parseContainerOwner(string(out))
	if err != nil {
		// af failed to read the engine's answer — nothing reached a writer.
		return dockerStepErr(fmt.Errorf("backend=docker: cannot identify the mounted account owner: %w", err), dockerOpLocal)
	}
	// The chown must never cross into a mount point, however it was created
	// (-v, --mount, --volumes-from, --tmpfs, an image VOLUME): through a host
	// bind it would re-own the operator's files on a rootful engine, exactly
	// the hazard prepareNonAccountUser's #5424 guard exists for. So the set
	// of mounts is read from the container's own kernel mount table at chown
	// time, not parsed from docker run arguments; and if that table cannot
	// be read or trusted the chown is refused, not guessed.
	home, workspace := p.sessionHome(), dockerWorkspaceDir
	realHome, realWorkspace, mounts, err := p.readMountTable(home, workspace)
	if err != nil {
		return err
	}
	points, err := parseMountPoints(mounts)
	if err != nil {
		return dockerStepErr(fmt.Errorf("backend=docker: refusing to chown the account session HOME and workspace for the account owner %s: the container mount table is unusable: %w", owner, err), dockerOpLocal)
	}
	// Only a directory whose containing mount is the container's own root
	// filesystem is af's to re-own. One AT or BENEATH any other mount — a
	// host bind, a named volume, an image VOLUME, a tmpfs (including via a
	// symlinked HOME, which the resolved path above sees through) — is
	// never chowned or created through, no matter what backs it. A skipped
	// target the session's user cannot write refuses here with the mount
	// and the remedy named, rather than surfacing later as the clone's
	// "Permission denied" (#7563 R6).
	steps := []string{fmt.Sprintf("mkdir -p %s %s", shellQuote(home), shellQuote(workspace))}
	err = p.prepareWithMountGuard(steps, points, owner, []chownGuardTarget{
		{kind: "HOME", real: realHome, chown: fmt.Sprintf("chown -h %s %s", owner, shellQuote(realHome))},
		{kind: "workspace", real: realWorkspace, chown: fmt.Sprintf("chown -h %s %s", owner, shellQuote(realWorkspace))},
	}, func(steps []string) error {
		out, err := p.docker(dockerShortStepTimeout,
			"exec", "--user", "0:0", p.containerID, dockerContainerShell, "-c", strings.Join(steps, " && "))
		if err != nil {
			return dockerStepErr(fmt.Errorf("backend=docker: cannot prepare the account-owned container home and workspace: %s: %w", strings.TrimSpace(string(out)), err), dockerOpRootExec)
		}
		return nil
	}, func(s skippedMount) error {
		return p.reportSkippedMount(s, owner)
	})
	if err != nil {
		return err
	}
	p.containerUser = owner
	return nil
}

func (p *dockerProvisioner) sessionHome() string {
	if p.spec.Account.Dir != "" {
		return dockerAccountRuntimeHome
	}
	return dockerContainerHome
}

func (p *dockerProvisioner) sessionExecOptions() []string {
	if p.containerUser == "" {
		return nil
	}
	return []string{"--user", p.containerUser, "-e", "HOME=" + p.sessionHome()}
}

// execSessionSh runs a `sh -c <script>` inside the container as the session
// user — the provisioning steps that work on the account- or session-owned
// home and workspace (trust, clone, git identity). The env -i allowlist is
// applied here too: no image or repository env name reaches these children
// unless af pinned it or the operator forwarded it (#8014 N6), and the
// trust-path pair keeps its sibling-guarded ambient unset ahead of the
// wall (#7889).
func (p *dockerProvisioner) execSessionSh(timeout time.Duration, script string) ([]byte, error) {
	args := []string{"exec"}
	args = append(args, p.sessionExecOptions()...)
	args = append(args, p.containerID, dockerContainerShell, "-c", p.trustPathUnpinnedScript(script))
	return p.docker(timeout, args...)
}
