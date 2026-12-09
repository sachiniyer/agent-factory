package mail

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// Mail addresses (#8235). Two families:
//
//	Concrete — one endpoint:
//	  <session title>   a session in this repository; titles are unique per project
//	  root              the repository's daemon-managed root agent (a reserved title)
//	  human             the operator; mail to human shows in the web UI
//	  task:<id>         a scheduled task — SENDER ONLY (task-run results)
//	  daemon            the daemon itself — SENDER ONLY (failure notices)
//	Groups — expanded by the daemon at send time into concrete recipients:
//	  @dispatched       every live session the sender dispatched
//	  @idle             live sessions in this repository that are idle
//	  @program:<name>   live sessions running the named agent program
//
// The store only ever holds concrete recipients; a group's expansion is
// recorded in Message.Recipients at send time. Title-shaped addresses carry
// exactly the character set af permits in session titles
// (daemon/manager_create_names.go: validateTitleShapeLocked, #973/#2640):
// non-blank after trimming, and no control characters — everything else a
// title accepts, an address accepts.
//
// Prefix shadowing is deliberate and documented: a session literally titled
// "@idle", "task:x" or "human" is creatable under the title rules but can
// never be addressed, because those spellings belong to the group/reserved
// forms. Keeping that a property of the grammar — rather than of which
// sessions exist — is what makes validation a pure function.
var (
	// taskAddressIDPattern mirrors task.ValidateTaskID ([a-zA-Z0-9_-], at
	// most 128 chars). It is duplicated rather than imported because
	// task/ pulls cron and toml into any importer; the rule is one line.
	taskAddressIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
	// programAddressNamePattern accepts the shape of a supported agent
	// program name (session/tmux: ProgramClaude et al. are lowercase
	// alphanumeric); membership in SupportedPrograms is the daemon's
	// question at expansion, not this grammar's.
	programAddressNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
)

const (
	addrDaemon = "daemon"

	groupDispatched = "@dispatched"
	groupIdle       = "@idle"
	groupProgramPfx = "@program:"
	taskPrefix      = "task:"
)

// IsGroup reports whether addr takes a group form (@-prefixed). A group is
// never a valid sender or stored recipient — the daemon expands it at send
// time and stores the concrete expansion.
func IsGroup(addr string) bool { return strings.HasPrefix(addr, "@") }

// ValidateAddress accepts any address a send may name in `to`: a group, or
// a concrete deliverable recipient (the same set ValidateRecipient takes).
// The sender-only addresses (task:<id>, daemon) are refused here — a send
// can never target them, because nothing reads their mail.
func ValidateAddress(addr string) error {
	if IsGroup(addr) {
		return validateGroupAddress(addr)
	}
	return ValidateRecipient(addr)
}

// ValidateConcreteAddress accepts any of the five concrete forms: a session
// title, root, human, task:<id>, or daemon. It is the sender check — `from`
// may be any concrete address, including the sender-only ones.
func ValidateConcreteAddress(addr string) error {
	return validateConcrete(addr, true)
}

// ValidateRecipient accepts the concrete addresses mail can be delivered
// to: a session title, root, or human. Groups are refused (the daemon
// expands them before storing), and so are the sender-only addresses —
// mail stored to task:<id> or daemon could never be handled and would sit
// against the unhandled cap forever.
func ValidateRecipient(addr string) error {
	return validateConcrete(addr, false)
}

// validateConcrete is the shared concrete-address check. allowSenderOnly
// widens it to the two sender-only forms for the `from` slot.
func validateConcrete(addr string, allowSenderOnly bool) error {
	if addr == "" {
		return fmt.Errorf("%w: empty", ErrInvalidAddress)
	}
	if IsGroup(addr) {
		return fmt.Errorf("%w: %q is a group address; groups are expanded by the daemon before storing, never stored or sent from", ErrInvalidAddress, addr)
	}
	if id, ok := strings.CutPrefix(addr, taskPrefix); ok {
		if !allowSenderOnly {
			return fmt.Errorf("%w: %q is a sender-only address (task results); it cannot receive mail", ErrInvalidAddress, addr)
		}
		if !taskAddressIDPattern.MatchString(id) {
			return fmt.Errorf("%w: %q — a task address is task:<id> with id matching %s", ErrInvalidAddress, addr, taskAddressIDPattern)
		}
		return nil
	}
	if addr == addrDaemon {
		if !allowSenderOnly {
			return fmt.Errorf("%w: %q is a sender-only address (daemon notices); it cannot receive mail", ErrInvalidAddress, addr)
		}
		return nil
	}
	// Everything else is a session title — which includes the reserved
	// deliverable names root and human. af's title rules: non-blank after
	// trimming, no control characters.
	if strings.TrimSpace(addr) == "" {
		return fmt.Errorf("%w: blank title", ErrInvalidAddress)
	}
	if strings.IndexFunc(addr, unicode.IsControl) >= 0 {
		return fmt.Errorf("%w: %q — a session title is a single line with no control characters", ErrInvalidAddress, addr)
	}
	return nil
}

// validateGroupAddress accepts exactly the three defined group forms.
func validateGroupAddress(addr string) error {
	switch {
	case addr == groupDispatched || addr == groupIdle:
		return nil
	case strings.HasPrefix(addr, groupProgramPfx):
		name := strings.TrimPrefix(addr, groupProgramPfx)
		if !programAddressNamePattern.MatchString(name) {
			return fmt.Errorf("%w: %q — @program: takes a program name matching %s", ErrInvalidAddress, addr, programAddressNamePattern)
		}
		return nil
	}
	return fmt.Errorf("%w: %q — groups are %s, %s and %s<name>", ErrInvalidAddress, addr, groupDispatched, groupIdle, groupProgramPfx)
}
