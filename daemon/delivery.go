package daemon

// Prompt delivery: the daemon's serialized create-or-send path for a targeted
// delivery. Extracted from control.go (#1223): the delivery machinery is a
// self-contained unit — the per-target lock, existence check, wait-for-create
// retry, and its error classification — and keeping it here keeps control.go
// under its file-length ceiling.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// targetDeliverWait bounds how long DeliverPrompt waits for a target session to
// materialize after losing a creation race to a process outside this daemon
// (e.g. `af sessions create`); targetDeliverPoll is the retry cadence. The wait
// only matters on that cross-process path — in-daemon deliveries serialize on
// the per-target lock and never enter it.
var (
	targetDeliverWait = 30 * time.Second
	targetDeliverPoll = 100 * time.Millisecond
)

// targetDeliverSleep is the wait-then-send path's pause between polls. It is
// time.Sleep in production; the #8472 regression test substitutes a function
// that hands control to the test, so it can stage each intermediate state of a
// concurrent create (absent, on disk but not restorable, registered) at an
// exact poll instead of racing a timer.
var targetDeliverSleep = time.Sleep

// testHookDeliverAfterTargetLock fires in DeliverPrompt immediately after the
// per-target lock is acquired, before the op lock is taken (inside SendPrompt).
// No-op in production; the #2006 ABBA regression test substitutes a signal so it
// can prove DeliverPrompt holds the target lock before releasing the resume
// goroutine — the ordering that used to deadlock. Mirrors the existing
// testHookPollBeforePublish seam.
var testHookDeliverAfterTargetLock = func() {}

// StatusDeferredAttached is the delivery status returned when an automated task
// delivery (DeferWhileAttached) targets a session a TUI is attached full-screen
// to (#1586). It extends the "started"/"sent" status vocabulary. It is
// deliberately NOT "errored:"-prefixed, so a cron task records a benign
// deferred run (not a failure) and re-fires on its next tick; the watch path
// converts it into errTargetBusy to re-queue and retry after detach.
const StatusDeferredAttached = "deferred: target attached"

// errTargetBusy signals that an automated task delivery was deferred because a
// TUI is attached full-screen to the target session (#1586). It never crosses
// the control socket — DeliverPrompt reports the deferral via the
// StatusDeferredAttached status string instead — so this sentinel is minted and
// matched entirely daemon-side, by the watch delivery path, to drive the
// durable re-queue/retry without tripping the delivery-failure alarm (#1238).
var errTargetBusy = errors.New("target session is attached; delivery deferred until detach")

// errTargetLimitReached tells the watch path to retain a distinct event while
// its target is usage-limit parked. Cron consumes the public parked status
// directly and skips that occurrence; manual sends never receive this sentinel
// because only TaskOrigin enables the limit gate.
var errTargetLimitReached = errors.New("target session is parked at a usage limit")

// errNotAttempted marks a delivery failure that provably sent NOTHING: the
// attempt died on a pre-flight check, before any session was created and before
// any keystroke reached a pane. The watch paths refund the rate slot such an
// attempt reserved (#2102) — the rule is "refund iff nothing was delivered", so
// a deferral (errTargetBusy), a cap refusal (errAtConcurrencyLimit), and a
// pre-flight error are the same case, and only the deferrals used to refund.
//
// Deliberately NOT applied to a failed create or a failed send. Both cross the
// control socket, and delivery itself is keystrokes-then-submit, so their error
// can surface AFTER the session was created or the prompt was already pasted;
// the caller cannot distinguish "never sent" from "sent, then the reply was
// lost". Refunding an ambiguous failure would let a delivered event escape the
// per-minute budget — the exact pressure this limiter exists to bound — so
// ambiguity stays charged. Under-refunding costs a little throughput;
// over-refunding breaks the guarantee.
var errNotAttempted = errors.New("delivery not attempted")

