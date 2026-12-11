package session

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/internal/credbroker"
	"github.com/sachiniyer/agent-factory/log"
)

// Off-box accounts on listed hosts (#5571 W7.4).
//
// `--account` and `default_accounts` are admitted on a session whose target is a
// host in the operator's global host list, and nowhere else. The licence is the
// SAME one that lets W7.3 send credentials (ProvisionSpec.AccountSyncHost): the
// ssh runtime's own host resolution (chooseListedHost). Admission, provisioning
// and re-provisioning all ask it here, so they cannot disagree about which hosts
// may receive an account — and nothing a repository wrote (its [ssh] section, a
// sandbox command, a hook) can make a target listed.

// listedAccountHost reports the listed host name a session placed by (kind, pick)
// would run on, and whether it is licensed to receive an account. Only the ssh
// kind can be: sandbox and hook targets are free-form commands af cannot list.
//
// A non-nil error means the licence could not be DETERMINED because the repo's
// project config could not be resolved (invalid TOML, or a checkout-identity
// probe that went unanswered): it is NOT the same as "not listed", and callers
// must surface it rather than report the host as unlisted (#7078). Without the
// error a listed host under an unresolvable config would be indistinguishable
// from a genuinely unlisted one, and the SSH refusal would send the operator to
// "fix" a host-list entry that is already correct.
func listedAccountHost(kind BackendKind, repoRoot, pick string) (string, bool, error) {
	if kind != BackendSSH {
		return "", false, nil
	}
	cfg, err := resolveRepoConfig(repoRoot)
	if err != nil {
		return "", false, err
	}
	name, listed, err := chooseListedHost(pick, cfg)
	if err != nil || listed == nil {
		return "", false, nil
	}
	return name, true, nil
}

// hookAccountCarried reports whether a hook session in the project owning
// repoRoot may carry an account: the project opted in via
// [hook_credentials] agent — the licence that stands in for a listed host
// here, resolved live the same way — AND the project is on the provision_cmd
// contract, the one mode af itself provisions on the hook's behalf (#2847).
// A launch_cmd-only project has no synced scope to put the account in, so it
// is not carried whatever the opt-in says.
//
// The pick is unused: a hook session names no host — provision_cmd decides
// where it runs. A non-nil error is the same "licence undeterminable" as
// listedAccountHost's, and must likewise be surfaced rather than read as a
// determined refusal (#7078).
func hookAccountCarried(repoRoot string) (bool, error) {
	cfg, err := resolveRepoConfig(repoRoot)
	if err != nil {
		return false, err
	}
	return cfg.HookCredentials.Agent &&
		cfg.RemoteHooks != nil && cfg.RemoteHooks.UsesProvisionCmd(), nil
}

// accountCarried reports whether a session of this kind placed by pick can carry
// its account: docker (a mount, #3082) or ssh on a listed host (a synced scope,
// W7.3). A non-nil error means the answer could not be determined because the
// repo's project config could not be resolved (#7078).
func accountCarried(kind BackendKind, repoRoot, pick string) (bool, error) {
	_, carried, err := accountCarriedHost(kind, repoRoot, pick)
	return carried, err
}

// accountCarriedHost reports whether a session of this kind placed by pick can
// carry its account, AND the listed host name the create resolves to when it is
// carried via a listed host (the name recordedAccountHost pins onto the row for a
// default_host pick). It is the SINGLE read of the listed-host licence a create
// makes: NewInstance resolves it once and threads the answer into the admission
// gate, the backend factory and recordedAccountHost, so the three cannot
// disagree about whether an account may be carried after a concurrent config
// change lands between two independent reads of the global and in-repo config.
//
// The host name is empty for a kind that carries by some other means (docker's
// mount) and for a kind that does not carry (local, sandbox, hook, or ssh on an
// unlisted target). For ssh on a listed host it is always that host's name,
// whether it was picked with --host or reached through default_host: the same
// name is handed to the provision (ProvisionSpec.AccountHost), which refuses to
// land anywhere else (#7304).
// A non-nil error means the licence could not be determined because the repo's
// project config could not be resolved (#7078) — the same condition
// accountCarried surfaces, so the gate can distinguish "undeterminable" from
// "determined: no" and surface the true cause.
func accountCarriedHost(kind BackendKind, repoRoot, pick string) (host string, carried bool, err error) {
	if kind.CarriesAccount() {
		return "", true, nil
	}
	if kind == BackendHook {
		carried, err := hookAccountCarried(repoRoot)
		return "", carried, err
	}
	return listedAccountHost(kind, repoRoot, pick)
}

