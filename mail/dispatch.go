package mail

// The dispatch record (#8235 PR 4): one tracked piece of work a session owes
// its report_to. A dispatch opens when a session is created with a prompt by
// another session or a task, when a live session receives a send-prompt from
// another session or a task, or when the worker's report_to mails it a new
// brief (lane reuse). af mail done/failed/blocked closes it. The daemon's poll
// reads the open set to send the two notices: "ended without reporting" (the
// session died holding an open dispatch) and "idle without done" (still idle
// past the notice window).
//
// Dispatches live in the same mail.jsonl log as messages — same fsync-before-
// ack durability, same torn-tail recovery, same single-writer rule — as three
// more event kinds an older daemon skips and a compaction folds back:
//
//	{"v":1,"kind":"dispatch_open","id":"01JD…","session_id":"…",
//	 "title":"w1","report_to":"coord","via":"create","at":"…"}
//	{"v":1,"kind":"dispatch_end","id":"01JD…","finish":"done",
//	 "message_id":"01JC…","at":"…"}
//	{"v":1,"kind":"dispatch_notice","id":"01JD…","notice":"ended",
//	 "message_id":"01JC…","at":"…"}
//
// The once-per-dispatch notice rule is durable here, not in memory: the
// notice events are the dedupe record, so a restarted daemon never resends
// one it already wrote.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Event kinds the dispatch record adds to the log.
const (
	kindDispatchOpen   = "dispatch_open"
	kindDispatchEnd    = "dispatch_end"
	kindDispatchNotice = "dispatch_notice"
)

// DispatchVia records which open edge created a dispatch.
const (
	DispatchViaCreate     = "create"
	DispatchViaSendPrompt = "send-prompt"
	DispatchViaBrief      = "brief"
)

// The two bookkeeping closes a dispatch_end can carry alongside a worker's
// done/failed/blocked — spelled separately so a worker's finish is never
// confused with the close that records re-dispatch or the ended notice.
const (
	// DispatchFinishSuperseded closes a dispatch displaced by a new brief —
	// the lane was reused, not abandoned, so no ended notice ever fires on it.
	DispatchFinishSuperseded = "superseded"
	// DispatchFinishEnded closes a dispatch whose "ended without reporting"
	// notice the daemon already sent — the close doubles as the dedupe record.
	DispatchFinishEnded = "ended"
)

// DispatchNotice names the daemon notices one dispatch may receive, each at
// most once ever.
const (
	DispatchNoticeEnded = "ended"
	DispatchNoticeIdle  = "idle"
)

// Dispatch is one tracked work item: the session the work was given to, the
// address its completion reports to (snapshotted at open — a reparent lands
// in a later milestone), which edge opened it, and the durable marks for its
// close and the two notices. A dispatch with a zero ClosedAt is OPEN — the
// set the poll's notice sweep reads.
type Dispatch struct {
	ID        string    `json:"id"`
	SessionID string    `json:"session_id"`
	Title     string    `json:"title"`
	ReportTo  string    `json:"report_to"`
	Via       string    `json:"via"`
	OpenedAt  time.Time `json:"opened_at"`
	ClosedAt  time.Time `json:"closed_at,omitzero"`
	// Finish is how the dispatch closed: a worker's done/failed/blocked, or
	// the bookkeeping spellings superseded and ended. Empty while open.
	Finish string `json:"finish,omitempty"`
	// FinishMessageID is the done/failed/blocked message that closed it, or
	// the daemon's ended-notice message for an "ended" close.
	FinishMessageID string `json:"finish_message_id,omitempty"`
	// EndedNoticeID and IdleNoticeID are the message ids of the daemon
	// notices already sent for this dispatch — set once, never cleared: the
	// once-per-dispatch record a restart must not lose.
	EndedNoticeID string    `json:"ended_notice_id,omitempty"`
	EndedNoticeAt time.Time `json:"ended_notice_at,omitzero"`
	IdleNoticeID  string    `json:"idle_notice_id,omitempty"`
	IdleNoticeAt  time.Time `json:"idle_notice_at,omitzero"`
}

// Open reports whether the dispatch still has no recorded close.
func (d Dispatch) Open() bool { return d.ClosedAt.IsZero() }

