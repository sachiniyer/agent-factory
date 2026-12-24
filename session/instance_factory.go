package session

import (
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/hostlayout"
	"github.com/sachiniyer/agent-factory/internal/remoteenv"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/git"
)

// Options for creating a new instance
type InstanceOptions struct {
	// ID, when set, is the stable identity already announced for this instance.
	// The daemon uses it to keep an OpCreating projection and the completed
	// instance on one identity across slow provisioning. Empty mints a new id,
	// which remains the normal path for every direct constructor call.
	ID string
	// CreatedAt, when set, is the creation time already announced with ID. The
	// daemon supplies both together so a pending row does not jump in rail order
	// when provisioning completes. Zero uses the current time.
	CreatedAt time.Time
	// Title is the title of the instance.
	Title string
	// TaskID marks the session as spawned by a task's delivery (#1892). Empty for
	// a user-created session. It is what lets the daemon count a task's in-flight
	// sessions for the watch-task concurrency limit without guessing from titles.
	TaskID string
	// TaskTargetSession marks a session created as a task's reusable
	// target_session (#7880), not a per-fire spawn the task may reap via
	// on_complete. Set only by the targeted auto-create path; the create-per-run
	// spawn leaves it false so its finished run is reaped as before.
	TaskTargetSession bool
	// BacklogItem marks the session as started for a backlog item of the removed
	// Backlog feature (#6662). Nothing sets it; it exists only so records from
	// that feature keep loading.
	BacklogItem int
	// CreatedBySandbox is the session whose sandbox credential asked for this
	// create (#5571 W7.8): set by the daemon from that credential, never a field.
	CreatedBySandbox string
	// CreatorAccountEligible is the daemon's verdict on that creator's account
	// eligibility at create time (#8272 credential review): stamped on every
	// sandbox hook create, whatever the licence read then, so a lane
	// dispatched while hook_credentials.agent was off stays refused if the
	// licence is later turned on.
	CreatorAccountEligible bool
	// CreatorPushEligible is the daemon's verdict on that creator's push
	// eligibility at create time (#8267 review): stamped on every sandbox
	// hook create, whatever the licence read then, so a lane dispatched while
	// push was off stays refused if the licence is later turned on.
	CreatorPushEligible bool
	// ParentID is the stable session id the daemon stamped as this session's
	// parent in the tree (#8235 PR 3): the creating session for a pane create,
	// the task's adder for a task spawn, or the --parent override. Empty for a
	// top-level session.
	ParentID string
	// ReportTo is the concrete mail address this session's completion traffic
	// reports to (#8235 PR 3): the --report-to override, else the parent's
	// title, else "human".
	ReportTo string
	// SandboxCredentials mints and revokes the per-session credential a provisioned
	// sandbox uses to call back into the daemon (#2999, #3068). An INTERFACE rather
	// than a pair of values so it runs only for off-box kinds — session cannot
	// import daemon, and the daemon must not mint (or refuse) for a local create
	// that will never use one — and rather than a bare mint function because the
	// runtime's lifetime drives BOTH halves: a replacement sandbox mints, a reaped
	// runtime revokes. Nil ⇒ no callback, which is every non-daemon caller.
	//
	// Held on the Instance too, so restore and recovery can provision a replacement
	// through the same path as the original create (see sandbox_credentials.go).
	SandboxCredentials SandboxCredentials
	// Path is the path to the workspace.
	Path string
	// RepoIdentityPath is the owning repo's canonical identity path
	// (RepoContext.IdentityPath). The daemon supplies it at create so worktree-
	// less sandbox backends can keep projecting Worktree.RepoPath with the same
	// value the pending row announced — under a bare repository's linked-worktree
	// registration it differs from Path, which is the operational checkout.
	// Empty leaves the projection to its Path fallback.
	RepoIdentityPath string
	// Program is the program to run in the instance (e.g. "claude", "aider --model ollama_chat/gemma3:1b")
	Program string
	// Account scopes the session to a registered credential account (#3051).
	Account string
	// AccountSource says where a NON-REQUESTED Account came from, as a sentence
	// naming the config key, its file, and how to clear it (#3386). Empty when the
	// caller asked for the account.
	//
	// It exists only for the refusals below. `--account work` on a hook-backed repo
	// is answered by "omit --account", which is exactly right for someone who typed
	// it — and useless for someone whose account arrived from a project's
	// `default_accounts`, because there is no flag on their command to omit. The
	// refusal is the same refusal; only the remedy differs, so only the remedy is
	// carried.
	AccountSource string
	// AccountCarried is the listed-host licence decision NewInstance's admission
	// gate resolved ONCE for this create's account, threaded into the backend
	// factory so it reuses the SAME answer instead of re-reading the licence from
	// disk. A second independent read could disagree with the gate's after a
	// concurrent config change, silently dropping the account from the provision
	// (spec.Account zero) while the Instance row still recorded it — running the
	// session on the target's ambient credentials under an account label, the
	// silent wrong-identity outcome the account boundary exists to prevent.
	//
	// Set only by NewInstance: false (the zero value) for a create that names no
	// account, an off-box kind whose target the licence did not carry (the gate
	// refused or dropped it before the factory ran), or a local create (the
	// account is resolved by the in-target shim, not placed by the factory); true
	// for an off-box kind the licence carried (docker by mount, or ssh on a
	// listed host). Test factories injected through SetBackendFactoryForTest /
	// SetProvisionResultFactoryForTest receive it but may ignore it.
	AccountCarried bool
	// AccountHost is the listed host name that same ONE read resolved, threaded
	// with AccountCarried so the provision lands on the host the licence was read
	// for (#7304). The factory hands it to the runtime as both the host to
	// provision on and the host to hold itself to (ProvisionSpec.AccountHost), and
	// NewInstance records it — so the gate, the sync, the provision and the row
	// name one host. Carrying only the boolean left the HOST to be chosen again by
	// the ssh runtime: a default_host that moved from one listed host to another
	// in between kept the licence true while the credentials and the workspace
	// went to the second host and the row recorded the first.
	//
	// Set only by NewInstance. Non-empty exactly when the account is carried by a
	// listed host (ssh); empty for docker (a mount, no host), for a local create
	// and for a create that names no account, whose host pick reaches the runtime
	// as made.
	AccountHost string
	// ProgramResolved marks Program as the final command selected by an outer
	// runtime. It is internal to the sandbox agent-server handoff; ordinary
	// callers pass an agent enum and leave this false.
	ProgramResolved bool
	// ForceRemote forces the instance to use the remote hook backend,
	// even if the repo config would default to local. It is the pre-Phase-4
	// hook selector, equivalent to Backend == BackendHook, and takes precedence
	// over a config-declared backend. Retained for older wire clients; new
	// clients and the TUI use Backend, which takes precedence over this flag.
	ForceRemote bool
	// Backend, when set, selects the session's runtime explicitly (the
	// `--backend` create flag, #1592 Phase 4 PR3), overriding the repo's
	// `backend` config key. Empty means "resolve from config" — which defaults
	// to local, so an unset Backend keeps the local default byte-identical.
	Backend BackendKind
	// IgnoreDefaultBackend resolves as if default_backend were unset (#5571
	// W10.6): task-started creates set it, so a task never moves because the
	// key was added after it.
	IgnoreDefaultBackend bool
	// Host names the listed host (global `hosts`, #5571 W6.3) the session runs on.
	// It selects the ssh runtime: with Backend empty the kind resolves to ssh, and
	// with any other explicit Backend the create is refused. Empty means "no pick"
	// — the default_host applies only where the resolved backend is ssh.
	Host string
	// InPlace attaches the session to the repo's existing working tree at its
	// current branch (`af sessions create --here`) instead of creating a new
	// git worktree+branch. The worktree is marked external so kill/cleanup
	// never removes the user's tree or branch. Local backend only.
	InPlace bool
	// SeedWorktree is the pre-seeded checkout the provisioning daemon adopted
	// as this session's workspace (provision_cmd's "workspace_seed", #5571
	// W11), delivered to the in-sandbox agent-server as --seed-worktree. The
	// worktree handle binds it through NewGitWorktreeSeeded: af's workspace
	// for content, the provisioner's for ownership. Local backend only, and
	// only inside an agent-server the daemon provisioned — the flag never
	// reaches a host-side instance.
	SeedWorktree string
	// BranchPrefix is the resolved snapshot used to name a fresh local
	// worktree's branch. The daemon supplies its frozen startup value because
	// branch_prefix is EffectNextDaemonStart; nil preserves the direct-constructor
	// behavior of resolving the current on-disk value when provisioning begins.
	// A pointer distinguishes an explicitly configured empty prefix from nil.
	BranchPrefix *string
	// BranchName, when set, is the exact branch a fresh local worktree is
	// created on, instead of one derived from BranchPrefix and the title. The
	// in-sandbox agent-server sets it to the name the DAEMON chose (#5571 W2.4).
	BranchName string
	// RemoteAgentServer, when set, points the instance's AgentServer() at a REMOTE
	// `af agent-server` reachable at the endpoint's authed URL (#1592 Phase 4)
	// instead of the local in-process runtime. Validated at NewInstance (a bad URL
	// or a malformed URL fails there). The off-box runtimes (docker, sandbox, ssh,
	// hook) do not use this field — backendFactory hands their endpoint back
	// directly (res.Endpoint); this is the explicit-caller seam.
	RemoteAgentServer *AgentServerEndpoint
	// SessionEnvPassthrough carries durable exact-name grants delegated by an
	// outer agent-server. Ordinary daemon/local callers leave it empty and read
	// the current global session_env_passthrough config on each launch.
	SessionEnvPassthrough []string
	// SessionEnvEmpty carries the credential-mount pins an outer runtime's
	// agent-server flags delivered: names the pane's exec shim re-asserts
	// defined-and-empty immediately before the agent execs, after tmux's
	// default-shell or anything else that could re-set them (#7529 R1).
	SessionEnvEmpty []string
	// ProvisionSessionEnvPassthrough carries a current global-config snapshot to
	// the runtime factory for this create only. It is deliberately not retained
	// on the Instance: a removed global grant must disappear from later respawns,
	// handoffs, archive restores, and config-agent launches without a restart.
	ProvisionSessionEnvPassthrough []string
	// CallbackUnavailable declares that no daemon callback was delivered to the
	// process building this instance. It is set by the in-sandbox agent-server
	// (daemon/agentserver_headless.go), which learns the fact from the absence
	// of AF_DAEMON_URL/AF_DAEMON_TOKEN in its environment — its Instance has no
	// mint error to quote, so it records the generic undelivered reason. The
	// daemon-side create path instead learns the reason from the mint itself
	// and arrives through ProvisionResult.CallbackUnavailable.
	CallbackUnavailable bool
	// HostedRemotely declares this instance runs inside a sandbox the daemon
	// treats as a remote workspace (set by the in-sandbox agent-server), so its
	// guidance reflects the remote runtime's tab admission rather than the local
	// capabilities it happens to execute on (#5571 W3.3).
	HostedRemotely bool
	// BeforeWorktreeCreate, when set, runs with the exact worktree path this
	// launch is about to create, invoked immediately before the local backend's
	// `git worktree add`. The daemon uses it to durably bind a task fire's
	// intended worktree into its fire marker before the worktree can exist
	// (#6259), so a crash between creation and record commit leaves a provable
	// leftover. It fires only for a worktree the create actually provisions —
	// an in-place session's external tree is attached, never created, so the
	// hook does not run for it. Nil for every ordinary create.
	BeforeWorktreeCreate func(worktreePath string)
	// AdvertisedFeatures is the /v1/health feature list the hosting
	// agent-server advertises to the daemon. A hosted instance renders its
	// guidance from what is advertised, not from a static per-backend floor
	// (#5878): the daemon admits shell and process tabs only for a sandbox that
	// advertises "tab-api".
	AdvertisedFeatures []string
}

