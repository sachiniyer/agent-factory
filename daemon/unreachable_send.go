package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/sachiniyer/agent-factory/task"
)

// An unproven send to a remote whose host has stopped answering (#8417).
//
// A hook sandbox paused outside af answers nothing, so a prompt sent to it ends
// unproven — sent-unverified, or could-not-confirm — and before this the daemon
// learned of the outage only from the status poll's debounce: a dead ssh
// connection noticed by keepalive, then a 60s probe window, then the external
// wake (#8339). And once the host came back nothing revisited the prompt.
//
// Two things change, and nothing else:
//
//  1. The send itself asks. One bounded Alive probe runs as soon as the send
//     returns unproven; if the agent-server does not answer, the existing
//     external wake starts through wakeUnreachableHost — its admission,
//     backoff, concurrency cap and never-close/never-reprovision rules are the
//     only ones, because it is the only wake path. A row af paused itself is
//     never touched here: the send already woke it through ensureRemoteAwake.
//  2. The reconnect answers, from SEND-BOUND evidence only. The captures the
//     poll gets back after the probe failed feed the send's own turn watch
//     (#6474, #6590): a turn the agent began after the send promotes the
//     verdict to delivered, as today. Otherwise, once the agent has been seen
//     idle — no turn chrome — for a short observed window, and the row reads
//     Ready, the one negative af can prove is asked for: the send's own bound
//     draft still sitting unsubmitted in the agent's live input box (#7545's
//     staged-draft read). A draft queued behind a running turn is not lost, so
//     a busy agent never reaches that read. That settles not-delivered. Anything
//     else — no evidence, the draft gone or echoed, a pane af cannot read,
//     a send whose transport failed — leaves the verdict unproven, with a
//     note telling the caller to check the pane before resending. Evidence is
//     taken only inside sendReverifyWindow of the first reconnected frame;
//     past it a turn can no longer be attributed to the send.
//
// "No turn is running now" is never evidence of non-delivery: a turn can start
// and finish while the host is unreachable to af, which is exactly how a
// network outage with a live sandbox looks.
//
// Nothing is redelivered: resending without proof that the first copy was lost
// risks a double prompt.

var (
	// unreachableSendProbeTimeout bounds the probe the send pays for. It runs in
	// the background, so it never delays the send's reply; the poll's tie-break
	// budget is enough to tell a host that answers from one that does not.
	unreachableSendProbeTimeout = remoteLostConfirmTimeout
	// unreachableSendSettleWindow and unreachableSendSettleFrames are how long,
	// and over how many captured frames, the reconnected agent must be seen
	// idle before the staged-draft read is asked. Both must hold: the
	// clocked agents need two frames a tick apart to show a running turn at all,
	// and a fast poll must not burn the frames in a second. Vars so tests
	// compress them.
	unreachableSendSettleWindow = 20 * time.Second
	unreachableSendSettleFrames = 3
	// unreachableSendDraftRead is the staged-draft read, a seam for tests.
	unreachableSendDraftRead = func(instance *session.Instance) session.StagedDraftRead {
		read, _ := session.BoundDraftStillStaged(instance.AgentServer())
		return read
	}
)

// The notes a settlement leaves on the session's delivery record. Fixed
// sentences, never caller text, so every surface can show them as they are.
const (
	unreachableSendStagedNote = "the prompt was not delivered: the session's host stopped answering right after it was sent, " +
		"and once it reconnected the prompt was still sitting unsubmitted in the agent's input box. " +
		"Submit it from the pane, or clear the input box and send it again"
	unreachableSendUnprovenNote = "af could not confirm delivery; check the pane before resending"
	// unreachableSendAwaitingNote is the durable marker that a send is awaiting
	// its host's reconnect (#8560): written when the settlement is armed,
	// dropped at the first reconnected frame, and replaced by every settlement
	// or cleared by the next send. It is the only
	// state that survives a daemon restart, so it is read back through
	// awaitingReconnect alone. Records written by released versions carry this
	// exact sentence: rewording it must keep accepting the old one there.
	unreachableSendAwaitingNote = "the session's host stopped answering right after this prompt was sent; " +
		"af settles whether it arrived once the host reconnects. Do not resend it yet"
)

