package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/session"
)

// Recovering a hook sandbox that was paused or stopped OUTSIDE af (#8339).
//
// af's own idle pause leaves a durable marker, and the marker is what wakes the
// host again. A pause by the operator or the provider leaves none: the probes
// stop being answered, which is all an outage ever looks like. resume_cmd is the
// only thing af holds that can tell the two apart, so an unexplained outage, a
// startup reattach that failed, an explicit restore and a kill that cannot reach
// its host all try it.
//
// This file owns WHEN. session/external_pause.go owns what one attempt does, and
// why a failed one changes nothing about the session.

const (
	// hostWakeBackoffBase/Cap space the attempts for one session. The spacing
	// follows every attempt, successful or not: a host the provider keeps
	// suspending would otherwise be woken in a tight loop, each wake a success.
	hostWakeBackoffBase = time.Minute
	hostWakeBackoffCap  = 30 * time.Minute
	// hostWakeQuiet is how long a session must go without an attempt before its
	// spacing starts over. It exceeds the cap, or a permanently stopped host
	// would reset its own backoff.
	hostWakeQuiet = 2 * hostWakeBackoffCap
	// hostWakeConcurrency bounds the speculative resume_cmd runs across all
	// sessions. A dead uplink makes every hook session unreachable at once, and
	// that must not become one provider call per session in the same second.
	hostWakeConcurrency = 4
)

// hostWakeState paces the speculative resume_cmd runs of one session, keyed by
// stableSessionKey. Guarded by Manager.mu.
type hostWakeState struct {
	instance *session.Instance
	repoID   string
	rowKey   string // daemonInstanceKey
	running  bool
	forKill  bool
	attempts int
	lastEnd  time.Time
	nextAt   time.Time
	// reconnectOwed marks a row no probe will ever retrigger: one the startup
	// reattach could not bind, or one left paused by a failed reconnect. The
	// status sweep retries it.
	reconnectOwed bool
}

func hostWakeBackoff(attempts int) time.Duration {
	delay := hostWakeBackoffBase
	for n := 1; n < attempts && delay < hostWakeBackoffCap; n++ {
		delay *= 2
	}
	return min(delay, hostWakeBackoffCap)
}

// hostWakeKind says who asked for an attempt.
type hostWakeKind int

const (
	// hostWakeAutomatic obeys the spacing and the concurrency bound.
	hostWakeAutomatic hostWakeKind = iota
	// hostWakeForKill is the daemon's own retry of a retained kill. Same bounds.
	hostWakeForKill
	// hostWakeOperator is a person waiting on a kill or a restore. It runs now.
	hostWakeOperator
)

// hostWakeStateLocked returns the session's state, creating it. Callers hold m.mu.
func (m *Manager) hostWakeStateLocked(repoID string, inst *session.Instance) *hostWakeState {
	key := stableSessionKey(repoID, inst)
	st := m.hostWakes[key]
	if st == nil || st.instance != inst {
		st = &hostWakeState{instance: inst, repoID: repoID, rowKey: daemonInstanceKey(repoID, inst.Title)}
		if m.hostWakes == nil {
			m.hostWakes = map[string]*hostWakeState{}
		}
		m.hostWakes[key] = st
	}
	return st
}

// admitHostWake claims one attempt, or returns nil when none may start now.
func (m *Manager) admitHostWake(repoID string, inst *session.Instance, kind hostWakeKind) *hostWakeState {
	now := nowFunc()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.instances[daemonInstanceKey(repoID, inst.Title)] != inst {
		return nil
	}
	st := m.hostWakeStateLocked(repoID, inst)
	if st.running {
		return nil
	}
	if !st.lastEnd.IsZero() && now.Sub(st.lastEnd) > hostWakeQuiet {
		st.attempts = 0
	}
	if kind != hostWakeOperator {
		running := 0
		for _, other := range m.hostWakes {
			if other.running {
				running++
			}
		}
		if now.Before(st.nextAt) || running >= hostWakeConcurrency {
			return nil
		}
	}
	st.running, st.forKill = true, kind == hostWakeForKill
	return st
}

