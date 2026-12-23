package daemon

import (
	"time"

	"github.com/sachiniyer/agent-factory/mail"
)

// The `af ask` routes (#8448): structured, non-blocking questions from an
// agent to the human (or, with `to`, to another session). They ride the
// mailbox — a question is a mail message of type question, an answer one of
// type answer replying to it — and follow the mail routes' identity rules
// exactly: SessionID is the caller's claimed session, nothing means `human`,
// RepoID/RepoPath scope a sessionless caller, and the asker/answerer is
// always daemon-stamped from that identity, never request-supplied.

// AskQuestionRequest stores a question. The response returns at once; the
// asker polls GetQuestion for the answer.
type AskQuestionRequest struct {
	SessionID string `json:"session_id,omitempty"`
	RepoID    string `json:"repo_id,omitempty"`
	RepoPath  string `json:"repo_path,omitempty"`
	// To is who answers: "human" (the default when empty) or a session title
	// in the caller's project. Groups are refused — a question has exactly
	// one answerer.
	To string `json:"to,omitempty"`
	// Question is the question text (required, at most 1000 characters).
	Question string `json:"question"`
	// Header is an optional short chip (at most 40 characters) shown in place
	// of the question's first line where space is tight.
	Header string `json:"header,omitempty"`
	// Options are the choices offered: 1 to 8, labels unique.
	Options []mail.QuestionOption `json:"options"`
	// Multi lets the answerer pick more than one option.
	Multi bool `json:"multi,omitempty"`
	// AllowOther lets the answerer reply in free text. `af ask` sets it
	// unless --no-other is passed; over HTTP it must be sent explicitly.
	AllowOther bool `json:"allow_other,omitempty"`
}

// AskQuestionResponse names the stored question.
type AskQuestionResponse struct {
	ID        string    `json:"id"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	CreatedAt time.Time `json:"created_at"`
	// Attention reports whether asking raised "needs you" on the asking
	// session. It is raised only for a question to human asked by a session,
	// and not over a request the daemon raised itself (a held launch dialog).
	Attention bool `json:"attention"`
	// MutationOutcome carries a landed-but-unsynced question, as on
	// SendMailResponse: the id above is real — do not re-ask (#8302).
	MutationOutcome
}

// GetQuestionRequest reads one question and its answer.
type GetQuestionRequest struct {
	SessionID string `json:"session_id,omitempty"`
	RepoID    string `json:"repo_id,omitempty"`
	RepoPath  string `json:"repo_path,omitempty"`
	// ID is the question id AskQuestion returned.
	ID string `json:"id"`
	// WaitMs holds the request until the question is answered or the wait
	// elapses (at most 30 minutes); 0 answers at once.
	WaitMs int64 `json:"wait_ms,omitempty"`
}

// GetQuestionResponse is the question as it stands.
type GetQuestionResponse = QuestionView

// ListQuestionsRequest lists questions the caller asked or must answer.
type ListQuestionsRequest struct {
	SessionID string `json:"session_id,omitempty"`
	RepoID    string `json:"repo_id,omitempty"`
	RepoPath  string `json:"repo_path,omitempty"`
	// State is "open" (the default when empty), "answered", or "all".
	State string `json:"state,omitempty"`
	// AllProjects lists across every project with a mailbox. Only the human
	// caller may ask for it; a session is confined to its own project.
	AllProjects bool `json:"all_projects,omitempty"`
	// From keeps only questions this address asked — a session title, the
	// per-session history the web and TUI show. Empty keeps every asker.
	From string `json:"from,omitempty"`
	// Since keeps only questions created at or after this time. Zero keeps
	// every question.
	Since time.Time `json:"since,omitzero"`
	// FromSessionID keeps only questions that session (by id) asked (#8668).
	// A question records its asker's id from this release on and matches on
	// it alone, so it follows its session through a rename and never shows on
	// a later holder of the title. A question stored before then records only
	// the title, so it falls back to From and Since — a view of one session's
	// history sends all three, with the session's created_at as Since, so an
	// earlier holder's unstamped questions, all older, drop out.
	FromSessionID string `json:"from_session_id,omitempty"`
	// Limit keeps only the newest Limit matching questions; 0 keeps them all.
	// Total in the response still counts every match.
	Limit int `json:"limit,omitempty"`
	// Order is "oldest" (the default when empty) or "newest" first.
	Order string `json:"order,omitempty"`
}

// ListQuestionsResponse lists questions oldest first, or newest first when
// the request's Order is "newest".
type ListQuestionsResponse struct {
	Questions []QuestionView `json:"questions"`
	// Total is how many questions matched before Limit cut the list.
	Total int `json:"total"`
}

// Question list orders (ListQuestionsRequest.Order).
const (
	QuestionOrderOldest = "oldest"
	QuestionOrderNewest = "newest"
)

// AnswerQuestionRequest answers one question. At least one of Choices and
// Text; see mail.ValidateAnswer for how they combine.
type AnswerQuestionRequest struct {
	SessionID string `json:"session_id,omitempty"`
	RepoID    string `json:"repo_id,omitempty"`
	RepoPath  string `json:"repo_path,omitempty"`
	// ID is the question id.
	ID string `json:"id"`
	// Choices are option labels, spelled exactly as the question lists them.
	Choices []string `json:"choices,omitempty"`
	// Text is a free-text answer; the question must allow it.
	Text string `json:"text,omitempty"`
}

// AnswerQuestionResponse is the question with its new answer.
type AnswerQuestionResponse struct {
	QuestionView
	// MutationOutcome carries a landed-but-unsynced answer: it is stored —
	// a retry would be refused as already answered (#8302).
	MutationOutcome
}

// Question states on the wire.
const (
	QuestionStateOpen     = "open"
	QuestionStateAnswered = "answered"
)

// QuestionView is one question as every ask route shows it.
type QuestionView struct {
	ID string `json:"id"`
	// RepoID is the project the question lives in — the scope `af ask` needs
	// to answer a question found by an all-projects list.
	RepoID string `json:"repo_id"`
	// From is the asker: a session title, or human.
	From string `json:"from"`
	// FromSessionID is the asking session's id; empty for human and for a
	// question stored before #8668.
	FromSessionID string                `json:"from_session_id,omitempty"`
	To            string                `json:"to"`
	CreatedAt     time.Time             `json:"created_at"`
	Question      string                `json:"question"`
	Header        string                `json:"header,omitempty"`
	Options       []mail.QuestionOption `json:"options"`
	Multi         bool                  `json:"multi"`
	AllowOther    bool                  `json:"allow_other"`
	// State is "open" or "answered".
	State string `json:"state"`
	// Answer is null while the question is open.
	Answer *AnswerView `json:"answer"`
}

// AnswerView is an answer as the ask routes show it.
type AnswerView struct {
	ID string `json:"id"`
	// From is who answered: human, or the session the question was put to.
	From      string    `json:"from"`
	CreatedAt time.Time `json:"created_at"`
	Choices   []string  `json:"choices"`
	Text      string    `json:"text,omitempty"`
}