// notAttempted tags err as a pre-flight failure that provably delivered nothing,
// and GUARANTEES the resulting message carries notDeliveredMarker so the tag
// survives the net/rpc flattening described below. It is otherwise TRANSPARENT —
// Error() is the wrapped message, and the marker is natural user-facing text
// rather than an internal token — so these errors reach `af sessions send-prompt`
// users and the broadcast error field with nothing machine-shaped trailing a
// pasteable command (#2512). nil in, nil out.
//
// The marker used to be a PROSE invariant every call site had to remember, and
// two messages that read fine to a human broke it by saying "event not
// delivered" instead (#3477) — silently costing the watcher its rate-slot refund
// on those paths. A substring contract cannot be enforced by a comment,
// so it is enforced here, at the one constructor every pre-flight failure passes
// through: whatever a call site writes, the wire text is refundable. Call sites
// should still SPELL the marker where it reads naturally (most already do, and
// notattempted_marker_test.go lints the near-misses) — the insertion below is the
// floor, not the style.
func notAttempted(err error) error {
	if err == nil {
		return nil
	}
	// Insert only when absent, and BEFORE the original error. A refusal may end in
	// a pasteable shell command; adding protocol text after it turns that text into
	// part of the advertised command (#4191). Prefixing keeps every unknown target
	// error safe without enumerating which ones contain commands, while %w keeps
	// errors.Is/As against the underlying cause working through the extra layer.
	if !strings.Contains(err.Error(), notDeliveredMarker) {
		err = fmt.Errorf("%s: %w", notDeliveredMarker, err)
	}
	return &notAttemptedError{err: err}
}

type notAttemptedError struct{ err error }

// errTargetTearingDown matches a send refused because an archive or a kill of
// the target holds its claim (killsInFlight). Nothing was sent, and once the
// claim clears the target is archived, gone, or live again.
var errTargetTearingDown = errors.New("the target session is being torn down")

// tearingDownError is that refusal, worded as before.
type tearingDownError struct{ title string }

func (e tearingDownError) Error() string {
	return fmt.Sprintf("target session %q is being deleted; prompt not delivered", e.title)
}
func (e tearingDownError) Is(target error) bool { return target == errTargetTearingDown }

// errTargetNotRestorable matches a send refused because the target's durable
// record resolved but its instance could not be restored — for a session another
// creator is still materializing, a transient state (#8472). Nothing was sent.
var errTargetNotRestorable = errors.New("the target session could not be restored")

// targetNotRestorableError is that refusal, worded as before.
type targetNotRestorableError struct{ title string }

func (e targetNotRestorableError) Error() string {
	return fmt.Sprintf("failed to restore instance %q; %s", e.title, notDeliveredMarker)
}
func (e targetNotRestorableError) Is(target error) bool { return target == errTargetNotRestorable }

func (e *notAttemptedError) Error() string        { return e.err.Error() }
func (e *notAttemptedError) Unwrap() error        { return e.err }
func (e *notAttemptedError) Is(target error) bool { return target == errNotAttempted }

// notDeliveredMarker is the WIRE-VISIBLE phrase that lets a pre-flight failure be
// recognized after net/rpc flattens it to a plain string. The task delivery path
// reaches the manager over the daemon's OWN control socket (deliverPromptForTask
// is the control-client DeliverPrompt, taskrun.go), and net/rpc destroys the
// *notAttemptedError type and its Is() method — so the type alone cannot carry
// the classification back to the watcher (that is why the first cut of #2501 did
// not actually refund). Same idiom, same reason, as atConcurrencyLimitErrText
// (#1892) — but chosen to be NATURAL user-facing text that already belongs in
// these messages ("... prompt not delivered") rather than a machine token, so the
// wire survivability costs the user nothing even where it has to be inserted.
// Every pre-flight message reachable from the watch path carries it —
// notAttempted() guarantees that rather than trusting each call site to remember
// (#3477); deliverTaskPrompt re-mints the sentinel on a match.
const notDeliveredMarker = "prompt not delivered"

// isNotAttemptedErr reports whether err — INCLUDING one flattened by net/rpc on
// its way back from the daemon — is a pre-flight not-attempted failure. The
// phrase arm is what survives the RPC round trip; the type arm covers in-process
// callers. The phrase is absent from the ambiguous send/create failures (which
// say "failed to send prompt" / "failed to auto-create"), so it never over-refunds.
func isNotAttemptedErr(err error) bool {
	return err != nil && (errors.Is(err, errNotAttempted) || strings.Contains(err.Error(), notDeliveredMarker))
}

