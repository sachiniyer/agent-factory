package session

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// currentBackend snapshots the instance's backend under i.mu (#2096). The
// backend is NOT immutable: a restore/recover of an off-box session rebinds it
// via bindProvisionResult under i.mu.Lock, and the restore paths consult the
// instance (Capabilities, liveness) before taking the per-instance opLock, so a
// bare field read genuinely races that write.
//
// Every read goes through here — or through the *Locked variant below — and the
// returned Backend is then used OUTSIDE the lock: the delegated calls
// (Start/Recover/Preview/…) block on tmux, docker, and ssh I/O, and several
// re-enter i.mu, so holding it across them would deadlock. Snapshot-then-call
// only guarantees the pointer read is synchronized; serializing an operation
// against a concurrent rebind is the opLock's job, not this lock's.
//
// Callers must not already hold i.mu — sync.RWMutex is not reentrant, and a
// recursive RLock deadlocks the moment a writer queues between the two
// acquisitions. Code that already holds the lock uses capabilitiesLocked.
func (i *Instance) currentBackend() Backend {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.backend
}

// StreamsViaAgentServer reports whether this instance runs in a provisioned
// off-box workspace (docker/ssh/sandbox/hook) whose PTY the daemon streams over
// its WS by stable tab id (#5571 W4.4, W4.8). All four embed remoteAgentBackend:
// they differ only in how they provision and reap the workspace, and after
// provisioning share the identical agent-server WS stream plane. The hook backend
// ("remote") joined that plane when #1592 Phase 4 PR7 deleted its standalone
// terminal_cmd attach machinery and re-scoped it onto the agent-server, so it
// streams by tab id the same way docker/ssh/sandbox do.
func (i *Instance) StreamsViaAgentServer() bool {
	b := i.currentBackend()
	if b == nil {
		return false
	}
	switch b.Type() {
	case "docker", "ssh", "sandbox", "remote":
		return true
	}
	return false
}

// firstTimeSetup is true if this is a new instance. Otherwise, it's one loaded from storage.
func (i *Instance) Start(firstTimeSetup bool) error {
	return i.currentBackend().Start(i, firstTimeSetup)
}

// Kill terminates the instance and cleans up all resources. It delegates to the
// agent-server's Kill (not backend.Kill directly) so the WS PTY broker is torn
// down FIRST: every open subscriber's NextEvent returns io.EOF and the clientless
// capture goroutine stops, instead of hanging until the WS keepalive lapses and
// leaking the capture goroutine when a session is killed with a live stream open
// (#1632). The agent-server then kills the underlying session.
func (i *Instance) Kill() error {
	return i.killAgentServer(false)
}

// CleanupFailedCreate tears down resources a failed create may have started.
// Setup's ownership refusal is the exception: it occurs before Setup mutates
// the selected path, so there is no candidate workspace to reap. Following it
// with ordinary Kill would reinterpret "that occupant is not ours" as explicit
// deletion authority and destroy the worktree the setup guard protected
// (#4342/#4352). The error identity, rather than process-local instance state,
// carries that fact through both failed-create cleanup attempts.
func (i *Instance) CleanupFailedCreate(startErr error) error {
	if errors.Is(startErr, git.ErrSetupRemovalOwnershipUnproven) {
		return nil
	}
	// Snapshot the worktree BEFORE the kill: teardownKill.finalize clears
	// i.gitWorktree on a settled teardown, and GetGitWorktree refuses an
	// instance that never Started — so the cleanup verdict the failed-create
	// gate needs would be unreadable afterwards. The verdict lives on the
	// GitWorktree itself (noteCleanupOutcome inside the bounded cleanup run),
	// because kill's nil is best-effort: a cleanup that settled WITH recorded
	// errors is logged and reported stateKnown exactly like a clean one, and
	// only the run's own (state, err) distinguishes "nothing was left" from
	// "something was left and we know what".
	i.mu.RLock()
	gw := i.gitWorktree
	i.mu.RUnlock()
	// Known residual (Refs #8110): Kill's Cleanup runs `git worktree remove -f`
	// on the selected path with no branch match. Setup's gate removes only a
	// registration it proved is this create's (#8082), but a foreign worktree
	// moved onto the path after that gate, which fails Setup's `worktree add`,
	// is force-removed here. A symlink planted there is refused by Cleanup's
	// leaf-symlink probe.
	killErr := i.Kill()
	// Overwrite the verdict only when a worktree actually drove this kill.
	// Both the local launch defer and the manager run this method for one
	// failed create; once the first settle clears i.gitWorktree, the second
	// finds nil here — and a nil handle must not erase the clear the first
	// cleanup already proved.
	if gw != nil {
		i.mu.Lock()
		i.failedCreateCleanupClear = gw.CleanupProvedClear()
		i.mu.Unlock()
	}
	return killErr
}