// dispatchEvent is the on-disk shape of all three dispatch kinds: open
// carries the record itself, end the close, notice one daemon notice mark.
type dispatchEvent struct {
	V         int       `json:"v"`
	Kind      string    `json:"kind"`
	ID        string    `json:"id"`
	SessionID string    `json:"session_id,omitempty"`
	Title     string    `json:"title,omitempty"`
	ReportTo  string    `json:"report_to,omitempty"`
	Via       string    `json:"via,omitempty"`
	Finish    string    `json:"finish,omitempty"`
	MessageID string    `json:"message_id,omitempty"`
	Notice    string    `json:"notice,omitempty"`
	At        time.Time `json:"at"`
}

// applyDispatchEvent folds one dispatch line into the index. Anything the
// line cannot be — a missing id, an open for an already-recorded dispatch,
// an end/notice for one that is not open — is skipped and counted like any
// other unusable line.
func (s *Store) applyDispatchEvent(line []byte) {
	var ev dispatchEvent
	if err := json.Unmarshal(line, &ev); err != nil || ev.ID == "" || ev.At.IsZero() {
		s.skipped++
		return
	}
	switch ev.Kind {
	case kindDispatchOpen:
		if ev.SessionID == "" || ev.Title == "" || ev.ReportTo == "" {
			s.skipped++
			return
		}
		if _, dup := s.dispatches[ev.ID]; dup {
			s.skipped++
			return
		}
		d := &Dispatch{
			ID: ev.ID, SessionID: ev.SessionID, Title: ev.Title,
			ReportTo: ev.ReportTo, Via: ev.Via, OpenedAt: ev.At,
		}
		s.dispatches[d.ID] = d
		s.dispatchOrder = append(s.dispatchOrder, d)
		s.openBySession[d.SessionID] = d.ID
	case kindDispatchEnd:
		d, ok := s.dispatches[ev.ID]
		if !ok || !d.Open() {
			s.skipped++
			return
		}
		d.ClosedAt = ev.At
		d.Finish = ev.Finish
		d.FinishMessageID = ev.MessageID
		if s.openBySession[d.SessionID] == d.ID {
			delete(s.openBySession, d.SessionID)
		}
	case kindDispatchNotice:
		d, ok := s.dispatches[ev.ID]
		if !ok || ev.MessageID == "" {
			s.skipped++
			return
		}
		switch ev.Notice {
		case DispatchNoticeEnded:
			if d.EndedNoticeID != "" {
				s.skipped++
				return
			}
			d.EndedNoticeID = ev.MessageID
			d.EndedNoticeAt = ev.At
		case DispatchNoticeIdle:
			if d.IdleNoticeID != "" {
				s.skipped++
				return
			}
			d.IdleNoticeID = ev.MessageID
			d.IdleNoticeAt = ev.At
		default:
			s.skipped++
		}
	default:
		s.skipped++
	}
}

// appendDispatchEvent writes and indexes one dispatch line. It shares
// appendLine's durability contract: a record that landed in full is indexed
// even when its fsync failed — the file already holds the complete line a
// later Open would load, so the index must not disagree with the file about
// what exists. applyDispatchEvent is exactly load's fold, so the write path
// and the read path can never index the same line differently.
func (s *Store) appendDispatchEvent(ev dispatchEvent) error {
	line, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("marshal dispatch %s event: %w", ev.Kind, err)
	}
	landed, werr := s.appendLine(line)
	if werr != nil && !landed {
		return werr
	}
	s.applyDispatchEvent(line)
	return werr
}

// validateDispatchOpen refuses a dispatch that cannot be tracked: the
// session needs its stable id and title for the notices, and report_to must
// be a concrete recipient the daemon can mail without an expansion step.
func validateDispatchOpen(d Dispatch) error {
	switch {
	case d.SessionID == "":
		return fmt.Errorf("%w: a dispatch needs the session's stable id", ErrInvalidAddress)
	case d.Title == "":
		return fmt.Errorf("%w: a dispatch needs the session title", ErrInvalidAddress)
	case d.Via == "":
		return fmt.Errorf("%w: a dispatch names which edge opened it", ErrInvalidAddress)
	}
	return ValidateRecipient(d.ReportTo)
}

// OpenDispatch records a new dispatch for the session — idempotently: a
// session already holding an open dispatch is still mid-job, so the call
// returns that dispatch with opened=false rather than displacing it (create
// and send-prompt opens). A caller that means "a new brief arrived" uses
// Redispatch, which supersedes the old one.
//
// The store stamps id and opened_at itself.
func (s *Store) OpenDispatch(d Dispatch) (stored Dispatch, opened bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validateDispatchOpen(d); err != nil {
		return Dispatch{}, false, err
	}
	if id, ok := s.openBySession[d.SessionID]; ok {
		return *s.dispatches[id], false, nil
	}
	stored, err = s.recordDispatchOpen(d)
	return stored, err == nil, err
}

