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
// wake (#8339). And once the host came back nothing revisited the prompt, so a
// caller could not tell "it is in the pane" from "it was lost".
//
// Two things change, and nothing else:
//
//  1. The send itself asks. One bounded Alive probe runs as soon as the send
//     returns unproven; if the agent-server does not answer, the existing
//     external wake starts through wakeUnreachableHost — its admission,
//     backoff, concurrency cap and never-close/never-reprovision rules are the
//     only ones, because it is the only wake path. A row af paused itself is
//     never touched here: the send already woke it through ensureRemoteAwake.
//  2. The reconnect answers. The first captures the poll gets back after the
//     probe failed are fed through the send's own evidence watch (#6474,
//     #6590). A turn the agent began after the send promotes the recorded
//     verdict to delivered, as today. An agent that sits idle across a short,
//     observed window — every frame read, none showing its in-turn chrome, and
//     none changed since the last frame the sandbox served before the outage —
//     never began a turn for it, and the verdict is settled not-delivered with
//     a note telling the caller to send it again.
//
// The "unchanged" half is what keeps a network outage from reading as a lost
// prompt. A sandbox that kept running while only its link was down may have
// taken the prompt and finished the turn unseen; its pane then differs from the
// frame its agent-server last captured, and the first reconnected snapshot
// reports Updated. A host that was frozen, or a send that never reached it,
// leaves the pane byte-identical. A Baseline frame has lost that comparison, so
// it withholds the negative too.
//
// Nothing is redelivered: resending without proof that the first copy was lost
// risks a double prompt.

var (
	// unreachableSendProbeTimeout bounds the probe the send pays for. It runs in
	// the background, so it never delays the send's reply; the poll's tie-break
	// budget is enough to tell a host that answers from one that does not.
	unreachableSendProbeTimeout = remoteLostConfirmTimeout
	// unreachableSendSettleWindow and unreachableSendSettleFrames are how long,
	// and over how many captured frames, a reconnected agent must be seen idle
	// before its prompt is judged undelivered. Both must hold: the clocked
	// agents need two frames a tick apart to show a running turn at all, and a
	// fast poll must not burn the frames in a second. Vars so tests compress them.
	unreachableSendSettleWindow = 20 * time.Second
	unreachableSendSettleFrames = 3
)

// unreachableSendNote is the note a not-delivered settlement carries. It is a
// fixed sentence, never caller text, so every surface can show it as is.
const unreachableSendNote = "the prompt was not delivered: the session's host did not answer when it was sent, " +
	"and once it reconnected the agent never began a turn for it. Send the prompt again"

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
	// firstAt and frames measure the post-reconnect observation; withheld
	// latches once any of those frames showed a turn or a changed pane, either
	// of which may be the prompt's, so the negative is off the table.
	firstAt  time.Time
	frames   int
	withheld bool
}

// unprovenSendStatus reports whether a send's verdict leaves delivery open.
func unprovenSendStatus(status session.PromptDeliveryStatus) bool {
	return status == session.PromptSentUnverified || status == session.PromptCouldNotConfirm
}

// wakeAfterUnprovenSend is point 1: probe a remote whose send ended unproven,
// and wake it through the existing path if it does not answer. attemptedAt is
// the send's own attempt instant; zero means nothing reached the transport.
func (m *Manager) wakeAfterUnprovenSend(repoID string, instance *session.Instance, status session.PromptDeliveryStatus, sendErr error, c *task.SendConfirmation, attemptedAt time.Time) {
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
		m.armUnreachableSend(repoID, instance, c, attemptedAt)
		m.info().Printf("prompt to %q: delivery is unproven and its agent-server does not answer; trying to wake its host now (#8417)", instance.Title)
		m.wakeUnreachableHost(repoID, instance)
	}()
}

// armUnreachableSend records the send for settlement once its host is back. A
// newer send to the same session replaces it: the record names only the latest.
func (m *Manager) armUnreachableSend(repoID string, instance *session.Instance, c *task.SendConfirmation, attemptedAt time.Time) {
	agent := instance.ResolvedAgent()
	watch := c.ReverifyWatch()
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
	}
}

// unreachableSendVerdict is what one post-reconnect frame decided.
type unreachableSendVerdict int

const (
	unreachableSendPending unreachableSendVerdict = iota
	unreachableSendDelivered
	unreachableSendNotDelivered
	unreachableSendUndecidable
)

// noteUnreachableSendEvidence is point 2, fed by the same captures as the
// task-send re-verification. It reports whether the session's delivery record
// changed, so the poll checkpoints it.
func (m *Manager) noteUnreachableSendEvidence(key string, instance *session.Instance, obs session.Observation, capturedAt time.Time) bool {
	if !obs.Captured {
		return false
	}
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
	verdict := entry.observe(agent, obs, capturedAt)
	attemptedAt := entry.attemptedAt
	if verdict != unreachableSendPending {
		delete(m.unreachableSends, key)
	}
	m.pausedMu.Unlock()
	switch verdict {
	case unreachableSendDelivered:
		if instance.PromoteRecordedPromptDelivered(attemptedAt) {
			m.info().Printf("prompt to %q: its host reconnected and the agent's turn began after the send; delivered (#8417)", instance.Title)
			return true
		}
	case unreachableSendNotDelivered:
		if instance.SettleRecordedPromptNotDelivered(attemptedAt, unreachableSendNote) {
			m.warn().Printf("prompt to %q: its host reconnected and the agent never began a turn for it; recorded not delivered, and it was not resent (#8417)", instance.Title)
			return true
		}
	}
	return false
}

// observe folds one reconnected frame in. Caller holds pausedMu.
func (e *unreachableSend) observe(agent string, obs session.Observation, capturedAt time.Time) unreachableSendVerdict {
	if agent != e.agent {
		// A handoff swapped the agent while the host was away: its chrome is not
		// the send's to read, and an idle successor proves nothing about it.
		return unreachableSendUndecidable
	}
	if e.watch.Observe(obs.Content, capturedAt) {
		return unreachableSendDelivered
	}
	shown, known := task.TurnChromeShown(obs.Content, agent)
	if !known {
		return unreachableSendUndecidable // a signatureless agent's turns cannot be seen
	}
	if e.firstAt.IsZero() {
		e.firstAt = capturedAt
	}
	e.frames++
	if shown || obs.Updated || obs.Baseline {
		// A turn the watch cannot attribute to the send, or a pane that changed
		// while nobody watched: either may be this prompt's work, so the
		// negative is off the table. The watch keeps trying for the positive
		// until the re-verification window closes.
		e.withheld = true
	}
	elapsed := capturedAt.Sub(e.firstAt)
	switch {
	case e.withheld && elapsed >= sendReverifyWindow:
		return unreachableSendUndecidable
	case !e.withheld && e.frames >= unreachableSendSettleFrames && elapsed >= unreachableSendSettleWindow:
		return unreachableSendNotDelivered
	}
	return unreachableSendPending
}