// FailedCreateCleanupProvedClear reports whether the worktree cleanup a
// failed create's teardown ran proved it left nothing behind: every bounded
// command answered and none recorded a failure or a deliberate leave. False
// when no cleanup ran (the ownership-unproven refusal above skips Kill
// entirely) or when the run could not fully answer — the only safe verdicts a
// retry gate can act on are the positive ones (#7969).
func (i *Instance) FailedCreateCleanupProvedClear() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.failedCreateCleanupClear
}

// KillTrustingOwnLifecycleLock is Kill for the callers that hold this session's
// exclusive lifecycle lock for their ENTIRE call: daemon's KillSession (#3413),
// finishUserKill's tombstone retry (#3583), and the archive-abort
// teardown (#3699). What licenses the trust is the per-session op-lock held
// unbroken across the teardown, a killsInFlight claim registered for its whole
// duration, and the instance keeping its (repo, title) map slot until the
// teardown settles — together those rule out a same-name replacement appearing
// mid-sweep. All three parts are load-bearing: the map slot alone is not
// enough, because the archived-name-reuse rename re-keys it, and killsInFlight
// is that path's own fence (Codex on #3700). Each call site carries its own
// version of the argument; do not add a fourth without writing one.
//
// Every other Kill caller (create-failure cleanup of a not-yet-registered
// instance is the standing example, and any future one) must keep calling Kill
// and get the strict #3309 default: none of them can make the same claim. See
// tmux.TmuxSession.CloseAndWaitForPaneExitTrustingOwnGeneration.
//
// This stays a second method (rather than exposing the bool on Instance
// itself) because Instance has no subtypes to lose an override on — the
// Go-embedding hazard Backend.Kill's doc explains does not apply here.
func (i *Instance) KillTrustingOwnLifecycleLock() error {
	return i.killAgentServer(true)
}

// killAgentServer runs the AgentServer kill behind Kill and
// KillTrustingOwnLifecycleLock, then reclaims the session's daemon-side
// setup-commands payload (#6667) once the teardown's outcome is settled —
// the same TeardownStateUnknown classification deleteSessionRecord applies
// before dropping the record, so the staging dir never outlives its only
// handle. An unknown outcome keeps both: the retained record is the retry's
// handle, and its payload stays for the attempt that eventually settles.
//
// Only a permanent deletion flows through here. Archive reaches
// AgentServer.Kill (remote) or teardownArchive (local) directly, and a
// workspace-preserving stop reaches teardownTabs — none of those drops the
// record, so none may drop the payload a rebuild can still consume.
func (i *Instance) killAgentServer(trustLiveGeneration bool) error {
	i.settleHostWakeBeforeTeardown()
	err := i.AgentServer().Kill(trustLiveGeneration)
	if !TeardownStateUnknown(err) {
		i.discardLocalSetupPayload()
	}
	return err
}

// runtimeLiveBoundary lets the daemon settle predecessor-owned evidence at the
// exact lifecycle edge that exposes a replacement. The callback runs outside
// Instance.mu, immediately before ConfirmLive takes that lock and clears the
// restore fence. A pointer plus sync.Once keeps the boundary one-shot while the
// registration remains installed for the whole backend call.
type runtimeLiveBoundary struct {
	fn   func()
	once sync.Once
}

