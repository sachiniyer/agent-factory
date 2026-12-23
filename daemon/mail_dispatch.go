package daemon

// The completion contract's daemon half (#8235 PR 4): dispatch bookkeeping
// and the two notices. Design: docs/dev/proposals/.../agent-mailbox/
// technical.md "Dispatch and the completion contract".
//
// A dispatch is durable bookkeeping in the project's mail store
// (mail.Dispatch), opened by exactly three edges:
//
//   - a session created WITH A PROMPT by another session or a task
//     (noteCreateDispatch, run once the create commits);
//   - a live session that received a send-prompt from another session or a
//     task (openSendDispatch, run inside sendPromptGuarded before the
//     prompt transports — opening first is the ordering the completion
//     race needs);
//   - a worker's report_to mailing it a new brief — type=message only —
//     which supersedes the open dispatch and starts a new one, so a lane
//     can be reused (noteMailBriefs).
//
// It closes through FinishDispatch (the worker's done/failed/blocked) or
// through the notices sweep below.
//
// THE HARD RULE: a notice fires only for a session holding an OPEN dispatch
// this code recorded. A session nobody dispatched — a pre-upgrade row, a
// human's own session, a lane that never got a brief — is never scanned for
// one: the sweep iterates the store's open-dispatch set, and nothing
// pre-existing lives in it. The effective report_to a pre-field row
// projects (#8253 F4) therefore can never turn an upgrade into a notice
// flood — the projection only decides where a REAL dispatch's mail goes.
//
// Each notice is once per dispatch ever: the notice event in the log is the
// dedupe record, so a restart cannot resend one. The 20-minute idle clock
// is in-memory on purpose — a restart delays an idle notice, and the
// durable mark is what keeps it singular.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// dispatchIdleNoticeAfter is how long an open dispatch's session must sit
// continuously idle before the daemon reports "idle without done" to
// report_to — the 20 minutes the design fixes (technical.md, decided
// 2026-12-09). A var like the other sweep tunables so a test can shorten it.
var dispatchIdleNoticeAfter = 20 * time.Minute

// effectiveReportTo resolves the address the session's finish mail reports
// to — the stored report_to when the row carries one (every row this
// codebase's create wrote does), else the parent's resolved title, else
// "human" — the same projection sessions get/list apply at read (#8253 F4).
// A session always resolves to something deliverable, so FinishDispatch
// never meets an empty address.
func (m *Manager) effectiveReportTo(repoID string, data session.InstanceData) string {
	if data.ReportTo != "" {
		return data.ReportTo
	}
	if data.ParentID != "" {
		if title, _, ok := m.sessionRowByID(repoID, data.ParentID); ok && mailAddressableTitle(title) {
			return title
		}
	}
	return "human"
}

// --- the open edges -----------------------------------------------------------

// createDispatchOpens reports whether a committed create owes a dispatch —
// the "created with a prompt" edge. The create carried a prompt AND a
// session claim, a sandbox stamp, or a task id claimed it: a human's own
// create never dispatches even when it carries a prompt, and TaskOrigin
// ALONE claims nothing (every task delivery carries TaskID; TaskOrigin by
// itself only marks daemon-internal automation, same rule as
// openSendDispatch).
//
// The create must also have DELIVERED: a nil-error PromptNotDelivered
// verdict is the one provable miss — opening a lane for work the worker
// never received mints false idle/ended notices (Codex on #8254). Every
// other verdict is ambiguous and keeps its dispatch, the same rule
// dispatchUndelivered applies on the send edge.
func createDispatchOpens(req CreateSessionRequest, data session.InstanceData) bool {
	if req.Prompt == "" {
		return false
	}
	if req.SessionID == "" && req.CreatedBySandbox == "" && req.TaskID == "" {
		return false
	}
	if data.ID == "" || data.ReportTo == "" {
		// A create this code wrote always stamps both; the guard only keeps
		// a hypothetical unreportable row from minting an unanswerable record.
		return false
	}
	return data.LastPromptDeliveryStatus != session.PromptNotDelivered
}

