package session

import (
	"context"
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
)

// The sandbox callback credential's binding to a RUNTIME's lifetime (#3068).
//
// The credential (#2999) is minted for a specific provisioned sandbox and bound
// to the session that owns it (#3056). The lifecycle question this file answers
// is the one four review rounds kept re-opening: a session's runtime is not
// permanent. Archive restore and Lost-session recovery REAP the old sandbox and
// provision a replacement, and a credential minted for the reaped one is wrong in
// both directions —
//
//   - carried forward, it is a token minted for one runtime being presented from
//     another, which is worse than having none;
//   - dropped, the recovered agent silently loses the ability to call af, with
//     nothing on any surface explaining why.
//
// So the credential SUBSCRIBES to the runtime's lifetime rather than being
// refreshed by whoever remembers. Two rules, each in exactly one place:
//
//	MINT on provisioning a sandbox — mintForProvision, called by the create path
//	and the replacement path through the same function.
//	REVOKE on the runtime being conclusively reaped — Instance.resetRemoteRuntime,
//	which is reached only when a teardown SUCCEEDED or failed knowably, never when
//	an unknown outcome retains the old wiring for a retry.
//
// That second rule is why ordering is correct by construction rather than by
// care: a replacement provisions after the reap, the reap revokes, and the mint
// that follows cannot strand a credential on a runtime that is still alive. An
// earlier attempt minted before the reap and permanently severed callback from
// exactly that retained runtime (#3065 review).
//
// Three separate sites — listener rebind, listener teardown, unexpected listener
// death — each had to be taught the invalidation rule independently before it was
// moved onto the state it describes. This is the same correction applied to the
// runtime half.

// SandboxCredential is one minted callback credential: what to inject, plus the
// check that says it is still valid.
type SandboxCredential struct {
	// URL and Token are injected into the sandbox as AF_DAEMON_URL and
	// AF_DAEMON_TOKEN. Empty when no credential was granted.
	URL, Token string
	// Ref is the opaque reference Token derives from (W3.6); see
	// ProvisionSpec.CallbackRef.
	Ref string
	// Socket is the daemon-side socket the -R forward for URL terminates on
	// (ProvisionSpec.CallbackSocket).
	Socket string
	// UnavailableReason says WHY no credential was granted, in the mint's own
	// refusal text. A sandbox whose credential could not be issued still
	// provisions — a session without callback is strictly more useful than no
	// session — but the reason is not allowed to die here: it rides
	// ProvisionResult onto the instance's durable record, where every surface
	// shows it as "af callback unavailable: <reason>". Empty when a credential
	// was granted (or when the kind never injects one — nothing was lost, so
	// there is nothing to explain).
	UnavailableReason string
	// Revalidate reports whether the grant still holds. Provisioning is the long
	// window — an ssh clone and a binary copy — and a listener move or an auth
	// posture change inside it revokes the credential and closes its URL while the
	// sandbox has already had the stale pair written in. Every path that provisions
	// must call this AFTER Provision returns, not only the create path: doing it in
	// one and not the other is how the two drifted the first time.
	//
	// nil when there is nothing to revalidate.
	Revalidate func() error
}

// Granted reports whether a credential was actually issued.
func (c SandboxCredential) Granted() bool { return c.Token != "" }

// SandboxCredentials mints and revokes one session's callback credential. The
// daemon implements it; package session holds only this interface, so the runtime
// lifecycle can drive the credential without session depending on the daemon's
// registry.
//
// Nil on an Instance means no daemon is backing it — a local session, or an
// instance built by a test or by the agent-server inside a sandbox — and every
// call site treats nil as "no credential", never as an error.
type SandboxCredentials interface {
	// Mint issues a fresh credential for this session, REPLACING and thereby
	// revoking any credential the session already held. Replacing is the point on
	// the reprovision path: the sandbox being replaced may still hold the old
	// secret, and it must stop working.
	Mint() (SandboxCredential, error)
	// Revoke drops the session's credential. Idempotent — every teardown path
	// calls it and none should fail for it.
	Revoke()
	// MarkMintSkipped records that this provision deliberately ran no Mint: the
	// repo-config probe that decides whether a hook sandbox takes a callback
	// went unanswered, so mintForProvision degraded to callback-less (#8438).
	// The daemon records it exactly as it records a refused mint (#8327), so
	// its provision-time clone fetch can tell "no grant because the mint never
	// ran" from "no grant because it was revoked" — both otherwise leave the
	// session holding nothing. Revoke clears the record: a teardown is not a
	// skip.
	MarkMintSkipped()
}

