package session

import (
	"errors"
	"fmt"

	"github.com/sachiniyer/agent-factory/internal/remoteenv"
	"github.com/sachiniyer/agent-factory/log"
)

// Archive/restore for the disposable sandbox backends (#1592 Phase 4 PR6),
// written ONCE against the Runtime interface so docker and ssh share it. The
// model (epic decision 4): GitHub is the durable workspace store, so —
//
//   - Archive = push the session branch to origin (durability), then tear the
//     sandbox down (the container/remote is disposable, the branch is not).
//   - Restore/Recover = re-provision a FRESH sandbox that clones the pushed
//     branch back, then relaunch the agent.
//
// Both go through the same two Runtime primitives every sandbox runtime already
// implements — Provision (with RestoreBranch on restore) and the Teardown/Kill
// reap — so there is no per-backend archive logic here and no locality branch.
// The local runtime keeps its worktree-move archive (daemon/archive.go), untouched.

// pushBranchForArchive commits any uncommitted work and pushes this instance's
// branch to origin, returning the pushed branch (#1592 Phase 4 PR6). It runs
// INSIDE a sandbox as the local agent-server's Archive implementation
// (agentserver_local.go), where the git worktree it pushes actually lives.
func (i *Instance) pushBranchForArchive() (string, error) {
	i.mu.RLock()
	gw := i.gitWorktree
	i.mu.RUnlock()
	if gw == nil {
		return "", fmt.Errorf("cannot archive session %q: no worktree to push", i.Title)
	}
	return gw.SnapshotAndPushBranch()
}