// The target-lost refusals (#8150): the two wire phrases a Lost/Dead session's
// delivery refusal carries, from both transports that produce it
// (prompt_target_liveness.go over the control socket, stream_liveness.go over
// the agent websocket). Like notDeliveredMarker the match is on text because
// the delivery reaches the manager over net/rpc, which flattens any type. The
// phrases are specific to the Lost/Dead states — the Archived and not-running
// refusals carry different prose — so a "recover the session" verdict is the
// only error this ever counts toward the task's consecutive-refusal run.
func isTargetNotLiveErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "is Lost; prompt not delivered") ||
		strings.Contains(err.Error(), "is Dead; prompt not delivered")
}

// targetLostMarkedError wraps a Lost/Dead refusal whose recording crossed the
// consecutive-refusal threshold: the row's last_run_status was already stamped
// "target-lost" under the store lock, so the cron fire's error-exit defer must
// not overwrite the marker with the generic "errored:" line. The wrapped error
// keeps the notAttempted tag so the watch paths still refund the rate slot.
type targetLostMarkedError struct{ err error }

func (e *targetLostMarkedError) Error() string { return e.err.Error() }
func (e *targetLostMarkedError) Unwrap() error { return e.err }

func isTargetLostMarkedErr(err error) bool {
	var m *targetLostMarkedError
	return errors.As(err, &m)
}

// errTargetBackedOff marks a delivery skipped while the task's lost-target
// backoff window is still open (#8150): nothing was attempted, and the caller
// handles it as a hold, not a failure — the scheduler logs nothing, the watch
// drainer parks the head until the window's named end, and a manual `af tasks
// trigger` reports the window rather than a silent skip.
var errTargetBackedOff = errors.New("target session is marked lost; deliveries backed off")

// targetBackedOffError carries the window's end so the drainer can sleep until
// exactly it instead of polling on a fixed cadence. Is answers both its own
// sentinel and errNotAttempted: a gated attempt provably delivered nothing,
// the same rule the pre-flight family is built on (tearingDownError).
type targetBackedOffError struct{ next time.Time }

func (e *targetBackedOffError) Error() string {
	return fmt.Sprintf("%v until %s", errTargetBackedOff, e.next.Format(time.RFC3339))
}

func (e *targetBackedOffError) Is(target error) bool {
	return target == errTargetBackedOff || target == errNotAttempted
}

// deferWhileAttached reports whether an automated delivery must be held because a
// TUI is attached full-screen to the target (#1586). Every SendPrompt delivery
// path routes through this: the fast "exists" path AND the wait-then-send path
// (the concurrent-create retry here). A TUI can attach during the wait —
// PauseStatusPoll leases by
// (repoID, title) even before the session exists — so all three must re-check the
// lease right before sending, or an automated prompt pastes into the pane the
// user is typing in (#1638). Only automated deliveries set DeferWhileAttached; a
// manual send-prompt is an explicit user action and still lands immediately.
func (m *Manager) deferWhileAttached(repoID string, req DeliverPromptRequest) bool {
	if !req.DeferWhileAttached {
		return false
	}
	// DeliverPrompt addresses the row by title, but the pause lease belongs to
	// its stable identity. Resolve only the already-tracked row here; an absent
	// row cannot be attached, while legacy ID-less pauses still use the title
	// fallback inside isPollPaused.
	m.mu.Lock()
	instance := m.instances[daemonInstanceKey(repoID, req.Title)]
	id := ""
	if instance != nil {
		id = instance.ID
	}
	m.mu.Unlock()
	return m.isPollPaused(repoID, req.Title, id)
}

