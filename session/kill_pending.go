package session

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
)

// A committed kill that has not finished (#8381). The tombstone keeps the row,
// and the daemon retries the teardown behind it, so until the record goes the
// session is neither the Ready nor the Lost its liveness still says. This is
// the row's own account of that: when the kill was recorded, how the retries
// are going, and, once they look hopeless, the way out.

// KillPendingState says how a pending kill is going.
type KillPendingState string

const (
	// KillPendingRecorded — no teardown attempt has failed yet.
	KillPendingRecorded KillPendingState = "recorded"
	// KillPendingRetrying — at least one attempt failed; the cause may heal.
	KillPendingRetrying KillPendingState = "retrying"
	// KillPendingFailing — enough consecutive attempts failed that the cause
	// looks persistent. The daemon still retries, at its settled cadence.
	KillPendingFailing KillPendingState = "failing"
	// KillPendingStopped — the last refusal cannot heal by retrying, so the
	// daemon no longer does (#8265). kill_needs_operator has the detail.
	KillPendingStopped KillPendingState = "stopped"
)

// KillPendingData is the pending kill as the row carries it. It is present
// exactly while the row is kill-tombstoned, and it is persisted with the
// tombstone so a daemon restart neither loses the age nor restarts the count.
type KillPendingData struct {
	// Since is when the kill was first recorded. Zero on a tombstone written
	// before this field existed: the age is unknown, so none is claimed.
	Since time.Time        `json:"since,omitzero"`
	State KillPendingState `json:"state"`
	// Failures counts consecutive failed teardown attempts.
	Failures int `json:"failures"`
	// LastCause is the last attempt's failure: one line, bounded, with the
	// operator's ssh command and any access token taken out.
	LastCause string `json:"last_cause,omitempty"`
	// Remedy is what the operator can do. It is set only for a failing or
	// stopped kill, and only when af would accept the command it names.
	Remedy string `json:"remedy,omitempty"`
}

// Persistent reports a kill that retrying is not expected to finish.
func (k *KillPendingData) Persistent() bool {
	return k != nil && (k.State == KillPendingFailing || k.State == KillPendingStopped)
}

// Summary is the one-line account the TUI's rows and panes share. The web
// mirrors it from the same fields (killPendingSummary in web/src/status.ts).
func (k *KillPendingData) Summary(now time.Time) string {
	if k == nil {
		return ""
	}
	age := ""
	if !k.Since.IsZero() {
		age = CompactAge(now.Sub(k.Since))
	}
	if k.Failures <= 0 {
		if age == "" {
			return "kill pending"
		}
		return "kill pending for " + age
	}
	lead := "kill retrying"
	switch k.State {
	case KillPendingFailing:
		lead = "kill keeps failing"
	case KillPendingStopped:
		lead = "kill stopped"
	}
	noun := "attempts"
	if k.Failures == 1 {
		noun = "attempt"
	}
	summary := fmt.Sprintf("%s · %d failed %s", lead, k.Failures, noun)
	if age != "" {
		summary += " in " + age
	}
	return summary
}

// CompactAge renders an age for a session row in its largest whole unit.
func CompactAge(age time.Duration) string {
	switch {
	case age < time.Minute:
		return "<1m"
	case age < time.Hour:
		return fmt.Sprintf("%dm", int(age/time.Minute))
	case age < 24*time.Hour:
		return fmt.Sprintf("%dh", int(age/time.Hour))
	default:
		return fmt.Sprintf("%dd", int(age/(24*time.Hour)))
	}
}

// NewKillPendingData is the pending state a tombstone starts with.
func NewKillPendingData(at time.Time) *KillPendingData {
	return &KillPendingData{Since: at, State: KillPendingRecorded}
}

func cloneKillPending(k *KillPendingData) *KillPendingData {
	if k == nil {
		return nil
	}
	clone := *k
	return &clone
}

// killPendingFromData loads the stored state for a tombstoned row. A tombstone
// from before the field existed gets one with no age, so every tombstoned row
// carries the object whichever version wrote it.
func killPendingFromData(data InstanceData) *KillPendingData {
	if !data.UserKilled {
		return nil
	}
	if data.KillPending == nil {
		return &KillPendingData{State: KillPendingRecorded}
	}
	return cloneKillPending(data.KillPending)
}

