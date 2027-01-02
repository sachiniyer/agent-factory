package daemon

// The `af ask` RPC handlers (#8448): AskQuestion, GetQuestion, ListQuestions,
// AnswerQuestion. A question is a mail message of type question carrying a
// mail.QuestionPayload; its answer is a mail message of type answer replying
// to it. Everything about identity is the mailbox's (daemon/mail.go): the
// asker and the answerer are stamped from the resolved caller, a session
// claim is the session, no claim is `human`, and a sandbox credential is its
// bound session.
//
// THE RULES this file adds on top of the mailbox's:
//
//   - A question has exactly one addressee: human (the default) or one
//     session title in the asker's project. Groups are refused.
//   - Only the addressee answers. A question to human is answered only by the
//     human caller — a terminal outside any af session, the web or TUI as the
//     operator — so no agent session can ever answer it; a question to a
//     session is answered only by that session. The asker is never the
//     addressee, so no one answers their own question.
//   - The first answer stands. AnswerQuestion appends through
//     mail.Store.AppendAnswer, which checks and appends under one lock; a
//     second answer is refused (409) and changes nothing.
//   - Asking a question to human raises "needs you" on the asking session,
//     marked as this question's (Origin "ask:<id>"). Answering clears that
//     request only while it is still this question's — never an unrelated
//     one the agent or the daemon raised since.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
)

// Stable refusal leads for the ask routes. Like the mail leads, the gob
// socket flattens a handler error to its text, so `af ask`'s exit-code
// mapping keys on these — changing one is a client-visible change.
const (
	// AskNoSuchQuestionLead is the ONE refusal for an id the caller may not
	// touch: an id that does not exist, and a question (or any mail) the
	// caller neither asked nor was asked, answer identically — same status,
	// same text — so no caller can learn from a refusal whether an id exists
	// or whose it is.
	AskNoSuchQuestionLead = "no such question for this caller"
	AskOwnQuestionLead    = "no one can answer their own question"
	AskBadAddresseeLead   = "a question goes to exactly one answerer"
)

// askAttentionOriginPrefix marks the attention request a question raised:
// Origin is the prefix plus the question id, so the answer clears exactly the
// request its own question set and nothing else.
const askAttentionOriginPrefix = session.AttentionOriginAskPrefix

// askStoreError maps the ask-specific store refusals, then defers to the
// mailbox's own mapping for the rest.
func askStoreError(err error) error {
	switch {
	case errors.Is(err, mail.ErrAlreadyAnswered):
		return &mailError{http.StatusConflict, err.Error()}
	case errors.Is(err, mail.ErrInvalidQuestion), errors.Is(err, mail.ErrInvalidAnswer),
		errors.Is(err, mail.ErrNotQuestion):
		return &mailError{http.StatusBadRequest, err.Error()}
	}
	return mailStoreError(err)
}

// --- views -------------------------------------------------------------------

// questionView renders a stored question and its answer for the wire. A
// question without a structured payload (one stored as plain mail of type
// `question` through SendMail) has no view: ok is false.
func questionView(repoID string, st mail.QuestionState) (QuestionView, error) {
	q, err := mail.DecodeQuestion(st.Question)
	if err != nil {
		return QuestionView{}, err
	}
	v := QuestionView{
		ID: st.Question.ID, RepoID: repoID,
		From: st.Question.From, FromSessionID: q.FromSessionID, To: st.Question.To, CreatedAt: st.Question.CreatedAt,
		Question: q.Question, Header: q.Header, Options: q.Options,
		Multi: q.Multi, AllowOther: q.AllowOther,
		State: QuestionStateOpen,
	}
	if v.Options == nil {
		v.Options = []mail.QuestionOption{}
	}
	if st.Answer != nil {
		a, err := mail.DecodeAnswer(*st.Answer)
		if err != nil {
			return QuestionView{}, err
		}
		v.State = QuestionStateAnswered
		v.Answer = &AnswerView{
			ID: st.Answer.ID, From: st.Answer.From, CreatedAt: st.Answer.CreatedAt,
			Choices: a.Choices, Text: a.Text,
		}
	}
	return v, nil
}

// askNotFound is the refusal for an unknown id and for a question the
// caller is not a party to — deliberately the same in both cases. It names
// the human-only rule, because the commonest way to reach it is an agent
// session trying to answer a question meant for the human.
func askNotFound(id string) error {
	return &mailError{http.StatusNotFound, fmt.Sprintf(
		"%s: %q is not a question the caller asked or was asked — a question to human is answered only by the human, from a terminal outside any af session or in the web UI or TUI",
		AskNoSuchQuestionLead, id)}
}