// taskTargetAtUsageLimit reports under the same observation-settlement and
// account-limit fences the send boundary uses whether the tracked target is
// limit-reached. An attached target still has to ask: deferral protects the
// user's typing, but a limit-reached session cannot accept the work either, and
// the task record plus queue retention belong to the parked contract — a
// deferral would let a cron occurrence slip through as deliverable-after-detach
// and would keep a multi-day watch backlog in ordinary 72-hour retention
// instead of the durable limit park.
func (m *Manager) taskTargetAtUsageLimit(repoID, title string) bool {
	key := daemonInstanceKey(repoID, title)
	m.mu.Lock()
	instance := m.instances[key]
	m.mu.Unlock()
	if instance == nil {
		return false
	}
	opLock := m.opLockFor(key)
	opLock.Lock()
	defer opLock.Unlock()
	releaseObservation := instance.HoldAgentObservationSettlement()
	defer releaseObservation()
	m.accountLimitMu.Lock()
	defer m.accountLimitMu.Unlock()
	m.mu.Lock()
	current := m.instances[key]
	m.mu.Unlock()
	if current != instance {
		// A replacement mid-observation is unknown: do not park on the old
		// runtime's state. The deferred retry re-derives against the new one.
		return false
	}
	return instance.GetLiveness() == session.LiveLimitReached
}

// DeliverPrompt delivers a prompt to a target session, auto-creating that
// session when it does not exist. The whole create-or-send decision runs under
// a per-(repo, title) lock, so concurrent deliveries to the same shared target
// serialize: the first creates the session, the rest send into it in arrival
// order. This is the fix for #865, where the pre-lock path let two deliveries
// both observe "missing", both attempt creation, and dropped the loser's prompt
// when reserveCreate rejected the duplicate. Returns "started" when this call
// created the session and "sent" when it delivered into an existing one.
func (m *Manager) DeliverPrompt(req DeliverPromptRequest) (string, error) {
	status, _, err := m.DeliverPromptWithStatus(req)
	return status, err
}

// DeliverPromptWithStatus retains DeliverPrompt's task lifecycle status and
// also reports the closed delivery observation used by send-prompt --create.
// A newly started session is could-not-confirm: creation succeeded, but this
// path has no pane observation that could honestly prove its initial prompt.
func (m *Manager) DeliverPromptWithStatus(req DeliverPromptRequest) (string, session.PromptDeliveryStatus, error) {
	status, deliveryStatus, _, _, err := m.deliverPromptWithOutcome(req)
	return status, deliveryStatus, err
}

