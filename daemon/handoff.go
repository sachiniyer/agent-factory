package daemon

import (
	"errors"
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/session"
)

// HandoffSessionRequest asks the daemon to continue a session under a different
// agent, in place (#2013).
type HandoffSessionRequest struct {
	Title  string `json:"title"`
	RepoID string `json:"repo_id"`
	// ID is the session's stable id; see KillSessionRequest.ID. When non-empty
	// the daemon resolves by id first. The TUI sends it so picker intent cannot
	// move to a same-title replacement while a modal is open; the repo-scoped CLI
	// keeps the legacy title path.
	ID string `json:"id"`
	// To is the incoming agent (a supported agent enum name).
	To      string `json:"to"`
	Account string `json:"account,omitempty"`
	// Brief optionally replaces the session's stored prompt as the mission handed
	// to the incoming agent. It is what a user typed at handoff time, so it wins:
	// more specific and more current than a prompt stored at create time.
	Brief string `json:"brief"`
	// Backend moves the session to another backend instead (#8656): "hook" (a
	// provision_cmd sandbox) or "local" (back from one). Only
	// BackendMoveHandoffMethod honours it; every other handoff method refuses a
	// request that sets it, so an older daemon can never drop it and run an
	// ordinary handoff.
	Backend string `json:"backend,omitempty"`
	// DiscardIgnored lets a move back to local leave the sandbox's ignored files
	// behind, to be deleted with it; without it they refuse the move. Only a
	// move to local honours it.
	DiscardIgnored bool `json:"discard_ignored,omitempty"`
	// DiscardIgnoredPaths is the list of ignored files a user confirmed
	// discarding, exactly as they were shown it (the TUI and web always send
	// it; the CLI may omit it). It implies DiscardIgnored, and covers only
	// those files: if the sandbox's list changed since, the move is refused
	// again with the new list.
	DiscardIgnoredPaths []string `json:"discard_ignored_paths,omitempty"`
}

// discardsIgnored reports whether the request consents to discarding the
// sandbox's ignored files, by --discard-ignored or by naming them.
func (req HandoffSessionRequest) discardsIgnored() bool {
	return req.DiscardIgnored || len(req.DiscardIgnoredPaths) > 0
}

// AccountAwareHandoffMethod is the version-bound mutation endpoint used by
// first-party clients. Its presence on the daemon that receives the request is
// the capability check: a daemon predating account-aware handoffs cannot serve
// this method, so it refuses before any legacy agent-only mutation can run.
const AccountAwareHandoffMethod = "HandoffSessionV2"

// crossAgentConversationReason is the stated conversation outcome for a
// handoff that replaced the agent program: providers cannot read each other's
// transcripts, so the incoming agent always starts a fresh conversation
// (#6768).
const crossAgentConversationReason = "the incoming agent is a different program and cannot read the previous agent's conversation"

type HandoffSessionResponse struct {
	OK          bool   `json:"ok"`
	FromAccount string `json:"from_account,omitempty"`
	ToAccount   string `json:"to_account,omitempty"`
	// From and To are the outgoing and incoming agents, echoed so a client can
	// report the swap without re-reading the snapshot.
	From string `json:"from"`
	To   string `json:"to"`
	// HeadSHA is the branch tip at swap time — the attribution boundary.
	HeadSHA string `json:"head_sha,omitempty"`
	// Conversation is what the incoming agent can read of the previous
	// conversation (#6768): the carry a same-agent account handoff committed,
	// or the reason it starts fresh — a different program, a carry that could
	// not complete, or an account boundary the transcript cannot cross. The
	// zero value answers "carried: false"; the delivery obligation's
	// retirement writes the same answer onto the handoff ledger entry, so it
	// is still there to be read afterwards.
	Conversation session.HandoffConversation `json:"conversation"`
	// FromBackend and ToBackend name a backend move's two sides (#8656);
	// Workspace is where the session now lives, and LeftBehind, on a move to
	// hook, the local worktree it left, moved aside and kept.
	FromBackend string `json:"from_backend,omitempty"`
	ToBackend   string `json:"to_backend,omitempty"`
	Workspace   string `json:"workspace,omitempty"`
	LeftBehind  string `json:"left_behind,omitempty"`
	// IgnoredDeleted is a move back's ignored files, discarded with the
	// sandbox (--discard-ignored): the complete list, as data. Empty on a move
	// to hook, as LeftBehind is on a move back.
	IgnoredDeleted []string `json:"ignored_deleted,omitempty"`
	MutationOutcome
}