// AccountCarriedForType is accountCarried keyed the way the daemon keeps its
// sessions — by the persisted backend discriminator (sandboxBackendKindForType:
// "ssh", "sandbox", "docker", "remote"). The daemon's creator-eligibility rules
// ask it whether a caller's own placement could carry an account under the live
// licence (accountHoldable); a type that maps to no off-box runtime — local —
// is not answered here at all (false, nil): the box the operator's own code
// runs on is the callers' early case, not this function's concern.
func AccountCarriedForType(t, repoRoot, pick string) (bool, error) {
	kind, ok := sandboxBackendKindForType(t)
	if !ok {
		return false, nil
	}
	return accountCarried(kind, repoRoot, pick)
}

// pinAccountHost holds an account-bearing ssh provision to the host its account
// was licensed for (#7304): the runtime is handed that host as an explicit pick,
// so it looks the host up by name instead of choosing one again, and as
// AccountHost, which it refuses to deviate from (sshAccountHostError). Create and
// re-provision both call it with the host their ONE licence read resolved — for a
// re-provision that is the row's pinned host, or, for a row that recorded none,
// the host that read resolved. Other kinds have no host to pin.
func pinAccountHost(spec *ProvisionSpec, kind BackendKind, licensedHost string) {
	if kind != BackendSSH {
		return
	}
	spec.Host, spec.AccountHost = licensedHost, licensedHost
}

// accountInvariantBug is the tail of a refusal that only a defect in af can
// produce: an account that reached provisioning without the licence, or the
// licensed host, that NewInstance and reprovisionRemoteOpts always thread. No
// retry and no config edit changes that, so the text says so instead of naming a
// remedy that would repeat the failure.
const accountInvariantBug = "This is a bug in af, not something a retry or a config change fixes; please report it"

// accountHostError is the ssh runtime's refusal to send an account anywhere but
// the host it was licensed for (sshAccountHostError). It is a type so the caller
// that knows which operation was refused can add the remedy for that operation.
type accountHostError struct {
	msg   string
	cause error
	// bug marks a refusal no user action fixes; it gets the caller's fact but
	// no remedy.
	bug bool
}

func (e *accountHostError) Error() string { return e.msg }
func (e *accountHostError) Unwrap() error { return e.cause }

// accountHostContext is what the caller of a refused provision knows and the
// runtime does not: a fact about the operation, and what to do next.
type accountHostContext struct {
	// fact is true whenever the refusal reaches this caller, bug or not.
	fact string
	// remedy is withheld from a bug refusal: no user action fixes one.
	remedy string
}

// The contexts for the two operations that provision an account on ssh. Each is
// true on every path that emits it: a create has made nothing, and a
// re-provision sees an accountHostError only from a fresh (non-adopting)
// replacement, which runs after the previous sandbox was retired. An adoption's
// refusal (sshAdoptedAccountHostError) is not an accountHostError, so it never
// gets the retired-sandbox sentence, which would be false for it.
var (
	createAccountHostContext  = accountHostContext{remedy: "Retry the create"}
	restoreAccountHostContext = accountHostContext{
		fact:   "The session's previous sandbox was already retired, so there is no running sandbox to fall back to",
		remedy: "Check the host list and try again",
	}
)

