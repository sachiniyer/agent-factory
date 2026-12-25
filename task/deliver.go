package task

import (
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// Task delivery mode (#8235). A targeted task reaches its session one of two
// ways: typing the rendered prompt into the composer and pressing Enter, or
// storing it in the session's af mailbox, from task:<id>, for the session to
// pull with `af mail check`. The daemon's mail pump (daemon/mail_pump.go)
// types one fixed wake line when the recipient is idle with a provably empty
// composer; the prompt itself is never typed.
//
// Task.Deliver is stored as the user chose it: "prompt", "mail", or "" for no
// choice. No choice resolves at each run (ResolveDelivery): mail where af can
// wake the target, otherwise prompt — the owner's default (2026-12-22),
// which covers tasks written before the field existed.

const (
	// DeliverPrompt types the rendered prompt into the target session.
	DeliverPrompt = "prompt"
	// DeliverMail stores the rendered prompt as mail to the target session.
	// Requires a target session — a per-run session has no mailbox to wait in
	// before it exists, and its first prompt is the whole run.
	DeliverMail = "mail"
)

// DeliverValues lists the accepted explicit modes.
func DeliverValues() []string {
	return []string{DeliverPrompt, DeliverMail}
}

// CanonicalDeliver puts a stored or user-supplied mode into canonical form.
// Empty and whitespace stay "": no choice, resolved per run.
func CanonicalDeliver(v string) string {
	return strings.ToLower(strings.TrimSpace(v))
}

func (t *Task) canonicalizeDeliver() {
	t.Deliver = CanonicalDeliver(t.Deliver)
}

// DeliveryMode reports the task's stored mode: DeliverPrompt, DeliverMail, or
// "" when the user made no choice (see ResolveDelivery).
func (t Task) DeliveryMode() string {
	return CanonicalDeliver(t.Deliver)
}

// DeliversMail reports whether the task explicitly chose mail.
func (t Task) DeliversMail() bool {
	return t.DeliveryMode() == DeliverMail
}

// MailNudgeProven reports whether the mail default may choose mail for a
// session running agent: the pump must provably reach it in every state it
// idles in — fresh, after a turn, holding typed text — in every theme
// (#8685 item 2, point 1). Claude is proven on real captures in dark, light,
// light-daltonized, light-ansi and NO_COLOR (session/tmux testdata,
// TestMailNudgeProvenMatchesTheComposerProof). Codex has only a dark idle
// capture so far, so it stays typed by default; an explicit `mail` still
// reaches it. Gemini's empty composer reads as a draft, and aider, amp,
// opencode and devin have no captured composer.
func MailNudgeProven(agent string) bool {
	return agent == tmux.ProgramClaude
}

// ResolveDelivery is the mode a run uses. An explicit choice always wins. With
// no choice, a run is mailed only when every part of mail delivery can work —
// a target that can own a mailbox, a prompt within the body limit, and an
// agent the pump can wake — and typed otherwise, so no default run lands in
// a mailbox nothing will announce. agent is the target's resolved agent
// ("" when unknown); promptBytes is the rendered prompt's length.
func ResolveDelivery(stored, target, agent string, promptBytes int) string {
	if mode := CanonicalDeliver(stored); mode != "" {
		return mode
	}
	target = CanonicalTargetSession(target)
	if target == "" || ValidateMailTarget(target) != nil || promptBytes > mail.MaxBodyBytes || !MailNudgeProven(agent) {
		return DeliverPrompt
	}
	return DeliverMail
}

// DeliverDefaultSummary is the one phrase every surface uses for a task with
// no stored choice (#8685 review, P3): the CLI help, af tasks show, the TUI
// and web pickers, the agent skill text and docs/tasks.md.
// TestDeliverDefaultSummaryIsSharedByEverySurface pins the copies that cannot
// import it.
const DeliverDefaultSummary = "mailed when the target is an existing claude session af can wake (on this machine, or in a sandbox that supports it), otherwise typed into it (a missing target is created with the prompt)"

// DeliverHint describes a mode's consequence beside UI pickers.
func DeliverHint(value string) string {
	switch CanonicalDeliver(value) {
	case DeliverMail:
		return "stores the prompt as af mail; the session is told to run af mail check once it is idle"
	case DeliverPrompt:
		return "types the prompt into the target session"
	}
	return DeliverDefaultSummary
}

// validateDeliver is ValidateTrigger's delivery-mode rule.
func (t Task) validateDeliver() error {
	switch t.DeliveryMode() {
	case "", DeliverPrompt:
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