// Recover re-establishes a Lost instance's backing session (#1108).
func (i *Instance) Recover() error {
	return i.RecoverFencedWithLiveBoundary(nil)
}

// RecoverFencedWithLiveBoundary re-establishes a Lost instance's backing session
// under an OpRestoring fence, with an optional callback at the replacement's
// ConfirmLive edge.
//
// The callback exists for lifecycle facts that must be settled after a backend
// has successfully created the runtime but before the restore fence is dropped.
// It cannot veto recovery: settlement failures remain owed for retry, and a full
// disk must not turn a running replacement back into Lost.
//
// The fence is raised for the whole backend call so clients see the operation
// and hide Kill, and so the status poll — which skips any session with an op in
// flight — cannot read the teardown this call is performing as an independent
// death. ConfirmLive clears it on success; the failure path lowers it with
// ClearOp. It closes the asymmetry where the archived-restore path projects
// OpRestoring via BeginRestore but the lost-restore path did not.
//
// There is deliberately no unfenced variant (#3555). Both entry points — the
// manual Lost/Dead restore RPC and the daemon's automatic Lost-restore loop —
// come through here, because neither caller raises a lifecycle fence of its own
// and the automatic loop's only other protection is that it happens to run on
// the poll goroutine. A precondition that holds because of where its caller runs
// is not a precondition the next caller inherits.
func (i *Instance) RecoverFencedWithLiveBoundary(beforeLive func()) error {
	if err := i.BeginRecoverFence(); err != nil {
		return err
	}
	err := i.recoverUnderHeldFence(beforeLive)
	if err != nil {
		// ConfirmLive clears OpRestoring on success; lower it here on failure so
		// the row does not stay permanently busy. This method raised the fence, so
		// this method owns lowering it — the held variant below leaves that to the
		// caller that raised it, exactly as Respawn leaves it to EndLimitResume.
		i.EndRecoverFence()
	}
	return err
}

// RecoverHeldFencedWithLiveBoundary is RecoverFencedWithLiveBoundary for a caller
// that already holds the restore fence over a LONGER interval than the backend
// call — the manual Lost/Dead restore RPC, whose two network phases (a liveness
// probe and a pre-reap push bounded at 3m30s) run in front of it (#3586).
//
// It is a separate method rather than a re-entrant flag for the reason
// BeginLimitResume/Respawn are separate next door: the two legal orderings are
// made explicit instead of folded into one call that silently does different
// things depending on state it did not establish.
//
// The precondition is validated, not assumed, and it is validated through the
// SHARED ledger (RuntimeActionRecoverFenced) rather than a bare op comparison, so
// the pending-kill and startup-unknown vetoes that fence every other runtime entry
// point cover this one too. The caller owns the release: on failure the fence
// stays up for EndRecoverFence, and on success ConfirmLive clears it.
func (i *Instance) RecoverHeldFencedWithLiveBoundary(beforeLive func()) error {
	if err := i.ValidateRuntimeAction(RuntimeActionRecoverFenced); err != nil {
		return fmt.Errorf("recover: %w", err)
	}
	return i.recoverUnderHeldFence(beforeLive)
}

func (i *Instance) recoverUnderHeldFence(beforeLive func()) error {
	return i.withLiveBoundary(beforeLive, func() error { return i.currentBackend().Recover(i) })
}

// EndRecoverFence lowers the fence BeginRecoverFence raised, and reports whether
// it actually lowered one. Safe to defer unconditionally: it is a no-op once
// ConfirmLive has cleared the op on the success path, and it never disturbs an op
// some other owner raised.
//
// Deferring it is how the manual restore covers EVERY early return between the
// raise and the backend call — the probe-alive heal, the indeterminate refusal,
// the two durable-branch refusals, the failed pre-reap push — without each one
// having to remember. A missed path would leave the row permanently busy: the poll
// skips any session with an op in flight and every runtime action refuses it, which
// is strictly worse than the advertised-Kill bug the fence exists to fix.
//
// ClearOp is unconditionally legal, so the OpRestoring check is not about legality:
// it makes sure a kill or archive overlay that SUPERSEDED this fence is not cleared
// out from under its own owner — which is why the check and the clear share one
// critical section in clearOpIfHeld rather than being read-then-write.
func (i *Instance) EndRecoverFence() bool {
	return i.clearOpIfHeld(OpRestoring, "restore", nil)
}

