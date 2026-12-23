package session

import (
	"fmt"
	"slices"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/remoteenv"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
)

// BackendKind names a session runtime family (#1592 Phase 4 PR3). It is the
// value of the in-repo `backend` config key and the `--backend` create flag,
// and the key the runtime registry maps to a Runtime constructor.
type BackendKind string

const (
	// BackendLocal is the in-process runtime: the agent runs as a tmux
	// session in a git worktree on the daemon's own box. The default — an empty
	// `backend` selection resolves here, unchanged from before Phase 4.
	BackendLocal BackendKind = config.BackendLocal
	// BackendDocker runs the workspace + agent in a container (Phase 4 PR4).
	BackendDocker BackendKind = config.BackendDocker
	// BackendSSH runs the workspace + agent on a remote host over ssh (PR5).
	BackendSSH BackendKind = config.BackendSSH
	// BackendSandbox runs the workspace + agent on whatever the operator's own
	// `sandbox_ssh` command reaches — the free-form sibling of BackendSSH, for
	// targets structured ssh.host cannot express (jump hosts, ProxyCommand,
	// bastions). #2476 PR2.
	BackendSandbox BackendKind = config.BackendSandbox
	// BackendHook is the remote-hook backend: the bring-your-own-provisioner
	// escape hatch, migrated to the same provision-and-expose contract as
	// docker/ssh (#1592 Phase 4 PR7). launch_cmd provisions the workspace on the
	// user's infra and exposes an `af agent-server` URL.
	BackendHook BackendKind = config.BackendHook
)

// ParseBackendKind validates a raw `backend` value (from the `--backend` flag or
// the in-repo config) and returns the corresponding BackendKind. An empty value
// is the default, local. An unknown value is a misconfiguration and errors —
// mirroring RemoteHooks.Validate, this validation runs when a runtime is
// resolved at create time, not at config load.
func ParseBackendKind(s string) (BackendKind, error) {
	if s == "" {
		return BackendLocal, nil
	}
	// Validated against config.SupportedBackends, not a hand-written case list, so
	// a newly registered backend becomes parseable by appearing in the one
	// canonical enum (#1933).
	if slices.Contains(config.SupportedBackends, s) {
		return BackendKind(s), nil
	}
	return "", fmt.Errorf("unknown backend %q (valid: %s)", s, config.SupportedBackendsString())
}