// settleHostWake books a finished attempt. One that never reached an answer is
// not an attempt: it spends no backoff, and whatever superseded it owns the row.
func (m *Manager) settleHostWake(st *hostWakeState, err error) {
	now := nowFunc()
	unanswered := errors.Is(err, session.ErrNoResumeCmd) || errors.Is(err, session.ErrHostWakeNotRun)
	stillPaused := err != nil && st.instance.IsPaused() && !st.instance.UserKilled()
	m.mu.Lock()
	st.running, st.forKill = false, false
	switch {
	case unanswered:
		if errors.Is(err, session.ErrNoResumeCmd) {
			// Nothing to pace, but the next look re-reads the project's config.
			st.nextAt = now.Add(hostWakeBackoffBase)
		}
	default:
		st.attempts++
		st.lastEnd = now
		st.nextAt = now.Add(hostWakeBackoff(st.attempts))
		st.reconnectOwed = err != nil && (st.reconnectOwed || stillPaused)
	}
	next := st.nextAt
	m.mu.Unlock()
	if err != nil && !unanswered {
		m.warn().Printf("session %q: %v. The session is left as it was: unreachable is not evidence that its sandbox is gone. The next automatic attempt is no sooner than %s",
			st.instance.Title, err, next.Sub(now).Round(time.Second))
	}
	if errors.Is(err, session.ErrNoResumeCmd) {
		return // nothing ran, so there is no edge to announce
	}
	// Here, with the pause gate released: the stamp's persist takes the repo start
	// lock, which must never be waited for under the gate.
	m.settleInterruptedRun(st.repoID, st.instance)
	m.clearResumingAnnounce(st.repoID, st.instance)
	m.publishSessionTransition(st.repoID, st.instance)
}

// runHostWake runs one attempt on the calling goroutine.
func (m *Manager) runHostWake(ctx context.Context, repoID string, inst *session.Instance, kind hostWakeKind, run func(context.Context) error) error {
	st := m.admitHostWake(repoID, inst, kind)
	if st == nil {
		return fmt.Errorf("%w: another attempt is already running for this session", session.ErrHostWakeNotRun)
	}
	err := run(ctx)
	m.settleHostWake(st, err)
	return err
}

// startHostWake runs one attempt in the background, if one is due. resume_cmd may
// take minutes, so it never runs on the status sweep's goroutine; a daemon
// shutdown stops the script rather than waiting for it.
func (m *Manager) startHostWake(repoID string, inst *session.Instance, kind hostWakeKind, run func(context.Context) error) {
	st := m.admitHostWake(repoID, inst, kind)
	if st == nil {
		return
	}
	stop, ok := m.beginBackgroundMutation()
	if !ok {
		m.mu.Lock()
		st.running = false
		m.mu.Unlock()
		return
	}
	go func() {
		defer m.backgroundMutationWG.Done()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		}()
		m.settleHostWake(st, run(ctx))
	}()
}

// exclusiveRebuild runs a woken host's transport rebuild under the session's
// operation lock, so no kill, handoff or archive can commit during it. TryLock:
// the wake holds the pause gate here, and the lock's owner may be waiting on that
// gate. A busy session is left to its operation, and the next attempt retries.
func (m *Manager) exclusiveRebuild(repoID string, inst *session.Instance) func(func() error) error {
	key := daemonInstanceKey(repoID, inst.Title)
	return func(rebuild func() error) error {
		opLock := m.opLockFor(key)
		if !opLock.TryLock() {
			return errors.New("resume_cmd succeeded, but another operation is using the session, so its transport was not rebuilt")
		}
		defer opLock.Unlock()
		m.mu.Lock()
		current := m.instances[key] == inst
		m.mu.Unlock()
		if !current {
			return fmt.Errorf("%w: the session was replaced first", session.ErrHostWakeNotRun)
		}
		return rebuild()
	}
}