// errAwaitingMarkerOwed registers the marker's checkpoint with the settlement
// retry (recordSettlementWrite takes a failed write's error).
var errAwaitingMarkerOwed = errors.New("the awaiting-reconnect marker is owed to the settlement retry")

// awaitingReconnect reports whether a delivery note is the awaiting marker.
func awaitingReconnect(note string) bool {
	return note == unreachableSendAwaitingNote
}

// unreachableSend is one session's unproven send awaiting its host's return,
// keyed by stableSessionKey. Guarded by pausedMu, like the send watches beside it.
type unreachableSend struct {
	repoID      string
	attemptedAt time.Time
	// armedAt is when the probe found the host silent. Only a capture requested
	// after it can come from the reconnected host.
	armedAt time.Time
	agent   string
	watch   *task.TurnWatch
	// dispatchID is the mail dispatch THIS send opened, if any. A settlement
	// that proves the prompt never arrived retires it, or the dispatch sweep
	// reports "idle without done" for work the agent never received.
	dispatchID string
	// answered records that the send's own RPC returned without a transport
	// error: the agent-server took THIS send, so the draft evidence it bound is
	// this send's. A send whose transport failed may never have arrived, and
	// whatever draft the runtime holds belongs to an earlier send.
	answered bool
	// firstAt is the first reconnected frame: the evidence window runs from it.
	// idleSince and idleFrames measure the current run of frames that showed
	// the agent idle; a frame with turn chrome restarts it.
	firstAt    time.Time
	idleSince  time.Time
	idleFrames int
}

// unprovenSendStatus reports whether a send's verdict leaves delivery open.
func unprovenSendStatus(status session.PromptDeliveryStatus) bool {
	return status == session.PromptSentUnverified || status == session.PromptCouldNotConfirm
}

// wakeAfterUnprovenSend is point 1: probe a remote whose send ended unproven,
// and wake it through the existing path if it does not answer. attemptedAt is
// the send's own attempt instant; zero means nothing reached the transport. A
// send refused at the dial wakes the host the same way, but is not armed: it
// is already recorded not delivered, with nothing left to settle (#8669).
func (m *Manager) wakeAfterUnprovenSend(repoID string, instance *session.Instance, status session.PromptDeliveryStatus, sendErr error, c *task.SendConfirmation, attemptedAt time.Time, dispatchID string) {
	refused := errors.Is(sendErr, session.ErrEndpointRefused)
	if attemptedAt.IsZero() || !(refused || unprovenSendStatus(status)) || !isRemoteWorkspace(instance) {
		return
	}
	// These two refusals are not ambiguous: the pane provably took nothing.
	if errors.Is(sendErr, session.ErrDischargeRefusedDelivery) || errors.Is(sendErr, tmux.ErrSessionGone) {
		return
	}
	if instance.PauseTransitioning() || instance.UserKilled() {
		return // af's own pause owns this row; the send woke it already
	}
	// The settlement's own turn watch is cloned here, synchronously and under
	// pausedMu: a task send has already published the confirmation's watch to
	// the poll's re-verification feed, which folds frames into it under that
	// same lock. A clone is independent; copying it outside the lock would race
	// those writes.
	m.pausedMu.Lock()
	watch := c.ReverifyWatch().Clone()
	m.pausedMu.Unlock()
	stop, ok := m.beginBackgroundMutation()
	if !ok {
		return
	}
	as := instance.AgentServer()
	go func() {
		defer m.backgroundMutationWG.Done()
		select {
		case <-stop:
			return
		default:
		}
		if aliveWithin(as, unreachableSendProbeTimeout) != probeUnknown {
			return // the host answered; the send's verdict stands as recorded
		}
		// Re-read the pause boundary: a pause that began while the probe ran
		// explains the silence, and the pause machinery owns the row now.
		if instance.PauseTransitioning() || instance.UserKilled() {
			return
		}
		if refused {
			m.info().Printf("prompt to %q: its agent-server refused the connection, so nothing was sent; trying to wake its host now (#8669)", instance.Title)
		} else {
			// The durable marker, so a restart before the reconnect re-arms
			// this settlement and nothing else (#8560). It goes on BEFORE the
			// entry is armed: the poll can only see the entry once the marker
			// is there, so the first reconnected frame always drops it. It is
			// owed to the poll's settlement retry rather than written here:
			// this goroutine holds no op fence, and the retry writes only
			// under it, never over an operation in flight. Both steps hold the
			// repository start lock settlement writes take, so a checkpoint
			// snapshotted before the marker cannot retire the obligation
			// registered after it.
			startLock := m.startLockForRepo(repoID)
			startLock.Lock()
			if instance.NoteRecordedPromptUnproven(attemptedAt, unreachableSendAwaitingNote) {
				m.recordSettlementWrite(repoID, daemonInstanceKey(repoID, instance.Title), instance, errAwaitingMarkerOwed)
			}
			startLock.Unlock()
			m.armUnreachableSend(repoID, instance, watch, attemptedAt, sendErr == nil, dispatchID)
			m.info().Printf("prompt to %q: delivery is unproven and its agent-server does not answer; trying to wake its host now (#8417)", instance.Title)
		}
		m.wakeUnreachableHost(repoID, instance)
	}()
}