// backendFactory provisions the already-resolved runtime for a new Instance,
// returning the in-process Backend plus (for a sandboxed runtime) the authed
// remote endpoint and the sandbox-reap teardown. It is a package-level variable
// (not a hard-coded branch) so tests can inject a FakeBackend through
// SetBackendFactoryForTest without touching production code paths. NewInstance
// passes the same resolved kind its pre-provision gates inspected, so config
// cannot produce a different answer between the guard and provisioning.
var backendFactory = defaultBackendFactoryForKind

func defaultBackendFactoryForKind(opts InstanceOptions, absPath string, kind BackendKind) (ProvisionResult, error) {
	rt, err := ResolveRuntime(kind)
	if err != nil {
		return ProvisionResult{}, err
	}
	provisionSessionEnv, err := sessionenv.NormalizeExtraNames(append(
		append([]string(nil), opts.SessionEnvPassthrough...),
		opts.ProvisionSessionEnvPassthrough...,
	))
	if err != nil {
		return ProvisionResult{}, fmt.Errorf("invalid provisioning session environment pass-through: %w", err)
	}
	spec := ProvisionSpec{
		RepoRoot:              absPath,
		Title:                 opts.Title,
		Program:               opts.Program,
		Host:                  opts.Host,
		SessionEnvPassthrough: provisionSessionEnv,
		OperatorCreated:       opts.CreatedBySandbox == "",
		// The creator verdict rides the spec the workspace spec copies, so the
		// send licence (hookAccountSendLicence) can hold a stamped-ineligible
		// lane's account off the machine whatever the licence reads then.
		CreatorAccountEligible: opts.CreatorAccountEligible,
	}
	// An off-box runtime clones the workspace from the repo's origin (epic
	// decision 4: GitHub is the durable store); resolve it only for those kinds so
	// a local create never pays for an extra git subprocess. Best-effort — a repo
	// with no origin yields "", and each runtime surfaces the actionable
	// "no origin remote" error at create (the hook runtime hands the URL to
	// launch_cmd, which does the clone on the user's infra).
	if kind.ProvisionsOffBox() {
		spec.CloneURL = originRemoteURL(absPath)
		spec.GitUserName, spec.GitUserEmail = operatorGitIdentity(absPath)
		spec.Branch = daemonBranchForTitle(opts)
		policy, perr := agentPolicyFor(absPath, opts.BranchPrefix)
		if perr != nil {
			return ProvisionResult{}, perr
		}
		spec.AgentPolicy = policy
	}
	// Mint through the SHARED helper, which the replacement path uses too, so the
	// two cannot diverge on which kinds get a credential or on what a refusal
	// means. Scoped to off-box kinds inside it: minting unconditionally would make
	// every local create fail whenever require_token is off, turning a sandbox-only
	// refusal into a total outage.
	// Resolve the account to its DIRECTORY here, on the host, for a kind that can
	// place it (#3082). The local path never needs this — its shim resolves the name
	// inside the target process against that process's own AF home — but a
	// provisioned machine has no registry to resolve against, so the host must
	// resolve it and the provisioner must place it.
	//
	// Resolving here rather than in the provisioner is deliberate: Selected is what
	// enforces the registry's guarantees (the account exists, and no ancestor of its
	// path is a symlink out of the registry), and those must be checked on THIS
	// machine, where the registry lives, before a path derived from them is handed
	// to a runtime that will mount it.
	//
	// Only a create that NAMES an account asks the licence question at all. An
	// accountless create under an unresolvable config must reach the runtime,
	// whose own answer (the backend's config failure) is the one to report, not
	// an account error about an account nobody asked for.
	//
	// The licence itself was resolved ONCE by NewInstance's admission gate
	// (accountCarriedHost) and threaded in through opts.AccountCarried; the
	// factory MUST NOT re-derive it here. A second independent read of the same
	// licence could disagree with the gate's after a concurrent config change,
	// and the factory's old branch left spec.Account zero in the "not carried"
	// case with no error — so the gate admitted the account while the factory
	// silently dropped it, provisioning on ambient credentials while the
	// Instance row recorded the account. The gate now refuses or drops an
	// uncarried account BEFORE the factory runs, so an account that reaches the
	// factory is carried; reaching here for an off-box kind with an account the
	// licence did not carry means the gate's threaded decision was not honoured,
	// and failing closed (mirroring reprovisionRemote's "under account X or not
	// at all") keeps the session off ambient credentials rather than silently
	// mislabelling it. A local create leaves AccountCarried false: its shim
	// resolves the account in the target process, so the factory places nothing.
	if strings.TrimSpace(opts.Account) != "" {
		if !opts.AccountCarried {
			if kind.ProvisionsOffBox() {
				return ProvisionResult{}, fmt.Errorf(
					"account %q cannot be provisioned on the %s backend: it reached the backend factory without a listed-host licence. %s",
					opts.Account, kind, accountInvariantBug)
			}
		} else {
			account, aerr := resolveAccountForProvision(absPath, opts.Program, opts.Account)
			if aerr != nil {
				return ProvisionResult{}, aerr
			}
			spec.Account = account
			// The HOST is part of the licence, not just the yes/no (#7304): hand
			// the runtime the host the gate resolved, as an explicit pick, so it
			// provisions there rather than choosing again from a config that may
			// have changed since. An ssh account with no licensed host cannot
			// have come from the gate; refuse it for the same reason as above.
			if kind == BackendSSH {
				if opts.AccountHost == "" {
					return ProvisionResult{}, fmt.Errorf(
						"account %q cannot be provisioned on the %s backend: its listed-host licence named no host to send it to. %s",
						opts.Account, kind, accountInvariantBug)
				}
			}
			pinAccountHost(&spec, kind, opts.AccountHost)
		}
	}
	cred := mintForProvision(&spec, kind, opts.SandboxCredentials)
	res, err := rt.Provision(spec)
	if err != nil {
		// A minted credential must not outlive a sandbox that never came up —
		// the same fail-closed rule the replacement path's replacementLive defer
		// enforces for the identical exit (#5571 W3.1).
		if cred.Granted() && opts.SandboxCredentials != nil {
			opts.SandboxCredentials.Revoke()
		}
		return res, withAccountHostContext(err, createAccountHostContext)
	}
	// res.Branch is whatever the runtime reports it ran on: a hook launch_cmd is
	// never handed the daemon's name, so recording it here would display (and
	// later restore) a branch that was never used (#5971).

	// A refused or absent credential did not stop provisioning — it must stop
	// being silent instead. The reason rides the result onto the instance's
	// durable record so every surface can say "af callback unavailable: …"
	// instead of leaving the agent to discover af commands all fail (#5571 W3.1).
	// A runtime may already have set the reason — the mid-provision loss the
	// provisioner detects just before committing the env is more precise than
	// the mint's, so it wins.
	if res.CallbackUnavailable == "" {
		res.CallbackUnavailable = cred.UnavailableReason
	}
	// Revalidate now that the sandbox exists: provisioning is the long window, and
	// a listener move or an auth change inside it leaves the sandbox holding a
	// credential that was revoked while it was being written in.
	//
	// A failure here DEGRADES the same way a refused mint does — the sandbox is
	// provisioned, runnable and owned, just callback-less, so reaping it would
	// destroy a session that is merely missing one capability (#5571 W3.1). The
	// dead grant is revoked for tidiness (the invalidation sweep already voided
	// it), and the reason replaces the earlier one: "the credential died
	// mid-provision" is more specific than a bare absence.
	if rerr := revalidateAfterProvision(cred); rerr != nil {
		if opts.SandboxCredentials != nil {
			opts.SandboxCredentials.Revoke()
		}
		res.CallbackUnavailable = rerr.Error()
	}

	// The setup hook runs here — after provisioning has established the
	// session's ssh route, agent-server and auth, before the caller launches
	// the agent and before the worktree's post_worktree_commands (#6667). Its
	// failure is non-blocking by design; the note rides the result onto the
	// session row the same way CallbackUnavailable does.
	//
	// It runs ONLY for the daemon's real create. SandboxCredentials is the
	// existing discriminator — "nil ⇒ every non-daemon caller" — so the TUI's
	// throwaway naming placeholder, direct NewInstance callers in tests, and
	// the in-sandbox agent-server (HostedRemotely, whose hook is the daemon's
	// business and would otherwise run a second time inside the sandbox with
	// the wrong environment) all skip it.
	if opts.SandboxCredentials != nil && !opts.HostedRemotely {
		res.SetupHookFailed = runSessionSetupHook(opts, absPath, kind, res.Backend, false)
	}
	return res, nil
}