// withAccountHostContext appends the caller's fact, and then its remedy, to an
// accountHostError. A bug refusal gets the fact and no remedy (#7336). Every
// other error is returned unchanged.
func withAccountHostContext(err error, c accountHostContext) error {
	var he *accountHostError
	if !errors.As(err, &he) {
		return err
	}
	if c.fact != "" {
		err = fmt.Errorf("%w. %s", err, c.fact)
	}
	if c.remedy != "" && !he.bug {
		err = fmt.Errorf("%w. %s", err, c.remedy)
	}
	return err
}

// listedHostAccountReason is WHY an account is not sent to an unlisted target, stated
// as the missing GUARANTEE rather than as a claim about mechanism: on a host the
// operator listed, af syncs the credentials into the session's own scope, writes
// refreshes back, and removes them at teardown; on a target it does not control that
// way, it can give none of those guarantees.
const listedHostAccountReason = "on a host in your global host list af can give the GUARANTEE that those writes come back " +
	"(a refreshed token is written back and the credentials are removed with the session) and that the credentials stay in that " +
	"session's own scope; for any other target it cannot"

// listedHostAccountRemedy is the actionable tail of a refusal on an unlisted
// target.
func listedHostAccountRemedy() string {
	return "af sends an account only to a host in the global host list: add the host under [hosts.<name>] in the global config and pick it with --host <name>, " +
		"or omit --account to run on the host's own credentials"
}

// recordedAccountHost is the host name the session row records. It is the pick
// as made — except for an account-scoped session on a listed host reached
// through default_host, whose empty pick would otherwise be re-resolved on
// every restore and could resolve elsewhere (a repository that later gains its
// own [ssh] section would silently move the session, and its credentials, to a
// different target). Pinning the RESOLVED name makes "this session's account
// goes to this host" a recorded fact rather than a re-derivation.
//
// The resolved name is threaded in from NewInstance, which resolved the
// listed-host licence ONCE for the admission gate and the backend factory
// (accountCarriedHost). Re-deriving it here would be a THIRD independent read
// of the same licence, so a concurrent config change landing between the gate
// and the record could pin a host the gate never admitted — recording a scoped
// session on a listed host while nothing was provisioned under the account.
// Reusing the single answer is what keeps the record consistent with the gate.
func recordedAccountHost(opts InstanceOptions, resolvedListedHost string) string {
	if opts.Host != "" || strings.TrimSpace(opts.Account) == "" {
		return opts.Host
	}
	return resolvedListedHost
}

// ReconcileSyncedAccount runs one write-back/fan-out pass on the session's
// synced account scope — the periodic middle of W7.3's refresh loop, so a
// refresh any session commits reaches every other live session on the account.
// It is a no-op for a session without a synced account, and safe at any
// cadence: the pass re-asks the send licence before it pushes, and reads and
// removes stay licensed by the recorded host alone.
//
// The pass runs under the provisioner's reapMu, the same lock the teardown and
// the off-box swap hold, so it can never interleave with either. It declines —
// rather than queues for — the moments when the account's identity is not
// settled: an in-flight operation, the liveness-unknown recovery window, and
// the durable in-flight swap record (its indeterminate arm is when the host's
// live scope can no longer be proven to belong to the recorded account). A
// paused host declines too: it is unreachable by construction, and a refresh
// committed while it slept still lands on the first tick after its resume — for
// a claude or codex login, whose scope holds no refresh token while the
// daemon's broker keeps refreshing it, the resume pushes it before the waking
// operation proceeds (pushSyncedAccountOnWake, #8340).
// A skipped tick loses nothing: the next one re-derives everything.
func (i *Instance) ReconcileSyncedAccount(stop <-chan struct{}) error {
	p := i.sandboxProvisioner()
	if p == nil {
		return nil
	}
	if !i.Started() || i.UserKilled() || i.StartupStateUnknown() ||
		i.GetInFlightOp() != OpNone || i.InFlightOffBoxSwap() != nil || i.IsPaused() {
		return nil
	}
	p.reapMu.Lock()
	defer p.reapMu.Unlock()
	// The fence is re-read under the lock: a swap that fenced between the first
	// check and this hold may have left the host's live scope unproven — and a
	// swap that COMMITTED before this hold made the new account's scope the live
	// one, which the pass then reads off spec exactly like any other tick.
	if p.reaped || i.InFlightOffBoxSwap() != nil {
		return nil
	}
	w := p.account
	if w == nil || w.spec.Account.Dir == "" {
		return nil
	}
	res, err := w.reconcileAccount(sshShortStepTimeout, stop)
	if err != nil {
		w.warnReconcile("reconciling synced account %q on %q failed: %v", w.spec.Account.Name, i.Title, err)
		return err
	}
	if res.Written > 0 || len(res.Adopted) > 0 || len(res.Pushed) > 0 {
		// Real movement always reports — a committed refresh, a re-armed
		// baseline, a converged file is the news the loop exists to make.
		log.InfoLog.Printf("reconciled synced account %q on %q: wrote back %d, adopted %v, pushed %v, skipped %v, push-skipped %v, push error %v",
			w.spec.Account.Name, i.Title, res.Written, res.Adopted, res.Pushed, res.Skipped, res.PushSkipped, res.PushErr)
	} else if len(res.Skipped) > 0 || len(res.PushSkipped) > 0 || res.PushErr != nil {
		// A stuck or refused pass is worth surfacing, but not once per tick.
		w.warnReconcile("reconcile on synced account %q on %q could not move everything: skipped %v, push-skipped %v, push error %v",
			w.spec.Account.Name, i.Title, res.Skipped, res.PushSkipped, res.PushErr)
	}
	return nil
}

