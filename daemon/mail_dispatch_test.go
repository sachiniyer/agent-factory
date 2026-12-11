package daemon

// The completion contract's daemon half (#8235 PR 4), pinned:
//
//   - af mail done/failed/blocked mails the caller's EFFECTIVE report_to with
//     reply_to = the current dispatch id, and closes the dispatch
//     (TestFinishDispatch_RoutesToEffectiveReportTo); a sessionless caller is
//     refused naming `af mail send --to` (TestFinishDispatch_SessionlessIsRefused).
//   - The open edges: create-with-prompt by a session/task, a send-prompt
//     from a session/task, and a report_to's type=message re-dispatch
//     (TestNoteSendDispatch_*, TestSendMailBriefRedispatches).
//   - THE HARD RULE: notices fire ONLY for sessions holding an OPEN dispatch
//     this code recorded — a pre-upgrade row with an effective report_to of
//     `human` produces zero notices, ever
//     (TestSweepDispatchNotices_NoDispatchNoNotice).
//   - Each notice is once per dispatch EVER — a second sweep, and a daemon
//     restart that re-reads the same mail log, sends nothing twice
//     (TestSweepDispatchNotices_EndedOnceAndSurvivesRestart,
//     TestSweepDispatchNotices_IdleOnce).

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/rpc"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
)

// mkReportSession is mkSession plus a stored report_to — the field every
// row this codebase's create writes (or, for a pre-upgrade row test, the
// field the read-time projection defaults). The row is persisted the same
// way persistRows does: refreshLocked re-derives the tracked set from disk,
// so an unpersisted fixture row is dropped by the first resolveActionSession
// refresh — the caller resolution every mail verb runs.
func (f *mailFixture) mkReportSession(t *testing.T, repoID, title, reportTo string) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{
		Title: title, Path: f.repoPath, Program: "claude", ReportTo: reportTo,
	})
	require.NoError(t, err)
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)
	f.mgr.mu.Lock()
	f.mgr.instances[daemonInstanceKey(repoID, title)] = inst
	f.mgr.mu.Unlock()
	f.persistTracked(t, repoID)
	return inst
}

func (f *mailFixture) openDispatch(t *testing.T, repoID string, inst *session.Instance, reportTo, via string) mail.Dispatch {
	t.Helper()
	box, err := f.mgr.mailStoreFor(repoID)
	require.NoError(t, err)
	d, opened, err := box.store.OpenDispatch(mail.Dispatch{
		SessionID: inst.ID, Title: inst.Title, ReportTo: reportTo, Via: via,
	})
	require.NoError(t, err)
	require.True(t, opened)
	return d
}

func (f *mailFixture) mailTo(t *testing.T, repoID, addr string) []mail.Message {
	t.Helper()
	box, err := f.mgr.mailStoreFor(repoID)
	require.NoError(t, err)
	return box.store.Unhandled(addr, mail.UnhandledFilter{})
}

// persistTracked rewrites the repo's instances.json from the tracked set —
// the same durable shape the manager's targeted writes leave.
func (f *mailFixture) persistTracked(t *testing.T, repoID string) {
	t.Helper()
	f.mgr.mu.Lock()
	var insts []*session.Instance
	for key, inst := range f.mgr.instances {
		if rid, _ := splitDaemonInstanceKey(key); rid == repoID {
			insts = append(insts, inst)
		}
	}
	f.mgr.mu.Unlock()
	f.persistRows(t, repoID, insts...)
}

// dropSession removes the session the way a kill does — from the tracked set
// AND from the persisted rows. The dispatch's session leaving both IS the
// ended transition; a row left on disk is the unmaterialized case instead.
func (f *mailFixture) dropSession(t *testing.T, repoID, title string) {
	t.Helper()
	f.dropSessionFromMemory(repoID, title)
	f.unpersistRow(t, repoID, title)
}

// dropSessionFromMemory removes only the tracked instance — the shape a row
// that failed to materialize takes: still persisted, absent from memory.
func (f *mailFixture) dropSessionFromMemory(repoID, title string) {
	f.mgr.mu.Lock()
	delete(f.mgr.instances, daemonInstanceKey(repoID, title))
	f.mgr.mu.Unlock()
}

// unpersistRow deletes one session's record from the repo's instances.json —
// the disk half of a kill.
func (f *mailFixture) unpersistRow(t *testing.T, repoID, title string) {
	t.Helper()
	raw, err := config.LoadRepoInstances(repoID)
	require.NoError(t, err)
	var rows []session.InstanceData
	require.NoError(t, json.Unmarshal(raw, &rows))
	var kept []session.InstanceData
	for _, r := range rows {
		if r.Title != title {
			kept = append(kept, r)
		}
	}
	out, err := json.Marshal(kept)
	require.NoError(t, err)
	require.NoError(t, config.LoadState().SaveInstances(repoID, out))
}

