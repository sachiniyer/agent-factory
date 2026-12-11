package daemon

import (
	"strings"

	"github.com/sachiniyer/agent-factory/session"
)

// The hook lane's creator rule (#5571), the account counterpart of
// refuseCredentialedHookCreate (the push lane's).
//
// hook_credentials.agent lends a project's provision_cmd hook sandboxes the
// SESSION'S credential account — the same synced scope a listed host's
// account gets (W7.3), on a machine provision_cmd made for the session. When a
// sandbox-credentialed create would land an account-bearing hook session, the
// creator must be a session the operator's own rules would lend an account
// to: a session that cannot hold the account must not launder it through a
// child it creates and then prompts — the same caller-side check
// refusePushEscalation applies to push credentials, on the create itself.
//
// accountCarriedForPlacement is session.AccountCarriedForType behind a var so
// a test can answer the licence question without provisioning a host or
// writing config files.
var accountCarriedForPlacement = session.AccountCarriedForType

// accountPlacementSendLicence is (*Instance).AccountPlacementSendLicence behind
// the same seam: the recorded-destination half of the caller check — a test
// answers it without standing a real ssh transport up.
var accountPlacementSendLicence = func(i *session.Instance) error {
	return i.AccountPlacementSendLicence()
}

// hookAgentLicenceForRoot reports whether a hook session created in the project
// owning root would land credentialed — the project opted its provision_cmd
// hook sandboxes in (hook_credentials.agent) AND runs the provision_cmd
// contract, the one mode af itself provisions on the hook's behalf (#2847).
// It is the SAME predicate the session package's admission gate applies,
// resolved live per create: a licence revoked between this check and the
// provision's own read is refused there too (hookAccountSendLicence).
var hookAgentLicenceForRoot = func(root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	carried, err := accountCarriedForPlacement("remote", root, "")
	return err == nil && carried
}

// accountHoldable reports whether inst's own placement could carry an account
// under the live licence — the caller-side half of the creator rule:
//
//   - a docker session mounts the operator's account registry: it already
//     holds the very thing a hook child would be sent;
//   - an ssh session holds it when its recorded host pick still resolves to a
//     listed host — the same live licence every send re-checks (#7342), so a
//     delisted host withdraws the answer rather than grandfathering it — AND
//     the live entry still names the machine its transport is recorded
//     dialling: an entry repointed since the caller provisioned still resolves
//     while the workspace sits on the old, now-unlicensed machine;
//   - a hook session holds it when its own project's licence still stands AND
//     its row does not record an ineligible creator — the stamp
//     hookAccountSendLicence honours on every send means a lane an ineligible
//     session dispatched can never hold an account itself, so it cannot lend
//     one to a child either (#8272 credential review, P2-1);
//   - a sandbox.ssh session and anything else: never carried, never holdable.
//
// A non-nil error — the licence could not be determined, #7078 — is read as
// not holdable: a rule that exists to refuse must fail closed.
func (m *Manager) accountHoldable(inst *session.Instance) bool {
	if inst == nil {
		return false
	}
	backendType := instanceBackendType(inst)
	carried, err := accountCarriedForPlacement(backendType, inst.Path, inst.Host)
	if err != nil || !carried {
		return false
	}
	if backendType == "ssh" {
		// The alias's existence is not the whole answer for an ssh caller:
		// accountSendLicence's destination compare must hold for the caller's
		// own transport, or the account it laundered would be bound for a
		// machine af no longer licenses at all.
		return accountPlacementSendLicence(inst) == nil
	}
	if backendType == "remote" && !inst.OperatorCreated() && !inst.CreatorAccountEligible() {
		return false
	}
	return true
}

const refuseAgentCredentialedHookCreateText = "this project lends its provision_cmd hook sandboxes the session's credential account (hook_credentials.agent), and a session that could not itself carry an account — one without an account-scoped placement, or on a machine af won't license for it — cannot create one; dispatch the lane from the operator's own session or an eligible one"