// ArchiveSandbox makes an off-box session (docker/ssh/hook) durable and reaps
// its sandbox (#1592 Phase 4 PR6/PR7): it pushes the branch to origin over the
// agent-server, then tears the in-sandbox workspace down and reaps the sandbox
// (the AgentServer.Kill path), and finally clears the now-dead remote wiring so a
// later restore rebuilds it. Returns the pushed branch, which the caller records
// so restore knows which branch to clone back.
//
// This is the raw mechanic the daemon's ArchiveSession wraps with its locks +
// state transitions + persistence (and which the round-trip test drives
// directly, like Start/Kill). It is a no-op-and-error for a session with no
// remote runtime — a local session archives by relocating its worktree, not here.
func (i *Instance) ArchiveSandbox() (string, error) {
	// Ask the BACKEND whether this is a sandbox session, not the client pointer.
	// daemon/archive.go routes here on the declared capability
	// (Capabilities().Workspace == WorkspaceRemote); re-deriving the same fact
	// from `remoteClient != nil` lets the two disagree, and they disagree in the
	// states that matter: a sandbox session loaded inert from disk, or one left
	// Lost by a failed recovery, has a remote backend and a nil client (the cases
	// AgentServer() enumerates when it installs deadRemoteAgentServer). The old
	// check called those "not a sandbox session", which is false — it is a
	// sandbox session whose wiring is torn down — and sent the reader looking for
	// a backend-detection bug (#3000, the #2924 class).
	i.mu.RLock()
	isSandbox := i.capabilitiesLocked().Workspace == WorkspaceRemote
	hasClient := i.remoteClient != nil
	i.mu.RUnlock()
	if !isSandbox {
		return "", fmt.Errorf("session %q is not a sandbox session; cannot archive via push/teardown", i.Title)
	}
	if !hasClient {
		// Distinct from the above on purpose: same refusal, different cause, and
		// the caller can act on this one (recover the session, then archive).
		return "", fmt.Errorf("session %q is a sandbox session whose runtime wiring is torn down, "+
			"so there is no live client to push its branch through; recover it before archiving", i.Title)
	}

	as := i.AgentServer()
	// 1. Push the branch to origin while the sandbox is still alive — the workspace
	//    state must be durable on GitHub before anything is torn down.
	branch, err := as.Archive()
	if err != nil {
		return "", fmt.Errorf("failed to push branch for session %q before archive: %w", i.Title, err)
	}
	// 2. Record the branch the INSTANT it is durable on origin — before the teardown
	//    below, which can fail (#1781). Durable-on-origin is the point of no return:
	//    from here the branch is the only handle on the user's work, so it belongs on
	//    the record whatever happens to the sandbox afterwards. Recording it only on
	//    the all-succeeded path loses it exactly when it matters most — a sandbox
	//    session's daemon-side i.Branch is otherwise EMPTY (the only other writer,
	//    backend_local.go's provision, runs INSIDE the sandbox and never mutates this
	//    Instance; the branch reaches the daemon solely as this Archive() return), and
	//    a failed Kill sends the session to Lost + recovery-eligible via the caller's
	//    AbortArchiveToLost (daemon/archive.go; fenced from auto-restore, #7752). A restore
	//    re-provisions from this checkpoint (reprovisionRemote → ProvisionSpec.RestoreBranch), and an empty
	//    RestoreBranch makes the docker/ssh runtimes SKIP the restore fetch and clone the
	//    repo's DEFAULT branch — a "successful" recovery onto the wrong branch that
	//    silently strands the work this push just made durable.
	i.recordArchivePush(branch)
	// 3. Tear the in-sandbox workspace down over REST and reap the sandbox itself
	//    (container rm / remote dir cleanup + tunnel close) — the branch is durable,
	//    the sandbox is disposable.
	if err := as.Kill(false); err != nil {
		if TeardownStateUnknown(err) {
			i.markRuntimeCleanupStateUnknown()
			return branch, fmt.Errorf("pushed branch %q but failed to tear the sandbox down for session %q: %w", branch, i.Title, err)
		}
		// A KNOWN failure here still means the runtime is gone: remoteAgentServer.Kill
		// tears the in-sandbox workspace down over REST and then reaps the sandbox,
		// and it returns the REST error even when the reap SUCCEEDED — the same
		// asymmetry manager_create.go documents for a failed remote create. So the
		// credential must go with it (#3065 review).
		//
		// The runtime wiring is deliberately NOT reset here, unlike the success path
		// below: the archive aborts to Lost and the retry machinery owns what happens
		// to that wiring. Only the credential is settled, because "the runtime that
		// owned it is gone" is already answered, and leaving it live means a copied
		// token keeps authenticating until a recovery happens to replace it — or
		// until the daemon restarts, if none ever does.
		//
		// The reap answered definitively on this branch (a known error is a
		// definite answer, not an unknown one) and latched, so af's teardown
		// obligation is discharged and the backend's immutable cleanup identity
		// points at a runtime af already reaped. Clear it too, but leave the
		// in-memory wiring (runtimeTeardown/remoteClient/agentSrv) for the
		// abort-to-Lost retry: the in-process re-provision reaps through that
		// closure (reapRemoteRuntimeForReplacement), not this field.
		// resetRemoteRuntime clears the same identity on the success path where
		// the wiring is also dropped; without it here, an ordinary sandbox row's
		// ForStorage projection persists the discharged handle and a restart's
		// FromInstanceData rebuilds a teardown for a runtime af already reaped
		// (#5559 review). The unknown-outcome branch above returns before this
		// point, so only a runtime whose reap answered definitively and latched
		// reaches here.
		i.revokeSandboxCredential()
		i.clearDischargedRuntimeCleanup()
		return branch, fmt.Errorf("pushed branch %q but failed to tear the sandbox down for session %q: %w", branch, i.Title, err)
	}
	// 4. Drop the dead remote wiring so the instance is an inert archived record
	//    until restore re-provisions it. The backend stays (its Type()/Capabilities
	//    keep the session classified as a remote sandbox for load + restore).
	i.resetRemoteRuntime()
	i.mu.Lock()
	if i.started {
		i.started = false
		i.touchLocked()
	}
	i.mu.Unlock()
	return branch, nil
}

// recordArchivePush records the durable branch and raises the process-local
// checkpoint fence for this archive generation in one critical section. A
// restored sandbox can already carry the same Branch, so assigning Branch alone
// cannot prove that this ArchiveSandbox call's push has returned.
func (i *Instance) recordArchivePush(branch string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	changed := i.Branch != branch
	i.Branch = branch
	i.branchUnpushed = false
	// A push archive publishes the branch and reaps the host directory, so the
	// work now lives on origin (#5571 W8.5).
	i.archivedWorkspace = &ArchivedWorkspaceData{Host: i.Host, Pushed: true, Branch: branch}
	if branch != "" && !i.archivePushCompleted {
		i.archivePushCompleted = true
		changed = true
	}
	if changed {
		i.touchLocked()
	}
}