// daemonBranchForTitle names the branch an off-box session works on, from the
// daemon's frozen branch_prefix snapshot — the same derivation the local runtime
// uses — so the sandbox's worktree does not re-derive it from the host's own
// config (#5571 W2.4).
func daemonBranchForTitle(opts InstanceOptions) string {
	prefix := ""
	if opts.BranchPrefix != nil {
		prefix = *opts.BranchPrefix
	} else if cfg, err := config.LoadConfig(); err == nil {
		prefix = cfg.BranchPrefix
	}
	return git.BranchForTitle(prefix, opts.Title)
}

// reapUnusableSandbox tears down a sandbox that was provisioned but must not be
// used, and settles the ONE question every such failure exit has to answer: is
// the sandbox confirmed gone, or might it still be running?
//
// THE rule, in one place instead of once per branch: an UNKNOWN teardown outcome
// must never drop the only handle on a sandbox that may still be running. That
// is the same fail-closed posture TeardownStateUnknown already buys everywhere
// else — a record that cannot be proved dead is the last pointer to it.
//
// Where the handle GOES is the caller's business, and the only thing that
// differs between the create and the replacement paths: retain installs it, and
// nil means the caller has nowhere to put one. The classification is NOT the
// caller's business, because a branch that re-derives it drifts — #3475 is
// exactly that drift, two adjacent exits in reprovisionRemote answering this
// condition differently.
//
// A KNOWN teardown error still means the runtime is gone, per the runtimes'
// best-effort contract, so it is logged and the cause is returned alone.
func reapUnusableSandbox(title string, res ProvisionResult, cause error, retain func(ProvisionResult)) error {
	if res.Teardown == nil {
		return cause
	}
	terr := res.Teardown()
	if terr == nil {
		return cause
	}
	if TeardownStateUnknown(terr) {
		if retain != nil {
			retain(res)
		}
		return fmt.Errorf("%w; and the sandbox provisioned for it could not be confirmed torn down, so it may still be running: %w", cause, terr)
	}
	log.WarningLog.Printf("session %q: discarded sandbox teardown reported a completed error: %v", title, terr)
	return cause
}

