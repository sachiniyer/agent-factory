package daemon

// Task mail delivery (task_mail.go), pinned:
//
//   - the stored choice reaches the daemon as stored, no choice as ""
//     (TestDeliverTaskPromptRun_PassesTheDeliveryMode), and no choice
//     resolves to mail only for a target the pump can wake, to prompt for
//     every other target (TestResolveTaskDelivery_PerTarget,
//     TestDeliverTaskDefault_MailsAWakeableTargetAndTypesTheRest);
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
	"github.com/sachiniyer/agent-factory/session/tmux"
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
	assert.Empty(t, seen[0].Deliver, "no choice on disk is resolved by the daemon, under the target lock")

	chosen := &task.Task{ID: "pr01", TargetSession: "me", ProjectPath: f.repoPath, Deliver: task.DeliverPrompt, Enabled: true}
	_, _, err = deliverTaskPromptRun(chosen, "p", true, new(task.RunKey))
	require.NoError(t, err)
	require.Len(t, seen, 2)
	assert.Equal(t, task.DeliverPrompt, seen[1].Deliver)
	seen = seen[:1]

	mailed := &task.Task{ID: "mail1", Name: "nightly", TargetSession: "me", ProjectPath: f.repoPath, Deliver: task.DeliverMail, Enabled: true}
	_, _, err = deliverTaskPromptRun(mailed, "p", true, new(task.RunKey))
	require.NoError(t, err)
	require.Len(t, seen, 2)
	assert.Equal(t, task.DeliverMail, seen[1].Deliver)
	assert.Equal(t, "nightly", seen[1].MailSubject)
}

// useRealDeliveryDefault undoes TestMain's pin for one test.
func useRealDeliveryDefault(t *testing.T) {
	orig := resolveDefaultDelivery
	resolveDefaultDelivery = task.ResolveDelivery
	t.Cleanup(func() { resolveDefaultDelivery = orig })
}

// mkAgentSession registers a live session running agent (a program enum or
// command) — mkSession's twin for targets other than claude.
func (f *mailFixture) mkAgentSession(t *testing.T, title, program string) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: f.repoPath, Program: program})
	require.NoError(t, err)
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Ready)
	f.mgr.mu.Lock()
	f.mgr.instances[daemonInstanceKey(f.repoA, title)] = inst
	f.mgr.mu.Unlock()
	return inst
}

// TestResolveTaskDelivery_PerTarget is the daemon half of the mail default:
// every target the pump cannot wake — an agent without a composer proof, an
// unknown program, an address no session can own, a prompt over the body
// limit — is typed into, and an explicit choice is never second-guessed.
func TestResolveTaskDelivery_PerTarget(t *testing.T) {
	useRealDeliveryDefault(t)
	f := newMailFixture(t) // "me" runs claude
	for _, program := range []string{"codex", "gemini", "aider", "amp", "opencode", "devin", "my-wrapper --flag"} {
		f.mkAgentSession(t, "on-"+strings.Fields(program)[0], program)
	}
	req := func(title, deliver, program, prompt string) DeliverPromptRequest {
		r := f.mailReq(title, prompt)
		r.Deliver, r.Program = deliver, program
		return r
	}
	for _, tc := range []struct {
		name   string
		req    DeliverPromptRequest
		exists bool
		want   string
	}{
		{"existing claude target", req("me", "", "", "p"), true, task.DeliverMail},
		{"existing codex target: not yet proven in every theme", req("on-codex", "", "", "p"), true, task.DeliverPrompt},
		{"existing gemini target", req("on-gemini", "", "", "p"), true, task.DeliverPrompt},
		{"existing aider target", req("on-aider", "", "", "p"), true, task.DeliverPrompt},
		{"existing amp target", req("on-amp", "", "", "p"), true, task.DeliverPrompt},
		{"existing opencode target", req("on-opencode", "", "", "p"), true, task.DeliverPrompt},
		{"existing devin target", req("on-devin", "", "", "p"), true, task.DeliverPrompt},
		{"existing custom-program target", req("on-my-wrapper", "", "", "p"), true, task.DeliverPrompt},
		{"on record but not loaded", req("ghost", "", "claude", "p"), true, task.DeliverPrompt},
		{"missing target auto-created as codex", req("new-lane", "", "codex", "p"), false, task.DeliverPrompt},
		{"missing target auto-created as claude", req("new-lane", "", "claude", "p"), false, task.DeliverPrompt},
		{"missing target auto-created as gemini", req("new-lane", "", "gemini", "p"), false, task.DeliverPrompt},
		{"target is the operator's address", req("human", "", "claude", "p"), false, task.DeliverPrompt},
		{"explicit mail to a missing target", req("new-lane", "mail", "claude", "p"), false, task.DeliverMail},
		{"prompt over the mail body limit", req("me", "", "", strings.Repeat("x", mail.MaxBodyBytes+1)), true, task.DeliverPrompt},
		{"explicit prompt to claude", req("me", "prompt", "", "p"), true, task.DeliverPrompt},
		{"explicit mail to gemini", req("on-gemini", "mail", "", "p"), true, task.DeliverMail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, f.mgr.resolveTaskDelivery(f.repoA, tc.req, tc.exists))
		})
	}
}