// killPendingDataLocked projects the state; callers hold i.mu.
func (i *Instance) killPendingDataLocked() *KillPendingData {
	if !i.userKilled {
		return nil
	}
	if i.killPending == nil {
		return &KillPendingData{State: KillPendingRecorded}
	}
	return cloneKillPending(i.killPending)
}

// KillPendingSnapshot returns a detached copy of the pending kill, nil when the
// session is not tombstoned.
func (i *Instance) KillPendingSnapshot() *KillPendingData {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.killPendingDataLocked()
}

// StampKillPending records when a kill was committed. The first commit wins: a
// second kill of the same row is another attempt at the same one.
func (i *Instance) StampKillPending(at time.Time) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.killPending == nil {
		i.killPending = NewKillPendingData(at)
		i.touchLocked()
	}
}

// NoteKillFailure books one failed teardown attempt on a tombstoned row and
// returns the resulting state, nil when the row is not tombstoned. For a
// persistent failure it also settles the way out, from the verdict
// `--forget-record` itself would reach. Callers hold the session's kill claim,
// which is what keeps that verdict true and keeps two attempts from racing here.
func (i *Instance) NoteKillFailure(err error) *KillPendingData {
	next := i.KillPendingSnapshot()
	if next == nil || err == nil {
		return next
	}
	next.Failures++
	next.LastCause = i.killPendingCause(err)
	next.Remedy = ""
	switch {
	case KillCleanupNeedsOperator(err):
		next.State = KillPendingStopped
	case next.Failures >= cleanupRetryEscalationThreshold:
		next.State = KillPendingFailing
	default:
		next.State = KillPendingRetrying
	}
	if next.Persistent() {
		if verdict, _, _ := i.ForgetKillVerdict(); verdict == ForgetKillEligible {
			next.Remedy = KillForgetRemedy(i.ToInstanceData())
		}
	}
	i.ReconcileKillPending(next)
	return next
}

// killPendingCause renders a teardown error for the row. An off-box teardown
// quotes the ssh command it ran, which is operator-private (it may name jump
// hosts or carry a password), so the row says only that it was one.
func (i *Instance) killPendingCause(err error) string {
	text := err.Error()
	if p := i.sandboxProvisioner(); p != nil && strings.TrimSpace(p.sshCmd) != "" {
		text = strings.ReplaceAll(text, strconv.Quote(p.sshCmd), "ssh")
		text = strings.ReplaceAll(text, p.sshCmd, "ssh")
	}
	return agentproto.RedactAccessTokenText(sanitizeRowDiagnostic(text, "the teardown failed without a printable error"))
}

// ReconcileKillPending mirrors the daemon's state into an already-open TUI row.
func (i *Instance) ReconcileKillPending(k *KillPendingData) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if killPendingEqual(i.killPending, k) {
		return false
	}
	i.killPending = cloneKillPending(k)
	i.touchLocked()
	return true
}

func killPendingEqual(a, b *KillPendingData) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Since.Equal(b.Since) && a.State == b.State && a.Failures == b.Failures &&
		a.LastCause == b.LastCause && a.Remedy == b.Remedy
}

// KillForgetRemedy names the way out of a kill that cannot finish, for a row
// whose ForgetKillVerdict is eligible. Off-box, only the operator can know the
// sandbox is gone, so the text asks them to confirm that first. The row's own
// project scopes every command: a title is unique only within one.
func KillForgetRemedy(data InstanceData) string {
	scoped := []string{"sessions", "kill"}
	if data.Worktree.RepoPath != "" {
		scoped = append(scoped, "--repo", data.Worktree.RepoPath)
	}
	kill := shellsuggest.PositionalCommand("af", scoped, data.Title)
	forget := shellsuggest.PositionalCommand("af", append(append([]string{}, scoped...), "--forget-record"), data.Title)
	if offBoxForgettable(data.BackendType) {
		return fmt.Sprintf("once you have confirmed its sandbox is gone, run `%s` to drop af's record", forget)
	}
	return fmt.Sprintf("inspect the path and resolve the refusal, then retry once with `%s`; to leave the workspace in place and drop only af's record, run `%s`", kill, forget)
}