// CallbackRestorer is the optional half of SandboxCredentials a daemon-backed
// minter implements to survive a restart (#5571 W3.6): RestoreCallback
// re-registers, for this session, the credential derived from a ref the row
// persisted, so the sandbox's already-delivered AF_DAEMON_TOKEN keeps working
// without a re-provision. Optional so a minter that cannot (a test double)
// simply leaves the callback down.
type CallbackRestorer interface {
	RestoreCallback(ref string) error
}

// PushCredentialSource is the optional half of SandboxCredentials that answers
// the ONE credential request that runs before its session's callback carrier
// exists (#5571): a provision_cmd hook sandbox's clone. Only the daemon
// implements it; the request is in-process (the daemon's own provision loop on
// its own seam), so none of the route's carrier checks apply — the daemon is
// the carrier. Its other gates are the route's, re-checked live per call: the
// session's row exists (a pending create included — the clone runs before the
// row commits), the session's project licenses hook sandboxes
// (hook_credentials.push), the clone URL is an HTTPS GitHub origin, and no
// taint blocks it. The token is handed back only, never persisted: it crosses
// the provisioner's own encrypted channel into the clone's environment.
type PushCredentialSource interface {
	// PushCredentialForProvision answers the credential for a clone of
	// cloneURL — always the session's recorded origin by construction — while
	// its session is still being provisioned. The clone authenticates as
	// GitHub's token placeholder ("x-access-token") with the returned token.
	PushCredentialForProvision(ctx context.Context, cloneURL string) (password string, err error)
}

// mintForProvision fills spec's callback fields for a kind that provisions a
// sandbox, and returns the credential so the caller can revalidate it after
// provisioning.
//
// THE one place both the create path and the replacement path mint, which is the
// whole point: the previous shape had create minting inside the backend factory
// and reprovision building its own ProvisionSpec by hand, so the replacement path
// simply had no credential — and when that was fixed by adding a second mint call
// site, that site immediately drifted on live-config, ordering, and revalidation.
//
// A kind that does not inject a callback, or a session with no daemon behind it,
// returns a zero credential and leaves spec untouched. A mint that REFUSES
// degrades rather than failing the create: the refusals exist for postures where
// a credential could not be enforced or could not be dialled, but a session with
// no callback is still the better outcome than no session (#5571 W3.1). What
// must NOT survive is the silence — provisioning a sandbox that quietly cannot
// call back is the outcome this feature exists to prevent — so the refusal text
// comes back in UnavailableReason and the caller records it on the instance,
// where every surface renders it.
func mintForProvision(spec *ProvisionSpec, kind BackendKind, creds SandboxCredentials) SandboxCredential {
	return mintForProvisionWithProbe(spec, kind, creds, hookUsesProvisionCmd)
}

// MintForProvisionWithProbeForTest runs mintForProvision with usesProvisionCmd
// standing in for the hook provision_cmd probe, so a test outside this package
// can drive the real degrade branch against the daemon's own credentials object
// without swapping a package global other tests read (#8438).
func MintForProvisionWithProbeForTest(spec *ProvisionSpec, kind BackendKind, creds SandboxCredentials, usesProvisionCmd func(string) (bool, error)) SandboxCredential {
	return mintForProvisionWithProbe(spec, kind, creds, usesProvisionCmd)
}

