package daemon

// The mailbox's security property (#8235 PR 2), pinned:
//
//   - `from` is stamped from the resolved caller, never taken from the request
//     (TestMailSend_SpoofedFromIsIgnored — a request that supplies `from` has
//     it overwritten, not trusted).
//   - A caller reads only its own mail: CheckMail/ListMail answer the caller's
//     mailbox, and GetMail answers only mail the caller sent or received —
//     anything else is a named refusal, never an empty list
//     (TestMailRead_ForeignMailIsRefusedNotHidden).
//   - Everything is project-scoped: a session can never reach another
//     project's store (TestMail_CrossProjectIsRefused).
//
// Plus the refusal contract (api.md): unknown recipient, empty groups, bounds.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
)

type mailFixture struct {
	cs      *controlServer
	mgr     *Manager
	repoA   string // the caller sessions' project
	repoB   string // another project
	me      *session.Instance
	peer    *session.Instance
	lurker  *session.Instance // same project, never a party to the mail
	foreign *session.Instance // repoB's session
}

func newMailFixture(t *testing.T) *mailFixture {
	t.Helper()
	mgr, repoA, repoPath := newStatusTestManager(t)
	mgr.readyOnce.Do(func() { close(mgr.ready) })
	const repoB = "zz-other-project-0001"

	f := &mailFixture{cs: &controlServer{manager: mgr}, mgr: mgr, repoA: repoA, repoB: repoB}
	mk := func(repoID, title string) *session.Instance {
		inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: repoPath, Program: "claude"})
		require.NoError(t, err)
		inst.SetStartedForTest(true)
		// Running, not Ready: LiveReady classifies ActivityIdle, and the
		// empty-group tests need sessions that are NOT idle by default.
		inst.SetStatusForTest(session.Running)
		mgr.mu.Lock()
		mgr.instances[daemonInstanceKey(repoID, title)] = inst
		mgr.mu.Unlock()
		return inst
	}
	f.me = mk(repoA, "me")
	f.peer = mk(repoA, "peer")
	f.lurker = mk(repoA, "lurker")
	f.foreign = mk(repoB, "foreign")

	// Persist the rows the way the real manager does — refreshLocked
	// re-derives the tracked set from disk, and an unpersisted fixture row
	// could be dropped by the first refresh.
	rows := func(insts ...*session.Instance) []byte {
		var data []session.InstanceData
		for _, i := range insts {
			data = append(data, session.InstanceData{ID: i.ID, Title: i.Title, Path: repoPath, Status: session.Running})
		}
		raw, err := json.Marshal(data)
		require.NoError(t, err)
		return raw
	}
	require.NoError(t, config.LoadState().SaveInstances(repoA, rows(f.me, f.peer, f.lurker)))
	require.NoError(t, config.LoadState().SaveInstances(repoB, rows(f.foreign)))
	return f
}

func (f *mailFixture) send(t *testing.T, req SendMailRequest) SendMailResponse {
	t.Helper()
	var resp SendMailResponse
	require.NoError(t, f.cs.sendMail(req, &resp))
	return resp
}

func (f *mailFixture) sendErr(t *testing.T, req SendMailRequest) error {
	t.Helper()
	var resp SendMailResponse
	return f.cs.sendMail(req, &resp)
}

// httpStatus pulls the refusal's declared HTTP status the way rpcHandlerCtx
// does, so a test asserts the api.md status table without booting a mux.
func mailHTTPStatus(t *testing.T, err error) int {
	t.Helper()
	var shaped interface{ HTTPStatus() int }
	require.ErrorAs(t, err, &shaped)
	return shaped.HTTPStatus()
}

// --- THE SECURITY PROPERTY -------------------------------------------------------

// The load-bearing pin: a request's `from` is NEVER honored. The daemon
// stamps the resolved caller — a session's canonical title, `human` for a
// sessionless caller — and a spoofed field is overwritten, not trusted.
func TestMailSend_SpoofedFromIsIgnored(t *testing.T) {
	f := newMailFixture(t)

	// A session caller naming a different sender: stamped as itself.
	got := f.send(t, SendMailRequest{
		SessionID: f.me.ID, To: "peer", Body: "hi",
		From: "attacker",
	})
	assert.Equal(t, "me", got.From, "the daemon stamps the resolved caller, never the request's from")
	stored := f.mustGet(t, GetMailRequest{SessionID: f.me.ID, ID: got.ID})
	assert.Equal(t, "me", stored.From)

	// A sessionless caller is human; naming a sender changes nothing.
	got = f.send(t, SendMailRequest{
		RepoID: f.repoA, To: "peer", Body: "from the desk",
		From: "worker",
	})
	assert.Equal(t, "human", got.From)
	stored = f.mustGet(t, GetMailRequest{RepoID: f.repoA, ID: got.ID})
	assert.Equal(t, "human", stored.From)
}

