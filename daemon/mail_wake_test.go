package daemon

// Wake-on-mail (#8235, mail_wake.go): direct agent mail of a waking type
// nudges an idle local claude recipient through the task-mail pump, after the
// quiet window and at most once per recipient per limit; done, failed and
// blocked skip the limit. Nothing else wakes anyone.

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// wakeClock pins nowFunc, and the clock repoA's mailbox stamps CreatedAt
// from, to one settable instant for the test.
func wakeClock(t *testing.T, f *mailFixture) *time.Time {
	t.Helper()
	now := time.Now()
	orig := nowFunc
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = orig })
	box, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	box.store.SetClockForTest(func() time.Time { return now })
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
	now := wakeClock(t, f)
	f.me.SetStatusForTest(session.Ready)
	sent := f.send(t, SendMailRequest{SessionID: f.peer.ID, To: "me", Body: "agent mail"})

	assert.False(t, f.mgr.taskMailPumpOwed(), "no pass is owed inside the quiet window")
	f.mgr.pumpTaskMail()
	assert.Empty(t, p.sends, "nothing inside the quiet window")

	*now = now.Add(agentMailQuietWindow - time.Nanosecond)
	assert.False(t, f.mgr.taskMailPumpOwed(), "a nanosecond inside the quiet window")
	f.mgr.pumpTaskMail()
	assert.Empty(t, p.sends, "a nanosecond inside the quiet window")
	*now = now.Add(time.Nanosecond)
	assert.True(t, f.mgr.taskMailPumpOwed(), "once the window has passed, the pass that nudges is owed")
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1)
	assert.Equal(t, "You have 1 new af message. Run: af mail check", p.sends[0].Prompt)
	assert.Contains(t, f.message(t, sent.ID).NudgedAt, "me")
	assert.Nil(t, f.me.Attention(), "agent mail raises no needs-you")
	assert.False(t, f.mgr.taskMailPumpOwed(), "nothing left to wake for")

	f.mgr.pumpTaskMail()
	assert.Len(t, p.sends, 1, "one nudge per batch")
}

// agentMailDueAt judges the batch by its newest message; done, failed and
// blocked skip the limit once per limit, never the quiet window; a held
// retry waits for its time.
func TestAgentMailDueAt(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	msg := func(typ mail.Type, age time.Duration) []mail.Message {
		return []mail.Message{{Type: typ, CreatedAt: now.Add(-age)}}
	}
	old, young := agentMailQuietWindow, agentMailQuietWindow-time.Nanosecond
	none := agentMailWakeState{}
	due := func(p []mail.Message, st agentMailWakeState) bool { d, _ := agentMailDueAt(p, st, now); return d }

	assert.False(t, due(nil, none))
	assert.True(t, due(msg(mail.TypeMessage, old), none))
	assert.False(t, due(append(msg(mail.TypeMessage, 2*old), msg(mail.TypeMessage, young)...), none),
		"a new message restarts the window for the whole batch")
	assert.False(t, due(msg(mail.TypeDone, young), none), "urgent mail still waits out the window")
	assert.False(t, due(msg(mail.TypeMessage, old), agentMailWakeState{retryAt: now.Add(time.Nanosecond)}), "a held retry waits")
	assert.True(t, due(msg(mail.TypeMessage, old), agentMailWakeState{retryAt: now}), "and comes round")

	inside := agentMailWakeState{nudgedAt: now.Add(-agentMailNudgeEvery + time.Nanosecond)}
	assert.False(t, due(msg(mail.TypeMessage, old), inside), "a nanosecond inside the limit")
	assert.True(t, due(msg(mail.TypeMessage, old), agentMailWakeState{nudgedAt: now.Add(-agentMailNudgeEvery)}), "at the limit")
	for _, typ := range []mail.Type{mail.TypeDone, mail.TypeFailed, mail.TypeBlocked} {
		d, bypass := agentMailDueAt(append(msg(mail.TypeMessage, old), msg(typ, old)...), inside, now)
		assert.True(t, d && bypass, "%s skips the limit", typ)
	}
	usedBypass := inside
	usedBypass.urgentAt = now.Add(-agentMailNudgeEvery + time.Nanosecond)
	assert.False(t, due(msg(mail.TypeDone, old), usedBypass), "one urgent bypass per limit")
	usedBypass.urgentAt = now.Add(-agentMailNudgeEvery)
	assert.True(t, due(msg(mail.TypeDone, old), usedBypass), "the bypass comes back after the limit")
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
			now := wakeClock(t, f)
			f.me.SetStatusForTest(session.Ready)
			tc.mk(t, f)
			*now = now.Add(agentMailQuietWindow)
			assert.False(t, f.mgr.taskMailPumpOwed())
			f.mgr.pumpTaskMail()
			assert.Empty(t, p.sends)
		})
	}
}

