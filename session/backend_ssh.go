package session

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session/git"
)

// The SSH remote-machine runtime (#1592 Phase 4 PR5) — the first-class remote
// backend, the built-in opinionated version of what a hook `launch_cmd` did by
// hand (ssh in, clone, start a session). A session's workspace + agent run on a
// configured remote host; the host runs an `af agent-server` (PR1) bound to
// loopback behind a bearer token (plain HTTP); the daemon reaches it through an
// SSH local-forward tunnel and drives it over the remoteAgentServer HTTP/WS
// client (PR2) exactly as
// it drives a local in-process session. Same provision-and-expose model as the
// docker runtime (PR4), a different sandbox.
//
// It used to provision with the Go `golang.org/x/crypto/ssh` client, shelling to
// nothing. It no longer does (#3052): it composes an `ssh(1)` invocation from the
// same `ssh.*` settings and hands it to the SAME sandboxProvisioner
// `backend = "sandbox"` uses, so there is ONE ssh transport in the tree rather
// than two that can disagree about an address (#3044). What stayed is everything
// above the transport, including the locked decisions this mirrors from docker
// (Q3/Q4): the daemon's OWN `af` binary is streamed onto the remote (always
// version-matched to the daemon), and GitHub is the durable workspace store (the
// remote clones repo@origin into a per-session dir, otherwise disposable).
//
// What this backend still owns, and what makes it more than a `sandbox` with a
// generated command: it OPINIONATES. `ssh.user`, `ssh.port`, `ssh.identity_file`
// and `ssh_host_key_verification` are real settings with af-enforced meanings,
// and the composed command reads NO ssh configuration file (`-F none`) so nothing
// outside af can change them — see ssh_command.go, which measures why pinning the
// values alone was not enough. An operator who needs ssh_config, a bastion or a
// ProxyCommand uses `backend = "sandbox"`, which exists for that.
//
// Lifecycle (sshRuntime.Provision, called from the backend factory during
// NewInstance) — every step below runs over the composed command, in
// sandboxProvisioner:
//
//	mktemp -d     — a fresh per-session dir under the remote home (~/.af-sessions)
//	git clone     — clone the repo's origin into <dir>/workspace on the remote
//	stream af     — copy the daemon's own `af` binary into <dir>/af over ssh stdin
//	af agent-server — start it headless bound to 127.0.0.1:0 on the remote; read
//	                its startup banner (addr/token) from a file
//	local-forward — an `ssh -L` child from a daemon-local unix socket to the
//	                remote agent-server's loopback addr (#7495)
//
// The result is an AgentServerEndpoint the daemon dials over the tunnel, plus a
// teardown that kills the remote agent-server, removes the session dir, and closes
// the tunnel. The in-sandbox agent-server itself runs the ordinary LOCAL runtime
// (tmux + git worktree) against the clone — so provision/launch/preview/prompt/
// stream all work on the remote exactly as on the daemon's own box, reached over
// the wire.

const (
	// sshDefaultPort is the ssh port used when neither ssh.port nor a port in
	// ssh.host is set.
	sshDefaultPort = 22
	// sshSessionRoot is the remote directory (relative to the login home) under
	// which each session's per-session dir is mktemp'd. Documented in
	// docs/backends.md so operators know where to sweep an orphan.
	sshSessionRoot = git.RuntimeSessionRootName
	// sshWorkspaceSubdir is the clone destination inside the per-session dir; the
	// agent-server runs against it (--repo) and its LOCAL backend creates the
	// session's git worktree + branch off it, just like a local session.
	sshWorkspaceSubdir = "workspace"
	// sshAfBinaryName / sshBannerName / sshLogName are the files the
	// runtime writes inside the per-session dir: the streamed `af` binary, the
	// agent-server's stdout banner (one JSON line: addr/token), its
	// stderr log (pulled into the error on a start failure).
	sshAfBinaryName = "af"
	sshBannerName   = "agent-server.json"
	sshLogName      = "agent-server.log"
	// sshKnownHostsFileName is the af-owned host-key store under AF_HOME that
	// ssh_host_key_verification=accept-new reads and writes when the operator has
	// not set ssh.known_hosts — kept out of the user's shared ~/.ssh/known_hosts
	// (#2556).
	sshKnownHostsFileName = "ssh_known_hosts"
)