// RestoreSandbox re-provisions a fresh sandbox for an archived sandbox session,
// cloning the pushed branch back, and relaunches the agent (#1592 Phase 4 PR6).
// It is the raw restore mechanic (the daemon wraps it with locks + the restore
// transition; the round-trip test drives it directly). The session resumes from
// the pushed branch state — the code survives via GitHub; a fresh agent runs on
// it (the pre-archive conversation lived only in the disposed sandbox).
func (i *Instance) RestoreSandbox() error {
	return restoreSandboxRuntime(i, false)
}

// recoverSandbox re-establishes a Lost/restoring sandbox session in place: it
// re-provisions a fresh sandbox (cloning the branch back), relaunches, and flips
// the session live (#1592 Phase 4 PR6). It is the remote analogue of
// LocalBackend.respawn — the guard-free core the docker/ssh backends' Recover and
// Respawn both call, so the daemon's Lost-restore loop and the archive-restore
// path (RestoreFromArchive → backend.Recover) reuse it unchanged. The caller's
// transition owns the liveness precondition; ConfirmLive clears the restore fence
// on success, exactly as the local respawn does.
func recoverSandbox(i *Instance) error {
	return restoreSandboxRuntime(i, true)
}

// restoreSandboxRuntime is the body RestoreSandbox and recoverSandbox share. A row
// whose archive kept its workspace reattaches it (W8.6) and launches the agent
// with its recorded conversation; any other row gets a fresh sandbox.
func restoreSandboxRuntime(i *Instance, confirmLive bool) error {
	return restoreSandboxRuntimeWith(i, confirmLive, i.provisionForRestore, i.Start)
}

// restoreSandboxRuntimeWith is restoreSandboxRuntime with the provisioning and the
// launch injected, so the retry behaviour of a failed adopted launch is testable
// without a host.
func restoreSandboxRuntimeWith(i *Instance, confirmLive bool, provision func() (*ArchivedWorkspaceData, error), start func(firstTimeSetup bool) error) error {
	adopted, err := provision()
	if err != nil {
		return err
	}
	if err := start(adopted == nil); err != nil {
		if adopted != nil {
			// The workspace is the archive's, not this attempt's: keep it. Reaping
			// here is what a fresh sandbox's failed start gets, and would delete
			// the only copy of the work.
			i.rollbackAdoption(adopted)
			return fmt.Errorf("the agent did not start in the reattached workspace at %s, which was left as archived: %w", adopted.Dir, err)
		}
		// The sandbox is up but the agent failed to launch on it — reap the
		// freshly provisioned sandbox and clear its wiring so a retry re-provisions
		// from a clean state instead of stranding a container/remote (#1726).
		if cleanupErr := i.teardownAfterStartFailure(); cleanupErr != nil {
			return fmt.Errorf("agent start failed and the replacement sandbox's cleanup state is unknown: %w",
				errors.Join(err, cleanupErr))
		}
		return err
	}
	if adopted != nil {
		// The work is back on a live agent; the row no longer owes a preserved
		// workspace.
		i.mu.Lock()
		i.archivedWorkspace = nil
		i.touchLocked()
		i.mu.Unlock()
	}
	if !confirmLive {
		return nil
	}
	// A reattach starts a new agent process even though the workspace is the same,
	// and a fresh sandbox is a replacement outright (#4222). Stamp the verdict
	// before the edge so the run-end classifier inside it can interrupt a task run
	// still in flight.
	i.markAgentRuntimeReplaced(true)
	_ = i.Transition(ConfirmLive())
	return nil
}

// provisionForRestore brings up the runtime a restore launches the agent on. It
// returns the preserved workspace record when it ADOPTED that workspace (the
// launch is then a reattach, not a first-time setup) and nil when it provisioned
// a fresh sandbox.
func (i *Instance) provisionForRestore() (*ArchivedWorkspaceData, error) {
	if w := i.preservedWorkspaceOwed(); w != nil {
		// A server af started here and could not confirm stopped is reaped first;
		// no adoption proceeds beside a survivor (W8.6).
		if err := i.confirmStoppedBeforeAdopt(); err != nil {
			return nil, err
		}
		return i.restorePreservedWorkspace(w)
	}
	return nil, i.reprovisionRemoteWith(nil)
}