// partyQuestion reads question id for caller addr. Everything the caller may
// not see — no such id, or mail it is not a party to — is askNotFound, decided
// before anything about the message's type is looked at, so a stranger's mail
// id and an unknown one cannot be told apart. Only on the caller's own mail
// does a type mismatch say so.
func (b *mailBox) partyQuestion(id, addr string) (mail.QuestionState, error) {
	m, err := b.store.Get(id)
	if err != nil || !askParty(m, addr) {
		return mail.QuestionState{}, askNotFound(id)
	}
	st, err := b.store.Question(id)
	if err != nil {
		return mail.QuestionState{}, askStoreError(err)
	}
	return st, nil
}

// askParty reports whether addr asked the question or is its addressee — the
// only two parties that may read it.
func askParty(m mail.Message, addr string) bool {
	return m.From == addr || slices.Contains(m.Recipients, addr)
}

// --- AskQuestion ---------------------------------------------------------------

// AskQuestion is the net/rpc entrypoint.
func (s *controlServer) AskQuestion(req AskQuestionRequest, resp *AskQuestionResponse) error {
	return s.askQuestionScoped(context.Background(), req, resp)
}

func (s *controlServer) askQuestionScoped(ctx context.Context, req AskQuestionRequest, resp *AskQuestionResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		if _, err := s.manager.sandboxProjectOf(owner); err != nil {
			return err
		}
		req.SessionID, req.RepoID, req.RepoPath = owner, "", ""
	}
	err := s.askQuestion(req, resp)
	noteSandboxUnknownRecipient(ctx, err)
	return err
}

func (s *controlServer) askQuestion(req AskQuestionRequest, resp *AskQuestionResponse) error {
	if err := s.requireStateMutationAdmission(); err != nil {
		return err
	}
	caller, err := s.resolveMailCaller(req.SessionID, req.RepoID, req.RepoPath)
	if err != nil {
		return err
	}
	to := req.To
	if to == "" {
		to = "human"
	}
	if mail.IsGroup(to) {
		return &mailError{http.StatusBadRequest, fmt.Sprintf(
			"%s: %q is a group — ask human (the default) or one session by title", AskBadAddresseeLead, to)}
	}
	if to == caller.addr {
		return &mailError{http.StatusBadRequest, fmt.Sprintf(
			"%s: %q cannot ask itself — ask human (the default) or another session by title", AskBadAddresseeLead, to)}
	}
	q := mail.QuestionPayload{
		Question: req.Question, Header: req.Header, Options: req.Options,
		Multi: req.Multi, AllowOther: req.AllowOther,
		FromSessionID: caller.sessionID, // stamped, never request-supplied
	}
	if err := mail.ValidateQuestion(&q); err != nil {
		return askStoreError(err)
	}
	payload, err := json.Marshal(q)
	if err != nil {
		return fmt.Errorf("encode question: %w", err)
	}
	recipients, err := s.expandMailAddress(to, caller.repoID)
	if err != nil {
		return err
	}
	box, err := s.manager.mailStoreFor(caller.repoID)
	if err != nil {
		return err
	}
	summary := mail.QuestionSummary(q)
	stored, err := box.store.Append(mail.Message{
		From:       caller.addr, // stamped, never request-supplied
		To:         to,
		Type:       mail.TypeQuestion,
		Recipients: recipients,
		Subject:    summary,
		Body:       q.Question,
		Payload:    payload,
	})
	if err != nil {
		if stored.ID == "" {
			return askStoreError(err)
		}
		// Landed but unsynced: the question exists, so answer its id with the
		// committed marker rather than invite a duplicate re-ask (#8302).
		resp.Code = apiproto.ErrorCodeMutationCommitted
		resp.Warning = err.Error()
	}
	s.manager.mailSignal(caller.repoID)
	resp.ID = stored.ID
	resp.From = stored.From
	resp.To = stored.To
	resp.CreatedAt = stored.CreatedAt
	if to == "human" && caller.addr != "human" {
		resp.Attention = s.manager.raiseAskAttention(caller.repoID, caller.addr, stored.ID, summary, box)
	}
	return nil
}

// --- GetQuestion -----------------------------------------------------------------

// GetQuestion is the net/rpc entrypoint.
func (s *controlServer) GetQuestion(req GetQuestionRequest, resp *GetQuestionResponse) error {
	return s.getQuestionScoped(context.Background(), req, resp)
}