// deliverPromptWithOutcome also reports whether a newly created limit-parked
// session retained this exact prompt for resume. Only task delivery needs that
// distinction; the public status remains "parked: usage limit" either way. The
// created return carries the session this call auto-created (zero for a send
// into an existing target or any non-create outcome): its ID, CreatedAt, and
// LastPromptDeliveryStatus let the caller key its run-status write to the run
// and surface a provably-undelivered initial prompt as a failure (#5661, #5278).
func (m *Manager) deliverPromptWithOutcome(req DeliverPromptRequest) (string, session.PromptDeliveryStatus, bool, session.InstanceData, error) {
	// These all fail before any create or send — nothing was delivered — so they
	// are pre-flight and tagged notAttempted so the watch path refunds the rate
	// slot (#2501). RepoFromPath in particular is watch-reachable: a momentarily
	// unresolvable project during an outage must not burn budget.
	if req.Prompt == "" {
		return "", session.PromptCouldNotConfirm, false, session.InstanceData{}, notAttempted(fmt.Errorf("prompt is required"))
	}
	if req.RepoPath == "" {
		return "", session.PromptCouldNotConfirm, false, session.InstanceData{}, notAttempted(fmt.Errorf("repo path is required"))
	}
	repo, err := config.RepoFromPath(req.RepoPath)
	if err != nil {
		// Carry notDeliveredMarker so this is refundable across the RPC hop (#2501):
		// a momentarily unresolvable project during an outage must not burn budget.
		return "", session.PromptCouldNotConfirm, false, session.InstanceData{}, notAttempted(fmt.Errorf("%w; %s", err, notDeliveredMarker))
	}
	// A task's retained RepoID is its authoritative project binding. ProjectPath
	// still supplies the filesystem root a delivery needs, but a symlink or
	// worktree path can later resolve to a different repo. Refuse that implicit
	// rebind at the final daemon boundary so a task bound to A never delivers into
	// B; the operator can explicitly rebind the task through the supported update.
	if req.TaskRepoID != "" && req.TaskRepoID != repo.ID {
		return "", session.PromptCouldNotConfirm, false, session.InstanceData{}, notAttempted(fmt.Errorf("task is bound to repo %s, but project path %q now resolves to repo %s; prompt not delivered — rebind the task to use this project", req.TaskRepoID, req.RepoPath, repo.ID))
	}

	unlock := m.lockTarget(repo.ID, req.Title)
	defer unlock()
	testHookDeliverAfterTargetLock()

	exists, deleting, err := m.targetSessionState(repo.ID, req.Title)
	if err != nil {
		// A pre-flight state refresh that failed sent nothing (#2501): the watch
		// path must refund the rate slot this attempt reserved, not charge it.
		return "", session.PromptCouldNotConfirm, false, session.InstanceData{}, notAttempted(fmt.Errorf("could not check target session %q state; %s: %w", req.Title, notDeliveredMarker, err))
	}
	if deleting {
		return "", session.PromptCouldNotConfirm, false, session.InstanceData{}, notAttempted(fmt.Errorf("target session %q is being deleted; %s", req.Title, notDeliveredMarker))
	}
	if req.TaskOrigin && req.TaskID != "" {
		req.deliverDefaulted = task.CanonicalDeliver(req.Deliver) == ""
		req.Deliver = m.resolveTaskDelivery(repo.ID, req, exists)
	}
	if req.Deliver == task.DeliverMail {
		// Mail mode never types: no attach deferral and no limit park apply,
		// because storing mail disturbs nothing (daemon/task_mail.go).
		status, created, err := m.deliverTaskMail(repo.ID, repo.WorkspacePath(), req, exists)
		return status, session.PromptCouldNotConfirm, false, created, err
	}
	if exists {
		// A TUI is attached full-screen to this session (#1160 pause lease), so
		// the user is typing directly into its pane. Pasting an automated task
		// prompt + Enter now would append to and submit their half-typed line
		// (#1586). Defer instead of delivering: the caller holds the event (watch
		// re-queues and retries after detach; cron records the benign deferred
		// status and re-fires next tick) rather than corrupting live input. Only
		// automated deliveries set DeferWhileAttached — a manual send-prompt is an
		// explicit user action and still lands immediately.
		if m.deferWhileAttached(repo.ID, req) {
			// Attached AND limit-reached is a park, not a deferral: the limit is
			// the blocker the task record owns. Deferring would let a cron
			// occurrence deliver after the reset instead of being skipped, and
			// would leave a watch backlog in ordinary retention.
			if req.TaskOrigin && m.taskTargetAtUsageLimit(repo.ID, req.Title) {
				return TaskStatusLimitParked, session.PromptNotDelivered, false, session.InstanceData{}, nil
			}
			return StatusDeferredAttached, session.PromptNotDelivered, false, session.InstanceData{}, nil
		}
		send := SendPromptRequest{
			Title: req.Title, RepoID: repo.ID, Prompt: req.Prompt, TaskOrigin: req.TaskOrigin,
			TaskID: req.TaskID, SessionID: req.SessionID,
		}
		deliveryStatus, err := m.sendPromptGuarded(send, nil)
		if err != nil {
			if errors.Is(err, errTargetLimitReached) {
				return TaskStatusLimitParked, session.PromptNotDelivered, false, session.InstanceData{}, nil
			}
			return "", session.PromptCouldNotConfirm, false, session.InstanceData{}, err
		}
		return "sent", deliveryStatus, false, session.InstanceData{}, nil
	}

	// The session is absent and, because deliveries to this target serialize on
	// the per-target lock, no other in-daemon delivery is creating it. Validate
	// and create through one boundary-owning helper so task provenance covers
	// every refusal before Manager.CreateSession takes over.
	created, err := m.createMissingPromptTarget(req)
	if err != nil {
		// A creator outside this daemon (a plain `af sessions create`, the API)
		// can still claim the title between our check and reserveCreate. Rather
		// than drop the prompt (#865), wait for the session to materialize and
		// send into it. Genuine conflicts (branch collisions, config errors)
		// are not retryable and surface as-is.
		if isConcurrentCreateErr(err) {
			status, deliveryStatus, werr := m.waitThenSendToTarget(repo.ID, req)
			return status, deliveryStatus, false, session.InstanceData{}, werr
		}
		// A committed auto-create (#3357) provisioned a sandbox it could not
		// confirm teardown/startup for, but it durably recorded the session —
		// its retained InstanceData carries the identity the caller needs to key
		// its run-status write to the run. Surface that identity alongside the
		// committed marker rather than discarding it, so
		// controlServer.DeliverPrompt populates the response's
		// SessionID/SessionCreatedAt and the task RPC path can correlate the
		// run (#7880). The committed error propagates verbatim, exactly as
		// before, so a caller still branches on isMutationCommitted and does
		// not treat the durable row as retryable.
		if isMutationCommitted(err) && created.ID != "" {
			return createdTaskStatus(created), session.PromptCouldNotConfirm, false, created, err
		}
		return "", session.PromptCouldNotConfirm, false, session.InstanceData{}, fmt.Errorf("failed to auto-create target session %q: %w", req.Title, err)
	}
	status := createdTaskStatus(created)
	// Report the created session's identity so the caller can key its run-status
	// write to this run (#5661), and let a provably-undelivered initial prompt
	// surface as a failure rather than "started" (#5278): created carries the
	// ID, CreatedAt, and LastPromptDeliveryStatus the caller needs for both. The
	// public DeliveryStatus stays could-not-confirm — this path has no pane
	// observation that could honestly prove the initial prompt either way.
	return status, session.PromptCouldNotConfirm, status == TaskStatusLimitParked, created, nil
}

