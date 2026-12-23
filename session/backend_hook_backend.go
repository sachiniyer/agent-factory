package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/remoteenv"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The remote-hook runtime (#1592 Phase 4 PR7) — the bring-your-own-provisioner
// escape hatch, migrated to the SAME provision-and-expose contract as the
// docker/ssh runtimes (a BREAKING clean-break; the old terminal/attach/preview/
// enumeration machinery is deleted). Where the docker runtime runs a container
// and the ssh runtime dials a host, the hook runtime shells out to a
// user-provided launch_cmd that provisions the workspace on WHATEVER infra the
// user owns (k8s, Modal, Daytona, a bespoke orchestrator) and starts an
// `af agent-server` (PR1) there, echoing that server's authed http:// URL. The
// daemon then drives it through the remoteAgentServer HTTP/WS client (PR2)
// exactly as it drives a docker/ssh (or local) session — no hook attach proxy,
// no preview capture, no per-config terminal gating.
//
// Contract (docs/remote-hooks.md):
//
//	launch_cmd --name <slug> --title <title> --repo <cloneURL> \
//	           [--branch <branch>] [--program <p> --program-resolved] \
//	           [--session-env <name>…]
//	    clones <cloneURL> (repo@branch on RESTORE) on the user's infra, starts
//	    `af agent-server --listen :PORT --repo <clonedir> --title <title> …`
//	    there, and echoes ONE JSON object on stdout:
//	        {"url":"http://host:port","token":"…"}
//	    The agent-server is HTTP-only; the URL must be http:// (or ws://). The
//	    token travels over the plaintext connection, so the launch_cmd must reach
//	    the agent-server over a private network / tunnel it controls.
//	delete_cmd --name <slug>
//	    reaps whatever launch_cmd provisioned (the runtime teardown). Best-effort
//	    by contract: it also runs after a launch_cmd that STARTED and then failed
//	    or timed out, which may have left a half-built sandbox — or none at all —
//	    so it must tolerate a slug it cannot find (#1955).
//
// This is the most direct provision-and-expose runtime: no container/tunnel of
// our own, just the user's script handing us a URL. GitHub is still the durable
// workspace store (archive pushes the branch + reaps via delete_cmd, restore
// re-runs launch_cmd to re-provision + re-clone), so hook reaches FULL capability
// parity like docker/ssh — no ErrRecoverUnsupported, no locality special-case.

// The bounds on the user-provided provisioning and teardown scripts. Vars (not
// consts) so a test can shrink them to prove each bound fires.
//
//   - hookLaunchTimeout: launch_cmd may pull an image, spin up a VM, or clone a
//     large repo, so it gets a generous budget.
//   - hookDeleteTimeout: bounded tighter so a kill never hangs on an unreachable
//     provisioner.
//
// These bound the SCRIPT, and only the script. Nothing here bounds — or touches
// — a process the script deliberately leaves running on the SUCCESS path: see
// runHookScript. On the REAP path that changes, and deliberately so:
// quiesceLaunchGroup tears the whole launch tree down under hookQuiesceTimeout
// before delete_cmd runs, because a session being torn down has no product left
// to protect (#2440).
var (
	hookLaunchTimeout = 5 * time.Minute
	hookDeleteTimeout = 60 * time.Second

	// hookQuiesceTimeout bounds the wait for a SIGKILLed launch group to leave
	// the process table before delete_cmd runs. Short by design: the signal
	// cannot be refused, so this covers descheduling only.
	hookQuiesceTimeout = 2 * time.Second
	// hookQuiescePoll is how often that drain is re-checked.
	hookQuiescePoll = 5 * time.Millisecond

	// hookScriptWaitDelay is the [cmd.WaitDelay] a hook script that arms the
	// group-aware Cancel gets — the safety net for that Cancel in
	// runHookScriptUnder. SIGKILL to a process group is unrefusable, so this
	// only bounds how long cmd.Wait waits for the killed leader to leave the
	// table (the scripts write to FILES, so there are no pipe copiers to
	// gather). A var so a test can shrink it.
	hookScriptWaitDelay = time.Second
)

// hookNoAgentEnvironmentProgram is an internal selector, never an executed
// command. It lets a persisted hook cleanup retain "no known agent" across a
// daemon restart without the legacy empty-program fallback admitting Claude
// credentials.
const hookNoAgentEnvironmentProgram = "__af_no_agent_environment__"

// hookRuntime provisions a session on user-provided infrastructure via the
// remote_hooks scripts (#1592 Phase 4 PR7). Declared in runtime.go's registry;
// its Provision lives here (it replaces the pre-Phase-4 ForceRemote HookBackend
// construction, which allocated a remote session id + terminal metadata).
type hookRuntime struct{}

