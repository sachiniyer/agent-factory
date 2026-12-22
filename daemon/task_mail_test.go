package daemon

// Task mail delivery (task_mail.go), pinned:
//
//   - prompt stays the default: a legacy or explicit-prompt task asks the
//     daemon to type (TestDeliverTaskPromptRun_PassesTheDeliveryMode);
//   - mail mode stores the rendered prompt from task:<id> with the task name
//     as subject, records "mailed", and never reaches the paste path — even
//     for a busy, attached, or usage-limited target
//     (TestDeliverTaskMail_StoresAndNeverPastes);
//   - a refusal the store makes (the body cap) fails the run visibly and
//     stores nothing (TestDeliverTaskMail_BodyCapFailsTheRun,
//     TestDeliverTaskPromptRun_WatchMailRefusalRecordsErrored);
//   - a watch burst into a target that stays busy throughout stores every
//     line, nudges once when it goes idle, and af mail check returns all of
//     them in order (TestTaskMailWatchBurstIntoABusyTarget).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

func (f *mailFixture) mailReq(title, body string) DeliverPromptRequest {
	return DeliverPromptRequest{
		Title: title, RepoPath: f.repoPath, Prompt: body,
		TaskOrigin: true, TaskID: "tm0001", DeferWhileAttached: true,
		Deliver: task.DeliverMail, MailSubject: "nightly review",
	}
}

func TestDeliverTaskMail_StoresAndNeverPastes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *mailFixture)
	}{
		{"busy target", func(f *mailFixture) {}}, // fixture sessions are Running
		{"idle target", func(f *mailFixture) { f.me.SetStatusForTest(session.Ready) }},
		{"attached target", func(f *mailFixture) {
			f.mgr.PauseStatusPollFor(f.repoA, f.me.Title, f.me.ID, "tui")
		}},
		{"usage-limited target", func(f *mailFixture) { f.me.SetLimitReached(time.Now().Add(time.Hour)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMailFixture(t)
			tc.setup(f)
			before := f.me.ToInstanceData().LastPromptDeliveryStatus

			status, delivery, retained, created, err := f.mgr.deliverPromptWithOutcome(f.mailReq("me", "review the diff"))
			require.NoError(t, err, "the paste path would fail here: the fixture has no pane")
			assert.Equal(t, TaskStatusMailed, status)
			assert.Equal(t, session.PromptCouldNotConfirm, delivery, "no pane evidence is claimed")
			assert.False(t, retained)
			assert.Empty(t, created.ID, "an existing target is not re-created")
			assert.Equal(t, before, f.me.ToInstanceData().LastPromptDeliveryStatus,
				"nothing was typed, so no delivery evidence was recorded")

			msgs := f.mailTo(t, f.repoA, "me")
			require.Len(t, msgs, 1)
			assert.Equal(t, "task:tm0001", msgs[0].From)
			assert.Equal(t, "me", msgs[0].To)
			assert.Equal(t, mail.TypeMessage, msgs[0].Type)
			assert.Equal(t, "nightly review", msgs[0].Subject)
			assert.Equal(t, "review the diff", msgs[0].Body)
		})
	}
}

func TestDeliverTaskMail_BodyCapFailsTheRun(t *testing.T) {
	f := newMailFixture(t)
	_, _, _, _, err := f.mgr.deliverPromptWithOutcome(f.mailReq("me", strings.Repeat("x", mail.MaxBodyBytes+1)))
	require.Error(t, err)
	assert.True(t, isTaskMailRefusal(err), "the refusal carries its wire lead: %v", err)
	assert.True(t, isNotAttemptedErr(err), "nothing was stored, so a watch slot is refunded")
	assert.Contains(t, err.Error(), "64 KiB")
	assert.Empty(t, f.mailTo(t, f.repoA, "me"), "a refused mail is never partly stored")
}

// stubDeliverThroughManager routes the task delivery RPC straight into the
// fixture's manager, the in-process half of the loopback.
func stubDeliverThroughManager(t *testing.T, f *mailFixture) *[]DeliverPromptRequest {
	t.Helper()
	var seen []DeliverPromptRequest
	orig := deliverPromptForTask
	deliverPromptForTask = func(req DeliverPromptRequest) (taskPromptDeliveryResult, error) {
		seen = append(seen, req)
		status, delivery, retained, created, err := f.mgr.deliverPromptWithOutcome(req)
		return taskPromptDeliveryResult{
			status: status, deliveryStatus: delivery, promptRetained: retained,
			sessionID: created.ID, sessionCreatedAt: created.CreatedAt,
		}, err
	}
	t.Cleanup(func() { deliverPromptForTask = orig })
	return &seen
}