// Read scope: a caller reads only mail addressed to it. A foreign mailbox is
// a named refusal — never an empty list that hides the mail exists.
func TestMailRead_ForeignMailIsRefusedNotHidden(t *testing.T) {
	f := newMailFixture(t)
	got := f.send(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Body: "brief"})

	// The recipient reads and the mark lands.
	var check CheckMailResponse
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.peer.ID}, &check))
	require.Len(t, check.Messages, 1)
	assert.Equal(t, got.ID, check.Messages[0].ID)

	// The sender can show its own sent message by id.
	f.mustGet(t, GetMailRequest{SessionID: f.me.ID, ID: got.ID})

	// A third session in the SAME project cannot show it — named refusal.
	err := f.getErr(GetMailRequest{SessionID: f.lurker.ID, ID: got.ID})
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailForeignMailboxLead)
	assert.Equal(t, 403, mailHTTPStatus(t, err))

	// Nor list another address's mailbox — refused, not an empty list.
	var list ListMailResponse
	err = f.cs.listMail(ListMailRequest{SessionID: f.lurker.ID, To: "peer"}, &list)
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailForeignMailboxLead)

	// And its own list is genuinely empty (the refusal above is what proves
	// the empty list isn't hiding foreign mail).
	require.NoError(t, f.cs.listMail(ListMailRequest{SessionID: f.lurker.ID}, &list))
	assert.Empty(t, list.Messages)
}

// Project scope: a session can never reach another project's store — not by
// naming the other project's repo id, not by addressing its sessions.
func TestMail_CrossProjectIsRefused(t *testing.T) {
	f := newMailFixture(t)

	// A session claim scoped to a different project is refused outright.
	err := f.sendErr(t, SendMailRequest{SessionID: f.me.ID, RepoID: f.repoB, To: "foreign", Body: "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailCrossProjectLead)
	assert.Equal(t, 403, mailHTTPStatus(t, err))

	// Addressing a session that only exists in ANOTHER project misses inside
	// the caller's own project — the refusal names the caller's sessions.
	err = f.sendErr(t, SendMailRequest{SessionID: f.me.ID, To: "foreign", Body: "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailUnknownRecipientLead)
	assert.NotContains(t, err.Error(), "the other project") // the refusal must not confirm repoB exists

	// The mirror: repoB's session naming repoA's project refuses the same way.
	err = f.sendErr(t, SendMailRequest{SessionID: f.foreign.ID, RepoID: f.repoA, To: "me", Body: "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailCrossProjectLead)

	// And a read scoped by the session's own project can never land in
	// another project's store: repoB's session checking mail touches repoB's
	// store, which holds nothing — the two stores never intersect.
	var check CheckMailResponse
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.foreign.ID, Peek: true}, &check))
	assert.Empty(t, check.Messages)
}

// The sandbox credential's bound identity replaces every claim — the
// constraint the route will need when PR 7 admits it to the scope table. It
// is driven here through the scoped entrypoint so the mechanism is tested
// before it is reachable.
func TestMail_SandboxOwnerConstraint(t *testing.T) {
	f := newMailFixture(t)
	ownerCtx := withSandboxOwner(context.Background(), f.me.ID)

	// The bound owner replaces a claimed session_id: stamped "me", not the
	// claimed peer.
	var resp SendMailResponse
	require.NoError(t, f.cs.sendMailScoped(ownerCtx, SendMailRequest{
		SessionID: f.peer.ID, To: "human", Body: "as bound caller",
	}, &resp))
	assert.Equal(t, "me", resp.From, "the bound credential's owner is the sender, whatever the request claims")

	// Naming a sender at all is refused.
	err := f.cs.sendMailScoped(ownerCtx, SendMailRequest{
		SessionID: f.me.ID, To: "human", Body: "x", From: "someone",
	}, &resp)
	require.Error(t, err)
	assert.Equal(t, 403, mailHTTPStatus(t, err))
}

// --- the refusal contract ---------------------------------------------------

func TestMailSend_UnknownRecipientNamesTheFleet(t *testing.T) {
	f := newMailFixture(t)
	err := f.sendErr(t, SendMailRequest{SessionID: f.me.ID, To: "ghost", Body: "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailUnknownRecipientLead)
	assert.Contains(t, err.Error(), "ghost")
	assert.Contains(t, err.Error(), "peer", "the refusal names the sessions that DO answer")
	assert.Contains(t, err.Error(), "af sessions list")
	assert.Equal(t, 404, mailHTTPStatus(t, err))
}

func TestMailSend_EmptyGroupsAreRefused(t *testing.T) {
	f := newMailFixture(t)
	// No session is idle (fixture sessions are Ready, which classifies
	// working) and none runs program "vim"; @dispatched is a documented
	// later-PR refusal.
	for _, tc := range []struct{ addr, want string }{
		{"@idle", MailEmptyGroupLead},
		{"@program:vim", MailEmptyGroupLead},
		{"@dispatched", MailDispatchedLead},
		{"@bogus", "invalid mail address"},
	} {
		err := f.sendErr(t, SendMailRequest{SessionID: f.me.ID, To: tc.addr, Body: "x"})
		require.Error(t, err, tc.addr)
		assert.Containsf(t, err.Error(), tc.want, "%s: %v", tc.addr, err)
	}
}

func TestMailSend_GroupExpansion(t *testing.T) {
	f := newMailFixture(t)

	// @program:claude expands to every live session in the project running it.
	got := f.send(t, SendMailRequest{SessionID: f.me.ID, To: "@program:claude", Body: "roll call"})
	assert.ElementsMatch(t, []string{"me", "peer", "lurker"}, got.Recipients)

	// @idle expands to the sessions idle AT SEND TIME — peer and lurker are
	// Ready (LiveReady → idle); me stays working; foreign is another project.
	f.peer.SetStatusForTest(session.Ready)
	f.lurker.SetStatusForTest(session.Ready)
	got = f.send(t, SendMailRequest{SessionID: f.me.ID, To: "@idle", Body: "who is free"})
	assert.ElementsMatch(t, []string{"peer", "lurker"}, got.Recipients)

	// Each member checks its own copy; handled state is per recipient.
	var check CheckMailResponse
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.lurker.ID}, &check))
	assert.Len(t, check.Messages, 2, "lurker got the @program and @idle copies")
	check.Messages = nil
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.me.ID}, &check))
	assert.Len(t, check.Messages, 1, "me got only the @program copy — it was not idle for @idle")
}