// armUnreachableSend records the send for settlement once its host is back. A
// newer send to the same session replaces it: the record names only the latest.
//
// watch must be the settlement's own: never a watch another feed also folds
// frames into, which would consume the ticks this settlement needs. Nil builds
// one bound to the attempt.
func (m *Manager) armUnreachableSend(repoID string, instance *session.Instance, watch *task.TurnWatch, attemptedAt time.Time, answered bool, dispatchID string) {
	agent := instance.ResolvedAgent()
	if watch == nil {
		watch = task.NewTurnWatch(agent, attemptedAt)
	}
	key := stableSessionKey(repoID, instance)
	m.pausedMu.Lock()
	defer m.pausedMu.Unlock()
	if prev := m.unreachableSends[key]; prev != nil {
		if prev.attemptedAt.After(attemptedAt) {
			return // a newer send already owns the record
		}
		if prev.attemptedAt.Equal(attemptedAt) && !prev.firstAt.IsZero() {
			// Rebuilt from the marker and already observing the reconnect:
			// its window and evidence stand, or a later turn could read as
			// this send's in a fresh one. Add only what the live arm knows.
			prev.repoID, prev.answered, prev.dispatchID = repoID, answered, dispatchID
			return
		}
	}
	if m.unreachableSends == nil {
		m.unreachableSends = map[string]*unreachableSend{}
	}
	m.unreachableSends[key] = &unreachableSend{
		repoID:      repoID,
		attemptedAt: attemptedAt,
		armedAt:     nowFunc(),
		agent:       agent,
		watch:       watch,
		answered:    answered,
		dispatchID:  dispatchID,
	}
}

// rearmUnreachableSend rebuilds the settlement of a send whose durable record
// still carries the awaiting marker, after a restart dropped the in-memory
// entry (#8560). Only the marker re-arms: a host that answered the probe never
// wrote it, and every settlement replaces it, so a settled send cannot re-arm
// and run its evidence window again. armedAt is the attempt instant: the
// marker was written after the probe failed, so any capture this daemon takes
// is after it, and the first reconnected frame is the watch's baseline.
// Whether the send's RPC returned is not durable, so answered stays false and
// the rebuilt entry forgoes only the staged-draft read. No dispatch is tied to
// it. Takes the instance's reads before pausedMu, never nested.
func (m *Manager) rearmUnreachableSend(key string, instance *session.Instance) {
	recordedAt, recorded := instance.LastPromptDelivery()
	if recordedAt.IsZero() || !unprovenSendStatus(recorded) || !awaitingReconnect(instance.LastPromptDeliveryNote()) {
		return
	}
	agent := instance.ResolvedAgent()
	m.pausedMu.Lock()
	defer m.pausedMu.Unlock()
	if m.unreachableSends[key] != nil {
		return
	}
	if m.unreachableSends == nil {
		m.unreachableSends = map[string]*unreachableSend{}
	}
	m.unreachableSends[key] = &unreachableSend{
		attemptedAt: recordedAt,
		armedAt:     recordedAt,
		agent:       agent,
		watch:       task.NewTurnWatch(agent, recordedAt),
	}
}

// unreachableSendPending reports whether the session has an unproven send
// waiting for its host's frames, re-arming one a restart dropped. The
// attached-session backstop admits it like a task send's re-verification, or
// an attach would starve it of frames.
func (m *Manager) unreachableSendPending(key string, instance *session.Instance) bool {
	m.rearmUnreachableSend(key, instance)
	m.pausedMu.Lock()
	defer m.pausedMu.Unlock()
	return m.unreachableSends[key] != nil
}