// Redispatch records a new dispatch AND supersedes any one still open on
// the session — the report_to's new brief is a re-dispatch, so the lane's
// previous open item is closed as superseded rather than left to notice as
// if the worker had vanished. The close is written first: a crash between
// the two appends loses the reopen (the worker's next finish then reports
// no open dispatch) rather than leaving two opens that must later race to
// close.
func (s *Store) Redispatch(d Dispatch) (Dispatch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.redispatchLocked(d)
}

// redispatchLocked is Redispatch under a caller-held s.mu.
func (s *Store) redispatchLocked(d Dispatch) (Dispatch, error) {
	if err := validateDispatchOpen(d); err != nil {
		return Dispatch{}, err
	}
	if id, ok := s.openBySession[d.SessionID]; ok {
		closed, err := s.recordDispatchClose(s.dispatches[id], DispatchFinishSuperseded, "")
		if err != nil && closed.Open() {
			// The supersede did NOT land — writing the reopen now would leave
			// two opens racing to close on the next replay, so the old record
			// stands and the error reports.
			return Dispatch{}, err
		}
		// A landed-but-unsynced supersede IS already applied: the reopen may
		// proceed, and its own durability verdict reports normally (Codex on
		// #8254 — an early return here stranded the close without its open).
	}
	return s.recordDispatchOpen(d)
}

func (s *Store) recordDispatchOpen(d Dispatch) (Dispatch, error) {
	now := s.now()
	id, err := newID(now)
	if err != nil {
		return Dispatch{}, fmt.Errorf("generate dispatch id: %w", err)
	}
	d.ID = id
	d.OpenedAt = now.UTC()
	if err := s.appendDispatchEvent(dispatchEvent{
		V: logVersion, Kind: kindDispatchOpen, ID: d.ID,
		SessionID: d.SessionID, Title: d.Title, ReportTo: d.ReportTo,
		Via: d.Via, At: d.OpenedAt,
	}); err != nil {
		return Dispatch{}, err
	}
	return *s.dispatches[d.ID], nil
}

// FinishDispatch closes the session's open dispatch as one of the worker's
// finish types (done/failed/blocked), recording the closing message's id.
// opened=false and nil error when the session holds no open dispatch — a
// finish after a supersede or an ended close reports nothing to close.
func (s *Store) FinishDispatch(sessionID, finish, messageID string) (Dispatch, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.openBySession[sessionID]
	if !ok {
		return Dispatch{}, false, nil
	}
	d, err := s.recordDispatchClose(s.dispatches[id], finish, messageID)
	return d, err == nil, err
}

// CloseDispatch closes one dispatch BY ITS ID — the sweep's close: a
// re-dispatch may already have put a newer open dispatch on the same
// session, and closing by session would retire the wrong one. closed=false
// and nil error when the id is unknown or already closed.
func (s *Store) CloseDispatch(dispatchID, finish, messageID string) (Dispatch, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.dispatches[dispatchID]
	if !ok || !d.Open() {
		return Dispatch{}, false, nil
	}
	closed, err := s.recordDispatchClose(d, finish, messageID)
	return closed, err == nil, err
}

// recordDispatchClose appends the dispatch_end event; applyDispatchEvent
// inside it marks the index's record closed — including on the
// landed-but-unsynced error return, which returns *d still closed.
func (s *Store) recordDispatchClose(d *Dispatch, finish, messageID string) (Dispatch, error) {
	at := s.now().UTC()
	err := s.appendDispatchEvent(dispatchEvent{
		V: logVersion, Kind: kindDispatchEnd, ID: d.ID,
		Finish: finish, MessageID: messageID, At: at,
	})
	return *d, err
}

// OpenDispatchForSession returns the session's open dispatch, if it holds one.
func (s *Store) OpenDispatchForSession(sessionID string) (Dispatch, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.openBySession[sessionID]
	if !ok {
		return Dispatch{}, false
	}
	return *s.dispatches[id], true
}

// OpenDispatches returns every dispatch still open, oldest first — the set
// the daemon's poll sweep watches for ended and idle-without-done.
func (s *Store) OpenDispatches() []Dispatch {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Dispatch
	for _, d := range s.dispatchOrder {
		if d.Open() {
			out = append(out, *d)
		}
	}
	return out
}