// ProvisionSpec is the input a Runtime needs to establish a session's execution
// environment. The local runtime provisions from the repo root; off-box runtimes
// (docker/ssh/hook) additionally need the session identity (Title/Program), clone
// source, and optional restore branch used to start an `af agent-server` for one
// workspace. Each runtime reads its own settings from the resolved repo config.
type ProvisionSpec struct {
	// Adopt, when set, provisions over a workspace an archive preserved on the
	// host instead of creating one (#5571 W8.6): nothing is cloned, fetched or
	// reaped, and the dir is verified read-only first.
	Adopt *AdoptSpec
	// RepoRoot is the absolute repo root the session is created against.
	RepoRoot string
	// Title is the session title. A sandbox runtime uses it as the single
	// workspace's agent-server title (the /v1/sessions/{title}/stream path id the
	// daemon's remote client dials) and — inside the sandbox — as the git branch
	// seed, exactly as the local runtime does.
	Title string
	// Program is the agent program to run in the workspace (empty ⇒ the config
	// default). Passed through to the sandbox's `af agent-server --program`.
	Program string
	// Host is the listed host the session was placed on (W6.3); empty means the
	// repo's own ssh settings, or the default_host where the runtime allows it.
	Host string
	// WorkspaceRoot is the absolute directory on the target under which the
	// per-session dir is created (a listed host's workspace_root, #5742). Empty
	// means the default, "$HOME/.af-sessions". Only the ssh runtime sets it, from
	// the host it resolved — never from the repo.
	WorkspaceRoot string
	// CallbackURL and CallbackToken let the agent INSIDE a sandbox call back into
	// the daemon (#2999) — the reverse of the daemon-drives-sandbox direction. They
	// are AF_DAEMON_URL / AF_DAEMON_TOKEN, which apiclient already reads, so no new
	// CLI surface exists for them.
	//
	// The token is per-session, scoped and revocable — never the operator's, which
	// grants DeliverPrompt over every agent on the machine. The scope it currently
	// carries is deliberately read-only and self-scoped: the daemon admits only
	// /v1/Snapshot (see sandboxConstrainedRoutes), answering with the caller's own
	// session. It does not include creating a session, which would start an agent on the host with a
	// caller-supplied program, nor the repo/path reads, whose caller-supplied paths
	// are a host oracle (#3012 review). See HTTPRoute.sandboxAllowed for the rule
	// and what widening it waits on. Empty means no callback was granted, which is
	// the normal case for a local session and also what a refusal leaves behind.
	CallbackURL   string
	CallbackToken string
	// CallbackSocket is the daemon-host unix socket the supervised connection's
	// -R forward terminates on (#5571 W3.4): CallbackURL names a loopback port on
	// the SANDBOX, and ssh carries that port to this socket. It is af's own
	// dedicated sandbox-only endpoint, chosen by the daemon at mint — never a
	// value from repo config or the sandbox. Empty means the credential has no
	// carrier and the provisioner opens no -R.
	CallbackSocket string
	// CallbackRef is the opaque reference CallbackToken derives from (#5571
	// W3.6). It is not a secret; the provisioner persists it with the runtime
	// identity so a restarted daemon can re-derive and re-register the same
	// credential for the still-running sandbox.
	CallbackRef string
	// CallbackRevalidate re-checks the minted credential's posture INSIDE
	// provisioning, at the last step that can still keep a dead credential out
	// of the launched agent-server's environment — after the clone/binary
	// window (where a listener move or auth change lands) and before the
	// callback env is committed to the host. Once that file is written the
	// server's own process env is fixed, so a post-launch revalidation could
	// only mark the daemon-side record while the agent kept being taught af
	// verbs that all fail (#5571 W3.1, PR #5577 review). Set by
	// mintForProvision next to the pair it validates; nil means nothing to check.
	CallbackRevalidate func() error
	// CloneURL is the git remote an off-box runtime clones the workspace from —
	// the repo's `origin` for a real repo, or a file:// / bind-mounted path for a
	// self-contained test. Empty for the in-process local runtime. On a fresh
	// create the sandbox clones its default branch and the in-sandbox worktree
	// derives the session branch from Title.
	CloneURL string
	// RestoreBranch, when set, makes this a RESTORE provision rather than a fresh
	// create (#1592 Phase 4 PR6): after cloning, the sandbox materializes this
	// exact branch (the one archive pushed to origin) as a LOCAL ref so the
	// in-sandbox local backend's Setup reuses it — bringing the pushed commits
	// back — instead of branching fresh off the default. Empty on a fresh create.
	// Only off-box runtimes (docker/ssh/hook) honor it; the in-process local
	// runtime never clones, so it is a no-op there.
	RestoreBranch string
	// WorkspaceSeed, when set, names an existing git checkout on the target the
	// provision adopts INSTEAD of cloning (#5571 W11): after the seed is
	// verified (absolute path, a git work tree, origin URL matching CloneURL
	// after normalization, ssh-user writable, and no uncommitted changes), af
	// fetches origin in it, checks out the session's branch — created from the
	// default-branch head on a fresh create, the archived branch on restore —
	// and updates submodules, leaving untracked build outputs in place. Only
	// the hook runtime sets it, from provision_cmd's "workspace_seed" field;
	// see docs/remote-hooks.md and session/sandbox_seed.go.
	WorkspaceSeed string
	// GitUserName and GitUserEmail are the operator's committer identity on the
	// daemon host, written into the off-box workspace's repo-local git config
	// (#5571 W2.7). Empty falls back to a placeholder identity.
	GitUserName  string
	GitUserEmail string
	// Branch is the git branch the daemon named for this session (its frozen
	// branch_prefix over the title). Off-box runtimes hand it to the
	// agent-server so the in-sandbox worktree uses exactly this name instead of
	// re-deriving it from the host's own config, and the instance records it at
	// create (#5571 W2.4). Empty leaves the agent-server to derive it.
	Branch string
	// AgentPolicy is the daemon-resolved operator policy (config.AgentPolicy as
	// JSON) the runtime writes beside the session for the agent-server to read
	// instead of its own host's config (#5571 W2.5). Empty means none.
	AgentPolicy []byte
	// SeedBundlePath, when set, seeds the sandbox workspace from a local git
	// bundle (a W7.9 session move) instead of only a fresh clone: after cloning,
	// the bundle is streamed to the sandbox and SeedRefs are fetched from it as
	// local refs, so the session's branch and snapshot commit arrive exactly as
	// they were. Off-box runtimes honour it; local never clones.
	SeedBundlePath string
	// SeedRefs are the refs fetched from SeedBundlePath (each as ref:ref).
	SeedRefs []string
	// MoveOverlay, set with SeedBundlePath by a backend move (#8656), makes the
	// sandbox create the session's linked worktree on Branch itself, run this
	// snippet in it (move.Snapshot.OverlayCommand) and start the agent-server
	// adopting that worktree — so no agent exists until the daemon launches
	// one. A move adopts no workspace_seed. Only the provision_cmd path honours it.
	MoveOverlay string
	// RecordHookCleanup, when set, is called with the provision_cmd sandbox's
	// cleanup identity before provision_cmd runs (#8656); an error refuses the
	// provision before anything is created.
	RecordHookCleanup func(*RuntimeCleanupData) error
	// Account scopes this session to a registered credential account (#3082), for
	// the off-box kinds that can carry one. Zero value means unscoped.
	//
	// The whole Account travels, not just its name, and that is the point: only the
	// NAME goes into argv on the local path, because the `af` shim there resolves it
	// against its own AF home. A provisioned machine has no such registry — the
	// container's `af` would look up an account that does not exist in it — so an
	// off-box backend has to carry the resolved DIRECTORY and place it itself.
	Account sessionenv.Account
	// AccountSyncHost is the name of the LISTED host (global host list, W6.1) this
	// provision may send Account's credentials to (#5571 W7.3). It is the only
	// licence: set by the ssh runtime when the host resolved to a host-list entry,
	// never from a repository's own config. Empty with a non-empty Account means
	// the target is not licensed and the provision refuses rather than send.
	AccountSyncHost string
	// AccountSyncTarget is where the transport this provision sends over logs in
	// (machine, port, remote user). It is recorded beside AccountSyncHost by
	// whatever bound the transport — a fresh provision from the host entry it
	// composed its command from, an adoption or a reattach from the recorded
	// cleanup identity — so that every later send can check that the licensed
	// entry still names this machine (accountSendLicence, #7342). Zero means
	// unknown, which licenses no send.
	AccountSyncTarget accountSyncTarget
	// AccountHost is the listed host name Account was licensed for, by the ONE
	// licence read its caller made (accountCarriedHost, #7304). The caller also
	// puts it in Host, so the ssh runtime looks that host up by name instead of
	// choosing one from default_host and the repo's [ssh] section a second time;
	// and the runtime refuses, before anything is synced or created, unless the
	// host it resolved is this one (sshAccountHostError). Without it the licence
	// and the provision are two reads of a config that can change between them:
	// both can say "listed" while naming different machines, and the credentials
	// then go to one host while the durable row records another.
	//
	// Required with a non-empty Account on the ssh kind; empty otherwise (docker
	// carries an account by mount and has no host).
	AccountHost string
	// AccountSyncHook is the OTHER account-sync licence (#5571 hook lane): a
	// provision_cmd hook sandbox has no listed host, so its licence is the
	// session's own project opting in — hook_credentials.agent, recorded on the
	// spec when the runtime resolved it under the provision_cmd contract (the
	// one path af provisions on the hook's behalf; launch_cmd is never
	// licensed). Like AccountSyncHost it only records that the licence was
	// seen: every send re-asks the live opt-in (accountSendLicence), while a
	// revoked opt-in still leaves read-back and removal licensed, so the
	// credentials it synced can leave the machine.
	AccountSyncHook bool
	// PushCredentials is the operator's opt-in to push credentials for this
	// provision's target (#5571 W7.8): set only by a runtime, from config —
	// the ssh runtime from the listed host's push_credentials, the sandbox runtime
	// from sandbox.push_credentials, and the provision_cmd hook runtime from the
	// session's project's hook_credentials.push. It licenses WIRING only (the
	// workspace's credential helper and the gh shim); the daemon re-checks the
	// live licence on every credential request, so this is never what grants a
	// token.
	PushCredentials bool
	// OperatorCreated marks a session whose row records that the operator
	// created it (Instance.OperatorCreated). Only such a session is wired for push
	// credentials on a listed host or the free-form sandbox target: a
	// sandbox-created one and one of unknown provenance never are, whatever the
	// host's opt-in says, because eligibility there comes only from an operator
	// decision (#5571 W7.8, security reviews of #6433). Positive, so a spec built
	// anywhere without it fails closed. A HookProvision spec is exempt by the
	// same decision: its sandbox is provisioned per session by the operator's
	// own provision_cmd and dies with it, so a session another session created
	// is licensed like the operator's own.
	OperatorCreated bool
	// CreatorAccountEligible is the create-time verdict on a sandbox creator's
	// account eligibility (#8272 credential review, P2-1): stamped at every
	// sandbox hook create, whatever the licence read then, and carried beside
	// OperatorCreated through the workspace spec so hookAccountSendLicence can
	// refuse an ineligible lane's sends even after the licence turns on — the
	// hook lane's counterpart of the push credentials' OperatorCreated rule.
	CreatorAccountEligible bool
	// HookProvision marks a provision that runs the remote_hooks provision_cmd
	// contract (#5571): the only hook form whose workspace af provisions
	// (clone, staged binary, supervised tunnel — the shared provisioner), so
	// the only one a callback credential — and, when the project opted in,
	// push credentials — can be carried into. launch_cmd never sets it: that
	// contract's script owns the transport and the workspace. The hook runtime
	// sets it once it has resolved that remote_hooks names provision_cmd.
	HookProvision bool
	// PushCredentialSource answers the ONE credential request that runs before
	// its session's callback carrier exists: the provision-time clone of a
	// hook-provisioned sandbox (#5571). The daemon installs it through
	// mintForProvision; the call is in-process (the daemon's own provision loop
	// on its own seam), so the route's carrier checks do not apply — the daemon
	// is the carrier. Its other gates are the route's, re-checked live: the
	// session row exists, the project licenses hook sandboxes, the origin is the
	// session's own HTTPS GitHub origin, and no taint blocks it. The token
	// reaches the clone through its stdin and environment only — never the
	// sandbox's disk, argv, logs or the provision record.
	PushCredentialSource PushCredentialSource
	// AgentConfigFiles is the operator's sandbox_agent_config selection (#5571
	// W7.7), as "<agent>:<file>" entries, copied from the global config by the ssh
	// runtime. It is placed only where AccountSyncHost licenses a sync.
	AgentConfigFiles []string
	// SessionEnvPassthrough contains exact global-only variable names approved
	// for the agent. Sandboxed runtimes pass names, never values, to their
	// version-matched agent-server.
	SessionEnvPassthrough []string
	// InjectedEnv carries the operator's resolved remote_env variables —
	// name, value and source — for an off-box provision to deliver (#8236).
	// It is the ONLY place a resolved value lives: the row, the API, logs and
	// argv all carry the name+source projection instead (ProvisionResult.
	// RemoteEnv). A runtime that writes a launch-time environment reads it
	// here; local runtimes never do, so local sessions are unchanged.
	InjectedEnv []remoteenv.Var
}