// ssh command/dial timeouts. Provisioning steps (clone, binary stream) get a
// generous budget because a large clone or a slow link can take a while; the dial
// and the short setup/reap steps are bounded tighter so a create or kill never
// hangs on an unreachable host.
const (
	sshDialTimeout          = 20 * time.Second
	sshProvisionStepTimeout = 5 * time.Minute
	sshShortStepTimeout     = 30 * time.Second
	sshReapTimeout          = 30 * time.Second
	sshBannerPollTimeout    = 45 * time.Second
	sshBannerPollInterval   = 400 * time.Millisecond
)

// sshSelfBinary resolves the `af` binary to stream onto the remote. In production
// it is the running daemon's own executable — the same binary provides `af
// agent-server`, so the remote is always version-matched to the daemon (mirrors
// the docker runtime's docker cp). The round-trip test overrides it with a freshly
// built static binary compatible with the sshd test image.
var sshSelfBinary = os.Executable

// SetSSHSelfBinaryForTest overrides the `af` binary the ssh runtime streams onto
// the remote and returns a restore function. The round-trip integration test uses
// it to point at a freshly built static binary (the test binary itself is not
// `af`).
func SetSSHSelfBinaryForTest(path string) func() {
	prev := sshSelfBinary
	sshSelfBinary = func() (string, error) { return path, nil }
	return func() { sshSelfBinary = prev }
}

// sshAccountHostError refuses an account-bearing provision whose resolved host
// is not the host the account was licensed for (ProvisionSpec.AccountHost). It
// takes chooseListedHost's own answer — the name, the entry, the error — so it
// judges the host this provision is about to use, not a third reading of it.
//
// The licence is read once, by the caller, and names a host. This runtime reads
// the config again to get that host's connection settings, and the config can
// have changed in between: default_host can point at another listed host, the
// licensed host can have been removed, or the repository can have gained an
// [ssh] section. "Is the target listed?" cannot see the first of those — both
// hosts are listed — so the question asked here is "is it the SAME host?".
// Anything else is refused with both names and nothing done, rather than
// syncing an account to a machine the durable row does not record.
//
// The refusal says what this runtime knows: which hosts, and that nothing was
// sent or made. It does not know whether it was called for a create or a
// restore, so it names no remedy; the caller, which does know, adds one
// (withAccountHostContext).
//
// An adoption is judged by sshAdoptedAccountHostError instead: the host it
// reaches is the one its recorded transport names, not the one this runtime
// resolves, so that is the host its licence has to be compared with.
func sshAccountHostError(spec ProvisionSpec, hostName string, listed *config.HostConfig, chooseErr error) error {
	if spec.Account.Dir == "" || spec.Adopt != nil {
		return nil
	}
	licensed := spec.AccountHost
	const untouched = "No credentials were sent and no workspace was created"
	const inferred = "The config appears to have changed between the licence check and provisioning"
	if licensed == "" {
		return &accountHostError{bug: true, msg: fmt.Sprintf(
			"backend=ssh: account %q reached provisioning without the host it was licensed for. %s. %s",
			spec.Account.Name, accountInvariantBug, untouched)}
	}
	if chooseErr != nil {
		// chooseListedHost's errors carry this backend's prefix already.
		why := strings.TrimPrefix(chooseErr.Error(), "backend=ssh: ")
		return &accountHostError{cause: chooseErr, msg: fmt.Sprintf(
			"backend=ssh: account %q was licensed for host %q, but that host cannot be used any more: %s. %s. %s",
			spec.Account.Name, licensed, why, inferred, untouched)}
	}
	if listed != nil && hostName == licensed {
		return nil
	}
	resolved := "the repository's own [ssh] target, which is not in the global host list"
	if listed != nil {
		resolved = fmt.Sprintf("host %q", hostName)
	}
	return &accountHostError{msg: fmt.Sprintf(
		"backend=ssh: account %q was licensed for host %q, but provisioning resolved %s. %s. %s",
		spec.Account.Name, licensed, resolved, inferred, untouched)}
}