// TestDeliverTaskDefault_MailsAWakeableTargetAndTypesTheRest drives the
// default through DeliverPrompt: a claude target gets mail and nothing typed;
// a gemini target gets no mail — its run takes the paste path, which in this
// pane-less fixture fails loudly rather than storing anything.
func TestDeliverTaskDefault_MailsAWakeableTargetAndTypesTheRest(t *testing.T) {
	useRealDeliveryDefault(t)
	f := newMailFixture(t)
	f.mkAgentSession(t, "on-gemini", "gemini")
	def := f.mailReq("me", "review the diff")
	def.Deliver = ""
	status, _, _, _, err := f.mgr.deliverPromptWithOutcome(def)
	require.NoError(t, err)
	assert.Equal(t, TaskStatusMailed, status)
	require.Len(t, f.mailTo(t, f.repoA, "me"), 1)

	def.Title = "on-gemini"
	status, _, _, _, _ = f.mgr.deliverPromptWithOutcome(def)
	assert.NotEqual(t, TaskStatusMailed, status)
	assert.Empty(t, f.mailTo(t, f.repoA, "on-gemini"), "a target the pump cannot wake is never mailed by default")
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
	// composerEmpty false reads as a draft; reading, when set, wins.
	composerEmpty bool
	reading       *tmux.ComposerReading
	sends         []SendPromptRequest
	status        session.PromptDeliveryStatus
	err           error
}

func stubPump(t *testing.T, f *mailFixture) *pumpStub {
	t.Helper()
	p := &pumpStub{composerEmpty: true, status: session.PromptDelivered}
	origComposer, origSend := mailPumpComposerRead, mailPumpSend
	mailPumpComposerRead = func(*session.Instance) tmux.ComposerReading {
		switch {
		case p.reading != nil:
			return *p.reading
		case p.composerEmpty:
			return tmux.ComposerEmpty
		}
		return tmux.ComposerDraft
	}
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
	t.Cleanup(func() { mailPumpComposerRead, mailPumpSend = origComposer, origSend })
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
	mailPumpComposerRead = func(*session.Instance) tmux.ComposerReading {
		calls++
		if calls == 1 {
			return tmux.ComposerEmpty
		}
		return tmux.ComposerDraft
	}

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

// Status mail never wakes; the other agent mail rules are in
// mail_wake_test.go.
func TestMailPump_StatusMailNeverWakes(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	f.me.SetStatusForTest(session.Ready)
	f.send(t, SendMailRequest{SessionID: f.peer.ID, To: "me", Type: "status", Subject: "hi", Body: "agent mail"})

	f.mgr.pumpTaskMail()
	assert.Empty(t, p.sends, "status mail waits for the recipient's check")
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

// Review item 2: a target the prompt path refuses as not live is refused in
// mail mode too, with the same refusal, so the #8150 lost-target machinery
// applies instead of every run reading "mailed".
func TestDeliverTaskMail_RefusesANotLiveTarget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status session.Status
		want   string
	}{
		{"lost", session.Lost, "is Lost; prompt not delivered"},
		{"archived", session.Archived, "is Archived; prompt not delivered"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMailFixture(t)
			f.me.SetStatusForTest(tc.status)
			_, _, _, _, err := f.mgr.deliverPromptWithOutcome(f.mailReq("me", "work"))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want, "the prompt path's own refusal")
			assert.True(t, isNotAttemptedErr(err), "nothing was stored")
			assert.Empty(t, f.mailTo(t, f.repoA, "me"))
		})
	}
	// The refusal is exactly promptTargetLivenessError's, Dead included.
	assert.Contains(t, promptTargetLivenessError("me", session.LiveDead).Error(), "is Dead; prompt not delivered")
}