// simulateRestart drops the cached mailboxes and idle clocks: the next sweep
// re-opens the store from the same mail.jsonl, exactly a daemon restart's
// read path.
func (f *mailFixture) simulateRestart() {
	f.mgr.mailStores.mu.Lock()
	f.mgr.mailStores.boxes = nil
	f.mgr.mailStores.mu.Unlock()
	f.mgr.mu.Lock()
	f.mgr.dispatchIdleSince = nil
	f.mgr.mu.Unlock()
}

// --- af mail done/failed/blocked ----------------------------------------------

// Each verb mails the effective report_to — the stored report_to when the
// row carries one — with reply_to = the open dispatch's id, and closes that
// dispatch. A second finish reports nothing to reference: the mail still
// lands, reply_to empty.
func TestFinishDispatch_RoutesToEffectiveReportTo(t *testing.T) {
	f := newMailFixture(t)
	worker := f.mkReportSession(t, f.repoA, "worker", "peer")

	for _, verb := range []string{"done", "failed", "blocked"} {
		d := f.openDispatch(t, f.repoA, worker, "peer", mail.DispatchViaCreate)
		var resp FinishDispatchResponse
		require.NoError(t, f.cs.finishDispatch(FinishDispatchRequest{
			SessionID: worker.ID, Type: verb, Summary: "the report",
		}, &resp))
		assert.Equal(t, "peer", resp.To, "the finish reports to the EFFECTIVE report_to")
		assert.Equal(t, "worker", resp.From)
		assert.Equal(t, d.ID, resp.ReplyTo, "reply_to is the dispatch it closed")

		msgs := f.mailTo(t, f.repoA, "peer")
		require.NotEmpty(t, msgs)
		got := msgs[len(msgs)-1]
		assert.Equal(t, mail.Type(verb), got.Type)
		assert.Equal(t, d.ID, got.ReplyTo)
		assert.Equal(t, "the report", got.Body)

		box, err := f.mgr.mailStoreFor(f.repoA)
		require.NoError(t, err)
		assert.Empty(t, box.store.OpenDispatches(), "the dispatch is closed")
	}

	// A finish holding no open dispatch still reaches report_to — with
	// nothing to reference.
	var resp FinishDispatchResponse
	require.NoError(t, f.cs.finishDispatch(FinishDispatchRequest{
		SessionID: worker.ID, Type: "done",
	}, &resp))
	assert.Equal(t, "peer", resp.To)
	assert.Empty(t, resp.ReplyTo)
}

// The stored report_to is one effective-report_to arm; the pre-field arm —
// parent title, else human — must route too, because a session created
// before report_to existed can still be dispatched by PR 4's edges.
func TestFinishDispatch_FallsBackToProjectedReportTo(t *testing.T) {
	f := newMailFixture(t)
	worker := f.mkReportSession(t, f.repoA, "worker", "peer")
	// Strip the stored value: the row reports through the parent-less
	// projection, which is `human`.
	f.mgr.mu.Lock()
	f.mgr.instances[daemonInstanceKey(f.repoA, "worker")] = worker
	f.mgr.mu.Unlock()
	// NewInstance can't un-write reportTo — build the pre-field row shape
	// directly instead, the way a legacy record loads.
	legacy, err := session.NewInstance(session.InstanceOptions{
		Title: "legacy", Path: f.repoPath, Program: "claude",
	})
	require.NoError(t, err)
	legacy.SetStartedForTest(true)
	legacy.SetStatusForTest(session.Running)
	f.mgr.mu.Lock()
	f.mgr.instances[daemonInstanceKey(f.repoA, "legacy")] = legacy
	f.mgr.mu.Unlock()
	f.persistRows(t, f.repoA, f.me, f.peer, f.lurker, worker, legacy)

	var resp FinishDispatchResponse
	require.NoError(t, f.cs.finishDispatch(FinishDispatchRequest{
		SessionID: legacy.ID, Type: "done", Summary: "old lane finishing",
	}, &resp))
	assert.Equal(t, "human", resp.To, "a pre-field row's effective report_to is the projection")
	assert.Equal(t, "legacy", resp.From)
}

// Outside a session there is no report_to: the refusal names the verb a
// sessionless caller actually wants (api.md "Errors").
func TestFinishDispatch_SessionlessIsRefused(t *testing.T) {
	f := newMailFixture(t)
	var resp FinishDispatchResponse
	err := f.cs.finishDispatch(FinishDispatchRequest{
		RepoID: f.repoA, Type: "done", Summary: "from the desk",
	}, &resp)
	require.Error(t, err)
	assert.ErrorContains(t, err, MailNoReportToLead)
	assert.ErrorContains(t, err, "af mail send --to")
	assert.Equal(t, 409, mailHTTPStatus(t, err))
}