// createDispatchBox resolves the mailbox a qualifying create's dispatch
// record needs — BEFORE the commit critical section, so the open/load cost
// never runs under m.mu. nil means no dispatch owed (createDispatchOpens)
// or the mailbox is unreachable (logged; the create commits regardless).
func (m *Manager) createDispatchBox(repoID string, req CreateSessionRequest, data session.InstanceData) *mailBox {
	if !createDispatchOpens(req, data) {
		return nil
	}
	box, err := m.mailStoreFor(repoID)
	if err != nil {
		log.WarningLog.Printf("mail dispatch: cannot open %q's mailbox for a dispatch record: %v", repoID, err)
		return nil
	}
	return box
}

// recordCreateDispatch appends the create edge's dispatch through an
// already-open mailbox. It runs INSIDE createSession's commit critical
// section — the prompt transported before registration, so the record must
// exist before a FinishDispatch's resolveActionSession (which takes the
// same m.mu) can see the worker; a post-commit open leaves a
// finish-then-open gap that reports unlinked and mints a stale lane (Codex
// on #8254). Failures are logged, never returned: the session itself is
// already committed and bookkeeping cannot uncommit it.
func (m *Manager) recordCreateDispatch(box *mailBox, data session.InstanceData) {
	if _, _, err := box.store.OpenDispatch(mail.Dispatch{
		SessionID: data.ID, Title: data.Title,
		ReportTo: data.ReportTo, Via: mail.DispatchViaCreate,
	}); err != nil {
		log.WarningLog.Printf("mail dispatch: could not record a dispatch for %q: %v", data.Title, err)
	}
}

// openSendDispatch records the send edge's dispatch on the RESOLVED target
// BEFORE its prompt transports — the "send-prompt from another session or a
// task" edge, run inside sendPromptGuarded for every transport path (#8235
// PR 4). Opening first is the ordering the completion race needs (Codex on
// #8254): a finish landing while the prompt is in flight closes THIS record
// rather than reporting unlinked, and nothing can leave an open dispatch
// behind a completion that already ran. It never supersedes — steering a
// mid-job lane keeps the record it owes — and the resolved instance (never
// the request's optional repo/title spelling) keys the record, so an
// unscoped or id-addressed send records on the session it actually reached.
//
// Returns the store's dispatch and whether THIS send opened it. The caller
// closes the record back only when the send provably delivered nothing
// (dispatchUndelivered): a pre-existing dispatch is never this send's to
// retire, and an ambiguous verdict keeps its record because the work may
// have landed.
//
// Failures are logged, never returned: the prompt is the payload and
// bookkeeping must not strand it.
func (m *Manager) openSendDispatch(repoID string, inst *session.Instance, req SendPromptRequest) (mail.Dispatch, bool) {
	// The claim: a session's send carries SessionID; a task delivery carries
	// TaskID. TaskOrigin ALONE is not a claim — it also marks daemon-internal
	// automation that is not a task delivery (the account-handoff report),
	// and machinery noise must never dispatch a lane.
	if req.SessionID == "" && req.TaskID == "" {
		return mail.Dispatch{}, false
	}
	if inst == nil || inst.ID == "" {
		return mail.Dispatch{}, false
	}
	data := inst.ToInstanceData()
	box, err := m.mailStoreFor(repoID)
	if err != nil {
		log.WarningLog.Printf("mail dispatch: cannot open %q's mailbox for a dispatch record: %v", repoID, err)
		return mail.Dispatch{}, false
	}
	d, opened, err := box.store.OpenDispatch(mail.Dispatch{
		SessionID: inst.ID, Title: data.Title,
		ReportTo: m.effectiveReportTo(repoID, data), Via: mail.DispatchViaSendPrompt,
	})
	if err != nil {
		log.WarningLog.Printf("mail dispatch: could not record a dispatch for %q: %v", data.Title, err)
		return mail.Dispatch{}, false
	}
	return d, opened
}