// bindProvisionResult installs a freshly provisioned sandbox's wiring on the
// instance (#1592 Phase 4 PR6): the new backend, a remote agent-server client
// built from the new endpoint, and the new teardown, discarding the cached
// agent-server so AgentServer() rebuilds it against the new client. It mirrors the
// endpoint wiring NewInstance does at create, reused for restore.
func (i *Instance) bindProvisionResult(res ProvisionResult) error {
	var rc *remoteAgentClient
	if res.Endpoint != nil {
		var err error
		rc, err = newRemoteAgentClient(*res.Endpoint, i.Title)
		if err != nil {
			return err
		}
	}
	// Clear the cached agent-server AND swap the runtime fields in ONE i.mu section
	// (#1729): AgentServer() reads the cache and the fields under the same i.mu, so
	// doing the rebind atomically means the poll can never rebuild the cache from a
	// pre-restore snapshot of remoteClient — no stale/torn-down endpoint pinned.
	i.mu.Lock()
	i.agentSrv = nil
	i.backend = res.Backend
	i.remoteClient = rc
	i.retireRemoteSetupLocked() // the replaced sandbox's setup is not this one's (#5571 W2.6)
	i.runtimeTeardown = res.Teardown
	i.setHostWakeFailureLocked("") // a bound runtime answered, or is a new one (#8339)
	// A bound runtime supersedes the refused cleanup handle a fail-closed
	// reload may have retained: the live backend's own cleanup identity is
	// authoritative now, and keeping the stale one would let a later snapshot
	// republish a refused handle over a working runtime (#6791).
	i.failedRuntimeCleanup = nil
	i.callbackUnavailable = res.CallbackUnavailable
	// The skip list is provision evidence, installed verbatim like the callback
	// reason above: a fresh runtime that placed every declared file clears a
	// skip the old one recorded, and a reattach that provisions nothing passes
	// its prior list back in (#6337).
	i.agentConfigSkipped = append([]string(nil), res.AgentConfigSkipped...)
	// Same provision-evidence install: a fresh runtime that ran the setup hook
	// clean clears the note an older provision recorded (#6667).
	i.setupHookFailed = res.SetupHookFailed
	// And the injected-env record is the same class (#8236): a reprovision
	// re-resolves the operator's set, so the freshest projection replaces the
	// old one; a reattach that provisions nothing passes its prior list back.
	i.remoteEnvEntries = append([]remoteenv.Entry(nil), res.RemoteEnv...)
	i.touchLocked()
	if i.runtimeCleanupStateUnknown {
		i.runtimeCleanupStateUnknown = false
		i.touchLocked()
	}
	i.mu.Unlock()
	i.recordBoundPlacement()
	return nil
}

// retainProvisionResultCleanup installs only the identity and cleanup handle of
// a provisioned sandbox whose endpoint could not be bound and whose teardown
// outcome was unknown. The invalid client is deliberately omitted; AgentServer
// rebuilds as a deadRemoteAgentServer whose Kill can retry this exact cleanup.
func (i *Instance) retainProvisionResultCleanup(res ProvisionResult) {
	i.mu.Lock()
	i.agentSrv = nil
	i.backend = res.Backend
	i.remoteClient = nil
	i.retireRemoteSetupLocked()
	i.runtimeTeardown = res.Teardown
	// Same supersede as bindProvisionResult: this backend carries the cleanup
	// identity of the runtime just provisioned, so a refused handle an earlier
	// reload retained must not outlive it (#6791).
	i.failedRuntimeCleanup = nil
	i.touchLocked()
	if !i.runtimeCleanupStateUnknown {
		i.runtimeCleanupStateUnknown = true
		i.touchLocked()
	}
	i.mu.Unlock()
}

// discardUnusableReplacement disposes of a freshly provisioned replacement this
// instance could not adopt, and is THE exit for every post-provision failure in
// reprovisionRemote.
//
// It is the create path's discardUnusableSandbox with the one difference that
// path cannot express: there IS an instance here, so an unconfirmed teardown has
// somewhere to put the handle. Routing the replacement path through the create
// helper is what shipped #3475 — the reap ran, the outcome came back unknown,
// and the handle was dropped anyway, because the helper had nothing to hand it
// to. The previous runtime was already reset by the reap above, so that handle
// was the last pointer to a sandbox that may still be running, and the next
// restore, finding nothing to reap, provisioned a second one beside it.
//
// The credential is deliberately NOT settled here, unlike on the create path:
// reprovisionRemote's replacementLive defer already owns that for every exit
// below the mint, and splitting one decision across two owners is the same
// duplication this function removes, in the other axis.
func (i *Instance) discardUnusableReplacement(res ProvisionResult, cause error) error {
	return reapUnusableSandbox(i.Title, res, cause, i.retainProvisionResultCleanup)
}

