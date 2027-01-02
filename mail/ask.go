package mail

// Structured questions (#8448, `af ask`). A question is a stored message of
// TypeQuestion whose payload is a QuestionPayload; its answer is a message of
// TypeAnswer whose payload is an AnswerPayload and whose reply_to names the
// question. Nothing new goes on disk: a question and its answer are two
// ordinary "message" events, so an older daemon reading this log sees two
// valid mail messages and a reader of `af mail list` sees them too.
//
// What this file adds over plain mail:
//   - typed payloads and their validation (ValidateQuestion, ValidateAnswer),
//     pure functions the daemon calls before storing anything;
//   - AppendAnswer, which checks "is this question still open?" and appends
//     the answer under one store lock, so two answers racing each other can
//     never both land — the first one wins and the second is refused with
//     ErrAlreadyAnswered;
//   - Questions, the open/answered view the ask verbs read;
//   - a compaction rule: a structured question and its settling answer are
//     never compacted away, whatever their age or handled state — open, the
//     asker is still polling; answered, the pair is the session's history.

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sachiniyer/agent-factory/log"
)

// Bounds on a question and its answer. Lengths count runes, so a non-English
// question gets the same room as an English one; the store's 8 KiB payload
// cap still applies on top as the hard byte bound.
const (
	MinQuestionOptions   = 1
	MaxQuestionOptions   = 8
	MaxQuestionTextRunes = 1000
	MaxQuestionHeader    = 40 // longer headers are cut to this, ending in …
	MaxOptionLabelRunes  = 80
	MaxOptionDescRunes   = 300
	MaxAnswerTextRunes   = 2000
)

// Typed refusals the daemon maps onto its documented statuses.
var (
	// ErrInvalidQuestion covers every malformed question: option count,
	// duplicate labels, lengths, control characters.
	ErrInvalidQuestion = errors.New("invalid question")
	// ErrInvalidAnswer covers an answer that does not fit its question: an
	// unknown choice, several choices to a single-choice question, free text
	// where the question allows none, or nothing at all.
	ErrInvalidAnswer = errors.New("invalid answer")
	// ErrNotQuestion refuses an answer whose reply_to is a message that is
	// not a question.
	ErrNotQuestion = errors.New("mail message is not a question")
	// ErrAlreadyAnswered refuses a second answer. The first answer stands.
	ErrAlreadyAnswered = errors.New("question is already answered")
)

// QuestionOption is one choice offered to the answerer.
type QuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// QuestionPayload is a question message's payload.
type QuestionPayload struct {
	Question string           `json:"question"`
	Header   string           `json:"header,omitempty"`
	Options  []QuestionOption `json:"options"`
	// Multi lets the answerer pick more than one option.
	Multi bool `json:"multi"`
	// AllowOther lets the answerer reply with free text instead of, or (for a
	// multi question) as well as, the listed options.
	AllowOther bool `json:"allow_other"`
	// FromSessionID is the asking session's stable id, stamped by the daemon
	// (#8668); empty for the human and on questions stored before it existed.
	// It rides the payload, not the message, so an older daemon keeps it
	// verbatim through compaction and ignores it on read.
	FromSessionID string `json:"from_session_id,omitempty"`
}

// AnswerPayload is an answer message's payload. Choices are option labels
// exactly as the question spelled them; Text is the free-text "other".
type AnswerPayload struct {
	Choices []string `json:"choices"`
	Text    string   `json:"text,omitempty"`
}