func TestDeliverTaskPromptRun_LostMailTargetCountsTowardTargetLost(t *testing.T) {
	f := newMailFixture(t)
	stubDeliverThroughManager(t, f)
	require.NoError(t, task.AddTask(task.Task{
		ID: "wlost1", WatchCmd: "true", TargetSession: "me", Deliver: task.DeliverMail,
		ProjectPath: f.repoPath, Program: "claude", Enabled: true,
	}))
	f.me.SetStatusForTest(session.Lost)
	tk, err := task.GetTask("wlost1")
	require.NoError(t, err)

	_, _, err = deliverTaskPromptRun(tk, "work", true, new(task.RunKey))
	require.Error(t, err)
	assert.True(t, isTargetNotLiveErr(err))
	stored, err := task.GetTask("wlost1")
	require.NoError(t, err)
	assert.Equal(t, 1, stored.TargetLostRefusals, "the refusal is counted like prompt mode's")
	assert.NotEqual(t, TaskStatusMailed, stored.LastRunStatus)
}

// Review item 1: an open af ask question does not hold the nudge, and the
// typed line leaves the question open with its attention in place.
func TestMailPump_OpenQuestionDoesNotHoldTheNudge(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	f.me.SetStatusForTest(session.Ready)
	q := f.ask(t, AskQuestionRequest{SessionID: f.me.ID})
	require.NotNil(t, f.me.Attention())
	require.Equal(t, q.ID, f.me.Attention().QuestionID())
	f.taskMail(t, "me", "work")

	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1, "an open question does not silence the pump")
	assert.True(t, p.sends[0].TaskOrigin, "automation never clears or answers attention")
	assert.Equal(t, q.ID, f.me.Attention().QuestionID(), "the question's request stays up")
	box, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	st, err := box.store.Question(q.ID)
	require.NoError(t, err)
	assert.Nil(t, st.Answer, "the question stays open")
}

func TestMailPump_DialogHoldAndAgentRequestStillHold(t *testing.T) {
	for _, origin := range []string{session.AttentionOriginDialogHold, ""} {
		t.Run("origin="+origin, func(t *testing.T) {
			f := newMailFixture(t)
			p := stubPump(t, f)
			f.me.SetStatusForTest(session.Ready)
			_, err := f.me.SetOwnedAttention("waiting in the pane", origin, time.Now())
			require.NoError(t, err)
			f.taskMail(t, "me", "work")
			f.mgr.pumpTaskMail()
			assert.Empty(t, p.sends, "a session waiting on the user in its pane is never typed into")
		})
	}
}

// The flag never replaces a question's request: the batch waits, unflagged,
// and is raised once the question clears. A question raised while the flag is
// up takes it over, and answering the last question hands it back.
func TestMailPump_FlagAndQuestionsShareNeedsYou(t *testing.T) {
	f := newMailFixture(t)
	stubPump(t, f)
	setTaskMailAttentionAfter(t, 0)
	f.me.SetStatusForTest(session.Ready)
	q1 := f.ask(t, AskQuestionRequest{SessionID: f.me.ID})
	m := f.taskMail(t, "me", "work")

	f.mgr.pumpTaskMail()
	assert.Equal(t, q1.ID, f.me.Attention().QuestionID(), "the question keeps its request")
	assert.NotContains(t, f.message(t, m.ID).FlaggedAt, "me", "the batch waits, unflagged")

	_, err := f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q1.ID, Choices: []string{"Postgres"}})
	require.NoError(t, err)
	f.mgr.pumpTaskMail()
	require.NotNil(t, f.me.Attention())
	assert.Equal(t, session.AttentionOriginTaskMail, f.me.Attention().Origin, "raised once the question cleared")

	q2 := f.ask(t, AskQuestionRequest{SessionID: f.me.ID})
	assert.Equal(t, q2.ID, f.me.Attention().QuestionID(), "a new question takes the request over")
	_, err = f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q2.ID, Choices: []string{"SQLite"}})
	require.NoError(t, err)
	require.NotNil(t, f.me.Attention())
	assert.Equal(t, session.AttentionOriginTaskMail, f.me.Attention().Origin, "the unread batch takes the flag back")

	var check CheckMailResponse
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.me.ID}, &check))
	f.mgr.pumpTaskMail()
	assert.Nil(t, f.me.Attention(), "handled mail clears it")
}