// A non-finish type is the bad-request refusal, never a stored message.
func TestFinishDispatch_UnknownTypeRefused(t *testing.T) {
	f := newMailFixture(t)
	var resp FinishDispatchResponse
	err := f.cs.finishDispatch(FinishDispatchRequest{
		SessionID: f.me.ID, Type: "ask",
	}, &resp)
	require.Error(t, err)
	assert.ErrorContains(t, err, MailBadRequestLead)
	assert.Equal(t, 400, mailHTTPStatus(t, err))
}

// An unappendable report must NOT consume the dispatch: the refusal lands
// before the close, so the worker fixes its call and finishes again — the
// dispatch is still there to reference.
func TestFinishDispatch_BadReportKeepsDispatch(t *testing.T) {
	f := newMailFixture(t)
	worker := f.mkReportSession(t, f.repoA, "worker", "peer")
	d := f.openDispatch(t, f.repoA, worker, "peer", mail.DispatchViaCreate)

	var resp FinishDispatchResponse
	err := f.cs.finishDispatch(FinishDispatchRequest{
		SessionID: worker.ID, Type: "done",
		Payload: json.RawMessage(`{"big":"` + strings.Repeat("x", mail.MaxPayloadBytes) + `"}`),
	}, &resp)
	require.Error(t, err)

	got := f.mustDispatch(t, f.repoA, worker.ID)
	assert.Equal(t, d.ID, got.ID, "a refused report must leave the dispatch open")

	// The corrected finish then closes it normally.
	require.NoError(t, f.cs.finishDispatch(FinishDispatchRequest{
		SessionID: worker.ID, Type: "done", Summary: "retried",
	}, &resp))
	assert.Equal(t, d.ID, resp.ReplyTo)
}

// A finish whose report landed but never fsynced IS stored — the same
// landed-but-unsynced class sendMail handles (#8302) — so the response
// carries the stored id plus the committed-outcome warning and waiters still
// wake, never a bare failure that loses the id and invites a retry
// duplicating the report. The seam finishes for real, then reports the
// unconfirmed durability.
func TestFinishDispatch_LandedUnsyncedReportStillReportsStored(t *testing.T) {
	f := newMailFixture(t)
	worker := f.mkReportSession(t, f.repoA, "worker", "me")

	// Open the repo's box so a generation channel exists to capture.
	_, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	gen := f.mgr.mailGeneration(f.repoA)
	require.NotNil(t, gen)

	prev := mailFinishWithReport
	t.Cleanup(func() { mailFinishWithReport = prev })
	mailFinishWithReport = func(b *mailBox, sessionID, finish string, m mail.Message) (mail.Message, mail.Dispatch, bool, error) {
		stored, closed, hasClosed, err := b.store.FinishWithReport(sessionID, finish, m)
		require.NoError(t, err)
		return stored, closed, hasClosed, fmt.Errorf("%w: injected fsync failure", mail.ErrDurabilityUnconfirmed)
	}

	var resp FinishDispatchResponse
	require.NoError(t, f.cs.finishDispatch(FinishDispatchRequest{
		SessionID: worker.ID, Type: "done", Summary: "shipped",
	}, &resp))
	require.NotEmpty(t, resp.ID, "a landed finish must still answer the stored id")
	committed, warning := resp.CommittedOutcome()
	require.True(t, committed, "the finish must report committed-with-warning, not a bare failure")
	assert.Contains(t, warning, "durability unconfirmed")
	assert.Equal(t, "me", resp.To)
	assert.Equal(t, "worker", resp.From)

	// The accepted report wakes long-pollers: the pre-finish generation closed.
	select {
	case <-gen:
	case <-time.After(3 * time.Second):
		t.Fatal("a landed-but-unsynced finish did not wake the repo's mail generation")
	}

	// And the stored report is really delivered: report_to's check claims it.
	msgs := f.mailTo(t, f.repoA, "me")
	require.Len(t, msgs, 1)
	assert.Equal(t, resp.ID, msgs[0].ID)
	assert.Equal(t, "shipped", msgs[0].Body)
}

