package daemon

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/mail"
)

// The mailbox routes (#8235 PR 2). Every request names the CALLER with
// SessionID (the stable instance id the client resolved via its own pane) or
// nothing — a sessionless caller acts as `human`. RepoID/RepoPath carry the
// project scope when the caller has no session to inherit it from; RepoPath is
// a path on the daemon host.
//
// From is NEVER honored on any request. The daemon stamps the sender from the
// resolved caller identity; the field exists in the wire shape only so a
// sandbox-scoped caller can be refused for naming a sender at all (PR 7: a
// bound credential's sender is always its bound session). A request that
// supplies it has it overwritten, not trusted.

type SendMailRequest struct {
	SessionID string `json:"session_id,omitempty"`
	RepoID    string `json:"repo_id,omitempty"`
	RepoPath  string `json:"repo_path,omitempty"`
	// To is the address as sent: a session title, human, or a group
	// (@idle, @program:<name>, @dispatched). Required.
	To string `json:"to"`
	// Type is a mail.Type; empty means "message".
	Type string `json:"type,omitempty"`
	// Subject and Body are the message text.
	Subject string `json:"subject,omitempty"`
	Body    string `json:"body,omitempty"`
	// ReplyTo is the id of the message this one answers — a message id, not
	// an address. Empty means the message replies to nothing.
	ReplyTo string `json:"reply_to,omitempty"`
	// Payload is an optional machine-readable JSON object (max 8 KiB).
	Payload json.RawMessage `json:"payload,omitempty"`
	// From is ignored — see the file comment. The daemon stamps it.
	From string `json:"from,omitempty"`
	// NoWake leaves the message out of wake-on-mail: the mail pump never
	// nudges its recipient on its account (#8235). Unset, a direct message of
	// a waking type wakes an idle recipient (mail_pump.go).
	NoWake bool `json:"no_wake,omitempty"`
}

type SendMailResponse struct {
	ID         string   `json:"id"`
	To         string   `json:"to"`
	Recipients []string `json:"recipients"`
	// CreatedAt is the message's stored instant — the same name every other
	// mail shape uses for it (api.md: one field, one name, everywhere).
	CreatedAt time.Time `json:"created_at"`
	// From reports the sender the daemon stamped, so a caller can see who it
	// was recorded as.
	From string `json:"from"`
	// MutationOutcome carries the landed-but-unsynced send: the record is
	// stored and indexed but its fsync was never confirmed (mail's
	// ErrDurabilityUnconfirmed). The id rides above, so a caller dedupes
	// against it instead of retrying into a duplicate (#8302).
	MutationOutcome
}

type CheckMailRequest struct {
	SessionID string `json:"session_id,omitempty"`
	RepoID    string `json:"repo_id,omitempty"`
	RepoPath  string `json:"repo_path,omitempty"`
	// Peek reads the unhandled mail without marking it handled.
	Peek bool `json:"peek,omitempty"`
	// WaitMs asks the handler to hold the request until a message for the
	// caller arrives or the wait elapses; 0 returns immediately. Bounded.
	WaitMs int64 `json:"wait_ms,omitempty"`
	// Types limits the returned mail to these message types.
	Types []string `json:"types,omitempty"`
	// From limits the returned mail to this sender.
	From string `json:"from,omitempty"`
	// Limit caps how many messages are returned (0 = all matching).
	Limit int `json:"limit,omitempty"`
}

type CheckMailResponse struct {
	Messages []mail.Message `json:"messages"`
}

type ListMailRequest struct {
	SessionID string `json:"session_id,omitempty"`
	RepoID    string `json:"repo_id,omitempty"`
	RepoPath  string `json:"repo_path,omitempty"`
	// To limits the list to mail addressed to this concrete address; empty
	// means the caller's own mail.
	To string `json:"to,omitempty"`
	// From limits the list to mail sent by this address.
	From string `json:"from,omitempty"`
	// Unhandled keeps only mail with at least one outstanding recipient —
	// for the `to` address when set.
	Unhandled bool `json:"unhandled,omitempty"`
	// Since limits the list to mail created within this window, expressed as
	// a Go duration string ("1h", "30m"); empty means no bound.
	Since string `json:"since,omitempty"`
	// Limit caps how many messages are returned (0 = all matching).
	Limit int `json:"limit,omitempty"`
}

type ListMailResponse struct {
	Messages []mail.Message `json:"messages"`
}

type GetMailRequest struct {
	SessionID string `json:"session_id,omitempty"`
	RepoID    string `json:"repo_id,omitempty"`
	RepoPath  string `json:"repo_path,omitempty"`
	// ID is the mail message id (a send response's `id`, or a list item's).
	ID string `json:"id"`
}

type GetMailResponse = mail.Message

// FinishDispatchRequest is `af mail done|failed|blocked` (#8235 PR 4): the
// caller's session closes its current dispatch and reports the finish type
// to its effective report_to. Only a session caller may finish — a
// sessionless caller has no report_to and is refused; a session carries one
// by construction (the create stamps it, and an old row's effective default
// resolves at read).
type FinishDispatchRequest struct {
	SessionID string `json:"session_id,omitempty"`
	RepoID    string `json:"repo_id,omitempty"`
	RepoPath  string `json:"repo_path,omitempty"`
	// Type is the finish kind: done, failed, or blocked. Required.
	Type string `json:"type"`
	// Summary is the report text — the message's body. The `done` payload
	// convention for code lanes is {"pr":…,"head":…,"report":…}, documented
	// in api.md; it is carried, not enforced.
	Summary string `json:"summary,omitempty"`
	// Payload is an optional machine-readable JSON object (max 8 KiB).
	Payload json.RawMessage `json:"payload,omitempty"`
}

type FinishDispatchResponse struct {
	ID         string   `json:"id"`
	To         string   `json:"to"`
	From       string   `json:"from"`
	Recipients []string `json:"recipients"`
	// ReplyTo is the dispatch id the finish closed — empty when the caller's
	// session held no open dispatch (a finish against nothing dispatched
	// still reaches report_to, just without a dispatch to reference).
	ReplyTo   string    `json:"reply_to,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	// MutationOutcome carries the landed-but-unsynced finish, exactly as on
	// SendMailResponse: the report is stored and indexed but its fsync was
	// never confirmed (#8302).
	MutationOutcome
}

func errUnknownMailMethod(method string) error {
	return fmt.Errorf("internal: %q is not a mail route", method)
}