// unreachableSendVerdict is what one post-reconnect frame decided.
type unreachableSendVerdict int

const (
	unreachableSendPending unreachableSendVerdict = iota
	unreachableSendDelivered
	// unreachableSendAskDraft: the window passed without the send's turn; ask
	// whether its bound draft is still staged.
	unreachableSendAskDraft
	unreachableSendUnproven
)

// noteUnreachableSendEvidence is point 2, fed by the same captures as the
// task-send re-verification. It reports whether the session's delivery record
// changed, so the poll checkpoints it.
func (m *Manager) noteUnreachableSendEvidence(key string, instance *session.Instance, obs session.Observation, capturedAt time.Time) bool {
	if !obs.Captured {
		return false
	}
	m.rearmUnreachableSend(key, instance)
	// Both reads take i.mu, so they come BEFORE pausedMu, never nested in it.
	agent := instance.ResolvedAgent()
	recordedAt, recorded := instance.LastPromptDelivery()
	m.pausedMu.Lock()
	entry := m.unreachableSends[key]
	if entry == nil {
		m.pausedMu.Unlock()
		return false
	}
	if !recordedAt.Equal(entry.attemptedAt) || !unprovenSendStatus(recorded) {
		// A newer send, a replaced runtime or another settlement moved the
		// record on; there is nothing left for this entry to settle.
		delete(m.unreachableSends, key)
		m.pausedMu.Unlock()
		return false
	}
	if !capturedAt.After(entry.armedAt) {
		m.pausedMu.Unlock()
		return false
	}
	first := entry.firstAt.IsZero()
	verdict := entry.observe(agent, obs, capturedAt)
	attemptedAt, answered := entry.attemptedAt, entry.answered
	repoID, dispatchID := entry.repoID, entry.dispatchID
	m.pausedMu.Unlock()
	// The marker means "awaiting the reconnect" and nothing more. The evidence
	// window starts at this frame and is not durable, so a restart past it
	// could only open a fresh one, in which an unrelated later turn could read
	// as this send's. The first reconnected frame drops the marker: a restart
	// from here on leaves the send unproven rather than re-arm it.
	cleared := first && awaitingReconnect(instance.LastPromptDeliveryNote()) &&
		instance.NoteRecordedPromptUnproven(attemptedAt, "")

	if verdict == unreachableSendAskDraft {
		verdict = unreachableSendUnproven
		if answered {
			if instance.GetLiveness() != session.LiveReady {
				// The same exclusion the staged-draft watch applies: a row the
				// poll still holds Running may be about to take the draft.
				return false
			}
			// The read is an RPC, so it runs outside pausedMu.
			switch unreachableSendDraftRead(instance) {
			case session.StagedDraftStaged:
				if m.retireUnreachableSend(key, attemptedAt) &&
					instance.SettleRecordedPromptNotDelivered(attemptedAt, unreachableSendStagedNote) {
					m.warn().Printf("prompt to %q: its host reconnected with the prompt still unsubmitted in the agent's input box; recorded not delivered, and it was not resent (#8417)", instance.Title)
					if dispatchID != "" {
						m.closeUndeliveredDispatch(repoID, dispatchID)
					}
					return true
				}
				return false
			case session.StagedDraftUnreadable:
				// A blind read is never a negative: ask again on the next frame,
				// until the evidence window closes in observe.
				return false
			}
		}
	}
	switch verdict {
	case unreachableSendDelivered:
		if m.retireUnreachableSend(key, attemptedAt) && instance.PromoteRecordedPromptDelivered(attemptedAt) {
			m.info().Printf("prompt to %q: its host reconnected and the agent's turn began after the send; delivered (#8417)", instance.Title)
			return true
		}
	case unreachableSendUnproven:
		if m.retireUnreachableSend(key, attemptedAt) && instance.NoteRecordedPromptUnproven(attemptedAt, unreachableSendUnprovenNote) {
			m.info().Printf("prompt to %q: its host reconnected, and nothing bound to the send proves whether it was delivered; it stays unproven and was not resent (#8417)", instance.Title)
			return true
		}
	}
	return cleared
}