// resetRemoteRuntime clears the instance's remote-runtime wiring after its
// sandbox has been reaped (archive), leaving an inert record whose backend still
// classifies it as a remote sandbox (#1592 Phase 4 PR6). A subsequent restore
// rebuilds the wiring via bindProvisionResult.
func (i *Instance) resetRemoteRuntime() {
	// Clear the cache and the runtime fields together under i.mu (#1729), so a
	// concurrent AgentServer() never rebuilds against a half-cleared state.
	i.mu.Lock()
	if i.remoteClient != nil || i.runtimeTeardown != nil {
		i.touchLocked()
	}
	i.agentSrv = nil
	i.remoteClient = nil
	i.runtimeTeardown = nil
	i.retireRemoteSetupLocked()
	// A confirmed reap discharged the off-box runtime this backend's immutable
	// cleanup identity points at. Clear it under the same lock so the next
	// checkpoint stages no RuntimeCleanup for a runtime af already reaped:
	// otherwise a restart's FromInstanceData would rebuild a teardown handle
	// from it and a later kill/recovery would act on a resource it no longer
	// owns (#5553 review). The unknown-outcome path returns before this point,
	// so only a provably-gone runtime reaches here. The reaper itself is the
	// provisioner's (bound to runtimeTeardown, already nilled above), not this
	// field, so clearing it does not affect a teardown still in flight.
	if provider, ok := i.backend.(runtimeCleanupProvider); ok {
		provider.clearRuntimeCleanupData()
	}
	if i.runtimeCleanupStateUnknown {
		i.runtimeCleanupStateUnknown = false
		i.touchLocked()
	}
	i.mu.Unlock()
	// THE credential's revocation point (#3068). This function is reached only when
	// a runtime was conclusively reaped — teardown succeeded, or failed in a way
	// that still proves it is gone — and never when an unknown outcome retains the
	// old wiring for a retry. So "the credential dies with the runtime it was
	// minted for" holds by construction here, instead of being a rule each of kill,
	// archive, restore and recover has to remember separately.
	//
	// It is what stops the worse of the two failure modes: a token minted for one
	// runtime surviving into its replacement. The replacement mints its own.
	//
	// Called OUTSIDE i.mu — revocation takes the daemon's registry lock, and holding
	// a session lock across another subsystem's lock is how a deadlock gets built.
	i.revokeSandboxCredential()
}

// revokeSandboxCredential drops this session's callback credential without
// touching the runtime wiring.
//
// Separate from resetRemoteRuntime because the two are not always the same
// event: an archive whose sandbox reap SUCCEEDED but whose in-sandbox REST kill
// errored leaves the runtime gone while the wiring is deliberately retained for
// the abort-to-Lost retry path. The credential is settled there; the wiring is
// not (#3065 review).
//
// Called OUTSIDE i.mu — revocation takes the daemon's registry lock, and holding
// a session lock across another subsystem's lock is how a deadlock gets built.
func (i *Instance) revokeSandboxCredential() {
	i.mu.RLock()
	creds := i.sandboxCreds
	i.mu.RUnlock()
	if creds != nil {
		creds.Revoke()
	}
}

// clearDischargedRuntimeCleanup drops the backend's immutable cleanup identity
// after a reap that answered definitively and latched but left the in-memory
// wiring in place for a retry. It is the ArchiveSandbox known-failure branch's
// analogue of resetRemoteRuntime's cleanup clear: the reap returned a known
// error (a definite answer, success or a definite failure) and latched, so
// af's teardown obligation is discharged and the cleanup identity points at a
// runtime af already reaped, but the row aborts to Lost and the in-process
// retry (reapRemoteRuntimeForReplacement) still needs the in-memory
// runtimeTeardown/remoteClient/agentSrv to re-enter the reap. Only the
// persisted identity is cleared, so a restart's FromInstanceData cannot
// rebuild a teardown for the reaped runtime and the next checkpoint stages no
// RuntimeCleanup for it (#5559 review). The unknown-outcome branch returns
// before this is reached, so only a runtime whose reap answered definitively
// and latched discharges here.
func (i *Instance) clearDischargedRuntimeCleanup() {
	i.mu.Lock()
	if provider, ok := i.backend.(runtimeCleanupProvider); ok {
		if provider.runtimeCleanupData() != nil {
			provider.clearRuntimeCleanupData()
			i.touchLocked()
		}
	}
	i.mu.Unlock()
}

