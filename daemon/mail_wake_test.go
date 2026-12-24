package daemon

// Wake-on-mail (#8235, mail_wake.go): direct agent mail of a waking type
// nudges an idle local claude recipient through the task-mail pump, after the
// quiet window and at most once per recipient per limit; done, failed and
// blocked skip the limit. Nothing else wakes anyone.

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
)

// wakeClock pins nowFunc to a settable instant for the test.
func wakeClock(t *testing.T) *time.Time {
	t.Helper()
	now := time.Now()
	orig := nowFunc
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = orig })
	return &now
}

// agentMail stores mail from one sender as a send would, bypassing the
// verb's checks so a test can build any shape (a self-send, a group).
func (f *mailFixture) agentMail(t *testing.T, from, to string, typ mail.Type, recipients ...string) mail.Message {
	t.Helper()
	if len(recipients) == 0 {
		recipients = []string{to}
	}
	box, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	m, err := box.store.Append(mail.Message{From: from, To: to, Recipients: recipients, Type: typ, Body: "b"})
	require.NoError(t, err)
	return m
}

func TestWakeOnMail_DirectMailWakesAfterTheQuietWindow(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	now := wakeClock(t)
	f.me.SetStatusForTest(session.Ready)
	sent := f.send(t, SendMailRequest{SessionID: f.peer.ID, To: "me", Body: "agent mail"})

	assert.True(t, f.mgr.taskMailPumpOwed(), "un-nudged wakeable mail makes a pass owed")
	f.mgr.pumpTaskMail()
	assert.Empty(t, p.sends, "nothing inside the quiet window")

	// The mail's CreatedAt is the real clock's, a hair after now.
	*now = now.Add(agentMailQuietWindow + time.Second)
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1)
	assert.Equal(t, "You have 1 new af message. Run: af mail check", p.sends[0].Prompt)
	assert.Contains(t, f.message(t, sent.ID).NudgedAt, "me")
	assert.Nil(t, f.me.Attention(), "agent mail raises no needs-you")
	assert.False(t, f.mgr.taskMailPumpOwed(), "nothing left to wake for")

	f.mgr.pumpTaskMail()
	assert.Len(t, p.sends, 1, "one nudge per batch")
}

// agentMailDue judges the batch by its newest message, and done, failed and
// blocked skip the per-recipient limit but never the quiet window.
func TestAgentMailDue(t *testing.T) {
	m := &Manager{}
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	msg := func(typ mail.Type, age time.Duration) mail.Message {
		return mail.Message{Type: typ, CreatedAt: now.Add(-age)}
	}
	old, young := agentMailQuietWindow, agentMailQuietWindow-time.Second
	assert.False(t, m.agentMailDue("k", nil, now))
	assert.True(t, m.agentMailDue("k", []mail.Message{msg(mail.TypeMessage, old)}, now))
	assert.False(t, m.agentMailDue("k", []mail.Message{msg(mail.TypeMessage, 2*old), msg(mail.TypeMessage, young)}, now),
		"a new message restarts the window for the whole batch")
	assert.False(t, m.agentMailDue("k", []mail.Message{msg(mail.TypeDone, young)}, now), "urgent mail still waits out the window")

	m.noteAgentMailNudge("k", now.Add(-agentMailNudgeEvery+time.Second))
	assert.False(t, m.agentMailDue("k", []mail.Message{msg(mail.TypeMessage, old)}, now), "inside the limit")
	assert.True(t, m.agentMailDue("other", []mail.Message{msg(mail.TypeMessage, old)}, now), "the limit is per recipient")
	for _, typ := range []mail.Type{mail.TypeDone, mail.TypeFailed, mail.TypeBlocked} {
		assert.True(t, m.agentMailDue("k", []mail.Message{msg(mail.TypeMessage, old), msg(typ, old)}, now), "%s skips the limit", typ)
	}
	m.noteAgentMailNudge("k", now.Add(-agentMailNudgeEvery))
	assert.True(t, m.agentMailDue("k", []mail.Message{msg(mail.TypeMessage, old)}, now), "past the limit")
}