func (hookRuntime) Provision(spec ProvisionSpec) (ProvisionResult, error) {
	resolved, err := resolveRepoConfig(spec.RepoRoot)
	if err != nil {
		return ProvisionResult{}, fmt.Errorf("backend=hook: failed to resolve repo config: %w", err)
	}
	if resolved.RemoteHooks == nil {
		return ProvisionResult{}, fmt.Errorf("backend=hook: no remote hooks configured")
	}
	if err := resolved.RemoteHooks.Validate(); err != nil {
		return ProvisionResult{}, fmt.Errorf("backend=hook: %w", err)
	}
	hooks := *resolved.RemoteHooks
	// The operator's injected environment (#8236): hooks have no listed host,
	// so only the global set applies — resolved before launch_cmd/provision_cmd
	// run, so a missing name is a create-time error that runs nothing on the
	// operator's infrastructure. Delivery is through the hook's own process
	// environment — never argv — and forwarding onward is the script's job
	// (docs/remote-hooks.md).
	if _, err := injectRemoteEnv(&spec, resolved, nil, "backend=hook", nil); err != nil {
		return ProvisionResult{}, err
	}
	injectedNames := remoteenv.Names(spec.InjectedEnv)
	p := &hookProvisioner{
		hooks: hooks,
		spec:  spec,
		slug:  Slugify(spec.Title),
		// The injected names + the env-file path they resolved against —
		// persisted (never the values) so a cleanup rebuilt after a daemon
		// restart re-resolves the same set for delete_cmd.
		remoteEnvNames: injectedNames,
		remoteEnvFile:  remoteEnvFilePath(resolved.RemoteEnv),
		// The wire program is the configured name and flags — never af's
		// auto-detected daemon path. The hook's agent-server resolves it on
		// the host's login PATH (#5571).
		program: remoteProgramForHost(resolved, spec.Program),
		// sandbox.binary reaches the provision_cmd path, which provisions over
		// the sandbox transport (#5571 W2.2).
		sandboxBinary: strings.TrimSpace(resolved.Config.SandboxBinary),
	}
	if hooks.UsesProvisionCmd() {
		// The ssh-host contract (#2847): the script makes a machine and says how
		// to reach it; af runs the agent-server itself over the sandbox transport.
		// Teardown is still delete_cmd, so the reap path below is shared verbatim.
		//
		// HookProvision is set HERE, on the resolved proof of the contract, so a
		// spec field never stands in for it: only this path — never launch_cmd —
		// is a provision af performs on the hook's behalf. PushCredentials reads
		// the same resolved config the hook did (#5571): the session's project's
		// opt-in, never the global file's (a project cannot raise the global
		// licence, and the global opt-in does not reach a project that did not
		// ask — the table is per-project only).
		p.spec.HookProvision = true
		p.spec.PushCredentials = resolved.HookCredentials.Push
		// AccountSyncHook is set HERE, on the resolved proof of the contract, so
		// a spec field never stands in for it: only this path — never launch_cmd —
		// is a provision af performs on the hook's behalf. It records the account-
		// sync licence the project's own config grants (#5571): the session's
		// project's opt-in, never the global file's alone — a personal project
		// layer narrows or widens it per project, and every send re-reads it.
		// AgentConfigFiles rides the same licence exactly as it does a listed
		// host's: the operator's declared agent config is placed into the synced
		// scope and nowhere else (W7.7).
		p.spec.AccountSyncHook = resolved.HookCredentials.Agent
		if p.spec.AccountSyncHook {
			p.spec.AgentConfigFiles = append([]string(nil), resolved.Config.SandboxAgentConfig...)
		}
		// BEFORE provision_cmd runs or a credential is sent: the resolved agent
		// command must be one af PROVES honours the account scope — the same
		// predicate sshRuntime.Provision applies to a listed host. A
		// program_overrides wrapper that sets CODEX_HOME itself would otherwise
		// replace the scoped variable at launch while the session reported the
		// selected account, and the launch guard cannot see the command-local
		// assignment in time to keep the account off the machine.
		if p.spec.Account.Dir != "" {
			if err := validateRemoteAccountProgram(resolved, &p.spec, BackendHook); err != nil {
				return ProvisionResult{}, err
			}
		}
		res, err := p.provisionHostOrReap()
		if err != nil {
			return res, err
		}
		res.RemoteEnv = remoteenv.Entries(spec.InjectedEnv)
		return res, nil
	}
	// The account admission (accountCarriedHost) read this project as a
	// provision_cmd contract at create time; the contract the runtime just
	// resolved may have changed since. launch_cmd owns the sandbox's own
	// credentials — nothing on this path consumes spec.Account — so falling
	// through would run the session under whatever the hook supplies while its
	// row still reports the selected account (#8272 review). Refuse rather
	// than misreport.
	if p.spec.Account.Dir != "" {
		return ProvisionResult{}, fmt.Errorf("backend=hook: this project's hooks no longer use provision_cmd — launch_cmd supplies the sandbox's own credentials and cannot carry the session's account; restore provision_cmd or create the session without an account")
	}
	res, err := p.provisionOrReap()
	if err != nil {
		return res, err
	}
	res.RemoteEnv = remoteenv.Entries(spec.InjectedEnv)
	return res, nil
}