// wakeUnreachableHost answers a durable, unexplained outage of a hook session:
// it tries resume_cmd in the background and reconnects if that woke the host.
func (m *Manager) wakeUnreachableHost(repoID string, inst *session.Instance) {
	if !inst.IsHookRemote() {
		return
	}
	m.startHostWake(repoID, inst, hostWakeAutomatic, func(ctx context.Context) error {
		return inst.WakeUnreachableHost(ctx, m.pauseMarkerPersist(repoID), m.exclusiveRebuild(repoID, inst))
	})
}

// oweHostReconnect records a row the startup reattach could not bind, and
// starts a hook row's first wake (an ssh/sandbox row's first attempt was that
// reattach). Nothing else would retry it: a row with no client is
// never probed, so a host paused or down while the daemon was down stayed lost
// for good. Hook rows and ssh/sandbox rows (#5571 W1.6) alike; an ssh/sandbox
// row shows cause, the reattach's error, as ssh said it.
func (m *Manager) oweHostReconnect(repoID string, inst *session.Instance, cause error) {
	if inst.MoveOwnsDestination() {
		// Recovery owns an uncommitted move's destination; nothing may wake it
		// (#8656). A committed move's row is owed like any other.
		return
	}
	sandbox := inst.SandboxRuntimeUnbound()
	if !sandbox && !inst.HookRuntimeUnbound() {
		return
	}
	m.mu.Lock()
	st := m.hostWakeStateLocked(repoID, inst)
	st.reconnectOwed = true
	if sandbox {
		// The failed reattach was this row's first attempt: the sweep retries it
		// once the backoff has passed.
		st.nextAt = nowFunc().Add(hostWakeBackoffBase)
	}
	m.mu.Unlock()
	if sandbox {
		inst.SetUnreachable(cause)
	}
	if !sandbox {
		m.startOwedReconnect(st)
	}
}

// owePausedReconnect arms the reconnect sweep for a paused row whose durable
// marker records a failed recovery (PausedData.ReconnectOwed): resume_cmd (or
// an ssh probe) proved the host awake, the transport rebind failed, and the
// durable marker was left over a reachable host whose client is nil. Such a row
// is exactly the "no probe will ever retrigger" case reconnectOwed exists for,
// but oweHostReconnect cannot serve it — HookRuntimeUnbound is false while the
// pause marker is held, and the startup reattach returns ErrReattachIneligible
// for paused rows, so nothing else arms it. A deliberate idle pause leaves
// ReconnectOwed false, so this is a no-op for the rows the idle-pause feature
// parks on purpose — waking every persisted-paused row at boot would defeat it.
// A killed tombstone is excluded: MarkUserKilled does not clear the marker, and
// FromInstanceData restores it, so a row the user killed can still arrive here on
// a daemon restart. Arming the sweep would run resume_cmd on a host the user
// explicitly killed — racing the tombstone's teardown retry — so the tombstone's
// own teardown must settle the row instead.
func (m *Manager) owePausedReconnect(repoID string, inst *session.Instance) {
	snap := inst.PausedSnapshot()
	if snap == nil || !snap.ReconnectOwed {
		return
	}
	if inst.UserKilled() {
		return
	}
	m.mu.Lock()
	st := m.hostWakeStateLocked(repoID, inst)
	st.reconnectOwed = true
	m.mu.Unlock()
	m.startOwedReconnect(st)
}