// ProvisionResult is what a Runtime hands back: the in-process Backend that
// drives the session plus, for a runtime that runs the agent in a remote
// sandbox, the authed endpoint the daemon's remoteAgentServer (PR2) dials.
type ProvisionResult struct {
	// Backend is the in-process Backend an Instance is built with. Always set
	// on success.
	Backend Backend
	// Endpoint is the authed `af agent-server` URL + token a sandbox runtime
	// exposes (#1592 Phase 4). nil only for the local in-process runtime; the
	// docker/ssh/hook runtimes fill this in. NewInstance threads a non-nil endpoint
	// into the instance's remote agent-server client. The runtime-contract test
	// exercises the non-nil path via a fake runtime.
	Endpoint *AgentServerEndpoint
	// Teardown reaps the sandbox this Runtime provisioned — `docker rm -f` the
	// container (PR4), close the ssh tunnel + remove the remote dir (PR5), or run
	// the hook's delete_cmd (PR7). nil for the in-process local runtime. NewInstance
	// stashes it on the instance so the agent-server Kill path runs it AFTER tearing
	// the remote workspace down over REST, and NewInstance runs it if wiring the
	// remote client fails, so a provisioned sandbox never leaks. Repeated calls are
	// serialized by the runtime; docker/SSH latch answered outcomes and leave
	// unknown outcomes retryable, while hook runs its idempotent delete once.
	Teardown func() error
	// Branch is the branch the runtime actually put the agent-server on: set only
	// by a runtime that handed ProvisionSpec.Branch to it (docker, sandbox/ssh),
	// and left empty by one that did not (hook), so the Instance never records a
	// name nothing used (#5971).
	Branch string

	// CallbackUnavailable carries the reason no callback credential was
	// delivered to this sandbox (#5571 W3.1): the mint refused, or the grant
	// died while provisioning. A non-empty value means the runtime deliberately
	// still provisioned — a callback-less session is more useful than none —
	// but the reason must reach the instance's durable record so every surface
	// can render it rather than leaving the agent to discover af silently
	// fails. Empty when a credential was delivered (or the kind injects none).
	CallbackUnavailable string
	// AgentConfigSkipped carries one "agent:file: <reason>" entry per declared
	// sandbox_agent_config file the runtime could not place in the session's
	// account scope (#6337, #5571 W7.7): missing, unreadable, non-regular,
	// unparsable, or over agentConfigMaxFileBytes. Like CallbackUnavailable the
	// provision deliberately still succeeded — a session missing personalization
	// is more useful than none — but the row must name the skip on every
	// surface rather than only in a daemon log the user never reads. Empty when
	// every declared file landed (or none applied).
	AgentConfigSkipped []string
	// SetupHookFailed records why a session's daemon-side setup_commands hook
	// failed (#6667): which entry, the exit status or timeout, and the retained
	// full-output log. Like CallbackUnavailable the provisioning deliberately
	// still succeeded — a session whose setup script failed may be partially
	// prepared but is still usable, and the row must say so on every surface.
	// The in-sandbox overlay half reports its own failures through the launch
	// response and joins this note on the instance.
	SetupHookFailed string
	// ContinuedOriginBranch is set by a runtime whose post-clone step made the
	// session branch from an existing origin/<branch> with unmerged work
	// (#5571 W8.7), so the row can say the session continues it.
	ContinuedOriginBranch bool
	// RemoteEnv is the name+source projection of the operator env variables
	// this provision injected (#8236) — which names af resolved and whether
	// each came from the daemon environment or the env file, never a value.
	// Persisted and refreshed by every reprovision like AgentConfigSkipped.
	RemoteEnv []remoteenv.Entry
}