// NoteDispatchNotice durably marks that the daemon sent one notice for the
// dispatch, and reports whether this call recorded it — false means the
// notice was already sent (by this daemon or a predecessor), so the caller
// must not send a second. The mark stands alone rather than closing the
// dispatch: the ended notice additionally closes via the caller's own
// dispatch_end, while the idle notice leaves the dispatch open for the
// worker's later finish.
func (s *Store) NoteDispatchNotice(dispatchID, notice, messageID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.dispatches[dispatchID]
	if !ok {
		return false, fmt.Errorf("%w: dispatch %q", ErrNotFound, dispatchID)
	}
	switch notice {
	case DispatchNoticeEnded:
		if d.EndedNoticeID != "" {
			return false, nil
		}
	case DispatchNoticeIdle:
		if d.IdleNoticeID != "" {
			return false, nil
		}
	default:
		return false, fmt.Errorf("%w: dispatch notice %q", ErrInvalidAddress, notice)
	}
	at := s.now().UTC()
	if err := s.appendDispatchEvent(dispatchEvent{
		V: logVersion, Kind: kindDispatchNotice, ID: dispatchID,
		Notice: notice, MessageID: messageID, At: at,
	}); err != nil {
		// A landed-but-unsynced mark is still indexed (appendDispatchEvent's
		// contract): report whether the mark holds so the daemon's error
		// handling never double-reads "recorded" as "unrecorded".
		return d.noticeMarked(notice), err
	}
	return true, nil
}

// noticeMarked reports whether the index record already carries the notice —
// the read appendDispatchEvent's own fold just made current.
func (d *Dispatch) noticeMarked(notice string) bool {
	switch notice {
	case DispatchNoticeEnded:
		return d.EndedNoticeID != ""
	case DispatchNoticeIdle:
		return d.IdleNoticeID != ""
	}
	return false
}

// AppendWithDispatches appends a message AND the dispatch records that ride
// it — the re-dispatch edge's atomic form (#8235 PR 4): a brief must become
// visible to its worker only WITH its new dispatch already recorded, under
// the same lock CheckMail's read and FinishDispatch take. Otherwise a worker
// racing the gap could see the brief, call done, and finish the superseded
// dispatch (or nothing) before the new one exists. Each d supersedes its
// session's open dispatch and opens anew — Redispatch's fold, batched under
// one lock. The message lands first; a crash between it and a dispatch
// record leaves a readable brief whose supersede may lag, never an open
// dispatch for a brief that does not exist.
func (s *Store) AppendWithDispatches(m Message, ds []Dispatch) (Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, werr := s.appendMessageLocked(m)
	if werr != nil && stored.ID == "" {
		return Message{}, werr
	}
	// A landed-but-unsynced message is already in the log and index — a
	// polling worker can read it — so its dispatch records must still land:
	// returning early on the durability error would leave the new brief
	// answerable with no open dispatch behind it (Codex on #8254).
	var derr error
	for _, d := range ds {
		if _, rerr := s.redispatchLocked(d); rerr != nil && derr == nil {
			derr = rerr
		}
	}
	return stored, errors.Join(werr, derr)
}

// DispatchFinishUndelivered is the close a just-opened dispatch gets when
// the send that opened it provably never delivered — distinct from "ended"
// (the session outlives the send) and from the worker finishes: nobody was
// ever dispatched, so the record simply stops holding the lane open.
const DispatchFinishUndelivered = "undelivered"