func TestMailSend_BoundsAreRefusedCleanly(t *testing.T) {
	f := newMailFixture(t)

	err := f.sendErr(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Body: strings.Repeat("x", mail.MaxBodyBytes+1)})
	require.Error(t, err)
	assert.ErrorIs(t, unwrapMailError(err), mail.ErrBodyTooLarge)
	assert.Contains(t, err.Error(), "commit a file and send its path")
	assert.Equal(t, 413, mailHTTPStatus(t, err))

	err = f.sendErr(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Body: "x", Payload: json.RawMessage(strings.Repeat(" ", mail.MaxPayloadBytes+1) + "{}")})
	require.Error(t, err)
	assert.Equal(t, 413, mailHTTPStatus(t, err))

	err = f.sendErr(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Body: "x", Payload: json.RawMessage(`[1,2]`)})
	require.Error(t, err)
	assert.ErrorIs(t, unwrapMailError(err), mail.ErrPayloadNotObject)
	assert.Equal(t, 400, mailHTTPStatus(t, err))

	err = f.sendErr(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Subject: "two\nlines", Body: "x"})
	require.Error(t, err)
	assert.ErrorIs(t, unwrapMailError(err), mail.ErrSubjectNotSingleLine)
}

// unwrapMailError peeks the mailError wrapper for the store sentinel it
// carried — tests assert on the sentinel, the wire on its text.
func unwrapMailError(err error) error {
	var me *mailError
	if errors.As(err, &me) {
		// The mailError's message embeds the sentinel's text; match it there.
		for _, sentinel := range []error{
			mail.ErrBodyTooLarge, mail.ErrPayloadTooLarge, mail.ErrPayloadNotObject,
			mail.ErrSubjectNotSingleLine, mail.ErrUnhandledCap, mail.ErrUnknownType,
			mail.ErrNotFound, mail.ErrNotRecipient, mail.ErrInvalidAddress,
		} {
			if strings.Contains(me.msg, sentinel.Error()) {
				return sentinel
			}
		}
	}
	return err
}