// The composition #8302's guard missed on the finish side: the report lands
// and is indexed, but the dispatch close riding the same store call fails
// with a PLAIN error (errors.Join(nil, cerr), not ErrDurabilityUnconfirmed).
// The finish must still answer the stored id plus the committed-outcome
// marker, wake waiters, and let a retry dedupe against the id — never a bare
// failure that drops the id and invites a duplicate report. The seam drives
// the real composition: the report and its close really land, then a plain
// error stands in for the unlanded close's "append mail record" class.
func TestFinishDispatch_LandedReportWithPlainFollowupErrorReportsStored(t *testing.T) {
	f := newMailFixture(t)
	worker := f.mkReportSession(t, f.repoA, "worker", "me")
	f.openDispatch(t, f.repoA, worker, "me", mail.DispatchViaCreate)

	_, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	gen := f.mgr.mailGeneration(f.repoA)
	require.NotNil(t, gen)

	prev := mailFinishWithReport
	t.Cleanup(func() { mailFinishWithReport = prev })
	mailFinishWithReport = func(b *mailBox, sessionID, finish string, m mail.Message) (mail.Message, mail.Dispatch, bool, error) {
		stored, closed, hasClosed, ferr := b.store.FinishWithReport(sessionID, finish, m)
		require.NoError(t, ferr)
		require.NotEmpty(t, stored.ID)
		// The report LANDED; the dispatch close riding the same call failed
		// to land — a plain error, NOT the ErrDurabilityUnconfirmed class.
		return stored, closed, hasClosed, errors.New("append mail record: injected ENOSPC")
	}

	var resp FinishDispatchResponse
	require.NoError(t, f.cs.finishDispatch(FinishDispatchRequest{
		SessionID: worker.ID, Type: "done", Summary: "shipped",
	}, &resp))
	require.NotEmpty(t, resp.ID, "a landed report must still answer the stored id even with a plain follow-up error")
	committed, warning := resp.CommittedOutcome()
	require.True(t, committed, "a landed report with a plain follow-up error must report committed-with-warning, not a bare failure")
	assert.Contains(t, warning, "append mail record")
	assert.Equal(t, "me", resp.To)
	assert.Equal(t, "worker", resp.From)

	// The accepted report wakes long-pollers: the pre-finish generation closed.
	select {
	case <-gen:
	case <-time.After(3 * time.Second):
		t.Fatal("a landed finish with a plain follow-up error did not wake the repo's mail generation")
	}

	// And the stored report is really delivered — a retry that appended a
	// second copy would deliver it twice.
	msgs := f.mailTo(t, f.repoA, "me")
	require.Len(t, msgs, 1)
	assert.Equal(t, resp.ID, msgs[0].ID)
	assert.Equal(t, "shipped", msgs[0].Body)
}

// --- the open edges -------------------------------------------------------------

// The create edge: a session created WITH A PROMPT opens a dispatch only
// when a session, a sandbox stamp, or a task id claimed the create — a
// human's own create never dispatches even when it carries a prompt, and
// TaskOrigin alone (daemon-internal automation) claims nothing.
func TestCreateDispatchOpens_OnlyForClaimedPromptedCreates(t *testing.T) {
	f := newMailFixture(t)
	data := func(title string) session.InstanceData {
		inst := f.mkReportSession(t, f.repoA, title, "")
		d := inst.ToInstanceData()
		d.ReportTo = "me"
		return d
	}

	// A human create with a prompt: no claim — no dispatch.
	assert.False(t, createDispatchOpens(CreateSessionRequest{Prompt: "work"}, data("human-create")))

	// Daemon-internal automation: TaskOrigin with no TaskID is not a claim.
	assert.False(t, createDispatchOpens(CreateSessionRequest{Prompt: "work", TaskOrigin: true}, data("auto-create")))

	// The provable miss: a nil-error PromptNotDelivered verdict means the
	// worker never received the prompt — no lane mints (Codex on #8254).
	undelivered := data("missed-create")
	undelivered.LastPromptDeliveryStatus = session.PromptNotDelivered
	assert.False(t, createDispatchOpens(CreateSessionRequest{Prompt: "work", SessionID: f.me.ID}, undelivered))

	// An ambiguous verdict keeps its dispatch — the work may have landed.
	ambiguous := data("unverified-create")
	ambiguous.LastPromptDeliveryStatus = session.PromptCouldNotConfirm
	assert.True(t, createDispatchOpens(CreateSessionRequest{Prompt: "work", SessionID: f.me.ID}, ambiguous))

	// A session-claimed create with a delivered prompt opens.
	box, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	sessData := data("sess-create")
	sessData.LastPromptDeliveryStatus = session.PromptDelivered
	assert.True(t, createDispatchOpens(CreateSessionRequest{Prompt: "work", SessionID: f.me.ID}, sessData))
	f.mgr.recordCreateDispatch(box, sessData)
	d := f.mustDispatch(t, f.repoA, sessData.ID)
	assert.Equal(t, mail.DispatchViaCreate, d.Via)
	assert.Equal(t, "me", d.ReportTo)

	// A task-spawned create with a prompt opens.
	taskData := data("task-create")
	taskData.LastPromptDeliveryStatus = session.PromptDelivered
	assert.True(t, createDispatchOpens(CreateSessionRequest{Prompt: "work", TaskOrigin: true, TaskID: "task9"}, taskData))

	// No prompt on the create — nothing to answer for.
	idleData := data("noprompt-create")
	assert.False(t, createDispatchOpens(CreateSessionRequest{SessionID: f.me.ID}, idleData))
}

