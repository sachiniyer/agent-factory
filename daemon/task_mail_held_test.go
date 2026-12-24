package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// The held reason of a mail nudge (#8821): a nudge held for 48 minutes left
// no trace of why. These pin that a long hold is logged once, again when its
// reason changes, never once per poll, and that the needs-you text names it.

// shiftableClock swaps nowFunc for the wall clock plus an offset the test
// moves. Wall-anchored, because the mail store stamps arrival with the real
// clock and the flag window is measured against it.
func shiftableClock(t *testing.T) *time.Duration {
	t.Helper()
	offset := new(time.Duration)
	orig := nowFunc
	nowFunc = func() time.Time { return time.Now().Add(*offset) }
	t.Cleanup(func() { nowFunc = orig })
	return offset
}

func TestMailPump_HeldReasonIsLoggedOnceThenOnChange(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	info := captureInfo(t)
	clock := shiftableClock(t)
	setTaskMailAttentionAfter(t, 24*time.Hour) // keep the flag out of it
	f.me.SetStatusForTest(session.Ready)
	p.composerEmpty = false
	f.taskMail(t, "me", "work")

	const first = "held for"
	const changed = "still held"
	f.mgr.pumpTaskMail()
	*clock = 2 * time.Minute
	f.mgr.pumpTaskMail()
	assert.NotContains(t, info.String(), first, "a short hold is routine and logs nothing")

	*clock = taskMailHeldLogAfter + time.Minute
	f.mgr.pumpTaskMail()
	*clock += time.Minute
	f.mgr.pumpTaskMail()
	f.mgr.pumpTaskMail()
	assert.Equal(t, 1, strings.Count(info.String(), first), "logged once, never per poll:\n%s", info.String())
	assert.Contains(t, info.String(), "because "+taskMailHeldComposer)

	// The reason changes: one more line, naming the new reason — once the
	// relog interval since the first line has passed.
	*clock += taskMailHeldRelogEvery
	f.mgr.PauseStatusPollFor(f.repoA, f.me.Title, f.me.ID, "tui")
	f.mgr.pumpTaskMail()
	f.mgr.pumpTaskMail()
	assert.Equal(t, 1, strings.Count(info.String(), changed), "a changed reason logs once:\n%s", info.String())
	assert.Contains(t, info.String(), "now because "+taskMailHeldTerminal)
	assert.Equal(t, taskMailHeldTerminal, f.mgr.taskMailHeldReason(f.repoA, f.me))

	// The hold ends with the nudge: one closing line, and the hold is gone.
	f.mgr.ResumeStatusPollFor(f.repoA, f.me.Title, f.me.ID, "tui")
	p.composerEmpty = true
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1)
	assert.Equal(t, 1, strings.Count(info.String(), "no longer held"), info.String())
	assert.Empty(t, f.mgr.taskMailHeldReason(f.repoA, f.me))
	f.mgr.pumpTaskMail()
	assert.Equal(t, 1, strings.Count(info.String(), "no longer held"))
}

func TestMailPump_ShortHoldEndsWithoutALine(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	info := captureInfo(t)
	shiftableClock(t)
	setTaskMailAttentionAfter(t, 24*time.Hour)
	f.me.SetStatusForTest(session.Running)
	f.taskMail(t, "me", "work")

	f.mgr.pumpTaskMail()
	assert.Equal(t, taskMailHeldBusy, f.mgr.taskMailHeldReason(f.repoA, f.me))
	f.me.SetStatusForTest(session.Ready)
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1)
	for _, line := range []string{"held for", "still held", "no longer held"} {
		assert.NotContains(t, info.String(), line)
	}
}

func TestMailPump_NeedsYouNamesTheHeldReason(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	info := captureInfo(t)
	setTaskMailAttentionAfter(t, 0)
	f.me.SetStatusForTest(session.Ready)
	p.composerEmpty = false
	f.taskMail(t, "me", "work")

	f.mgr.pumpTaskMail()
	a := f.me.Attention()
	require.NotNil(t, a)
	assert.Equal(t,
		"1 af message(s) from tasks unread for 0s, not nudged because its input box holds text (a draft, or something af cannot read) — run af mail check",
		a.Reason)
	assert.Contains(t, info.String(), "not nudged because "+taskMailHeldComposer+"; raised needs-you")
}

