package task

import (
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/mail"
)

// Task delivery mode (owner request 2026-12-17, #8235).
//
// A targeted task has always delivered by typing its rendered prompt into the
// target session's composer and pressing Enter. Task.Deliver lets a task
// instead store the prompt in the target's af mailbox, from task:<id>, and
// leave the session to pull it with `af mail check`. The daemon's mail pump
// (daemon/mail_pump.go) types one fixed wake line when the recipient is idle
// with a provably empty composer; the prompt itself is never typed.

const (
	// DeliverPrompt types the rendered prompt into the target session. The
	// historical behavior and the default: empty on disk means this.
	DeliverPrompt = "prompt"
	// DeliverMail stores the rendered prompt as mail to the target session.
	// Requires a target session — a per-run session has no mailbox to wait in
	// before it exists, and its first prompt is the whole run.
	DeliverMail = "mail"
)

// DeliverValues lists the accepted modes, default first.
func DeliverValues() []string {
	return []string{DeliverPrompt, DeliverMail}
}

// CanonicalDeliver puts a stored or user-supplied mode into canonical form:
// empty and whitespace mean prompt, so a legacy row and an explicit "prompt"
// are the same policy.
func CanonicalDeliver(v string) string {
	trimmed := strings.ToLower(strings.TrimSpace(v))
	if trimmed == "" {
		return DeliverPrompt
	}
	return trimmed
}

// canonicalizeDeliver stores "" for prompt, so an untouched task's JSON is
// byte-identical to what it was before the field existed.
func (t *Task) canonicalizeDeliver() {
	if CanonicalDeliver(t.Deliver) == DeliverPrompt {
		t.Deliver = ""
		return
	}
	t.Deliver = CanonicalDeliver(t.Deliver)
}

// DeliveryMode reports the task's delivery mode: always DeliverPrompt or
// DeliverMail for a record that passed validation.
func (t Task) DeliveryMode() string {
	return CanonicalDeliver(t.Deliver)
}

// DeliversMail reports whether a run of this task stores mail instead of
// typing its prompt.
func (t Task) DeliversMail() bool {
	return t.DeliveryMode() == DeliverMail
}

// DeliverHint describes a mode's consequence beside UI pickers.
func DeliverHint(value string) string {
	if CanonicalDeliver(value) == DeliverMail {
		return "stores the prompt as af mail; the session is told to run af mail check once it is idle"
	}
	return "types the prompt into the target session"
}

// validateDeliver is ValidateTrigger's delivery-mode rule.
func (t Task) validateDeliver() error {
	switch t.DeliveryMode() {
	case DeliverPrompt:
		return nil
	case DeliverMail:
	default:
		return fmt.Errorf("task %s has an unknown deliver mode %q; use one of %s", t.ID, t.Deliver, strings.Join(DeliverValues(), ", "))
	}
	target := CanonicalTargetSession(t.TargetSession)
	if target == "" {
		return fmt.Errorf("task %s sets deliver=mail without a target session; mail needs a session to wait in — add --target-session <title>, or use --deliver prompt for a session per run", t.ID)
	}
	if err := ValidateMailTarget(target); err != nil {
		return fmt.Errorf("task %s sets deliver=mail, but %w", t.ID, err)
	}
	// The body cap is enforced again at every run (a watch line adds to the
	// prompt); refusing a template that can never fit is the cheap half.
	if len(t.Prompt) > mail.MaxBodyBytes {
		return fmt.Errorf("task %s sets deliver=mail, but its prompt is %d bytes and af mail holds at most %d; shorten the prompt, or commit the detail to a file and name its path", t.ID, len(t.Prompt), mail.MaxBodyBytes)
	}
	return nil
}

// ValidateMailTarget reports whether a target session title can receive task
// mail: it must be a deliverable mail address and not the reserved operator
// address human, which no session may own (daemon mailAddressableTitle).
func ValidateMailTarget(target string) error {
	if target == "human" {
		return fmt.Errorf("target session %q is the operator's mail address, which no session can own; pick another title", target)
	}
	if err := mail.ValidateRecipient(target); err != nil {
		return fmt.Errorf("target session %q cannot receive af mail: %w", target, err)
	}
	return nil
}

// MailSubject is the subject a mail-mode run stores: the task's name, or its
// id when it has none, flattened to one line (mail subjects are single-line).
func MailSubject(t Task) string {
	subject := strings.Join(strings.Fields(t.Name), " ")
	if subject == "" {
		subject = "task " + t.ID
	}
	return subject
}