func (m *Manager) startOwedReconnect(st *hostWakeState) {
	inst, repoID := st.instance, st.repoID
	if inst.MoveOwnsDestination() {
		return
	}
	m.startHostWake(repoID, inst, hostWakeAutomatic, func(ctx context.Context) error {
		if inst.IsPaused() {
			// A kill that landed after the sweep was armed (or a killed
			// tombstone the in-memory map still holds) must not run resume_cmd:
			// it would revive the host the user killed before the tombstone's
			// teardown settled it. compensateKilledResume only catches a
			// mid-resume kill AFTER resume_cmd ran. Returning nil settles the
			// attempt and clears the obligation, the same way a settled hook
			// row does below.
			if inst.UserKilled() {
				return nil
			}
			return m.ensureRemoteAwake(repoID, inst)
		}
		if inst.SandboxRuntimeUnbound() {
			// An ssh/sandbox host has no resume_cmd; it comes back by itself. The
			// attempt is the startup reattach: it binds the workspace the row
			// recorded, or restarts a dead agent-server in place, and never
			// provisions, clones or reaps (#5571 W1.6). Its outcome goes on the
			// row's outage note, unclassified: a failure shows ssh's own words (a
			// refused login, a changed host key), an answer retires the note.
			// settleHostWake then publishes the row.
			err := m.reattachRow(st.rowKey, inst)
			switch {
			case err == nil:
				inst.ClearUnreachable()
			case errors.Is(err, session.ErrReattachIneligible):
				return nil
			default:
				inst.SetUnreachable(err)
			}
			return err
		}
		if !inst.HookRuntimeUnbound() {
			return nil // a restore, a kill or a replacement settled the row first
		}
		m.mu.Lock()
		retry := st.attempts > 0
		m.mu.Unlock()
		// On a retry the host may be back by itself; that is cheaper to ask than
		// to wake.
		if retry && m.reattachRow(st.rowKey, inst) == nil {
			return nil
		}
		if err := inst.WakeUnreachableHost(ctx, m.pauseMarkerPersist(repoID), m.exclusiveRebuild(repoID, inst)); err != nil {
			return err
		}
		err := m.reattachRow(st.rowKey, inst)
		switch {
		case err == nil, errors.Is(err, session.ErrReattachIneligible):
			return nil
		default:
			return fmt.Errorf("resume_cmd succeeded, but the session could not be reattached: %w", err)
		}
	})
}

// sweepHostWakes retries the owed reconnects that are due and drops the state of
// sessions the daemon no longer tracks.
func (m *Manager) sweepHostWakes() {
	now := nowFunc()
	var due []*hostWakeState
	m.mu.Lock()
	for key, st := range m.hostWakes {
		switch {
		case st.running:
		case m.instances[st.rowKey] != st.instance:
			delete(m.hostWakes, key)
		case st.reconnectOwed && !now.Before(st.nextAt):
			due = append(due, st)
		}
	}
	m.mu.Unlock()
	for _, st := range due {
		m.startOwedReconnect(st)
	}
}

// killHostWakeRunningLocked reports a background resume_cmd serving this
// session's kill. The retry loop waits for it: a teardown beside it could delete
// the host and then have it revived. Callers hold m.mu.
func (m *Manager) killHostWakeRunningLocked(repoID string, inst *session.Instance) bool {
	st := m.hostWakes[stableSessionKey(repoID, inst)]
	return st != nil && st.running && st.forKill
}

// retryKillAfterWake is the explicit kill's answer to a teardown that could not
// reach its host: wake the host, then tear it down once more. The operator is
// waiting on this call, so it runs here and reports what actually happened.
func (m *Manager) retryKillAfterWake(repoID string, inst *session.Instance, stage *killStage, teardownErr error) error {
	if !inst.IsHookRemote() || !session.TeardownStateUnknown(teardownErr) || session.CleanupHandleUnusable(teardownErr) {
		return teardownErr
	}
	stage.set("running resume_cmd for a host that may be paused")
	stage.allow(session.RemoteResumeBudget() + killWatchdogFixed)
	err := m.runHostWake(context.Background(), repoID, inst, hostWakeOperator, inst.WakeForTeardown)
	switch {
	case errors.Is(err, session.ErrNoResumeCmd), errors.Is(err, session.ErrHostWakeNotRun):
		return teardownErr
	case err != nil:
		return killNeedsHostError(inst.Title, err.Error(), teardownErr)
	}
	stage.set("tearing down the woken host")
	retryErr := inst.KillTrustingOwnLifecycleLock()
	if session.TeardownStateUnknown(retryErr) {
		return killNeedsHostError(inst.Title, "resume_cmd succeeded, but the teardown still could not be completed", retryErr)
	}
	return retryErr
}