// ValidateQuestion normalizes q in place (trims whitespace around every
// field) and checks it against the bounds. A refusal wraps
// ErrInvalidQuestion and says what to change.
func ValidateQuestion(q *QuestionPayload) error {
	q.Question = strings.TrimSpace(q.Question)
	q.Header = strings.TrimSpace(q.Header)
	if q.Question == "" {
		return fmt.Errorf("%w: the question text is empty — pass --question", ErrInvalidQuestion)
	}
	if n := utf8.RuneCountInString(q.Question); n > MaxQuestionTextRunes {
		return fmt.Errorf("%w: the question is %d characters; the limit is %d — put the detail in a file and reference its path", ErrInvalidQuestion, n, MaxQuestionTextRunes)
	}
	if hasControlExceptNewline(q.Question) {
		return fmt.Errorf("%w: the question contains control characters (only newlines and tabs are allowed)", ErrInvalidQuestion)
	}
	// The header is a chip, not content: a long one is cut to fit rather
	// than refused, so an agent's slightly-too-long chip never costs it the
	// question.
	if strings.IndexFunc(q.Header, unicode.IsControl) >= 0 {
		return fmt.Errorf("%w: the header must be a single line with no control characters", ErrInvalidQuestion)
	}
	if r := []rune(q.Header); len(r) > MaxQuestionHeader {
		q.Header = strings.TrimSpace(string(r[:MaxQuestionHeader-1])) + "…"
	}
	if n := len(q.Options); n < MinQuestionOptions || n > MaxQuestionOptions {
		return fmt.Errorf("%w: a question takes %d to %d options, got %d", ErrInvalidQuestion, MinQuestionOptions, MaxQuestionOptions, n)
	}
	seen := make(map[string]string, len(q.Options))
	for i := range q.Options {
		o := &q.Options[i]
		o.Label = strings.TrimSpace(o.Label)
		o.Description = strings.TrimSpace(o.Description)
		if o.Label == "" {
			return fmt.Errorf("%w: option %d has an empty label", ErrInvalidQuestion, i+1)
		}
		if err := singleLineField(fmt.Sprintf("option %q label", o.Label), o.Label, MaxOptionLabelRunes); err != nil {
			return err
		}
		if err := singleLineField(fmt.Sprintf("option %q description", o.Label), o.Description, MaxOptionDescRunes); err != nil {
			return err
		}
		// Labels are matched exactly when answered, but two labels that differ
		// only in case would read as the same choice to a human, so uniqueness
		// is case-insensitive.
		key := strings.ToLower(o.Label)
		if prev, dup := seen[key]; dup {
			return fmt.Errorf("%w: options %q and %q have the same label — labels must be unique", ErrInvalidQuestion, prev, o.Label)
		}
		seen[key] = o.Label
	}
	return nil
}

// ValidateAnswer normalizes a in place and checks it against its question:
// every choice is one of the question's labels, a single-choice question gets
// at most one, free text needs allow_other, and an answer says something.
func ValidateAnswer(q QuestionPayload, a *AnswerPayload) error {
	a.Text = strings.TrimSpace(a.Text)
	choices := make([]string, 0, len(a.Choices))
	for _, c := range a.Choices {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if slices.Contains(choices, c) {
			return fmt.Errorf("%w: %q is chosen twice", ErrInvalidAnswer, c)
		}
		choices = append(choices, c)
	}
	a.Choices = choices
	if len(a.Choices) == 0 && a.Text == "" {
		return fmt.Errorf("%w: pick an option with --choice%s", ErrInvalidAnswer, otherHint(q))
	}
	labels := make([]string, len(q.Options))
	for i, o := range q.Options {
		labels[i] = o.Label
	}
	for _, c := range a.Choices {
		if !slices.Contains(labels, c) {
			return fmt.Errorf("%w: %q is not one of the options (%s)%s", ErrInvalidAnswer, c, quoteList(labels), otherHint(q))
		}
	}
	if !q.Multi && len(a.Choices) > 1 {
		return fmt.Errorf("%w: this question takes one choice, got %d", ErrInvalidAnswer, len(a.Choices))
	}
	if a.Text != "" {
		if !q.AllowOther {
			return fmt.Errorf("%w: this question does not accept free text — pick one of %s", ErrInvalidAnswer, quoteList(labels))
		}
		if !q.Multi && len(a.Choices) > 0 {
			return fmt.Errorf("%w: this question takes one answer — pass either --choice or --text, not both", ErrInvalidAnswer)
		}
		if n := utf8.RuneCountInString(a.Text); n > MaxAnswerTextRunes {
			return fmt.Errorf("%w: the text is %d characters; the limit is %d", ErrInvalidAnswer, n, MaxAnswerTextRunes)
		}
		if hasControlExceptNewline(a.Text) {
			return fmt.Errorf("%w: the text contains control characters (only newlines and tabs are allowed)", ErrInvalidAnswer)
		}
	}
	return nil
}