// markRuntimeCleanupStateUnknown makes an indeterminate reap durable without
// changing the session's wanted/kill intent. The exact backend identity staged
// by ToInstanceData then crosses storage so a restart must retry this cleanup
// before provisioning a replacement.
func (i *Instance) markRuntimeCleanupStateUnknown() {
	i.mu.Lock()
	if !i.runtimeCleanupStateUnknown {
		i.runtimeCleanupStateUnknown = true
		i.touchLocked()
	}
	i.mu.Unlock()
}

// reapRemoteRuntimeForReplacement reaps the currently bound sandbox before its
// wiring is replaced. Teardown has three outcomes: success and a completed,
// known-state error both follow the runtimes' existing best-effort contract and
// clear the binding; an unknown-state error preserves the binding and handle so
// the next restore can retry instead of stacking another sandbox on it.
//
// The teardown is read under i.mu and invoked outside the lock because docker/SSH
// I/O may block. Each runtime serializes and conditionally latches its own reap.
func (i *Instance) reapRemoteRuntimeForReplacement() error {
	i.mu.RLock()
	teardown := i.runtimeTeardown
	i.mu.RUnlock()
	if teardown == nil {
		return nil
	}
	if err := teardown(); err != nil {
		if TeardownStateUnknown(err) {
			i.markRuntimeCleanupStateUnknown()
			return err
		}
		log.WarningLog.Printf("session %q: previous sandbox teardown reported a completed error; continuing with replacement: %v", i.Title, err)
	}
	i.resetRemoteRuntime()
	return nil
}

// teardownAfterStartFailure applies the same replacement rule to a freshly
// provisioned sandbox whose agent failed to start: clear it after a known
// teardown outcome, but retain an unknown cleanup handle for the next retry.
func (i *Instance) teardownAfterStartFailure() error {
	i.mu.RLock()
	rc := i.remoteClient
	i.mu.RUnlock()
	if rc != nil {
		// A signal no longer deletes the workspace (#8737), so the reap's stop of
		// the agent-server would leave a worktree placed outside the session dir:
		// ask for the Kill explicitly first. Best effort; the reap follows.
		_ = rc.call("/v1/agent/kill", struct{}{}, nil)
	}
	return i.reapRemoteRuntimeForReplacement()
}

// isSandboxBackendType reports whether a persisted backend Type() names a
// disposable sandbox runtime (docker/ssh/sandbox/hook) — the runtimes archive/restore
// re-provision (#1592 Phase 4 PR6/PR7). The status poll asks this of every
// session's backend on every tick, so it must answer from the lookup rather
// than an error construction (#6845).
func isSandboxBackendType(t string) bool {
	_, ok := sandboxBackendKindForType(t)
	return ok
}

// lostSandboxRecord reports whether a persisted row is a sandbox session that
// loaded INERT and Lost — the one shape whose started=false says nothing about
// whether the record is disposable. FromInstanceData skips Start() for a
// non-archived sandbox row on purpose: its container/remote did not survive the
// daemon restart and only the branch it pushed to origin did, so the row stays out
// of the poll and restore loops behind the started=false fence until an explicit
// restore re-provisions it.
//
// That makes the record the user's ONLY pointer to real work on origin, so the
// storage checkpoint treats this as a durable retention claim rather than
// never-started junk (#3422). It is scoped to the exact shape the loader produces:
// a LOCAL session that is Lost loads started=true and already survives, and a
// local row that never started is the junk the checkpoint's !Started() skip is for.
func lostSandboxRecord(data InstanceData) bool {
	// EffectiveLiveness, not data.Liveness directly, so a pre-#1195 sandbox row
	// (LivenessUnset with a legacy Status: Lost/Dead) rolls forward to LiveLost
	// exactly as FromInstanceData does on load. Reading data.Liveness here would
	// miss that row while the loader treats it as a lost sandbox record, so the
	// loaded form would release its slot and the raw ghost would still hold it —
	// the cap wedges on the very legacy row the release exists for.
	return isSandboxBackendType(data.BackendType) && EffectiveLiveness(data) == LiveLost
}