// resolveBackendKind decides which runtime a new session uses, in precedence
// order: a listed --host or an explicit --backend flag (opts.Backend) wins;
// then the legacy ForceRemote hook selector; then the repo's checked-in
// `backend` key when the file sets it; then default_backend (personal project
// over global, #5571 W10.6); otherwise local. See configuredBackendChoice.
//
// On the DEFAULT (no explicit selection) path a path that is not a git repo, or
// a repo with no in-repo config or no `backend` key, resolves to local. A repo
// whose config exists but cannot be resolved FAILS the create with that error
// (#5801): the backend is undeterminable, and guessing local would run the agent
// somewhere other than the isolation the repo chose.
func resolveBackendKind(opts InstanceOptions, absPath string) (BackendKind, error) {
	choice, err := ResolveBackendChoice(opts, absPath)
	return choice.Kind, err
}

// ResolveBackendChoice is resolveBackendKind with its reason, for the surfaces
// that show which backend a new session will get and why.
func ResolveBackendChoice(opts InstanceOptions, absPath string) (BackendChoice, error) {
	if opts.Host != "" {
		// A host pick is an ssh placement. An explicit backend that is not ssh
		// contradicts it; refuse rather than guess which was meant.
		if opts.Backend != "" && opts.Backend != BackendSSH {
			return BackendChoice{}, fmt.Errorf("--host %q places a session on a listed host over ssh, which contradicts --backend %s; drop one of them", opts.Host, opts.Backend)
		}
		return BackendChoice{Kind: BackendSSH, Source: "--host " + opts.Host}, nil
	}
	if opts.Backend != "" {
		kind, err := ParseBackendKind(string(opts.Backend))
		return BackendChoice{Kind: kind, Source: "requested"}, err
	}
	if opts.ForceRemote {
		return BackendChoice{Kind: BackendHook, Source: "requested"}, nil
	}
	// The create path's first launch-class resolve, so it shares the launch's
	// absent/unknown split (resolveProjectConfig) and its retry budget:
	//   - Not a git repo: there is no in-repo config to read, so local as ever.
	//   - A repo whose config EXISTS but cannot be resolved (a TOML syntax error
	//     anywhere in it, an invalid value) has an undeterminable backend.
	//     Falling back to local would run an agent the repo isolated
	//     (docker/ssh) on the daemon host with no error, so refuse with the
	//     config error (#5801).
	//   - A config that could not be READ — the probe went unanswered, most
	//     often on a loaded machine — is the same refusal for the same reason,
	//     but its remedy is to retry, not to fix a config that is fine (#7077).
	cfg, err := resolveProjectConfig(absPath, runtimeProjectConfig())
	if err != nil {
		if isProjectConfigUnknown(err) {
			return BackendChoice{}, fmt.Errorf("cannot determine the backend for %s, and creating the session on the local machine instead could bypass the isolation the repo asks for: %w", absPath, err)
		}
		return BackendChoice{}, fmt.Errorf("cannot determine the backend for %s: its configuration could not be resolved, and creating the session on the local machine instead could bypass the isolation the repo asks for — fix the config and retry: %w", absPath, err)
	}
	if cfg == nil {
		return BackendChoice{Kind: BackendLocal, Source: BuiltinBackendSource}, nil
	}
	return configuredBackendChoice(cfg, opts.IgnoreDefaultBackend)
}