// createMissingPromptTarget owns the auto-create interval before CreateSession.
// req.Program flows directly through this path, bypassing
// controlServer.createSession and its gate, so it needs the same validation. A
// retained task program can be invalid after an upgrade or hand edit; that
// refusal still precedes any reservation or delivery and must keep its task
// provenance across the RPC hop. Once CreateSession is called, its own boundary
// owns classification through the reservation commit. The program is
// normalized here for the same reason as controlServer.createSession
// (trimProgramEnumIfBare): ResolveProgram's program_overrides lookup is an exact
// map key, so a stored " claude" would miss the "claude" override and launch the
// bare command, and the recorded enum the opaque same-target guard compares
// would carry the whitespace. Only a bare enum is trimmed; an arbitrary command
// string is preserved verbatim so an intentional trailing space is not stripped.
func (m *Manager) createMissingPromptTarget(req DeliverPromptRequest) (_ session.InstanceData, retErr error) {
	managerDelegated := false
	defer func() {
		if !managerDelegated {
			retErr = taskPreflightError(req.TaskOrigin, "", req.TaskRepoID, retErr)
		}
	}()

	if err := validateCreateProgram(req.Program); err != nil {
		return session.InstanceData{}, err
	}
	req.Program = trimProgramEnumIfBare(req.Program)
	// Mirror the host whitespace trim controlServer.createSession applies at its
	// RPC boundary: this path bypasses that handler and copies req.Host straight
	// into Manager.CreateSession, so without trimming here a whitespace-only
	// DeliverPromptRequest.Host would force BackendSSH and reach reserveCreate
	// (renaming any archived session holding the title) before sshRuntime.Provision
	// trims it back to absent and fails — the same fail-after-mutation the
	// boundary trim closes (#5744, #6988).
	req.Host = strings.TrimSpace(req.Host)
	managerDelegated = true
	return m.CreateSession(context.Background(), CreateSessionRequest{
		Title:      req.Title,
		RepoPath:   req.RepoPath,
		Program:    req.Program,
		Host:       req.Host,
		Prompt:     req.Prompt,
		TaskRepoID: req.TaskRepoID,
		TaskOrigin: req.TaskOrigin,
		// Bind the auto-created target to the owning task so the run-keyed
		// failure/interrupted stampers (stampTaskRunFailed,
		// stampTaskRunInterrupted) and the on_complete lifecycle can operate on
		// it — the same provenance the create-per-run branch in taskrun.go sets
		// (TaskID: t.ID). Without it the session has TaskID == "" for life, so
		// every stamper bails by early return and a failed/lost auto-created run
		// is silently dropped with no log and no event (#5661). MaxConcurrentRuns
		// is deliberately not forwarded: a targeted delivery reuses one named
		// session, not the per-fire spawn the cap bounds, and the request carries
		// no cap; the cap stays inert here exactly as it was before this bound
		// the session (the targeted branch never enforced a cap).
		TaskID: req.TaskID,
		// Mark this as a task's reusable target_session (#7880), not a per-fire
		// spawn the task may reap: the on_complete lifecycle reads this sticky
		// fact to keep the target in place even if the task is edited mid-run to
		// drop the target and set archive/kill. task.onCompleteApplies already
		// says a target session is not the task's to reap, but the lifecycle
		// reloads the task's CURRENT policy, so this records that intent at
		// creation and carries it across such an edit.
		TaskTargetSession: true,
		// The caller's session claim (#8235 PR 3): a send-prompt --create run
		// inside an af pane hangs the auto-created session under that session;
		// a task delivery carries no claim — its parent comes from the task's
		// added_by inside the create's dispatch resolution.
		SessionID: req.SessionID,
		// Provenance parity with createSessionScoped: a sandbox's send-prompt
		// --create and a sandbox-owned task's auto-created target record the
		// sandbox session as their creator, so the row says who made it and the
		// generic credential-lending rules apply to the placement.
		CreatedBySandbox: req.SandboxOwner,
	})
}

