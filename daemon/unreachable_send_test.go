package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
)

// #8417: a prompt sent to a hook sandbox paused outside af went unproven, the
// wake waited out the poll's 60s probe window, and nothing ever settled the
// prompt once the host was back. The send now probes and wakes at once, and the
// reconnected pane settles the recorded verdict from send-bound evidence only.

// unprovenSendTo records an unproven send on inst the way the delivery path
// does, and returns its attempt instant.
func unprovenSendTo(t *testing.T, inst *session.Instance, status session.PromptDeliveryStatus) time.Time {
	t.Helper()
	at := nowFunc()
	require.True(t, inst.RecordPromptAttempt(status, at))
	return at
}

func (fx *hostWakeFixture) unreachableSendArmed(inst *session.Instance) bool {
	fx.m.pausedMu.Lock()
	defer fx.m.pausedMu.Unlock()
	return fx.m.unreachableSends[stableSessionKey(fx.repoID, inst)] != nil
}

func TestUnprovenSendToASilentRemoteWakesItAtOnce(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, reaps := fx.track(t, "asleep")

	at := unprovenSendTo(t, inst, session.PromptSentUnverified)
	fx.m.wakeAfterUnprovenSend(fx.repoID, inst, session.PromptSentUnverified, nil, nil, at, "")
	fx.m.backgroundMutationWG.Wait()
	require.Equal(t, 1, fx.resumes(t), "an unproven send to a host that does not answer tries resume_cmd at once, not after the probe window")
	assert.True(t, fx.unreachableSendArmed(inst), "the send waits for the reconnect that settles it")
	assert.Contains(t, fx.logs.info.String(), "trying to wake its host now")

	// The send path is a second caller of the SAME wake, so its spacing holds.
	at = unprovenSendTo(t, inst, session.PromptCouldNotConfirm)
	fx.m.wakeAfterUnprovenSend(fx.repoID, inst, session.PromptCouldNotConfirm, errors.New("context deadline exceeded"), nil, at, "")
	fx.m.backgroundMutationWG.Wait()
	assert.Equal(t, 1, fx.resumes(t), "a second unproven send inside the backoff does not run resume_cmd again")

	// And its single flight: an attempt already running for the session is not doubled.
	fx.advance(hostWakeBackoffBase + time.Second)
	running := fx.m.admitHostWake(fx.repoID, inst, hostWakeOperator)
	require.NotNil(t, running)
	fx.m.wakeAfterUnprovenSend(fx.repoID, inst, session.PromptSentUnverified, nil, nil, at, "")
	fx.m.backgroundMutationWG.Wait()
	assert.Equal(t, 1, fx.resumes(t), "a send never starts a second attempt beside a running one")
	fx.m.mu.Lock()
	running.running = false
	fx.m.mu.Unlock()

	fx.allow(t)
	fx.m.wakeAfterUnprovenSend(fx.repoID, inst, session.PromptSentUnverified, nil, nil, at, "")
	fx.m.backgroundMutationWG.Wait()
	assert.Equal(t, 2, fx.resumes(t), "once due, the next unproven send wakes the host")
	assert.Zero(t, reaps.Load(), "an unproven send never tears a sandbox down")
	assert.False(t, fx.ran(t, "delete-ran.log"), "nor closes it")
}

func TestProvenOrRefusedSendsDoNotWakeTheHost(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "settled")
	at := nowFunc()
	for _, tc := range []struct {
		status session.PromptDeliveryStatus
		err    error
		at     time.Time
	}{
		{session.PromptDelivered, nil, at},
		{session.PromptNotDelivered, nil, at},
		{session.PromptSentUnverified, nil, time.Time{}}, // nothing reached the transport
		{session.PromptCouldNotConfirm, session.ErrDischargeRefusedDelivery, at},
	} {
		fx.m.wakeAfterUnprovenSend(fx.repoID, inst, tc.status, tc.err, nil, tc.at, "")
	}
	fx.m.backgroundMutationWG.Wait()
	assert.Zero(t, fx.resumes(t))
	assert.False(t, fx.unreachableSendArmed(inst))
}