// Review item 3: an idle-paused target is woken once per batch of new task
// mail through the background resume, never previewed, and a wake is not
// retried every poll.
func TestMailPump_PausedTargetIsWokenOncePerBatch(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	previews := 0
	mailPumpComposerRead = func(*session.Instance) tmux.ComposerReading { previews++; return tmux.ComposerEmpty }
	wakes := 0
	origWake := mailPumpWake
	mailPumpWake = func(*Manager, string, *session.Instance) { wakes++ } // the resume never lands
	t.Cleanup(func() { mailPumpWake = origWake })
	f.me.SetStatusForTest(session.Ready)
	f.me.ReconcilePaused(&session.PausedData{Since: time.Now(), Reason: "idle for 15m"})
	require.True(t, f.me.IsPaused())

	f.taskMail(t, "me", "one")
	for i := 0; i < 5; i++ {
		f.mgr.pumpTaskMail()
	}
	assert.Equal(t, 1, wakes, "one wake per batch, not one per poll")
	assert.Empty(t, p.sends, "nothing is typed while paused")
	assert.Zero(t, previews, "a paused pane is never previewed")

	f.taskMail(t, "me", "two")
	f.mgr.pumpTaskMail()
	assert.Equal(t, 2, wakes, "newer mail may wake again")

	// Awake: the next poll nudges through the ordinary checks.
	f.me.ReconcilePaused(nil)
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1)
	assert.Equal(t, "You have 2 new af messages. Run: af mail check", p.sends[0].Prompt)
}

// Codex P2 on #8660: mail that arrived long before the session could be
// nudged (here: a usage-limit park past the window) is judged on the nudge
// this pass just made, not on its arrival — the session gets its full window.
func TestMailPump_FlagWindowStartsAtTheFreshNudge(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	setTaskMailAttentionAfter(t, time.Second)
	f.me.SetLimitReached(time.Now().Add(time.Hour))
	m := f.taskMail(t, "me", "work")
	time.Sleep(1200 * time.Millisecond) // the mail is now older than the window

	f.me.SetStatusForTest(session.Ready) // back from the limit, idle
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1, "nudged on its return")
	assert.Nil(t, f.me.Attention(), "not flagged in the same pass as its nudge")
	assert.NotContains(t, f.message(t, m.ID).FlaggedAt, "me")
}

// Codex P2 on #8660: a flag the user dismissed stays dismissed when a later,
// unrelated question is answered — only a flag a question displaced while it
// was up is handed back.
func TestMailPump_AnsweringAQuestionDoesNotReviveADismissedFlag(t *testing.T) {
	f := newMailFixture(t)
	stubPump(t, f)
	setTaskMailAttentionAfter(t, 0)
	f.me.SetStatusForTest(session.Ready)
	f.taskMail(t, "me", "work")
	f.mgr.pumpTaskMail()
	a := f.me.Attention()
	require.NotNil(t, a)
	require.Equal(t, session.AttentionOriginTaskMail, a.Origin)

	_, cleared := f.me.ClearAttention(a.SetAt) // the user dismisses it
	require.True(t, cleared)
	q := f.ask(t, AskQuestionRequest{SessionID: f.me.ID})
	_, err := f.answer(AnswerQuestionRequest{RepoID: f.repoA, ID: q.ID, Choices: []string{"Postgres"}})
	require.NoError(t, err)
	assert.Nil(t, f.me.Attention(), "the dismissed flag is not resurrected")
	f.mgr.pumpTaskMail()
	assert.Nil(t, f.me.Attention(), "nor by the next pump pass")
}