// explainKillWake puts the last failed resume_cmd ahead of a retried teardown's
// error.
func explainKillWake(inst *session.Instance, teardownErr error) error {
	if note := inst.HostWakeFailure(); note != "" && !session.CleanupHandleUnusable(teardownErr) {
		return killNeedsHostError(inst.Title, note, teardownErr)
	}
	return teardownErr
}

// wakeKilledHost is the retry loop's half of the same answer. That loop runs on
// the status sweep's goroutine, so the wake goes to the background and the kill
// is retried on the first sweep after it succeeds.
func (m *Manager) wakeKilledHost(repoID, key string, inst *session.Instance, teardownErr error) {
	if !inst.IsHookRemote() || session.CleanupHandleUnusable(teardownErr) {
		return
	}
	m.startHostWake(repoID, inst, hostWakeForKill, func(ctx context.Context) error {
		err := inst.WakeForTeardown(ctx)
		if err == nil {
			m.restartKillRetry(key)
		}
		return err
	})
}

// killHostError is a kill that could not reach its host. Its text names both ways
// out; the row keeps those apart from the cause.
type killHostError struct {
	title, cause string
	teardown     error
}

func killNeedsHostError(title, cause string, teardownErr error) error {
	return &killHostError{title: title, cause: cause, teardown: teardownErr}
}

func (e *killHostError) Error() string {
	return fmt.Sprintf("%s. Fix remote_hooks.resume_cmd or start the host yourself, and the kill finishes on its own. "+
		"If you have closed the sandbox through its provider, drop af's record with `%s`. The teardown reported: %v",
		e.cause, shellsuggest.Command("af", "sessions", "kill", "--forget-record", e.title), e.teardown)
}

func (e *killHostError) Unwrap() error { return e.teardown }

// facts is the error without its advice.
func (e *killHostError) facts() error {
	return fmt.Errorf("%s; the teardown reported: %w", e.cause, e.teardown)
}

// manualRestoreLiveness is the restore's pre-replacement probe. A hook session
// with no client bound answers "not provisioned", which licenses a replacement
// and with it delete_cmd; but all that means is that the host did not answer
// when this daemon started. So it is woken and reattached first, and a host that
// will not wake is refused exactly like any other unreachable sandbox (#8339).
// --force-reap asked for the replacement and skips this.
func (m *Manager) manualRestoreLiveness(repoID, key string, inst *session.Instance, force bool) (livenessProbe, error) {
	if !force && inst.HookRuntimeUnbound() {
		err := m.runHostWake(context.Background(), repoID, inst, hostWakeOperator, func(ctx context.Context) error {
			persist := m.pauseMarkerPersist(repoID)
			if err := inst.WakeUnreachableHost(ctx, persist, nil); err != nil {
				return err
			}
			m.installReattachPersists(repoID, key, inst)
			return inst.ReconnectWokenRuntime(persist)
		})
		if err != nil && !errors.Is(err, session.ErrNoResumeCmd) {
			return probeUnknown, fmt.Errorf(
				"cannot restore %q: its sandbox did not answer, and it may only be paused (%w), so replacing it would discard anything it has not pushed. Recovery guidance: %s",
				inst.Title, err, reapRefusalSuggestionFor(repoID, inst))
		}
	}
	return m.remoteSandboxLivenessForOperator(inst), nil
}