// provisionOrReap provisions and, on ANY failure, reaps whatever launch_cmd may
// have created before it failed. It is the whole of hookRuntime.Provision below
// the config load, split out so a test can drive the real reap-on-failure gate
// with a hand-built provisioner — the gate is the thing #1955 was about, and a
// test that re-implemented it would prove nothing about this path.
func (p *hookProvisioner) provisionOrReap() (ProvisionResult, error) {
	p.resolveAuthSelectors()
	res, err := p.provision()
	if err == nil {
		return res, nil
	}
	// Stop anything launch_cmd left mid-provision BEFORE delete_cmd runs, so the
	// reap is authoritative rather than a snapshot something can outlive (#2440).
	// This belongs here and not in reap: it is sound only while the launch we are
	// cleaning up after has JUST returned. reap also backs Kill and archive,
	// where the launch ended long ago and its group id may since have been
	// recycled onto an unrelated process.
	p.quiesceLaunchGroup()

	// launch_cmd may have provisioned a sandbox before failing to hand back a
	// usable endpoint: it can exit 0 having printed no/bad JSON, exit non-zero
	// after creating a VM, or be killed at the timeout mid-provision. Reap via
	// delete_cmd so nothing leaks on a partial failure (#1955).
	if reapErr := p.reap(); reapErr != nil {
		// The reap failed too, so something on the user's account may still be
		// running and billing with no record of it on our side. That has to reach
		// the person creating the session, not just the log. errors.Join keeps
		// reapErr's ErrWorkspaceStateUnknown sentinel classifiable rather than
		// flattening it into %s text — the hook/docker/ssh unknown-state parity this
		// path is about (ssh does the same in reapProvisionFailure); orphanWarning
		// carries the human-actionable detail.
		return ProvisionResult{}, fmt.Errorf("%w\n\n%s", errors.Join(err, reapErr), p.orphanWarning(reapErr))
	}
	return ProvisionResult{}, err
}

// orphanWarning is what a user sees when delete_cmd could not reap a sandbox that
// launch_cmd may have provisioned. A leak the user knows about is survivable; a
// silent one is not (#1955) — so it names the session and its slug, says plainly
// that real infrastructure may still be running, and gives the exact command to
// reap it by hand. It goes to ErrorLog AND into the returned provision error,
// since someone creating a session is not reading the daemon log.
//
// Worded to hold on EVERY reap path, not just the provisioning failure that
// motivated it: reap also backs Kill and archive, where launch_cmd succeeded and
// the sandbox certainly existed. "launch_cmd ran, so a sandbox may still be out
// there" is the claim common to all three.
func (p *hookProvisioner) orphanWarning(reapErr error) string {
	return fmt.Sprintf(
		"A sandbox may still be running on your infrastructure — delete_cmd could not reap it, and af will not retry.\n"+
			"launch_cmd ran for session %q (hook name %q), so it may hold real resources: a VM, a pod, a cloud sandbox.\n"+
			"Reap it by hand, then check your provider for anything still running:\n"+
			"    %s\n"+
			"delete_cmd error: %v",
		p.spec.Title, p.slug, p.manualReapCommand(), reapErr)
}

// manualReapCommand is the shell command orphanWarning tells the user to paste.
// It goes through the shellsuggest seam (#1978), which quotes every piece: this
// command has to be correct exactly when things are messy, which is exactly when
// names are weird.
//
// delete_cmd is an arbitrary user-configured path — a space, an apostrophe, a `$`
// or a backtick in it yields a command that fails, or worse, runs something other
// than what it reads like. The slug is already constrained to [a-z0-9-] by
// Slugify, so quoting it is belt-and-braces; the seam does it anyway, so the
// safety lives at the print site rather than depending on a caller's charset
// invariant holding forever.
func (p *hookProvisioner) manualReapCommand() string {
	return shellsuggest.Command(p.hooks.DeleteCmd, "--name", p.slug)
}