// LostSandboxRecord is the exported form of lostSandboxRecord for the raw-row
// cap accounting path (daemon/refresh_support.go's rawTaskRunHoldsSlot), which
// must mirror holdsTaskRunSlot for the row's known materialized form. A
// sandbox-backed LiveLost row always loads inert (started=false, per
// FromInstanceData's sandbox branch), so its live arm releases —
// canAutoRestoreLostSession returns false because ValidateRuntimeAction refuses
// a !Started session. LostSandboxRecord lets the raw arm reach the same verdict
// when the row ghosts and no in-memory Instance exists to consult Started.
func LostSandboxRecord(data InstanceData) bool {
	return lostSandboxRecord(data)
}

// IsSandboxBackendType is the exported form of isSandboxBackendType for the
// raw-row cap accounting path (daemon/refresh_support.go's rawTaskRunHoldsSlot).
// A sandbox-backed row routes its hold/release verdict through the loader's inert
// rewrite (see session.LoadedActivity), so the raw arm must recognize the same
// backend set the loader's sandbox branch does rather than gating on the stored
// liveness, which a row ghosted mid-run has not yet rolled forward to LiveLost.
func IsSandboxBackendType(t string) bool {
	return isSandboxBackendType(t)
}

// newInertSandboxBackend rebuilds a sandbox backend with NO live sandbox handle,
// for a docker/ssh/hook session loaded from disk (#1592 Phase 4 PR6/PR7). Its
// Type() and Capabilities() keep the session classified as its runtime so
// archive/restore route correctly; its reap is nil (nothing live to tear down),
// and restore replaces it wholesale via a fresh Provision. Only ever called for a
// sandbox backend type (the FromInstanceData switch guards it).
func newInertSandboxBackend(t string) Backend {
	switch t {
	case "ssh":
		return &sshBackend{}
	case "sandbox":
		return &sandboxBackend{}
	case "remote":
		return &HookBackend{}
	default:
		return &dockerBackend{}
	}
}

// sandboxBackendKindForType maps a persisted backend Type() discriminator to
// the BackendKind whose Runtime re-provisions it, reporting false for the
// local runtime and every unknown discriminator. It is the allocation-free
// half of backendKindForType: callers that only test the verdict — the status
// poll's sandbox predicates — take it so the probe path never formats the
// error text it would only compare to nil (#6845).
func sandboxBackendKindForType(t string) (BackendKind, bool) {
	switch t {
	case "docker":
		return BackendDocker, true
	case "ssh":
		return BackendSSH, true
	case "sandbox":
		return BackendSandbox, true
	case "remote":
		return BackendHook, true
	}
	return "", false
}

// backendKindForType maps a persisted backend Type() discriminator to the
// BackendKind whose Runtime re-provisions it (#1592 Phase 4 PR6/PR7). Only the
// off-box runtimes are re-provisionable (they push/re-clone the durable branch);
// the local runtime never routes here (it relocates a worktree instead), so its
// type is rejected with an actionable error.
func backendKindForType(t string) (BackendKind, error) {
	if kind, ok := sandboxBackendKindForType(t); ok {
		return kind, nil
	}
	return "", fmt.Errorf("backend %q is not a re-provisionable sandbox runtime", t)
}

// RestoreReprovisionsSandbox reports whether a Lost/Dead restore of this session
// re-provisions a FRESH off-box sandbox (cloning the last pushed commit) rather
// than re-spawning it in place. Only the sandbox runtimes (docker/ssh/hook) route
// their Recover through recoverSandbox → reprovisionRemote; a local session
// re-spawns its tmux in the same worktree. A backend-less instance is treated as
// local. This is the backend primitive — RestoreWouldDiscardUnpushedWork gates it
// on the liveness that actually takes the re-provision path.
func (i *Instance) RestoreReprovisionsSandbox() bool {
	b := i.currentBackend()
	if b == nil {
		return false
	}
	_, ok := sandboxBackendKindForType(b.Type())
	return ok
}

// RestoreWouldDiscardUnpushedWork reports whether restoring this row re-provisions
// a fresh sandbox and thereby risks discarding work that was never pushed off the
// old one (#1794). It is true only for a Lost/Dead REMOTE session: the daemon's
// restore re-provisions a fresh sandbox when the old one can't be reached
// (daemon/restore.go), losing anything unpushed. A local session re-spawns in
// place, and an archived session (any backend) restores from the branch the
// archive already pushed — neither loses anything. Interactive clients confirm a
// restore for which this is true before triggering it.
func (i *Instance) RestoreWouldDiscardUnpushedWork() bool {
	switch i.GetLiveness() {
	case LiveLost, LiveDead:
		return i.RestoreReprovisionsSandbox()
	default:
		return false
	}
}