// Runtime is the provision-and-expose seam (#1592 Phase 4 PR3): given a session
// spec it establishes the workspace/sandbox and exposes an agent-server in it,
// returning the wiring a new Instance needs. It is the extensibility point the
// docker, SSH, and hook runtimes plug into — the registry below maps a `backend`
// value to a Runtime, and session creation resolves one from config.
//
// The local runtime exposes an in-process endpoint (Endpoint nil) and uses the
// local AgentServer over tmux. Every off-box runtime provisions a workspace,
// starts an `af agent-server`, and exposes its authed http:// URL; the session
// then drives it through the remoteAgentServer client. All satisfy this one
// interface, so the create flow does not branch on locality.
type Runtime interface {
	// Provision establishes the session's execution environment and returns the
	// backend (+ optional remote endpoint) the instance is built with.
	Provision(spec ProvisionSpec) (ProvisionResult, error)
}

// runtimeRegistry maps a BackendKind to the constructor for its Runtime. It is
// the single source of truth for "which runtimes exist"; ResolveRuntime looks a
// kind up here. Keeping it a map (not a switch) also gives tests one seam for
// substituting a runtime without changing production dispatch.
var runtimeRegistry = map[BackendKind]func() Runtime{
	BackendLocal:   func() Runtime { return localRuntime{} },
	BackendHook:    func() Runtime { return hookRuntime{} },
	BackendDocker:  func() Runtime { return dockerRuntime{} },
	BackendSSH:     func() Runtime { return sshRuntime{} },
	BackendSandbox: func() Runtime { return sandboxRuntime{} },
}

