package mail

import "github.com/sachiniyer/agent-factory/config"

// ReadUnhandledCounts reads a mail directory's log without writing anything
// and returns, per recipient mailbox, how many messages that recipient has
// not handled — the count MaxUnhandledMessages caps. It is for readers
// outside the daemon (af doctor): no lock, no directory creation, no fsync,
// and a torn final line is skipped rather than truncated, since it may be an
// append the daemon has not finished. The counting is load's own, so it
// matches what the daemon counts. A missing directory or log is an empty
// store; a symlink at the log's path is refused, as Open refuses it.
//
// Cost: one sequential read of mail.jsonl, with the decoded messages held in
// memory until it returns — on a 60 MB log about a second and 100 MB live,
// for a moment, which a one-shot CLI can afford (#8842).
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