// --- check / list / show semantics -------------------------------------------

func TestMailCheck_MarksHandledPeekDoesNot(t *testing.T) {
	f := newMailFixture(t)
	f.send(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Subject: "brief"})

	var check CheckMailResponse
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.peer.ID, Peek: true}, &check))
	assert.Len(t, check.Messages, 1, "peek reads unhandled mail")
	check.Messages = nil
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.peer.ID, Peek: true}, &check))
	assert.Len(t, check.Messages, 1, "peek marks nothing — the message is still there")

	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.peer.ID}, &check))
	assert.Len(t, check.Messages, 1)
	check.Messages = nil
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.peer.ID}, &check))
	assert.Empty(t, check.Messages, "a real check marked it handled")

	// list --unhandled agrees the message is handled now.
	var list ListMailResponse
	require.NoError(t, f.cs.listMail(ListMailRequest{SessionID: f.peer.ID, Unhandled: true}, &list))
	assert.Empty(t, list.Messages)
}

func TestMailCheck_WaitWakesOnSend(t *testing.T) {
	f := newMailFixture(t)

	done := make(chan CheckMailResponse, 1)
	go func() {
		var resp CheckMailResponse
		// 5s bound: a missed wake fails fast, a working one answers in ms.
		_ = f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.peer.ID, WaitMs: 5000}, &resp)
		done <- resp
	}()
	time.Sleep(50 * time.Millisecond)
	f.send(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Body: "ping"})

	select {
	case resp := <-done:
		require.Len(t, resp.Messages, 1, "the wait must wake on the send")
	case <-time.After(3 * time.Second):
		t.Fatal("check --wait did not wake when the message was stored")
	}
}

func TestMailCheck_WaitTimesOutToEmpty(t *testing.T) {
	f := newMailFixture(t)
	var resp CheckMailResponse
	start := time.Now()
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.peer.ID, WaitMs: 150}, &resp))
	assert.Empty(t, resp.Messages)
	assert.GreaterOrEqual(t, time.Since(start), 140*time.Millisecond, "the wait must hold, not spin")
}

// --- caller resolution ---------------------------------------------------------

func TestMail_UnknownSessionClaimIsRefused(t *testing.T) {
	f := newMailFixture(t)
	err := f.sendErr(t, SendMailRequest{SessionID: "ghost-id", To: "peer", Body: "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the calling session")
	assert.Equal(t, 404, mailHTTPStatus(t, err))
}

func TestMail_SessionlessCallerNeedsAProject(t *testing.T) {
	f := newMailFixture(t)
	err := f.sendErr(t, SendMailRequest{To: "peer", Body: "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailBadRequestLead)
}

func (f *mailFixture) mustGet(t *testing.T, req GetMailRequest) mail.Message {
	t.Helper()
	var resp GetMailResponse
	require.NoError(t, f.cs.getMail(req, &resp))
	return resp
}

func (f *mailFixture) getErr(req GetMailRequest) error {
	var resp GetMailResponse
	return f.cs.getMail(req, &resp)
}

// A session's claim resolves to its canonical title even when the request
// scopes nothing else — and the stamped title is what the store records.
func TestMail_SessionClaimStampsCanonicalTitle(t *testing.T) {
	f := newMailFixture(t)
	got := f.send(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Body: "x"})
	assert.Equal(t, "me", got.From)
	assert.Equal(t, "peer", got.To)
	assert.Equal(t, []string{"peer"}, got.Recipients)
	assert.False(t, got.StoredAt.IsZero())
	assert.NotEmpty(t, got.ID)
}

// Store full is its own class — api.md wants the cap named, not a generic 500.
func TestMailSend_UnhandledCapNamesTheFix(t *testing.T) {
	f := newMailFixture(t)
	box, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	// Drive the store to the cap cheaply by writing directly — the RPC's own
	// refusal path is what this test pins, not the filling.
	for i := 0; i < mail.MaxUnhandledMessages; i++ {
		_, err := box.store.Append(mail.Message{
			From: "me", To: "peer", Recipients: []string{"peer"},
			Type: mail.TypeMessage, Body: fmt.Sprintf("flood %d", i),
		})
		require.NoError(t, err)
	}
	err = f.sendErr(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Body: "one more"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unhandled-message cap")
	assert.Contains(t, err.Error(), "af mail list --unhandled")
	assert.Equal(t, 507, mailHTTPStatus(t, err))
}