// ErrInPlaceRemoteBackend marks the refusal of an in-place create whose session
// would not run on this machine. An in-place session attaches the agent to the
// repo's OWN working tree; a docker/ssh/hook session works in a sandbox clone
// and has no local worktree at all, so the two requests cannot both be honored.
//
// A sentinel rather than a bare message because the surfaces that offer in-place
// (the CLI's --here, the daemon's create RPC) need to tell this
// refusal apart from the provisioning-config errors it used to hide behind.
var ErrInPlaceRemoteBackend = errors.New("an in-place session cannot run on a non-local backend")

// InPlaceBackendConflict reports the in-place/remote contradiction for a create
// with these options against absPath, or nil when there is none. NewInstance
// enforces it, so an ordinary caller never needs this.
//
// It is exported for callers that MUTATE state before reaching NewInstance. The
// daemon's reserveCreate is the one that matters: for an explicit title held
// only by an archived session it renames that session — relocating its worktree
// and rewriting its durable record — and only later builds the instance. A
// refusal raised at NewInstance would therefore land after an irreversible
// rename done for a create that could never have succeeded, which is exactly the
// state reserveCreate promises never to leave behind (#2127, #2415). Asking the
// same question ahead of the mutation is what keeps that promise, and asking it
// through THIS function is what keeps the two answers from drifting.
//
// Judged on the RESOLVED kind, not on opts.Backend (#2778). An empty
// opts.Backend does not mean local — it means "resolve from the repo's `backend`
// key" — so a flag-only test waves a repo-configured docker/ssh/hook create
// straight through with InPlace still set. In a half-configured repo that
// surfaces as a provisioning-config error naming nothing about in-place; in a
// fully configured one it SUCCEEDS, and the session's record claims the user's
// working tree while its agent runs in a sandbox clone that cannot see it.
//
// Resolving here mirrors LocalPrereqsRequired (#2592) for the same reason: a
// check that reimplements the backend precedence rules drifts from them.
//
// A kind that will not RESOLVE yields nil. That is not a local create and not a
// remote one — it is an unusable `backend` value, and the runtime factory
// reports it in one place. Converting it into an in-place refusal would name the
// wrong problem.
func InPlaceBackendConflict(opts InstanceOptions, absPath string) error {
	if !opts.InPlace {
		return nil
	}
	choice, err := ResolveBackendChoice(opts, absPath)
	if err != nil || choice.Kind == BackendLocal {
		return nil
	}
	return inPlaceBackendConflict(choice, opts)
}

// inPlaceBackendConflict builds that refusal, naming both the resolved backend
// and WHERE it was selected. The source matters for the case #2778 is about: a
// user who passed no backend flag at all has nothing to correlate the error
// with unless it points at the repo's `backend` key.
func inPlaceBackendConflict(choice BackendChoice, opts InstanceOptions) error {
	kind := choice.Kind
	source := choice.Source
	switch {
	case opts.Backend != "":
		source = "the requested backend"
	case opts.ForceRemote:
		source = "the remote-session request"
	}
	return fmt.Errorf("%w: %s selected the %s backend, which runs the agent in a sandbox clone with no access to this repo's working tree — create the session on the local backend, or drop the in-place request",
		ErrInPlaceRemoteBackend, source, kind)
}

