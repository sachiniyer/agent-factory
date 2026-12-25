package daemon

// #8235, sandboxes: agent mail and the task-mail default reach a session off
// this machine only when its agent-server serves composer frames AND it can
// read its mail (a live recorded callback), through the one shared test
// mailWakeReachable. A sandbox without the frame route reads as "cannot
// tell": no wake, tasks still typed. A sandbox paused at fire time is
// typed; task mail held until after a pause resumes it once per batch; agent
// mail never resumes one.

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/sachiniyer/agent-factory/task"
)

// advertiseComposerFrames stands in for the /v1/health advertisement of the
// sandboxes in set.
func advertiseComposerFrames(t *testing.T, set ...*session.Instance) {
	t.Helper()
	orig := composerFrameAdvertised
	composerFrameAdvertised = func(i *session.Instance) bool {
		for _, s := range set {
			if s == i {
				return true
			}
		}
		return false
	}
	t.Cleanup(func() { composerFrameAdvertised = orig })
}

func TestSandboxWake_AgentMailWakesOnlyAnAdvertisedSandboxThatCanReadItsMail(t *testing.T) {
	for _, tc := range []struct {
		name       string
		advertised bool
		ref        string
		wakes      bool
	}{
		{"frames and a live callback", true, "ref-1", true},
		{"an older agent-server", false, "ref-1", false},
		{"no callback recorded", true, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMailFixture(t)
			p := stubPump(t, f)
			now := wakeClock(t, f)
			f.offBox(t, f.me, tc.ref, tc.ref != "", true)
			if tc.advertised {
				advertiseComposerFrames(t, f.me)
			}
			f.me.SetStatusForTest(session.Ready)
			f.agentMail(t, "peer", "me", mail.TypeMessage)
			*now = now.Add(agentMailQuietWindow)
			if !tc.advertised {
				assert.False(t, f.mgr.taskMailPumpOwed(), "a sandbox whose composer af cannot read owes no pass")
			}
			f.mgr.pumpTaskMail()
			if tc.wakes {
				require.Len(t, p.sends, 1)
				assert.Equal(t, "me", p.sends[0].Title)
				return
			}
			assert.Empty(t, p.sends)
		})
	}
}

func TestSandboxWake_TaskDefaultMailsAnAdvertisedSandboxThatCanReadItsMail(t *testing.T) {
	useRealDeliveryDefault(t)
	def := func(f *mailFixture) DeliverPromptRequest {
		r := f.mailReq("me", "p")
		r.Deliver = ""
		return r
	}

	f := newMailFixture(t)
	f.offBox(t, f.me, "ref-1", true, true)
	assert.Equal(t, task.DeliverPrompt, f.mgr.resolveTaskDelivery(f.repoA, def(f), true), "an older agent-server is typed")
	advertiseComposerFrames(t, f.me)
	assert.Equal(t, task.DeliverMail, f.mgr.resolveTaskDelivery(f.repoA, def(f), true))

	f.me.ReconcilePaused(&session.PausedData{Since: time.Now(), Reason: "idle for 15m"})
	assert.Equal(t, task.DeliverPrompt, f.mgr.resolveTaskDelivery(f.repoA, def(f), true),
		"a paused sandbox is typed: the typed run resumes it, mail alone never does")

	g := newMailFixture(t)
	g.offBox(t, g.me, "", false, true)
	advertiseComposerFrames(t, g.me)
	assert.Equal(t, task.DeliverPrompt, g.mgr.resolveTaskDelivery(g.repoA, def(g), true), "no callback: typed")

	r := def(g)
	r.Title = "new-lane"
	assert.Equal(t, task.DeliverPrompt, g.mgr.resolveTaskDelivery(g.repoA, r, false), "a target af would create is typed")
}