func TestUnprovenSendLeavesARowAfPausedAlone(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "idle-paused")
	inst.ReconcilePaused(&session.PausedData{Since: time.Now(), Reason: "idle for 15m"})

	at := unprovenSendTo(t, inst, session.PromptSentUnverified)
	fx.m.wakeAfterUnprovenSend(fx.repoID, inst, session.PromptSentUnverified, nil, nil, at, "")
	fx.m.backgroundMutationWG.Wait()
	assert.Zero(t, fx.resumes(t), "af's own pause is woken by ensureRemoteAwake, never by this path")
	assert.False(t, fx.unreachableSendArmed(inst))
	assert.True(t, inst.IsPaused())
}

// feedReconnected hands one post-reconnect capture to the settlement, d after
// the send's attempt instant.
func (fx *hostWakeFixture) feedReconnected(inst *session.Instance, at time.Time, d time.Duration, pane string) bool {
	return fx.m.noteUnreachableSendEvidence(stableSessionKey(fx.repoID, inst), inst,
		session.Observation{Captured: true, Content: pane}, at.Add(d))
}

// withDraftRead pins the staged-draft read the settlement asks, and counts it.
func withDraftRead(t *testing.T, read session.StagedDraftRead) *int {
	t.Helper()
	asked := new(int)
	prev := unreachableSendDraftRead
	unreachableSendDraftRead = func(*session.Instance) session.StagedDraftRead {
		*asked++
		return read
	}
	t.Cleanup(func() { unreachableSendDraftRead = prev })
	return asked
}

// settleIdle feeds idle frames until the window has passed, so the settlement
// reaches its draft read.
func (fx *hostWakeFixture) settleIdle(inst *session.Instance, at time.Time) bool {
	changed := false
	for d := 30 * time.Second; d <= 30*time.Second+unreachableSendSettleWindow; d += 5 * time.Second {
		changed = fx.feedReconnected(inst, at, d, reverifyIdleRow()) || changed
	}
	return changed
}

// The Codex P1 on #8417: a turn can start and finish while the host is
// unreachable to af. Every reconnected frame then shows idle chrome, and that is
// no evidence the prompt was lost: it stays unproven, and nobody is told to resend.
func TestReconnectAfterATurnThatRanUnseenStaysUnproven(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "ran-unseen")
	// The draft was submitted and the turn finished during the blind interval:
	// the runtime no longer sees it staged.
	asked := withDraftRead(t, session.StagedDraftGone)
	at := unprovenSendTo(t, inst, session.PromptSentUnverified)
	fx.m.armUnreachableSend(fx.repoID, inst, nil, at, true, "")

	require.True(t, fx.settleIdle(inst, at))
	assert.Equal(t, 1, *asked, "the settlement asks for the send-bound draft once")
	_, status := inst.LastPromptDelivery()
	assert.Equal(t, session.PromptSentUnverified, status, "no running turn is never proof the prompt was lost")
	assert.Equal(t, unreachableSendUnprovenNote, inst.LastPromptDeliveryNote())
	assert.NotContains(t, unreachableSendUnprovenNote, "send it again")
	assert.False(t, fx.unreachableSendArmed(inst))

	data := inst.ToInstanceData()
	assert.Equal(t, session.IdleReasonDeliveryUnconfirmed, session.IdleReasonFor(data), "the row keeps reading delivery unknown")
	raw, err := json.Marshal(data)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"last_prompt_delivery_note":"af could not confirm delivery; check the pane before resending"`)
}

func TestReconnectSettlesAStillStagedDraftAsNotDelivered(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "staged")
	withDraftRead(t, session.StagedDraftStaged)
	at := unprovenSendTo(t, inst, session.PromptSentUnverified)
	fx.m.armUnreachableSend(fx.repoID, inst, nil, at, true, "")

	assert.False(t, fx.feedReconnected(inst, at, 30*time.Second, reverifyIdleRow()), "the turn gets its window first")
	require.True(t, fx.settleIdle(inst, at))
	_, status := inst.LastPromptDelivery()
	assert.Equal(t, session.PromptNotDelivered, status, "the send's own draft unsubmitted in the input box is proof it was not delivered")
	assert.Equal(t, unreachableSendStagedNote, inst.LastPromptDeliveryNote())

	data := inst.ToInstanceData()
	assert.Equal(t, session.IdleReasonPromptNotDelivered, session.IdleReasonFor(data), "the row reads prompt not delivered")
	raw, err := json.Marshal(data)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"last_prompt_delivery_status":"not-delivered"`)
	assert.Contains(t, string(raw), `"last_prompt_delivery_note":"`+unreachableSendStagedNote+`"`)
	assert.Contains(t, fx.logs.warnings.String(), "it was not resent")

	// The next send owns the record, and its note is gone with the old verdict.
	fx.advance(time.Second)
	unprovenSendTo(t, inst, session.PromptDelivered)
	assert.Empty(t, inst.LastPromptDeliveryNote())
}