func TestMailPump_NeedsYouForNudgedMailNamesNoHold(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	setTaskMailAttentionAfter(t, time.Hour)
	f.me.SetStatusForTest(session.Ready)
	f.taskMail(t, "me", "work")

	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1)
	// Nudged and ignored, now with a draft in the box: the draft did not
	// hold anything, so the request does not blame it.
	p.composerEmpty = false
	setTaskMailAttentionAfter(t, 0)
	f.mgr.pumpTaskMail()
	a := f.me.Attention()
	require.NotNil(t, a)
	assert.NotContains(t, a.Reason, "not nudged")
}

func TestMailPump_HoldsOfGoneSessionsArePruned(t *testing.T) {
	f := newMailFixture(t)
	stubPump(t, f)
	f.me.SetStatusForTest(session.Running)
	f.taskMail(t, "me", "work")
	gone := daemonInstanceKey(f.repoA, "gone")
	f.mgr.mu.Lock()
	f.mgr.mailPumpHeld = map[string]*taskMailHold{gone: {reason: taskMailHeldBusy}}
	f.mgr.mu.Unlock()

	f.mgr.pumpTaskMail()
	f.mgr.mu.Lock()
	defer f.mgr.mu.Unlock()
	assert.NotContains(t, f.mgr.mailPumpHeld, gone)
	assert.Contains(t, f.mgr.mailPumpHeld, daemonInstanceKey(f.repoA, f.me.Title), "a live hold stays")
}

// A flipping reason logs at most once per taskMailHeldRelogEvery (#8821
// review, P3 2): a pane that alternates between busy and a draft must not
// write a line per flip.
func TestMailPump_FlippingReasonsAreRateLimited(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	info := captureInfo(t)
	clock := shiftableClock(t)
	setTaskMailAttentionAfter(t, 24*time.Hour)
	f.me.SetStatusForTest(session.Ready)
	p.composerEmpty = false
	f.taskMail(t, "me", "work")

	f.mgr.pumpTaskMail()
	*clock = taskMailHeldLogAfter
	f.mgr.pumpTaskMail()
	require.Equal(t, 1, strings.Count(info.String(), "held for"), info.String())

	// Flip every minute for most of the interval: no further line.
	busy := false
	for i := 0; i < 9; i++ {
		*clock += time.Minute
		busy = !busy
		if busy {
			f.me.SetStatusForTest(session.Running)
		} else {
			f.me.SetStatusForTest(session.Ready)
		}
		f.mgr.pumpTaskMail()
	}
	assert.Zero(t, strings.Count(info.String(), "still held"), info.String())

	// Past the interval, the reason now in force is logged once.
	*clock += time.Minute
	f.me.SetStatusForTest(session.Running)
	f.mgr.pumpTaskMail()
	f.mgr.pumpTaskMail()
	assert.Equal(t, 1, strings.Count(info.String(), "still held"), info.String())
	assert.Contains(t, info.String(), "now because "+taskMailHeldBusy)
	assert.Empty(t, p.sends)
}

// Mail handled while its nudge is held — no pass is owed afterwards, so none
// visits the session — still ends the hold (#8821 review, P3 1). A later hold
// starts its own clock instead of reporting the old one's duration.
func TestMailPump_HandledMailEndsTheHoldWhenNoPassIsOwed(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	info := captureInfo(t)
	clock := shiftableClock(t)
	setTaskMailAttentionAfter(t, 24*time.Hour)
	f.me.SetStatusForTest(session.Ready)
	p.composerEmpty = false
	f.taskMail(t, "me", "work")

	f.mgr.pumpTaskMail()
	*clock = taskMailHeldLogAfter
	f.mgr.pumpTaskMail()
	require.Equal(t, 1, strings.Count(info.String(), "held for"))

	// The agent reads its mail on its own: nothing is owed any more.
	var check CheckMailResponse
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.me.ID}, &check))
	require.False(t, f.mgr.taskMailPumpOwed())
	f.mgr.startMailPump()
	assert.False(t, f.mgr.mailPumpBusy.Load(), "no pass ran")
	assert.Empty(t, f.mgr.taskMailHeldReason(f.repoA, f.me))
	assert.Equal(t, 1, strings.Count(info.String(), "was handled"), info.String())
	f.mgr.startMailPump()
	assert.Equal(t, 1, strings.Count(info.String(), "was handled"), "ended once")

	// Hours later, new mail is held: its first line waits its own 5 minutes.
	*clock += 3 * time.Hour
	f.taskMail(t, "me", "more")
	f.mgr.pumpTaskMail()
	assert.Equal(t, 1, strings.Count(info.String(), "held for"), "no line yet: the new hold just started")
	*clock += taskMailHeldLogAfter
	f.mgr.pumpTaskMail()
	assert.Equal(t, 2, strings.Count(info.String(), "held for"))
	assert.Contains(t, info.String(), "held for 5m0s,")
}