// A send-prompt from a session or a task opens a dispatch on the resolved
// target; the same edge from nobody (a human's send-prompt, a bare
// DeliverPrompt) opens nothing, and a second session-prompt to a working
// lane does not displace the open one — steering stays inside the dispatch.
func TestOpenSendDispatch_OpensOnlyForSessionOrTaskSenders(t *testing.T) {
	f := newMailFixture(t)

	// Human send-prompt: no claim — no dispatch.
	f.mgr.openSendDispatch(f.repoA, f.peer, SendPromptRequest{Title: "peer"})
	f.assertNoDispatch(t, f.repoA, f.peer.ID)

	// Daemon-internal automation (the account-handoff report) carries
	// TaskOrigin with NO TaskID — machinery noise, not a task delivery.
	f.mgr.openSendDispatch(f.repoA, f.peer, SendPromptRequest{TaskOrigin: true})
	f.assertNoDispatch(t, f.repoA, f.peer.ID)

	// A session's send-prompt opens the target's dispatch.
	_, opened := f.mgr.openSendDispatch(f.repoA, f.peer, SendPromptRequest{SessionID: f.me.ID})
	assert.True(t, opened)
	d := f.mustDispatch(t, f.repoA, f.peer.ID)
	assert.Equal(t, mail.DispatchViaSendPrompt, d.Via)
	assert.Equal(t, "human", d.ReportTo, "peer's effective report_to is the projection: no stored value, no parent")

	// A task-origin send-prompt also opens — on a lane holding none.
	_, opened = f.mgr.openSendDispatch(f.repoA, f.lurker, SendPromptRequest{TaskOrigin: true, TaskID: "task9"})
	assert.True(t, opened)
	d2 := f.mustDispatch(t, f.repoA, f.lurker.ID)
	assert.Equal(t, mail.DispatchViaSendPrompt, d2.Via)

	// A second session-prompt to peer must NOT supersede the open dispatch —
	// opened=false hands the caller the pre-existing record.
	d3, opened := f.mgr.openSendDispatch(f.repoA, f.peer, SendPromptRequest{SessionID: f.me.ID})
	assert.False(t, opened)
	assert.Equal(t, d.ID, d3.ID, "steering a mid-job lane keeps its dispatch")
}

// The send edge resolves on the resolved instance, not the request's scope —
// an unscoped send (empty RepoID, resolved by sendPromptGuarded) still
// records on the session it reached (Codex on #8254).
func TestOpenSendDispatch_UsesResolvedInstanceNotRequestScope(t *testing.T) {
	f := newMailFixture(t)

	// Request carries no repo id — the resolution already happened.
	_, opened := f.mgr.openSendDispatch(f.repoA, f.peer, SendPromptRequest{SessionID: f.me.ID})
	assert.True(t, opened)
	f.mustDispatch(t, f.repoA, f.peer.ID)

	// A nil instance (resolution failed) opens nothing.
	_, opened = f.mgr.openSendDispatch(f.repoA, nil, SendPromptRequest{SessionID: f.me.ID})
	assert.False(t, opened)
}

// A send that provably delivered nothing retires only the dispatch IT
// opened — closeUndeliveredDispatch by dispatch id — while an ambiguous
// verdict keeps it, and a dispatch the send did not open is never its to
// close (Codex on #8254: an unopened/delivered send must not mint or
// strand records).
func TestDispatchUndelivered_ClosesOnlyWhatThisSendOpened(t *testing.T) {
	f := newMailFixture(t)

	// This send opens the dispatch.
	d, opened := f.mgr.openSendDispatch(f.repoA, f.peer, SendPromptRequest{SessionID: f.me.ID})
	assert.True(t, opened)

	// The not-delivered verdict retires exactly this dispatch.
	assert.True(t, dispatchUndelivered(session.PromptNotDelivered, nil))
	f.mgr.closeUndeliveredDispatch(f.repoA, d.ID)
	f.assertNoDispatch(t, f.repoA, f.peer.ID)

	// An ambiguous verdict keeps the dispatch.
	assert.False(t, dispatchUndelivered(session.PromptSentUnverified, nil))
	assert.False(t, dispatchUndelivered(session.PromptDelivered, nil))
	d2, opened := f.mgr.openSendDispatch(f.repoA, f.peer, SendPromptRequest{SessionID: f.me.ID})
	assert.True(t, opened)
	assert.False(t, dispatchUndelivered(session.PromptCouldNotConfirm, fmt.Errorf("socket reply lost")))

	// A second send into the working lane does not own the record: even on a
	// proven-miss verdict it must not close the pre-existing dispatch.
	_, opened = f.mgr.openSendDispatch(f.repoA, f.peer, SendPromptRequest{SessionID: f.me.ID})
	assert.False(t, opened)
	assert.Equal(t, d2.ID, f.mustDispatch(t, f.repoA, f.peer.ID).ID)
}

