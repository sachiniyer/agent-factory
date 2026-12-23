package session

import (
	"time"

	"github.com/sachiniyer/agent-factory/agentproto"
)

// UnreachableData is the additive projection of a live probe outage (#5571
// W1.3): the daemon's remote observation stopped being answered at Since, and
// Error is the last transport failure, redacted and bounded at store time so it
// can ride API payloads, TUI detail lines, and refusal text alike.
//
// It is deliberately an OBSERVATION FLAG, not a liveness: an unanswered probe
// is not evidence about the agent, so the debounce preserves last-known
// liveness underneath (a Ready row stays Ready, a Lost row stays Lost) while
// the flag says the current answer cannot be re-confirmed. Lost+unreachable is
// therefore the honest pair — "marked Lost, and the mark cannot be re-checked
// right now" — rather than a contradiction.
type UnreachableData struct {
	Since time.Time `json:"since"`
	Error string    `json:"error"`
}

// valid mirrors the durable-state convention: a flag with no observed outage
// start or no recorded cause is not a flag at all.
func (u *UnreachableData) valid() bool {
	return u != nil && !u.Since.IsZero() && u.Error != ""
}

func unreachableSinceFromData(u *UnreachableData) time.Time {
	if !u.valid() {
		return time.Time{}
	}
	return u.Since
}

func unreachableErrFromData(u *UnreachableData) string {
	if !u.valid() {
		return ""
	}
	return u.Error
}

// SetUnreachable records an unanswered remote probe. The since-time anchors
// the FIRST failure of the episode — later failures refresh the error text but
// never move it, so the projected age always measures the whole outage rather
// than the last tick of it. The error text crosses every client boundary the
// daemon owns (instances.json-adjacent snapshots, TUI rows, web rails, refusal
// prose), so it is collapsed, bounded, and passed through the token-field
// backstop before it is stored — a remote-client error can embed a URL, and an
// access_token query parameter must never reach a projection (#5571 review).
func (i *Instance) SetUnreachable(err error) {
	if err == nil {
		return
	}
	clean := agentproto.RedactAccessTokenText(sanitizeLostRestoreError(err.Error()))
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.unreachableErr == clean && !i.unreachableSince.IsZero() {
		return
	}
	if i.unreachableSince.IsZero() {
		i.unreachableSince = time.Now()
	}
	i.unreachableErr = clean
	i.touchLocked()
}

// ClearUnreachable retires the flag on transport evidence that is not the
// observation-generation-gated answered probe: an attach streaming the pane,
// a lifecycle op replacing the runtime, a tombstone, an archived row — every
// unprobed tick breaks the run for the flag exactly as it does for the
// debounce's failure count.
func (i *Instance) ClearUnreachable() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.unreachableSince.IsZero() {
		return false
	}
	i.unreachableSince = time.Time{}
	i.unreachableErr = ""
	i.touchLocked()
	return true
}

// ClearUnreachableAtObservation retires the flag only while the answered probe
// still names the current runtime — the same generation gate
// ClearLostRestoreWaitAtObservation uses, so a stale predecessor answer cannot
// un-mark an outage observed against a replacement.
func (i *Instance) ClearUnreachableAtObservation(generation AgentObservationGeneration) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if generation.value == 0 || i.agentObservationGeneration.Load() != generation.value {
		return false
	}
	if i.hostWakeFailure != "" {
		i.setHostWakeFailureLocked("") // the host answered (#8339)
	}
	i.endConfirmedOutageLocked()
	if i.unreachableSince.IsZero() {
		return false
	}
	i.unreachableSince = time.Time{}
	i.unreachableErr = ""
	i.touchLocked()
	return true
}

// unreachableDataLocked projects the live flag; callers hold i.mu. The pair is
// atomic by construction — the object exists only while it carries both halves.
func (i *Instance) unreachableDataLocked() *UnreachableData {
	if i.unreachableSince.IsZero() || i.unreachableErr == "" {
		return nil
	}
	return &UnreachableData{Since: i.unreachableSince, Error: i.unreachableErr}
}