// A send whose transport failed may never have reached the host, so any draft
// the runtime holds belongs to an earlier send — never this one's evidence.
func TestAStagedDraftNeverRefutesASendWhoseTransportFailed(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "unattributable")
	asked := withDraftRead(t, session.StagedDraftStaged)
	at := unprovenSendTo(t, inst, session.PromptCouldNotConfirm)
	fx.m.armUnreachableSend(fx.repoID, inst, nil, at, false, "")

	require.True(t, fx.settleIdle(inst, at))
	assert.Zero(t, *asked, "a draft the send cannot own is not even asked for")
	_, status := inst.LastPromptDelivery()
	assert.Equal(t, session.PromptCouldNotConfirm, status)
	assert.Equal(t, unreachableSendUnprovenNote, inst.LastPromptDeliveryNote())
}

// A blind read is never a negative: it is asked again until the evidence window
// closes, and only then does the send settle unproven.
func TestAnUnreadableDraftIsAskedAgainThenLeftUnproven(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "blind")
	asked := withDraftRead(t, session.StagedDraftUnreadable)
	at := unprovenSendTo(t, inst, session.PromptSentUnverified)
	fx.m.armUnreachableSend(fx.repoID, inst, nil, at, true, "")

	assert.False(t, fx.settleIdle(inst, at))
	assert.Equal(t, 1, *asked)
	assert.False(t, fx.feedReconnected(inst, at, time.Minute, reverifyIdleRow()))
	assert.Equal(t, 2, *asked)
	assert.True(t, fx.unreachableSendArmed(inst))

	require.True(t, fx.feedReconnected(inst, at, 30*time.Second+sendReverifyWindow, reverifyIdleRow()))
	_, status := inst.LastPromptDelivery()
	assert.Equal(t, session.PromptSentUnverified, status)
	assert.Equal(t, unreachableSendUnprovenNote, inst.LastPromptDeliveryNote())
}

func TestReconnectPromotesAPromptWhoseTurnBegan(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "landed")
	asked := withDraftRead(t, session.StagedDraftStaged)
	at := unprovenSendTo(t, inst, session.PromptSentUnverified)
	fx.m.armUnreachableSend(fx.repoID, inst, nil, at, true, "")

	assert.False(t, fx.feedReconnected(inst, at, 30*time.Second, reverifyBusyRow("5s")))
	require.True(t, fx.feedReconnected(inst, at, 31*time.Second, reverifyBusyRow("6s")))
	_, status := inst.LastPromptDelivery()
	assert.Equal(t, session.PromptDelivered, status, "a turn that began after the send is delivered, as #6474 promotes it")
	assert.Empty(t, inst.LastPromptDeliveryNote())
	assert.Zero(t, *asked)
	assert.False(t, fx.unreachableSendArmed(inst))
}