// backendProvisionsOffBox declares, per registered kind, whether the runtime
// establishes the workspace somewhere other than the local filesystem.
//
// It is a DECLARATION beside the registry rather than a condition rewritten at
// each call site. #2778 was exactly that hazard in another form — a guard that
// enumerated the paths it knew about and silently missed one — and a hand-written
// `kind == BackendDocker || kind == BackendSSH || kind == BackendHook` is the
// same enumeration waiting for the next backend to be added.
//
// TestEveryRegisteredRuntimeDeclaresOffBox fails if a kind is registered without
// an entry here, so the next backend cannot be added without answering this. That
// test is the mechanism; this comment is not.
var backendProvisionsOffBox = map[BackendKind]bool{
	BackendLocal:   false,
	BackendDocker:  true,
	BackendSSH:     true,
	BackendSandbox: true,
	BackendHook:    true,
}

// ProvisionsOffBox reports whether kind runs the session's workspace off the
// local filesystem. It is what decides whether a create resolves the repo's
// origin URL for the runtime to clone from: an off-box runtime clones from the
// durable store, a local one uses the worktree in place.
//
// An unregistered kind reports false, which is the conservative answer —
// ParseBackendKind rejects those before they reach a runtime.
func (k BackendKind) ProvisionsOffBox() bool { return backendProvisionsOffBox[k] }

