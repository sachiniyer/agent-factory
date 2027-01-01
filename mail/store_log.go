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
	"os"
	"path/filepath"
	"slices"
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