// retireUnreachableSend removes the entry for exactly the send stamped
// attemptedAt and reports whether this call did, so two poll paths racing on
// one session settle it once.
func (m *Manager) retireUnreachableSend(key string, attemptedAt time.Time) bool {
	m.pausedMu.Lock()
	defer m.pausedMu.Unlock()
	if e := m.unreachableSends[key]; e != nil && e.attemptedAt.Equal(attemptedAt) {
		delete(m.unreachableSends, key)
		return true
	}
	return false
}

// observe folds one reconnected frame in. Caller holds pausedMu.
func (e *unreachableSend) observe(agent string, obs session.Observation, capturedAt time.Time) unreachableSendVerdict {
	if agent != e.agent {
		// A handoff swapped the agent while the host was away: its chrome is not
		// the send's to read.
		return unreachableSendUnproven
	}
	if e.firstAt.IsZero() {
		e.firstAt = capturedAt
	}
	if capturedAt.Sub(e.firstAt) >= sendReverifyWindow {
		// Checked BEFORE the watch: a turn this long after the host came back
		// can no longer be attributed to the send, and neither can a draft.
		return unreachableSendUnproven
	}
	if e.watch.Observe(obs.Content, capturedAt) {
		return unreachableSendDelivered
	}
	shown, known := task.TurnChromeShown(obs.Content, agent)
	switch {
	case !known:
		// A signatureless agent shows neither a turn nor idleness, so neither
		// verdict can ever be proven: say so now rather than wait out the window.
		return unreachableSendUnproven
	case shown:
		e.idleSince, e.idleFrames = time.Time{}, 0
		return unreachableSendPending
	}
	if e.idleSince.IsZero() {
		e.idleSince = capturedAt
	}
	e.idleFrames++
	if e.idleFrames >= unreachableSendSettleFrames && capturedAt.Sub(e.idleSince) >= unreachableSendSettleWindow {
		return unreachableSendAskDraft
	}
	return unreachableSendPending
}

// A caller's send refused at the dial is held for the reconnect (#8669).
//
// Nothing was sent, so sending again is safe, and the send has already started
// the host's wake (wakeAfterUnprovenSend). Rather than fail at once (an agent
// that sends to another agent rarely reads the exit code), the send waits for
// the agent-server to answer again and is then attempted once more, inside the
// caller's deadline: the CLI's daemon request allows resume_cmd's budget plus a
// minute (apiclient resumeAwareFloor). Each attempt is a whole send: it
// resolves the session again by its id, re-runs every liveness and teardown
// check, and refuses a row parked at a usage limit while it waited. Any attempt
// that reached a connection ends the hold with that attempt's own verdict, so a
// send that may have arrived is never sent twice.
//
// The hold lives exactly as long as its caller. Only a caller whose going away
// af can see is held (its request context ends when the client disconnects);
// the moment it ends, the hold sends nothing, and the attempt checks it again
// under the runtime lock immediately before transport
// (SendPromptWithEvidenceCtx). A held prompt can therefore
// never arrive after the caller gave up and perhaps sent it again. A
// disconnect after the attempt began is the attempt's own verdict, as for any
// send. Internal callers (task runs, mail nudges) are never held: they retry
// a send that provably sent nothing on their own schedule.
var (
	// refusedSendHold covers a resume_cmd wake and reconnect: about 80s in
	// #8669's report. A held attempt never runs resume_cmd itself (a paused
	// row keeps holding), so the hold plus one send's transport budget stays
	// under the client's floor.
	refusedSendHold = 5 * time.Minute
	refusedSendPoll = 2 * time.Second
)

// errHeldNotYet is the held attempt's guard deferring to the next poll: the
// row is paused or mid-transition, and waking it here could run resume_cmd
// past the caller's deadline.
var errHeldNotYet = errors.New("the held send's session is pausing or paused")

// errSendWithdrawn marks a held attempt withdrawn before transport because its
// caller left or its hold ended: nothing was sent. Only the held guard and
// sendPromptAttempt's transport-boundary check set it, and the hold trusts
// nothing else, never a context error's identity, which a transport timeout
// shares.
var errSendWithdrawn = errors.New("the send was withdrawn before transport")

