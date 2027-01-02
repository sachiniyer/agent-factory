package session

import (
	"errors"
	"strings"
	"time"
	"unicode"
)

// AttentionOriginDialogHold marks a request the daemon raised for a launch
// dialog the trust gate holds (#7635).
const AttentionOriginDialogHold = "dialog-hold"

// AttentionOriginAskPrefix marks a request an open `af ask` question raised
// (#8448): Origin is this prefix plus the question id. Such a request stands
// for "a question is waiting for you", which stays true while the agent keeps
// working — the whole point of a non-blocking question — so the agent
// resuming work never clears it; its answer does (or the user dismissing it,
// or replying in the pane).
const AttentionOriginAskPrefix = "ask:"

// AttentionOriginTaskMail marks a request the mail pump raised because task
// mail sat unhandled past its window (daemon/mail_pump.go). Like a question,
// it stands for something still waiting — unread mail — which the agent
// resuming unrelated work does not settle; handling the mail does (or the
// user dismissing it).
const AttentionOriginTaskMail = "task-mail"

// QuestionID is the id of the open `af ask` question that raised this
// request, or "" when the agent or another daemon path raised it. Origin is a
// fact the daemon records, so a request an agent raised for itself can never
// read as a question.
func (a *Attention) QuestionID() string {
	if a == nil {
		return ""
	}
	id, ok := strings.CutPrefix(a.Origin, AttentionOriginAskPrefix)
	if !ok {
		return ""
	}
	return id
}

// clearedByWork reports whether the agent's own evidence of work may clear a.
func clearedByWork(a *Attention) bool {
	return !strings.HasPrefix(a.Origin, AttentionOriginAskPrefix) && a.Origin != AttentionOriginTaskMail &&
		a.Origin != AttentionOriginSwapUndelivered
}

// ErrAttentionNotLive rejects an attention request on a session whose agent is
// not running or waiting: Lost, Dead, Archived, or stopped at a usage limit.
var ErrAttentionNotLive = errors.New("attention applies only to a live agent")

// MaxAttentionReasonLen bounds the reason an agent attaches to an attention
// request. The reason is shown in a row tooltip, not a document.
const MaxAttentionReasonLen = 500

// attentionAnswerIdle is how long the agent must stay idle before a Running
// edge counts as the user's answer. A shorter still spell is the agent pausing
// inside its own turn — one quiet poll between `attention --self` and its
// closing message — and the output after it is not new work.
const attentionAnswerIdle = 10 * time.Second

// Attention is an agent's explicit request for the user, set with
// `af sessions attention --self`. It clears when the user submits a line in
// the agent pane, sends a prompt of their own, presses ! on the row in the
// TUI, dismisses it in the web UI, when the agent withdraws it with --clear,
// or when the agent starts work again after it was idle for
// attentionAnswerIdle. A prompt from automation (another session, a task, a
// mail nudge) is not the user: it clears nothing, and the work it starts does
// not count either (NoteAutomatedPrompt).
type Attention struct {
	Reason string    `json:"reason,omitempty"`
	SetAt  time.Time `json:"set_at"`
	// Origin says who raised the request when it was not the agent: the daemon
	// path that owns it, and so the only one that may clear or replace it
	// without the user. Empty for the agent's own request, and for every
	// request written before the field existed. It is a fact recorded when the
	// request is raised; nothing infers it from Reason, and no request that
	// arrives over the control or sandbox API can set it.
	Origin string `json:"origin,omitempty"`
	// SeenIdle records that the agent went idle after it asked, and IdleSince
	// when. The agent asks while it is still running, so only a Running edge
	// after a long enough idle spell is the user's answer starting new work. A
	// record without IdleSince predates it and counts as long enough.
	SeenIdle  bool      `json:"seen_idle,omitempty"`
	IdleSince time.Time `json:"idle_since,omitzero"`
	// setEpoch is the state epoch the request was raised at. A status observation
	// decided at an earlier epoch predates the request and cannot answer it. Not
	// persisted: a request reloaded after a restart has no observation in flight.
	setEpoch uint64
}

func cloneAttention(a *Attention) *Attention {
	if a == nil {
		return nil
	}
	c := *a
	return &c
}

// NormalizeAttentionReason trims the reason, strips any control characters
// (newlines, ANSI escapes, tabs, ...) so a reason an agent sets cannot corrupt
// the single-line TUI sidebar row it is embedded in or inject terminal escapes,
// and caps its length in runes. Mirrors the discipline session titles and the
// other row-embedded diagnostics already apply (#2640, sanitizeRowDiagnostic).
func NormalizeAttentionReason(reason string) string {
	reason = strings.TrimSpace(reason)
	if strings.IndexFunc(reason, unicode.IsControl) >= 0 {
		reason = sanitizeRowDiagnostic(reason, "")
	}
	if r := []rune(reason); len(r) > MaxAttentionReasonLen {
		reason = string(r[:MaxAttentionReasonLen])
	}
	return reason
}

