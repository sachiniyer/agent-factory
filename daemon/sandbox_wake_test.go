package daemon

// #8235, sandboxes: agent mail and the task-mail default reach a session off
// this machine only when its agent-server serves composer frames AND it can
// read its mail (a live recorded callback), through the one shared test
// mailWakeReachable. A sandbox without the frame route reads as "cannot
// tell": no wake, tasks still typed. A sandbox paused at fire time is
// typed; task mail held until after a pause resumes it once per batch; agent
// mail never resumes one.

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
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