// BeginRecoverFence validates the recover precondition and raises the restore
// fence in ONE critical section (#3555, the same defect #2997 fixed in
// BeginLimitResume next door).
//
// It is exported because the fence's owner is not always the backend call: the
// manual restore RPC raises it at the top of the operation so the fence is
// COEXTENSIVE with the claim that already refuses Kill at the admission gate
// (#3586), then continues through RecoverHeldFencedWithLiveBoundary. Raising and
// validating stay welded together here whichever caller does it, which is the
// property #3555 established and the reason there is still no way to raise this
// fence without validating, or to validate without raising.
//
// Splitting them is its own race, and the epoch guard cannot cover it: an
// observation landing in the gap is CURRENT, not stale, so nothing drops it, and
// tkMarkRestoring is keyed on the op axis alone — it would happily fence a
// liveness that had just been clobbered. Recovery would then run against a
// session that is no longer lost, which on a remote backend means replacing a
// sandbox that had just become reachable again and stranding its unpushed work.
//
// Under one lock there are only two arrivals: an observation applied before the
// critical section, which validation sees and refuses, and one blocked until
// after the raise, which the epoch guard drops as superseded. See
// lifecycleViewLocked, which documents this as the pattern.
func (i *Instance) BeginRecoverFence() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if err := i.lifecycleViewLocked().ValidateRuntimeAction(RuntimeActionRecoverLost); err != nil {
		return fmt.Errorf("recover: %w", err)
	}
	if err := i.transitionLocked(MarkRestoring()); err != nil {
		return fmt.Errorf("recover: raise restore fence: %w", err)
	}
	return nil
}

func (i *Instance) withLiveBoundary(beforeLive func(), run func() error) error {
	if beforeLive == nil {
		return run()
	}
	boundary := &runtimeLiveBoundary{fn: beforeLive}
	i.liveBoundaryMu.Lock()
	if i.liveBoundary != nil {
		i.liveBoundaryMu.Unlock()
		return fmt.Errorf("session %q already has a live boundary registered", i.Title)
	}
	i.liveBoundary = boundary
	i.liveBoundaryMu.Unlock()
	defer func() {
		i.liveBoundaryMu.Lock()
		if i.liveBoundary == boundary {
			i.liveBoundary = nil
		}
		i.liveBoundaryMu.Unlock()
	}()
	return run()
}

func (i *Instance) runLiveBoundary() {
	i.liveBoundaryMu.Lock()
	boundary := i.liveBoundary
	i.liveBoundaryMu.Unlock()
	if boundary != nil {
		boundary.once.Do(boundary.fn)
	}
}