// Attention returns a copy of the session's attention request, or nil.
func (i *Instance) Attention() *Attention {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return cloneAttention(i.attention)
}

// ReconcileAttention mirrors the daemon's attention request onto an existing
// client projection. It is its own axis like the archive warning (#5461): the
// request can appear or clear while liveness stays Ready/Running, so a
// snapshot poll must mirror both transitions explicitly rather than waiting
// for a rebuild. It is deliberately not epoch-bound — a client's local
// lifecycle epoch is unrelated to the daemon epoch the request was raised at,
// the same split ReconcileAgentModelChange draws. Returns whether the stored
// request changed.
func (i *Instance) ReconcileAttention(a *Attention) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if sameAttention(i.attention, a) {
		return false
	}
	i.attention = cloneAttention(a)
	return true
}

// sameAttention compares two requests on the projected fields — the
// bookkeeping SeenIdle/IdleSince included, so a daemon-side advance of the
// idle record mirrors without a redraw when nothing visible moved.
func sameAttention(a, b *Attention) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Reason == b.Reason &&
		a.Origin == b.Origin &&
		a.SetAt.Equal(b.SetAt) &&
		a.SeenIdle == b.SeenIdle &&
		a.IdleSince.Equal(b.IdleSince)
}

// HasAttention reports whether the agent asked for the user.
func (i *Instance) HasAttention() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.attention != nil
}

// AttentionUndo is what a caller whose persist failed hands to
// RestoreAttention: the replaced value and the state epoch just after the change.
type AttentionUndo struct {
	previous *Attention
	epoch    uint64
}

// SetAttention records an attention request and returns how to undo it, for a
// caller whose persist fails. It checks liveness and the kill tombstone under
// the same lock that liveness changes take, so a transition either lands first
// and is refused here, or lands after and clears the request.
func (i *Instance) SetAttention(reason string, now time.Time) (AttentionUndo, error) {
	return i.setAttention(reason, "", now)
}

// SetOwnedAttention is SetAttention for a request a daemon path raises by
// itself and owns: origin is recorded on the request, so that path can find
// its own request again — after a restart included — without reading Reason.
func (i *Instance) SetOwnedAttention(reason, origin string, now time.Time) (AttentionUndo, error) {
	return i.setAttention(reason, origin, now)
}

func (i *Instance) setAttention(reason, origin string, now time.Time) (AttentionUndo, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if attentionStoppedLocked(i) {
		return AttentionUndo{}, ErrAttentionNotLive
	}
	previous := i.attention
	i.attention = &Attention{Reason: NormalizeAttentionReason(reason), SetAt: now.UTC(), Origin: origin}
	// A request set while the agent already waits at Ready counts the idle spell
	// it inherits: IdleSince zero reads as long enough, so the next Running edge
	// clears rather than surviving a full idle/run cycle as stale.
	if i.liveness == LiveReady {
		i.attention.SeenIdle = true
	}
	// A status decision captured before the request must not mark it seen idle
	// or clear it; the poll re-observes on its next tick.
	i.stateEpoch++
	i.attention.setEpoch = i.stateEpoch
	i.touchLocked()
	return AttentionUndo{previous: previous, epoch: i.stateEpoch}, nil
}

// ClearAttention removes the attention request. A non-zero setAt clears it
// only while it is still the request set at that time, so a client that saw an
// older request cannot erase a newer one. It returns the removed value and
// whether there was one to remove.
func (i *Instance) ClearAttention(setAt time.Time) (AttentionUndo, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	previous := i.attention
	if previous == nil || (!setAt.IsZero() && !previous.SetAt.Equal(setAt)) {
		return AttentionUndo{}, false
	}
	i.attention = nil
	i.touchLocked()
	return AttentionUndo{previous: previous, epoch: i.stateEpoch}, true
}

// RestoreAttention puts back the value that SetAttention or ClearAttention
// replaced, after the caller could not persist the change. When the state epoch
// moved since that change, a transition has already reconciled the current
// value, so the rollback leaves it as it is rather than replay a stale one.
func (i *Instance) RestoreAttention(u AttentionUndo) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.stateEpoch != u.epoch {
		return
	}
	i.attention = cloneAttention(u.previous)
	i.dropAttentionIfStoppedLocked()
	i.touchLocked()
}

// noteAttentionLivenessLocked advances an attention request across a liveness
// change. Caller holds i.mu for writing.
func (i *Instance) noteAttentionLivenessLocked() {
	if i.attention == nil {
		return
	}
	before := *i.attention
	defer func() {
		if i.attention == nil || *i.attention != before {
			i.attentionUnpersisted = true
		}
	}()
	switch i.liveness {
	case LiveReady:
		if !i.attention.SeenIdle {
			i.attention.SeenIdle = true
			i.attention.IdleSince = instanceNow().UTC()
		}
	case LiveRunning:
		if clearedByWork(i.attention) && i.attentionAnsweredByWorkLocked() {
			i.attention = nil
		}
	case LivenessUnset:
	default:
		i.attention = nil
	}
}

