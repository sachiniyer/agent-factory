package daemon

import (
	"errors"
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
)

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
// the send's own attempt instant; zero means nothing reached the transport.
func (m *Manager) wakeAfterUnprovenSend(repoID string, instance *session.Instance, status session.PromptDeliveryStatus, sendErr error, c *task.SendConfirmation, attemptedAt time.Time, dispatchID string) {
	if attemptedAt.IsZero() || !unprovenSendStatus(status) || !isRemoteWorkspace(instance) {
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
		m.armUnreachableSend(repoID, instance, watch, attemptedAt, sendErr == nil, dispatchID)
		m.info().Printf("prompt to %q: delivery is unproven and its agent-server does not answer; trying to wake its host now (#8417)", instance.Title)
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
	if prev := m.unreachableSends[key]; prev != nil && prev.attemptedAt.After(attemptedAt) {
		return // a newer send already owns the record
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

// unreachableSendPending reports whether the session has an unproven send
// waiting for its host's frames. The attached-session backstop admits it like a
// task send's re-verification, or an attach would starve it of frames.
func (m *Manager) unreachableSendPending(key string) bool {
	m.pausedMu.Lock()
	defer m.pausedMu.Unlock()
	return m.unreachableSends[key] != nil
}

// rearmUnreachableSendFromRecord rebuilds the in-memory settlement watch from
// the durable record after a daemon restart dropped the live arm (#8417). The
// unreachableSends map is memory-only — like the sibling
// rearmUnverifiedSendWatches and the lazy notePendingSwapNoticeEvidence — so a
// restart between the failed probe and the host's reconnect silently destroyed
// the settlement. The recording (lastPromptAttemptAt +
// lastPromptDeliveryStatus) survives the restart in instances.json, and this
// rebuilds a conservative entry from it: attemptedAt is the durable attempt
// instant, armedAt is that same attempt instant (only a capture taken after the
// send can be its evidence, and the watch is already bound to it — stamping now
// would fence out the very first reconnected frame, since this lazy rebuild runs
// inside that frame's poll, after its capture instant), answered is false
// (whether the send's own RPC returned without a transport error is not
// durable, so the rebuilt entry recovers the delivered promotion and the
// unproven note and only forgoes the staged-draft not-delivered read), and
// dispatchID is empty (the opened dispatch is not durably tied to the attempt).
// A record that already carries a settlement note is not re-armed:
// NoteRecordedPromptUnproven leaves the verdict unproven while attaching its
// note, so without this guard a settled send would re-arm on every poll and
// re-run its evidence window indefinitely. The CAS already in place
// (recordedAt.Equal(entry.attemptedAt)) keeps a newer send from being settled
// by the rebuilt entry. Caller holds pausedMu.
func (m *Manager) rearmUnreachableSendFromRecord(repoID, key string, instance *session.Instance, agent string, recordedAt time.Time, recorded session.PromptDeliveryStatus, note string) {
	if recordedAt.IsZero() || !unprovenSendStatus(recorded) || note != "" || !isRemoteWorkspace(instance) {
		return
	}
	if m.unreachableSends == nil {
		m.unreachableSends = map[string]*unreachableSend{}
	}
	m.unreachableSends[key] = &unreachableSend{
		repoID:      repoID,
		attemptedAt: recordedAt,
		armedAt:     recordedAt,
		agent:       agent,
		watch:       task.NewTurnWatch(agent, recordedAt),
		answered:    false,
		dispatchID:  "",
	}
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
// changed, so the poll checkpoints it. It re-arms lazily from the durable record
// — like notePendingSwapNoticeEvidence — so a daemon restart during the outage
// does not lose the settlement: the recording (lastPromptAttemptAt +
// lastPromptDeliveryStatus) survives the restart, and the first post-restart
// reconnected frame rebuilds the in-memory watch from it. A record that already
// carries a settlement note is left alone: the unproven verdict attaches its
// note without changing the status, so without this guard a settled send would
// re-arm on every poll and re-run its evidence window indefinitely (#8417).
func (m *Manager) noteUnreachableSendEvidence(repoID, key string, instance *session.Instance, obs session.Observation, capturedAt time.Time) bool {
	if !obs.Captured {
		return false
	}
	// Both reads take i.mu, so they come BEFORE pausedMu, never nested in it.
	agent := instance.ResolvedAgent()
	recordedAt, recorded := instance.LastPromptDelivery()
	note := instance.LastPromptDeliveryNote()
	m.pausedMu.Lock()
	entry := m.unreachableSends[key]
	if entry == nil {
		m.rearmUnreachableSendFromRecord(repoID, key, instance, agent, recordedAt, recorded, note)
		entry = m.unreachableSends[key]
		if entry == nil {
			m.pausedMu.Unlock()
			return false
		}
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
	verdict := entry.observe(agent, obs, capturedAt)
	attemptedAt, answered := entry.attemptedAt, entry.answered
	repoID, dispatchID := entry.repoID, entry.dispatchID
	m.pausedMu.Unlock()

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
	return false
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