// refusedSendError is a send refused at the dial: nothing was sent. It names
// the session it reached, so a held send lands there or nowhere.
type refusedSendError struct {
	title, id string
	err       error
}

func (e *refusedSendError) Error() string {
	return fmt.Sprintf("target session %q refused the connection, so nothing was sent; %s: %v", e.title, notDeliveredMarker, e.err)
}
func (e *refusedSendError) Unwrap() error { return e.err }

// sendPromptHeld is sendPromptGuarded for a caller whose request ends with
// ctx: a send refused at the dial is held for the reconnect while ctx lives. A
// context that can never end (net/rpc carries none) is not held.
func (m *Manager) sendPromptHeld(ctx context.Context, req SendPromptRequest, guard func(*session.Instance, string) error) (session.PromptDeliveryStatus, error) {
	status, err := m.sendPromptGuarded(req, guard)
	var refused *refusedSendError
	if req.TaskOrigin || ctx.Done() == nil || !errors.As(err, &refused) {
		return status, err
	}
	return m.holdRefusedSend(ctx, req, guard, refused)
}

// holdRefusedSend waits for the refused send's agent-server to answer, then
// sends again, until refusedSendHold passes, the caller goes away, or the
// daemon stops admitting work.
func (m *Manager) holdRefusedSend(ctx context.Context, req SendPromptRequest, guard func(*session.Instance, string) error, refused *refusedSendError) (session.PromptDeliveryStatus, error) {
	m.info().Printf("prompt to %q: nothing was sent; holding it up to %s for its host to reconnect (#8669)", refused.title, refusedSendHold)
	if refused.id != "" {
		req.ID = refused.id
	}
	// The deadline rides the caller's context, so the guard's check under the
	// op lock enforces it too: an attempt that waited for the lock past the
	// hold sends nothing.
	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, refusedSendHold)
	defer cancel()
	held := func(inst *session.Instance, repoID string) error {
		switch {
		case ctx.Err() != nil:
			// The caller is gone or the hold is over: send nothing.
			return fmt.Errorf("%w: %w", errSendWithdrawn, ctx.Err())
		case inst.IsPaused() || inst.PauseTransitioning():
			return errHeldNotYet
		case inst.GetLiveness() == session.LiveLimitReached:
			return fmt.Errorf("target session %q reached a usage limit while the prompt waited for its host", inst.Title)
		case guard != nil:
			return guard(inst, repoID)
		}
		return nil
	}
	reason := ""
	tick := time.NewTicker(refusedSendPoll)
	defer tick.Stop()
hold:
	for {
		select {
		case <-ctx.Done():
			break hold
		case <-tick.C:
		}
		if m.lifecycle != nil && m.lifecycle.mutationAdmissionError() != nil {
			reason = "the daemon is stopping"
			break hold
		}
		if !m.heldSendTargetAnswers(req) {
			continue
		}
		status, err := m.sendPromptAttempt(ctx, req, held)
		switch {
		case errors.Is(err, errHeldNotYet), errors.As(err, new(*refusedSendError)):
			continue
		case errors.Is(err, errSendWithdrawn):
			// Withdrawn by the guard or at the transport boundary. A transport
			// timeout can match the same deadline, but it never carries this
			// mark: it keeps its own, unproven verdict.
			break hold
		}
		return status, err
	}
	switch {
	case reason != "":
	case caller.Err() != nil:
		reason = "the caller stopped waiting"
	default:
		reason = fmt.Sprintf("its host did not reconnect within %s", refusedSendHold)
	}
	return session.PromptNotDelivered, notAttempted(fmt.Errorf(
		"target session %q: %s; %s, nothing was sent, so sending it again is safe", refused.title, reason, notDeliveredMarker))
}

// heldSendTargetAnswers reports whether a held send should be attempted now:
// its agent-server answers, or the send itself refuses the row for what it is.
func (m *Manager) heldSendTargetAnswers(req SendPromptRequest) bool {
	inst, _, _, _, _, err := m.resolveActionSession(req.ID, req.Title, req.RepoID)
	if err != nil || inst == nil {
		return true
	}
	if inst.IsPaused() || inst.PauseTransitioning() {
		return false // the wake owns the row
	}
	switch aliveWithin(inst.AgentServer(), unreachableSendProbeTimeout) {
	case probeAlive, probeAnsweredDead:
		return true
	}
	return false
}