// dispatchUndelivered reports whether the transport PROVED nothing arrived:
// the nil-error PromptNotDelivered verdict, or the send-path errors the
// delivery layer classifies as "no byte reached a pane"
// (ErrDischargeRefusedDelivery, tmux.ErrSessionGone, ErrEndpointRefused). Every other outcome —
// a wire error, SentUnverified, CouldNotConfirm — is ambiguous and keeps the
// dispatch, because the work may have landed and its notices stay honest.
func dispatchUndelivered(status session.PromptDeliveryStatus, err error) bool {
	if err == nil {
		return status == session.PromptNotDelivered
	}
	return errors.Is(err, session.ErrDischargeRefusedDelivery) || errors.Is(err, tmux.ErrSessionGone) ||
		errors.Is(err, session.ErrEndpointRefused)
}

// closeUndeliveredDispatch retires the record a just-sent prompt opened when
// the transport proved nothing arrived — finished "undelivered", silently:
// the sweep only notices OPEN dispatches, and a prompt that never landed
// owes its dispatcher no report.
func (m *Manager) closeUndeliveredDispatch(repoID, dispatchID string) {
	box, err := m.mailStoreFor(repoID)
	if err != nil {
		log.WarningLog.Printf("mail dispatch: cannot open %q's mailbox to retire an undelivered send's dispatch: %v", repoID, err)
		return
	}
	if _, _, err := box.store.CloseDispatch(dispatchID, mail.DispatchFinishUndelivered, ""); err != nil {
		log.WarningLog.Printf("mail dispatch: could not close an undelivered send's dispatch %q: %v", dispatchID, err)
	}
}

// briefRedisps computes the re-dispatches a type=message carries: each
// recipient whose EFFECTIVE report_to is the sender gets a fresh dispatch —
// any open one superseding — because a brief from report_to is a
// re-dispatch, not traffic. The store writes them inside the same critical
// section as the message (Store.AppendWithDispatches), so a worker can
// never see the brief before its dispatch exists. A brief to a session
// that reports elsewhere opens nothing — including most human sends, since
// only a session whose report_to IS `human` is re-dispatched by one.
func (m *Manager) briefRedisps(repoID, fromAddr string, recipients []string) []mail.Dispatch {
	var out []mail.Dispatch
	for _, r := range recipients {
		data, ok := m.briefTargetRow(repoID, r)
		if !ok {
			continue
		}
		if m.effectiveReportTo(repoID, data) != fromAddr {
			continue
		}
		out = append(out, mail.Dispatch{
			SessionID: data.ID, Title: data.Title,
			ReportTo: fromAddr, Via: mail.DispatchViaBrief,
		})
	}
	return out
}

// briefTargetRow resolves a brief recipient to its session row — the live
// instance when it is materialized, else the persisted record.
// expandMailAddress accepts the same persisted row for delivery (an archived or
// not-yet-loaded session's mail waits for it), so the dispatch bookkeeping
// must see it too: a brief its report_to sent while it was only on disk is
// still a re-dispatch (Codex on #8254).
func (m *Manager) briefTargetRow(repoID, title string) (session.InstanceData, bool) {
	m.mu.Lock()
	inst := m.instances[daemonInstanceKey(repoID, title)]
	m.mu.Unlock()
	if inst != nil && inst.ID != "" {
		return inst.ToInstanceData(), true
	}
	row, _, err := findInstanceDataByTitle(title, repoID)
	if err != nil || row == nil || row.ID == "" {
		if err != nil && !errors.Is(err, errSessionNotFound) {
			log.WarningLog.Printf("mail dispatch: cannot read %q's persisted row for a brief's dispatch bookkeeping: %v", title, err)
		}
		return session.InstanceData{}, false
	}
	return *row, true
}

// --- FinishDispatch -----------------------------------------------------------