func (s *controlServer) getQuestionScoped(ctx context.Context, req GetQuestionRequest, resp *GetQuestionResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		if _, err := s.manager.sandboxProjectOf(owner); err != nil {
			return err
		}
		req.SessionID, req.RepoID, req.RepoPath = owner, "", ""
	}
	return s.getQuestion(ctx, req, resp)
}

func (s *controlServer) getQuestion(ctx context.Context, req GetQuestionRequest, resp *GetQuestionResponse) error {
	if err := s.requireManagerReady(); err != nil {
		return err
	}
	if req.ID == "" {
		return &mailError{http.StatusBadRequest, fmt.Sprintf("%s: id is required (the id `af ask` printed)", MailBadRequestLead)}
	}
	if req.WaitMs < 0 || req.WaitMs > maxMailWaitMs {
		return &mailError{http.StatusBadRequest, fmt.Sprintf(
			"%s: a wait can be at most 30m (wait_ms must be between 0 and %d)", MailBadRequestLead, maxMailWaitMs)}
	}
	caller, err := s.resolveMailCaller(req.SessionID, req.RepoID, req.RepoPath)
	if err != nil {
		return err
	}
	box, err := s.manager.mailStoreFor(caller.repoID)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(time.Duration(req.WaitMs) * time.Millisecond)
	for {
		// Read the generation BEFORE the store, as CheckMail does: an answer
		// landing between the read and the select has already closed it.
		changed := s.manager.mailGeneration(caller.repoID)
		st, err := box.partyQuestion(req.ID, caller.addr)
		if err != nil {
			return err
		}
		view, err := questionView(caller.repoID, st)
		if err != nil {
			return askStoreError(err)
		}
		remaining := time.Until(deadline)
		if view.State == QuestionStateAnswered || req.WaitMs == 0 || remaining <= 0 {
			if st.Answer != nil && st.Question.From == caller.addr {
				s.markAnswerRead(box, st.Answer.ID, caller.addr)
			}
			*resp = view
			return nil
		}
		if changed == nil {
			changed = make(chan struct{}) // never closes: wait out the deadline
		}
		select {
		case <-changed:
		case <-time.After(remaining):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// markAnswerRead marks an answer handled for its asker once GetQuestion (af
// ask get / wait) has handed it over — the documented way an asker reads its
// answer — so the answer leaves the asker's unhandled mail and can compact
// like any read mail (Codex on #8515). Only the asker is ever marked: the
// answer's sole recipient is the asker, and the addressee reading the same
// question changes nothing. MarkHandled is idempotent, so every later get is
// a no-op. Best effort: the answer was delivered whatever the mark does, so a
// refused mark (an upgrade candidate on probation admits no store writes) or
// a failed one is logged, never returned.
func (s *controlServer) markAnswerRead(box *mailBox, answerID, asker string) {
	if err := s.requireMutationAdmission(); err != nil {
		return
	}
	if err := box.store.MarkHandled(answerID, asker); err != nil {
		s.manager.warn().Printf("af ask: answer %s returned to %q, but marking it read failed: %v", answerID, asker, err)
	}
}

// --- ListQuestions -----------------------------------------------------------------

// ListQuestions is the net/rpc entrypoint.
func (s *controlServer) ListQuestions(req ListQuestionsRequest, resp *ListQuestionsResponse) error {
	return s.listQuestionsScoped(context.Background(), req, resp)
}

func (s *controlServer) listQuestionsScoped(ctx context.Context, req ListQuestionsRequest, resp *ListQuestionsResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		if _, err := s.manager.sandboxProjectOf(owner); err != nil {
			return err
		}
		req.SessionID, req.RepoID, req.RepoPath = owner, "", ""
	}
	return s.listQuestions(req, resp)
}

func (s *controlServer) listQuestions(req ListQuestionsRequest, resp *ListQuestionsResponse) error {
	if err := s.requireManagerReady(); err != nil {
		return err
	}
	filter := mail.QuestionFilter{From: req.From, Since: req.Since, FromSessionID: req.FromSessionID}
	switch req.Order {
	case "", QuestionOrderOldest, QuestionOrderNewest:
	default:
		return &mailError{http.StatusBadRequest, fmt.Sprintf(
			"%s: order %q is not one of oldest, newest", MailBadRequestLead, req.Order)}
	}
	if req.Limit < 0 {
		return &mailError{http.StatusBadRequest, fmt.Sprintf(
			"%s: limit %d is negative — pass 0 for no limit", MailBadRequestLead, req.Limit)}
	}
	defer func() { BoundQuestionList(resp, req.Limit, req.Order) }()
	switch req.State {
	case "", QuestionStateOpen:
		filter.Open = true
	case QuestionStateAnswered:
		filter.Answered = true
	case "all":
	default:
		return &mailError{http.StatusBadRequest, fmt.Sprintf(
			"%s: state %q is not one of open, answered, all", MailBadRequestLead, req.State)}
	}
	resp.Questions = []QuestionView{}

	if req.AllProjects {
		// Every project is the operator's view; a session lives in one.
		if req.SessionID != "" {
			return &mailError{http.StatusForbidden, fmt.Sprintf(
				"%s: all_projects is for the human caller — a session lists only its own project's questions", MailCrossProjectLead)}
		}
		repoIDs, err := mailRepoIDsOnDisk()
		if err != nil {
			return err
		}
		filter.Party = "human"
		for _, repoID := range repoIDs {
			box, err := s.manager.mailStoreFor(repoID)
			if err != nil {
				s.manager.warn().Printf("af ask list: skipping the mailbox of project %s: %v", repoID, err)
				continue
			}
			resp.Questions = appendQuestionViews(resp.Questions, repoID, box.store.Questions(filter))
		}
		slices.SortStableFunc(resp.Questions, func(a, b QuestionView) int { return a.CreatedAt.Compare(b.CreatedAt) })
		return nil
	}

	caller, err := s.resolveMailCaller(req.SessionID, req.RepoID, req.RepoPath)
	if err != nil {
		return err
	}
	box, err := s.manager.mailStoreFor(caller.repoID)
	if err != nil {
		return err
	}
	filter.Party = caller.addr
	resp.Questions = appendQuestionViews(resp.Questions, caller.repoID, box.store.Questions(filter))
	return nil
}

// BoundQuestionList applies a list request's limit and order to a response
// built oldest first: Total counts every match, the list keeps the newest
// limit of them (all when limit is 0), and order "newest" reverses it.
func BoundQuestionList(resp *ListQuestionsResponse, limit int, order string) {
	resp.Total = len(resp.Questions)
	if limit > 0 && len(resp.Questions) > limit {
		resp.Questions = resp.Questions[len(resp.Questions)-limit:]
	}
	if order == QuestionOrderNewest {
		slices.Reverse(resp.Questions)
	}
}

// appendQuestionViews renders sts onto out, skipping any question without a
// structured payload — a plain mail of type `question` is mail, not an ask,
// and has nothing for these verbs to show or answer.
func appendQuestionViews(out []QuestionView, repoID string, sts []mail.QuestionState) []QuestionView {
	for _, st := range sts {
		if v, err := questionView(repoID, st); err == nil {
			out = append(out, v)
		}
	}
	return out
}

// mailRepoIDsOnDisk lists the projects that have a mailbox: the repo-id
// directories under <AF home>/mail. A project that never stored mail has no
// questions, so the directory listing is the whole set.
func mailRepoIDsOnDisk() ([]string, error) {
	home, err := config.GetConfigDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(home, "mail"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read the mail directory: %w", err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && config.ValidateRepoID(e.Name()) == nil {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// --- AnswerQuestion -------------------------------------------------------------------

// AnswerQuestion is the net/rpc entrypoint.
func (s *controlServer) AnswerQuestion(req AnswerQuestionRequest, resp *AnswerQuestionResponse) error {
	return s.answerQuestionScoped(context.Background(), req, resp)
}

func (s *controlServer) answerQuestionScoped(ctx context.Context, req AnswerQuestionRequest, resp *AnswerQuestionResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		if _, err := s.manager.sandboxProjectOf(owner); err != nil {
			return err
		}
		req.SessionID, req.RepoID, req.RepoPath = owner, "", ""
	}
	return s.answerQuestion(req, resp)
}

func (s *controlServer) answerQuestion(req AnswerQuestionRequest, resp *AnswerQuestionResponse) error {
	if err := s.requireStateMutationAdmission(); err != nil {
		return err
	}
	if req.ID == "" {
		return &mailError{http.StatusBadRequest, fmt.Sprintf("%s: id is required (the question's id from `af ask list`)", MailBadRequestLead)}
	}
	caller, err := s.resolveMailCaller(req.SessionID, req.RepoID, req.RepoPath)
	if err != nil {
		return err
	}
	box, err := s.manager.mailStoreFor(caller.repoID)
	if err != nil {
		return err
	}
	st, err := box.partyQuestion(req.ID, caller.addr)
	if err != nil {
		return err
	}
	qm := st.Question
	if qm.From == caller.addr {
		return &mailError{http.StatusForbidden, fmt.Sprintf(
			"%s: %q asked question %q — its answer comes from %q", AskOwnQuestionLead, caller.addr, qm.ID, qm.To)}
	}
	q, err := mail.DecodeQuestion(qm)
	if err != nil {
		return askStoreError(err)
	}
	a := mail.AnswerPayload{Choices: req.Choices, Text: req.Text}
	if err := mail.ValidateAnswer(q, &a); err != nil {
		return askStoreError(err)
	}
	payload, err := json.Marshal(a)
	if err != nil {
		return fmt.Errorf("encode answer: %w", err)
	}
	subject := "Re: " + mail.QuestionSummary(q)
	body := strings.Join(a.Choices, ", ")
	if a.Text != "" {
		body = strings.TrimPrefix(body+"\n"+a.Text, "\n")
	}
	stored, err := box.store.AppendAnswer(mail.Message{
		From:       caller.addr, // stamped, never request-supplied
		To:         qm.From,
		Recipients: []string{qm.From},
		Subject:    firstLine(subject),
		Body:       body,
		ReplyTo:    qm.ID,
		Payload:    payload,
	})
	if err != nil {
		if stored.ID == "" {
			return askStoreError(err)
		}
		resp.Code = apiproto.ErrorCodeMutationCommitted
		resp.Warning = err.Error()
	}
	s.manager.mailSignal(caller.repoID)
	if qm.To == "human" && qm.From != "human" {
		s.manager.settleAskAttention(caller.repoID, qm.From, qm.ID, box)
	}
	answer := stored
	view, verr := questionView(caller.repoID, mail.QuestionState{Question: qm, Answer: &answer})
	if verr != nil {
		return askStoreError(verr)
	}
	resp.QuestionView = view
	return nil
}

func firstLine(s string) string {
	first, _, _ := strings.Cut(s, "\n")
	return first
}

// --- attention -------------------------------------------------------------------------

// raiseAskAttention raises "needs you" on the asking session for question qid,
// with the question's one-line summary as the reason, and reports whether it
// did. It never overwrites a request the daemon raised for its own reasons (a
// held launch dialog): that one is more urgent, and replacing it would hide
// it. Replacing the agent's own earlier request, or an earlier question's,
// is the point — the newest question is what the agent needs answered.
// Failure is not a refusal: the question is stored either way, and `af ask
// list` shows it.
//
// The question's state is read under the op lock, the same lock
// clearAskAttention takes after an answer lands, so the two serialize: an
// answer stored before this check skips the raise, and one stored after it
// waits for the raise to finish and then clears it. Without the check, an
// answer racing the ask would leave "needs you" up for an answered question,
// with nothing left to clear it.
func (m *Manager) raiseAskAttention(repoID, title, qid, reason string, box *mailBox) bool {
	m.mu.Lock()
	instance := m.instances[daemonInstanceKey(repoID, title)]
	m.mu.Unlock()
	if instance == nil {
		return false
	}
	opLock := m.opLockFor(daemonInstanceKey(repoID, title))
	opLock.Lock()
	defer opLock.Unlock()
	repoStartLock := m.startLockForRepo(repoID)
	repoStartLock.Lock()
	defer repoStartLock.Unlock()
	// Raise on the tracked row: a backend move that held the op lock may have
	// replaced the instance read above (#8910).
	instance, err := m.trackedUnderOpLock(repoID, instance)
	if err != nil {
		return false
	}

	if st, err := box.store.Question(qid); err != nil || st.Answer != nil {
		return false
	}
	// The mail pump's unread-task-mail flag yields to a question: the
	// question is what the agent needs answered, and settleAskAttention hands
	// the flag back once the last question is answered.
	if existing := instance.Attention(); existing != nil && existing.Origin != "" &&
		!strings.HasPrefix(existing.Origin, askAttentionOriginPrefix) &&
		existing.Origin != session.AttentionOriginTaskMail {
		return false
	}
	displacing := false
	if existing := instance.Attention(); existing != nil && existing.Origin == session.AttentionOriginTaskMail {
		displacing = true
	}
	undo, err := instance.SetOwnedAttention(reason, askAttentionOriginPrefix+qid, nowFunc())
	if err != nil {
		return false // not live: lost, dead, archived, or at a usage limit
	}
	if !m.persistAttention(repoID, instance, undo, "raise") {
		return false
	}
	if displacing {
		m.noteMailFlagDisplaced(instance.ID, true)
	}
	return true
}

// settleAskAttention runs after question qid is answered. If the asker's
// "needs you" is still qid's, it moves the flag to the asker's newest question
// to human that is still open, or clears it when none is — so a session with
// several outstanding questions keeps its flag until all are answered.
//
// Reading the open questions, choosing one and writing the flag all happen in
// ONE critical section under the session op lock (Codex on #8515). Answers
// are stored outside that lock, and each answer's own settle takes it after
// its store, so whatever this section reads as open either really is still
// open, or its answer's settle runs after this one and moves the flag on
// again. Choosing outside the lock lost the flag: two answers racing on the
// newer of three questions each picked the other's (just-answered) question,
// the guarded raise refused it, and the oldest open question was left with no
// flag at all.
func (m *Manager) settleAskAttention(repoID, asker, qid string, box *mailBox) {
	m.mu.Lock()
	instance := m.instances[daemonInstanceKey(repoID, asker)]
	m.mu.Unlock()
	if instance == nil {
		return
	}
	opLock := m.opLockFor(daemonInstanceKey(repoID, asker))
	opLock.Lock()
	defer opLock.Unlock()
	repoStartLock := m.startLockForRepo(repoID)
	repoStartLock.Lock()
	defer repoStartLock.Unlock()
	// Settle on the tracked row, for the same reason as raiseAskAttention.
	instance, err := m.trackedUnderOpLock(repoID, instance)
	if err != nil {
		return
	}

	existing := instance.Attention()
	if existing == nil || existing.Origin != askAttentionOriginPrefix+qid {
		return // not this question's flag: never touch someone else's request
	}
	if next, reason, ok := newestOpenQuestionToHuman(box, asker); ok {
		undo, err := instance.SetOwnedAttention(reason, askAttentionOriginPrefix+next, nowFunc())
		if err == nil {
			m.persistAttention(repoID, instance, undo, "move")
			return
		}
		// Not live any more: fall through and clear the answered question's flag.
	}
	// No question left open: a batch of task mail the pump flagged, that a
	// question displaced while it was still up, and that is still unread,
	// takes the flag back rather than vanishing with that question. A flag
	// the user dismissed before any question was never displaced, so it
	// stays dismissed (Codex on #8660).
	displaced := m.noteMailFlagDisplaced(instance.ID, false)
	if reason, ok := flaggedTaskMailReason(box, asker, m.taskMailHeldReason(repoID, instance)); ok && displaced {
		undo, err := instance.SetOwnedAttention(reason, session.AttentionOriginTaskMail, nowFunc())
		if err == nil {
			m.persistAttention(repoID, instance, undo, "move")
			return
		}
	}
	undo, cleared := instance.ClearAttention(existing.SetAt)
	if cleared {
		m.persistAttention(repoID, instance, undo, "clear")
	}
}

// newestOpenQuestionToHuman picks the asker's newest structured question to
// human that has no answer, read fresh from the store, with its one-line
// summary.
func newestOpenQuestionToHuman(box *mailBox, asker string) (id, summary string, ok bool) {
	open := box.store.Questions(mail.QuestionFilter{Party: asker, Open: true})
	for i := len(open) - 1; i >= 0; i-- {
		next := open[i].Question
		if next.From != asker || next.To != "human" {
			continue
		}
		q, err := mail.DecodeQuestion(next)
		if err != nil {
			continue
		}
		return next.ID, mail.QuestionSummary(q), true
	}
	return "", "", false
}

// persistAttention writes the row after an attention change and publishes it,
// rolling the change back when the write fails. Caller holds the op lock and
// the repo start lock, the ordering SetAttention uses.
func (m *Manager) persistAttention(repoID string, instance *session.Instance, undo session.AttentionUndo, what string) bool {
	// Snapshot and persist under the repo row-write lock, as SetAttention does
	// (#5571 W11): a pause checkpoint must never be overwritten by an older
	// whole-row payload.
	rowLock := m.rowWriteLockForRepo(repoID)
	rowLock.Lock()
	data := instance.ToInstanceData()
	err := persistInstanceData(repoID, data)
	rowLock.Unlock()
	if err != nil {
		instance.RestoreAttention(undo)
		m.warn().Printf("could not %s the question's attention request on session %q: %v", what, instance.Title, err)
		return false
	}
	m.publishEvent(agentproto.EventSessionUpdated, data)
	return true
}