// Respawn re-establishes the instance's backing session in place without a
// liveness precondition — the guard-free core of Recover. The usage-limit
// manual-retry (#1146, resumeFromLimitOutcome) uses it to re-spawn an agent that exited
// while blocked at a limit wall: that session is LiveLimitReached, which Recover's
// !Lost guard rejects, but the re-spawn mechanics are identical. The caller owns
// the precondition, enforced here before the guard-free backend core runs.
// BeginLimitResume validates the limit-resume precondition and raises the
// OpRespawning fence for the WHOLE resume, in one critical section. The caller owns
// it until EndLimitResume (or until ConfirmLive clears it on success).
//
// It is a separate method from Respawn for the reason SwapAgentProgram and
// RecordHandoffSwap are separate: the two legal orderings are made explicit rather
// than folded into one re-entrant call that silently does different things.
//
// The fence must cover the resume's whole destructive sequence, not just the backend
// call (#2997, and #3004 review). For an answered-dead REMOTE agent the daemon
// probes, then pushes the sandbox's unpushed work and durably records its branch,
// and only then re-spawns. That push is a network git operation and the longest
// phase of the resume; run unfenced it is exactly the window the poll walks into,
// observing the dead agent and applying LiveLost while no op is in flight. The
// resume then loses its own precondition and refuses, so the queued prompt is never
// delivered — the harm the fence exists to prevent, reached before the fence existed.
//
// Validation and the raise share i.mu because splitting them is its own race: a
// current observation landing in the gap is not stale, so the epoch guard cannot
// drop it, and tkBeginRespawn is keyed on the op axis alone — it would happily fence
// a liveness that had just been clobbered. See lifecycleViewLocked, which documents
// this as the pattern.
func (i *Instance) BeginLimitResume() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	view := i.lifecycleViewLocked()
	if pending := i.pendingAccountSwap; pending != nil && pending.To == i.Account {
		// A committed account swap whose post-commit respawn went blind
		// (ErrAccountSwapAgentTeardownBlind) is recoverable through the
		// alreadySet branches of resumeFromLimitLockedOutcome, and so is a
		// committed swap whose runtime provably died pending (#8022). The
		// explicit Retry RPC is the inspection the wedge's marker waits for;
		// LiveLimitReached is the shape RuntimeActionResumeLimit admits.
		view = committedSwapRecoveryView(view, LiveLimitReached)
	}
	if err := view.ValidateRuntimeAction(RuntimeActionResumeLimit); err != nil {
		return err
	}
	return i.transitionLocked(BeginRespawn())
}

// EndLimitResume lowers the fence BeginLimitResume raised. Safe to defer
// unconditionally: it is a no-op once ConfirmLive has cleared the op on the success
// path, and it never disturbs an op some other owner raised.
//
// Lowering it is not optional on the failure paths. A stranded fence leaves the
// session permanently busy — the poll skips it forever and every runtime action and
// lifecycle control refuses it as in-flight — which is worse than the clobber this
// whole mechanism exists to prevent.
// ClearOp is unconditionally legal (it only ever moves the op axis back to None and
// leaves liveness alone), so the OpRespawning check is not about legality: it makes
// sure a kill or archive overlay that SUPERSEDED this fence is not cleared out from
// under its own owner.
// Reports whether it actually lowered the fence, so a caller that must announce the
// released state to its clients can tell an effective release from a no-op and not
// publish a duplicate settled event on the path that already published one.
func (i *Instance) EndLimitResume() bool {
	return i.clearOpIfHeld(OpRespawning, "limit resume", func() {
		// A preflighted account replacement also fences lazy sibling starts. If the
		// identity was never committed, releasing the resume owns and retires that
		// provisional plan; a committed replacement keeps it until delivery clears
		// pendingAccountSwap. This runs inside clearOpIfHeld's lock rather than
		// after it, so a second admission cannot raise the fence and install a new
		// plan in the gap and have this retire THAT one.
		if i.pendingAccountSwap == nil {
			i.accountSwapLaunch = nil
		}
	})
}

// clearOpIfHeld lowers the in-flight fence ONLY while it is still the op the caller
// raised, deciding and clearing in ONE critical section.
//
// The two halves cannot be split (Codex on #3597), and the reason is the very case
// the comparison exists for. tkBeginKill is allowed-from-always — a kill supersedes
// any in-flight op — so a BeginKill landing after a released read lock and before
// the write lock would install OpKilling, and the fence owner's release would then
// clear a teardown overlay it was supposed to leave alone: Kill and Archive back on
// offer for a session whose teardown is already running. Read-then-write made that
// window real; one write lock removes it.
//
// It is shared rather than written twice because both fence owners want the identical
// rule, and a second copy is the one that would keep the split.
// cleared, when non-nil, runs under the same write lock right after the fence
// comes down, for state a fence owner must retire indivisibly with it.
func (i *Instance) clearOpIfHeld(held InFlightOp, operation string, cleared func()) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.inFlightOp != held {
		return false
	}
	if err := i.transitionLocked(ClearOp()); err != nil {
		log.WarningLog.Printf("%s: clearing the in-flight fence for %q: %v", operation, i.Title, err)
		return false
	}
	if cleared != nil {
		cleared()
	}
	return true
}