func TestDeliverTaskPromptRun_PassesTheDeliveryMode(t *testing.T) {
	f := newMailFixture(t)
	var seen []DeliverPromptRequest
	orig := deliverPromptForTask
	deliverPromptForTask = func(req DeliverPromptRequest) (taskPromptDeliveryResult, error) {
		seen = append(seen, req)
		return taskPromptDeliveryResult{status: "sent", deliveryStatus: session.PromptDelivered}, nil
	}
	t.Cleanup(func() { deliverPromptForTask = orig })

	legacy := &task.Task{ID: "leg01", TargetSession: "me", ProjectPath: f.repoPath, Enabled: true}
	status, _, err := deliverTaskPromptRun(legacy, "p", true, new(task.RunKey))
	require.NoError(t, err)
	assert.Equal(t, "sent", status)
	require.Len(t, seen, 1)
	assert.Equal(t, task.DeliverPrompt, seen[0].Deliver, "a task with no mode on disk types its prompt")

	mailed := &task.Task{ID: "mail1", Name: "nightly", TargetSession: "me", ProjectPath: f.repoPath, Deliver: task.DeliverMail, Enabled: true}
	_, _, err = deliverTaskPromptRun(mailed, "p", true, new(task.RunKey))
	require.NoError(t, err)
	require.Len(t, seen, 2)
	assert.Equal(t, task.DeliverMail, seen[1].Deliver)
	assert.Equal(t, "nightly", seen[1].MailSubject)
}

func TestDeliverTaskPromptRun_WatchMailRefusalRecordsErrored(t *testing.T) {
	f := newMailFixture(t)
	stubDeliverThroughManager(t, f)
	require.NoError(t, task.AddTask(task.Task{
		ID: "wcap01", WatchCmd: "true", TargetSession: "me", Deliver: task.DeliverMail,
		ProjectPath: f.repoPath, Program: "claude", Enabled: true,
	}))
	tk, err := task.GetTask("wcap01")
	require.NoError(t, err)

	_, _, err = deliverTaskPromptRun(tk, strings.Repeat("x", mail.MaxBodyBytes+1), true, new(task.RunKey))
	require.Error(t, err)
	assert.True(t, isNotAttemptedErr(err), "the event re-queues with its slot refunded")
	stored, err := task.GetTask("wcap01")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(stored.LastRunStatus, "errored: "), "the refusal is visible on the row: %q", stored.LastRunStatus)
	assert.Contains(t, stored.LastRunStatus, taskMailRefusedLead)
}

// stubPump replaces the pump's two pane-facing seams: the composer proof and
// the guarded send. The send stub runs the real guard — exactly what
// sendPromptGuarded does under the op lock — and records what would be typed.
type pumpStub struct {
	composerEmpty bool
	sends         []SendPromptRequest
	status        session.PromptDeliveryStatus
	err           error
}

func stubPump(t *testing.T, f *mailFixture) *pumpStub {
	t.Helper()
	p := &pumpStub{composerEmpty: true, status: session.PromptDelivered}
	origComposer, origSend := mailPumpComposerEmpty, mailPumpSend
	mailPumpComposerEmpty = func(*session.Instance) bool { return p.composerEmpty }
	mailPumpSend = func(m *Manager, req SendPromptRequest, guard func(*session.Instance, string) error) (session.PromptDeliveryStatus, error) {
		m.mu.Lock()
		inst := m.instances[daemonInstanceKey(req.RepoID, req.Title)]
		m.mu.Unlock()
		if gerr := guard(inst, req.RepoID); gerr != nil {
			return session.PromptCouldNotConfirm, notAttempted(gerr)
		}
		p.sends = append(p.sends, req)
		return p.status, p.err
	}
	t.Cleanup(func() { mailPumpComposerEmpty, mailPumpSend = origComposer, origSend })
	return p
}