// hookProvisioner holds the state of one hook provisioning so its launch step
// and its reap closure share the slug and the "did launch_cmd actually run"
// flag that gates teardown.
type hookProvisioner struct {
	hooks config.RemoteHooks
	spec  ProvisionSpec
	slug  string
	// reapCtx, when set, also stops delete_cmd when it is done: a move's
	// recovery ties it to the daemon's stop, so no delete_cmd outlives the
	// daemon (#8656). Nil is the ordinary reap, bounded by hookDeleteTimeout only.
	reapCtx context.Context
	// sandboxBinary is the operator's sandbox.binary override, forwarded to the
	// sandboxProvisioner that provision_cmd's ssh transport builds (#5571 W2.2).
	sandboxBinary string
	// program is the resolved command used to select the environment allowlist
	// and as the command handed to the remote agent-server.
	program string
	// authSelectors is a value-free snapshot of the resolved conditional
	// provider modes. It keeps launch and delete on the same allowlist and is
	// safe to persist in the durable cleanup handle.
	authSelectors         []string
	authSelectorsResolved bool

	// remoteEnvNames + remoteEnvFile are the non-secret resolution metadata
	// for the session's injected remote_env set — persisted in the cleanup
	// handle (never the values). A teardown rebuilt after a daemon restart
	// carries them with an EMPTY spec.InjectedEnv, and each reap attempt
	// re-resolves the names against the same sources launch_cmd used so a
	// transient env-file gap stays retryable (#8236, Codex round-8).
	remoteEnvNames []string
	remoteEnvFile  string

	// launchStarted records that the kernel spawned launch_cmd — NOT that it
	// succeeded. It gates the delete_cmd reap, so it must stay the weaker of the
	// two claims: a launch that started and then failed may have provisioned
	// infrastructure, and only delete_cmd can reap it (#1955).
	launchStarted bool

	// launchPgid is the process group launch_cmd led, which is its own pid
	// (runHookScript sets Setpgid). It is what lets the reap tear down a failed
	// launch's still-running descendants BEFORE delete_cmd runs — see
	// quiesceLaunchGroup. Zero when launch_cmd never ran, or when this
	// provisioner was rebuilt for a Kill/archive rather than the launch itself.
	launchPgid int

	// endpoint records the {url,token} launch_cmd printed (#5571 W11): a
	// resume after an idle-pause rebinds through it, and it persists on the
	// cleanup handle so a daemon restart can rebuild the same transport.
	// nil on the provision_cmd path, whose transport is the backend's
	// sandbox field.
	endpoint *AgentServerEndpoint

	// Reap memoizes only an attempt that COMPLETED — a success or a delete_cmd that
	// ANSWERED with an error. A TIMEOUT, a SIGNAL DEATH (an externally killed
	// delete_cmd — OOM, cgroup eviction, operator kill), or a NEVER-SPAWNED
	// delete_cmd deliberately does NOT latch: it leaves the remote workspace state
	// unknown, so the daemon must retain the record and actually re-run delete_cmd
	// on its next poll. sync.Once cannot express that conditional latch — it
	// latched the timeout too, so the second reap skipped the closure and returned
	// nil (reapErr was a per-call local), the record was deleted, and the sandbox
	// leaked exactly one poll later (#2529), the same #2063-review defect docker
	// and ssh already fixed this way.
	reapMu  sync.Mutex
	reaped  bool
	reapErr error
	// reapLogged is the delete_cmd timeouts already logged: the daemon retries one
	// for as long as it takes (#8381). Guarded by reapMu.
	reapLogged causeLog
}

// provision runs launch_cmd, parses the endpoint it echoes, and returns the
// wiring a hook session needs: an inert HookBackend (its one local job is the
// delete_cmd reap), the authed endpoint the daemon dials, and the teardown.
func (p *hookProvisioner) provision() (ProvisionResult, error) {
	ep, err := p.launch()
	if err != nil {
		return ProvisionResult{}, err
	}
	// Recorded before cleanupData() runs below so the endpoint rides the
	// persisted handle: a resume after a suspend — or a daemon restart —
	// rebinds through it (#5571 W11).
	p.endpoint = ep
	teardown := p.reap
	log.InfoLog.Printf("hook runtime: session %q provisioned via launch_cmd, agent-server at %s", p.spec.Title, ep.URL)
	return ProvisionResult{
		Backend: &HookBackend{
			// The command launch_cmd was handed via --program (#5108) — the
			// hook contract is to run the agent-server bound to it, and the
			// launch RPC records it as runtime evidence.
			remoteAgentBackend: remoteAgentBackend{resolvedProgram: p.environmentProgram()},
			provisioner:        p,
			cleanup:            p.cleanupData(),
		},
		Endpoint: ep,
		Teardown: teardown,
	}, nil
}

func (p *hookProvisioner) cleanupData() *HookRuntimeCleanupData {
	return &HookRuntimeCleanupData{
		DeleteCmd:             p.hooks.DeleteCmd,
		Slug:                  p.slug,
		Agent:                 p.environmentAgent(),
		AgentResolved:         true,
		AuthSelectors:         append([]string(nil), p.authSelectors...),
		AuthSelectorsResolved: true,
		SessionEnvPassthrough: append([]string(nil), p.spec.SessionEnvPassthrough...),
		Endpoint:              hookEndpointData(p.endpoint),
		RemoteEnvNames:        append([]string(nil), p.remoteEnvNames...),
		RemoteEnvFile:         p.remoteEnvFile,
	}
}