// AccountWriteBackRationale is the single operator-facing reason sandbox and
// hook cannot safely honour a writable credential account. It states only
// the guarantee af lacks, without asserting where a hook runs or which
// mechanism could supply that guarantee. ssh no longer takes this rationale:
// a host in the global host list carries the account through the synced
// scope (W7.4), and an unlisted ssh target is refused by
// listedHostAccountReason instead.
const AccountWriteBackRationale = "An account is a writable agent home, so the agent writes refreshed " +
	"authentication back into it. For sandbox and hook, af cannot establish that those writes come " +
	"back, so a rotated token can be lost. If your provider rotates refresh tokens, losing it also " +
	"invalidates the copy on this machine — so a feature meant to NARROW where an identity is used could " +
	"break it."

// CarriesAccount reports whether this kind's provisioner will SAFELY HONOUR a
// registered credential account — including the agent's persistent WRITES back
// into it — on the machine that runs the agent (#3082, #3103).
//
// Deliberately not "can place". #3103 established that ssh can physically place
// an account and still answers FALSE here, so callers depend on the stronger
// predicate; leaving the contract phrased as placement would invite a future
// backend author to answer true for a copy-only mechanism, which is precisely the
// unsafe behaviour that decision rejects.
//
// THIS IS A CLAIM ABOUT A PROVEN MECHANISM, NOT A CAPABILITY, and the difference
// decides what a per-KIND answer may say (#3103).
//
// Only docker, because only docker has one: an account is an agent HOME
// directory, the docker runtime already bind-mounts host paths into the
// container, and a MOUNT is shared with the host — so the agent's writes,
// including a refreshed token, land in the operator's real registry rather than
// in a copy that teardown deletes.
//
// ssh, sandbox and hook answer false for CarriesAccount — NOT because a copy
// is the only thing they could ever do. hook's launch_cmd may provision
// anything and only has to hand back an agent-server endpoint, so it could use
// shared storage or even run on the daemon host; a mount-like transport for ssh
// or sandbox would qualify too. What is missing is the guarantee, not the
// possibility (#3103 review). ssh's kind-level false stands beside the listed
// host licence: a host the operator listed carries the account through the
// synced scope the per-target accountCarried check admits, which is why ssh's
// unlisted-target refusal names listedHostAccountReason rather than
// AccountWriteBackRationale.
//
// Nor is this "every off-box kind": docker is off-box (backendProvisionsOffBox)
// and answers TRUE, so off-box is the wrong axis to reason on here.
//
// Placement is not the axis either — sandboxProvisioner.provision creates the
// session dir and streams af's binary into it, and the provision-hook path reuses
// that provisioner. See offBoxAccountRefusal.
//
// Because a kind that answers FALSE promises nothing, a per-KIND answer is safe
// here even for hook, whose modes differ from one another — the objection to a
// blanket per-kind answer only bites for a kind claiming TRUE, where the kind
// would have to determine the machine's shape in order to be making a promise it
// can keep.
//
// Local is deliberately NOT listed: it needs no placing, applies the account
// through the exec shim, and is handled by its own branch. A kind that answers
// true here is promising it will honour ProvisionSpec.Account.
func (k BackendKind) CarriesAccount() bool {
	return k == BackendDocker
}