func TestTaskMailWatchBurstIntoABusyTarget(t *testing.T) {
	f := newMailFixture(t)
	pump := stubPump(t, f)
	stubDeliverThroughManager(t, f)
	require.NoError(t, task.AddTask(task.Task{
		ID: "wburst", WatchCmd: "true", Prompt: "event: {{line}}", TargetSession: "me",
		Deliver: task.DeliverMail, ProjectPath: f.repoPath, Program: "claude", Enabled: true,
	}))

	// The target is busy (Running) for the whole burst, and the pump runs
	// between lines, as the poll would.
	const burst = 40
	for i := 0; i < burst; i++ {
		require.NoError(t, deliverWatchEvent("wburst", fmt.Sprintf("line-%02d", i)), "line %d", i)
		f.mgr.pumpTaskMail()
	}
	assert.Empty(t, pump.sends, "a busy target is never typed into")
	require.Len(t, f.mailTo(t, f.repoA, "me"), burst, "every line is stored")
	stored, err := task.GetTask("wburst")
	require.NoError(t, err)
	assert.Equal(t, TaskStatusMailed, stored.LastRunStatus)

	// Idle: exactly one nudge, covering the whole burst.
	f.me.SetStatusForTest(session.Ready)
	f.mgr.pumpTaskMail()
	f.mgr.pumpTaskMail()
	require.Len(t, pump.sends, 1, "one nudge per batch")
	assert.Equal(t, fmt.Sprintf("You have %d new af messages. Run: af mail check", burst), pump.sends[0].Prompt)
	assert.True(t, pump.sends[0].TaskOrigin, "the nudge takes the automated limit fence and answers no attention")
	assert.Empty(t, pump.sends[0].TaskID, "the nudge opens no dispatch")

	var check CheckMailResponse
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.me.ID}, &check))
	require.Len(t, check.Messages, burst)
	for i, msg := range check.Messages {
		assert.Equal(t, fmt.Sprintf("event: line-%02d", i), msg.Body, "message %d out of order", i)
		assert.Equal(t, "task:wburst", msg.From)
	}
}

func (f *mailFixture) taskMail(t *testing.T, to, body string) mail.Message {
	t.Helper()
	box, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	m, err := box.store.Append(mail.Message{From: "task:pump01", To: to, Recipients: []string{to}, Type: mail.TypeMessage, Subject: "s", Body: body})
	require.NoError(t, err)
	return m
}

func (f *mailFixture) message(t *testing.T, id string) mail.Message {
	t.Helper()
	box, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	m, err := box.store.Get(id)
	require.NoError(t, err)
	return m
}

func TestMailPump_RefusesEachFailingCondition(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *mailFixture, p *pumpStub)
	}{
		{"busy", func(f *mailFixture, p *pumpStub) { f.me.SetStatusForTest(session.Running) }},
		{"no runtime", func(f *mailFixture, p *pumpStub) { f.me.SetStartedForTest(false) }},
		{"usage limit", func(f *mailFixture, p *pumpStub) { f.me.SetLimitReached(time.Now().Add(time.Hour)) }},
		{"TUI attached", func(f *mailFixture, p *pumpStub) {
			f.mgr.PauseStatusPollFor(f.repoA, f.me.Title, f.me.ID, "tui")
		}},
		{"another attention request", func(f *mailFixture, p *pumpStub) {
			_, err := f.me.SetAttention("waiting on you", time.Now())
			require.NoError(t, err)
		}},
		{"composer not provably empty", func(f *mailFixture, p *pumpStub) { p.composerEmpty = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMailFixture(t)
			p := stubPump(t, f)
			f.me.SetStatusForTest(session.Ready)
			tc.setup(f, p)
			m := f.taskMail(t, "me", "work")

			f.mgr.pumpTaskMail()
			assert.Empty(t, p.sends, "nothing is typed")
			assert.NotContains(t, f.message(t, m.ID).NudgedAt, "me", "a refused nudge is retried on a later poll")
		})
	}
}

func TestMailPump_GuardRechecksUnderTheLock(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	f.me.SetStatusForTest(session.Ready)
	m := f.taskMail(t, "me", "work")
	// The pre-check passes; the composer fills before the guarded send.
	calls := 0
	mailPumpComposerEmpty = func(*session.Instance) bool { calls++; return calls == 1 }

	f.mgr.pumpTaskMail()
	assert.Empty(t, p.sends)
	assert.NotContains(t, f.message(t, m.ID).NudgedAt, "me")
}

func TestMailPump_OneNudgePerBatchAndRestartDoesNotRenudge(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	f.me.SetStatusForTest(session.Ready)
	a := f.taskMail(t, "me", "one")
	b := f.taskMail(t, "me", "two")

	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1)
	assert.Equal(t, "You have 2 new af messages. Run: af mail check", p.sends[0].Prompt)
	assert.Contains(t, f.message(t, a.ID).NudgedAt, "me")
	assert.Contains(t, f.message(t, b.ID).NudgedAt, "me")

	f.mgr.pumpTaskMail()
	assert.Len(t, p.sends, 1, "already-nudged mail is not nudged again")

	f.simulateRestart()
	f.mgr.pumpTaskMail()
	assert.Len(t, p.sends, 1, "the durable mark survives a restart")

	f.taskMail(t, "me", "three")
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 2, "new mail may nudge again")
	assert.Equal(t, "You have 3 new af messages. Run: af mail check", p.sends[1].Prompt)
}

func TestMailPump_OrdinaryMailNeverWakes(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	f.me.SetStatusForTest(session.Ready)
	f.send(t, SendMailRequest{SessionID: f.peer.ID, To: "me", Subject: "hi", Body: "agent mail"})

	f.mgr.pumpTaskMail()
	assert.Empty(t, p.sends, "agent-to-agent mail behaves exactly as before")
	assert.Nil(t, f.me.Attention())
}