// A brief to a session that is only PERSISTED — never materialized into
// m.instances, exactly the row expandMailAddress accepts for delivery —
// still gets its dispatch bookkeeping (Codex on #8254).
func TestSendMailBriefRedispathcesPersistedOnlyRecipient(t *testing.T) {
	f := newMailFixture(t)
	// Persisted row, NO live instance: report_to = me, like a live worker.
	row := f.mkReportSession(t, f.repoA, "disk-worker", "me")
	f.mgr.mu.Lock()
	delete(f.mgr.instances, daemonInstanceKey(f.repoA, "disk-worker"))
	f.mgr.mu.Unlock()

	f.send(t, SendMailRequest{SessionID: f.me.ID, To: "disk-worker", Type: "message", Body: "new brief"})
	d := f.mustDispatch(t, f.repoA, row.ID)
	assert.Equal(t, mail.DispatchViaBrief, d.Via)
	assert.Equal(t, "me", d.ReportTo)
}

// THE SOCKET HALF (Codex P1 on #8254): CallMail gates on mailMethods, but
// net/rpc only serves EXPORTED methods — an admitted name with no exported
// entrypoint dies at the socket with "can't find method", invisible to the
// in-process tests that call the handler directly. Every name the gate
// admits must be a net/rpc-shaped method on controlServer.
func TestMailMethods_AreAllServedByTheControlSocket(t *testing.T) {
	cs := reflect.TypeOf(&controlServer{})
	for name := range mailMethods {
		m, ok := cs.MethodByName(name)
		require.True(t, ok, "mailMethods admits %q but controlServer exports no %s — CallMail would die at the socket", name, name)
		assert.Equal(t, 3, m.Type.NumIn(), "%s must take (req, resp) over the receiver", name)
		assert.Equal(t, 1, m.Type.NumOut(), "%s must return error", name)
	}
}

// And the real registration: the service answers FinishDispatch over a pipe
// — the refusal proves the handler ran, not that rpc reported a missing
// method.
func TestFinishDispatch_ServedOverTheControlSocket(t *testing.T) {
	f := newMailFixture(t)
	server := rpc.NewServer()
	require.NoError(t, server.RegisterName(controlServiceName, f.cs),
		"the control service must expose FinishDispatch — it is the CLI's only path for af mail done|failed|blocked")
	srvConn, cliConn := net.Pipe()
	go server.ServeConn(srvConn)
	client := rpc.NewClient(cliConn)
	t.Cleanup(func() { _ = client.Close() })

	var resp FinishDispatchResponse
	err := client.Call(controlServiceName+".FinishDispatch",
		FinishDispatchRequest{RepoID: f.repoA, Type: "done", Summary: "from the desk"}, &resp)
	require.Error(t, err, "a sessionless finish must refuse")
	assert.NotContains(t, err.Error(), "can't find method", "the socket must SERVE the verb, not report it missing")
	assert.Contains(t, err.Error(), MailNoReportToLead, "the handler's own refusal, carried over gob")
}

func (f *mailFixture) mustDispatch(t *testing.T, repoID, sessionID string) mail.Dispatch {
	t.Helper()
	box, err := f.mgr.mailStoreFor(repoID)
	require.NoError(t, err)
	d, ok := box.store.OpenDispatchForSession(sessionID)
	require.True(t, ok, "expected an open dispatch")
	return d
}

func (f *mailFixture) assertNoDispatch(t *testing.T, repoID, sessionID string) {
	t.Helper()
	box, err := f.mgr.mailStoreFor(repoID)
	require.NoError(t, err)
	_, ok := box.store.OpenDispatchForSession(sessionID)
	assert.False(t, ok, "expected no dispatch")
}

// The re-dispatch edge: a type=message the recipient's own report_to sent
// opens a fresh dispatch — superseding the open one — while the same send
// from anyone else opens nothing.
func TestSendMailBriefRedispatches(t *testing.T) {
	f := newMailFixture(t)
	worker := f.mkReportSession(t, f.repoA, "worker", "me")

	// A non-report_to sender's brief opens nothing.
	f.send(t, SendMailRequest{SessionID: f.lurker.ID, To: "worker", Body: "unsolicited"})
	f.assertNoDispatch(t, f.repoA, worker.ID)

	// The report_to's type=message is a brief — it dispatches.
	f.send(t, SendMailRequest{SessionID: f.me.ID, To: "worker", Body: "first brief"})
	d1 := f.mustDispatch(t, f.repoA, worker.ID)
	assert.Equal(t, mail.DispatchViaBrief, d1.Via)
	assert.Equal(t, "me", d1.ReportTo)

	// A second brief supersedes and reopens — lane reuse.
	f.send(t, SendMailRequest{SessionID: f.me.ID, To: "worker", Body: "second brief"})
	d2 := f.mustDispatch(t, f.repoA, worker.ID)
	assert.NotEqual(t, d1.ID, d2.ID)

	// A done (not a message) from the report_to is a finish, never a brief:
	// sendMail routes types, and type != message must not re-dispatch.
	f.send(t, SendMailRequest{SessionID: f.me.ID, To: "worker", Type: "status", Body: "ping"})
	d3 := f.mustDispatch(t, f.repoA, worker.ID)
	assert.Equal(t, d2.ID, d3.ID, "a non-message send must not re-dispatch")
}