// FinishDispatch is the net/rpc entrypoint; the HTTP route uses
// finishDispatchScoped so the request context reaches the sandbox-owner
// check. Without this export CallMail("FinishDispatch") — the CLI's path for
// `af mail done|failed|blocked` — dies at the socket with "can't find
// method" (Codex on #8254).
func (s *controlServer) FinishDispatch(req FinishDispatchRequest, resp *FinishDispatchResponse) error {
	return s.finishDispatchScoped(context.Background(), req, resp)
}

// finishDispatchScoped binds the sandbox credential's owner like the other
// mail routes: the bound session is the caller, whatever the request says.
func (s *controlServer) finishDispatchScoped(ctx context.Context, req FinishDispatchRequest, resp *FinishDispatchResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		if _, err := s.manager.sandboxProjectOf(owner); err != nil {
			return err
		}
		req.SessionID, req.RepoID, req.RepoPath = owner, "", ""
	}
	return s.finishDispatch(req, resp)
}

// finishDispatch mails the calling session's finish type to the effective
// report_to and closes its open dispatch — one store-level op
// (Store.FinishWithReport) that appends the report BEFORE the close: a crash
// mid-op leaves an open dispatch whose report exists (retry relinks it),
// never a durable "done" close behind a report that never landed.
func (s *controlServer) finishDispatch(req FinishDispatchRequest, resp *FinishDispatchResponse) error {
	if err := s.requireStateMutationAdmission(); err != nil {
		return err
	}
	msgType := mail.Type(req.Type)
	if msgType != mail.TypeDone && msgType != mail.TypeFailed && msgType != mail.TypeBlocked {
		return &mailError{http.StatusBadRequest, fmt.Sprintf(
			"%s: type %q must be done, failed, or blocked — af mail done|failed|blocked",
			MailBadRequestLead, req.Type)}
	}
	caller, err := s.resolveMailCaller(req.SessionID, req.RepoID, req.RepoPath)
	if err != nil {
		return err
	}
	// A sessionless caller is `human`, which holds no report_to — there is
	// nobody to report to and no dispatch to close. The refusal names the
	// verb a sessionless caller actually wants (api.md "Errors").
	if caller.addr == "human" {
		return &mailError{http.StatusConflict, fmt.Sprintf(
			"%s: af mail %s reports a session's completion to its report_to — outside an af session there is no report_to; to mail an address directly, use `af mail send --to <addr>`",
			MailNoReportToLead, msgType)}
	}
	// resolveMailCaller proved the claim resolves; resolve again for the
	// stable id the dispatch index is keyed on.
	inst, _, _, sessionID, _, err := s.manager.resolveActionSession(req.SessionID, "", "")
	if err != nil {
		return err
	}
	reportTo := s.manager.effectiveReportTo(caller.repoID, inst.ToInstanceData())
	box, err := s.manager.mailStoreFor(caller.repoID)
	if err != nil {
		return err
	}

	// The store's one-lock op: reply_to is stamped from the open dispatch,
	// the report appends, then the dispatch closes — atomically, so the
	// store's own refusals (validation, the unhandled cap) leave the
	// dispatch open for the worker's corrected retry (Codex on #8254). A
	// session holding none finishes with reply_to empty — the report still
	// reaches report_to, just without a dispatch to reference.
	stored, _, _, err := mailFinishWithReport(box, sessionID, string(msgType), mail.Message{
		From:       caller.addr,
		To:         reportTo,
		Type:       msgType,
		Recipients: []string{reportTo},
		Body:       req.Summary,
		Payload:    req.Payload,
	})
	if err != nil {
		// The same landed class sendMail handles: a non-empty stored.ID
		// means the report landed and was indexed — whether the failed
		// follow-up is its own fsync (ErrDurabilityUnconfirmed) or the
		// dispatch close that rode the same call (a plain "append mail
		// record" error, the errors.Join composition FinishWithReport
		// returns). Answer the stored message plus the committed-outcome
		// marker either way, so a retry dedupes against the id rather than
		// duplicating the report — never a bare failure that loses the id
		// (#8302). Only an empty id is a genuine failure.
		if stored.ID == "" {
			return mailStoreError(err)
		}
		resp.Code = apiproto.ErrorCodeMutationCommitted
		resp.Warning = err.Error()
	}
	s.manager.mailSignal(caller.repoID)
	resp.ID = stored.ID
	resp.To = stored.To
	resp.From = stored.From
	resp.Recipients = stored.Recipients
	resp.ReplyTo = stored.ReplyTo
	resp.CreatedAt = stored.CreatedAt
	return nil
}