func TestMailPump_VerdictsDecideTheMark(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     session.PromptDeliveryStatus
		err        error
		wantNudged bool
	}{
		{"delivered", session.PromptDelivered, nil, true},
		{"unverified is ambiguous: marked", session.PromptSentUnverified, nil, true},
		{"ambiguous transport error: marked", session.PromptCouldNotConfirm, errors.New("socket closed"), true},
		{"proven not delivered: retried", session.PromptNotDelivered, nil, false},
		{"refused before transport: retried", session.PromptCouldNotConfirm, notAttempted(errors.New("teardown")), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMailFixture(t)
			p := stubPump(t, f)
			p.status, p.err = tc.status, tc.err
			f.me.SetStatusForTest(session.Ready)
			m := f.taskMail(t, "me", "work")
			f.mgr.pumpTaskMail()
			_, nudged := f.message(t, m.ID).NudgedAt["me"]
			assert.Equal(t, tc.wantNudged, nudged)
		})
	}
}

func setTaskMailAttentionAfter(t *testing.T, d time.Duration) {
	t.Helper()
	orig := taskMailAttentionAfter
	taskMailAttentionAfter = d
	t.Cleanup(func() { taskMailAttentionAfter = orig })
}

func TestMailPump_FlagsUnreadMailOncePerBatchAndClearsWhenHandled(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	f.me.SetStatusForTest(session.Ready)
	setTaskMailAttentionAfter(t, time.Hour)
	m := f.taskMail(t, "me", "work")

	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1, "nudged first")
	assert.Nil(t, f.me.Attention(), "inside the window nothing is raised")

	// Past the window and still unread: needs-you, owned by the pump.
	setTaskMailAttentionAfter(t, 0)
	f.mgr.pumpTaskMail()
	a := f.me.Attention()
	require.NotNil(t, a)
	assert.Equal(t, session.AttentionOriginTaskMail, a.Origin)
	assert.Contains(t, a.Reason, "af mail check")
	assert.Contains(t, f.message(t, m.ID).FlaggedAt, "me")
	assert.Equal(t, a.Origin, persistedInstanceByTitle(t, f.repoA, "me").Attention.Origin, "the flag is persisted")
	assert.Len(t, p.sends, 1, "there is no repeating nudge")

	// The user dismisses it: the same batch is never raised again.
	_, cleared := f.me.ClearAttention(a.SetAt)
	require.True(t, cleared)
	f.mgr.pumpTaskMail()
	f.simulateRestart()
	f.mgr.pumpTaskMail()
	assert.Nil(t, f.me.Attention(), "once per batch")

	// A new batch goes overdue: raised again, then cleared once handled.
	f.taskMail(t, "me", "more")
	f.mgr.pumpTaskMail() // nudges the new mail
	f.mgr.pumpTaskMail() // window 0: overdue at once
	require.NotNil(t, f.me.Attention())
	var check CheckMailResponse
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.me.ID}, &check))
	f.mgr.pumpTaskMail()
	assert.Nil(t, f.me.Attention(), "handling the mail clears the pump's request")
}

func TestMailPump_FlagsMailThatCouldNeverBeNudged(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	p.composerEmpty = false // the nudge is never possible
	setTaskMailAttentionAfter(t, 0)
	f.me.SetStatusForTest(session.Ready)
	m := f.taskMail(t, "me", "work")

	f.mgr.pumpTaskMail()
	assert.Empty(t, p.sends)
	require.NotNil(t, f.me.Attention(), "measured from arrival when no nudge was possible")
	assert.Contains(t, f.message(t, m.ID).FlaggedAt, "me")
}

func TestMailPump_LimitParkedSessionIsNotFlaggedTwice(t *testing.T) {
	f := newMailFixture(t)
	stubPump(t, f)
	setTaskMailAttentionAfter(t, 0)
	f.me.SetLimitReached(time.Now().Add(time.Hour))
	m := f.taskMail(t, "me", "work")

	f.mgr.pumpTaskMail()
	assert.Nil(t, f.me.Attention())
	assert.NotContains(t, f.message(t, m.ID).FlaggedAt, "me", "raised later if it comes back still unread")
}

func TestDeliverTaskMail_RefusesAnUnaddressableTarget(t *testing.T) {
	f := newMailFixture(t)
	err := f.mgr.storeTaskMail(f.repoA, f.mailReq("human", "hi"))
	require.Error(t, err)
	assert.True(t, isTaskMailRefusal(err))
	assert.Empty(t, f.mailTo(t, f.repoA, "human"), "a task never mails the operator's inbox")
}