// Agent mail never resumes a paused sandbox. Task mail does, once per batch,
// whichever mode stored it: default mail stored while the sandbox was awake
// and held by a draft, then left behind by an idle-pause, gets exactly one
// resume and then the nudge, as the typed run would have reached it.
func TestSandboxWake_HeldDefaultTaskMailResumesAPausedSandboxOnce(t *testing.T) {
	f := newMailFixture(t)
	p := stubPump(t, f)
	now := wakeClock(t, f)
	wakes := 0
	origWake := mailPumpWake
	mailPumpWake = func(*Manager, string, *session.Instance) { wakes++ }
	t.Cleanup(func() { mailPumpWake = origWake })
	f.offBox(t, f.me, "ref-1", true, true)
	advertiseComposerFrames(t, f.me)
	f.me.SetStatusForTest(session.Ready)
	paused := &session.PausedData{Since: time.Now(), Reason: "idle for 15m"}

	f.me.ReconcilePaused(paused)
	f.agentMail(t, "peer", "me", mail.TypeDone)
	*now = now.Add(agentMailQuietWindow)
	f.mgr.pumpTaskMail()
	assert.Zero(t, wakes, "agent mail never resumes a paused sandbox")

	// Awake: default task mail is stored and held by a draft.
	f.me.ReconcilePaused(nil)
	p.composerEmpty = false
	box, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	_, err = box.store.Append(mail.Message{From: "task:nightly", To: "me", Recipients: []string{"me"},
		Type: mail.TypeMessage, Subject: "s", Body: "b", Payload: taskMailDefaultPayload})
	require.NoError(t, err)
	f.mgr.pumpTaskMail()
	require.Empty(t, p.sends, "the draft holds it")
	require.Zero(t, wakes)

	// The sandbox idle-pauses before the nudge: one resume, not one per pass.
	f.me.ReconcilePaused(paused)
	for i := 0; i < 3; i++ {
		f.mgr.pumpTaskMail()
	}
	assert.Equal(t, 1, wakes, "exactly one resume for the batch")
	assert.Empty(t, p.sends, "nothing is typed while paused")

	// Resumed and the draft gone: the nudge covers the task mail and the agent mail.
	f.me.ReconcilePaused(nil)
	p.composerEmpty = true
	f.mgr.pumpTaskMail()
	require.Len(t, p.sends, 1)
	assert.Equal(t, "You have 2 new af messages. Run: af mail check", p.sends[0].Prompt)
	assert.Equal(t, 1, wakes)
}

