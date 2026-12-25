package mail

import "time"

// AnyUnnudgedDirect reports whether any message created at or after since and
// sent straight to one of recipients (its To is that address, not a group) is
// still unhandled and not yet nudged for it, and passes accept. A recipient
// with more than maxBacklog unhandled messages is skipped outright. It is the
// mail pump's "is a wake-on-mail pass owed?" question (#8235), asked on every
// status tick, so it holds one lock, copies nothing, and walks back from the
// newest message only as far as since: its cost is the mail of the last
// window, not the store's size. accept must only read the message.
func (s *Store) AnyUnnudgedDirect(recipients map[string]bool, since time.Time, maxBacklog int, accept func(m *Message) bool) bool {
	found, _ := s.anyUnnudgedDirect(recipients, since, maxBacklog, accept)
	return found
}

// anyUnnudgedDirect is AnyUnnudgedDirect that also reports how many messages
// it looked at, so a test can pin the walk's cost.
func (s *Store) anyUnnudgedDirect(recipients map[string]bool, since time.Time, maxBacklog int, accept func(m *Message) bool) (found bool, visited int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unhandled == 0 {
		return false, 0
	}
	eligible := make(map[string]bool, len(recipients))
	for r, ok := range recipients {
		if ok && s.unhandledBy[r] > 0 && s.unhandledBy[r] <= maxBacklog {
			eligible[r] = true
		}
	}
	if len(eligible) == 0 {
		return false, 0
	}
	// s.order is append order, and Append stamps CreatedAt from the clock
	// as it appends, so the walk stops at the first message older than
	// since. (A wall clock stepped backwards could hide a message behind an
	// older one; that mail waits for its check, as all agent mail did.)
	for i := len(s.order) - 1; i >= 0; i-- {
		m := s.order[i]
		visited++
		if m.CreatedAt.Before(since) {
			break
		}
		if !eligible[m.To] {
			continue
		}
		if _, done := m.HandledAt[m.To]; done {
			continue
		}
		if _, nudged := m.NudgedAt[m.To]; nudged {
			continue
		}
		if accept(m) {
			return true, visited
		}
	}
	return false, visited
}

// SetClockForTest makes the store stamp CreatedAt from now, so a test can put
// the mail and the code that judges its age on one clock.
func (s *Store) SetClockForTest(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = now
}