// sshAdoptedAccountHostError refuses an account-bearing ADOPTION unless the
// machine its credentials would reach is the licensed host (#7336).
//
// An adoption does not connect to the host this runtime resolves. It rides the
// transport the archived row recorded, whatever the host list says now — that is
// what lets it reach a preserved workspace at all. So comparing the resolved
// host with the licence, as a fresh provision does, compares two values the
// caller set equal and says nothing about where the bytes go: a row with no host
// of its own, preserved on box1, resolves through default_host to box2 once box1
// is removed, is licensed for box2, and would sync its account over the recorded
// command to box1 — a host the operator took out of the list.
//
// The licence therefore has to name the recorded transport's own host: the
// listed name the session was placed under (SSHRuntimeCleanupData.HostName,
// recorded since before accounts could be synced). The account is sent only when
// that name is the licensed host and is still a usable entry in the host list.
// Anything else is refused here, before a single command runs on the host, with
// the reason and the two ways out. It is a restore by construction, so unlike
// sshAccountHostError it names its own remedy; and it reaps nothing, so it is
// deliberately not an accountHostError, which a re-provision reports as coming
// after the previous sandbox was retired.
//
// An accountless adoption is not judged at all: a host list that changed must
// not stop a reattach that sends no credentials.
func sshAdoptedAccountHostError(spec ProvisionSpec, cfg *config.ResolvedConfig, hostName string, listed *config.HostConfig, chooseErr error) error {
	if spec.Account.Dir == "" || spec.Adopt == nil {
		return nil
	}
	recorded := ""
	if t := spec.Adopt.Transport; t != nil && t.SSH != nil {
		recorded = strings.TrimSpace(t.SSH.HostName)
	}
	licensed := spec.AccountHost
	if chooseErr == nil && listed != nil && hostName == licensed && recorded == licensed {
		return nil
	}
	const untouched = "No credentials were sent, and the preserved workspace was left as it is"
	wayOut := adoptedAccountWayOut(spec, true)
	refusal := fmt.Sprintf("backend=ssh: account %q is not sent to this session's preserved workspace", spec.Account.Name)
	_, recordedListed := cfg.Hosts[recorded]
	switch {
	case licensed == "":
		return fmt.Errorf("%s: the restore reached provisioning without the host the account was licensed for. %s. %s",
			refusal, accountInvariantBug, untouched)
	case recorded == "":
		return fmt.Errorf("%s: the session did not record which listed host the workspace is on, so af cannot tell that it is host %q, the one the account is licensed for. %s%s",
			refusal, licensed, untouched, adoptedAccountWayOut(spec, false))
	case !recordedListed:
		return fmt.Errorf("%s: the workspace is on host %q, which is no longer in the global host list, and credentials are only ever sent to a listed host. %s. Re-add the host under [hosts.%s] in the global config and restore the session again%s",
			refusal, recorded, untouched, recorded, wayOut)
	case recorded != licensed:
		return fmt.Errorf("%s: the workspace is on host %q, but the account is now licensed for host %q. %s. Make host %q the one this session resolves to again (for a session that records no host of its own, that is default_host) and restore the session again%s",
			refusal, recorded, licensed, untouched, recorded, wayOut)
	}
	why := fmt.Sprintf("provisioning resolved host %q instead", hostName)
	if chooseErr != nil {
		why = strings.TrimPrefix(chooseErr.Error(), "backend=ssh: ")
	} else if listed == nil {
		why = "provisioning resolved the repository's own [ssh] target instead"
	}
	return fmt.Errorf("%s: the workspace is on host %q, which cannot be used for it: %s. %s. Correct that and restore the session again%s",
		refusal, recorded, why, untouched, wayOut)
}