// The pump's send to a sandbox has its own budget (mailPumpSendBudget). A
// sandbox that answers the read but stalls the send costs the pass at most
// that budget: a local session in the same pass is still nudged within it,
// the stalled nudge counts as unconfirmed (marked, never retyped), and the
// sandbox starts the shared back-off, so the next pass does not send to it.
func TestSandboxWake_AStalledSendCostsThePassOneBudget(t *testing.T) {
	assertBudget, ok := session.SendPromptBudget(mailPumpSendContext())
	require.True(t, ok)
	assert.Equal(t, mailPumpSendBudget, assertBudget, "the pump's send carries its budget")

	f := newMailFixture(t)
	orig := mailPumpSendBudget
	mailPumpSendBudget = 300 * time.Millisecond
	t.Cleanup(func() { mailPumpSendBudget = orig })
	f.offBox(t, f.me, "ref-1", true, true)
	advertiseComposerFrames(t, f.me)
	f.me.SetStatusForTest(session.Ready)
	f.peer.SetStatusForTest(session.Ready)

	backedOff := map[string]bool{}
	origRead, origSend, origBackOff := mailPumpComposerRead, mailPumpSend, mailPumpBackOff
	t.Cleanup(func() { mailPumpComposerRead, mailPumpSend, mailPumpBackOff = origRead, origSend, origBackOff })
	mailPumpBackOff = func(inst *session.Instance) { backedOff[inst.Title] = true }
	mailPumpComposerRead = func(inst *session.Instance) tmux.ComposerReading {
		if backedOff[inst.Title] {
			return tmux.ComposerUnreadable // the back-off answers "cannot tell"
		}
		return tmux.ComposerEmpty
	}
	sends := map[string]int{}
	mailPumpSend = func(m *Manager, req SendPromptRequest, guard func(*session.Instance, string) error) (session.PromptDeliveryStatus, error) {
		m.mu.Lock()
		inst := m.instances[daemonInstanceKey(req.RepoID, req.Title)]
		m.mu.Unlock()
		if gerr := guard(inst, req.RepoID); gerr != nil {
			return session.PromptCouldNotConfirm, notAttempted(gerr)
		}
		sends[req.Title]++
		if req.Title == "me" { // the sandbox stalls until its budget runs out
			time.Sleep(mailPumpSendBudget)
			return session.PromptCouldNotConfirm, fmt.Errorf("send-prompt: context deadline exceeded")
		}
		return session.PromptDelivered, nil
	}

	stalled := f.taskMail(t, "me", "for the sandbox")
	f.taskMail(t, "peer", "for the local session")
	start := time.Now()
	f.mgr.pumpTaskMail()
	assert.Less(t, time.Since(start), mailPumpSendBudget+2*time.Second, "one budget, not the remote submit's worst case")
	assert.Equal(t, 1, sends["peer"], "the local session is nudged in the same pass")
	assert.Equal(t, 1, sends["me"])
	assert.True(t, backedOff["me"], "a failed send starts the sandbox's back-off")
	assert.False(t, backedOff["peer"])
	assert.Contains(t, f.message(t, stalled.ID).NudgedAt, "me", "an unconfirmed nudge is marked, never retyped")

	f.taskMail(t, "me", "more for the sandbox")
	start = time.Now()
	f.mgr.pumpTaskMail()
	assert.Equal(t, 1, sends["me"], "backed off: no send")
	assert.Less(t, time.Since(start), mailPumpSendBudget, "and no wait")
}

// The pump's real send carries its budget to the sandbox: mailPumpSend,
// unstubbed, against a real remote agent-server whose send-prompt stalls,
// returns within the budget. It fails if mailPumpSend stops passing
// mailPumpSendContext on, or if the session's send stops handing that context
// to the remote call (see TestInstanceSendPromptWithEvidenceCtx_CarriesTheSendBudget):
// either would wait out the stall instead.
func TestSandboxWake_ThePumpsRealSendCarriesItsBudget(t *testing.T) {
	const stallFor = 12 * time.Second
	orig := mailPumpSendBudget
	mailPumpSendBudget = 300 * time.Millisecond
	t.Cleanup(func() { mailPumpSendBudget = orig })
	reached := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agent/send-prompt" {
			http.NotFound(w, r)
			return
		}
		select {
		case reached <- struct{}{}:
		default:
		}
		// Drain the body so the server notices the client hanging up and the
		// handler ends with the budget rather than at stallFor.
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(stallFor):
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	manager, repoID, repoPath := newStatusTestManager(t)
	inst, _ := registerStartedRemote(t, manager, repoID, repoPath, "stalled-sandbox", srv.URL, session.Ready)

	start := time.Now()
	status, err := mailPumpSend(manager, SendPromptRequest{
		ID: inst.ID, Title: inst.Title, RepoID: repoID,
		Prompt: taskMailNudgeLine(1), TaskOrigin: true,
	}, func(*session.Instance, string) error { return nil })
	elapsed := time.Since(start)
	require.Len(t, reached, 1, "the send reached the sandbox")
	require.Error(t, err)
	assert.False(t, isNotAttemptedErr(err) || errors.Is(err, errNotAttempted), "cut short, the send may have landed: %v", err)
	assert.Equal(t, session.PromptCouldNotConfirm, status)
	assert.Less(t, elapsed, 5*time.Second, "the budget reached the remote send")
}