func TestWakeOnMail_NeverWakes(t *testing.T) {
	for _, tc := range []struct {
		name string
		mk   func(t *testing.T, f *mailFixture)
	}{
		{"status", func(t *testing.T, f *mailFixture) { f.agentMail(t, "peer", "me", mail.TypeStatus) }},
		{"group send", func(t *testing.T, f *mailFixture) { f.agentMail(t, "peer", "@idle", mail.TypeMessage, "me") }},
		{"mail to yourself", func(t *testing.T, f *mailFixture) { f.agentMail(t, "me", "me", mail.TypeMessage) }},
		{"human", func(t *testing.T, f *mailFixture) { f.agentMail(t, "me", "human", mail.TypeMessage) }},
		{"no-wake", func(t *testing.T, f *mailFixture) {
			f.send(t, SendMailRequest{SessionID: f.peer.ID, To: "me", Body: "quiet", NoWake: true})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMailFixture(t)
			p := stubPump(t, f)
			now := wakeClock(t)
			f.me.SetStatusForTest(session.Ready)
			tc.mk(t, f)
			*now = now.Add(time.Hour)
			assert.False(t, f.mgr.taskMailPumpOwed())
			f.mgr.pumpTaskMail()
			assert.Empty(t, p.sends)
		})
	}
}

func TestWakeOnMail_OnlyWherePumpCanDeliver(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	now := wakeClock(t)
	f.mkAgentSession(t, "cdx", "codex")
	f.agentMail(t, "peer", "cdx", mail.TypeMessage)
	*now = now.Add(time.Hour)
	assert.False(t, f.mgr.taskMailPumpOwed(), "a codex recipient's mail waits for its check")
	f.mgr.pumpTaskMail()
	assert.Empty(t, p.sends)

	// A busy claude recipient is not woken; once idle it is.
	f.agentMail(t, "peer", "me", mail.TypeMessage)
	*now = now.Add(time.Hour)
	f.mgr.pumpTaskMail()
	assert.Empty(t, p.sends, "a busy recipient is not typed into")
	f.me.SetStatusForTest(session.Ready)
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1)
	assert.Equal(t, "me", p.sends[0].Title)
}

func TestWakeOnMail_OneNudgePerRecipientPerLimitUnlessUrgent(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	now := wakeClock(t)
	f.me.SetStatusForTest(session.Ready)
	f.agentMail(t, "peer", "me", mail.TypeMessage)
	*now = now.Add(agentMailQuietWindow + time.Second)
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1)

	f.agentMail(t, "peer", "me", mail.TypeQuestion) // CreatedAt is real time
	*now = now.Add(time.Hour)
	// Rewind the limit's mark so the second message is inside the limit
	// but past its quiet window.
	f.mgr.noteAgentMailNudge(daemonInstanceKey(f.repoA, "me"), now.Add(-agentMailNudgeEvery/2))
	f.mgr.pumpTaskMail()
	assert.Len(t, p.sends, 1, "inside the limit: no second nudge")

	f.agentMail(t, "lurker", "me", mail.TypeDone)
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 2, "done skips the limit")
	assert.Equal(t, "You have 3 new af messages. Run: af mail check", p.sends[1].Prompt)

	f.agentMail(t, "peer", "me", mail.TypeAnswer)
	f.mgr.pumpTaskMail()
	assert.Len(t, p.sends, 2, "the urgent nudge restarts the limit")
	*now = now.Add(agentMailNudgeEvery)
	f.mgr.pumpTaskMail()
	assert.Len(t, p.sends, 3, "past the limit")
}

func TestWakeOnMail_TaskNudgeAnnouncesAgentMailToo(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	wakeClock(t)
	f.me.SetStatusForTest(session.Ready)
	agent := f.agentMail(t, "peer", "me", mail.TypeMessage)
	f.taskMail(t, "me", "work")
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1, "task mail nudges at once")
	assert.Equal(t, "You have 2 new af messages. Run: af mail check", p.sends[0].Prompt)
	assert.Contains(t, f.message(t, agent.ID).NudgedAt, "me", "the line announced it")
	f.mgr.pumpTaskMail()
	assert.Len(t, p.sends, 1)
}