// Respawn re-spawns this session's runtime. It REQUIRES the caller to hold the
// limit-resume fence (BeginLimitResume): the fence has to be up before the daemon's
// probe-and-preserve phase, which runs well before this call, so raising one here
// would be too late to protect the sequence it belongs to.
//
// On success the backend ends in ConfirmLive, which is allowed from OpRespawning and
// clears it. On failure the fence stays up and the caller's EndLimitResume lowers it.
func (i *Instance) Respawn() error {
	return i.RespawnWithLiveBoundary(nil)
}

// RespawnWithLiveBoundary is Respawn with the same pre-ConfirmLive callback as
// RecoverFencedWithLiveBoundary. Limit recovery uses it to retire facts owned by the
// exited, limit-blocked process before its replacement becomes visible.
func (i *Instance) RespawnWithLiveBoundary(beforeLive func()) error {
	if op := i.GetInFlightOp(); op != OpRespawning {
		return fmt.Errorf("respawn of %q requires the limit-resume fence (in-flight op is %s)", i.Title, opLabel(op))
	}
	return i.withLiveBoundary(beforeLive, func() error { return i.currentBackend().Respawn(i) })
}

// PrepareAgentSwap resolves and validates the incoming launch while the outgoing
// agent is still untouched. The returned immutable plan is the only value
// SwapAgent accepts, so the checked command and the launched command cannot drift.
func (i *Instance) PrepareAgentSwap(target string) (AgentSwapPlan, error) {
	if err := i.ValidateRuntimeAction(RuntimeActionHandoff); err != nil {
		return AgentSwapPlan{}, err
	}
	if err := i.ValidateHandoffTarget(target); err != nil {
		return AgentSwapPlan{}, err
	}
	if !i.Capabilities().Handoff {
		return AgentSwapPlan{}, ErrHandoffUnsupported
	}
	return i.currentBackend().PrepareAgentSwap(i, target)
}

// SwapAgent executes a prepared runtime replacement. The daemon must already
// have raised OpReplacing and recorded plan.target as Instance.Program. Success
// deliberately leaves that fence raised: the replacement is not a completed
// handoff until the daemon has delivered (or explicitly parked) its mission.
func (i *Instance) SwapAgent(plan AgentSwapPlan) (InstanceData, error) {
	view := i.LifecycleView()
	if view.InFlightOp != OpReplacing {
		return InstanceData{}, fmt.Errorf("session %q has no agent replacement in flight", i.Title)
	}
	if !i.Capabilities().Handoff {
		return InstanceData{}, ErrHandoffUnsupported
	}
	if target := i.AgentProgram(); target != plan.target || strings.TrimSpace(plan.program) == "" {
		return InstanceData{}, fmt.Errorf("session %q handoff plan no longer matches its recorded target", i.Title)
	}
	// A record still carrying an account at this boundary skipped the handoff
	// transaction's scope decision (#4428); refuse before any pane is touched.
	if err := i.handoffUnsettledAccountError(plan); err != nil {
		return InstanceData{}, err
	}
	if plan.conversation.HasID() {
		i.SetAgentConversation(plan.conversation)
	}
	if err := i.currentBackend().SwapAgent(i, plan); err != nil {
		return InstanceData{}, err
	}
	// Returning the durable projection from the successful runtime operation
	// makes it impossible for a caller to checkpoint the target before the
	// backend has actually established it.
	return i.handoffStorageCheckpoint(), nil
}

// CloseAttachOnly releases resources this instance opened to view or drive its
// session without destroying the session, worktree, or off-box workspace. Use it
// — never Kill — to discard a duplicate Instance built from disk that lost a
// race to the canonical tracked Instance (#867); see Backend.CloseAttachOnly.
func (i *Instance) CloseAttachOnly() error {
	return i.currentBackend().CloseAttachOnly(i)
}