// BrokeredAccount reports the rotating account (claude or codex) this session's
// off-box synced scope carries, for the daemon's credential broker (#8340): an
// account backing at least one live off-box scope is refreshed by the daemon
// ahead of expiry, because every off-box copy of a rotating login is another
// refresher holding the same refresh token.
//
// A paused or asleep scope still counts — its copy is still out there, and the
// registry must be fresh when it resumes. A session without a synced scope, one
// whose provisioner was reaped, or one carrying a non-rotating account reports
// false. The read never waits: when the provisioner's reapMu is busy (a
// reconcile, a swap or a teardown in flight) it reports false for this call,
// and the broker's next tick asks again.
func (i *Instance) BrokeredAccount() (credbroker.Account, bool) {
	acct, ok, _ := i.BrokeredAccountProbe()
	return acct, ok
}

// BrokeredAccountProbe is BrokeredAccount that also says when it could not
// look: busy is true when the provisioner's reapMu was held, so a caller
// keeping per-row state (the broker's verdict on the row) keeps what it knew
// rather than read a miss as "no longer brokered".
func (i *Instance) BrokeredAccountProbe() (acct credbroker.Account, ok, busy bool) {
	p := i.sandboxProvisioner()
	if p == nil {
		return credbroker.Account{}, false, false
	}
	if !p.reapMu.TryLock() {
		return credbroker.Account{}, false, true
	}
	defer p.reapMu.Unlock()
	if p.reaped || p.account == nil {
		return credbroker.Account{}, false, false
	}
	spec := p.account.spec.Account
	if spec.Dir == "" || !credbroker.Rotating(spec.Agent) {
		return credbroker.Account{}, false, false
	}
	return credbroker.Account{Agent: spec.Agent, Name: spec.Name, Dir: spec.Dir}, true, false
}

// reconcileWarnQuiet is the throttle on the pass-level reconcile warnings: a
// session whose host is unreachable, delisted or stuck warns at most this
// often rather than once per reconcile interval.
const reconcileWarnQuiet = 10 * time.Minute

// warnReconcile rate-limits the pass-level warnings to one per quiet window.
// w is the session's workspace, so the throttle is per session, not global.
func (w *sandboxWorkspace) warnReconcile(format string, args ...any) {
	if time.Since(w.reconcileWarnedAt) < reconcileWarnQuiet {
		return
	}
	w.reconcileWarnedAt = time.Now()
	log.WarningLog.Printf(format, args...)
}
