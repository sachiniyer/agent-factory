package daemon

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// #8417: a prompt sent to a hook sandbox paused outside af went unproven, the
// wake waited out the poll's 60s probe window, and nothing ever settled the
// prompt once the host was back. The send now probes and wakes at once, and the
// reconnected pane settles the recorded verdict.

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
	fx.m.wakeAfterUnprovenSend(fx.repoID, inst, session.PromptSentUnverified, nil, nil, at)
	fx.m.backgroundMutationWG.Wait()
	require.Equal(t, 1, fx.resumes(t), "an unproven send to a host that does not answer tries resume_cmd at once, not after the probe window")
	assert.True(t, fx.unreachableSendArmed(inst), "the send waits for the reconnect that settles it")
	assert.Contains(t, fx.logs.info.String(), "trying to wake its host now")

	// The send path is a second caller of the SAME wake, so its spacing holds.
	at = unprovenSendTo(t, inst, session.PromptCouldNotConfirm)
	fx.m.wakeAfterUnprovenSend(fx.repoID, inst, session.PromptCouldNotConfirm, errors.New("context deadline exceeded"), nil, at)
	fx.m.backgroundMutationWG.Wait()
	assert.Equal(t, 1, fx.resumes(t), "a second unproven send inside the backoff does not run resume_cmd again")

	// And its single flight: an attempt already running for the session is not doubled.
	fx.advance(hostWakeBackoffBase + time.Second)
	running := fx.m.admitHostWake(fx.repoID, inst, hostWakeOperator)
	require.NotNil(t, running)
	fx.m.wakeAfterUnprovenSend(fx.repoID, inst, session.PromptSentUnverified, nil, nil, at)
	fx.m.backgroundMutationWG.Wait()
	assert.Equal(t, 1, fx.resumes(t), "a send never starts a second attempt beside a running one")
	fx.m.mu.Lock()
	running.running = false
	fx.m.mu.Unlock()

	fx.allow(t)
	fx.m.wakeAfterUnprovenSend(fx.repoID, inst, session.PromptSentUnverified, nil, nil, at)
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
		fx.m.wakeAfterUnprovenSend(fx.repoID, inst, tc.status, tc.err, nil, tc.at)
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
	fx.m.wakeAfterUnprovenSend(fx.repoID, inst, session.PromptSentUnverified, nil, nil, at)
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

