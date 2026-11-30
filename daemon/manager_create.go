package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/sachiniyer/agent-factory/task"
)

// testHookCreateLimitObservedBeforePublication pauses a limit-parked create
// after its observation is installed but before the row is published. Tests use
// it to exercise account-swap admission at that exact boundary. No-op in
// production.
var testHookCreateLimitObservedBeforePublication = func() {}

// createSession is one session-create attempt. CreateSession, the exported
// entry point, wraps it in the task-fire worktree-setup retry (#7969): a fire
// whose start died inside `git worktree add` — and whose failed-create teardown
// proved it left nothing behind — is re-attempted a small bounded number of
// times, because the observed transient clears in well under a second.
func (m *Manager) createSession(ctx context.Context, req CreateSessionRequest) (_ session.InstanceData, retErr error) {
	// CreateSession owns the portion of the pre-reservation boundary before it
	// delegates to reserveCreate. That function takes ownership from its entry to
	// the exact reservedTitles commit. The two defers make the whole interval
	// exhaustive without double-wrapping reserveCreate's errors.
	reservationBoundaryDelegated := false
	defer func() {
		if !reservationBoundaryDelegated {
			retErr = taskPreflightError(req.TaskOrigin, req.TaskID, req.TaskRepoID, retErr)
		}
	}()

	// Own the create's lifetime: cancel derives a child context that is cancelled
	// the instant this returns (success, failure, or panic), so the readiness poll
	// StartAndSendPromptWithConversationCapture runs can never outlive the create
	// and keep capturing the pane — the amp hang, where a create that never
	// reached ready left a poll spinning under the per-repo start lock and pinned
	// the daemon. A caller context cancelled early (an abandoned create) tears it
	// down even sooner.
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// One config snapshot for the whole create (#2480): default_program,
	// session_env_passthrough, and every other per-op key read THIS generation, so
	// a config save that races the create can never pair one key's old value with
	// another key's new value. A per-use m.Config() inside the create is exactly the
	// torn read the op-entry rule prevents. (branch_prefix is a NAMED EXCEPTION — it
	// still reads the frozen m.cfg across the title-reservation helpers; making it
	// hot-reloadable is a fast-follow, so ApplyConfig reports it pending.)
	cfg := m.Config()

	if req.Program == "" {
		// Default from the repo-resolved config so an in-repo default_program
		// applies to daemon-created sessions (task runs, API creates) too.
		//
		// This is the ONE place the no-explicit-program default is decided, and
		// ListPrograms (#1970) answers by calling the same function rather than
		// restating the precedence — so the program a picker labels "repo default"
		// cannot disagree with the one a real create picks.
		//
		// A project config that cannot be read refuses the create rather than
		// start it on the global default (#7077 review).
		program, err := defaultProgramFor(cfg.DefaultProgram, req.RepoPath)
		if err != nil {
			return session.InstanceData{}, fmt.Errorf("cannot pick the default program for this session: %w", err)
		}
		req.Program = program
	}
	// The project's default credential account (#3386), from the same op-entry
	// snapshot. It runs after the program is settled — an account belongs to ONE
	// agent, so which registry the default is read from depends on the program this
	// create actually resolved to — and BEFORE reserveCreate, so a default that
	// cannot be honoured costs no worktree, branch or tmux session. An explicit
	// Account is left exactly as the client sent it.
	if err := applyDefaultAccount(cfg, &req); err != nil {
		return session.InstanceData{}, err
	}
	reservationBoundaryDelegated = true
	repo, title, release, renamedArchived, admissionBackendKind, err := m.reserveCreateForSession(req)
	if err != nil {
		return session.InstanceData{}, err
	}
	defer release()
	// Bind the committed (collision-suffixed) title onto the task's durable fire
	// marker (#5503) — outside the manager lock, since a write on the AF home
	// must never hold m.mu, but after reserveCreate returns so the recorded
	// title is the one the admission actually committed. A daemon killed from
	// here on leaves a marker naming this title, which is what the replay's
	// reconcile uses to prove ownership of the leftovers. No-op for creates
	// that carry no marker.
	fireTask := req.TaskID
	if fireTask != "" {
		noteTaskFireTitle(fireTask, title)
	}
	workspace := repo.WorkspacePath()

	// reserveCreate may have renamed a colliding archived session to free this
	// title (feat: reuse archived name). Publish its new name onto the events plane
	// so the TUI + web rail relabel the archived row (it stays selectable/restorable
	// under the new title). Done after reserveCreate released m.mu so the fan-out
	// never runs under the manager lock.
	if renamedArchived != nil {
		m.publishEvent(agentproto.EventSessionUpdated, *renamedArchived)
	}

	// Publish the daemon's real in-flight state before anything that can be slow:
	// waiting behind another create in this repo, provisioning docker/ssh/hook in
	// NewInstance, creating the local worktree, and waiting for agent readiness.
	// A raw projection lives separately from m.instances because off-box runtime
	// provisioning happens inside NewInstance — there may be no concrete Instance
	// to register yet. It still carries the final stable id and creation time, which
	// the completed Instance inherits below, so clients upsert rather than replacing
	// one identity with another.
	createdAt := time.Now()
	pending := session.InstanceData{
		ID:                session.NewInstanceID(),
		TaskID:            req.TaskID,
		TaskTargetSession: req.TaskTargetSession,
		Title:             title,
		Path:              workspace,
		Status:            session.Loading,
		Liveness:          session.LiveReady,
		InFlightOp:        session.OpCreating,
		TaskRunActive:     req.TaskID != "",
		CreatedAt:         createdAt,
		UpdatedAt:         createdAt,
		Prompt:            req.Prompt,
		Program:           req.Program,
		Worktree:          session.GitWorktreeData{RepoPath: repo.IdentityPath()},
	}
	key := daemonInstanceKey(repo.ID, title)
	// Bind the minted instance id onto the task's durable fire marker (#5503):
	// the reservation committed the title below, and this id is what lets a
	// replacement daemon's reconcile prove a persisted row was produced by THIS
	// interrupted attempt. No-op when the create carries no fire marker.
	if fireTask != "" {
		noteTaskFireInstance(fireTask, pending.ID)
	}
	// createSweepMu serializes this pendingCreates publication with the deferred
	// orphan sweep: a sweep holding createSweepMu across its protected-slug
	// snapshot cannot list a container this create publishes mid-sweep, and a
	// create that has not yet published blocks on createSweepMu until the sweep
	// releases. m.mu still guards the pendingCreates map itself; createSweepMu is
	// taken first so the two never invert (#2632).
	m.createSweepMu.Lock()
	m.mu.Lock()
	m.pendingCreates[key] = pending
	m.mu.Unlock()
	m.createSweepMu.Unlock()
	m.publishEvent(agentproto.EventSessionUpdated, pending)

	// Tracks whether the provisional client row was replaced by any durable
	// outcome, not merely whether CreateSession returns nil. Retained failures are
	// real rows too: deleting their provisional identity from live clients would
	// hide the only handle that can inspect or clean up the uncertain workspace.
	creatingProjectionSettled := false
	defer func() {
		m.mu.Lock()
		delete(m.pendingCreates, key)
		m.mu.Unlock()
		if !creatingProjectionSettled {
			// Delete-class events are id-keyed, so a client removes exactly the
			// provisional row even when another repo has the same title. A missed
			// event is repaired by Snapshot, which no longer contains the pending row.
			m.publishEvent(agentproto.EventSessionKilled, session.InstanceData{ID: pending.ID, Title: title})
		}
	}()
	settleRetainedCreate := func(instance *session.Instance) {
		creatingProjectionSettled = true
		m.publishEvent(agentproto.EventSessionUpdated, instance.ToInstanceData())
	}

	repoStartLock := m.startLockForRepo(repo.ID)
	repoStartLock.Lock()
	defer repoStartLock.Unlock()
	// branch_prefix is EffectNextDaemonStart. Pass the same frozen snapshot
	// used by the collision check; letting worktree creation reload the saved
	// value here makes the guard and mutation name different branches.
	frozenBranchPrefix := m.cfg.BranchPrefix

	// Session environment grants are security-sensitive. They come from the single
	// op-entry config snapshot (cfg) taken at the top of this create (#2480), so a
	// config save that races the create cannot mix generations. Its liveness is via
	// a save surface's ApplyConfig, not a per-create disk read: this used to do its
	// own config.LoadConfig() here, so a raw hand-edit of session_env_passthrough
	// was picked up on the next create; now it applies on save/ApplyConfig like
	// every other key — a deliberate, uniform change (see the #2480 release note).
	launchOpts := session.InstanceOptions{
		ID:                             pending.ID,
		CreatedAt:                      pending.CreatedAt,
		Title:                          title,
		TaskID:                         req.TaskID,
		TaskTargetSession:              req.TaskTargetSession,
		Path:                           workspace,
		RepoIdentityPath:               repo.IdentityPath(),
		Program:                        req.Program,
		Account:                        req.Account,
		AccountSource:                  req.AccountSource,
		ResumeConversation:             req.resumeConversation,
		RestoreTabs:                    req.restoreTabs,
		PendingRecreateNotice:          req.pendingRecreateNotice,
		ConfigSnapshot:                 req.configSnapshot,
		BranchPrefix:                   &frozenBranchPrefix,
		ProvisionSessionEnvPassthrough: append([]string(nil), cfg.SessionEnvPassthrough...),
		// Mints and revokes this session's credential, driven by the RUNTIME's
		// lifetime rather than by this call site (#3068): the session runtime mints
		// when it provisions a sandbox — original or replacement — and revokes when
		// it reaps one. Invoked only for a kind that provisions off-box (#2999), so
		// a local create neither mints nor inherits the require_token refusal.
		//
		// Post-provision revalidation lives with the mint, in session, so the create
		// and replacement paths cannot differ on it.
		SandboxCredentials: newSandboxCredentials(m, pending.ID),
	}
	// Bind the exact worktree path the create is about to place onto the task's
	// durable fire marker (#6259): the local backend invokes this the instant
	// before `git worktree add` runs, so a daemon killed between the worktree
	// add and the record commit leaves a leftover whose path the marker already
	// proves. No-op when the create carries no fire marker.
	if fireTask != "" {
		launchOpts.BeforeWorktreeCreate = func(wtPath string) {
			noteTaskFireWorktree(fireTask, wtPath)
		}
	}
	// The backend/target selection comes from the one resolver validation used.
	req.applyBackendSelection(&launchOpts)
	// Bind the admission-time backend kind onto the launch options so NewInstance
	// reuses THIS answer instead of making its own independent fresh disk read of
	// the repo's in-repo config. Without this binding a config change landing in
	// the window between admission's last read and NewInstance's re-read (a window
	// widened by the repo start-lock wait behind a sibling create's provisioning)
	// makes admission and launch disagree: a create admission judged `local` (so
	// it skipped the hook-slug reservation) can launch on `hook`, bypassing the
	// global hook-slug namespace, or an in-place create admission accepted can be
	// refused at launch AFTER the archived session it collided with has already
	// been irreversibly renamed. This is the exact remedy the account-licence
	// threading (#7304) and BranchPrefix freezing already apply: freeze the
	// answer once and thread it through, so admission and provision share it.
	resolvedBackendKind := admissionBackendKind
	launchOpts.ResolvedBackendKind = &resolvedBackendKind
	// Journal the attempt BEFORE session.NewInstance can spawn anything (#6301):
	// the fire-marker binds above exist only on the fire path, so this entry is
	// the only durable record of a plain create's minted id — and therefore the
	// only proof a later startup sweep can use on a session that new-session
	// stamped AF_INSTANCE_ID with it but a crash left unrecorded. A failed write
	// degrades the sweep, never the create: the residue stays for af doctor
	// either way. The clears below follow the rule that a marker survives only
	// while a possibly-live, unrecorded session may carry its id — every
	// settled outcome (a committed row, a conclusively-answered teardown, or
	// nothing ever spawned) drops it.
	if err := notePendingCreate(pendingCreateMarker{
		InstanceID:  pending.ID,
		RepoID:      repo.ID,
		Title:       title,
		SessionName: tmux.SanitizedNameForRepo(title, repo.IdentityPath()),
		Program:     req.Program,
		MintedAt:    createdAt.UTC().Format(time.RFC3339Nano),
	}); err != nil {
		m.warn().Printf("create of session %q: could not journal the pending create (a crash-leftover would stay unprovable): %v", title, err)
	}
	instance, err := session.NewInstance(launchOpts)
	if instance != nil && req.configSnapshot != nil {
		// The create's reads answer from the snapshot primed before it (#7084);
		// once the create returns, the session reads its config afresh.
		defer instance.ReleaseConfigSnapshot()
	}
	// A create that does not finish must not leave a live credential behind
	// (#3012 review). The mint happens INSIDE NewInstance, so a provisioning
	// failure after it — or any later abandonment on this path — would otherwise
	// leave an orphaned sandbox authenticating indefinitely, with no session left
	// for an operator to kill. Deferred and armed rather than repeated at each
	// exit: the exits are many and one forgotten `return` is a credential that
	// never dies. Disarmed only once the session is committed to the roster,
	// where KillSession and archive take over revocation.
	createCommitted := false
	defer func() {
		if !createCommitted {
			m.sandboxTokens.revoke(pending.ID)
		}
	}()
	if err != nil {
		// A create that provisioned a sandbox and then could NOT confirm it torn
		// down carries a cleanup-only record out through its error (#3480). Keep it,
		// so the reap becomes the retry the daemon already runs rather than a
		// sentence in a CLI response that nothing can act on.
		//
		// Deliberately the SAME helper as the failed-Start branch below, because the
		// obligation is the same one: keepFailedCreate is what makes SaveInstances
		// retain the row through a wholesale checkpoint and what routes it to
		// finishUserKill on every poll, which retries the teardown and drops the
		// record once it completes. Nothing new is scheduled here.
		//
		// createCommitted stays FALSE, matching that branch and not the
		// uncertain-start one above: cleanup has been attempted and the daemon keeps
		// retrying it, so this row is on its way out and its credential goes with it.
		var orphan *session.SandboxOrphanError
		if errors.As(err, &orphan) {
			if keepErr := m.keepFailedCreate(repo.ID, title, orphan.OrphanRecord()); keepErr != nil {
				return session.InstanceData{}, fmt.Errorf("failed to create instance %q, and the sandbox provisioned for it could not be confirmed torn down or recorded — it may still be running and must be found and cleaned up by hand: %w",
					title, errors.Join(err, keepErr))
			}
			// SETTLE the provisional projection, exactly as the retained-Start branches
			// do. Without this, creatingProjectionSettled stays false and the deferred
			// cleanup publishes EventSessionKilled for the pending row — so live
			// clients delete the only visible handle to a tombstone that IS durable on
			// disk, which is the opposite of what retaining it was for.
			settleRetainedCreate(orphan.OrphanRecord())
			// The committed row now owns this id; the journal entry is stale.
			clearPendingCreate(pending.ID)
			// COMMITTED on the wire (#3233): the row is durable and holds the title,
			// so a plain error with an empty InstanceData would read as
			// failed-nothing-committed and invite an immediate retry against a name
			// this record still owns.
			return orphan.OrphanRecord().ToInstanceData(), &mutationCommittedError{err: fmt.Errorf("failed to create instance %q, and the sandbox provisioned for it could not be confirmed torn down; it is recorded and the daemon will keep retrying that cleanup — the record clears once it succeeds: %w",
				title, err)}
		}
		// NewInstance failed before anything spawned — no session can carry the
		// journaled id. A failed keepFailedCreate above reaches no clear on
		// purpose: its row could not be made durable, so the journal stays as
		// the next startup's only proof of whatever the attempt left behind.
		clearPendingCreate(pending.ID)
		return session.InstanceData{}, err
	}
	settleHookCreate := instance.HoldHookProgressUntilCreateSettled()
	defer settleHookCreate()

	// Single creation flow (#930 PR 3): every instance owns its worktree 1:1.
	// InPlace only changes WHICH worktree that is — the repo's own working tree,
	// marked external — not the flow itself. finishCreateStart marks the instance
	// live, PARKS it at a usage-limit wall (#1146 PR4), or returns a fatal error.
	conversationCapture, startErr := task.StartAndSendPromptWithConversationCapture(ctx, instance, req.Prompt)
	// A startup usage-limit result becomes candidate evidence in
	// finishCreateStart. Take the publication fence BEFORE installing it and keep
	// it until the row is both visible and durable, so final account-swap
	// admission cannot scan between those two facts. The same errors.As
	// classification is the one finishCreateStart uses below.
	limitPublicationFenceHeld := false
	var limitErr *task.LimitReachedError
	if errors.As(startErr, &limitErr) {
		m.accountLimitMu.Lock()
		limitPublicationFenceHeld = true
	}
	releaseLimitPublicationFence := func() {
		if limitPublicationFenceHeld {
			m.accountLimitMu.Unlock()
			limitPublicationFenceHeld = false
		}
	}
	defer releaseLimitPublicationFence()
	if serr := finishCreateStart(instance, req.Prompt, startErr); serr != nil {
		releaseLimitPublicationFence()
		// An unknown startup outcome is already a teardown boundary. Launch may have
		// failed because the name it probed is not the name tmux stored; asking Kill
		// through that same binding can then answer "absent" for the wrong name and
		// delete a worktree whose real pane is still using it (#2207). A second probe
		// cannot turn "I do not know" into proof that the session never started, so
		// do not attempt cleanup in that case. Keep an inert, durable record of the
		// uncertain workspace instead; unlike a kill tombstone, it never schedules an
		// automatic retry through that suspect identity.
		if session.TeardownStateUnknown(serr) {
			if keepErr := m.keepUncertainCreate(repo.ID, title, instance); keepErr != nil {
				return session.InstanceData{}, fmt.Errorf("failed to start instance %q, and its startup outcome could not be determined safely — its workspace may still be on disk at %s and could not be recorded, so it must be inspected and cleaned up by hand: %w",
					title, instance.GetWorktreePath(), errors.Join(serr, keepErr))
			}
			// A COMMITTED outcome, not an abandonment (#3012 review). The whole point
			// of this branch is that the runtime may still be alive — that is why no
			// cleanup runs — so revoking its callback credential would sever a
			// possibly-running agent from the daemon while deliberately keeping its
			// session for inspection and later lifecycle operations. KillSession and
			// archive own its revocation now, exactly as for a clean start.
			//
			// Deliberately NOT applied to the keepFailedCreate branch below: there
			// cleanup has been attempted and the daemon keeps retrying it, so that
			// session is on its way out and its credential should go with it. And not
			// applied when keepUncertainCreate FAILS, because a credential with no
			// durable record is one no operator surface could ever revoke.
			createCommitted = true
			settleRetainedCreate(instance)
			// Committed row owns the id; the journal entry is stale.
			clearPendingCreate(pending.ID)
			// COMMITTED on the wire too (#3233): the row and workspace are durable,
			// so the retained projection rides back with the marker — a plain error
			// with an empty InstanceData reads as failed-nothing-committed and
			// invites a free retry against a title this row still holds.
			return instance.ToInstanceData(), &mutationCommittedError{err: fmt.Errorf("failed to start instance %q, and its startup outcome could not be determined safely, so its workspace was left in place; the session is recorded for inspection and no automatic cleanup will run: %w",
				title, serr)}
		}

		// The create failed, so this instance would normally be discarded — it was
		// never registered or persisted, and the deferred release() hands its title
		// straight back out. That is only safe if startup was known not to have left a
		// runtime and cleanup actually removed what the create built (#1917/#2207).
		//
		// Kill swallows everything tmux and git ANSWER for, so an error here means it
		// could NOT: a pane whose liveness is unknown, or a worktree removal cut off
		// mid-delete. Releasing the title over those leftovers means the next create
		// with this name collides with — or removes — a workspace nobody can address,
		// since no record points at it. So keep the record instead: it holds the title
		// and gives the user something to inspect and kill.
		// The SAME classifier deleteSessionRecord uses (#1917 round 7). A non-nil
		// Kill is not enough: a remote create failure returns the in-sandbox
		// endpoint's error even when the sandbox teardown SUCCEEDED, so the
		// workspace is already gone — tombstoning a row, holding the title and
		// telling the user a workspace may remain would all be false.
		// Local launch already made this same decision in its defer, but the
		// manager retries cleanup for every backend. Preserve the setup refusal
		// across that second boundary too: it proves the candidate created no
		// workspace, not that the foreign occupant is now safe to kill.
		killErr := instance.CleanupFailedCreate(serr)
		if killErr != nil && !session.TeardownStateUnknown(killErr) {
			m.warn().Printf("create of session %q: cleanup reported an error that does not leave its workspace state unknown; discarding the session as normal: %v", title, killErr)
		}
		if session.TeardownStateUnknown(killErr) {
			if keepErr := m.keepFailedCreate(repo.ID, title, instance); keepErr != nil {
				return session.InstanceData{}, fmt.Errorf("failed to start instance %q, and its cleanup could not complete safely — its workspace may still be on disk at %s and could not be recorded, so it must be cleaned up by hand: %w",
					title, instance.GetWorktreePath(), errors.Join(serr, killErr, keepErr))
			}
			settleRetainedCreate(instance)
			// Committed row owns the id; the journal entry is stale.
			clearPendingCreate(pending.ID)
			// Same committed contract as the unknown-start branch above (#3233):
			// the tombstoned row is durable and the daemon owns its cleanup retry.
			return instance.ToInstanceData(), &mutationCommittedError{err: fmt.Errorf("failed to start instance %q, and its cleanup could not complete safely, so its workspace was left in place; the session is recorded and the daemon will keep retrying the cleanup — it will clear once that succeeds: %w",
				title, errors.Join(serr, killErr))}
		}
		// Teardown answered (dead or never spawned), so nothing live can carry
		// the journaled id. The failed keepFailedCreate above deliberately
		// reaches no clear: an unrecorded leftover may still be out there.
		clearPendingCreate(pending.ID)
		finalErr := fmt.Errorf("failed to start instance: %w", serr)
		if req.TaskOrigin && killErr == nil && session.IsWorktreeSetupError(serr) && instance.FailedCreateCleanupProvedClear() {
			// The ONE failure a task fire may re-attempt (#7969): the start
			// died inside git worktree setup, and the failed attempt's own
			// teardown PROVED it left nothing behind — its bounded cleanup
			// answered every step with no error, so no worktree dir, no
			// registration, no branch and no record survives. A settled-but-
			// errored cleanup, an unknown one, a pane the teardown could not
			// confirm dead (killErr != nil), or any other start failure keeps
			// today's single shot.
			finalErr = &worktreeSetupRetriable{err: finalErr}
		}
		return session.InstanceData{}, finalErr
	}
	if instance.LimitReached() {
		testHookCreateLimitObservedBeforePublication()
	}
	// A heal (the root-agent ensure loop replacing a record it just reaped) marks
	// what became of the prior conversation, so a root that came back without its
	// history says so on its row instead of only in the application log (#2629).
	// Here, before the projection below, so the marker rides out on the create's
	// own persist and EventSessionCreated rather than in a second write behind
	// them. Never for an ordinary create: starting fresh is what those ARE.
	if req.replacesReapedRecord {
		outcome := instance.NoteRecreateContext()
		if req.recreateOutcome != nil {
			*req.recreateOutcome = outcome
		}
	}
	data := instance.ToInstanceData()
	conversationToken := instance.AgentRuntimeToken()

	// Register the in-memory instance and persist it to disk inside the
	// same critical section. The daemon refresh loop rebuilds
	// session.Instance objects from disk for any key it does not already
	// see in m.instances, so a window where the entry exists on disk but
	// not in memory would let refresh construct a duplicate Instance
	// (opening a fresh PTY in the tmux backend) that gets orphaned when
	// the original is later stored under the same key.
	// An unregistered create is not live evidence yet. The limit-publication
	// fence acquired before finishCreateStart stays held through this insertion,
	// so the candidate is either absent for the whole commit or visible as
	// limited.
	persistErr := func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.instances[key] = instance
		if err := appendInstanceData(repo.ID, data); err != nil {
			delete(m.instances, key)
			return err
		}
		instance.PinStorageRepoID(repo.ID)
		// Register the provider discovery in the same manager-lock critical
		// section that makes the instance visible. A concurrent status poll can
		// therefore never observe a newly created root without also seeing that
		// its initial conversation capture is still pending.
		m.startConversationCaptureLocked(repo.ID, key, instance, conversationCapture, conversationToken)
		return nil
	}()
	releaseLimitPublicationFence()
	if persistErr != nil {
		// Same rule as the start-failure path above, minus the remedy: the record
		// write is what just failed, so keeping a record is not available. Report the
		// leftovers loudly instead of silently releasing the title over them (#1917).
		// Kill could not answer, so a possibly-live session now has no committed
		// row — the journal entry stays as the next startup's only proof of it.
		if killErr := instance.Kill(); session.TeardownStateUnknown(killErr) {
			return session.InstanceData{}, fmt.Errorf("failed to record session %q, and its cleanup could not complete safely — its workspace may still be on disk at %s and must be cleaned up by hand: %w",
				title, instance.GetWorktreePath(), errors.Join(persistErr, killErr))
		}
		// Kill answered; nothing live can carry the journaled id.
		clearPendingCreate(pending.ID)
		return session.InstanceData{}, persistErr
	}
	settleHookCreate()
	creatingProjectionSettled = true
	// The committed row owns this id now; the journal entry is stale.
	clearPendingCreate(pending.ID)
	// The session is on the roster and persisted, so its credential is now owned
	// by the ordinary lifecycle — KillSession and archive revoke it from here.
	createCommitted = true
	// Publish from the Manager, not only the control-server wrapper: task delivery
	// and root-agent ensure call Manager.CreateSession directly. They announced the
	// same pending row above and therefore must settle it on the same events plane.
	m.publishEvent(agentproto.EventSessionCreated, data)

	return data, nil
}