// --- the notices sweep ----------------------------------------------------------

// THE HARD RULE. A session nobody dispatched — a pre-upgrade row whose
// projected report_to is `human`, a human's own session — ends or sits idle
// and produces ZERO notices: the sweep only ever reads the open-dispatch
// set, and nothing pre-existing lives in it. This is the upgrade-flood pin:
// the F4 projection can never mint a notice.
func TestSweepDispatchNotices_NoDispatchNoNotice(t *testing.T) {
	f := newMailFixture(t)

	// An ended session with NO dispatch record — the pre-upgrade kill.
	f.dropSession(t, f.repoA, "lurker")
	// An idle session with NO dispatch record — the pre-upgrade straggler.
	f.peer.SetStatusForTest(session.Ready)

	f.mgr.sweepDispatchNotices()

	assert.Empty(t, f.mailTo(t, f.repoA, "human"), "no dispatch, no notice — the upgrade must not flood the operator")
	assert.Empty(t, f.mailTo(t, f.repoA, "peer"))
	assert.Empty(t, f.mailTo(t, f.repoA, "me"))
}

// "Ended without reporting": the session left the tracked set holding an
// open dispatch → ONE `failed` from `daemon` to report_to, the dispatch
// closed as ended — and neither a second sweep nor a daemon restart sends
// it again.
func TestSweepDispatchNotices_EndedOnceAndSurvivesRestart(t *testing.T) {
	f := newMailFixture(t)
	worker := f.mkReportSession(t, f.repoA, "worker", "me")
	d := f.openDispatch(t, f.repoA, worker, "me", mail.DispatchViaCreate)

	f.dropSession(t, f.repoA, "worker")
	f.mgr.sweepDispatchNotices()

	msgs := f.mailTo(t, f.repoA, "me")
	require.Len(t, msgs, 1)
	assert.Equal(t, mail.TypeFailed, msgs[0].Type)
	assert.Equal(t, "daemon", msgs[0].From)
	assert.Equal(t, d.ID, msgs[0].ReplyTo)
	assert.Contains(t, msgs[0].Subject, "worker")
	assert.Contains(t, msgs[0].Subject, "ended without reporting")

	// The dispatch is closed; a second sweep has nothing open to notice.
	f.mgr.sweepDispatchNotices()
	assert.Len(t, f.mailTo(t, f.repoA, "me"), 1, "a second sweep must not re-notice")

	// A daemon restart re-reads the same log: the durable marks stand.
	f.simulateRestart()
	f.mgr.sweepDispatchNotices()
	assert.Len(t, f.mailTo(t, f.repoA, "me"), 1, "a restarted daemon must not resend the ended notice")
}

// "Idle without done": a still-live session idle past the window holding an
// open dispatch gets ONE `status` from `daemon` — the dispatch stays open
// for the worker's real finish — and a restart does not double it.
func TestSweepDispatchNotices_IdleOnce(t *testing.T) {
	f := newMailFixture(t)
	worker := f.mkReportSession(t, f.repoA, "worker", "me")
	d := f.openDispatch(t, f.repoA, worker, "me", mail.DispatchViaSendPrompt)
	worker.SetStatusForTest(session.Ready) // LiveReady → ActivityIdle

	// First sight starts the continuous-idle clock — no notice yet.
	f.mgr.sweepDispatchNotices()
	assert.Empty(t, f.mailTo(t, f.repoA, "me"))

	// Past the window: exactly one status notice.
	f.mgr.mu.Lock()
	f.mgr.dispatchIdleSince[d.ID] = time.Now().Add(-dispatchIdleNoticeAfter - time.Minute)
	f.mgr.mu.Unlock()
	f.mgr.sweepDispatchNotices()

	msgs := f.mailTo(t, f.repoA, "me")
	require.Len(t, msgs, 1)
	assert.Equal(t, mail.TypeStatus, msgs[0].Type)
	assert.Equal(t, "daemon", msgs[0].From)
	assert.Equal(t, d.ID, msgs[0].ReplyTo)
	assert.Contains(t, msgs[0].Subject, "idle")

	// Still open for the worker's finish — and the notice is once ever.
	f.mgr.sweepDispatchNotices()
	assert.Len(t, f.mailTo(t, f.repoA, "me"), 1)

	f.simulateRestart()
	f.mgr.sweepDispatchNotices()
	assert.Len(t, f.mailTo(t, f.repoA, "me"), 1, "the durable mark survives the restart")
	box, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	assert.Len(t, box.store.OpenDispatches(), 1, "the idle notice leaves the dispatch open")

	// And the lane can still report: the worker's done closes it normally.
	var resp FinishDispatchResponse
	require.NoError(t, f.cs.finishDispatch(FinishDispatchRequest{
		SessionID: worker.ID, Type: "done", Summary: "answered late",
	}, &resp))
	assert.Equal(t, d.ID, resp.ReplyTo)
	assert.Empty(t, box.store.OpenDispatches())
}