// refuseAgentHookCreateNoRecordedHostText is the refusal's cause for an ssh
// caller whose row names no listed host: the session reached its machine
// through default_host or the repo's own [ssh] settings, so no listed name is
// recorded for the licence check to re-resolve — the placement may be
// perfectly good, but af cannot SHOW it is licensed (#8272 credential review,
// P3-1). The remedy is a caller whose host pick IS a recorded name.
const refuseAgentHookCreateNoRecordedHostText = "this project lends its provision_cmd hook sandboxes the session's credential account (hook_credentials.agent), and only a session whose own placement af can check against the licence may create one — this session recorded no listed host, because it reached its machine through default_host or the repo's ssh settings, so af cannot show the machine it sits on is licensed; dispatch the lane from a session created with --host <name> (or an account), or from the operator's own session"

// gateAgentCredentialedHookCreate is the creator rule applied inside
// createSession, AFTER applyDefaultAccount resolved the account this create
// would carry. A create a sandbox credential dispatched on the hook backend
// lands the account it just resolved when the project lends provision_cmd
// hook sandboxes the account (hook_credentials.agent). The verdict is
// stamped on the request — and through it the row and every spec built from
// it — at EVERY such create, whatever the licence reads then (#8272
// credential review, P2-1): the licence resolves live per send, so a lane
// dispatched while it was off — or while its read errored — must not gain
// the account when it turns on. While the licence IS on the same verdict
// refuses the create outright: a creator that could not itself hold the
// account must not launder it through a session it creates and then prompts.
func (m *Manager) gateAgentCredentialedHookCreate(req *CreateSessionRequest, workspace string) error {
	if req.CreatedBySandbox == "" || strings.TrimSpace(req.Account) == "" {
		return nil
	}
	// The kind is RESOLVED against the project's own configuration — an
	// explicit --backend hook, a --force-remote, and an empty backend the
	// repo's `backend` key resolves to hook all land on the same placement,
	// and a repo-config default must not slip the verdict (the same boundary
	// hookVerdictForSandboxCreate guards).
	kind, err := createBackendKind(*req, workspace)
	if err != nil || kind != session.BackendHook {
		return nil
	}
	createErr := m.refuseAgentCredentialedHookCreate(req.CreatedBySandbox)
	if createErr != nil && hookAgentLicenceForRoot(workspace) {
		return createErr
	}
	req.creatorAccountEligible = createErr == nil
	return nil
}

// refuseAgentCredentialedHookCreate is refuseCredentialedHookCreate's account
// counterpart, applied to the create itself: the create ran past
// checkSandboxCreate's shape rules and applyDefaultAccount resolved an account
// the project would carry onto the hook sandbox. A caller on the daemon box —
// a local session, the operator's own code — lends nothing the box does not
// already hold. An off-box caller may dispatch a credentialed hook lane only
// when its own placement could carry the account (accountHoldable); anything
// else — a session on an unlisted machine, one whose project does not opt in,
// a row that is gone — must not launder the account through a session it
// creates and then prompts.
func (m *Manager) refuseAgentCredentialedHookCreate(owner string) error {
	m.mu.Lock()
	caller, _ := m.trackedSessionByIDLocked(owner)
	m.mu.Unlock()
	if caller != nil && !offBoxBackendType(instanceBackendType(caller)) {
		return nil
	}
	// An ssh caller whose pick was never a listed name records no host for the
	// licence to re-resolve — the accountHoldable check below can only answer
	// "unproven", so name the actual cause and its remedy rather than report
	// it as ineligible (#8272 credential review, P3-1).
	if caller != nil && instanceBackendType(caller) == "ssh" && strings.TrimSpace(caller.Host) == "" {
		return sandboxRefusal(refuseAgentHookCreateNoRecordedHostText)
	}
	if m.accountHoldable(caller) {
		return nil
	}
	return sandboxRefusal(refuseAgentCredentialedHookCreateText)
}
