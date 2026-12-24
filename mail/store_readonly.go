package mail

import (
	"encoding/json"

	"github.com/sachiniyer/agent-factory/config"
)

// ReadUnhandledCounts reads a mail directory's log without writing anything
// and returns, per recipient mailbox, how many messages that recipient has
// not handled — the count MaxUnhandledMessages caps. It is for readers
// outside the daemon (af doctor): no lock, no directory creation, no fsync,
// and a torn final line is skipped rather than truncated, since it may be an
// append the daemon has not finished. The counting is load's own, so it
// matches what the daemon counts. A missing directory or log is an empty
// store; a symlink at the log's path is refused, as Open refuses it.
//
// Cost: one sequential read of mail.jsonl. Message lines decode into ids and
// recipients only (messageIdentity), so bodies are never kept; on a 60 MB
// log that is about 0.7 s and 35 MB live, against 100 MB for a full Open.
func ReadUnhandledCounts(dir string) (map[string]int, error) {
	s := newStore(dir)
	s.readOnly = true
	if err := config.RefuseManagedFileSymlink(s.path); err != nil {
		return nil, err
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s.unhandledBy, nil
}

// messageIdentity is the part of a message line the unhandled counts need
// (ReadUnhandledCounts): which message, and whose mailboxes it is in.
type messageIdentity struct {
	ID         string   `json:"id"`
	Recipients []string `json:"recipients"`
}

// decodeMessageEvent decodes a message line. A read-only store wants only
// the counts, so it decodes the lean messageIdentity and never allocates the
// body, subject or payload, which are most of a log's bytes; applyLine's
// checks are the same either way. A read-only store also leaves a torn tail
// in place (load): the reader is not the writer, and the tail may be the
// daemon's append in progress.
func (s *Store) decodeMessageEvent(line []byte) (messageEvent, error) {
	var ev messageEvent
	if !s.readOnly {
		err := json.Unmarshal(line, &ev)
		return ev, err
	}
	var lean messageIdentity
	err := json.Unmarshal(line, &lean)
	ev.ID, ev.Recipients = lean.ID, lean.Recipients
	return ev, err
}