// launch runs the user's launch_cmd with the provision spec as flags, then
// PARSES the {url,token} JSON it echoes on STDOUT — the stream
// docs/remote-hooks.md reserves exclusively for it. stderr is the script's own
// narrative and is never a source of endpoints, so a launch_cmd that logs JSON
// there cannot outrank the real record (#2637).
//
// stdout being the endpoint's alone is what makes this a parse. While it was
// shared with a background tunnel, deciding whether a given line was the record
// or a log was UNDECIDABLE — #2845 exhibits two input pairs identical on every
// property a classifier can inspect that require opposite handling — and the
// dangerous half of that guess was dialing a URL with a bearer token both lifted
// from a log line. Reserving the stream deletes the question instead of ranking
// answers to it.
func (p *hookProvisioner) launch() (*AgentServerEndpoint, error) {
	args := []string{
		"--name", p.slug,
		"--title", p.spec.Title,
		"--repo", p.spec.CloneURL,
	}
	if branch := strings.TrimSpace(p.spec.RestoreBranch); branch != "" {
		args = append(args, "--branch", branch)
	}
	if prog := strings.TrimSpace(p.environmentProgram()); prog != "" {
		args = append(args, "--program", prog)
		args = append(args, "--program-resolved")
	}
	for _, name := range p.spec.SessionEnvPassthrough {
		args = append(args, "--session-env", name)
	}

	out, cmd, err := runHookScriptWithResolvedEnvironment(hookLaunchTimeout, false, p.hooks.LaunchCmd,
		p.environmentAgent(), p.authSelectors, p.spec.SessionEnvPassthrough, p.spec.InjectedEnv, args...)

	// Gate the reap on whether launch_cmd STARTED, not on whether it succeeded
	// (#1955). A script that creates a VM and then times out or exits non-zero
	// has provisioned real infrastructure on the user's account that only
	// delete_cmd can reap: "it failed" is not evidence that nothing exists, and
	// af keeps no record of a session whose Provision failed, so an unreaped
	// sandbox bills forever with nothing pointing at it.
	//
	// cmd.Process is non-nil exactly when the kernel spawned the process, which
	// is that question answered directly. Do NOT infer it from the error type:
	// only a BARE command name goes through exec.LookPath and yields *exec.Error,
	// and the documented launch_cmd is a path ("./.agent-factory/hooks/launch.sh"),
	// so a missing or non-executable script surfaces as *fs.PathError instead — an
	// *exec.Error check would read "never ran" as "ran" and fire delete_cmd for a
	// typo'd path.
	p.launchStarted = cmd != nil && cmd.Process != nil
	// Assigned unconditionally, INCLUDING the zero: launchPgid must describe the
	// launch that just returned and nothing earlier. Leaving a previous attempt's
	// value in place when this one never spawned would let quiesceLaunchGroup
	// signal a group that is long gone — and whose id the kernel may since have
	// handed to an unrelated process.
	p.launchPgid = 0
	if p.launchStarted {
		// Setpgid made the child its own group leader, so the group id IS its pid.
		p.launchPgid = cmd.Process.Pid
	}

	if err != nil {
		// "launch_cmd failed" stays a contiguous phrase: #1955's reap tests
		// assert the original provisioning error is not swallowed by matching on
		// it. The path is added AFTER, so #1946's diagnostic detail and #1955's
		// contract both hold.
		return nil, fmt.Errorf("launch_cmd failed (%s): %w%s", p.hooks.LaunchCmd, err,
			hookOutputSuffix(out.CombinedDiagnostic(), out.injected))
	}

	endpoint, sawJSON, violation := parseHookEndpoint(string(out.Stdout))
	if endpoint != nil {
		return endpoint, nil
	}
	if violation != nil {
		// The contract was violated, so say so and name the fix. This is the error
		// an operator meets at 2am after adding a tunnel to a script that worked
		// yesterday, and everything they need to act is in it: which stream, what
		// was on it that should not have been, and the redirect that repairs it.
		return nil, fmt.Errorf("launch_cmd (%s) printed something other than its endpoint on stdout: %s\n"+
			"stdout carries the {\"url\",\"token\"} endpoint JSON and nothing else. Redirect every other "+
			"writer off it — start a tunnel as `mytunnel >/dev/null 2>&1 &`, or send it to a file — and "+
			"write progress to stderr instead. See docs/remote-hooks.md%s",
			p.hooks.LaunchCmd, hookStdoutExcerpt(out.DiagnosticSlice(violation.offending), out.injected), hookOutputSuffix(out.CombinedDiagnostic(), out.injected))
	}
	if !sawJSON {
		return nil, fmt.Errorf("launch_cmd (%s) exited 0 but printed no {\"url\",\"token\"} JSON on stdout "+
			"(see docs/remote-hooks.md for the recipe)%s", p.hooks.LaunchCmd, hookOutputSuffix(out.CombinedDiagnostic(), out.injected))
	}
	return nil, fmt.Errorf("launch_cmd (%s) exited 0 and printed JSON on stdout, but it is not the endpoint record; "+
		"it must echo the af agent-server's {\"url\",\"token\"} with both non-empty "+
		"(see docs/remote-hooks.md for the recipe)%s",
		p.hooks.LaunchCmd, hookOutputSuffix(out.CombinedDiagnostic(), out.injected))
}