func TestReconnectSettlementIgnoresFramesFromBeforeTheOutage(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "stale")
	asked := withDraftRead(t, session.StagedDraftStaged)
	at := unprovenSendTo(t, inst, session.PromptSentUnverified)
	fx.m.armUnreachableSend(fx.repoID, inst, nil, at, true, "")
	for n := 0; n < 5; n++ {
		// Requested before the probe found the host silent: not a reconnect.
		assert.False(t, fx.feedReconnected(inst, at, -time.Duration(n+1)*unreachableSendSettleWindow, reverifyIdleRow()))
	}
	assert.True(t, fx.unreachableSendArmed(inst))

	fx.advance(time.Second)
	unprovenSendTo(t, inst, session.PromptSentUnverified) // a newer send supersedes it
	assert.False(t, fx.feedReconnected(inst, at, time.Hour, reverifyIdleRow()))
	assert.False(t, fx.unreachableSendArmed(inst), "an entry whose send is no longer the record's retires")
	assert.Zero(t, *asked)
}

// The Codex P2 on #8417: a manual send arms no task watch, so an attached
// session's backstop must admit a pending unreachable send on its own, or the
// send sits unsettled for the whole attach.
func TestAttachedSessionBackstopSettlesAnUnreachableSend(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	advance := withFrozenClock(t)
	prevFrames, prevWindow := unreachableSendSettleFrames, unreachableSendSettleWindow
	unreachableSendSettleFrames, unreachableSendSettleWindow = 1, 0
	t.Cleanup(func() { unreachableSendSettleFrames, unreachableSendSettleWindow = prevFrames, prevWindow })
	asked := withDraftRead(t, session.StagedDraftStaged)

	inst := registerStarted(t, manager, repoID, repoPath, "attached", session.NewFakeBackend(), true, session.Ready)
	at := nowFunc()
	require.True(t, inst.RecordPromptAttempt(session.PromptSentUnverified, at))
	manager.armUnreachableSend(repoID, inst, nil, at, true, "")
	require.False(t, inst.TaskRunObservable(nowFunc()), "precondition: a manual send, no task run to admit the backstop")

	manager.PauseStatusPollFor(repoID, "attached", "", "")
	manager.RefreshStatuses() // the attach's quiet window: the backstop only arms
	advance(taskRunPollBackstop + time.Second)
	manager.PauseStatusPollFor(repoID, "attached", "", "")
	manager.RefreshStatuses()

	assert.Equal(t, 1, *asked, "the backstop's capture reached the settlement")
	_, status := inst.LastPromptDelivery()
	assert.Equal(t, session.PromptNotDelivered, status)
}

// Codex on #8417: evidence has a deadline. A frame past the window that opened
// at the reconnect cannot promote the send, even when it shows a turn ticking.
func TestReconnectEvidenceExpiresWithItsWindow(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "expired")
	withDraftRead(t, session.StagedDraftStaged)
	at := unprovenSendTo(t, inst, session.PromptSentUnverified)
	fx.m.armUnreachableSend(fx.repoID, inst, nil, at, true, "")

	assert.False(t, fx.feedReconnected(inst, at, 30*time.Second, reverifyBusyRow("5s")))
	// Another outage spans the window; the next frame ticks the same timer.
	require.True(t, fx.feedReconnected(inst, at, 30*time.Second+sendReverifyWindow, reverifyBusyRow("6s")))
	_, status := inst.LastPromptDelivery()
	assert.Equal(t, session.PromptSentUnverified, status, "a turn seen after the evidence window is not attributed to the send")
	assert.Equal(t, unreachableSendUnprovenNote, inst.LastPromptDeliveryNote())
}

// Codex on #8417: a prompt queued behind a turn that was already running is not
// lost. Its draft is not read as unsubmitted until the agent is seen idle for
// the whole window.
func TestABusyAgentNeverHasItsQueuedDraftRefuted(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "queued")
	asked := withDraftRead(t, session.StagedDraftStaged)
	at := unprovenSendTo(t, inst, session.PromptSentUnverified)
	fx.m.armUnreachableSend(fx.repoID, inst, nil, at, true, "")

	n := 0
	for d := 30 * time.Second; d <= 30*time.Second+2*unreachableSendSettleWindow; d += 5 * time.Second {
		// A turn that began long before the send: never its evidence, and busy.
		assert.False(t, fx.feedReconnected(inst, at, d, reverifyBusyRow(fmt.Sprintf("9m %ds", n))))
		n += 5
	}
	assert.Zero(t, *asked, "a busy agent's composer is never read as an unsubmitted prompt")
	_, status := inst.LastPromptDelivery()
	require.Equal(t, session.PromptSentUnverified, status)

	// The turn ends; the idle run starts over from here.
	start := 30*time.Second + 2*unreachableSendSettleWindow + 5*time.Second
	for d := start; d < start+unreachableSendSettleWindow; d += 5 * time.Second {
		assert.False(t, fx.feedReconnected(inst, at, d, reverifyIdleRow()))
	}
	assert.Zero(t, *asked)
	require.True(t, fx.feedReconnected(inst, at, start+unreachableSendSettleWindow, reverifyIdleRow()))
	assert.Equal(t, 1, *asked)
	_, status = inst.LastPromptDelivery()
	assert.Equal(t, session.PromptNotDelivered, status, "sustained idleness with the draft still staged is the proof")
}