// adoptedAccountWayOut is the tail of a refused adoption: the one thing left to
// do when the host list cannot be put back. af has no action that restores a
// session without its account, so the text does not offer one (#7342); it says
// so, and names the action that does exist. Empty for a fresh provision, whose
// caller adds its own remedy.
//
// afterRemedy says whether the refusal already named something the operator can
// put right; without one, this is the only way out and is worded as such.
func adoptedAccountWayOut(spec ProvisionSpec, afterRemedy bool) string {
	if spec.Adopt == nil {
		return ""
	}
	lead := "so the only way out is"
	if afterRemedy {
		lead = "so if that is not possible the only other way out is"
	}
	return fmt.Sprintf(". af cannot restore a session without its account, %s `af sessions kill %s`, which removes the session; copy or push any unpushed work off the host first",
		lead, shellQuote(spec.Title))
}

// sshProvisionHost resolves the host this provision uses and decides whether it
// may send an account there. It returns the listed host's name and entry (nil
// for the repo's own [ssh] settings), and sets spec.AccountSyncHost and
// spec.AgentConfigFiles when the sync is licensed. It contacts nothing.
func sshProvisionHost(spec *ProvisionSpec, cfg *config.ResolvedConfig) (string, *config.HostConfig, error) {
	// A listed host (W6.3) replaces the repo's [ssh] section as the source of the
	// connection settings; resolved BEFORE any remote state exists.
	hostName, listed, err := chooseListedHost(spec.Host, cfg)
	// An account goes to the host it was licensed for, or nowhere (#7304) —
	// checked here, before the host is contacted, so a refusal has synced no
	// credential and made no workspace.
	if aerr := sshAccountHostError(*spec, hostName, listed, err); aerr != nil {
		return "", nil, aerr
	}
	// And an adoption's account goes to the machine its recorded transport
	// reaches only if that machine is the licensed host (#7336).
	if aerr := sshAdoptedAccountHostError(*spec, cfg, hostName, listed, err); aerr != nil {
		return "", nil, aerr
	}
	if err != nil {
		// An adoption reaches the host through the transport the row recorded, so a
		// host list that has since changed does not decide where it goes. Only an
		// accountless adoption gets here: one with an account was refused above.
		if spec.Adopt == nil {
			return "", nil, err
		}
		hostName, listed = "", nil
	}
	// The licence to send an account's credentials (W7.3): a host-list entry and
	// nothing else. A repository-chosen [ssh] target never earns it — and, with an
	// account, neither does a listed host other than the one the account was
	// licensed for. Both checks above have already refused that case, for a fresh
	// provision and for an adoption; the condition is repeated here so the grant
	// itself never depends on a refusal elsewhere staying in place (#7327).
	if listed != nil && (spec.Account.Dir == "" || hostName == spec.AccountHost) {
		spec.AccountSyncHost = hostName
		spec.AgentConfigFiles = append([]string(nil), cfg.SandboxAgentConfig...)
		// Where the transport this provision sends over logs in, for the check
		// every send makes (accountSendLicence, #7342). A fresh provision composes
		// its command from this very entry. An adoption rides the recorded
		// command, so its target is the recorded one — which is what makes a
		// re-addressed entry visible: the name still matches, the machine does not.
		spec.AccountSyncTarget = accountSyncTargetOf(sshConfigForHost(*listed))
		if spec.Adopt != nil {
			spec.AccountSyncTarget = accountSyncTarget{}
			if t := spec.Adopt.Transport; t != nil && t.SSH != nil {
				spec.AccountSyncTarget = accountSyncTargetOf(t.SSH.Config)
			}
		}
		// Asked here as well as at each send, so a provision that cannot send
		// its account stops before it runs anything on the host.
		if spec.Account.Dir != "" {
			if lerr := accountSendLicence(*spec); lerr != nil {
				return "", nil, fmt.Errorf("backend=ssh: %w%s", lerr, adoptedAccountWayOut(*spec, true))
			}
		}
	}
	// The global remote_env set crosses only to a target the OPERATOR chose.
	// listed == nil is the repo's own [ssh] table — repo-only config picked
	// both the backend and the destination host, and daemon-held credentials
	// never travel to a repo-chosen machine: the same boundary the account
	// licence, push credentials, and agent config files hold above (#8236).
	// Refuse rather than silently under-deliver — the operator asked for
	// these names, and an ssh session that runs without them hides the breach.
	if listed == nil && len(cfg.RemoteEnv.Names) > 0 {
		return "", nil, fmt.Errorf("backend=ssh: remote_env is not sent to this session's target: with no listed host the destination comes from the repository's own [ssh] table, and a repository chooses destinations for itself, never for the operator's credentials. Name the machine in a [hosts.<name>] entry and select it for the session (or make it default_host); a checked-in entry's own remote_env leaf can carry the host's additive names. Nothing was resolved and nothing contacted the host")
	}
	// The remote_env set — the listed host's leaf OR the operator's global
	// one — rides the RECORDED transport on an adoption, so it applies only
	// while the entry still resolves to the machine that transport reaches
	// (#8236): an accountless adoption skips every account check above, and a
	// repointed [hosts.<name>] entry would send the values meant for the NEW
	// machine to the OLD one. The global set needs the same proof: a session
	// first provisioned on a repo-chosen [ssh] target records a transport to
	// the repository's machine, so listed != nil passing above says nothing
	// about where the values land (Codex's reopen of the P1 finding). Same
	// comparison the account path uses — the transport decides where a value
	// lands, so host/port/user must match, not the entry's name. A row that
	// cannot name its recorded machine proves nothing and the set is refused
	// rather than delivered blind.
	if listed != nil && spec.Adopt != nil && (len(listed.RemoteEnv) > 0 || len(cfg.RemoteEnv.Names) > 0) {
		var recorded accountSyncTarget
		if t := spec.Adopt.Transport; t != nil && t.SSH != nil {
			recorded = accountSyncTargetOf(t.SSH.Config)
		}
		resolved := accountSyncTargetOf(sshConfigForHost(*listed))
		if recorded.isZero() {
			return "", nil, fmt.Errorf("backend=ssh: remote_env is not sent to this session's preserved workspace: the session's record cannot name which machine its transport reaches, so af cannot prove host %q's entry still names it. Drop the remote_env lists and restore the session again. No injected values were sent, and the preserved workspace was left as it is", hostName)
		}
		if resolved != recorded {
			return "", nil, fmt.Errorf("backend=ssh: remote_env is not sent to this session's preserved workspace: the workspace's recorded transport reaches %s, but host %q now resolves to %s. Point [hosts.%s] back at %s or drop the remote_env lists, and restore the session again. No injected values were sent, and the preserved workspace was left as it is",
				recorded, hostName, resolved, hostName, recorded)
		}
	}
	return hostName, listed, nil
}