// BackendKindFor reports which runtime a create with these options against
// absPath will use, WITHOUT creating anything. It is the same decision (and the
// same precedence) NewInstance makes internally.
//
// The daemon needs this before it provisions: remote hook names are a global
// namespace (the slug reaches launch_cmd/delete_cmd verbatim), so the hook-name
// checks must run for every create that will end up on the hook backend — not
// just the legacy ForceRemote selector. `--backend hook` and a repo's
// `backend = "hook"` config both reach BackendHook with ForceRemote false, and
// gating on ForceRemote alone let those creates skip the check entirely.
func BackendKindFor(opts InstanceOptions, absPath string) (BackendKind, error) {
	return resolveBackendKind(opts, absPath)
}

// LocalPrereqsRequired reports whether a create with these options against
// absPath will run its agent on THIS machine — the only case where the local
// prerequisites (tmux, the agent binary on PATH) decide whether the create can
// succeed. A docker/ssh/hook create runs tmux and the agent inside the sandbox,
// so checking the client's PATH for them refuses a session that would have
// worked (#2592).
//
// It is the ONE predicate behind that gate: the CLI's `sessions create` and
// `send-prompt --create` and the TUI's naming form all ask this rather than
// each deciding for itself which backends are local. That matters because the
// selection has precedence rules (explicit --backend, then ForceRemote, then
// the repo's `backend` key) and a surface that reimplements them drifts —
// gating on the explicit flag alone silently misses the repo-config case, which
// is the shape #2592 arrived in.
//
// The answer is THREE-valued, which is why it returns an error rather than a
// bare bool. A backend value that names nothing resolvable is neither a local
// create nor a sandbox one: the question has no answer, and neither default is
// honest. Reporting it as "local" makes the user hear about missing tmux when
// their `backend` key is the problem; reporting it as "sandbox" skips a check
// that should have run. Callers surface the error.
//
// It answers from the backend KIND rather than a provisioned backend's
// Capabilities on purpose: Capabilities is per-instance, so reading it means
// having provisioned a runtime — the exact thing a pre-create gate must not do
// (#2599).
func LocalPrereqsRequired(opts InstanceOptions, absPath string) (bool, error) {
	kind, err := BackendKindFor(opts, absPath)
	if err != nil {
		return false, err
	}
	return kind == BackendLocal, nil
}

// SetBackendFactoryForTest replaces the backend factory with f and returns a
// restore function. Intended for use in tests that need to swap in a
// FakeBackend so NewInstance-driven creation flows stay on the hot path. f
// returns just the Backend — the common case for a local FakeBackend — and is
// adapted to the internal ProvisionResult factory here, so a test that only
// wants to inject a backend needs no knowledge of the endpoint/teardown seam.
func SetBackendFactoryForTest(f func(opts InstanceOptions, absPath string) (Backend, error)) func() {
	prev := backendFactory
	backendFactory = func(opts InstanceOptions, absPath string, _ BackendKind) (ProvisionResult, error) {
		b, err := f(opts, absPath)
		if err != nil {
			return ProvisionResult{}, err
		}
		return ProvisionResult{Backend: b}, nil
	}
	return func() { backendFactory = prev }
}