// Codex on #8417: a dispatch the send opened is retired with a proven
// non-delivery, or the sweep would report "idle without done" for work the
// agent never received. An unproven settlement keeps it: the work may be there.
func TestNotDeliveredSettlementRetiresTheSendsOwnDispatch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		read     session.StagedDraftRead
		stayOpen bool
	}{
		{"staged draft closes it", session.StagedDraftStaged, false},
		{"unproven keeps it", session.StagedDraftGone, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newHostWakeFixture(t)
			inst, _ := fx.track(t, "dispatched")
			withDraftRead(t, tc.read)
			box, err := fx.m.mailStoreFor(fx.repoID)
			require.NoError(t, err)
			d, opened, err := box.store.OpenDispatch(mail.Dispatch{SessionID: inst.ID, Title: inst.Title, ReportTo: "human", Via: mail.DispatchViaSendPrompt})
			require.NoError(t, err)
			require.True(t, opened)

			at := unprovenSendTo(t, inst, session.PromptSentUnverified)
			fx.m.armUnreachableSend(fx.repoID, inst, nil, at, true, d.ID)
			require.True(t, fx.settleIdle(inst, at))
			_, stillOpen := box.store.OpenDispatchForSession(inst.ID)
			assert.Equal(t, tc.stayOpen, stillOpen)
		})
	}
}

// #8560: the settlement must survive a daemon restart during the outage, and
// re-arm from nothing but the durable marker the arm wrote.

// The marker is a sentence on the durable record. Records written by released
// versions carry exactly this text: if the wording changes, awaitingReconnect
// must still accept this one, or a restart across the upgrade drops them.
func TestAwaitingMarkerStillReadsRecordsFromReleasedVersions(t *testing.T) {
	assert.True(t, awaitingReconnect("the session's host stopped answering right after this prompt was sent; "+
		"af settles whether it arrived once the host reconnects. Do not resend it yet"))
	assert.False(t, awaitingReconnect(unreachableSendUnprovenNote))
	assert.False(t, awaitingReconnect(""))
}

// restart drops the daemon's memory of armed settlements, as a restart does.
func (fx *hostWakeFixture) restart() {
	fx.m.pausedMu.Lock()
	fx.m.unreachableSends = nil
	fx.m.pausedMu.Unlock()
}

func TestRestartDuringTheOutageReArmsFromTheMarker(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "restarted")
	key := stableSessionKey(fx.repoID, inst)
	at := unprovenSendTo(t, inst, session.PromptSentUnverified)
	fx.m.wakeAfterUnprovenSend(fx.repoID, inst, session.PromptSentUnverified, nil, nil, at, "")
	fx.m.backgroundMutationWG.Wait()
	require.True(t, fx.unreachableSendArmed(inst))
	require.True(t, awaitingReconnect(inst.LastPromptDeliveryNote()), "arming writes the durable marker")
	// Owed to the settlement retry, which writes under the session's op fence
	// (Codex on #8677), and stored by the poll's next flush.
	fx.m.FlushOwedSettlements()
	raw, err := config.LoadRepoInstances(fx.repoID)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "Do not resend it yet", "and stores it")

	fx.restart()
	// Finding 4: the attached-session backstop admits the rebuilt settlement.
	assert.True(t, fx.m.unreachableSendPending(key, inst))
	fx.restart()
	// Finding 2: the daemon's clock is well past the captures, and the first
	// reconnected frame still feeds the watch.
	fx.advance(time.Hour)
	assert.True(t, fx.feedReconnected(inst, at, 30*time.Second, reverifyBusyRow("5s")), "the first frame drops the marker, for the poll to store")
	assert.Empty(t, inst.LastPromptDeliveryNote())
	require.True(t, fx.feedReconnected(inst, at, 31*time.Second, reverifyBusyRow("6s")))
	_, status := inst.LastPromptDelivery()
	assert.Equal(t, session.PromptDelivered, status)
	assert.Empty(t, inst.LastPromptDeliveryNote())
}