// UnreachableSnapshot returns a detached copy for row renderers, lifecycle
// gating, and refusal text.
func (i *Instance) UnreachableSnapshot() *UnreachableData {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.unreachableDataLocked()
}

// ReconcileUnreachable mirrors the daemon's flag into an already-open TUI
// projection row — the snapshot path that does not rebuild through
// FromInstanceData.
func (i *Instance) ReconcileUnreachable(u *UnreachableData) bool {
	since, errText := unreachableSinceFromData(u), unreachableErrFromData(u)
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.unreachableSince.Equal(since) && i.unreachableErr == errText {
		return false
	}
	i.unreachableSince = since
	i.unreachableErr = errText
	i.touchLocked()
	return true
}

// OutageNotice is one edge of a confirmed outage that the daemon owes the
// session's report_to a mail about (#8672): the confirmation, or the answer
// that ended it.
type OutageNotice struct {
	Ended bool
	// Since is the outage's first unanswered probe. It is zero on an ended
	// notice when the daemon restarted during the outage.
	Since       time.Time
	Error       string
	ConfirmedAt time.Time
}

// outageNoticeState is embedded in Instance; i.mu guards it.
type outageNoticeState struct {
	// unreachableConfirmedAt is persisted (InstanceData.UnreachableConfirmedAt):
	// it is what keeps a restarted daemon from mailing the same outage twice.
	unreachableConfirmedAt time.Time
	// outageNotice is the edge not yet mailed. In memory only: a crash before
	// the mail loses the confirmation's mark with it, so the outage is
	// confirmed, and mailed, again.
	outageNotice *OutageNotice
}

// ConfirmUnreachable records that an outage outlived the remote-loss debounce
// and its confirmation probe. Only the first confirmation of an outage owes a
// mail; later ones, and the ones after a daemon restart, find it marked.
//
// A mark older than the flag's Since was left by a plain ClearUnreachable,
// which is no answer, so report_to has had the start and is still owed the
// end. It moves to now, tying it to the current flag, and owes no second mail
// (#8672): a reader counts a confirmation only from its own outage onward.
func (i *Instance) ConfirmUnreachable() {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.unreachableSince.IsZero() {
		return
	}
	if c := i.unreachableConfirmedAt; !c.IsZero() {
		if c.Before(i.unreachableSince) {
			i.unreachableConfirmedAt = time.Now()
			i.touchLocked()
		}
		return
	}
	i.unreachableConfirmedAt = time.Now()
	i.outageNotice = &OutageNotice{Since: i.unreachableSince, Error: i.unreachableErr, ConfirmedAt: i.unreachableConfirmedAt}
	i.touchLocked()
}

// endConfirmedOutageLocked is an answered probe's half: a confirmed outage
// owes its end. One that ends before its confirmation was mailed owes
// nothing. Callers hold i.mu.
func (i *Instance) endConfirmedOutageLocked() {
	if i.unreachableConfirmedAt.IsZero() {
		return
	}
	if i.outageNotice != nil && !i.outageNotice.Ended {
		i.outageNotice = nil
	} else {
		i.outageNotice = &OutageNotice{Ended: true, Since: i.unreachableSince, ConfirmedAt: i.unreachableConfirmedAt}
	}
	i.unreachableConfirmedAt = time.Time{}
	i.touchLocked()
}

// AgentServerAtObservation returns the agent-server a liveness probe should ask,
// with the generation an answer from it settles: the attached-session path
// probes outside SnapshotAgent and still ends a confirmed outage (#8672).
func (i *Instance) AgentServerAtObservation() (AgentServer, AgentObservationGeneration) {
	t := i.agentObservationTarget()
	return t.server, t.runtime.generation
}

// TakeOutageNotice returns the edge the daemon has yet to mail, once.
func (i *Instance) TakeOutageNotice() *OutageNotice {
	i.mu.Lock()
	defer i.mu.Unlock()
	n := i.outageNotice
	i.outageNotice = nil
	return n
}