// backendKindForCreate is the runtime resolution reserveCreate performs before
// taking the manager lock. A package var so a test can block inside it and prove
// m.mu is genuinely not held across it — the property is invisible otherwise,
// since the call succeeds either way and only its LOCK CONTEXT is the bug (#2931).
// Production never reassigns it.
var backendKindForCreate = session.BackendKindFor

// admitTaskRunFast is the pre-resolver half of the task-run cap, for a caller
// that does not hold m.mu. It returns the SAME errAtConcurrencyLimit sentinel as
// the authoritative check, so the watch-delivery path cannot tell the two apart
// and parks the event either way.
func (m *Manager) admitTaskRunFast(repoID, taskID string, limit int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.admitTaskRunLocked(repoID, taskID, limit)
}

// repoFromPathForCreate resolves the request's path to a repo identity. A
// package var so a test can block inside it and drive a delete through the
// window where reserveCreate does not yet know which repo it is talking about —
// a window nothing repo-keyed can be sampled in, which is what #2947 is about.
// Production never reassigns it.
var repoFromPathForCreate = config.RepoFromPath

func (m *Manager) reserveCreateWithWorktreeAdmission(req CreateSessionRequest, holdWorktreeAdmission bool) (_ *config.RepoContext, _ string, _ func(), _ *session.InstanceData, _ session.BackendKind, retErr error) {
	reservationCommitted := false
	defer func() {
		if !reservationCommitted {
			retErr = taskPreflightError(req.TaskOrigin, req.TaskID, req.TaskRepoID, retErr)
		}
	}()

	// admissionBackendKind is resolved once here and threaded through to
	// NewInstance (via launchOpts.ResolvedBackendKind in createSession) so the
	// admission namespace decisions below and NewInstance's launch gates share a
	// single resolution and cannot drift on a config change between this read
	// and NewInstance's. The ForceRemote-defaultable and the createBackendKind
	// override are computed where they already are; this declaration is hoisted
	// to the top so every error return below can carry it. It is only read on
	// the success path (createSession uses it after err == nil), so its value on
	// an error return is irrelevant.
	admissionBackendKind := session.BackendLocal
	if req.ForceRemote {
		admissionBackendKind = session.BackendHook
	}

	if req.RepoPath == "" {
		return nil, "", nil, nil, admissionBackendKind, fmt.Errorf("repo path is required")
	}

	// Sample the fence-transition counter BEFORE resolving the repo, because
	// resolving the repo is itself part of the window (#2947).
	//
	// config.RepoFromPath shells out to `git rev-parse` with no context and no
	// deadline — the same unbounded call #2931 moved the manager lock off, and it
	// sits outside that lock here. A DeleteProject can install its fence, run to
	// completion, and remove it while this is stalled on an unreachable mount.
	//
	// Nothing repo-keyed can be sampled at this point: the key is what the call
	// below returns. That is why the counter is global and only the STAMP is per
	// repo — the sample needs no identity, while the later comparison still has
	// one, so another project's delete never refuses this create.
	deleteSeq := m.projectDeleteSeqNow()

	repo, err := repoFromPathForCreate(req.RepoPath)
	if err != nil {
		return nil, "", nil, nil, admissionBackendKind, err
	}
	warnLegacyBareCloneSessions(repo)
	warnLegacyBareCloneTasks(repo)
	workspace := repo.WorkspacePath()
	identityRoot := repo.IdentityPath()
	if req.TaskRepoID != "" && req.TaskRepoID != repo.ID {
		return nil, "", nil, nil, admissionBackendKind, fmt.Errorf("task is bound to repo %s, but project path %q now resolves to repo %s; session was not created and prompt not delivered — rebind the task to use this project", req.TaskRepoID, req.RepoPath, repo.ID)
	}

	// Resolve the runtime BEFORE taking the manager lock (#2931).
	//
	// Both resolvers below reach session.resolveBackendKind -> resolveRepoConfig ->
	// config.RepoFromPath, which shells out to `git rev-parse` with no context, no
	// timeout, and no WaitDelay. Under m.mu that turned one unreachable repo — a
	// stalled NFS/FUSE mount, a spun-down disk — into a daemon-wide outage: the
	// exec never returns, the deferred unlock never runs, and every operation that
	// needs m.mu blocks behind it. Snapshot (so every TUI and web client), the
	// liveness poll, kill, archive, delete-project, task delivery: all of them, in
	// every project, not just the broken one.
	//
	// Neither resolver reads any manager state — they are pure functions of the
	// request and the repo root — so hoisting them costs nothing and bounds the
	// damage to the one create that asked. The sibling git call this function makes
	// under the lock (branch holds) is already bounded with its own deadline (#856);
	// this was the path that was not.
	// Now that the identity exists, ask the two questions the sample enables, and
	// refuse HERE — ahead of the resolvers below, not after them.
	//
	// Deferring the refusal past the resolution would make a create that is
	// already known to be impossible wait on more unbounded git, which is exactly
	// the stall this hoist exists to bound. Before the hoist the fence check ran
	// ahead of backend resolution and such a create returned promptly; refusing
	// here preserves that. It is still behind everything a refusal needs — repo
	// identity and the task-binding check — and ahead of every mutation, so
	// admission order is unchanged.
	//
	// Together with the post-lock check this covers EVERY delete overlapping the
	// create. Writing the delete's fence interval as [install, remove] and the
	// create's unlocked span as [sample, check]:
	//
	//   - install before sample, remove after sample -> the stamp moved (remove)
	//   - install within the span                    -> the stamp moved (install)
	//   - fence still up when asked                  -> active, either check
	//   - install after check                        -> the create has reserved by
	//     then, so DeleteProject's own fail-closed preflight refuses instead
	//
	// The first arm is why the REMOVE is stamped and not only the install: such a
	// delete began before the sample, so its install stamp cannot exceed it, and
	// its fence may be gone by the time either check runs. A delete that finished
	// entirely before the sample leaves a stamp at or below it and is admitted —
	// an ordinary create after a completed delete, not a race.
	deleteActive, deleteMoved := m.projectDeleteStateFor(repo.ID, deleteSeq)
	if deleteActive || deleteMoved {
		return nil, "", nil, nil, admissionBackendKind, projectDeleteRefusal(repo.ID, deleteActive)
	}

	// Same reasoning for the task-run cap, which the hoist also moved behind the
	// resolvers. A capped watch delivery for a stalled repo would otherwise hang
	// in unbounded git instead of returning errAtConcurrencyLimit promptly and
	// parking the event on the durable queue — the cap's whole contract is that a
	// refusal is cheap and the event retries when a slot frees.
	//
	// ADVISORY, and one-way on purpose. It reads the counts without the
	// refreshLocked below, so it may only REFUSE early, never admit: the
	// authoritative check still runs post-refresh, under the same lock hold as the
	// reservation. refreshLocked replaces m.instances wholesale, so a stale count
	// can be high as well as low, and a spurious refusal here costs one park and
	// retry — the same tradeoff releaseTaskRunLocked already documents for its
	// momentary over-count, and the opposite of admitting one too many.
	if err := m.admitTaskRunFast(repo.ID, req.TaskID, req.MaxConcurrentRuns); err != nil {
		return nil, "", nil, nil, admissionBackendKind, err
	}

	backendOpts := req.backendSelection()
	// A kerr means either an unusable `backend` value or, since #5807, an in-repo
	// project config that exists but cannot be resolved (broken TOML, invalid
	// value). The canonical refusal used to live at NewInstance, but since #5801
	// that lands AFTER renameArchivedForReuseLocked has relocated and re-keyed the
	// archived session for a create that can never succeed, with no rollback
	// (#2127, #2415). Capture here and refuse below, ahead of the rename, mirroring
	// the unlisted --host hoist (#5744/#6988). The in-place/off-box contradiction
	// is resolved here too but REPORTED below, ahead of the archived rename and
	// behind the project-delete fence, exactly where it was (#2778/#2415).
	kind, backendResolveErr := createBackendKind(req, workspace)
	if backendResolveErr == nil {
		admissionBackendKind = kind
	}
	// Judge the in-place/off-box contradiction against the SAME admission-time
	// resolution (admissionBackendKind) rather than a second independent disk read
	// through session.InPlaceBackendConflict. Threading the single resolved-kind
	// answer through to NewInstance (via launchOpts.ResolvedBackendKind) is what
	// binds admission and launch; judging the contradiction off a second fresh
	// read here — unbound from the first — was the exact shape of the drift the
	// #2806 fix's comment claimed sharing a resolver function prevented, while
	// the two calls' results could still disagree with one another and with
	// NewInstance's. Using admissionBackendKind here too is what makes the
	// binding real.
	inPlaceConflict := session.InPlaceBackendConflictForKind(admissionBackendKind, backendOpts)
	nameNamespace := runtimeNamespaceForKind(admissionBackendKind)

	// Keep the create's final branch/path observation reserved until its live row
	// is published. Without this lock, two --here creates can both observe no
	// owner and then activate the same branch or detached worktree concurrently.
	releaseWorktreeAdmission := func() {}
	worktreeAdmissionHeld := false
	if holdWorktreeAdmission && nameNamespace == runtimeNamespaceLocalTmux {
		// Recovery may hold admission across an intentionally unbounded worktree
		// add and operator hook. Bound this wait before manager reservations or an
		// archived-title rename, so one stuck rebuild cannot wedge every later
		// create in the repository and a timeout leaves no mutation to undo.
		lock, waited, acquired := m.lockWorktreeAdmissionWithin(repo.ID)
		if !acquired {
			return nil, "", nil, nil, admissionBackendKind, fmt.Errorf(
				"cannot create session: timed out after %s waiting for another worktree operation in this repository; retry after that operation finishes",
				waited,
			)
		}
		releaseWorktreeAdmission = lock.Unlock
		worktreeAdmissionHeld = true
	}
	defer func() {
		if worktreeAdmissionHeld {
			releaseWorktreeAdmission()
		}
	}()

	m.mu.Lock()
	defer m.mu.Unlock()
	// The re-check, against the SAME sample. It catches a delete that began, or
	// began and finished, during the backend resolution above — the span the
	// pre-resolver check could not see.
	_, deleting := m.projectDeletes[repo.ID]
	if deleting || m.projectDeleteMovedLocked(repo.ID, deleteSeq) {
		return nil, "", nil, nil, admissionBackendKind, projectDeleteRefusal(repo.ID, deleting)
	}
	// A root-agent create's own commit check, in this same section: the title
	// reserved below is what DeleteProject's fence installation is serialized
	// against (rootCommitRefusalLocked, #7182).
	if req.rootCommitGuard != nil {
		if err := req.rootCommitGuard(); err != nil {
			return nil, "", nil, nil, admissionBackendKind, err
		}
	}
	if err := m.refreshLocked(); err != nil {
		return nil, "", nil, nil, admissionBackendKind, err
	}

	diskData, err := loadRepoInstanceData(repo.ID)
	if err != nil {
		return nil, "", nil, nil, admissionBackendKind, err
	}

	// Admission control for a task's session-per-event deliveries (#1892), read-
	// only and placed BEFORE any title mutation. refreshLocked above populated
	// m.instances, so the count sees every session already on disk — which is what
	// makes the cap survive a daemon restart with sessions still in flight. Running
	// it here, ahead of the archived-name-reuse rename below, means a refusal never
	// leaves an archived session renamed for a create that then did not happen. The
	// matching reserveTaskRunLocked runs only once the create is committed to
	// succeeding; m.mu is held unbroken between the two, so the count cannot move in
	// the gap. On refusal the watch-task delivery path parks the event on the
	// durable queue and retries when a slot frees, so nothing is dropped by the cap.
	if err := m.admitTaskRunLocked(repo.ID, req.TaskID, req.MaxConcurrentRuns); err != nil {
		return nil, "", nil, nil, admissionBackendKind, err
	}

	// Refuse the captured backend-resolution error before the archived rename
	// (see the capture above); InPlaceBackendConflict's nil-on-error clause
	// would otherwise carry it straight into the rename.
	if backendResolveErr != nil {
		return nil, "", nil, nil, admissionBackendKind, backendResolveErr
	}
	// An in-place session and an off-box runtime are contradictory, and
	// NewInstance is where that is enforced — but it runs long after this
	// function, and this function MUTATES (#2778). For an explicit title held
	// only by an archived session, the reuse rename below relocates that
	// session's worktree and rewrites its durable record; a refusal raised later
	// at NewInstance would leave that rename standing for a create that could
	// never have succeeded, which is the one state reserveCreate's admission
	// comment promises it never produces (#2127, #2415).
	//
	// It also refuses the plain case earlier and better: `--here` against a
	// docker/ssh/hook repo now fails before a title is reserved, rather than
	// after provisioning work has begun.
	//
	// Through session.InPlaceBackendConflictForKind — the pre-resolved-kind
	// variant — judged against admissionBackendKind rather than a second
	// independent disk read, so the daemon's answer and NewInstance's share one
	// resolution and cannot drift. A kind that will not resolve yields nil here;
	// the backendResolveErr check above carries the canonical factory error
	// instead.
	if inPlaceConflict != nil {
		return nil, "", nil, nil, admissionBackendKind, inPlaceConflict
	}

	var renamedArchived *session.InstanceData
	title := req.Title
	if title == "" {
		base := req.TitleBase
		if base == "" {
			return nil, "", nil, nil, admissionBackendKind, fmt.Errorf("session title is required")
		}
		// A derived title_base keeps auto-suffixing around every existing session,
		// archived rows included — the archived-name-reuse rename is reserved for an
		// EXPLICIT title the caller asked for by name (below).
		title, err = m.nextAvailableTitleLocked(repo.ID, identityRoot, base, req.Program, nameNamespace, diskData, req.InPlace)
		if err != nil {
			return nil, "", nil, nil, admissionBackendKind, err
		}
		if req.InPlace {
			if err := m.refuseLiveHeldBranchLocked(identityRoot, workspace, title, nameNamespace, true, diskData); err != nil {
				return nil, "", nil, nil, admissionBackendKind, err
			}
		}
	} else {
		// When the requested title is held ONLY by an archived session, rename that
		// archived session out of the way so the new session can take the name
		// (feat: reuse archived name). A LIVE collision is left untouched, so
		// validateTitleAvailableLocked below still rejects it exactly as before.
		// Ask that record question before the worktree guard as well: once branch
		// admission has serialized concurrent creates, the winner of a same-title
		// race is both a title conflict and the live holder of the branch it just
		// created. The title conflict is the useful, established diagnosis; the
		// worktree refusal is reserved for a genuinely different live lane.
		if err := m.refuseNonReusableTitleConflictLocked(repo.ID, identityRoot, title, nameNamespace, diskData); err != nil {
			return nil, "", nil, nil, admissionBackendKind, err
		}
		//
		// Ahead of that rename, refuse when the branch this create would derive is
		// already checked out somewhere (#2127) — freeing the title does not free
		// the branch, and moving that guaranteed failure EARLIER is the whole point:
		// discovering it at `git worktree add` leaves the archived session renamed
		// for a create that then did not happen, which is exactly the state the
		// admission comment above promises this function never produces.
		if err := m.refuseLiveHeldBranchLocked(identityRoot, workspace, title, nameNamespace, req.InPlace, diskData); err != nil {
			return nil, "", nil, nil, admissionBackendKind, err
		}
		if err := m.refuseHeldBranchReuseLocked(repo.ID, identityRoot, title, nameNamespace, req.InPlace, diskData); err != nil {
			return nil, "", nil, nil, admissionBackendKind, err
		}
		// And refuse for every other reason the rename cannot clear, still ahead
		// of it (#2415). Freeing the title does not free an orphan tmux session of
		// the same name, a hook slug another project owns, or the reserved "root"
		// name — so validateTitleAvailableLocked below could refuse AFTER the
		// rename had already relocated the archived worktree and rewritten its
		// durable record, leaving exactly the state this function promises never to
		// produce. Asking the record-independent half first turns those into
		// side-effect-free refusals.
		if err := m.refuseUnclaimableTitleReuseLocked(repo.ID, identityRoot, title, req.Program, nameNamespace, req.allowReserved, diskData, req.InPlace, workspace); err != nil {
			return nil, "", nil, nil, admissionBackendKind, err
		}
		renamedArchived, err = m.renameArchivedForReuseLocked(repo.ID, identityRoot, title, req.Program, nameNamespace, &diskData)
		if err != nil {
			return nil, "", nil, nil, admissionBackendKind, err
		}
		if err := m.validateTitleAvailableLocked(repo.ID, identityRoot, title, req.Program, nameNamespace, req.allowReserved, diskData, req.InPlace, workspace); err != nil {
			return nil, "", nil, nil, admissionBackendKind, err
		}
	}

	key := daemonInstanceKey(repo.ID, title)
	tmuxReservationKey := ""
	if nameNamespace == runtimeNamespaceLocalTmux {
		tmuxReservationKey = daemonInstanceKey(repo.ID, tmux.SanitizedNameForRepo(title, identityRoot))
	}
	remoteName := ""
	if nameNamespace == runtimeNamespaceRemoteHook {
		// Keyed by the BARE slug on purpose: it is the exact string the hook
		// scripts receive as --name, and that namespace is global (see
		// reservedRemoteNames).
		remoteName = session.Slugify(title)
		if _, ok := m.reservedRemoteNames[remoteName]; ok {
			return nil, "", nil, nil, admissionBackendKind, fmt.Errorf("remote hook name %q is already reserved", remoteName)
		}
	}

	// Everything that could refuse this create has now passed (admission above,
	// title/remote-name availability). Record the concurrency reservation on the
	// committed-to-succeed path so no later error return leaks it (reserveCreate
	// returns the release() only on success); m.mu has been held unbroken since
	// admitTaskRunLocked, so the count is exactly what admission saw.
	m.reservedTitles[key] = struct{}{}
	reservationCommitted = true
	if nameNamespace == runtimeNamespaceLocalTmux && !req.InPlace {
		if m.reservedArchiveTitles == nil {
			m.reservedArchiveTitles = make(map[string]struct{})
		}
		m.reservedArchiveTitles[key] = struct{}{}
	}
	if tmuxReservationKey != "" {
		if m.reservedTmuxNames == nil {
			m.reservedTmuxNames = make(map[string]string)
		}
		m.reservedTmuxNames[tmuxReservationKey] = title
	}
	if remoteName != "" {
		m.reservedRemoteNames[remoteName] = struct{}{}
	}
	m.reserveTaskRunLocked(repo.ID, req.TaskID, req.MaxConcurrentRuns)
	release := func() {
		m.mu.Lock()
		delete(m.reservedTitles, key)
		delete(m.reservedArchiveTitles, key)
		if tmuxReservationKey != "" {
			delete(m.reservedTmuxNames, tmuxReservationKey)
		}
		if remoteName != "" {
			delete(m.reservedRemoteNames, remoteName)
		}
		// CreateSession defers release(), so this runs only after the new instance
		// is registered in m.instances and counts against the cap on its own —
		// handing the slot over with no gap. On a failed create nothing was
		// registered, and dropping the reservation is exactly the right refund.
		m.releaseTaskRunLocked(repo.ID, req.TaskID)
		m.mu.Unlock()
		releaseWorktreeAdmission()
	}

	worktreeAdmissionHeld = false
	return repo, title, release, renamedArchived, admissionBackendKind, nil
}