// mailFinishWithReport is finishDispatch's store call as the same var seam
// mailAppendWithDispatches gives sendMail: the test finishes for real — the
// report lands and indexes — then reports the unconfirmed fsync (#8302).
var mailFinishWithReport = func(b *mailBox, sessionID, finish string, m mail.Message) (mail.Message, mail.Dispatch, bool, error) {
	return b.store.FinishWithReport(sessionID, finish, m)
}

// --- the notices sweep -------------------------------------------------------

// sweepDispatchNotices is the poll-tick pass over every OPEN dispatch any
// repo's mail store recorded: it sends the "ended without reporting" and
// "idle without done" notices, once per dispatch, to the dispatch's
// snapshotted report_to. Called from RefreshStatuses; a no-op until the
// daemon's session restore completes (m.instances is not honest before
// then, and "session absent from the map" is itself an ended signal).
func (m *Manager) sweepDispatchNotices() {
	if !m.Ready() {
		return
	}
	repoIDs, err := m.dispatchRepoIDs()
	if err != nil {
		log.WarningLog.Printf("mail dispatch: cannot enumerate mail projects: %v", err)
		return
	}
	open := map[string]struct{}{}
	for _, repoID := range repoIDs {
		box, err := m.mailStoreFor(repoID)
		if err != nil {
			log.WarningLog.Printf("mail dispatch: cannot open %q's mailbox for the notice sweep: %v", repoID, err)
			continue
		}
		for _, d := range box.store.OpenDispatches() {
			open[d.ID] = struct{}{}
			m.noteDispatch(repoID, box, d)
		}
	}
	// Retire idle timers for dispatches that closed since the last tick —
	// the map keys a timer per OPEN dispatch id, and a closed one must not
	// hold a streak a same-named successor could inherit.
	m.mu.Lock()
	for id := range m.dispatchIdleSince {
		if _, ok := open[id]; !ok {
			delete(m.dispatchIdleSince, id)
		}
	}
	m.mu.Unlock()
}

// dispatchRepoIDs lists the projects whose mail stores the sweep must open:
// every repo holding a tracked session (live or archived rows — an archived
// session's open dispatch still reports), plus every repo with a mail
// directory on disk, so a dispatch whose whole fleet was killed still
// reaches its ended notice.
func (m *Manager) dispatchRepoIDs() ([]string, error) {
	seen := map[string]struct{}{}
	m.mu.Lock()
	for key := range m.instances {
		rid, _ := splitDaemonInstanceKey(key)
		seen[rid] = struct{}{}
	}
	m.mu.Unlock()
	home, err := config.GetConfigDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(home, "mail"))
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("list mail directories: %w", err)
	}
	for _, e := range entries {
		if e.IsDir() && config.ValidateRepoID(e.Name()) == nil {
			seen[e.Name()] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(seen)), nil
}