// reap runs delete_cmd to tear down whatever launch_cmd provisioned, idempotently
// and only if launch_cmd actually STARTED — if it never ran, nothing was
// provisioned and there is nothing to delete. It backs the session's Kill (after
// the in-sandbox workspace is torn down over REST), a provisioning failure, and a
// bad-endpoint NewInstance failure — so a provisioned sandbox is never leaked.
//
// It memoizes CONDITIONALLY (reapMu + reaped, not sync.Once): a success or a
// delete_cmd that ANSWERED with an error latches, collapsing repeated Kill retries
// to one delete_cmd. A TIMEOUT or a SIGNAL DEATH (an externally killed delete_cmd —
// OOM, cgroup eviction, operator kill) does NOT latch — the reap did not complete,
// so the daemon must re-run delete_cmd on its next poll rather than see a cached nil
// and delete the record (#2529, the #2063-review defect docker/ssh fixed the same
// way).
//
// This is best-effort by contract: it may be called for a sandbox that was never
// fully built, so delete_cmd must tolerate a slug it cannot find (documented in
// docs/remote-hooks.md).
func (p *hookProvisioner) reap() error {
	// Held across delete_cmd so concurrent reaps serialize and the latch is written
	// race-free — the mutual exclusion sync.Once gave, minus its permanent latch.
	p.reapMu.Lock()
	defer p.reapMu.Unlock()
	if p.reaped {
		return p.reapErr
	}
	if !p.launchStarted {
		// launch_cmd never ran, so nothing was provisioned: a completed no-op reap.
		p.reaped = true
		return nil
	}
	p.resolveAuthSelectors()
	injectedEnv := p.injectedEnvForScript()
	// runHookScript builds its timeout from context.Background(), NEVER a caller's
	// context — and that is load-bearing here. reap's whole job is to run on the
	// failure path, where the launch context is already cancelled or expired, and a
	// WithTimeout derived from a dead parent is born expired: delete_cmd would never
	// spawn and the sandbox would leak in silence. That is the exact failure #1955 is
	// about, reintroduced by the cleanup.
	//
	// reapCtx is the one exception, and only a caller that wants delete_cmd
	// abandoned sets it: a cancelled reap reads as state unknown below.
	parent := p.reapCtx
	if parent == nil {
		parent = context.Background()
	}
	out, cmd, err := runHookScriptUnder(parent, hookDeleteTimeout, true, p.hooks.DeleteCmd,
		p.environmentAgent(), p.authSelectors, p.spec.SessionEnvPassthrough, injectedEnv, "--name", p.slug)
	if err == nil {
		p.reaped = true
		p.reapErr = nil
		log.InfoLog.Printf("hook runtime: reaped remote session %q via delete_cmd", p.slug)
		return nil
	}
	reapErr := fmt.Errorf("backend=hook: delete_cmd failed for %q: %s: %w", p.slug,
		strings.TrimSpace(redactHookOutputTokens(string(out.CombinedDiagnostic()), out.injected)), err)
	if errors.Is(err, context.DeadlineExceeded) {
		// A timeout is proof of NOTHING: delete_cmd was SIGKILLed mid-reap, so the
		// remote workspace may still be running. Mark it unknown-state so
		// deleteSessionRecord RETAINS the record, and do NOT latch (reaped stays
		// false) so the next poll actually RE-RUNS delete_cmd — a latch here would
		// buy one poll of retention and then return nil, deleting the record and
		// leaking the workspace one poll later (#2529). Same as docker/ssh.
		reapErr = fmt.Errorf("%w: %w", ErrWorkspaceStateUnknown, reapErr)
		if p.reapLogged.first(reapErr.Error()) {
			log.ErrorLog.Printf("%s", p.orphanWarning(reapErr))
		}
		return reapErr
	}
	// delete_cmd never SPAWNED: a pre-execution local failure (output-file creation,
	// environment-policy resolution, or cmd.Start itself — *fs.PathError for a
	// deleted/renamed/non-executable delete_cmd, *exec.Error for a bare name gone
	// from PATH, or ENOMEM/EAGAIN at fork) left cmd nil or cmd.Process nil. That is
	// the same state-unknown class as the timeout above: the remote workspace was
	// never contacted, so its fate is unknown and deleteSessionRecord must RETAIN the
	// record — latching here would read "never ran" as "ran and answered", delete the
	// row, and orphan a live launch_cmd-provisioned sandbox behind its only durable
	// handle. Same guard docker's reap applies for an exec-start-failed `docker rm`
	// (d3db6370, PR #7938) and the sandbox runtime applies for every pre-execution
	// failure (#3449); the hook runtime never inherited it. Do NOT latch, so the
	// daemon's kill-retry re-runs delete_cmd once the local condition clears.
	//
	// cmd.Process is the kernel-spawned evidence the launch path already relies on
	// (launchStarted): it is set by a successful cmd.Start() and never cleared, so it
	// answers "did delete_cmd execute" directly. Do NOT infer it from the error type:
	// a documented path delete_cmd that is missing or non-executable surfaces as
	// *fs.PathError (not *exec.Error), so discriminating on *exec.Error would read
	// "never spawned" as "spawned and answered" and fire the known-state latch.
	if cmd == nil || cmd.Process == nil {
		reapErr = fmt.Errorf("%w: %w", ErrWorkspaceStateUnknown, reapErr)
		if p.reapLogged.first(reapErr.Error()) {
			log.ErrorLog.Printf("%s", p.orphanWarning(reapErr))
		}
		return reapErr
	}
	// A SIGNAL death of any provenance is a mid-flight kill: the spawn succeeded
	// (it cleared the never-spawned guard above) but delete_cmd never reached its
	// own exit, so the reap did not complete and the remote workspace's state is
	// UNKNOWN. The deadline arm above handles the daemon's OWN SIGKILL (os/exec
	// surfaces a deadline kill as a bare "signal: killed", runHookScriptUnder
	// wraps it with context.DeadlineExceeded, and its group-aware Cancel already
	// SIGKILLs the whole group at the deadline); this arm catches the deadline-
	// free signal death an EXTERNAL killer leaves behind — the host OOM killer, a
	// cgroup eviction, or an operator's `kill` before hookDeleteTimeout expires.
	// With ctx.Err() nil the wrap does not fire, so the bare *exec.ExitError
	// ("signal: killed", ProcessState.Exited() == false) would reach the latch
	// below and be misread as "answered". Same unknown-state class, same no-latch
	// contract: wrap ErrWorkspaceStateUnknown, do NOT latch so the kill-retry loop
	// re-runs delete_cmd — the same #2529 defect on the provenance it missed.
	// Mirrors docker's reap (d3db6370, PR #7938).
	//
	// The external kill took only the LEADER; a provider CLI the script forked
	// survives in the group (Setpgid) and keeps acting on the host, overlapping a
	// retry's delete — the same orphan quiesceLaunchGroup closes for launch and
	// killHookScriptGroup closes for pause/resume. The group is fresh (the script
	// just died this attempt), so quiesce it here before returning.
	if cmd.ProcessState != nil && !cmd.ProcessState.Exited() {
		killHookScriptGroup(cmd)
		reapErr = fmt.Errorf("%w: %w", ErrWorkspaceStateUnknown, reapErr)
		if p.reapLogged.first(reapErr.Error()) {
			log.ErrorLog.Printf("%s", p.orphanWarning(reapErr))
		}
		return reapErr
	}
	// delete_cmd ANSWERED with an error: the reap completed and TOLD us something, so
	// it latches as a KNOWN-state error and the record may be deleted — retrying
	// would just re-run a delete that already reported.
	p.reaped = true
	p.reapErr = reapErr
	log.ErrorLog.Printf("%s", p.orphanWarning(reapErr))
	return reapErr
}