func TestReconnectSettlesAnIdleAgentsPromptAsNotDelivered(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "lost-prompt")
	at := unprovenSendTo(t, inst, session.PromptCouldNotConfirm)
	fx.m.armUnreachableSend(fx.repoID, inst, nil, at)

	assert.False(t, fx.feedReconnected(inst, at, 30*time.Second, reverifyIdleRow()))
	assert.False(t, fx.feedReconnected(inst, at, 31*time.Second, reverifyIdleRow()))
	assert.False(t, fx.feedReconnected(inst, at, 40*time.Second, reverifyIdleRow()), "three frames are not enough before the window has passed")
	_, status := inst.LastPromptDelivery()
	require.Equal(t, session.PromptCouldNotConfirm, status)

	require.True(t, fx.feedReconnected(inst, at, 30*time.Second+unreachableSendSettleWindow, reverifyIdleRow()))
	_, status = inst.LastPromptDelivery()
	assert.Equal(t, session.PromptNotDelivered, status, "an agent idle through the observed window never began the prompt's turn")
	assert.False(t, fx.unreachableSendArmed(inst), "a settled send is done")

	data := inst.ToInstanceData()
	assert.Equal(t, session.IdleReasonPromptNotDelivered, session.IdleReasonFor(data), "the row reads prompt not delivered")
	raw, err := json.Marshal(data)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"last_prompt_delivery_status":"not-delivered"`)
	assert.Contains(t, string(raw), `"last_prompt_delivery_note":"`+unreachableSendNote+`"`)
	assert.Contains(t, unreachableSendNote, "Send the prompt again")
	assert.Contains(t, fx.logs.warnings.String(), "it was not resent")

	// The next send owns the record, and its note is gone with the old verdict.
	unprovenSendTo(t, inst, session.PromptDelivered)
	assert.Empty(t, inst.LastPromptDeliveryNote())
}

func TestReconnectPromotesAPromptWhoseTurnBegan(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "landed")
	at := unprovenSendTo(t, inst, session.PromptSentUnverified)
	fx.m.armUnreachableSend(fx.repoID, inst, nil, at)

	assert.False(t, fx.feedReconnected(inst, at, 30*time.Second, reverifyBusyRow("5s")))
	require.True(t, fx.feedReconnected(inst, at, 31*time.Second, reverifyBusyRow("6s")))
	_, status := inst.LastPromptDelivery()
	assert.Equal(t, session.PromptDelivered, status, "a turn that began after the send is delivered, as #6474 promotes it")
	assert.Empty(t, inst.LastPromptDeliveryNote())
	assert.False(t, fx.unreachableSendArmed(inst))
}

func TestReconnectNeverRefutesWhileATurnItCannotAttributeRuns(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "busy")
	at := unprovenSendTo(t, inst, session.PromptSentUnverified)
	fx.m.armUnreachableSend(fx.repoID, inst, nil, at)

	// A turn that began long before the send: never the prompt's, never idle.
	assert.False(t, fx.feedReconnected(inst, at, 30*time.Second, reverifyBusyRow("9m 0s")))
	assert.False(t, fx.feedReconnected(inst, at, 31*time.Second, reverifyBusyRow("9m 1s")))
	for d := 40 * time.Second; d <= 2*unreachableSendSettleWindow+30*time.Second; d += 10 * time.Second {
		assert.False(t, fx.feedReconnected(inst, at, d, reverifyIdleRow()))
	}
	_, status := inst.LastPromptDelivery()
	assert.Equal(t, session.PromptSentUnverified, status, "a turn that may have been the prompt's withholds the negative")
}

// A sandbox whose link alone was down may have taken the prompt and finished the
// turn unseen. Its pane then changed since the last frame it served, and that
// change — or a reattach that lost the comparison — must never read as a loss.
func TestReconnectNeverRefutesAPaneThatChangedWhileUnseen(t *testing.T) {
	for name, obs := range map[string]session.Observation{
		"updated":  {Captured: true, Updated: true, Content: reverifyIdleRow()},
		"baseline": {Captured: true, Baseline: true, Content: reverifyIdleRow()},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newHostWakeFixture(t)
			inst, _ := fx.track(t, "unseen-"+name)
			at := unprovenSendTo(t, inst, session.PromptCouldNotConfirm)
			fx.m.armUnreachableSend(fx.repoID, inst, nil, at)
			key := stableSessionKey(fx.repoID, inst)

			assert.False(t, fx.m.noteUnreachableSendEvidence(key, inst, obs, at.Add(30*time.Second)))
			for d := 31 * time.Second; d <= 30*time.Second+2*unreachableSendSettleWindow; d += 5 * time.Second {
				assert.False(t, fx.feedReconnected(inst, at, d, reverifyIdleRow()))
			}
			_, status := inst.LastPromptDelivery()
			assert.Equal(t, session.PromptCouldNotConfirm, status, "a pane that changed while unseen withholds the negative")
		})
	}
}

func TestReconnectSettlementIgnoresFramesFromBeforeTheOutage(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "stale")
	at := unprovenSendTo(t, inst, session.PromptSentUnverified)
	fx.m.armUnreachableSend(fx.repoID, inst, nil, at)
	for n := 0; n < 5; n++ {
		// Requested before the probe found the host silent: not a reconnect.
		assert.False(t, fx.feedReconnected(inst, at, -time.Duration(n+1)*unreachableSendSettleWindow, reverifyIdleRow()))
	}
	assert.True(t, fx.unreachableSendArmed(inst))

	fx.advance(time.Second)
	unprovenSendTo(t, inst, session.PromptSentUnverified) // a newer send supersedes it
	assert.False(t, fx.feedReconnected(inst, at, time.Hour, reverifyIdleRow()))
	assert.False(t, fx.unreachableSendArmed(inst), "an entry whose send is no longer the record's retires")
}
