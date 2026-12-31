package daemon

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
)

// setPending puts a create in flight for title, the way CreateSession
// publishes one before provisioning; the returned func ends it the way a
// failed or cancelled create does (its deferred delete).
func setPending(mgr *Manager, repoID, title string) (end func()) {
	key := daemonInstanceKey(repoID, title)
	mgr.mu.Lock()
	mgr.pendingCreates[key] = session.InstanceData{ID: "pending-" + title, Title: title}
	mgr.mu.Unlock()
	return func() {
		mgr.mu.Lock()
		delete(mgr.pendingCreates, key)
		mgr.mu.Unlock()
	}
}

// Mail to a title whose create is still running is refused as starting, not
// as unknown, and nothing is queued for it (#8976). When the create fails the
// title is unknown again and no mail waits for a later session of that name.
func TestMailSend_PendingCreateIsRefusedAsStartingAndQueuesNothing(t *testing.T) {
	f := newMailFixture(t)
	end := setPending(f.mgr, f.repoA, "newbie")

	err := f.sendErr(t, SendMailRequest{SessionID: f.me.ID, To: "newbie", Body: "early"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailStartingRecipientLead)
	assert.Contains(t, err.Error(), `"newbie"`)
	assert.Contains(t, err.Error(), "Send again in a minute")
	assert.NotContains(t, err.Error(), MailUnknownRecipientLead)
	assert.Equal(t, http.StatusConflict, mailHTTPStatus(t, err))

	// Every kind of send reaches the recipient check: each request is first
	// delivered to a live peer, so its own shape is valid, and the same
	// request to the pending title is then refused as starting.
	question := json.RawMessage(`{"question":"q?","options":[{"label":"a"}]}`)
	for _, typ := range mail.AllTypes {
		req := SendMailRequest{SessionID: f.me.ID, To: "peer", Type: string(typ), Body: "b"}
		if typ == mail.TypeQuestion {
			req.Payload = question
		}
		f.send(t, req)
		req.To = "newbie"
		err := f.sendErr(t, req)
		require.Error(t, err, typ)
		assert.Contains(t, err.Error(), MailStartingRecipientLead, typ)
	}
	ask := AskQuestionRequest{SessionID: f.me.ID, To: "peer", Question: "q?", Options: askOptions("a")}
	f.ask(t, ask)
	ask.To = "newbie"
	var askResp AskQuestionResponse
	err = f.cs.askQuestion(ask, &askResp)
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailStartingRecipientLead)
	assert.Empty(t, f.mailTo(t, f.repoA, "newbie"), "a refused send queues nothing")

	// Project scope is unchanged: another project's pending create is unknown.
	endB := setPending(f.mgr, f.repoB, "elsewhere")
	defer endB()
	err = f.sendErr(t, SendMailRequest{SessionID: f.me.ID, To: "elsewhere", Body: "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailUnknownRecipientLead)

	// The create fails: the title is unknown again, and nothing waits for it.
	end()
	err = f.sendErr(t, SendMailRequest{SessionID: f.me.ID, To: "newbie", Body: "late"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailUnknownRecipientLead)
	assert.Empty(t, f.mailTo(t, f.repoA, "newbie"))

	// The same title created again and committed: mail now lands, and only
	// what was sent after it exists.
	inst := f.mkSession(t, f.repoA, "newbie")
	f.persistRows(t, f.repoA, f.me, f.peer, f.lurker, inst)
	f.send(t, SendMailRequest{SessionID: f.me.ID, To: "newbie", Body: "now"})
	got := f.mailTo(t, f.repoA, "newbie")
	require.Len(t, got, 1)
	assert.Equal(t, "now", got[0].Body)
}

// A sandbox sender gets the still-starting text with its own name echoed and
// bounded, and nothing about the project's other sessions.
func TestSandboxMail_PendingCreateEchoesStarting(t *testing.T) {
	f := newScopeFixture(t)
	defer setPending(f.mgr, f.repoA, "newbie")()

	code, out := f.call(t, f.secret, "/v1/SendMail", `{"to":"newbie","body":"hi"}`)
	require.Equal(t, http.StatusConflict, code, out)
	msg, errCode := sandboxErrorMessage(t, out)
	assert.Equal(t, sandboxStartingRecipientMessage("newbie"), msg)
	assert.Equal(t, "mail_refusal", errCode)
	for _, title := range []string{f.peer.Title, f.local.Title} {
		assert.NotContains(t, msg, title)
	}

	// The echo is bounded like the unknown-recipient one.
	long := strings.Repeat("x", maxEchoedRecipientBytes+10)
	assert.NotContains(t, sandboxStartingRecipientMessage(long), long)
}