// newSessionID mints a random RFC-4122 v4 UUID for an instance's stable identity
// (#1195). It is a package var so tests can inject deterministic IDs. crypto/rand
// is the entropy source; on the (near-impossible) read failure it falls back to a
// timestamp-derived value so session creation never blocks on entropy — still
// unique per call in practice, and the reconcile's title+CreatedAt fallback covers
// any theoretical collision.
var newSessionID = func() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("ts-%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// NewInstanceID reserves the same stable identity NewInstance would mint. The
// daemon calls it before a potentially slow backend factory so it can publish an
// authoritative OpCreating projection whose id the finished Instance inherits.
func NewInstanceID() string {
	return newSessionID()
}

func NewInstance(opts InstanceOptions) (*Instance, error) {
	// An instance's project path is host layout from the moment it exists.
	hostlayout.Default.Note(opts.Path)
	t := opts.CreatedAt
	if t.IsZero() {
		t = time.Now()
	}
	id := opts.ID
	if id == "" {
		id = NewInstanceID()
	}

	// Convert path to absolute
	absPath, err := filepath.Abs(opts.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to get absolute path: %w", err)
	}

	// Normalize the account name once, before any gate reads it. A
	// whitespace-only value is trimmed to "" (ambient identity) and a non-empty
	// value that cannot be a registered account name is refused — so the
	// recorded Account is always a valid name or empty, never a raw whitespace
	// string the gates treated as absent while the record treated as present.
	// Mirrors the Program normalization (#5123).
	normalizedAccount, accountNameErr := validateAccountName(opts.Account)
	if accountNameErr != nil {
		return nil, accountNameErr
	}
	opts.Account = normalizedAccount

	// Resolve once, before any gate that depends on the effective backend. Keep a
	// resolution error until the point where backendFactory used to report it so
	// invalid config retains its established error precedence.
	choice, resolveBackendErr := ResolveBackendChoice(opts, absPath)
	kind := choice.Kind
	if resolveBackendErr == nil && opts.InPlace && kind != BackendLocal {
		return nil, inPlaceBackendConflict(choice, opts)
	}
	normalizedSessionEnv, err := sessionenv.NormalizeExtraNames(opts.SessionEnvPassthrough)
	if err != nil {
		return nil, fmt.Errorf("invalid session environment pass-through: %w", err)
	}
	opts.SessionEnvPassthrough = normalizedSessionEnv
	normalizedSessionEnvEmpty, err := sessionenv.NormalizeExtraNames(opts.SessionEnvEmpty)
	if err != nil {
		return nil, fmt.Errorf("invalid session environment empty-pin names: %w", err)
	}
	opts.SessionEnvEmpty = normalizedSessionEnvEmpty
	normalizedProvisionEnv, err := sessionenv.NormalizeExtraNames(opts.ProvisionSessionEnvPassthrough)
	if err != nil {
		return nil, fmt.Errorf("invalid provisioning session environment pass-through: %w", err)
	}
	opts.ProvisionSessionEnvPassthrough = normalizedProvisionEnv

	// Judge account support on the RESOLVED backend. An empty opts.Backend means
	// "read the repo config", not local; checking the request field let the most
	// common ssh/sandbox/hook path provision on ambient credentials while the
	// instance recorded the requested account (#3082, #3103).
	//
	// Resolve the listed-host licence ONCE for a create that names an account,
	// so the admission gate, the backend factory and recordedAccountHost share
	// the same answer instead of each re-reading the global and in-repo config
	// from disk. A concurrent config change landing between two independent
	// reads made the gate admit an account the factory silently dropped
	// (spec.Account left zero while the Instance row recorded the account),
	// running the session on the target's ambient credentials under an account
	// label — the silent wrong-identity outcome the account boundary exists to
	// prevent. Threading the single answer closes that window at its root: the
	// factory resolves the account only when the gate's read carried it, and
	// recordedAccountHost pins the host the gate resolved.
	accountLicenceHost := ""
	accountLicenceCarried := false
	accountLicenceErr := error(nil)
	if resolveBackendErr == nil && strings.TrimSpace(opts.Account) != "" {
		accountLicenceHost, accountLicenceCarried, accountLicenceErr = accountCarriedHost(kind, absPath, opts.Host)
	}

	accountBackendErr := error(nil)
	if resolveBackendErr == nil {
		accountBackendErr = refuseOffBoxAccountForKind(opts, kind)
		if accountBackendErr != nil {
			if accountLicenceErr != nil {
				// The project config could not be resolved, so the listed-host
				// licence could not be determined. Surface the resolve error
				// instead of the static unlisted-host remedy — the same treatment
				// #7078 gave resolveBackendKind and refuseUnsupportedAccountAgent.
				// A host that IS listed would otherwise be misdiagnosed as "not
				// listed" (accountCarried returns false on an unreadable config),
				// sending the operator to "fix" a host-list entry that is already
				// correct and masking the real cause: the config could not be read.
				accountBackendErr = accountRefusalWithSource(opts, fmt.Errorf(
					"account %q cannot be used with the %s backend: the listed-host licence could not be checked because the project config could not be resolved: %w",
					opts.Account, kind, accountLicenceErr))
			} else if accountLicenceCarried {
				// An account on a LISTED host is carried by W7.3's synced scope
				// (#5571 W7.4); the refusal below stands for every other off-box
				// target.
				accountBackendErr = nil
			} else if opts.AccountSource != "" {
				// A DEFAULT account (default_accounts) must never make a sandbox
				// create impossible: nobody typed it, so there is no identity to
				// defend and no flag to fix. The session runs without it — on the
				// host's own credentials, as an unlisted target always did — and
				// the operator is told. An explicit --account is still refused
				// with its remedy.
				log.WarningLog.Printf("not applying account %q to %q on a %s target that cannot carry it: %s; %s",
					opts.Account, opts.Title, kind, opts.AccountSource, listedHostAccountRemedy())
				opts.Account, opts.AccountSource = "", ""
				accountBackendErr = nil
			}
		}
	} else {
		// Preserve the direct guard's established answer for an explicitly invalid
		// backend; the resolver error remains authoritative for repo-config errors.
		accountBackendErr = refuseOffBoxAccount(opts)
	}
	if accountBackendErr != nil {
		return nil, accountBackendErr
	}
	if err := refuseUnsupportedAccountAgent(opts, absPath); err != nil {
		return nil, err
	}
	if resolveBackendErr != nil {
		return nil, resolveBackendErr
	}

	// Thread the gate's single licence decision into the factory so it reuses the
	// SAME answer instead of re-reading the licence from disk. Set only when the
	// account survived the gate (an explicit account the gate dropped set
	// opts.Account to "", so the factory's account block is skipped either way);
	// for a local create AccountCarried stays false and the factory leaves
	// spec.Account zero, the same as before.
	opts.AccountCarried = accountLicenceCarried
	// And the HOST that decision was made for, so the provision lands on it
	// rather than on whatever the runtime would resolve from the config now.
	opts.AccountHost = accountLicenceHost

	// Give the factory the id the instance will carry so anything it derives
	// per-session during provisioning — the setup hook's staging dir names
	// itself after it (#6667) — is the same identity the row records. opts is
	// a copy; this backfill reaches only the factory call below.
	opts.ID = id
	res, err := provisionRecordingPlacement(opts, absPath, kind)
	if err != nil {
		return nil, err
	}
	// The setup hook ran inside backendFactory. Every exit below that fails to
	// return an Instance strands the staged payload with no record and no
	// owner — reclaim it at the exit rather than leaving it (secrets,
	// usually) for the next daemon-start sweep. Disarmed only on the return
	// that hands out the Instance.
	payloadOrphaned := true
	defer func() {
		if payloadOrphaned {
			DiscardLocalSetupPayload(opts.Title, id)
		}
	}()
	backend := res.Backend

	// A sandboxed runtime (docker) provisions its workspace during backendFactory
	// and hands back the in-sandbox agent-server's authed endpoint; a caller can
	// also pass one explicitly (the PR2 out-of-process round-trip). Either way the
	// session builds its agent-server transport up front so the endpoint (URL,
	// pin) is validated here rather than on first AgentServer() use — which keeps
	// the AgentServer() factory infallible (#1592 Phase 4 PR2). nil for every local
	// session, so the default path is untouched.
	endpoint := res.Endpoint
	if endpoint == nil {
		endpoint = opts.RemoteAgentServer
	}
	var remoteClient *remoteAgentClient
	if endpoint != nil {
		remoteClient, err = newRemoteAgentClient(*endpoint, opts.Title)
		if err != nil {
			// The sandbox is already up (backendFactory provisioned it); a bad
			// endpoint here would strand it, so reap it before failing rather than
			// leaking a container/remote workspace.
			//
			// A KNOWN cleanup failure is SURFACED here rather than logged, unlike on
			// the replacement path. That is deliberate and stays: the sandbox is
			// provably gone either way, and a create that failed for a reason it can
			// name should say so to the person who asked for the session.
			//
			// An UNKNOWN one is the case that used to end here as prose (#3480). No
			// Instance exists to retain a handle on, so the identity leaves through the
			// error instead, and the daemon tombstones it into the cleanup retry it
			// already runs for a failed Start.
			if res.Teardown != nil {
				if cleanupErr := res.Teardown(); cleanupErr != nil {
					if TeardownStateUnknown(cleanupErr) {
						// Classified HERE, by this teardown's own answer, and handed to the
						// constructor already decided — never re-derived from the combined
						// error, which can carry a sentinel from the client-build cause.
						return nil, newSandboxOrphanError(
							sandboxIdentity{id: id, title: opts.Title, path: absPath, createdAt: t, repoIdentityPath: opts.RepoIdentityPath}, res,
							fmt.Errorf("failed to build remote agent-server client and sandbox cleanup state is unknown; a sandbox may still be running: %w",
								errors.Join(err, cleanupErr)))
					}
					return nil, fmt.Errorf("failed to build remote agent-server client and sandbox cleanup failed: %w",
						errors.Join(err, cleanupErr))
				}
			}
			return nil, fmt.Errorf("failed to build remote agent-server client: %w", err)
		}
	}
	branchPrefix := ""
	if opts.BranchPrefix != nil {
		branchPrefix = *opts.BranchPrefix
	}

	accountAgent := ""
	if strings.TrimSpace(opts.Account) != "" {
		// refuseUnsupportedAccountAgent already refused a program whose
		// resolution drifts to another agent, so the requested enum IS the
		// namespace the account was selected in (#4430 review round 4).
		accountAgent = sessionenv.AgentForCommand(opts.Program)
	}

	payloadOrphaned = false
	instance := &Instance{
		ID:                id,
		sandboxCreds:      opts.SandboxCredentials,
		TaskID:            opts.TaskID,
		TaskTargetSession: opts.TaskTargetSession,
		Title:             opts.Title,
		// The daemon-named branch of an off-box session, known from the first
		// frame rather than after the first push (#5571 W2.4). Empty for local.
		Branch:         res.Branch,
		branchUnpushed: res.Branch != "",
		// A task delivery's run begins here and ends when the agent goes idle
		// (#1892). Only a task-spawned session has a run to bound; a user's session
		// is never counted against a cap.
		taskRunActive:         opts.TaskID != "",
		BacklogItem:           opts.BacklogItem,
		provenance:            provenance{createdBySandbox: opts.CreatedBySandbox, createdByOperator: opts.CreatedBySandbox == "", creatorAccountEligible: opts.CreatorAccountEligible, creatorPushEligible: opts.CreatorPushEligible, parentID: opts.ParentID, reportTo: opts.ReportTo},
		liveness:              LiveReady,
		Path:                  absPath,
		repoIdentityPath:      opts.RepoIdentityPath,
		Program:               opts.Program,
		Account:               opts.Account,
		Host:                  recordedAccountHost(opts, accountLicenceHost),
		accountAgent:          accountAgent,
		Height:                0,
		Width:                 0,
		CreatedAt:             t,
		UpdatedAt:             t,
		preResolvedProgram:    resolvedProgramMarker(opts),
		sessionEnvPassthrough: normalizedSessionEnv,
		sessionEnvEmpty:       normalizedSessionEnvEmpty,
		inPlace:               opts.InPlace,
		seedWorktree:          opts.SeedWorktree,
		branchPrefix:          branchPrefix,
		branchPrefixResolved:  opts.BranchPrefix != nil,
		branchName:            strings.TrimSpace(opts.BranchName),
		backend:               backend,
		remoteClient:          remoteClient,
		runtimeTeardown:       res.Teardown,
		callbackUnavailable:   callbackUnavailableReasonFor(opts, res),
		agentConfigSkipped:    append([]string(nil), res.AgentConfigSkipped...),
		setupHookFailed:       res.SetupHookFailed,
		continuedOriginBranch: res.ContinuedOriginBranch,
		remoteEnvEntries:      append([]remoteenv.Entry(nil), res.RemoteEnv...),
		hostedRemotely:        opts.HostedRemotely,
		advertisedFeatures:    opts.AdvertisedFeatures,
		beforeWorktreeCreate:  opts.BeforeWorktreeCreate,
	}
	return instance, nil
}

// callbackUnavailableReasonFor picks the callback-absence reason a new instance
// records. The provisioning path's reason wins — it names what the mint or the
// post-provision revalidation actually refused; the caller's bare declaration
// (the in-sandbox agent-server noticing no callback env) is the generic
// fallback, recorded so the instance's own guidance can stop teaching af verbs.
func callbackUnavailableReasonFor(opts InstanceOptions, res ProvisionResult) string {
	if res.CallbackUnavailable != "" {
		return res.CallbackUnavailable
	}
	if opts.CallbackUnavailable {
		return callbackUndeliveredReason
	}
	return ""
}

func resolvedProgramMarker(opts InstanceOptions) string {
	if opts.ProgramResolved {
		return opts.Program
	}
	return ""
}

// SetProvisionResultFactoryForTest replaces the backend factory with f and
// returns a restore function.
//
// The full-fidelity sibling of SetBackendFactoryForTest, which adapts a
// Backend-only stub and therefore hands back a ProvisionResult with no endpoint
// and no teardown. A test that needs to drive a POST-provision failure exit — a
// bad endpoint, a teardown that cannot confirm its sandbox is gone — cannot use
// that seam, because the very fields it exercises are the ones that seam cannot
// express.
func SetProvisionResultFactoryForTest(f func(opts InstanceOptions, absPath string, kind BackendKind) (ProvisionResult, error)) func() {
	prev := backendFactory
	backendFactory = f
	return func() { backendFactory = prev }
}