func otherHint(q QuestionPayload) string {
	if q.AllowOther {
		return ", or answer in your own words with --text"
	}
	return ""
}

func quoteList(labels []string) string {
	q := make([]string, len(labels))
	for i, l := range labels {
		q[i] = fmt.Sprintf("%q", l)
	}
	return strings.Join(q, ", ")
}

func singleLineField(name, v string, maxRunes int) error {
	if strings.IndexFunc(v, unicode.IsControl) >= 0 {
		return fmt.Errorf("%w: the %s must be a single line with no control characters", ErrInvalidQuestion, name)
	}
	if n := utf8.RuneCountInString(v); n > maxRunes {
		return fmt.Errorf("%w: the %s is %d characters; the limit is %d", ErrInvalidQuestion, name, n, maxRunes)
	}
	return nil
}

func hasControlExceptNewline(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\t'
	}) >= 0
}

// QuestionSummary is the one line a question shows as: its header when it has
// one, else the first line of the question text. It is the subject the
// question message is stored with and the attention reason the asker raises.
func QuestionSummary(q QuestionPayload) string {
	if q.Header != "" {
		return q.Header
	}
	first, _, _ := strings.Cut(q.Question, "\n")
	return strings.TrimSpace(first)
}

// DecodeQuestion reads a question message's payload. A message that is not a
// question, or whose payload does not decode, is ErrNotQuestion.
func DecodeQuestion(m Message) (QuestionPayload, error) {
	var q QuestionPayload
	if m.Type != TypeQuestion {
		return q, fmt.Errorf("%w: %s is a %s message", ErrNotQuestion, m.ID, m.Type)
	}
	if err := json.Unmarshal(m.Payload, &q); err != nil || q.Question == "" || len(q.Options) == 0 {
		// A question stored as plain mail of type `question` (SendMail
		// accepts the type without question-specific validation) carries no
		// structured payload; it cannot be answered through the ask verbs.
		return q, fmt.Errorf("%w: %s has no structured question payload — reply to it with af mail send --reply-to", ErrNotQuestion, m.ID)
	}
	return q, nil
}

// DecodeAnswer reads an answer message's payload.
func DecodeAnswer(m Message) (AnswerPayload, error) {
	var a AnswerPayload
	if len(m.Payload) == 0 {
		return a, fmt.Errorf("answer %s has no structured payload", m.ID)
	}
	if err := json.Unmarshal(m.Payload, &a); err != nil {
		return a, fmt.Errorf("answer %s has an unreadable payload: %w", m.ID, err)
	}
	if a.Choices == nil {
		a.Choices = []string{}
	}
	return a, nil
}

// QuestionState is a question and, once answered, its answer.
type QuestionState struct {
	Question Message
	// Answer is the first answer stored for the question; nil while open.
	Answer *Message
}

// answerIndexLocked maps each question id to its first stored answer. Caller
// holds s.mu. An answer only counts when its sender is a recipient of the
// question — the daemon never stores anything else, so this only guards
// against a hand-edited log, and the earliest such answer wins, which is
// exactly the order AppendAnswer enforces.
func (s *Store) answerIndexLocked() map[string]*Message {
	out := map[string]*Message{}
	for _, m := range s.order {
		if m.Type != TypeAnswer || m.ReplyTo == "" {
			continue
		}
		if _, have := out[m.ReplyTo]; have {
			continue
		}
		q, ok := s.byID[m.ReplyTo]
		if !ok || !countsAsAnswer(q, m) {
			continue
		}
		out[m.ReplyTo] = m
	}
	return out
}