// THE DEFERRAL RULE (Codex on #8254): a session missing from m.instances is
// only "was killed" when the persisted row is gone too AND the repo's view is
// complete. A skipped repo (corrupted/unreadable load) or a still-persisted
// row that failed to materialize must DEFER the ended notice — a false
// "ended" on a live worker permanently closes its dispatch.
func TestSweepDispatchNotices_SkippedOrUnmaterializedDefers(t *testing.T) {
	f := newMailFixture(t)
	worker := f.mkReportSession(t, f.repoA, "worker", "me")
	f.openDispatch(t, f.repoA, worker, "me", mail.DispatchViaCreate)

	// Case 1: row still persisted, instance dropped from memory (failed to
	// materialize) — defer, dispatch stays open, no notice.
	f.dropSessionFromMemory(f.repoA, "worker")
	f.mgr.sweepDispatchNotices()
	assert.Empty(t, f.mailTo(t, f.repoA, "me"), "persisted row still exists — must defer, not report ended")
	f.mustDispatch(t, f.repoA, worker.ID)

	// Case 2: row removed from disk too — the genuine kill.
	f.persistRows(t, f.repoA, f.me, f.peer, f.lurker) // worker no longer persisted
	f.mgr.sweepDispatchNotices()
	msgs := f.mailTo(t, f.repoA, "me")
	require.Len(t, msgs, 1, "once the row is gone, the ended notice fires")
	assert.Equal(t, mail.TypeFailed, msgs[0].Type)
}

func TestSweepDispatchNotices_SkippedRepoDefers(t *testing.T) {
	f := newMailFixture(t)
	worker := f.mkReportSession(t, f.repoA, "worker", "me")
	f.openDispatch(t, f.repoA, worker, "me", mail.DispatchViaCreate)

	// Repo flagged skipped (corrupted load) + session killed → defer.
	f.dropSession(t, f.repoA, "worker")
	f.mgr.mu.Lock()
	f.mgr.skippedRepos = []SkippedRepo{{RepoID: f.repoA, Reason: SkippedRepoReasonCorruptedInstancesJSON}}
	f.mgr.mu.Unlock()
	f.mgr.sweepDispatchNotices()
	assert.Empty(t, f.mailTo(t, f.repoA, "me"), "a skipped repo's missing rows are not kills")
	f.mustDispatch(t, f.repoA, worker.ID)

	// Once the view is complete again and the row is genuinely gone, the
	// notice fires.
	f.mgr.mu.Lock()
	f.mgr.skippedRepos = nil
	f.mgr.mu.Unlock()
	f.mgr.sweepDispatchNotices()
	assert.Len(t, f.mailTo(t, f.repoA, "me"), 1)
}

// Activity resets the clock: an idle streak followed by work must restart
// the 20-minute count — the notice measures CONTINUOUS idleness.
func TestSweepDispatchNotices_IdleClockResetsOnActivity(t *testing.T) {
	f := newMailFixture(t)
	worker := f.mkReportSession(t, f.repoA, "worker", "me")
	d := f.openDispatch(t, f.repoA, worker, "me", mail.DispatchViaSendPrompt)

	worker.SetStatusForTest(session.Ready)
	f.mgr.sweepDispatchNotices() // clock starts

	// Back to work before the window — the streak is dropped.
	worker.SetStatusForTest(session.Running)
	f.mgr.sweepDispatchNotices()
	f.mgr.mu.Lock()
	_, dropped := f.mgr.dispatchIdleSince[d.ID]
	f.mgr.mu.Unlock()
	assert.False(t, dropped, "activity must drop the idle streak")

	// Idle again: the streak restarts from now, not from the first sight.
	worker.SetStatusForTest(session.Ready)
	f.mgr.sweepDispatchNotices()
	assert.Empty(t, f.mailTo(t, f.repoA, "me"), "the streak reset — no notice from the pre-activity clock")

	f.mgr.mu.Lock()
	since, tracked := f.mgr.dispatchIdleSince[d.ID]
	f.mgr.mu.Unlock()
	require.True(t, tracked)
	assert.WithinDuration(t, time.Now(), since, time.Minute, "the idle clock restarted at the new streak")
}