// sshRuntime provisions a real remote-machine sandbox (#1592 Phase 4 PR5).
// Declared in runtime.go's registry; its Provision is here (the runtime.go stub is
// replaced by this).
type sshRuntime struct{}

func (sshRuntime) Provision(spec ProvisionSpec) (ProvisionResult, error) {
	cfg, err := resolveRepoConfig(spec.RepoRoot)
	if err != nil {
		return ProvisionResult{}, fmt.Errorf("backend=ssh: cannot resolve repo config for %q: %w", spec.RepoRoot, err)
	}
	hostName, listed, err := sshProvisionHost(&spec, cfg)
	if err != nil {
		return ProvisionResult{}, err
	}
	// The operator's injected environment (#8236) resolves here — daemon env,
	// then the env file — BEFORE the host is contacted, so a name missing from
	// both sources fails the create without anything reaching the wire. The
	// listed host's additive set joins the global one.
	remoteEnvEntries, err := injectRemoteEnv(&spec, cfg, hostRemoteEnv(listed), "backend=ssh", nil)
	if err != nil {
		return ProvisionResult{}, err
	}
	// BEFORE any remote state exists, and before the host is even contacted: the
	// resolved agent command must be one af PROVES honours the account scope — the
	// same predicate the local and docker paths apply — or the account is never
	// synced (#5571 W7.4). A program_overrides wrapper that sets CODEX_HOME itself
	// would otherwise replace the scoped variable at launch while the session
	// reported the selected account.
	if spec.Account.Dir != "" {
		if err := validateRemoteAccountProgram(cfg, &spec, BackendSSH); err != nil {
			return ProvisionResult{}, err
		}
	}
	var sshCfg config.SSHConfig
	posture := cfg.SSHHostKeyVerification
	var dialAddr string
	var dialPort, pinPort int
	if spec.Adopt == nil {
		if listed != nil {
			sshCfg = sshConfigForHost(*listed)
			posture = hostPosture(*listed, cfg.SSHHostKeyVerification)
			spec.WorkspaceRoot = listed.WorkspaceRoot
		} else {
			// Shared with the ListBackends RPC (#1933) — see BackendConfigError.
			if err := BackendConfigError(BackendSSH, cfg); err != nil {
				return ProvisionResult{}, err
			}
			// Safe to dereference: BackendConfigError rejects a missing SSH section, so it
			// is set here (locked by TestBackendConfigError_ReportsRepoConfigRequirements).
			sshCfg = *cfg.SSH
		}
		if spec.CloneURL == "" {
			// Shared with BackendUnusableReason (#1933) — one wording, choose time and
			// create time.
			return ProvisionResult{}, missingOriginError(BackendSSH, spec.RepoRoot)
		}

	}
	// The same precondition BackendUnusableReason checks at choose time, so a host
	// without OpenSSH fails here with the message the picker already gave rather
	// than deep inside a provision step.
	if _, err := lookPath("ssh"); err != nil {
		return ProvisionResult{}, sshCLIMissingError(err)
	}

	afBin, err := sshSelfBinary()
	if err != nil {
		return ProvisionResult{}, fmt.Errorf("backend=ssh: cannot locate the af binary to stream onto the remote: %w", err)
	}

	var sshCmd string
	if spec.Adopt != nil {
		// Reach the host the archive recorded, not whatever the host list or the
		// repo's [ssh] section says now: a probe of the wrong machine answering
		// "gone" would authorise replacing real work (#5571 W8.6).
		t := spec.Adopt.Transport
		if t == nil || strings.TrimSpace(t.SSHCmd) == "" {
			return ProvisionResult{}, errors.New("backend=ssh: the archived row recorded no transport to reach its preserved workspace")
		}
		sshCmd = t.SSHCmd
		if t.SSH != nil {
			sshCfg, posture, hostName = t.SSH.Config, t.SSH.HostKeyVerification, t.SSH.HostName
		}
		if t.Prepare != nil {
			if err := t.Prepare(); err != nil {
				return ProvisionResult{}, err
			}
		}
	} else {
		// ONE ssh transport. This backend used to carry its own in-process x/crypto
		// client, and having two paths is what produced #3044 — the same address
		// resolving differently depending on which read it. The composed command is
		// handed to the same sandboxProvisioner `backend=sandbox` uses (#3052).
		// Create time is where an identity typo must be refused — see
		// verifySSHIdentityFile for why the teardown path deliberately does not.
		if err := verifySSHIdentityFile(sshCfg); err != nil {
			return ProvisionResult{}, err
		}
		// ONE resolution, here, feeding EVERY later step. Each provision command, the
		// `ssh -L` tunnel and the reap are separate ssh invocations that would each
		// resolve `ssh.host` independently, so a name with several addresses could put
		// the workspace on one machine and the agent-server, tunnel or reap on another —
		// and the reap would then remove the wrong directory, report success, and leave
		// the real workspace leaking with nothing pointing at it (#3086). Pinning it
		// into the composed command means all of them ride the same address, because
		// they all ride this one string.
		//
		// An empty result means af could not settle on an address and this session
		// behaves exactly as it did before the pin — see resolvePinnedSSHDialAddress.
		pinHost, resolvedPort, err := resolveSSHHostPort(sshCfg.Host, sshCfg.Port)
		if err != nil {
			return ProvisionResult{}, err
		}
		pinPort = resolvedPort
		if pinPort == 0 {
			pinPort = sshDefaultPort
		}
		dialAddr = pinForProvision(sshCfg, pinHost, pinPort, posture)
		dialPort = 0
		sshCmd, err = sshCommandPinnedTo(sshCfg, posture, dialAddr, dialPort)
		if err != nil {
			return ProvisionResult{}, err
		}
		// Composition is pure; the accept-new store is created HERE, immediately
		// before the command that appends to it runs. See prepareSSHHostKeyStore.
		if err := prepareSSHHostKeyStore(sshCfg, posture); err != nil {
			return ProvisionResult{}, err
		}
		// AND ONE ADDRESS IS NOT ONE MACHINE. Behind an L4 load balancer the pin above
		// is satisfied by every backend, so the steps can still split (#3122). Ask the
		// machine which address it is and re-pin to that, BEFORE anything creates remote
		// state — so the workspace, the tunnel and the reap all ride the same host.
		//
		// Only when af is already pinning: an empty dialAddr means the posture cannot
		// refuse a wrong pin (#3086), and that reasoning applies to a machine address
		// exactly as it does to a resolved one.
		if dialAddr != "" {
			if machineAddr, machinePort := learnPinnedMachine(sshCmd, dialAddr, pinPort); machineAddr != "" {
				dialAddr, dialPort = machineAddr, machinePort
				sshCmd, err = sshCommandPinnedTo(sshCfg, posture, dialAddr, dialPort)
				if err != nil {
					return ProvisionResult{}, err
				}
			}
		}
	}
	// The wire program is the configured name and flags — never af's
	// auto-detected daemon path, which this host's filesystem does not have.
	// The agent-server resolves it on the host's login PATH (#5571).
	program := remoteProgramForHost(cfg, spec.Program)
	// W7.8: wire push credentials only on a listed host the operator opted in.
	// hostName is final here — the pick, default_host, or an adoption's recorded
	// host — and the CURRENT list decides, so a host removed since is not wired.
	spec.PushCredentials = listedHostPushCredentials(cfg, hostName)
	p := newSSHSandboxProvisioner(spec, sshCmd, afBin, program)
	// sandbox.binary is the operator's daemon-local override for air-gapped or
	// unbuilt hosts (#5571 W2.2) — global-only config, so it can never be
	// repo-supplied.
	p.sandboxBinary = strings.TrimSpace(cfg.Config.SandboxBinary)
	// A listed host's verdict lives under host:<name> — the key the catalog and
	// `af doctor` read — not under the composed (per-create pinned) ssh command.
	if listed != nil {
		p.readinessKey = HostReadinessKey(hostName)
	}
	res, err := p.provision()
	if err != nil {
		// Best-effort reap whatever the failed provision left behind. Preserve any
		// cleanup failure in the returned error: no Instance exists yet to own a
		// retry handle, so silently dropping it would hide an orphan.
		return p.failedProvision(err)
	}
	res.RemoteEnv = remoteEnvEntries
	res.Backend = &sshBackend{
		// The command the sandbox's agent-server was bound to launch (#5108) —
		// the host-resolved value reported back in the banner (#5571 W2.1),
		// recorded as runtime evidence when the launch RPC returns.
		remoteAgentBackend: remoteAgentBackend{resolvedProgram: p.hostProgram},
		provisioner:        p,
		cleanup: &SSHRuntimeCleanupData{
			Config:     sshCfg,
			HostName:   hostName,
			SessionDir: p.sessionDir,
			RemotePID:  p.remotePID,
			// The one fact no re-resolution can recover: which machine this
			// session's workspace is actually on. A reap after a daemon restart
			// composes its command from this, in a fresh process, which is the
			// constraint that ruled out a ControlMaster multiplex (#3086).
			HostKeyVerification: posture,
			// And the reattach identity the shared provisioner recorded (#5571
			// W1.1) — see SandboxRuntimeCleanupData for the contract.
			RemoteAddr:         p.remoteAddr,
			AgentServerVersion: p.agentServerVersion,
			TokenRef:           p.tokenRef,
			LaunchScript:       p.launchScript,
			CallbackRef:        p.callbackRef,
			CallbackReverse:    p.callbackReverse(),
			PanePathDir:        p.panePathDir,
		},
	}
	// The pin fields are written together, because which of them is safe to write
	// depends on whether a rolled-back daemon could read it correctly (#3122).
	if t := spec.Adopt; t != nil && t.Transport != nil && t.Transport.SSH != nil {
		// The recorded identity IS the identity: keep its config, posture and pin
		// exactly, and take only what this launch changed.
		c := *t.Transport.SSH
		sb := res.Backend.(*sshBackend)
		c.SessionDir, c.RemotePID = sb.cleanup.SessionDir, sb.cleanup.RemotePID
		c.RemoteAddr, c.AgentServerVersion, c.TokenRef = sb.cleanup.RemoteAddr, sb.cleanup.AgentServerVersion, sb.cleanup.TokenRef
		c.CallbackRef, c.CallbackReverse = sb.cleanup.CallbackRef, sb.cleanup.CallbackReverse
		// The script that started THIS server, not the archived one's: a crash
		// recovery after the restore must relaunch what is actually running.
		c.LaunchScript = sb.cleanup.LaunchScript
		// Same for the pane-PATH indirection (#7770): usually the re-ensured
		// recorded path, but this launch's choice either way — the archived
		// record is empty on pre-#7770 rows.
		c.PanePathDir = sb.cleanup.PanePathDir
		sb.cleanup = &c
		return res, nil
	}
	sshRecordPinnedMachine(res.Backend.(*sshBackend).cleanup, dialAddr, dialPort, pinPort)
	return res, nil
}