// InjectsSandboxCallback reports whether this kind's provisioner actually
// delivers the #2999 callback credential into the workspace.
//
// Narrower than ProvisionsOffBox on purpose (#3012 review). Only the ssh and
// sandbox provisioners call writeCallbackEnv; docker does not read the spec
// fields at all. Minting for it would have been strictly harmful — the create
// would newly fail whenever require_token was off, and buy the agent nothing
// when it succeeded, because nothing carries the credential in. A capability
// nobody delivers must not impose its precondition.
//
// The hook kind is the conditional case: only its provision_cmd form shares
// the provisioner that injects, and whether a given create runs that form
// depends on the repo's remote_hooks, which a kind-level answer cannot see —
// mintForProvision makes the per-spec check (its hook arm).
func (k BackendKind) InjectsSandboxCallback() bool {
	return k == BackendSSH || k == BackendSandbox
}

// SetRuntimeForTest replaces the Runtime registered for kind with ctor and
// returns a restore function. It is the exported form of the registry swap the
// in-package sandbox tests already do by hand, so tests OUTSIDE this package (the
// daemon's remote limit-resume regression, #1786) can drive the real
// re-provision path — reprovisionRemote resolves the runtime through this
// registry — against a mock sandbox instead of a real docker/ssh host. Mirrors
// the SetBackendFactoryForTest / SetDockerSelfBinaryForTest seam pattern.
func SetRuntimeForTest(kind BackendKind, ctor func() Runtime) func() {
	prev, had := runtimeRegistry[kind]
	runtimeRegistry[kind] = ctor
	return func() {
		if had {
			runtimeRegistry[kind] = prev
			return
		}
		delete(runtimeRegistry, kind)
	}
}

// ResolveRuntime returns the Runtime registered for kind, or an error naming the
// unknown backend. Every registered kind is constructible.
func ResolveRuntime(kind BackendKind) (Runtime, error) {
	ctor, ok := runtimeRegistry[kind]
	if !ok {
		return nil, fmt.Errorf("unknown backend %q", kind)
	}
	return ctor(), nil
}

// localRuntime is the default in-process runtime: a git worktree + tmux agent on
// the daemon's own box. Its Provision is a bare LocalBackend with no remote
// endpoint — exactly what the pre-Phase-4 default factory returned for a
// non-remote session, so the local session contract stays unchanged.
type localRuntime struct{}

func (localRuntime) Provision(ProvisionSpec) (ProvisionResult, error) {
	return ProvisionResult{Backend: &LocalBackend{}}, nil
}

// hookRuntime provisions a session on user-provided infrastructure (#1592 Phase 4
// PR7 — the bring-your-own-provisioner escape hatch). Its Provision lives in
// backend_hook_backend.go: run the repo's launch_cmd, which clones the workspace
// and starts an `af agent-server` on the user's infra, parse the authed http://
// URL it echoes, and expose it — the SAME provision-and-expose contract as
// docker/ssh. The type is declared there. Its old terminal/attach contract is
// deleted (clean-break).

// dockerRuntime provisions a real container sandbox (#1592 Phase 4 PR4). Its
// Provision lives in backend_docker.go: run a container from the configured
// docker.image, clone the repo inside it, docker cp the `af` binary in, start an
// `af agent-server` on a published port, and expose its authed http:// URL. The
// type is declared there.

// sshRuntime provisions a real remote-machine sandbox (#1592 Phase 4 PR5). Its
// Provision lives in backend_ssh.go: dial the configured ssh.host, clone the repo
// into a per-session dir, stream the `af` binary onto the remote, start an `af
// agent-server` bound to remote loopback, and expose its authed http:// URL through
// an ssh local-forward tunnel. The type is declared there.

// resolveRepoConfig loads the resolved config for the repo containing absPath.
// Shared by the runtime resolver (to read the `backend` key) and off-box runtimes
// (to read their docker, SSH, or hook settings).
func resolveRepoConfig(absPath string) (*config.ResolvedConfig, error) {
	repo, err := config.RepoFromPath(absPath)
	if err != nil {
		return nil, err
	}
	return config.ResolveConfigForRepo(repo)
}