// PublishDispatchNotice is the sweep's atomic "still the open dispatch?"
// gate (Codex on #8254): the daemon snapshots OpenDispatches() outside the
// store lock, so a finish or re-dispatch can retire the snapshot before the
// notice writes. Under s.mu this re-checks that the session's CURRENT open
// dispatch is still this id and the notice kind is still unmarked — then
// appends the notice message and records its mark in the same critical
// section FinishWithReport and AppendWithDispatches share. A stale or
// already-marked snapshot publishes nothing: false, nil error.
func (s *Store) PublishDispatchNotice(sessionID, dispatchID, notice string, m Message) (Message, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.openBySession[sessionID]
	if !ok || id != dispatchID {
		return Message{}, false, nil
	}
	d := s.dispatches[id]
	switch notice {
	case DispatchNoticeEnded, DispatchNoticeIdle:
	default:
		return Message{}, false, fmt.Errorf("%w: dispatch notice %q", ErrInvalidAddress, notice)
	}
	if d.noticeMarked(notice) {
		return Message{}, false, nil
	}
	stored, err := s.appendMessageLocked(m)
	if err != nil && stored.ID == "" {
		return Message{}, false, err
	}
	// A landed-but-unsynced notice message is already readable — skipping its
	// mark now would let every later sweep republish a duplicate (Codex on
	// #8254), so the bookkeeping continues and the durability error reports.
	at := s.now().UTC()
	werr := s.appendDispatchEvent(dispatchEvent{
		V: logVersion, Kind: kindDispatchNotice, ID: dispatchID,
		Notice: notice, MessageID: stored.ID, At: at,
	})
	if werr != nil {
		// Same landed-write contract as NoteDispatchNotice: the index fold
		// already applied what the file holds — report the mark's real state
		// so the caller never double-sends off a false "unrecorded".
		return stored, d.noticeMarked(notice), errors.Join(err, werr)
	}
	return stored, true, err
}

// FinishWithReport is the completion contract's one-lock form: it stamps
// reply_to with the session's open dispatch, appends the report, then closes
// that dispatch as `finish` carrying the report's id — all under s.mu, so
// the store's OWN refusals (validation, the unhandled cap) land BEFORE the
// close and leave the dispatch open for the worker's corrected retry. A
// session holding no open dispatch still reports — hasClosed false, reply_to
// empty.
//
// The report appends BEFORE the close on purpose: a crash after its fsync
// but inside the close leaves an open dispatch whose report exists (the
// worker finishes again and the link lands); the reverse order would close
// `done` and then risk losing the report itself, which no retry can recover.
func (s *Store) FinishWithReport(sessionID, finish string, m Message) (stored Message, closed Dispatch, hasClosed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id, ok := s.openBySession[sessionID]; ok {
		m.ReplyTo = id
	}
	stored, err = s.appendMessageLocked(m)
	if err != nil && stored.ID == "" {
		return Message{}, Dispatch{}, false, err
	}
	// A landed-but-unsynced report is already readable — the close must still
	// land with it, or the lane stays open behind a report the dispatcher
	// can already see (same rule as AppendWithDispatches).
	id, ok := s.openBySession[sessionID]
	if !ok {
		return stored, Dispatch{}, false, err
	}
	closed, cerr := s.recordDispatchClose(s.dispatches[id], finish, stored.ID)
	if cerr != nil {
		// The report is durable — a landed-but-unsynced close is already
		// indexed closed, an unlanded one stays open for the retry.
		return stored, closed, !closed.Open(), errors.Join(err, cerr)
	}
	return stored, closed, true, err
}

// rewriteDispatchEvents folds the index's dispatch records back into the
// compacted log — the same fold Compact applies to message events: every
// dispatch is rewritten as its open event plus any end and notice events
// the index carries, so the dedupe marks a restart needs survive a rewrite.
// Dispatches are few and small; unlike messages they are never dropped.
func (s *Store) rewriteDispatchEvents(buf *bytes.Buffer) error {
	write := func(ev dispatchEvent) error {
		line, err := json.Marshal(ev)
		if err != nil {
			return fmt.Errorf("marshal dispatch %s event during compaction: %w", ev.Kind, err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
		return nil
	}
	for _, d := range s.dispatchOrder {
		if err := write(dispatchEvent{
			V: logVersion, Kind: kindDispatchOpen, ID: d.ID,
			SessionID: d.SessionID, Title: d.Title, ReportTo: d.ReportTo,
			Via: d.Via, At: d.OpenedAt,
		}); err != nil {
			return err
		}
		if !d.Open() {
			if err := write(dispatchEvent{
				V: logVersion, Kind: kindDispatchEnd, ID: d.ID,
				Finish: d.Finish, MessageID: d.FinishMessageID, At: d.ClosedAt,
			}); err != nil {
				return err
			}
		}
		for _, nv := range []struct {
			notice string
			id     string
			at     time.Time
		}{
			{DispatchNoticeEnded, d.EndedNoticeID, d.EndedNoticeAt},
			{DispatchNoticeIdle, d.IdleNoticeID, d.IdleNoticeAt},
		} {
			if nv.id == "" {
				continue
			}
			if err := write(dispatchEvent{
				V: logVersion, Kind: kindDispatchNotice, ID: d.ID,
				Notice: nv.notice, MessageID: nv.id, At: nv.at,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}