func mintForProvisionWithProbe(spec *ProvisionSpec, kind BackendKind, creds SandboxCredentials, usesProvisionCmd func(string) (bool, error)) SandboxCredential {
	injects := kind.InjectsSandboxCallback()
	if !injects && kind == BackendHook {
		// A provision_cmd hook sandbox is provisioned by the same machinery as
		// ssh/sandbox — af clones the workspace, stages the binary and runs the
		// supervised tunnel itself — so the callback is injected the same way.
		// launch_cmd is the other hook form and gets nothing: its script owns
		// the transport and the workspace.
		uses, err := usesProvisionCmd(spec.RepoRoot)
		if err != nil {
			// The probe FAILED after retries. resolveHookProvisionCmd treats
			// every resolve error as retryable — not only the "git never
			// answered" class — so a transient *fs.PathError or a
			// transient-nonzero-exit git failure reaches this branch too. This
			// is NOT the "this kind never had a callback" early return below:
			// the provision's OWN independent resolve may succeed where the
			// mint's just failed (the transient cleared in the milliseconds
			// between the two), run the provision_cmd contract, and leave the
			// sandbox with no callback env and no push-credential seam — the
			// silence this file exists to prevent. Attach the push seam (the
			// clone needs the GitHub token regardless of the callback's
			// availability, #8267) and degrade loudly: provisioning still
			// proceeds, but the reason rides ProvisionResult onto the
			// instance's durable record, where every surface renders it.
			reason := fmt.Sprintf("could not resolve the repo config to determine whether this hook uses provision_cmd after %d attempts, so no callback credential was minted: %v", hookProbeAttempts, err)
			log.WarningLog.Printf("provisioning a %s sandbox with no callback credential: %s", kind, reason)
			if creds != nil {
				spec.PushCredentialSource, _ = creds.(PushCredentialSource)
				// No Mint runs on this branch, so the daemon holds neither a
				// grant nor a refusal for the session, and its provision-time
				// fetch would read that empty state as a revocation and refuse
				// the clone's token. Record the skip so the fetch treats it
				// like an infrastructure refusal; every other gate on the
				// fetch still applies (#8438).
				creds.MarkMintSkipped()
			}
			return SandboxCredential{UnavailableReason: reason}
		}
		injects = uses
	}
	if !injects {
		// This kind never had a callback; nothing is lost and nothing to say.
		return SandboxCredential{}
	}
	if creds == nil {
		// A kind that WOULD take a credential, with nothing able to mint one. Said
		// out loud rather than returned as a silent zero (#3068): losing callback
		// quietly is one of the two failure modes this file exists to prevent, and
		// the shape that produces it — an instance the daemon never attached a
		// minter to — is exactly the bug that shipped and was invisible.
		//
		// Not an error, because it is also the ordinary state for an instance with
		// no daemon behind it (a test, the agent-server inside a sandbox). A line in
		// the log is the difference between "this build has no callback here" and
		// "this session silently lost one".
		log.WarningLog.Printf("provisioning a %s sandbox with no callback credential: nothing is available to mint one, so its agent will not be able to call af", kind)
		return SandboxCredential{UnavailableReason: "the daemon attached no callback credential minter to this session"}
	}
	// The provision-time credential seam rides the same gate: only a
	// hook-provisioned clone reads it, and only the daemon implements it.
	// Attached BEFORE the mint so a refusal still exposes the fetch — the
	// clone needs the GitHub token regardless of the callback's availability,
	// and the degrade contract says a refused mint produces a callback-less
	// session, not a failed provision (#8267).
	spec.PushCredentialSource, _ = creds.(PushCredentialSource)
	cred, err := creds.Mint()
	if err != nil {
		return SandboxCredential{UnavailableReason: err.Error()}
	}
	spec.CallbackURL, spec.CallbackToken, spec.CallbackSocket, spec.CallbackRef = cred.URL, cred.Token, cred.Socket, cred.Ref
	// The runtime must be able to re-check the grant before it commits the env
	// to the host — the post-provision revalidation the caller runs is already
	// too late to keep a dead token out of the launched server's environment
	// (#5571 W3.1, PR #5577 review).
	spec.CallbackRevalidate = cred.Revalidate
	return cred
}

// hookProbeAttempts is how many times the hook provision_cmd probe asks the
// repo config before reporting failure. Every failure — not only the
// "git never answered" class — is retried: an error that proves nothing about
// the path (a raw *fs.PathError from EMFILE/ENFILE/EIO while reading the
// in-repo config, a git child that completed with a transient nonzero exit)
// must not be fabricated as "no provision_cmd" on the first try, because the
// provision's own resolve milliseconds later may succeed and run the contract
// while the mint silently took the "this kind never had a callback" early
// return. A genuine verdict (not-a-repo, invalid config) fails the provision's
// own resolve deterministically, so routing it through the loud degrade costs
// nothing. Mirrors the launch-class resolver's budget
// (launchConfigResolveAttempts). Package vars so tests can drive the loop
// without sleeping.
var (
	hookProbeAttempts   = 3
	hookProbeRetryPause = 250 * time.Millisecond
)

// hookProbeResolveBudget bounds each repo-config resolve attempt under
// hookUsesProvisionCmd. The unbounded ResolveConfigForRepo/RepoFromPath run git
// and the config-file reads under context.Background() (config/repo.go:
// RepoFromPathContext's contract), so a wedged git never returns and the
// classify-and-retry loop in resolveHookProvisionCmd never engages — it only
// classifies errors a call RETURNS. The bounded variants turn a stall into
// context.DeadlineExceeded, which ResolveWentUnanswered classifies as
// unanswered, so the retry loop reaches its intended loud-degrade path.
// Mirrors the daemon-side twin's hookRepoProbeBudget
// (daemon/push_credential.go); the two gates must classify identically, so the
// budget matches. No session caller of the probe carries a request context —
// the create/replacement paths that reach mintForProvision are ctx-free — so
// context.Background() bounds each attempt on its own, the same contract
// daemon/project_identity.go's projectRepoProbeBudget offers.
var hookProbeResolveBudget = 2 * time.Second