// newSSHSandboxProvisioner is the shared constructor for this backend's
// transport, so the create path and the persisted-handle restore path build it
// the same way — a divergence between those two is how a legacy handle stops
// being reapable (#3044).
func newSSHSandboxProvisioner(spec ProvisionSpec, sshCmd, afBin, program string) *sandboxProvisioner {
	return &sandboxProvisioner{
		spec:    spec,
		sshCmd:  sshCmd,
		afBin:   afBin,
		program: program,
		// Errors from the shared transport must name THIS backend. An operator whose
		// ssh.host clone failed should not be sent to look up sandbox_ssh.
		backendLabel: string(BackendSSH),
	}
}

// ensureKnownHostsFile creates path (and its parent directory) if absent.
// accept-new needs a file it can append the learned key to, and ssh(1) refuses a
// UserKnownHostsFile whose directory does not exist rather than creating it.
func ensureKnownHostsFile(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	// Through the home guard: with no ssh.known_hosts override this path is
	// <af-home>/<sshKnownHostsFileName>, so its parent IS the home, and the
	// store is prepared on every ssh-backend launch and teardown (#3850). An
	// exact os.MkdirAll for a configured path outside the home, e.g. ~/.ssh.
	if err := config.MkdirAllUnderAFHome(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// sshBackend is the in-process Backend for an ssh session. Like dockerBackend, its
// agent-facing operations delegate to the instance's remote AgentServer (the
// HTTP/WS client to the remote agent-server, reached over the tunnel) — so
// lifecycle, preview, prompt, and liveness all go over the wire to the remote host.
// Its ONE local responsibility is running the runtime's teardown (kill the remote
// agent-server, remove the session dir, close the tunnel), which it shares via the
// same idempotent closure with the AgentServer Kill path.
//
// Its shared remote-AgentServer behavior lives in remoteAgentBackend; this type
// retains only SSH-specific provisioning and the serialized backend discriminator.
type sshBackend struct {
	remoteAgentBackend
	// provisioner owns the concrete reaper. nil for an ordinary inert backend.
	provisioner *sandboxProvisioner
	// cleanup is the immutable ORIGINAL teardown identity. Keeping the original
	// PID is safe because every retry re-verifies the unique session argv before
	// signalling; immutability lets snapshots stage it without waiting on SSH I/O.
	cleanup *SSHRuntimeCleanupData
}

var _ Backend = (*sshBackend)(nil)

func (b *sshBackend) Type() string { return "ssh" }