// unlatchReap drops the memoized delete_cmd answer: the latch records "the
// host was deleted as of that call", and a resume_cmd that just brought the
// sandbox back invalidates it — a teardown that runs now must reach the
// provider again, not read the pre-revive answer. resumeRemote calls this
// once the rebound transport proves the host is up, which is exactly the
// moment the kill-during-resume compensation path can face a resurrected
// runtime the first delete_cmd already reported gone (#5571 W11). reapMu
// serializes the drop against a reap in flight.
func (p *hookProvisioner) unlatchReap() {
	p.reapMu.Lock()
	p.reaped = false
	p.reapErr = nil
	p.reapMu.Unlock()
}

// quiesceLaunchGroup SIGKILLs launch_cmd's process group and waits for it to
// drain, so delete_cmd runs against a world in which nothing can still be
// provisioning.
//
// This closes #1955's leak through the door the TIMEOUT path left open (#2440).
// runHookScript kills only the SCRIPT — no WaitDelay, output to a file so Wait
// returns the instant the script dies — which is deliberate and right for a
// launch that SUCCEEDED: its tunnel is the product, not garbage. But a launch
// killed mid-provision leaves its `terraform`/`gcloud` child running, and that
// child is not killed with the script. delete_cmd then reaps only what exists at
// that instant, reports SUCCESS, and the orphan finishes creating the VM
// afterwards. Provisioning failed, so af keeps no record of the session — and
// orphanWarning never fires, because the reap did not fail. The resource bills
// forever with nothing pointing at it, which is the exact harm #1955 was about.
//
// Only provisionOrReap calls this, and only on the failure of a launch that has
// just returned. Every descendant of a launch being reaped seconds after it
// failed is garbage by definition, so the "we stop listening; we kill nothing"
// rule that governs the SUCCESS path does not apply — but it must not be
// extended to the other reap paths, for two independent reasons:
//
//   - Kill and archive reap a launch that ended long ago. Its group is empty by
//     then, so the group id may have been RECYCLED onto an unrelated process,
//     and signalling it would kill a stranger's process tree. Freshness is what
//     makes the pgid safe to signal, and only this call site has it.
//   - Those paths rebuild the provisioner from the stored cleanup handle
//     (runtime_cleanup.go), which has no pgid to begin with — so the guard below
//     already makes them no-ops. This comment records why that must stay true.
//
// Freshness is ENFORCED, not merely relied on, because "the caller builds a new
// provisioner each time" is an invariant a future caller can silently break and
// the failure mode is signalling a stranger's process group. Two mechanics hold
// it: launch assigns launchPgid on every attempt including the zero, so it can
// never describe an earlier launch; and this function consumes the value, so the
// right to signal a given group is spent exactly once.
func (p *hookProvisioner) quiesceLaunchGroup() {
	if p.launchPgid == 0 {
		return
	}
	// Consume it. A pgid is safe to signal only while the launch that led it has
	// just returned, so the right to signal this one is spent here — a second
	// call can never reach the syscall with a value that has since gone stale.
	pgid := p.launchPgid
	p.launchPgid = 0

	// A negative pid targets the whole group led by launch_cmd. Any error means
	// there is nothing left to wait for: ESRCH is the group already being empty,
	// which is the common case (the script exited and spawned nothing that
	// outlived it) and not a failure.
	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil {
		return
	}
	// SIGKILL cannot be caught, so this only covers the descheduling window
	// between delivery and the last member leaving the process table. Bounded
	// because a reap that hangs here would strand the caller it is cleaning up
	// after — the leak this prevents is worse than a straggler, but not worse
	// than a wedge.
	deadline := time.Now().Add(hookQuiesceTimeout)
	for time.Now().Before(deadline) {
		// Signal 0 tests whether the group still has members without delivering
		// anything; an error (ESRCH) means it has drained.
		if err := syscall.Kill(-pgid, 0); err != nil {
			return
		}
		time.Sleep(hookQuiescePoll)
	}
}

