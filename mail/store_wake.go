package mail

// AnyUnnudgedDirect reports whether any message sent straight to one of
// recipients (its To is that address, not a group) is still unhandled and not
// yet nudged for it, and passes accept. It is the mail pump's cheap "is a
// wake-on-mail pass owed?" question (#8235), asked on every status tick, so
// it reads the index under one lock and copies nothing; accept must only
// read the message.
func (s *Store) AnyUnnudgedDirect(recipients map[string]bool, accept func(m *Message) bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unhandled == 0 || len(recipients) == 0 {
		return false
	}
	for _, m := range s.order {
		if !recipients[m.To] {
			continue
		}
		if _, done := m.HandledAt[m.To]; done {
			continue
		}
		if _, nudged := m.NudgedAt[m.To]; nudged {
			continue
		}
		if accept(m) {
			return true
		}
	}
	return false
}
