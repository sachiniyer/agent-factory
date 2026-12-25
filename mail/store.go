package mail

// The durable side of the mailbox: mail.jsonl and the index rebuilt from
// it. Single-writer like the watch-task event queue (daemon/eventqueue.go)
// — one daemon per AF home, mutex-serialized appends, no file lock.
//
// An event line is one JSON object carrying a format version and a kind:
//
//	{"v":1,"kind":"message","id":"01JC…","from":"coord","to":"@idle",
//	 "recipients":["w1","w2"],"type":"message","subject":"…","body":"…",
//	 "reply_to":"…","payload":{…},"created_at":"…"}
//	{"v":1,"kind":"handled","id":"01JC…","recipient":"w1","at":"…"}
//	{"v":1,"kind":"nudged","id":"01JC…","recipient":"w1","at":"…"}
//
// Durability rules:
//   - an append is written and fsynced before Append/MarkHandled/MarkNudged
//     returns; the send RPC's "stored" is the whole receipt (#8235);
//   - a torn final line (crash mid-append) is ignored at Open AND truncated
//     away — it was never fsync-acked, so its send never answered "stored",
//     and removing it keeps every later append landing on a record boundary
//     instead of gluing two records into one corrupt line. If the tail can
//     be neither truncated nor re-aligned, the store keeps serving reads but
//     refuses writes (writeBlocked) until a clean reload or a compaction:
//     an append glued onto torn bytes would report "stored" for a record
//     no reader can ever parse;
//   - a corrupt line in the middle is skipped and counted, and never takes
//     other messages with it;
//   - compaction rewrites the log atomically (temp + rename through
//     config.AtomicWriteFileRefusingLink) and drops only messages every
//     recipient has handled that are older than the retention window;
//   - mail.jsonl is an af-managed file: a symlink at its path is refused on
//     both the read and write ends, per the #3672 link policy — and the
//     refusal is re-checked on every append, because the file is reopened
//     per write and a link could be swapped in after Open.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
)

// logFileName is the only file the store owns inside its directory.
const logFileName = "mail.jsonl"

// logVersion is the format version stamped on every event line. Readers
// skip lines carrying a version they do not know, so a v2 written by a
// newer daemon is survivable for this daemon rather than a wedge.
const logVersion = 1

// Event kinds. "message" carries a whole message; "handled" and "nudged"
// carry (message id, recipient, time) and fold into the message's
// per-recipient HandledAt/NudgedAt at load. The three dispatch_* kinds are
// the completion-contract record (mail/dispatch.go, #8235 PR 4).
const (
	kindMessage = "message"
	kindHandled = "handled"
	kindNudged  = "nudged"
	// kindFlagged records that the daemon raised "needs you" on a recipient
	// because the message sat unhandled past the pump's attention window —
	// the durable once-per-batch mark (daemon/mail_pump.go). An older daemon
	// skips the kind as unknown, which costs it nothing: it has no pump.
	kindFlagged = "flagged"
)

// eventEnvelope is the discriminator read before a line is decoded for
// real: every event starts with a version and a kind.
type eventEnvelope struct {
	V    int    `json:"v"`
	Kind string `json:"kind"`
}