// CI on 6c3606f6: the pump's goroutine outlived the status tick that started
// it and raced tests restoring the package clock. A pass is now started only
// when one is owed, is a daemon-owned background mutation that shutdown
// joins, and is refused once shutdown has closed admission. Synchronized
// with channels, never sleeps (Codex and review on #8660).
func TestStartMailPump_OnlyWhenOwedAndJoinedByShutdown(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	f.me.SetStatusForTest(session.Ready)

	// Agent mail that may not wake (--no-wake): nothing is owed, so no pass
	// starts at all.
	f.send(t, SendMailRequest{SessionID: f.peer.ID, To: "me", Body: "agent mail", NoWake: true})
	require.False(t, f.mgr.taskMailPumpOwed())
	f.mgr.startMailPump()
	assert.False(t, f.mgr.mailPumpBusy.Load(), "no task mail, no pump goroutine")

	// Task mail: the pass starts, and its send signals then blocks.
	entered, release := make(chan struct{}), make(chan struct{})
	inner := mailPumpSend
	mailPumpSend = func(m *Manager, req SendPromptRequest, guard func(*session.Instance, string) error) (session.PromptDeliveryStatus, error) {
		close(entered)
		<-release
		return inner(m, req, guard)
	}
	f.taskMail(t, "me", "work")
	require.True(t, f.mgr.taskMailPumpOwed())
	f.mgr.startMailPump()
	<-entered

	f.mgr.backgroundMutationMu.Lock()
	stop := f.mgr.backgroundMutationStop
	f.mgr.backgroundMutationMu.Unlock()
	require.NotNil(t, stop, "the pass was admitted as a background mutation")
	joined := make(chan struct{})
	go func() { f.mgr.stopAndWaitBackgroundMutationsForShutdown(); close(joined) }()
	// Shutdown closes stop and only then waits; with the send still blocked,
	// it cannot have returned.
	<-stop
	select {
	case <-joined:
		t.Fatal("shutdown returned while the pump pass was mid-send")
	default:
	}
	close(release)
	<-joined
	assert.Len(t, p.sends, 1, "the joined pass finished its one send")
	assert.False(t, f.mgr.mailPumpBusy.Load())

	// After shutdown closed admission, new task mail starts nothing.
	f.taskMail(t, "me", "late")
	f.mgr.startMailPump()
	assert.False(t, f.mgr.mailPumpBusy.Load(), "no pass is admitted after teardown")
	assert.Len(t, p.sends, 1)
}

// A pass whose stop has already closed stands down before its first session
// and types nothing.
func TestMailPump_StopClosedFirstTypesNothing(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	f.me.SetStatusForTest(session.Ready)
	m := f.taskMail(t, "me", "work")
	stop := make(chan struct{})
	close(stop)

	f.mgr.pumpTaskMailUntil(stop)
	assert.Empty(t, p.sends)
	assert.NotContains(t, f.message(t, m.ID).NudgedAt, "me", "nothing was marked either")
}

// A pump-raised needs-you keeps a pass owed after its mail is handled, so the
// pass that clears it still runs. The state is built the way it happens:
// delivered task mail, overdue, flagged by the pump, then handled.
func TestTaskMailPumpOwed_WhileItsFlagIsUp(t *testing.T) {
	f := newMailFixture(t)
	stubPump(t, f)
	setTaskMailAttentionAfter(t, 0)
	f.me.SetStatusForTest(session.Ready)
	status, _, _, _, err := f.mgr.deliverPromptWithOutcome(f.mailReq("me", "work"))
	require.NoError(t, err)
	require.Equal(t, TaskStatusMailed, status)

	f.mgr.pumpTaskMail() // nudges, and with a zero window flags at once
	require.NotNil(t, f.me.Attention())
	require.Equal(t, session.AttentionOriginTaskMail, f.me.Attention().Origin)

	var check CheckMailResponse
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.me.ID}, &check))
	require.Len(t, check.Messages, 1)
	assert.True(t, f.mgr.taskMailPumpOwed(), "the flag keeps a pass owed after the mail is handled")

	f.mgr.pumpTaskMail()
	assert.Nil(t, f.me.Attention(), "the pass clears it")
	assert.False(t, f.mgr.taskMailPumpOwed())
}