// noteDispatch checks one open dispatch against its session's current state
// and sends whichever notice is owed, once.
func (m *Manager) noteDispatch(repoID string, box *mailBox, d mail.Dispatch) {
	reason, idle := m.dispatchSessionState(repoID, d)
	if reason != "" {
		m.sendDispatchEndedNotice(repoID, box, d, reason)
		m.mu.Lock()
		delete(m.dispatchIdleSince, d.ID)
		m.mu.Unlock()
		return
	}
	if idle && d.IdleNoticeID == "" {
		// The idle clock is in-memory: a restart re-arms it (delaying the
		// notice), while the durable mark is what keeps it singular.
		m.mu.Lock()
		if m.dispatchIdleSince == nil {
			m.dispatchIdleSince = map[string]time.Time{}
		}
		since, tracked := m.dispatchIdleSince[d.ID]
		if !tracked {
			m.dispatchIdleSince[d.ID] = nowFunc()
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()
		if nowFunc().Sub(since) >= dispatchIdleNoticeAfter {
			m.sendDispatchIdleNotice(repoID, box, d)
		}
		return
	}
	if idle {
		// Notice already sent for this dispatch — nothing more to time.
		return
	}
	// Not idle — any recorded idle streak resets (the notice clock measures
	// CONTINUOUS idleness).
	m.mu.Lock()
	delete(m.dispatchIdleSince, d.ID)
	m.mu.Unlock()
}

// dispatchSessionState answers the two questions the sweep asks of an open
// dispatch's session: the ended transition to report ("" when the session
// is still tracked and live), and whether it is idle right now.
//
// "Ended" is exactly the transitions the contract names: the record is gone
// (kill removes it), or it carries the kill tombstone, or it is archived,
// dead, or lost past the restore-attempt window — the durable give-up the
// restore loop stamps. A Lost session still inside its restore attempts is
// not ended: recovery may still return it, and a revival must never find a
// failure notice already sent.
func (m *Manager) dispatchSessionState(repoID string, d mail.Dispatch) (endedReason string, idle bool) {
	m.mu.Lock()
	var inst *session.Instance
	for key, candidate := range m.instances {
		rid, _ := splitDaemonInstanceKey(key)
		if rid != repoID || candidate.ID != d.SessionID {
			continue
		}
		inst = candidate
		break
	}
	m.mu.Unlock()
	if inst == nil {
		// "Missing" is a kill only when the session's own record is gone too:
		// a repo whose load the daemon skipped (#603) keeps rows off
		// m.instances without ending them, and a row that failed to
		// materialize is likewise absent in memory but present on disk. Both
		// defer — the ended notice must wait for a view that actually saw the
		// session leave, or a false "ended without reporting" fires on a
		// still-running worker and permanently closes its dispatch (Codex on
		// #8254). Kill REMOVES the row, so persisted-absence is the signal.
		if m.dispatchRepoSkipped(repoID) || dispatchSessionPersisted(repoID, d.SessionID) {
			return "", false
		}
		return "was killed", false
	}
	view := inst.LifecycleView()
	switch {
	case view.UserKilled:
		return "was killed", false
	case view.Liveness == session.LiveArchived:
		return "was archived", false
	case view.Liveness == session.LiveDead:
		return "ended — the session is dead (its backing tmux/worktree vanished)", false
	case view.Liveness == session.LiveLost:
		if view.LostRestoreGaveUp {
			return "stayed lost past the restore-attempt window", false
		}
		return "", false
	}
	return "", view.Activity() == session.ActivityIdle
}

// dispatchRepoSkipped reports whether the repo's session view is flagged
// incomplete — instances.json corrupted/unreadable or its rows failed to
// materialize — so a dispatch's session missing from m.instances is not yet
// evidence it ended.
func (m *Manager) dispatchRepoSkipped(repoID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, sr := range m.skippedRepos {
		if sr.RepoID == repoID {
			return true
		}
	}
	return false
}

// dispatchSessionPersisted reports whether the session's ROW still exists in
// the repo's instances.json: the disk check a missing-in-memory session must
// pass before "was killed" is honest. A read that fails is conservatively
// "present" — an undecidable view must not mint a false ended notice.
func dispatchSessionPersisted(repoID, sessionID string) bool {
	raw, err := config.LoadRepoInstances(repoID)
	if err != nil {
		return true
	}
	var rows []session.InstanceData
	if err := json.Unmarshal(raw, &rows); err != nil {
		return true
	}
	for _, r := range rows {
		if r.ID == sessionID {
			return true
		}
	}
	return false
}

// sendDispatchEndedNotice mails the "ended without reporting" failure — a
// `failed` from `daemon` to report_to naming the session and its transition
// — then closes the dispatch as ended. Send first, mark after: the reverse
// would let a crash between them swallow the only notice a dispatcher ever
// gets; a resend after a crashed mark risks one duplicate, which a missing
// notice never risks.
func (m *Manager) sendDispatchEndedNotice(repoID string, box *mailBox, d mail.Dispatch, reason string) {
	if d.EndedNoticeID != "" {
		// The notice is already durable; a leftover open dispatch just needs
		// its close (for example, when a crash landed the mark but not the
		// end event).
		m.closeEndedDispatch(box, d, d.EndedNoticeID)
		return
	}
	// The snapshot check raced nothing yet — but a finish can land between
	// OpenDispatches() and this append. PublishDispatchNotice re-checks
	// "still this session's open record, still unmarked" under the store
	// lock, so a stale snapshot can never publish over a reported finish.
	stored, published, err := box.store.PublishDispatchNotice(d.SessionID, d.ID, mail.DispatchNoticeEnded, mail.Message{
		From:       "daemon",
		To:         d.ReportTo,
		Type:       mail.TypeFailed,
		Recipients: []string{d.ReportTo},
		Subject:    fmt.Sprintf("session %s ended without reporting", d.Title),
		Body:       fmt.Sprintf("session %q %s while holding an open dispatch — it never sent done or failed. The dispatch (%s) is now closed.", d.Title, reason, d.ID),
		ReplyTo:    d.ID,
	})
	if err != nil {
		log.WarningLog.Printf("mail dispatch: cannot send ended notice for %q: %v", d.Title, err)
		return
	}
	if !published {
		return
	}
	m.mailSignal(repoID)
	m.closeEndedDispatch(box, d, stored.ID)
}

// closeEndedDispatch retires an ended dispatch through the same dispatch_end
// record a worker's finish writes, marked finish="ended" and carrying the
// notice's message id. The close is keyed by DISPATCH id, never by session:
// a re-dispatch may already hold the session's open slot, and closing by
// session would retire the wrong record.
func (m *Manager) closeEndedDispatch(box *mailBox, d mail.Dispatch, noticeMessageID string) {
	if _, err := box.store.NoteDispatchNotice(d.ID, mail.DispatchNoticeEnded, noticeMessageID); err != nil {
		log.WarningLog.Printf("mail dispatch: cannot mark ended notice for %q: %v", d.Title, err)
	}
	if _, _, err := box.store.CloseDispatch(d.ID, mail.DispatchFinishEnded, noticeMessageID); err != nil {
		log.WarningLog.Printf("mail dispatch: cannot close ended dispatch for %q: %v", d.Title, err)
	}
}

// sendDispatchIdleNotice mails the one "idle without done" status the
// dispatch may ever carry — from `daemon` to report_to. The append and the
// once-ever mark land in PublishDispatchNotice's one lock, re-validated
// against the still-open record (Codex on #8254), so a finish that raced
// the sweep's snapshot cannot be followed by a notice about the lane it
// just closed.
func (m *Manager) sendDispatchIdleNotice(repoID string, box *mailBox, d mail.Dispatch) {
	_, published, err := box.store.PublishDispatchNotice(d.SessionID, d.ID, mail.DispatchNoticeIdle, mail.Message{
		From:       "daemon",
		To:         d.ReportTo,
		Type:       mail.TypeStatus,
		Recipients: []string{d.ReportTo},
		Subject:    fmt.Sprintf("session %s is idle without reporting done", d.Title),
		Body: fmt.Sprintf("session %q has been idle for over %s holding an open dispatch (%s) and has not sent done or failed — it may be waiting on a question.",
			d.Title, dispatchIdleNoticeAfter, d.ID),
		ReplyTo: d.ID,
	})
	if err != nil {
		log.WarningLog.Printf("mail dispatch: cannot send idle notice for %q: %v", d.Title, err)
		return
	}
	if !published {
		return
	}
	m.mailSignal(repoID)
}