// Question returns one question and its answer, if any.
func (s *Store) Question(id string) (QuestionState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.byID[id]
	if !ok {
		return QuestionState{}, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	if m.Type != TypeQuestion {
		return QuestionState{}, fmt.Errorf("%w: %s is a %s message", ErrNotQuestion, id, m.Type)
	}
	st := QuestionState{Question: copyMessage(m)}
	if a := s.firstAnswerLocked(id); a != nil {
		c := copyMessage(a)
		st.Answer = &c
	}
	return st, nil
}

// firstAnswerLocked is answerIndexLocked for one question. Caller holds s.mu.
func (s *Store) firstAnswerLocked(id string) *Message {
	q, ok := s.byID[id]
	if !ok {
		return nil
	}
	for _, m := range s.order {
		if m.Type == TypeAnswer && m.ReplyTo == id && countsAsAnswer(q, m) {
			return m
		}
	}
	return nil
}

// countsAsAnswer reports whether a is a valid structured answer to q: q is a
// structured question, a comes from one of q's recipients, and a's payload
// decodes and fits q (ValidateAnswer). Only such a message settles the
// question. A plain mail of type `answer` with reply_to the question — which
// SendMail accepts without question-specific validation — is ordinary mail
// here: it neither answers the question nor blocks the validated answer
// AppendAnswer stores, so it can never leave a question that reads as
// answered yet cannot be shown (Codex on #8515).
func countsAsAnswer(q, a *Message) bool {
	if a.Type != TypeAnswer || !slices.Contains(q.Recipients, a.From) {
		return false
	}
	qp, err := DecodeQuestion(*q)
	if err != nil {
		return false
	}
	ap, err := DecodeAnswer(*a)
	if err != nil {
		return false
	}
	return ValidateAnswer(qp, &ap) == nil
}

// QuestionFilter narrows Questions. A question matches Party when Party asked
// it or is among its recipients; "" matches every question.
type QuestionFilter struct {
	Party string
	// From keeps only questions From asked; "" keeps every asker.
	From string
	// Since keeps only questions created at or after it; zero keeps all.
	Since time.Time
	// FromSessionID keeps only questions that session asked (#8668). A
	// question stamped with an asker id matches on the id alone, whatever its
	// title or time, so it follows a renamed session and never shows on a
	// later holder of the title. An unstamped question falls back to From and
	// Since, and matches nothing when From is empty.
	FromSessionID string
	// Open and Answered select by state; both false means both states.
	Open     bool
	Answered bool
}

// Questions returns the stored questions matching f, oldest first.
func (s *Store) Questions(f QuestionFilter) []QuestionState {
	s.mu.Lock()
	defer s.mu.Unlock()
	answers := s.answerIndexLocked()
	out := []QuestionState{}
	for _, m := range s.order {
		if m.Type != TypeQuestion {
			continue
		}
		if f.Party != "" && m.From != f.Party && !slices.Contains(m.Recipients, f.Party) {
			continue
		}
		if q, _ := DecodeQuestion(*m); !f.MatchesAsker(m.From, q.FromSessionID, m.CreatedAt) {
			continue
		}
		a := answers[m.ID]
		if f.Open != f.Answered {
			if f.Open && a != nil || f.Answered && a == nil {
				continue
			}
		}
		st := QuestionState{Question: copyMessage(m)}
		if a != nil {
			c := copyMessage(a)
			st.Answer = &c
		}
		out = append(out, st)
	}
	return out
}

// MatchesAsker reports whether a question asked by title from, session id
// sessionID ("" when unstamped) at time at passes f's asker filters: From,
// Since and FromSessionID. Every surface that re-checks a list applies this
// one rule.
func (f QuestionFilter) MatchesAsker(from, sessionID string, at time.Time) bool {
	if f.FromSessionID != "" {
		if sessionID != "" {
			return sessionID == f.FromSessionID
		}
		if f.From == "" {
			return false
		}
	}
	return (f.From == "" || from == f.From) && (f.Since.IsZero() || !at.Before(f.Since))
}

// AppendAnswer stores m — an answer whose ReplyTo names a question — only if
// the question exists, is a question, has m.From among its recipients, and has
// no answer yet. The check and the append run under one lock, so of two
// racing answers exactly one lands; the loser gets ErrAlreadyAnswered and the
// first answer stands. In the same critical section the question is marked
// handled for the answerer: answering it IS handling it, and the mark keeps an
// answered question from counting against the unhandled cap. The mark is best
// effort — the stored answer is the receipt — so a failed mark is logged, not
// returned: the answer must never be reported as refused once it landed.
func (s *Store) AppendAnswer(m Message) (Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q, ok := s.byID[m.ReplyTo]
	switch {
	case m.ReplyTo == "" || !ok:
		return Message{}, fmt.Errorf("%w: %q", ErrNotFound, m.ReplyTo)
	case q.Type != TypeQuestion:
		return Message{}, fmt.Errorf("%w: %s is a %s message", ErrNotQuestion, q.ID, q.Type)
	case !slices.Contains(q.Recipients, m.From):
		return Message{}, fmt.Errorf("%w: %q on question %s", ErrNotRecipient, m.From, q.ID)
	}
	m.Type = TypeAnswer
	if !countsAsAnswer(q, &m) {
		return Message{}, fmt.Errorf("%w: the payload is not a structured answer that fits question %s", ErrInvalidAnswer, q.ID)
	}
	if prev := s.firstAnswerLocked(q.ID); prev != nil {
		return Message{}, fmt.Errorf("%w: %s was answered by %s at %s", ErrAlreadyAnswered, q.ID, prev.From, prev.CreatedAt.Format(time.RFC3339))
	}
	m.Type = TypeAnswer
	stored, err := s.appendMessageLocked(m)
	if stored.ID == "" {
		return Message{}, err
	}
	if merr := s.markAckLocked(q.ID, m.From, kindHandled); merr != nil {
		log.WarningLog.Printf("mail store %s: answer %s stored, but marking question %s handled failed: %v", s.dir, stored.ID, q.ID, merr)
	}
	return stored, err
}

// keepForQuestion is the compaction keep rule for questions and answers,
// applied on top of the ordinary one (unhandled, or younger than the
// retention window). A structured question and its answer are kept forever
// (owner decision 2026-12-17: the answered-question history is per session
// and kept indefinitely):
//   - a structured question is kept whatever its age or state — open, its
//     asker is still polling; answered, it is the session's history;
//   - the answer that settled it (the first counting answer, answers[qid]) is
//     kept while its question is (keptIDs holds the ids kept so far; a
//     question precedes its answers in creation order), so the pair is always
//     kept together and the question never reads as open again.
//
// Everything else compacts on the ordinary rule: a plain type-`question` mail
// sent through SendMail (no structured payload, nothing can ever answer it),
// and a plain type-`answer` reply that is not the question's settling answer.
//
// Kept pairs do not count against MaxUnhandledMessages: the cap counts only
// messages a recipient has not handled, and keeping a handled message does not
// make it unhandled.
//
// answers is the index built once for the whole pass.
func keepForQuestion(m *Message, answers map[string]*Message, keptIDs map[string]bool) bool {
	switch m.Type {
	case TypeQuestion:
		_, err := DecodeQuestion(*m)
		return err == nil
	case TypeAnswer:
		return answers[m.ReplyTo] == m && keptIDs[m.ReplyTo]
	}
	return false
}