// AttentionUnpersisted reports that a liveness change advanced or cleared the
// attention request and no whole-row write has carried it yet. The status poll
// writes such a change even when the flip itself would not be written (#6976):
// the request is not re-derived from the pane after a restart.
func (i *Instance) AttentionUnpersisted() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.attentionUnpersisted
}

// MarkAttentionPersisted records that a whole-row write carrying written has
// landed. It clears the flag only when written is the request now held, so a
// change that landed after the written snapshot is written on the next tick.
func (i *Instance) MarkAttentionPersisted(written *Attention) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if (written == nil && i.attention == nil) || (written != nil && i.attention != nil && *written == *i.attention) {
		i.attentionUnpersisted = false
	}
}

// attentionAnsweredByWorkLocked applies the rule for work seen after the agent
// asked: the request counts as answered only when the agent went idle first and
// stayed idle for attentionAnswerIdle. A shorter still spell is the agent
// pausing inside its own turn, so it only resets the idle record. It reports
// whether the request is answered; the caller clears it. Caller holds i.mu for
// writing and has checked i.attention is set.
func (i *Instance) attentionAnsweredByWorkLocked() bool {
	if !i.attention.SeenIdle {
		return false
	}
	since := i.attention.IdleSince
	if since.IsZero() || instanceNow().Sub(since) >= attentionAnswerIdle {
		return true
	}
	i.attention.SeenIdle = false
	i.attention.IdleSince = time.Time{}
	return false
}

// AttentionAnsweredByWork reports the agent's own evidence of work (it shows its
// in-turn indicator, not merely a repainted pane) against the open request, and
// returns the SetAt of the request that work answers, for a keyed clear. It does
// not clear: the caller persists and publishes the clear like any other.
// epoch is the state epoch the observation was decided at: a request raised
// after that cannot be answered by work the poll saw before it existed.
func (i *Instance) AttentionAnsweredByWork(epoch uint64) (time.Time, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.attention == nil || epoch < i.attention.setEpoch || !clearedByWork(i.attention) {
		return time.Time{}, false
	}
	if i.attentionAnsweredByWorkLocked() {
		return i.attention.SetAt, true
	}
	i.touchLocked()
	return time.Time{}, false
}

// NoteAutomatedPrompt records that a prompt from automation — another
// session's send-prompt, a task delivery, or a mail nudge the daemon types — is
// about to reach the agent while the request set at setAt is open (#8926). The
// work that prompt starts is not the user's answer, so the idle spell the
// request waited out is spent: SeenIdle and IdleSince reset, and only work
// after the agent next goes idle long enough counts again. Only a Ready edge
// re-arms the spell, so if no automated turn follows (a proven miss, a turn
// the poll never saw), the user's first turn of work re-arms it and only
// their second answers. The record is the persisted idle bookkeeping itself,
// so it survives a daemon restart. A request that is no longer the one set at
// setAt is left alone.
func (i *Instance) NoteAutomatedPrompt(setAt time.Time) {
	i.mu.Lock()
	defer i.mu.Unlock()
	a := i.attention
	if a == nil || !a.SetAt.Equal(setAt) || (!a.SeenIdle && a.IdleSince.IsZero()) {
		return
	}
	a.SeenIdle = false
	a.IdleSince = time.Time{}
	i.attentionUnpersisted = true
	i.touchLocked()
}

// dropAttentionIfStoppedLocked removes a request on a session that is not
// live. Paths that set liveness without noteStateChangeLocked call it, so no
// path reaches Lost, Dead, Archived or LimitReached with a request still set.
// Caller holds i.mu for writing, or owns i before it is shared.
func (i *Instance) dropAttentionIfStoppedLocked() {
	if attentionStoppedLocked(i) {
		i.attention = nil
		i.dialogHoldFlagged = "" // the pane it named is gone with the runtime
	}
}

// SettleAttentionAfterReattach is the other half of the sandbox loader leaving a
// request on its provisional Lost row: once the reattach attempt is over, a row
// that is still not live has no agent to answer, so the request goes with it.
// A reattached row is live and keeps it.
func (i *Instance) SettleAttentionAfterReattach() {
	i.mu.Lock()
	defer i.mu.Unlock()
	if (i.attention != nil || i.dialogHoldFlagged != "") && attentionStoppedLocked(i) {
		i.attention = nil
		i.dialogHoldFlagged = ""
		i.touchLocked()
	}
}

// attentionStoppedLocked reports whether no agent can answer a request: the
// session is not live, or a kill has committed. Caller holds i.mu.
func attentionStoppedLocked(i *Instance) bool {
	if i.userKilled {
		return true
	}
	switch i.liveness {
	case LiveArchived, LiveLost, LiveDead, LiveLimitReached:
		return true
	}
	return false
}