// Codex on #8677: the evidence window starts at the first reconnected frame
// and is not durable. A restart past that frame must not open a fresh window
// in which an unrelated later turn could promote the old prompt.
func TestRestartAfterTheReconnectDoesNotReopenTheWindow(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "late")
	key := stableSessionKey(fx.repoID, inst)
	at := unprovenSendTo(t, inst, session.PromptSentUnverified)
	fx.m.armUnreachableSend(fx.repoID, inst, nil, at, true, "")
	require.True(t, inst.NoteRecordedPromptUnproven(at, unreachableSendAwaitingNote))

	assert.True(t, fx.feedReconnected(inst, at, 30*time.Second, reverifyIdleRow()))
	fx.restart()
	assert.False(t, fx.m.unreachableSendPending(key, inst))
	assert.False(t, fx.feedReconnected(inst, at, time.Hour, reverifyBusyRow("5s")))
	assert.False(t, fx.feedReconnected(inst, at, time.Hour+time.Second, reverifyBusyRow("6s")))
	_, status := inst.LastPromptDelivery()
	assert.Equal(t, session.PromptSentUnverified, status, "an unrelated later turn never promotes it")
}

func TestOnlyAnAwaitingRecordReArms(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "plain")
	key := stableSessionKey(fx.repoID, inst)

	// Finding 3: a host that answered the probe wrote no marker.
	at := unprovenSendTo(t, inst, session.PromptSentUnverified)
	assert.False(t, fx.m.unreachableSendPending(key, inst))
	assert.False(t, fx.feedReconnected(inst, at, time.Minute, reverifyBusyRow("5s")))
	assert.False(t, fx.unreachableSendArmed(inst))

	// Finding 1: a settled unproven send keeps its status but not the marker,
	// so its evidence window never runs again.
	require.True(t, inst.NoteRecordedPromptUnproven(at, unreachableSendAwaitingNote))
	require.True(t, fx.m.unreachableSendPending(key, inst))
	require.True(t, inst.NoteRecordedPromptUnproven(at, unreachableSendUnprovenNote))
	fx.restart()
	assert.False(t, fx.m.unreachableSendPending(key, inst))
	assert.False(t, fx.unreachableSendArmed(inst))
}

// Codex on #8677: the poll can re-arm from the marker and observe the first
// reconnected frame before the live arm runs. The live arm must keep that
// entry's evidence window, or a turn after the window could read as this send's.
func TestLiveArmKeepsTheWindowOfAnAlreadyObservingRebuild(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "raced")
	at := unprovenSendTo(t, inst, session.PromptSentUnverified)
	require.True(t, inst.NoteRecordedPromptUnproven(at, unreachableSendAwaitingNote))

	assert.True(t, fx.feedReconnected(inst, at, 30*time.Second, reverifyIdleRow()), "rebuilt, observing, marker dropped")
	fx.m.armUnreachableSend(fx.repoID, inst, nil, at, true, "")

	past := 30*time.Second + sendReverifyWindow + time.Second
	fx.feedReconnected(inst, at, past, reverifyBusyRow("5s"))
	fx.feedReconnected(inst, at, past+time.Second, reverifyBusyRow("6s"))
	_, status := inst.LastPromptDelivery()
	assert.Equal(t, session.PromptSentUnverified, status, "a turn past the first window is not this send's")
	assert.Equal(t, unreachableSendUnprovenNote, inst.LastPromptDeliveryNote())
}