// resolveHookRepoConfig is resolveRepoConfig bounded by hookProbeResolveBudget,
// so a wedged git under a stalled mount turns into context.DeadlineExceeded
// rather than hanging the hook provision_cmd probe forever. resolveRepoConfig
// stays unbounded for the runtime/admission paths that retain its full error
// contract; only the probe that feeds the mint's classify-and-retry loop is
// bounded, matching its daemon-side twin (repoConfigFor).
func resolveHookRepoConfig(repoRoot string) (*config.ResolvedConfig, error) {
	ctx, cancel := context.WithTimeout(context.Background(), hookProbeResolveBudget)
	defer cancel()
	repo, err := config.RepoFromPathContext(ctx, repoRoot)
	if err != nil {
		return nil, err
	}
	return config.ResolveConfigForRepoContext(ctx, repo)
}

// hookUsesProvisionCmd reports whether a BackendHook provision will run the
// remote_hooks provision_cmd contract — the only hook form whose workspace af
// provisions, so the only one a callback can be injected into. A repo config
// that resolves returns a definite bool: a non-provision_cmd repo says false.
// A resolve that FAILS — whether the transient "git never answered" class
// (config.ResolveWentUnanswered, #3500) or a transient environmental failure
// (*fs.PathError reads, completed-nonzero git exits) — is retried a bounded
// number of times before returning the error, so mintForProvision can degrade
// loudly rather than fabricate "no provision_cmd" and leave the sandbox
// silently without a callback or push seam. A var so a test can place hook
// creates without files.
var hookUsesProvisionCmd = func(repoRoot string) (bool, error) {
	return resolveHookProvisionCmd(repoRoot, resolveHookRepoConfig)
}

// resolveHookProvisionCmd is the retry loop behind hookUsesProvisionCmd,
// extracted so a test can drive it against a stubbed resolver without swapping
// the whole gate. A successful resolve returns a definite bool; every failure
// is retried within the budget and the last error is returned, so
// mintForProvision degrades loudly rather than fabricating "no provision_cmd".
//
// The previous implementation classified errors via
// config.ResolveWentUnanswered: only the unanswered class was retried, every
// other error was treated as a final verdict about the path. That was unsafe
// because the "answered" class also held transient environmental failures —
// raw *fs.PathError reads of the in-repo/global/legacy config
// (EMFILE/ENFILE/EIO), checkout-marker I/O errors, and git children that
// completed with a transient nonzero exit (#8435 review). Those prove nothing
// about provision_cmd but were fabricated as "no provision_cmd" on the first
// try, routing the mint into the silent early return with no skip, no reason,
// and no log — the exact silence the file's doc comment says this feature
// exists to prevent. The enumeration of "which errors are verdicts" was never
// complete (#3500), so the gate now fails toward degrade loudly for every
// error: a genuine verdict fails the provision's own resolve anyway, so the
// loud degrade loses nothing.
func resolveHookProvisionCmd(repoRoot string, resolve func(string) (*config.ResolvedConfig, error)) (bool, error) {
	attempts := hookProbeAttempts
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if attempt > 1 && hookProbeRetryPause > 0 {
			time.Sleep(hookProbeRetryPause)
		}
		resolved, err := resolve(repoRoot)
		if err == nil {
			if resolved == nil || resolved.RemoteHooks == nil {
				return false, nil
			}
			return resolved.RemoteHooks.UsesProvisionCmd(), nil
		}
		lastErr = err
	}
	return false, lastErr
}

// revalidateAfterProvision re-checks a credential once the sandbox it was minted
// for exists. Returns nil when there is nothing to check.
func revalidateAfterProvision(cred SandboxCredential) error {
	if !cred.Granted() || cred.Revalidate == nil {
		return nil
	}
	return cred.Revalidate()
}

// SetSandboxCredentials attaches the daemon-backed minter to an instance the
// daemon materialized from disk.
//
// Exported for exactly that: FromInstanceData rebuilds an inert instance and
// cannot know about the daemon, so without this every session loaded after a
// restart would provision its replacement with no credential and no error —
// which is what the first version of this shipped (#3065 review).
//
// Set-once in practice, but written under i.mu because reprovisionRemote reads it
// under the read lock while a restore may be materializing instances.
func (i *Instance) SetSandboxCredentials(c SandboxCredentials) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.sandboxCreds = c
}

// SandboxCredentialsAttached reports whether this instance can mint a callback
// credential for a sandbox provisioned on its behalf.
//
// Exported narrowly so the daemon can ASSERT its own wiring: the failure this
// guards is an instance materialized from disk that nobody attached a minter to,
// which produces no error and no symptom until a restore quietly comes back
// without a callback (#3065 review). A predicate the daemon's tests can read is
// the difference between that being caught and being shipped.
func (i *Instance) SandboxCredentialsAttached() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.sandboxCreds != nil
}