// injectedEnvForScript is the operator remote_env set the hook contract
// hands every script — pause_cmd/resume_cmd take the same environment
// delete_cmd does, so all three resolve it here. The provision spec's own
// answer is read first; a cleanup rebuilt after a daemon restart carries
// only the injected names + env-file path — never the values — so those
// re-resolve HERE, inside the attempt, where a transient gap can recover
// (#8236, Codex round-8). The re-resolution is BEST-EFFORT, never a gate:
// a permanently-removed name or env file must not strand a script that
// needs only names to run — the one outcome the remote cannot survive is
// the script not running.
func (p *hookProvisioner) injectedEnvForScript() []remoteenv.Var {
	injectedEnv := p.spec.InjectedEnv
	if len(injectedEnv) == 0 && len(p.remoteEnvNames) > 0 {
		resolved, err := remoteenv.Resolve(p.remoteEnvNames, p.remoteEnvFile, os.Environ())
		if err != nil {
			log.ErrorLog.Printf("backend=hook: %q runs WITHOUT its remote_env: %v", p.slug, err)
		} else {
			injectedEnv = resolved
		}
	}
	return injectedEnv
}

func (p *hookProvisioner) environmentProgram() string {
	if strings.TrimSpace(p.program) != "" {
		return p.program
	}
	return p.spec.Program
}

func (p *hookProvisioner) environmentAgent() string {
	// The grant predicate filters the environment repo-controlled hook scripts
	// receive, so it must not be satisfied by a relative or resolution-mutating
	// program (#5265). The remote variant — the hook runs on a host af cannot
	// stat, and its remote working directory is equally unknowable, so ""
	// leaves the absolute-path containment check open while every
	// non-absolute spelling still earns no grant.
	agent := sessionenv.GrantAgentForRemoteCommand(p.environmentProgram(), "")
	if agent == "" && strings.TrimSpace(p.environmentProgram()) == "" {
		return tmux.ProgramClaude
	}
	return agent
}

func (p *hookProvisioner) resolveAuthSelectors() {
	if p.authSelectorsResolved {
		return
	}
	p.authSelectors = sessionenv.ResolveAuthSelectors(os.Environ(), p.environmentAgent(), p.environmentProgram())
	p.authSelectorsResolved = true
}

// HookBackend is the in-process Backend for a remote-hook session (#1592 Phase 4
// PR7). Like sshBackend/dockerBackend, its agent-facing operations delegate to
// the instance's remote AgentServer (the HTTP/WS client to the user-provisioned
// `af agent-server`) — so lifecycle, preview, prompt, and liveness all go over
// the wire. Its ONE local responsibility is running delete_cmd to reap the
// provisioned sandbox, shared via the same idempotent closure with the
// AgentServer Kill path.
//
// It stays EXPORTED (unlike sshBackend/dockerBackend) because it is the public
// bring-your-own-provisioner escape hatch and the canonical remote-backend
// stand-in in cross-package tests. A zero-value &HookBackend{} is a valid INERT
// hook backend (nil reap — nothing live to tear down), which is exactly what
// FromInstanceData rebuilds for a "remote" record loaded from disk and what
// restore replaces wholesale via a fresh hookRuntime.Provision.
type HookBackend struct {
	remoteAgentBackend
	// provisioner owns the concrete reaper; cleanup is its immutable storage-only
	// identity. Both are nil for an ordinary inert backend.
	provisioner *hookProvisioner
	cleanup     *HookRuntimeCleanupData
	// sandbox is the sandboxProvisioner a provision_cmd session's transport was
	// built through (#2847). It owns the remote workspace — the synced account
	// scope, the tunnel, the launch state — so the reconcile sweep, an off-box
	// account handoff, the archive's credential release and the teardown all go
	// through it exactly as they do on ssh/sandbox (Instance.sandboxProvisioner
	// reaches it). nil on a launch_cmd session and on a rebuilt tombstone: those
	// paths compose no ssh transport, so they have no workspace to answer for.
	sandbox *sandboxProvisioner
}

var _ Backend = (*HookBackend)(nil)

func (b *HookBackend) Type() string { return "remote" }