// CheckAndHandleTrustPrompt checks for and dismisses the trust prompt for supported programs.
func (i *Instance) CheckAndHandleTrustPrompt() bool {
	return i.currentBackend().CheckAndHandleTrustPrompt(i)
}

// heldDialogRefusal is the error a send reports when CheckAndHandleTrustPrompt
// left the pane held: what the gate is waiting on, and where a person answers
// it. The subject comes from the gate's own closed vocabulary
// (HeldTrustSubject), never from pane text (#8296).
func (i *Instance) heldDialogRefusal() error {
	subject, hint := "", ""
	i.mu.RLock()
	ts := i.tmuxLocked()
	i.mu.RUnlock()
	if ts != nil {
		subject = ts.HeldTrustSubject()
		hint = tmux.DialogHoldSendHint(ts.HeldDialogKind())
	}
	if subject == "" {
		subject = "a trust or setup screen it is holding"
	}
	if hint != "" {
		hint = " (" + hint + ")"
	}
	return fmt.Errorf("prompt not delivered: af is holding %s — answer it in the session's agent tab, then resend%s", subject, hint)
}

// HeldDialogKind is the kind of what this session's own trust gate held on
// its last check, "" when it held nothing or runs elsewhere. Unlike
// DialogHold it needs no settle time: a create reads it to tell a screen only
// the user answers from one that may still clear (#8341).
func (i *Instance) HeldDialogKind() tmux.DialogHoldKind {
	i.mu.RLock()
	ts := i.tmuxLocked()
	i.mu.RUnlock()
	if ts == nil {
		return ""
	}
	return ts.HeldDialogKind()
}

// Capabilities returns the backing runtime's capability descriptor (#1592
// Phase 1). A nil backend (a not-yet-initialised instance) reports local
// full parity: the UI treats a backend-less instance as a capable local
// session, so returning the zero value instead would be an incoherent
// descriptor (local workspace but every capability off) and would regress
// e.g. the tab-management footer.
//
// The backend read is synchronized (#2096): the daemon's restore loops consult
// Capabilities().Recover BEFORE taking the instance's opLock, so it runs
// concurrently with a restore rebinding the backend.
func (i *Instance) Capabilities() Capabilities {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.capabilitiesLocked()
}

// capabilitiesLocked is Capabilities' already-locked half, for callers that
// already hold i.mu (LifecycleView resolves the recover capability inside its
// single read-locked snapshot). It must NOT take the lock itself: sync.RWMutex is
// not reentrant, so a nested RLock deadlocks against a queued writer — which on
// this path is exactly the restore goroutine the lock exists to exclude.
func (i *Instance) capabilitiesLocked() Capabilities {
	if i.backend == nil {
		return (&LocalBackend{}).Capabilities()
	}
	caps := i.backend.Capabilities()
	// A sandbox whose agent-server advertises the tab API serves shell and
	// process tabs off-box (#5571 W4.5): the static backend declaration is the
	// floor, the cached advertisement lifts it. Cache read only — no network
	// under i.mu.
	if caps.Workspace == WorkspaceRemote && (i.offBoxTabAPILocked() || i.projectedTabManagement) {
		caps.TabManagement = true
	}
	// A sandbox whose agent-server advertises the swap route can hand its agent
	// off in place (#5571 W7.5), by the same cached-advertisement rule.
	if caps.Workspace == WorkspaceRemote && handoffInPlaceBackend(i.backend.Type()) && i.offBoxSwapAPILocked() {
		caps.Handoff = true
	}
	return caps
}

// GetBackend returns the backend for the instance (mainly for testing).
func (i *Instance) GetBackend() Backend {
	return i.currentBackend()
}

// SetBackend sets the backend for the instance (mainly for testing). It writes
// under i.mu to match bindProvisionResult, so a test swapping the backend cannot
// race a reader on a background tick.
func (i *Instance) SetBackend(b Backend) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.backend = b
	i.touchLocked()
}