func TestWakeOnMail_OnlyWherePumpCanDeliver(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	now := wakeClock(t, f)
	f.mkAgentSession(t, "cdx", "codex")
	f.agentMail(t, "peer", "cdx", mail.TypeMessage)
	*now = now.Add(agentMailQuietWindow)
	assert.False(t, f.mgr.taskMailPumpOwed(), "a codex recipient's mail waits for its check")
	f.mgr.pumpTaskMail()
	assert.Empty(t, p.sends)

	// A busy claude recipient is not woken; once idle it is.
	f.agentMail(t, "peer", "me", mail.TypeMessage)
	*now = now.Add(agentMailQuietWindow)
	f.mgr.pumpTaskMail()
	assert.Empty(t, p.sends, "a busy recipient is not typed into")
	f.me.SetStatusForTest(session.Ready)
	f.mgr.pumpTaskMail()
	assert.Empty(t, p.sends, "the held nudge waits for its retry")
	*now = now.Add(agentMailRetryEvery)
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1)
	assert.Equal(t, "me", p.sends[0].Title)
}

func TestWakeOnMail_OneNudgePerRecipientPerLimitUnlessUrgent(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	now := wakeClock(t, f)
	f.me.SetStatusForTest(session.Ready)
	f.agentMail(t, "peer", "me", mail.TypeMessage)
	*now = now.Add(agentMailQuietWindow + time.Second)
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1)

	f.agentMail(t, "peer", "me", mail.TypeQuestion)
	*now = now.Add(agentMailQuietWindow)
	f.mgr.pumpTaskMail()
	assert.Len(t, p.sends, 1, "past its quiet window but inside the limit: no second nudge")

	f.agentMail(t, "lurker", "me", mail.TypeDone)
	f.mgr.pumpTaskMail()
	assert.Len(t, p.sends, 1, "done still waits out the quiet window")
	*now = now.Add(agentMailQuietWindow)
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 2, "done skips the limit")
	assert.Equal(t, "You have 3 new af messages. Run: af mail check", p.sends[1].Prompt)

	f.agentMail(t, "peer", "me", mail.TypeAnswer)
	*now = now.Add(agentMailQuietWindow)
	f.mgr.pumpTaskMail()
	assert.Len(t, p.sends, 2, "the urgent nudge restarts the limit")
	*now = now.Add(agentMailNudgeEvery - agentMailQuietWindow - time.Nanosecond)
	f.mgr.pumpTaskMail()
	assert.Len(t, p.sends, 2, "a nanosecond inside the limit")
	*now = now.Add(time.Nanosecond)
	f.mgr.pumpTaskMail()
	assert.Len(t, p.sends, 3, "past the limit")
}