// messageEvent is the on-disk shape of a message line — the Message fields
// plus the envelope, flat so each line is one self-describing object.
type messageEvent struct {
	V          int             `json:"v"`
	Kind       string          `json:"kind"`
	ID         string          `json:"id"`
	From       string          `json:"from"`
	To         string          `json:"to"`
	Recipients []string        `json:"recipients"`
	Type       Type            `json:"type"`
	Subject    string          `json:"subject,omitempty"`
	Body       string          `json:"body,omitempty"`
	ReplyTo    string          `json:"reply_to,omitempty"`
	Payload    json.RawMessage `json:"payload,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
	NoWake     bool            `json:"no_wake,omitempty"`
}

// recipientEvent is the on-disk shape of handled and nudged lines.
type recipientEvent struct {
	V         int       `json:"v"`
	Kind      string    `json:"kind"`
	ID        string    `json:"id"`
	Recipient string    `json:"recipient"`
	At        time.Time `json:"at"`
}

// Store is one repository's mailbox: an index over mail.jsonl plus the
// serialized writer. One Store per directory per process — the daemon's
// own one-process-per-home rule covers the rest.
type Store struct {
	dir  string
	path string

	mu    sync.Mutex
	order []*Message          // creation order; ids sort the same way
	byID  map[string]*Message // order's index
	// dispatches is the completion-contract index (#8235 PR 4): every
	// recorded dispatch by id, the open ones keyed again by session id.
	// Rebuilt from the same log at Open, rewritten by the same compaction.
	dispatches    map[string]*Dispatch
	dispatchOrder []*Dispatch // open order, like order
	openBySession map[string]string
	unhandled     int // messages with ≥1 recipient who has not handled
	// unhandledBy counts, per recipient mailbox, the messages that recipient
	// has not handled — what MaxUnhandledMessages caps (#8833). A message to
	// several recipients counts once in each mailbox it is unhandled in.
	unhandledBy map[string]int
	skipped     int   // lines load could not use (corrupt, unknown version/kind, orphan)
	size        int64 // bytes of mail.jsonl ending on a complete-record boundary
	// writeBlocked refuses every append once a torn record could neither be
	// truncated nor re-aligned: the file does not end on a record boundary,
	// so an O_APPEND write would glue a valid, acknowledged record onto the
	// torn bytes into one unparseable line — a "stored" receipt nothing can
	// read back. Reads keep working; a clean reload or a compaction (which
	// rewrites the file whole) clears it. The fail-closed choice eventqueue
	// makes the opposite way on purpose: there a glued line costs one queued
	// event at most, here it costs an acknowledged message.
	writeBlocked error
	// unsynced records that a record fully landed but its fsync/close
	// failed — the index counted it (the file holds a complete line) yet
	// its durability was never confirmed. The next successful fsync
	// confirms it too, so the flag clears on any successful append; an
	// idempotent ack retry syncs explicitly before it may report success.
	unsynced bool
	// Write/recovery seams (the eventqueue pattern): production wires the
	// real syscalls; tests inject short writes, truncate failures and
	// fsync failures a local filesystem cannot force deterministically.
	truncate  func(string, int64) error
	appendRec func(string, []byte) (int, error)
	appendRaw func(string, []byte) error
	syncFile  func(string) error

	now func() time.Time // clock seam for tests; production reads the wall clock

	readOnly bool // built by ReadUnhandledCounts (store_readonly.go)
}

// Open resolves (creating 0700 if missing) a per-repository mail directory
// and rebuilds the index from mail.jsonl inside it. A missing log is an
// empty store; a torn tail is truncated; corrupt interior lines are
// skipped and counted. An I/O failure mid-scan leaves the state UNKNOWN
// rather than empty — Open refuses it, because an unreadable file may hold
// mail the index would otherwise silently drop (the #3242 reasoning the
// event queue follows).
func Open(dir string) (*Store, error) {
	if err := config.MkdirAllUnderAFHome(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create mail directory: %w", err)
	}
	// Creating the directory is not enough for the durability contract:
	// each new directory is itself an entry in a parent, and that parent
	// needs an fsync or a crash can lose the whole freshly-created subtree —
	// mail.jsonl included — no matter how well appends fsync the file.
	if err := syncNewDirEntries(dir, syncDir); err != nil {
		return nil, err
	}
	s := newStore(dir)
	// mail.jsonl is af-managed on both ends (#3672): a link here is refused
	// on read exactly as the atomic writer refuses it on write.
	if err := config.RefuseManagedFileSymlink(s.path); err != nil {
		return nil, err
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

// newStore wires a Store's fields and production write seams without
// touching the log — Open calls it, then the link refusal, then load.
// Tests build through it directly so they can swap the seams before a
// load that must fail its recovery to exercise writeBlocked.
func newStore(dir string) *Store {
	return &Store{
		dir:           dir,
		path:          filepath.Join(dir, logFileName),
		byID:          make(map[string]*Message),
		dispatches:    make(map[string]*Dispatch),
		openBySession: make(map[string]string),
		truncate:      os.Truncate,
		appendRec:     appendRecordSynced,
		appendRaw:     appendBytes,
		syncFile:      fsyncFile,
		now:           time.Now,
	}
}

// load scans the log into the index. It runs once at Open, before the
// Store is shared, so no lock is taken.
func (s *Store) load() error {
	f, err := os.Open(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("open mail log: %w", err)
	}
	defer func() { _ = f.Close() }()

	// A bufio.Reader, not a Scanner: bodies can reach 64 KiB and JSON
	// escaping inflates them further, and a Scanner's token cap would make
	// the index silently stop mid-file — losing exactly the mail durability
	// promised to keep.
	br := bufio.NewReaderSize(f, 64*1024)
	var scanned int64
	for {
		raw, err := br.ReadBytes('\n')
		if err != nil {
			if !errors.Is(err, io.EOF) {
				// Not a torn tail: bytes exist past this point but could not
				// be enumerated. Refuse — same reasoning as the event queue's
				// loadErr rather than pretending the store is empty.
				return fmt.Errorf("scan mail log at offset %d: %w", scanned, err)
			}
			if len(raw) > 0 && !s.readOnly {
				scanned = s.recoverTornTail(raw, scanned)
			}
			break
		}
		scanned += int64(len(raw))
		line := bytes.TrimSpace(raw)
		if len(line) == 0 {
			// Blank padding is not corruption — the torn-tail realign can
			// leave a bare '\n' behind — but it is not a record either.
			continue
		}
		s.applyLine(line)
	}
	s.size = scanned
	s.recountUnhandledLocked()
	if s.skipped > 0 {
		log.WarningLog.Printf("mail store %s: skipped %d unusable log line(s) while rebuilding the index", s.dir, s.skipped)
	}
	return nil
}

// applyLine folds one complete line into the index. Anything the line
// cannot be — bad JSON, an unknown version or kind, a duplicate message
// id, an event naming a message or recipient that is not there — is
// skipped and counted; one bad line never takes its neighbours with it.
func (s *Store) applyLine(line []byte) {
	var env eventEnvelope
	if err := json.Unmarshal(line, &env); err != nil || env.V != logVersion {
		s.skipped++
		return
	}
	switch env.Kind {
	case kindMessage:
		var ev messageEvent
		if err := json.Unmarshal(line, &ev); err != nil || ev.ID == "" || len(ev.Recipients) == 0 {
			s.skipped++
			return
		}
		if _, dup := s.byID[ev.ID]; dup {
			// A correct writer never repeats an id; keep the earliest claim
			// rather than letting a later line edit stored mail.
			s.skipped++
			return
		}
		m := &Message{
			ID:         ev.ID,
			From:       ev.From,
			To:         ev.To,
			Recipients: ev.Recipients,
			Type:       ev.Type,
			Subject:    ev.Subject,
			Body:       ev.Body,
			ReplyTo:    ev.ReplyTo,
			Payload:    ev.Payload,
			CreatedAt:  ev.CreatedAt,
			NoWake:     ev.NoWake,
		}
		s.order = append(s.order, m)
		s.byID[m.ID] = m
	case kindDispatchOpen, kindDispatchEnd, kindDispatchNotice:
		s.applyDispatchEvent(line)
	case kindHandled, kindNudged, kindFlagged:
		var ev recipientEvent
		if err := json.Unmarshal(line, &ev); err != nil || ev.ID == "" || ev.Recipient == "" || ev.At.IsZero() {
			s.skipped++
			return
		}
		m, ok := s.byID[ev.ID]
		if !ok || !slices.Contains(m.Recipients, ev.Recipient) {
			// Orphaned ack: the message is gone (compacted away or never
			// stored) or the recipient is not one of its expansion. Counted
			// like any other unusable line.
			s.skipped++
			return
		}
		target := m.ackMap(ev.Kind)
		if *target == nil {
			*target = make(map[string]time.Time)
		}
		(*target)[ev.Recipient] = ev.At
	default:
		// A kind this daemon does not know: a newer format's event.
		// Skipped, never fatal — downgrading must not wedge the mailbox.
		s.skipped++
	}
}

// recoverTornTail discards a trailing record with no newline — the shape
// of a crash mid-append — and returns the byte size the file now ends on.
// The fragment was never fsync-acked (its send never answered "stored"),
// so dropping it breaks no receipt promise; truncating it keeps the next
// O_APPEND write on a record boundary, where leaving it would glue the
// next append's record onto the torn bytes into one unparseable line — and
// a valid, acknowledged append would be lost with it. If the truncate
// fails, a bare '\n' is appended to force the boundary instead, turning
// the fragment into its own skippable line. The same recovery the event
// queue uses (recoverTornRecordLocked).
func (s *Store) recoverTornTail(torn []byte, boundary int64) int64 {
	log.WarningLog.Printf("mail store %s: discarding %d bytes of torn trailing record", s.dir, len(torn))
	// The link check comes first and by itself: os.Truncate follows a
	// symlink, so a swapped-in link would make this "recovery" truncate a
	// caller-owned target — exactly the write-through the managed-file
	// policy exists to refuse.
	terr := config.RefuseManagedFileSymlink(s.path)
	if terr == nil {
		terr = s.truncate(s.path, boundary)
	}
	if terr != nil {
		if werr := s.appendRaw(s.path, []byte{'\n'}); werr != nil {
			s.writeBlocked = fmt.Errorf("torn mail tail could not be truncated (%v) nor re-aligned with a newline (%v); refusing writes until a clean reload or a compaction", terr, werr)
			log.WarningLog.Printf("mail store %s: %v", s.dir, s.writeBlocked)
			return boundary
		}
		// The fragment is now a complete (unparseable) line in the file.
		return boundary + int64(len(torn)) + 1
	}
	return boundary
}

// appendBytes is the torn-tail recovery's raw append: no fsync needed for
// one boundary byte, and callers only need to know it landed. The link
// refusal is rechecked here like everywhere the file is opened: recovery
// after a swap-in must not write through the link either.
func appendBytes(path string, rec []byte) error {
	if err := config.RefuseManagedFileSymlink(path); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(rec)
	return errors.Join(werr, f.Close())
}

// Append validates, stamps, persists and indexes one message. The store
// stamps id and created_at itself — a caller-supplied value is overwritten
// rather than believed — and the line is fsynced before Append returns, so
// a returned error means either nothing was stored or (on a sync/close
// failure after a full write) a record whose durability could not be
// confirmed. A fully written record is indexed even on that error path:
// the file already holds a complete line a later Open would load, so the
// index must not disagree with the file about what exists.
func (s *Store) Append(m Message) (Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendMessageLocked(m)
}

// appendMessageLocked is Append under a caller-held s.mu — the shared body
// the compound store ops (AppendWithDispatches, FinishWithReport) run inside
// their own critical sections so a message and the dispatch records riding
// it commit atomically for any reader.
func (s *Store) appendMessageLocked(m Message) (Message, error) {
	if err := validateMessage(&m); err != nil {
		return Message{}, err
	}
	for _, r := range distinctRecipients(m.Recipients) {
		if n := s.unhandledBy[r]; n >= MaxUnhandledMessages {
			return Message{}, fmt.Errorf("%w: mailbox %q holds %d unhandled message(s), so nothing was sent; %q clears it by running `af mail check`", ErrUnhandledCap, r, n, r)
		}
	}

	now := s.now()
	id, err := newID(now)
	if err != nil {
		return Message{}, fmt.Errorf("generate mail id: %w", err)
	}
	m.ID = id
	m.CreatedAt = now.UTC()
	m.HandledAt = nil
	m.NudgedAt = nil
	m.FlaggedAt = nil
	// The index holds these slices; detach them from the caller's copy so a
	// caller mutating its Message afterwards cannot corrupt stored state.
	m.Recipients = slices.Clone(m.Recipients)
	m.Payload = bytes.Clone(m.Payload)

	line, err := json.Marshal(messageEvent{
		V: logVersion, Kind: kindMessage,
		ID: m.ID, From: m.From, To: m.To, Recipients: m.Recipients,
		Type: m.Type, Subject: m.Subject, Body: m.Body,
		ReplyTo: m.ReplyTo, Payload: m.Payload, CreatedAt: m.CreatedAt,
		NoWake: m.NoWake,
	})
	if err != nil {
		return Message{}, fmt.Errorf("marshal mail message: %w", err)
	}
	landed, werr := s.appendLine(line)
	if werr != nil && !landed {
		return Message{}, werr
	}

	stored := m // copy with nil ack maps; the index owns the authoritative maps
	s.order = append(s.order, &stored)
	s.byID[stored.ID] = &stored
	s.unhandled++
	if s.unhandledBy == nil {
		s.unhandledBy = make(map[string]int)
	}
	for _, r := range distinctRecipients(stored.Recipients) {
		s.unhandledBy[r]++
	}
	return copyMessage(&stored), werr
}

// MarkHandled records that one recipient has handled one message — the
// durable half of `af mail check`. It is idempotent: a second mark for the
// same (id, recipient) is a no-op, because a doubled check must not grow
// the log or error. Marking an address outside the message's expansion is
// refused rather than recorded.
func (s *Store) MarkHandled(id, recipient string) error {
	return s.markAck(id, recipient, kindHandled)
}

// MarkNudged records that the daemon nudged one recipient about a message —
// the mail pump's durable note (PR 5), so a daemon restart does not reset
// nudge bookkeeping. Same idempotent shape as MarkHandled.
func (s *Store) MarkNudged(id, recipient string) error {
	return s.markAck(id, recipient, kindNudged)
}

// MarkFlagged records that the daemon raised "needs you" on one recipient
// for a message left unhandled past the pump's attention window — the
// durable once-per-batch mark, so a restart or a dismissed request never
// raises the same batch again. Same idempotent shape as MarkHandled.
func (s *Store) MarkFlagged(id, recipient string) error {
	return s.markAck(id, recipient, kindFlagged)
}

// markAck appends a handled or nudged event and updates the index.
func (s *Store) markAck(id, recipient, kind string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.markAckLocked(id, recipient, kind)
}

// markAckLocked is markAck under a caller-held s.mu, so a compound op
// (AppendAnswer) can mark inside its own critical section.
func (s *Store) markAckLocked(id, recipient, kind string) error {
	m, ok := s.byID[id]
	if !ok {
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	if !slices.Contains(m.Recipients, recipient) {
		return fmt.Errorf("%w: %q on message %s", ErrNotRecipient, recipient, id)
	}
	target := m.ackMap(kind)
	if *target != nil {
		if _, done := (*target)[recipient]; done {
			// Already recorded — but if that record's fsync failed earlier
			// it is indexed without confirmed durability. Confirm it now
			// before reporting success: returning nil on a never-synced
			// record would let a crash lose an ack the caller believes
			// durable.
			if s.unsynced {
				if err := s.syncFile(s.path); err != nil {
					return fmt.Errorf("%w: %w", ErrDurabilityUnconfirmed, err)
				}
				s.unsynced = false
			}
			return nil
		}
	}

	at := s.now().UTC()
	line, err := json.Marshal(recipientEvent{
		V: logVersion, Kind: kind, ID: id, Recipient: recipient, At: at,
	})
	if err != nil {
		return fmt.Errorf("marshal %s event: %w", kind, err)
	}
	landed, werr := s.appendLine(line)
	if werr != nil && !landed {
		return werr
	}
	if *target == nil {
		*target = make(map[string]time.Time)
	}
	(*target)[recipient] = at
	if kind == kindHandled {
		s.decUnhandledByLocked(recipient)
		if !messageUnhandled(m) {
			s.unhandled--
		}
	}
	return werr
}

// appendLine writes one event line and fsyncs it before returning — the
// durability contract: "stored" is the send receipt, so a line is never
// reported before it survives a crash. The returned bool reports whether
// the record landed in full; when it did and only sync/close failed, the
// caller indexes it anyway, because erroring without counting would let a
// later torn-tail truncate delete a stored message. A short write is NOT
// landed: it would corrupt the next append by gluing onto its bytes, so
// the file is truncated back to the last record boundary first (or
// re-aligned with a newline when even that fails).
func (s *Store) appendLine(line []byte) (landed bool, err error) {
	if s.writeBlocked != nil {
		return false, s.writeBlocked
	}
	rec := append(line, '\n')
	n, werr := s.appendRec(s.path, rec)
	switch {
	case werr == nil:
		s.size += int64(n)
		s.unsynced = false // this fsync confirmed every earlier byte too
		return true, nil
	case n >= len(rec):
		s.size += int64(n)
		s.unsynced = true
		return true, fmt.Errorf("%w: %w", ErrDurabilityUnconfirmed, werr)
	default:
		if n > 0 {
			// The link check goes ahead of os.Truncate, which follows a
			// symlink: the recovery must not truncate a caller-owned target
			// any more than the write may append through one.
			terr := config.RefuseManagedFileSymlink(s.path)
			if terr == nil {
				terr = s.truncate(s.path, s.size)
			}
			if terr != nil {
				if aerr := s.appendRaw(s.path, []byte{'\n'}); aerr == nil {
					s.size += int64(n) + 1
				} else {
					s.writeBlocked = fmt.Errorf("torn mail record could not be truncated (%v) nor re-aligned with a newline (%v); refusing writes until a clean reload or a compaction", terr, aerr)
					log.WarningLog.Printf("mail store %s: %v", s.dir, s.writeBlocked)
				}
			}
		}
		return false, fmt.Errorf("append mail record: %w", werr)
	}
}

// appendRecordSynced is the production append: one O_APPEND write of the
// whole record, fsync, close. It returns the byte count written so the
// caller can tell a short write from a failed close on a complete record.
// The managed-file link refusal is re-checked on every append — the file
// is reopened per write, so a check only at Open would miss a link swapped
// in afterwards and O_APPEND would write through it.
func appendRecordSynced(path string, rec []byte) (int, error) {
	if err := config.RefuseManagedFileSymlink(path); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := f.Write(rec)
	if err == nil {
		err = f.Sync()
	}
	// The directory entry needs one fsync for a new file's append to be
	// durable; at mail volumes it is harmless and cheap on every append,
	// so it runs unconditionally rather than tracking "was created".
	syncErr := syncDir(filepath.Dir(path))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return n, errors.Join(err, syncErr)
}

// syncDir fsyncs a directory so a new entry in it survives a crash.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// fsyncFile syncs an already-written file: the idempotent-ack retry's way
// of confirming a record whose first fsync reported failure.
func fsyncFile(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// syncNewDirEntries fsyncs every directory whose contents gained an entry
// when dir was created: each ancestor of dir that did not exist before the
// MkdirAll, plus the first pre-existing ancestor above them (it holds the
// topmost new entry). Call it AFTER creating the directories — the fsync of
// a parent only persists entries that exist at sync time. The sync func is
// a test seam; production passes syncDir.
func syncNewDirEntries(dir string, syncDirFn func(string) error) error {
	var targets []string
	for p := filepath.Dir(dir); ; p = filepath.Dir(p) {
		if _, err := os.Stat(p); err == nil {
			// First existing ancestor: holds the topmost new entry (or the
			// long-standing one — the sync is harmless either way).
			targets = append(targets, p)
			break
		} else if !os.IsNotExist(err) {
			break // a different failure; MkdirAll already surfaced real ones
		}
		targets = append(targets, p)
		if filepath.Dir(p) == p {
			break // filesystem root
		}
	}
	for _, p := range targets {
		if err := syncDirFn(p); err != nil {
			return fmt.Errorf("sync new mail directory entries: %w", err)
		}
	}
	return nil
}

// validateMessage enforces the bounds before anything is stored. Every
// refusal carries a typed error the RPC layer can map (api.md's error
// table), and its message names the fix.
func validateMessage(m *Message) error {
	if len(m.Body) > MaxBodyBytes {
		return fmt.Errorf("%w: %d bytes; commit a file and send its path instead", ErrBodyTooLarge, len(m.Body))
	}
	if len(m.Payload) > MaxPayloadBytes {
		return fmt.Errorf("%w: %d bytes; commit a file and send its path instead", ErrPayloadTooLarge, len(m.Payload))
	}
	if len(m.Payload) > 0 {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(m.Payload, &obj); err != nil {
			return fmt.Errorf("%w: %v", ErrPayloadNotObject, err)
		}
		if obj == nil {
			return fmt.Errorf("%w: must be a JSON object", ErrPayloadNotObject)
		}
	}
	if strings.ContainsAny(m.Subject, "\r\n") {
		return fmt.Errorf("%w", ErrSubjectNotSingleLine)
	}
	if !m.Type.valid() {
		return fmt.Errorf("%w: %q (want one of %v)", ErrUnknownType, m.Type, AllTypes)
	}
	if err := ValidateConcreteAddress(m.From); err != nil {
		return fmt.Errorf("from: %w", err)
	}
	if err := ValidateAddress(m.To); err != nil {
		return fmt.Errorf("to: %w", err)
	}
	if len(m.Recipients) == 0 {
		return fmt.Errorf("%w: a message must have at least one concrete recipient; the daemon expands groups before storing", ErrInvalidAddress)
	}
	for _, r := range m.Recipients {
		if err := ValidateRecipient(r); err != nil {
			return fmt.Errorf("recipient %q: %w", r, err)
		}
	}
	return nil
}

// UnhandledFilter narrows Unhandled. Empty fields match everything.
type UnhandledFilter struct {
	Types []Type // nil = all types
	From  string // "" = all senders
	Limit int    // 0 = no limit
}

// Unhandled returns one recipient's unhandled mail, oldest first — the
// list `af mail check` marks handled item by item.
func (s *Store) Unhandled(recipient string, f UnhandledFilter) []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Message{}
	for _, m := range s.order {
		if !slices.Contains(m.Recipients, recipient) {
			continue
		}
		if _, done := m.HandledAt[recipient]; done {
			continue
		}
		if len(f.Types) > 0 && !slices.Contains(f.Types, m.Type) {
			continue
		}
		if f.From != "" && m.From != f.From {
			continue
		}
		out = append(out, copyMessage(m))
		if f.Limit > 0 && len(out) >= f.Limit {
			break
		}
	}
	return out
}

// AnyUnhandledFrom reports whether any message whose sender starts with
// fromPrefix still has a recipient who has not handled it — the daemon's
// cheap "is a pump pass owed?" question, asked on every status tick.
func (s *Store) AnyUnhandledFrom(fromPrefix string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unhandled == 0 {
		return false
	}
	for _, m := range s.order {
		if strings.HasPrefix(m.From, fromPrefix) && messageUnhandled(m) {
			return true
		}
	}
	return false
}

// ListFilter narrows List. Empty fields match everything.
type ListFilter struct {
	To   string // concrete recipient the mail is addressed to; "" = any
	From string // exact sender; "" = any
	// UnhandledOnly keeps only messages with an outstanding recipient —
	// for To when To is set, for any recipient when it is not.
	UnhandledOnly bool
	Since         time.Duration // only mail created within this window; 0 = no bound
	Limit         int           // 0 = no limit
}

// List returns stored mail matching f, oldest first. It never marks
// anything handled — the read-only side for coordinators, humans and
// `af mail list`.
func (s *Store) List(f ListFilter) []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	var cutoff time.Time
	if f.Since > 0 {
		cutoff = s.now().Add(-f.Since)
	}
	out := []Message{}
	for _, m := range s.order {
		if f.To != "" && !slices.Contains(m.Recipients, f.To) {
			continue
		}
		if f.From != "" && m.From != f.From {
			continue
		}
		if f.UnhandledOnly {
			if f.To != "" {
				if _, done := m.HandledAt[f.To]; done {
					continue
				}
			} else if !messageUnhandled(m) {
				continue
			}
		}
		if !cutoff.IsZero() && m.CreatedAt.Before(cutoff) {
			continue
		}
		out = append(out, copyMessage(m))
		if f.Limit > 0 && len(out) >= f.Limit {
			break
		}
	}
	return out
}

// Get returns one stored message by id.
func (s *Store) Get(id string) (Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.byID[id]
	if !ok {
		return Message{}, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	return copyMessage(m), nil
}

// CompactResult reports what one compaction did.
type CompactResult struct {
	MessagesKept    int
	MessagesDropped int
}

// Compact rewrites the log atomically — temp file plus rename through
// config.AtomicWriteFileRefusingLink, the same shape as the event queue's
// compaction — keeping every message that is either unhandled for at least
// one recipient (whatever its age: mail is never deleted unread) or
// younger than retention. A message every recipient has handled that is
// older than retention is dropped along with its ack events.
//
// Kept messages are rewritten with their handled/nudged events folded back
// into the same event kinds, so the compacted file stays a valid log for a
// fresh Open — not a different format. Corrupt lines the index skipped do
// not survive compaction either.
func (s *Store) Compact(retention time.Duration) (CompactResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cutoff := s.now().Add(-retention)
	var buf bytes.Buffer
	var kept []*Message
	res := CompactResult{}
	answers := s.answerIndexLocked()
	keptIDs := map[string]bool{}
	for _, m := range s.order {
		// A structured question and its settling answer survive whatever
		// their age: open, the asker is still polling; answered, the pair is
		// the session's history, kept forever (#8448, keepForQuestion).
		if !messageUnhandled(m) && m.CreatedAt.Before(cutoff) && !keepForQuestion(m, answers, keptIDs) {
			res.MessagesDropped++
			continue
		}
		kept = append(kept, m)
		keptIDs[m.ID] = true
		res.MessagesKept++
		line, err := json.Marshal(messageEvent{
			V: logVersion, Kind: kindMessage,
			ID: m.ID, From: m.From, To: m.To, Recipients: m.Recipients,
			Type: m.Type, Subject: m.Subject, Body: m.Body,
			ReplyTo: m.ReplyTo, Payload: m.Payload, CreatedAt: m.CreatedAt,
			NoWake: m.NoWake,
		})
		if err != nil {
			return res, fmt.Errorf("marshal mail message %s during compaction: %w", m.ID, err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
		// Ack events go out in sorted-recipient order so the compacted file
		// is deterministic for the same index contents.
		for _, r := range slices.Sorted(maps.Keys(m.HandledAt)) {
			ack, _ := json.Marshal(recipientEvent{V: logVersion, Kind: kindHandled, ID: m.ID, Recipient: r, At: m.HandledAt[r]})
			buf.Write(ack)
			buf.WriteByte('\n')
		}
		for _, r := range slices.Sorted(maps.Keys(m.NudgedAt)) {
			ack, _ := json.Marshal(recipientEvent{V: logVersion, Kind: kindNudged, ID: m.ID, Recipient: r, At: m.NudgedAt[r]})
			buf.Write(ack)
			buf.WriteByte('\n')
		}
		for _, r := range slices.Sorted(maps.Keys(m.FlaggedAt)) {
			ack, _ := json.Marshal(recipientEvent{V: logVersion, Kind: kindFlagged, ID: m.ID, Recipient: r, At: m.FlaggedAt[r]})
			buf.Write(ack)
			buf.WriteByte('\n')
		}
	}
	// Dispatch records ride along unconditionally: they are few and small,
	// and the open set plus notice marks are the once-per-dispatch dedupe a
	// rewrite must never drop.
	if err := s.rewriteDispatchEvents(&buf); err != nil {
		return res, err
	}

	if err := config.AtomicWriteFileRefusingLink(s.path, buf.Bytes(), 0o600); err != nil {
		return res, err
	}
	s.size = int64(buf.Len())
	s.order = kept
	s.byID = make(map[string]*Message, len(kept))
	s.skipped = 0 // the file now holds exactly the index: unusable lines are gone
	// The rewrite produces a fresh boundary-clean, fsynced file: any torn
	// tail or unconfirmed write behind it is repaired by construction.
	s.writeBlocked = nil
	s.unsynced = false
	for _, m := range kept {
		s.byID[m.ID] = m
	}
	s.recountUnhandledLocked()
	return res, nil
}

// UnhandledCount reports how many stored messages still have at least one
// recipient who has not handled them, across every mailbox in the store.
func (s *Store) UnhandledCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unhandled
}

// UnhandledCountFor reports how many messages recipient has not handled —
// the count MaxUnhandledMessages refuses sends to that mailbox against.
func (s *Store) UnhandledCountFor(recipient string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unhandledBy[recipient]
}

// recountUnhandledLocked rebuilds the total and per-mailbox counts from the
// index: at load and after a compaction replaces it.
func (s *Store) recountUnhandledLocked() {
	s.unhandled = 0
	s.unhandledBy = make(map[string]int)
	for _, m := range s.order {
		if messageUnhandled(m) {
			s.unhandled++
		}
		for _, r := range distinctRecipients(m.Recipients) {
			if _, done := m.HandledAt[r]; !done {
				s.unhandledBy[r]++
			}
		}
	}
}

// decUnhandledByLocked takes one message off recipient's count.
func (s *Store) decUnhandledByLocked(recipient string) {
	if s.unhandledBy[recipient] <= 1 {
		delete(s.unhandledBy, recipient)
		return
	}
	s.unhandledBy[recipient]--
}

// distinctRecipients returns rs without repeats, in first-seen order: a
// message names each mailbox once for counting, however its list was built.
func distinctRecipients(rs []string) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

// SkippedLines reports how many log lines load could not use — corrupt
// records, unknown versions or kinds, and ack events for messages or
// recipients that are not there. It is observability, not a retry signal:
// skipped lines stay skipped until a compaction drops them for good.
func (s *Store) SkippedLines() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.skipped
}

// messageUnhandled reports whether any recipient of m has not handled it.
func messageUnhandled(m *Message) bool {
	for _, r := range m.Recipients {
		if _, done := m.HandledAt[r]; !done {
			return true
		}
	}
	return false
}

// copyMessage returns a detached copy: the index's maps and slices stay
// private, so a caller mutating a returned message can never race the
// store or corrupt it.
func copyMessage(m *Message) Message {
	c := *m
	c.Recipients = slices.Clone(m.Recipients)
	c.Payload = bytes.Clone(m.Payload)
	c.HandledAt = maps.Clone(m.HandledAt)
	c.NudgedAt = maps.Clone(m.NudgedAt)
	c.FlaggedAt = maps.Clone(m.FlaggedAt)
	return c
}

// ackMap returns the per-recipient map a recipient event kind folds into.
func (m *Message) ackMap(kind string) *map[string]time.Time {
	switch kind {
	case kindNudged:
		return &m.NudgedAt
	case kindFlagged:
		return &m.FlaggedAt
	}
	return &m.HandledAt
}