// restartAgentServerInPlace is the in-place recovery both restore doors share
// (#8672): session.RestartDeadAgentServer under the host-wake gate, with held
// the operation fence the caller raised (OpNone for a live row, OpRestoring
// for a Lost one). The caller holds the session's operation lock.
func (m *Manager) restartAgentServerInPlace(repoID, key string, inst *session.Instance, held session.InFlightOp) error {
	var outcome session.InPlaceRecovery
	err := m.runHostWake(context.Background(), repoID, inst, hostWakeOperator, func(ctx context.Context) error {
		m.installReattachPersists(repoID, key, inst)
		var rerr error
		outcome, rerr = inst.RestartDeadAgentServer(ctx, m.pauseMarkerPersist(repoID), held)
		return rerr
	})
	if err != nil {
		return err
	}
	// Only a relaunched agent is a replaced runtime. An answer, a re-dial or an
	// adopted tmux session keeps the agent that was prompted, and with it the
	// prompt evidence and task-run boundary a replacement would retire: a task
	// must not be finished before its turn is seen.
	if outcome == session.RecoveryAgentRelaunched {
		m.noteRuntimeReplaced(repoID, inst)
	} else {
		m.clearRemoteLoss(stableSessionKey(repoID, inst))
	}
	return nil
}

// restoreLostHookInPlace is the Lost arm's door to the same recovery, for a
// hook row whose probe went unanswered and no --force-reap (#8672): it runs
// under the OpRestoring fence that arm raised, then the probe is asked again,
// and only an answer proceeds (to the arm's alive heal). Anything else
// refuses, as the indeterminate arm always has, and nothing is replaced.
func (m *Manager) restoreLostHookInPlace(repoID, key string, inst *session.Instance) (livenessProbe, error) {
	if err := m.restartAgentServerInPlace(repoID, key, inst, session.OpRestoring); err != nil {
		return probeUnknown, fmt.Errorf("af could not recover session %q in place (%v); %w", inst.Title, err, refuseIndeterminateReap(repoID, inst))
	}
	if liveness := m.remoteSandboxLivenessForOperator(inst); liveness != probeAlive {
		return liveness, fmt.Errorf("af recovered session %q in place, but it still does not answer; %w", inst.Title, refuseIndeterminateReap(repoID, inst))
	}
	return probeAlive, nil
}

// restoreUnreachableInPlace is `af sessions restore` for a hook session that is
// still marked live but whose agent-server has stopped answering (#8672). When
// the host answers over ssh, it proves the recorded agent-server gone (and it is
// restarted in the existing workspace, the agent adopted or relaunched on its
// conversation) or still running (and af's tunnel to it is re-dialed); see
// session.RestartDeadAgentServer. Nothing is ever re-provisioned here. No
// answer, or an unclear one, refuses, naming why, and leaves the session as it
// was.
func (m *Manager) restoreUnreachableInPlace(repoID, title string, inst *session.Instance, u *session.UnreachableData) (string, error) {
	key := daemonInstanceKey(repoID, title)
	deleteSeq := m.projectDeleteSeqNow()
	opLock, waited, err := m.lockSessionOperationWithin(key, "restore", title)
	if err != nil {
		return "", err
	}
	defer opLock.Unlock()
	if err := m.claimRestoreOperation(repoID, key, title, waited, deleteSeq); err != nil {
		return "", err
	}
	defer m.releaseRestoreOperation(key)
	m.mu.Lock()
	current := m.instances[key] == inst
	m.mu.Unlock()
	if !current {
		return "", fmt.Errorf("session %q changed state before restore could start", title)
	}
	if err := m.restartAgentServerInPlace(repoID, key, inst, session.OpNone); err != nil {
		// A duration under a second is a flag just raised, not an outage's span.
		silence := "is not answering"
		if time.Since(u.Since) >= time.Second {
			silence = "has not answered for " + unreachableAge(u)
		}
		return "", fmt.Errorf(
			"cannot restore session %q: its agent-server %s (%s), and af could not recover it in place: %v. "+
				"The session is still marked live, and af retries the connection automatically. "+
				"Replacing its sandbox would discard everything it has not pushed; if that is expendable, kill and recreate it: %s",
			title, silence, u.Error, err, killSuggestionFor(inst))
	}
	if err := m.persistSettlement(repoID, key, inst); err != nil {
		return restoredArchiveResult(inst, inst.GetWorktreePath(),
			fmt.Errorf("session %q's agent-server was restarted, but the session could not be written to disk: %w", title, err))
	}
	return restoredArchiveResult(inst, inst.GetWorktreePath())
}