func TestWakeOnMail_TaskNudgeAnnouncesAgentMailToo(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	wakeClock(t, f)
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

// The age limit's edge: mail exactly agentMailMaxAge old may still wake,
// a nanosecond older may not.
func TestAgentMailFresh(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	assert.True(t, agentMailFresh(now.Add(-agentMailMaxAge), now))
	assert.False(t, agentMailFresh(now.Add(-agentMailMaxAge-time.Nanosecond), now))
}

// The upgrade case (#8235 review): a store full of old un-nudged agent mail
// to idle claude sessions — days of it from before wake-on-mail, or from a
// long daemon outage — wakes no one, and makes no pass owed.
func TestWakeOnMail_UpgradeBacklogWakesNoOneAndOwesNoPass(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	now := wakeClock(t, f)
	f.me.SetStatusForTest(session.Ready)
	f.peer.SetStatusForTest(session.Ready)
	for i := 0; i < 5; i++ {
		f.agentMail(t, "peer", "me", mail.TypeMessage)
		f.agentMail(t, "me", "peer", mail.TypeDone)
	}
	*now = now.Add(agentMailMaxAge + time.Second)
	assert.False(t, f.mgr.taskMailPumpOwed(), "old mail owes no pass")
	f.mgr.pumpTaskMail()
	assert.Empty(t, p.sends, "old mail wakes no one")

	// New mail after the upgrade wakes as usual, and the line counts the
	// backlog the check will return.
	f.agentMail(t, "lurker", "me", mail.TypeMessage)
	*now = now.Add(agentMailQuietWindow)
	assert.True(t, f.mgr.taskMailPumpOwed())
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1)
	assert.Equal(t, "me", p.sends[0].Title)
	assert.Equal(t, "You have 6 new af messages. Run: af mail check", p.sends[0].Prompt)
}

// The backlog limit's edge: a recipient with agentMailMaxBacklog unhandled
// messages is woken; one more and it is not, nor is a pass owed for it.
func TestWakeOnMail_BacklogLimitEdge(t *testing.T) {
	for _, tc := range []struct {
		unhandled int
		wakes     bool
	}{
		{agentMailMaxBacklog, true},
		{agentMailMaxBacklog + 1, false},
	} {
		t.Run(fmt.Sprint(tc.unhandled), func(t *testing.T) {
			f := newMailFixture(t)
			p := stubPump(t, f)
			now := wakeClock(t, f)
			f.me.SetStatusForTest(session.Ready)
			for i := 0; i < tc.unhandled; i++ {
				f.agentMail(t, "peer", "me", mail.TypeMessage)
			}
			*now = now.Add(agentMailQuietWindow + time.Second)
			assert.Equal(t, tc.wakes, f.mgr.taskMailPumpOwed())
			f.mgr.pumpTaskMail()
			if tc.wakes {
				require.Len(t, p.sends, 1)
				return
			}
			assert.Empty(t, p.sends, "a recipient that never checks is not sent to check")
		})
	}
}

// The owed check owes a pass only for mail the pass would nudge now: not
// inside the quiet window, not inside the limit without urgent mail, and
// urgent mail only while the bypass is unused (#8235 review P2).
func TestWakeOnMail_OwedOnlyWhenThePassWouldNudge(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	now := wakeClock(t, f)
	f.me.SetStatusForTest(session.Ready)
	f.agentMail(t, "peer", "me", mail.TypeMessage)
	assert.False(t, f.mgr.taskMailPumpOwed(), "inside the quiet window")
	*now = now.Add(agentMailQuietWindow)
	require.True(t, f.mgr.taskMailPumpOwed())
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1)

	// Older mail first, then a newer message: the newest decides.
	f.agentMail(t, "peer", "me", mail.TypeMessage)
	*now = now.Add(agentMailQuietWindow)
	assert.False(t, f.mgr.taskMailPumpOwed(), "past the window but inside the limit")
	f.agentMail(t, "peer", "me", mail.TypeDone)
	assert.False(t, f.mgr.taskMailPumpOwed(), "urgent, but its newest message is inside the window")
	*now = now.Add(agentMailQuietWindow)
	require.True(t, f.mgr.taskMailPumpOwed(), "urgent mail may bypass the limit")
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 2)

	f.agentMail(t, "peer", "me", mail.TypeFailed)
	*now = now.Add(agentMailQuietWindow)
	assert.False(t, f.mgr.taskMailPumpOwed(), "the bypass is spent for this limit")
	f.mgr.pumpTaskMail()
	assert.Len(t, p.sends, 2)
}