// lockTarget acquires the per-(repo, title) delivery lock, creating it on first
// use, and returns the unlock function. Mirrors startLockForRepo: the map is
// guarded by m.mu but the returned mutex is held outside it, so a long-running
// delivery never blocks unrelated manager operations.
func (m *Manager) lockTarget(repoID, title string) func() {
	m.mu.Lock()
	key := daemonInstanceKey(repoID, title)
	lock := m.targetLocks[key]
	if lock == nil {
		lock = &sync.Mutex{}
		m.targetLocks[key] = lock
	}
	m.mu.Unlock()

	lock.Lock()
	return lock.Unlock
}

// targetSessionState reports whether a session with the given title exists for
// the repo (in memory or persisted) and whether it is mid-teardown. It does not
// expose liveness: that point-in-time sample is not safe for delivery admission;
// SendPromptWithStatus decides it under the per-instance observation fence.
// Deleting is transient
// in-memory state that is never persisted (#844/#847); the daemon's KillSession
// path records it in killsInFlight, while TUI-initiated teardown is reflected on
// the live instance as OpKilling.
func (m *Manager) targetSessionState(repoID, title string) (exists, deleting bool, err error) {
	m.mu.Lock()
	if rerr := m.refreshLocked(); rerr != nil {
		m.mu.Unlock()
		return false, false, rerr
	}
	key := daemonInstanceKey(repoID, title)
	inst := m.instances[key]
	_, killing := m.killsInFlight[key]
	m.mu.Unlock()
	if killing {
		return true, true, nil
	}
	if inst != nil {
		return true, inst.IsTearingDown(), nil
	}

	exists, err = repoHasSessionTitle(repoID, title)
	return exists, false, err
}

// waitForTargetSession blocks until the target session exists, bounded by
// targetDeliverWait. Liveness is deliberately left to SendPromptWithStatus's
// final per-instance observation fence: refusing from this point-in-time sample
// can skip an occurrence while an already-captured healthy snapshot is settling.
func (m *Manager) waitForTargetSession(repoID, title string) error {
	return m.waitForTargetSessionUntil(repoID, title, time.Now().Add(targetDeliverWait))
}

// waitForTargetSessionUntil is waitForTargetSession against a caller-owned
// deadline, so waitThenSendToTarget can resume waiting after a not-yet-
// restorable send without granting itself a fresh budget.
func (m *Manager) waitForTargetSessionUntil(repoID, title string, deadline time.Time) error {
	for {
		exists, deleting, err := m.targetSessionState(repoID, title)
		if err != nil {
			// Carry notDeliveredMarker on EVERY error path so a wait that ends
			// without delivering is refundable across the RPC hop (#2501). The
			// deleting/liveness branches already say "prompt not delivered"; the
			// state-refresh and timeout paths must too, since the timeout is the
			// outage case a root-targeted watch task hits.
			return fmt.Errorf("could not check target session %q state; %s: %w", title, notDeliveredMarker, err)
		}
		if deleting {
			return fmt.Errorf("target session %q is being deleted; %s", title, notDeliveredMarker)
		}
		if exists {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("timed out waiting for target session %q to be created; %s", title, notDeliveredMarker)
		}
		targetDeliverSleep(targetDeliverPoll)
	}
}