func (s *controlServer) HandoffSession(req HandoffSessionRequest, resp *HandoffSessionResponse) error {
	if err := s.requireStateMutationAdmission(); err != nil {
		return err
	}
	if err := validateRPCRepoID(req.RepoID); err != nil {
		return err
	}
	if strings.TrimSpace(req.Backend) != "" || req.discardsIgnored() {
		return errBackendNeedsMoveMethod
	}
	result, err := s.manager.HandoffSession(req)
	*resp = result
	if !resp.record(err) {
		return err
	}
	resp.OK = true
	return nil
}

// HandoffSessionV2 binds account-aware admission and the destructive handoff to
// one request. Keep the implementation in HandoffSession so legacy callers and
// this versioned entry point share exactly one mutation path.
func (s *controlServer) HandoffSessionV2(req HandoffSessionRequest, resp *HandoffSessionResponse) error {
	return s.HandoffSession(req, resp)
}

// HandoffSession swaps a session's agent in place, keeping its workspace,
// branch, tabs, task binding, and identity (#2013, design decision D3).
//
// The sequence and why it is ordered this way:
//
//  1. Resolve and preflight the exact launch command BEFORE touching anything.
//     An unsupported backend, unknown/same target, missing executable, or env
//     wrapper af cannot model must fail without having killed a working agent.
//  2. Remember the outgoing identity and reason for the mission.
//  3. Raise OpReplacing, then rewrite Program + append the provisional ledger.
//  4. Stop the old agent using the prepared plan and confirm it stopped.
//  5. Freeze the branch summary and ledger tip, then start the new runtime
//     while KEEPING the fence raised. No incoming work can enter this capture.
//  6. Wait for readiness, dismiss trust UI, and deliver the mission. A usage
//     limit here atomically parks the incoming runtime with that mission pending.
//  7. Settle the fence, then persist and begin generation-scoped capture.
//
// Rollback: if the runtime swap fails, step 3's state change is reverted, because
// a record claiming the session runs claude while the pane still runs codex is
// worse than no handoff at all — every subsequent decision keyed off
// Instance.Program would be wrong. If the swap SUCCEEDS but readiness cannot be
// established, the record becomes startup-unknown rather than claiming a
// healthy incoming runtime. If readiness succeeds but the mission paste fails,
// the exact rendered brief and OpReplacing fence remain durable. Automatic
// recovery proceeds only from mission-scoped proof that delivery did not occur;
// neither failure is flattened into a false Running state.
//
// Locking mirrors resumeFromLimitOutcome exactly: per-(repo,title) target lock FIRST,
// then the per-session op lock (#2006's canonical target-before-op order), with
// a re-verification under both. The target lock is what serializes this swap's
// prompt delivery against a concurrent DeliverPrompt to the same pane.
func (m *Manager) HandoffSession(req HandoffSessionRequest) (HandoffSessionResponse, error) {
	instance, repoID, title, _, _, err := m.resolveActionSession(req.ID, req.Title, req.RepoID)
	if err != nil {
		return HandoffSessionResponse{}, err
	}
	if instance == nil {
		return HandoffSessionResponse{}, fmt.Errorf("session %q not found", req.Title)
	}
	// Key everything off the RESOLVED title, never the request's: an id-resolved
	// handoff may carry a stale or empty title, and the locks below must name the
	// session actually being swapped.
	req.Title = title

	// Capability answers whether this backend IMPLEMENTS handoff. The shared
	// runtime-action guard answers the prior question: whether this row currently
	// has a live runtime that may be replaced. Keeping state first prevents an
	// Archived/Lost/Dead row from being reanimated through a capable backend
	// instead of its restore path (#2231).
	// The reserved-root refusal is part of that shared guard now, not a separate
	// check here (#2436). It lived here alone, which meant the TUI — which asks
	// ValidateRuntimeAction and nothing else before opening its picker — could not
	// see it, and only discovered the refusal after the user chose an agent and
	// confirmed. Moving it into the predicate both sides already call is what stops
	// the two from disagreeing about the same session again.
	//
	// The check sees the request's target: a handoff that names the account a
	// committed swap already moved this session to is the retry that refusal
	// advertises, not a second lifecycle action (#4393). Every other target —
	// and every other lifecycle axis — still refuses.
	if err := instance.ValidateHandoffRuntimeAction(req.To, req.Account); err != nil {
		return HandoffSessionResponse{}, err
	}
	// Resume a paused row before the swap reaches its remote (#5571 W11): a
	// handoff is a remote op, and the refusals above are daemon-side facts so
	// a refused handoff never wakes the host.
	if err := m.ensureRemoteAwake(repoID, instance); err != nil {
		return HandoffSessionResponse{}, err
	}
	if strings.TrimSpace(req.Account) != "" {
		return m.handoffAccount(req, instance, repoID)
	}
	target := strings.TrimSpace(req.To)
	if err := instance.ValidateHandoffTarget(target); err != nil {
		return HandoffSessionResponse{}, err
	}
	if !instance.Capabilities().Handoff {
		return HandoffSessionResponse{}, session.ErrHandoffUnsupported
	}
	key := daemonInstanceKey(repoID, instance.Title)
	m.mu.Lock()
	if _, killing := m.killsInFlight[key]; killing {
		m.mu.Unlock()
		return HandoffSessionResponse{}, fmt.Errorf("session %q is being killed", req.Title)
	}
	m.mu.Unlock()

	unlock := m.lockTarget(repoID, instance.Title)
	defer unlock()

	opLock := m.opLockFor(key)
	if !opLock.TryLock() {
		return HandoffSessionResponse{}, fmt.Errorf("session %q is busy with another operation", req.Title)
	}
	defer opLock.Unlock()

	// Re-verify under the locks: a kill or archive may have started, or another
	// handoff may have already moved this session to the requested agent.
	m.mu.Lock()
	current := m.instances[key]
	_, killing := m.killsInFlight[key]
	m.mu.Unlock()
	if killing || current != instance {
		return HandoffSessionResponse{}, fmt.Errorf("session %q is no longer available to hand off", req.Title)
	}
	if err := instance.ValidateRuntimeAction(session.RuntimeActionHandoff); err != nil {
		return HandoffSessionResponse{}, err
	}
	if err := instance.ValidateHandoffTarget(target); err != nil {
		return HandoffSessionResponse{}, err
	}
	// A scoped account belongs to one agent, so it can never be carried onto a
	// different one unchanged (#4428). The capability question is judged on the
	// command the plan froze, in exactly one place: an earlier enum check would
	// misclassify an override in both directions — `program_overrides.aider =
	// "codex"` would drop the scope onto a scopable launch, and
	// `program_overrides.codex = "aider"` would refuse a --account no Aider
	// namespace could ever honor (#4430 review). An incoming agent WITH an
	// account namespace must be given its own account explicitly —
	// handoffAccount owns that transaction, and this refusal names the flag
	// that reaches it. One WITHOUT has no namespace the name could resolve in,
	// so there is no identity to guess: the record drops the scope in the same
	// mutation that rewrites the program, and the response reports the drop on
	// from_account.
	fromAccount, _ := instance.AccountSelection()
	plan, err := instance.PrepareAgentSwap(target)
	if err != nil {
		// PrepareAgentSwap resolves the command BEFORE preflight checks it, so
		// a failed plan carries no frozen answer — but the same resolution can
		// be re-run without preflight, and must be when a scope is at stake: a
		// target that is BOTH unlaunchable AND scopable-resolved still gets the
		// refusal, because --account is the remedy the user can act on while
		// the preflight detail would send them to install an agent they were
		// never going to reach. The plan failed, so this resolution is the best
		// available answer — the same one the failed plan computed — and a
		// retry re-resolves anyway. Only a scopable resolution — or an
		// unclassifiable one, which can never be proven safe for the scope
		// either — earns the refusal; anything else leaves preflight to name
		// the real blocker.
		if fromAccount != "" {
			effective, rerr := session.HandoffEffectiveAgentForPath(instance.Path, target)
			if rerr != nil {
				// The project's config could not be read (#7077): there is no
				// resolution to classify, and the plan failed on the same read,
				// so its actionable error is the blocker worth naming.
				return HandoffSessionResponse{}, fmt.Errorf("cannot hand %q off to %s: %w", req.Title, target, rerr)
			}
			if _, scopable := sessionenv.SupportsAccounts(effective); scopable {
				return HandoffSessionResponse{}, scopedAccountHandoffRefusal(
					req.Title, instance.CurrentAgentName(), fromAccount, target, effective)
			}
			// Unclassifiable earns the scope refusal for the same reason a
			// scopable resolution does: the command can never carry this
			// session's identity, so its classification — not the launch
			// detail — is the blocker worth naming (#4430 review, D1).
			if effective == "" {
				return HandoffSessionResponse{}, fmt.Errorf(
					"session %q is scoped to %s account %q, and %s resolves to a command af cannot classify as an agent — it cannot be proven to either carry or safely drop that scope; point program_overrides.%s at a literal agent command or choose another target",
					req.Title, instance.CurrentAgentName(), fromAccount, target, target)
			}
		}
		return HandoffSessionResponse{}, fmt.Errorf("cannot hand %q off to %s without stopping its current agent: %w", req.Title, target, err)
	}
	// Unconditional on scopable(effective): gating this on effective != target
	// would let a config flip between admission and the plan freeze slip a
	// scopable command past the only check that sees it. The frozen command is
	// the authority — a refusal here can never describe a launch the plan did
	// not already commit to.
	if fromAccount != "" {
		if _, scopable := sessionenv.SupportsAccounts(plan.EffectiveAgent()); scopable {
			return HandoffSessionResponse{}, scopedAccountHandoffRefusal(
				req.Title, instance.CurrentAgentName(), fromAccount, target, plan.EffectiveAgent())
		}
		// "" means the resolved command is not a provable agent invocation — a
		// wrapper like `npx codex` may launch a scopable agent underneath. The
		// --account path refuses the same command because it cannot prove the
		// target carries a scope; here the refusal is because af cannot prove
		// the target does NOT carry one, and a durable pin is never dropped on
		// an unproven answer (#4430 review, D1).
		if plan.EffectiveAgent() == "" {
			return HandoffSessionResponse{}, fmt.Errorf(
				"session %q is scoped to %s account %q, and %s resolves to a command af cannot classify as an agent — it cannot be proven to either carry or safely drop that scope; point program_overrides.%s at a literal agent command or choose another target",
				req.Title, instance.CurrentAgentName(), fromAccount, target, target)
		}
		// The descope path clears the account inside the record transaction,
		// but SwapAgent restarts only the agent pane: a sibling shell or
		// process tab — and the VS Code editor, which the account-swap family
		// already refuses for this class — keeps running under the dropped
		// account's environment while the record reports ambient. One session
		// cannot carry two identities, so refuse rather than split it; the
		// account-capable target above is the alternative that keeps the tabs
		// (#4430 review round 2).
		if names := credentialBearingHandoffSiblings(instance); len(names) > 0 {
			return HandoffSessionResponse{}, fmt.Errorf(
				"session %q is scoped to %s account %q and %s cannot carry that scope, but tab(s) %s still run under the dropped account's environment — close them first, or hand off to an account-capable target with --account",
				req.Title, instance.CurrentAgentName(), fromAccount, target, strings.Join(names, ", "))
		}
		// The same fence must cover the processes whose close already committed:
		// a PendingTabCleanup handle is a tmux session whose teardown was never
		// confirmed, so its process can still be running under the dropped
		// account's environment while the roster reports it gone (#4430 review).
		// Closing again is impossible — the tab is already removed — so the
		// remedy is the cleanup sweep the next daemon start runs, exactly the
		// refusal the account-swap path gives for the same handle set.
		if pending := instance.PendingTabCleanup(); len(pending) > 0 {
			return HandoffSessionResponse{}, fmt.Errorf(
				"session %q is scoped to %s account %q and %s cannot carry that scope, but %d prior tab teardown(s) remain unconfirmed and may still run under the dropped account's environment — restart af to retry that cleanup, then retry the handoff, or hand off to an account-capable target with --account",
				req.Title, instance.CurrentAgentName(), fromAccount, target, len(pending))
		}
	}

	outgoing := instance.CurrentAgentName()

	// Preserve intent before the swap; branch work is frozen only after stop.
	reason := session.HandoffReasonManual
	if instance.LimitReached() {
		reason = session.HandoffReasonUsageLimit
	}
	var brief session.MissionBrief
	conversationCapture := plan.ConversationCapture()

	// Fence the close/start window before either the record or runtime changes.
	// New polls skip OpReplacing; a poll already observing the outgoing pane sees
	// the bumped state epoch and cannot apply that stale result to the incoming one.
	if err := instance.Transition(session.BeginHandoff()); err != nil {
		return HandoffSessionResponse{}, err
	}
	entry, err := instance.RecordHandoffSwap(target, plan.EffectiveAgent(), reason, "", false)
	if err != nil {
		_ = instance.Transition(session.AbortHandoff())
		return HandoffSessionResponse{}, err
	}

	plan = plan.WithPostStopCapture(func() error {
		var captureErr error
		brief, captureErr = instance.CaptureHandoffBrief(&entry, req.Brief)
		return captureErr
	})
	// Make the incoming record durable BEFORE the incoming runtime starts, as
	// an account swap makes its new identity durable before its spawn (#7215).
	// From the moment the incoming pane can write a transcript, the disk names
	// the incoming agent, its conversation and the mission it is owed. Without
	// this, a crash between the spawn and the post-swap checkpoint below left the
	// disk naming the outgoing agent over a pane running the incoming one, and the
	// incoming conversation in no record. A failed write refuses the start, so
	// nothing runs that the record does not name. A sandbox swap starts its
	// replacement inside the agent-server, with no boundary on the host to write
	// at, so it keeps the post-swap checkpoint alone.
	wroteBeforeStart := false
	plan = plan.WithBeforeStart(func() error {
		wroteBeforeStart = true
		checkpoint := handoffMissionCheckpoint(instance.HandoffCheckpointBeforeStart(), req.Brief, brief.Render())
		if err := m.persistHandoffCheckpointErr(repoID, instance, checkpoint); err != nil {
			return fmt.Errorf("could not record the handoff to %s before starting it: %w", target, err)
		}
		return nil
	})

	checkpoint, swapErr := instance.SwapAgent(plan)
	if swapErr != nil {
		// Put the record back: SwapAgent did not confirm an incoming runtime, so
		// recording a completed handoff would make later resume/readiness decisions
		// target an agent af never established. Expected target/config failures were
		// already rejected by PrepareAgentSwap before teardown; this is the narrow
		// runtime/infrastructure failure path.
		if rbErr := instance.RevertHandoff(entry); rbErr != nil {
			m.err().Printf("handoff %q: swap failed (%v) AND the record could not be reverted (%v); "+
				"the session's recorded agent may not match its running one", req.Title, swapErr, rbErr)
		}
		_ = instance.Transition(session.AbortHandoff())
		if wroteBeforeStart {
			// The incoming record reached disk (or a write of it was attempted)
			// before the start that did not happen: put the outgoing record back
			// there too, as the account swap's settle does on a failed commit.
			if err := m.persistAndPublishInstanceErr(repoID, instance); err != nil {
				m.err().Printf("handoff %q: swap failed (%v) AND the restored record could not be persisted (%v); "+
					"a restart may bring the session back as %s", req.Title, swapErr, err, target)
			}
		}
		return HandoffSessionResponse{}, fmt.Errorf("failed to hand %q off to %s: %w", req.Title, target, swapErr)
	}
	mission, headSHA := brief.Render(), brief.Work.HeadSHA
	delivery := prepareHandoffDelivery(handoffDelivery{
		repoID: repoID, key: key, title: req.Title, target: target, mission: mission,
		instance: instance, conversationCapture: conversationCapture,
	})

	// The runtime this session's failure history was about is gone (#1794).
	m.noteRuntimeReplaced(repoID, instance)
	// SwapAgent built the crash checkpoint before the runtime-clear chokepoint.
	// Retire the same predecessor-owned idle facts in that value; otherwise a
	// daemon crash during readiness restores them onto the incoming agent.
	checkpoint = checkpoint.WithoutIdleEvidence()

	// A successful backend swap does not clear the replacement fence yet. That is
	// intentional: a fresh idle prompt before delivery is not a completed task
	// run, and the status poll must not observe it as one. Settling below clears
	// any OUTGOING usage-limit block as part of the incoming agent's outcome. That
	// is the opposite of what the #1146 respawn arm does — that path deliberately
	// re-applies the block, because there the same agent is coming back and stays
	// parked until its pending prompt lands.
	//
	// Here the pane is running a DIFFERENT agent. The old block described the
	// outgoing agent's plan; re-applying it would badge a healthy incoming session
	// [limit]. A NEW limit observed while waiting for that incoming agent is a
	// different fact and parks through ParkHandoff below.
	//
	// An operator-supplied brief becomes the durable goal for later limit resumes
	// and handoffs; replaying the create-time prompt would send the new agent back
	// to an obsolete mission.
	if override := strings.TrimSpace(req.Brief); override != "" {
		instance.SetPrompt(override)
	}
	// The incoming runtime now exists, but its takeover context does not. Record
	// that exact rendered mission in memory and in the post-swap checkpoint BEFORE
	// waiting for readiness: if the daemon exits anywhere in that potentially
	// minute-long window, the restored row has an explicit delivery obligation
	// instead of silently claiming an instruction-less agent is complete.
	instance.SetPendingHandoffMission(mission)
	checkpoint = handoffMissionCheckpoint(checkpoint, req.Brief, mission)
	// The process swap is already irreversible, so checkpoint its durable facts
	// before the readiness wait. Memory stays fenced, but a daemon crash in this
	// window must restore the incoming Program rather than lie that the outgoing
	// agent still owns the pane. The projection also clears any outgoing-provider
	// limit state, matching CommitHandoff's recovery posture.
	//
	// This is also where the swap becomes visible to every OTHER client (#2782).
	// Announcing it HERE rather than only at settlement is what the readiness wait
	// makes necessary: it can run for a minute, and until it returns the rail in a
	// second window would otherwise still offer the outgoing agent — including in
	// the handoff picker, which excludes the current agent and would therefore
	// exclude the wrong one. The event carries the LIVE projection, so those clients
	// see the incoming agent WITH the fence raised, not a settled row.
	if err := m.persistHandoffCheckpointErr(repoID, instance, checkpoint); err != nil {
		// Preserve the existing best-effort persist contract: delivery can still
		// make the live agent useful, and the final settled write retries below.
		m.warn().Printf("handoff %q: failed to persist the post-swap checkpoint before mission delivery: %v", req.Title, err)
	}

	// A --to handoff always replaces the program: the incoming agent starts a
	// fresh conversation, and the response says why rather than leaving the
	// caller to infer it from From != To (#6768).
	response := HandoffSessionResponse{OK: true, From: outgoing, To: target, HeadSHA: headSHA, FromAccount: fromAccount,
		Conversation: session.HandoffConversation{CarryFailure: crossAgentConversationReason}}
	if err := m.deliverHandoffMission(delivery); err != nil {
		// SwapAgent already installed the incoming runtime. Preserve the resolved
		// identity and classify every later delivery/settlement failure as
		// committed so callers cannot present it as a safe refusal to retry.
		return response, &mutationCommittedError{err: err}
	}
	m.info().Printf("handoff: session %q swapped %s → %s at %s", instance.Title, outgoing, target, shortSHA(headSHA))

	return response, nil
}