// errTitleCheckFatal marks a title-availability failure that is NOT "this
// candidate is taken" but "the check itself could not be completed" — today, a
// per-repo instances.json that is corrupted, or that could not be read at all
// (#3476), and might be hiding a hook session using the name.
//
// The distinction is load-bearing for nextAvailableTitleLocked, which walks
// candidates (base, base-2, base-3 …) and reads ANY error as "taken, try the
// next". Without the marker a fatal error makes it burn all 10,000 candidates
// while holding the manager lock and then report a misleading "could not find an
// available title", swallowing the actionable corruption message. Callers check
// errors.Is and surface it instead of suffixing around it.
var errTitleCheckFatal = errors.New("cannot verify title availability")

// keepFailedCreate registers and persists an instance whose create FAILED but
// whose cleanup could not complete safely, so its tmux and/or worktree are still
// on disk (#1917).
//
// A create normally discards a failed instance and lets reserveCreate's release()
// hand the title back out — correct, because the cleanup removed everything the
// create built. When the cleanup could NOT complete, that same release puts the
// title back in circulation on top of live leftovers that no record points at, so
// the next create under that name collides with or deletes them.
//
// The record is TOMBSTONED, not merely written. Retention is a claim on two other
// layers, and a row that just sits there satisfies neither (#1917 round 5):
//
//   - SaveInstances drops any non-started, non-Archived instance on the next
//     wholesale checkpoint — which fires whenever ANY other started session in the
//     repo is saved. An untombstoned row here would be silently erased, orphaning
//     the leftovers it exists to hold. The tombstone is what makes that writer keep
//     it.
//   - Nothing else would ever finish the cleanup. refreshInstanceStatus routes a
//     tombstoned record to finishUserKill on every poll, which retries the teardown
//     and drops the record once it completes safely — so the leftovers are reaped
//     when the cause clears, rather than waiting on the user.
//
// The tombstone is honest here: it records "a teardown is committed for this
// record; finish it, never restore it", which is exactly what a failed create's
// cleanup is. Mirrors the register-then-persist ordering of the success path — the
// map entry goes in first so the refresh loop cannot build a duplicate Instance from
// disk, and is rolled back if the write fails. The caller holds the repo start lock,
// so this appends directly rather than going through persistKillTombstone (which
// takes that same non-reentrant lock).
func (m *Manager) keepFailedCreate(repoID, title string, instance *session.Instance) error {
	instance.MarkUserKilled()
	return m.persistFailedCreate(repoID, title, instance)
}

// keepUncertainCreate retains a create whose runtime may exist under an identity
// af could not confirm. It deliberately does NOT mark a kill tombstone: the
// daemon must not retry teardown automatically through the same suspect binding
// and let a false "absent" answer authorize workspace deletion (#2207).
func (m *Manager) keepUncertainCreate(repoID, title string, instance *session.Instance) error {
	instance.MarkStartupStateUnknown()
	return m.persistFailedCreate(repoID, title, instance)
}

func (m *Manager) persistFailedCreate(repoID, title string, instance *session.Instance) error {
	key := daemonInstanceKey(repoID, title)
	m.mu.Lock()
	m.instances[key] = instance
	err := appendInstanceData(repoID, instance.ToInstanceData())
	if err != nil {
		delete(m.instances, key)
		m.mu.Unlock()
		return err
	}
	instance.PinStorageRepoID(repoID)
	m.mu.Unlock()
	return nil
}