// waitThenSendToTarget is DeliverPrompt's concurrent-create path (#865): another
// creator holds the title, so wait for the session and send into it, all within
// one targetDeliverWait budget.
//
// "Exists" is not "deliverable" (#8472). waitForTargetSession ends as soon as the
// durable record is on disk, but an outside creator publishes that record before
// its instance can be restored and attached, so a send in that window fails to
// restore — a pre-flight failure that sent nothing. That is the session still
// materializing, not a terminal refusal: go back to waiting on the same
// deadline. Any other send outcome, success or failure, ends the wait. A record
// that never becomes restorable is bounded by the deadline exactly as an absent
// session is, and the refusal says which condition it timed out on.
func (m *Manager) waitThenSendToTarget(repoID string, req DeliverPromptRequest) (string, session.PromptDeliveryStatus, error) {
	deadline := time.Now().Add(targetDeliverWait)
	for {
		if werr := m.waitForTargetSessionUntil(repoID, req.Title, deadline); werr != nil {
			// The target never materialized within the wait (it was deleted or
			// targetDeliverWait elapsed): nothing was sent, so this is pre-flight
			// and must refund (#2501). This is the outage path — a 30s wait that
			// times out repeatedly would otherwise drain the budget the recovery
			// needs.
			return "", session.PromptCouldNotConfirm, notAttempted(werr)
		}
		// A TUI can attach during the wait above, so re-check the defer lease
		// before sending — otherwise this path pastes into an attached pane the
		// "exists" path would have deferred (#1638).
		if m.deferWhileAttached(repoID, req) {
			if req.TaskOrigin && m.taskTargetAtUsageLimit(repoID, req.Title) {
				return TaskStatusLimitParked, session.PromptNotDelivered, nil
			}
			return StatusDeferredAttached, session.PromptNotDelivered, nil
		}
		deliveryStatus, serr := m.SendPromptWithStatus(SendPromptRequest{
			Title: req.Title, RepoID: repoID, Prompt: req.Prompt, TaskOrigin: req.TaskOrigin,
			TaskID: req.TaskID, SessionID: req.SessionID,
		})
		if serr == nil {
			return "sent", deliveryStatus, nil
		}
		if errors.Is(serr, errTargetLimitReached) {
			return TaskStatusLimitParked, session.PromptNotDelivered, nil
		}
		if !errors.Is(serr, errTargetNotRestorable) {
			return "", session.PromptCouldNotConfirm, serr
		}
		if !time.Now().Before(deadline) {
			return "", session.PromptCouldNotConfirm, notAttempted(fmt.Errorf("timed out waiting for target session %q to become restorable: %w", req.Title, serr))
		}
		targetDeliverSleep(targetDeliverPoll)
	}
}

// errConcurrentCreate marks the retryable race in #865: another creator already
// claimed the exact title between DeliverPrompt's existence check and its
// reserveCreate, so the session will materialize shortly and waiting-then-sending
// is correct. Only the genuine in-flight reservation/record rejections wrap it
// (see validateTitleAvailableLocked and appendInstanceData). Terminal conflicts
// — a tmux orphan with no daemon/disk record (#916), a branch collision, or a
// remote hook-name clash — stay plain so DeliverPrompt surfaces them immediately
// instead of waiting out waitForTargetSession's timeout.
var errConcurrentCreate = errors.New("concurrent create in progress")

// isConcurrentCreateErr reports whether a CreateSession failure is the retryable
// concurrent-create race in #865. Substring matching on "already exists" used to
// also catch the tmux-orphan rejection (#916), which is terminal and would never
// resolve by waiting; classification now keys off the errConcurrentCreate
// sentinel so only genuinely-retryable rejections trigger wait-then-send.
func isConcurrentCreateErr(err error) bool {
	return errors.Is(err, errConcurrentCreate)
}