// handoffMissionCheckpoint projects a handoff's checkpoint as the durable
// record of an incoming runtime that is owed mission: the predecessor's idle
// facts dropped, an operator --brief as the durable goal, and the mission
// pending and not yet delivered. The record written before the start (#7215)
// and the one written after it carry the same obligation.
func handoffMissionCheckpoint(checkpoint session.InstanceData, brief, mission string) session.InstanceData {
	checkpoint = checkpoint.WithoutIdleEvidence()
	if override := strings.TrimSpace(brief); override != "" {
		checkpoint.Prompt = override
	}
	checkpoint.PendingHandoffMission = mission
	checkpoint.HandoffDeliveryStatus = session.PromptNotDelivered
	return checkpoint
}

func shortSHA(sha string) string {
	sha = strings.TrimSpace(sha)
	if len(sha) > 12 {
		return sha[:12]
	}
	if sha == "" {
		return "(no commits)"
	}
	return sha
}

// scopedAccountHandoffRefusal is the one refusal a scoped session gets for a
// scopable incoming agent, named at the RESOLVED agent so a program_overrides
// redirect explains itself. Both admission sites emit it — the frozen plan's
// EffectiveAgent when PrepareAgentSwap succeeded, and the same resolution
// re-run when it failed (the refusal, not the preflight detail, is what the
// user can act on there).
func scopedAccountHandoffRefusal(title, current, account, target, effective string) error {
	if effective != target {
		return fmt.Errorf(
			"session %q is scoped to %s account %q, and %q resolves to %s — specify a target account with --account before handing it off",
			title, current, account, target, effective)
	}
	return fmt.Errorf(
		"session %q is scoped to %s account %q; specify a target account with --account before handing it off to %s",
		title, current, account, target)
}

// IsHandoffUnsupported reports whether err is the backend-restriction sentinel,
// so a client can render the restriction rather than match on prose.
func IsHandoffUnsupported(err error) bool {
	return errors.Is(err, session.ErrHandoffUnsupported)
}