// Two sessions answering done to each other cannot wake each other more
// than twice per limit: once by the limit, once by the urgent bypass
// (#8235 review P3-1).
func TestWakeOnMail_DoneForDoneCannotLoop(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	now := wakeClock(t, f)
	f.me.SetStatusForTest(session.Ready)
	f.peer.SetStatusForTest(session.Ready)
	for i := 0; i < 20; i++ {
		f.agentMail(t, "peer", "me", mail.TypeDone)
		f.agentMail(t, "me", "peer", mail.TypeDone)
		*now = now.Add(agentMailQuietWindow)
		f.mgr.pumpTaskMail()
	}
	// 20 minutes of ping-pong: per recipient, a limit nudge and a bypass in
	// each 10-minute limit — at most four each, never one per exchange.
	perRecipient := map[string]int{}
	for _, s := range p.sends {
		perRecipient[s.Title]++
	}
	assert.LessOrEqual(t, perRecipient["me"], 4)
	assert.LessOrEqual(t, perRecipient["peer"], 4)
}

// A due recipient whose composer holds the nudge is tried again after
// agentMailRetryEvery, not on every tick: no pass is owed and no composer
// is read in between (#8235 review P2).
func TestWakeOnMail_HeldNudgeRetriesEveryThirtySeconds(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	reads := 0
	inner := mailPumpComposerRead
	mailPumpComposerRead = func(inst *session.Instance) tmux.ComposerReading {
		reads++
		return inner(inst)
	}
	now := wakeClock(t, f)
	f.me.SetStatusForTest(session.Ready)
	p.composerEmpty = false // a draft
	f.agentMail(t, "peer", "me", mail.TypeMessage)
	*now = now.Add(agentMailQuietWindow)
	require.True(t, f.mgr.taskMailPumpOwed())
	f.mgr.pumpTaskMail()
	require.Empty(t, p.sends, "the draft holds it")
	afterFirst := reads
	require.Positive(t, afterFirst)

	*now = now.Add(agentMailRetryEvery - time.Nanosecond)
	assert.False(t, f.mgr.taskMailPumpOwed(), "no pass owed while the retry waits")
	f.mgr.pumpTaskMail()
	assert.Equal(t, afterFirst, reads, "a pass in between reads no composer")

	*now = now.Add(time.Nanosecond)
	p.composerEmpty = true
	require.True(t, f.mgr.taskMailPumpOwed())
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1, "the retry nudges once the draft is gone")
}

// Agent mail takes the strict composer rule: text with the cursor at the
// input start — which the default task mail is nudged through — holds it,
// because before wake-on-mail agent mail typed nothing and must never land
// in front of a draft (#8235 review P3-2).
func TestWakeOnMail_StrictComposerRule(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	now := wakeClock(t, f)
	at := tmux.ComposerAtInputStart
	p.reading = &at
	f.me.SetStatusForTest(session.Ready)
	f.agentMail(t, "peer", "me", mail.TypeMessage)
	*now = now.Add(agentMailQuietWindow)
	f.mgr.pumpTaskMail()
	assert.Empty(t, p.sends, "agent mail never types in front of text")
}

// The daemon's dispatch notices are direct mail to the dispatcher: "ended
// without reporting" is a failed and wakes it (skipping the limit like any
// failed); "idle without reporting done" is a status and never wakes.
func TestWakeOnMail_DispatchEndedNoticeWakesTheDispatcher(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	now := wakeClock(t, f)
	f.me.SetStatusForTest(session.Ready)
	box, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	d := f.openDispatch(t, f.repoA, f.peer, "me", mail.DispatchViaSendPrompt)

	f.mgr.sendDispatchIdleNotice(f.repoA, box, d)
	*now = now.Add(agentMailQuietWindow)
	f.mgr.pumpTaskMail()
	assert.Empty(t, p.sends, "the idle notice is a status and wakes no one")
	assert.False(t, f.mgr.taskMailPumpOwed())

	f.mgr.sendDispatchEndedNotice(f.repoA, box, d, "was killed")
	*now = now.Add(agentMailQuietWindow)
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1, "the ended notice wakes the dispatcher")
	assert.Equal(t, "You have 2 new af messages. Run: af mail check", p.sends[0].Prompt)
}
