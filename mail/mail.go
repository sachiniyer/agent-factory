// Package mail is the durable per-repository store for agent-to-agent
// messages (#8235): the mailbox af agents reach through `af mail`.
//
// Layout: Open is handed a per-repository directory (the daemon passes
// <AF home>/mail/<repoID>/), created 0700 if missing. Inside it,
// mail.jsonl holds one JSON event per line. The core event kinds: a
// "message" event carries a whole message; "handled", "nudged" and
// "flagged" events
// carry (message id, recipient, time) — handled and nudged state is per
// recipient, so a message expanded from a group is acknowledged by each
// member separately. Every line stamps a format version ("v"); a reader
// skips lines whose version or kind it does not know, so a newer daemon's
// records never wedge an older one, and a later event kind does not need
// a format bump. The in-memory index is rebuilt from the log at Open.
//
// Ownership: one daemon owns an AF home and is the only writer, the same
// single-writer rule as the watch-task event queue (daemon/eventqueue.go);
// inside the daemon the Store mutex serializes appends, so no cross-process
// lock exists. An append is written and fsynced before it returns — the
// send RPC's "stored" answer is the whole delivery receipt.
package mail

import (
	"encoding/json"
	"errors"
	"slices"
	"time"
)

// Type is the message kind. The enum is fixed by the mailbox design:
// message and status are general traffic; question/answer pair a question
// with its reply; done/failed/blocked close a dispatch.
type Type string

const (
	TypeMessage  Type = "message"
	TypeStatus   Type = "status"
	TypeQuestion Type = "question"
	TypeAnswer   Type = "answer"
	TypeDone     Type = "done"
	TypeFailed   Type = "failed"
	TypeBlocked  Type = "blocked"
)

// AllTypes is the enum in one place, so the "unknown type" refusal can name
// the valid set and the two can never drift apart.
var AllTypes = []Type{TypeMessage, TypeStatus, TypeQuestion, TypeAnswer, TypeDone, TypeFailed, TypeBlocked}

// valid reports whether t is one of the defined message types.
func (t Type) valid() bool {
	return slices.Contains(AllTypes, t)
}

// Bounds on a stored message. They are enforced in Append before anything
// is written, and each refusal carries a typed error so the RPC layer can
// map it to its documented status (api.md: limits are 413, a non-object
// payload is 400, the unhandled cap is 507).
const (
	// MaxBodyBytes caps a body. A larger body is refused with a hint to
	// commit a file and send its path instead.
	MaxBodyBytes = 64 * 1024
	// MaxPayloadBytes caps the machine-readable payload.
	MaxPayloadBytes = 8 * 1024
	// MaxUnhandledMessages caps the number of messages one recipient's
	// mailbox holds that the recipient has not handled (#8833). A send to a
	// full mailbox is refused, and only that mailbox's mail: other mailboxes
	// in the project keep working. Old mail is never dropped to make room.
	MaxUnhandledMessages = 10000
	// DefaultRetention is how long fully handled mail survives compaction.
	// Unhandled mail is never dropped whatever its age (decided 2026-12-09,
	// see #8235), and neither is a structured `af ask` question nor the
	// answer that settled it (decided 2026-12-17, keepForQuestion).
	DefaultRetention = 30 * 24 * time.Hour
)

// Typed errors callers match with errors.Is. The wrapped message adds the
// measured value (sizes, counts) so the refusal can name its fix.
var (
	ErrBodyTooLarge         = errors.New("mail body exceeds the 64 KiB limit")
	ErrPayloadTooLarge      = errors.New("mail payload exceeds the 8 KiB limit")
	ErrPayloadNotObject     = errors.New("mail payload is not a JSON object")
	ErrSubjectNotSingleLine = errors.New("mail subject must be a single line — put the detail in --body")
	// ErrUnhandledCap keeps its released text: a released af on the gob socket
	// maps exit code 3 by matching it. The wrapped sentence names the full
	// mailbox (#8833).
	ErrUnhandledCap   = errors.New("mail store is at the 10,000 unhandled-message cap")
	ErrUnknownType    = errors.New("unknown mail message type")
	ErrNotFound       = errors.New("mail message not found")
	ErrNotRecipient   = errors.New("address is not a recipient of this mail message")
	ErrInvalidAddress = errors.New("invalid mail address")
	// ErrDurabilityUnconfirmed marks an event whose bytes landed in full but
	// whose fsync/close failed — the record IS indexed (the store keeps index
	// and file consistent on a landed line), so callers must not treat it as
	// unwritten. A batch that aborts on this error still owns the item: it is
	// consumed, not lost.
	ErrDurabilityUnconfirmed = errors.New("mail record landed but durability unconfirmed")
)

// Message is the materialized record the index returns. On disk a message
// is one "message" event plus any number of per-recipient "handled" and
// "nudged" events; HandledAt and NudgedAt are rebuilt from those events at
// load and never appear inside the message event itself.
type Message struct {
	ID   string `json:"id"`
	From string `json:"from"`
	To   string `json:"to"` // the address as sent, which may be a group
	Type Type   `json:"type"`
	// Recipients are the concrete addresses a group expanded to, fixed at
	// send time. For a direct send it is the single-element expansion of To.
	Recipients []string        `json:"recipients"`
	Subject    string          `json:"subject,omitempty"`
	Body       string          `json:"body,omitempty"`
	ReplyTo    string          `json:"reply_to,omitempty"`
	Payload    json.RawMessage `json:"payload,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
	// NoWake leaves the message out of wake-on-mail: the daemon's mail pump
	// never nudges a recipient on its account (`af mail send --no-wake`,
	// #8235). Stored, so a restart keeps it; a release that predates it reads
	// the line and ignores the field.
	NoWake bool `json:"no_wake,omitempty"`
	// HandledAt/NudgedAt are keyed by recipient. HandledAt is set by
	// MarkHandled (the check path); NudgedAt by MarkNudged (the mail pump,
	// PR 5).
	HandledAt map[string]time.Time `json:"-"`
	NudgedAt  map[string]time.Time `json:"-"`
	// FlaggedAt is set by MarkFlagged: the daemon raised "needs you" on the
	// recipient because the message sat unhandled past the pump's window.
	FlaggedAt map[string]time.Time `json:"-"`
}
