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
	"os"
	"path/filepath"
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
	cs       *controlServer
	mgr      *Manager
	repoA    string // the caller sessions' project
	repoB    string // another project
	repoPath string
	me       *session.Instance
	peer     *session.Instance
	lurker   *session.Instance // same project, never a party to the mail
	foreign  *session.Instance // repoB's session
}

// mkSession registers a live session in a project. Running, not Ready:
// LiveReady classifies ActivityIdle, and the empty-group tests need sessions
// that are NOT idle by default.
func (f *mailFixture) mkSession(t *testing.T, repoID, title string) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: f.repoPath, Program: "claude"})
	require.NoError(t, err)
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)
	f.mgr.mu.Lock()
	f.mgr.instances[daemonInstanceKey(repoID, title)] = inst
	f.mgr.mu.Unlock()
	return inst
}

// persistRows writes a project's instances.json the way the real manager
// does — refreshLocked re-derives the tracked set from disk, and an
// unpersisted fixture row could be dropped by the first refresh.
func (f *mailFixture) persistRows(t *testing.T, repoID string, insts ...*session.Instance) {
	t.Helper()
	var data []session.InstanceData
	for _, i := range insts {
		data = append(data, session.InstanceData{ID: i.ID, Title: i.Title, Path: f.repoPath, Status: session.Running, ReportTo: i.ToInstanceData().ReportTo})
	}
	raw, err := json.Marshal(data)
	require.NoError(t, err)
	require.NoError(t, config.LoadState().SaveInstances(repoID, raw))
}

func newMailFixture(t *testing.T) *mailFixture {
	t.Helper()
	mgr, repoA, repoPath := newStatusTestManager(t)
	mgr.readyOnce.Do(func() { close(mgr.ready) })
	const repoB = "zz-other-project-0001"

	f := &mailFixture{cs: &controlServer{manager: mgr}, mgr: mgr, repoA: repoA, repoB: repoB, repoPath: repoPath}
	// Register the project the way a real af home has it: sessionless (human)
	// callers must name a REGISTERED project, and a project that has sessions
	// is always registered in production.
	_, err := config.RegisterProject(repoPath)
	require.NoError(t, err)
	f.me = f.mkSession(t, repoA, "me")
	f.peer = f.mkSession(t, repoA, "peer")
	f.lurker = f.mkSession(t, repoA, "lurker")
	f.foreign = f.mkSession(t, repoB, "foreign")
	f.persistRows(t, repoA, f.me, f.peer, f.lurker)
	f.persistRows(t, repoB, f.foreign)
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

	// Nor list another address's mailbox — refused, not an empty list. The
	// refusal says plainly that list reads only the caller's own mail.
	var list ListMailResponse
	err = f.cs.listMail(ListMailRequest{SessionID: f.lurker.ID, To: "peer"}, &list)
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailForeignMailboxLead)
	assert.Contains(t, err.Error(), "reads only your own mail")

	// And its own list is genuinely empty (the refusal above is what proves
	// the empty list isn't hiding foreign mail).
	require.NoError(t, f.cs.listMail(ListMailRequest{SessionID: f.lurker.ID}, &list))
	assert.Empty(t, list.Messages)
}

// The sessionless caller is `human`, and own-mailbox-only applies to the
// operator exactly as it does to a session: check returns only mail
// addressed to human, another address's mailbox is a named refusal, and a
// message between two sessions is not the operator's to show.
func TestMail_HumanReadsOnlyHumanMail(t *testing.T) {
	f := newMailFixture(t)

	toHuman := f.send(t, SendMailRequest{SessionID: f.me.ID, To: "human", Body: "for the operator"})
	between := f.send(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Body: "session mail"})

	// Check as the sessionless caller: only the human-addressed message, and
	// claiming it marks only the operator's copy.
	var check CheckMailResponse
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{RepoID: f.repoA}, &check))
	require.Len(t, check.Messages, 1)
	assert.Equal(t, toHuman.ID, check.Messages[0].ID)

	var peek CheckMailResponse
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.peer.ID, Peek: true}, &peek))
	assert.Len(t, peek.Messages, 1, "peer's copy is untouched — handled state is per recipient")

	// --to another address is the same named refusal a session gets.
	var list ListMailResponse
	err := f.cs.listMail(ListMailRequest{RepoID: f.repoA, To: "peer"}, &list)
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailForeignMailboxLead)
	assert.Equal(t, 403, mailHTTPStatus(t, err))

	// And a message between two sessions is not the operator's to show.
	err = f.getErr(GetMailRequest{RepoID: f.repoA, ID: between.ID})
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailForeignMailboxLead)

	// But a message addressed TO the operator shows fine — it is a party.
	f.mustGet(t, GetMailRequest{RepoID: f.repoA, ID: toHuman.ID})
}

// A sessionless repo_id must name a KNOWN mail project: a well-formed but
// never-seen id used to mint <AF home>/mail/<id>/ on first use, stranding
// mail in a store no project owns. The same applies to a repo_path whose
// git repo af never heard of — the property is "no store for an unknown
// project", not just an id check.
func TestMail_SessionlessRepoMustBeRegistered(t *testing.T) {
	f := newMailFixture(t)

	err := f.sendErr(t, SendMailRequest{RepoID: "zz-unregistered-1", To: "peer", Body: "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailUnknownProjectLead)
	assert.Equal(t, 404, mailHTTPStatus(t, err))
	assert.NoDirExists(t, filepath.Join(os.Getenv("AGENT_FACTORY_HOME"), "mail", "zz-unregistered-1"),
		"no store may be created for an unregistered project")

	// A repo_path that resolves but was never registered refuses the same way.
	err = f.sendErr(t, SendMailRequest{RepoPath: setupControlRepo(t), To: "peer", Body: "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailUnknownProjectLead)

	// A read refuses before a store exists too.
	var check CheckMailResponse
	err = f.cs.checkMail(context.Background(), CheckMailRequest{RepoID: "zz-unregistered-1"}, &check)
	require.Error(t, err)
	assert.Contains(t, err.Error(), MailUnknownProjectLead)

	// The registered project still works for the human caller.
	got := f.send(t, SendMailRequest{RepoID: f.repoA, To: "peer", Body: "x"})
	assert.Equal(t, "human", got.From)
}

// The play-test's exact setup: sessions exist in a project af never
// `projects add`-ed — session creation does not register a project — and the
// registry staying empty must NOT lock the operator out. A tracked session
// (live or archived) vouches for the id; send, check and list all work.
func TestMail_SessionlessRepoKnownViaSessions(t *testing.T) {
	f := newMailFixture(t)
	// repoB is never registered — its only claim is the `foreign` session row.
	got := f.send(t, SendMailRequest{RepoID: f.repoB, To: "human", Body: "operator only"})
	assert.Equal(t, "human", got.From)

	var check CheckMailResponse
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{RepoID: f.repoB}, &check))
	require.Len(t, check.Messages, 1)
	assert.Equal(t, got.ID, check.Messages[0].ID)

	var list ListMailResponse
	require.NoError(t, f.cs.listMail(ListMailRequest{RepoID: f.repoB}, &list))
	assert.Len(t, list.Messages, 1)
}

// An existing mail/<id>/ dir vouches the same way — a project whose store
// outlives its registration and sessions is still a mail project.
func TestMail_SessionlessRepoKnownViaExistingStore(t *testing.T) {
	f := newMailFixture(t)
	lonely := "zz-store-only-0001"
	require.NoError(t, os.MkdirAll(
		filepath.Join(os.Getenv("AGENT_FACTORY_HOME"), "mail", lonely), 0o700))
	got := f.send(t, SendMailRequest{RepoID: lonely, To: "human", Body: "x"})
	assert.Equal(t, "human", got.From)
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

// A comma-joined list is one unknown title: the local refusal says so, and is
// otherwise the same text a plain miss gets (#8862).
func TestMailSend_UnknownRecipientWithACommaSaysOneRecipient(t *testing.T) {
	f := newMailFixture(t)
	plain := f.sendErr(t, SendMailRequest{SessionID: f.me.ID, To: "ghost", Body: "x"})
	require.Error(t, plain)
	assert.NotContains(t, plain.Error(), mailOneRecipientHint, "a plain miss carries no comma hint")

	listed := f.sendErr(t, SendMailRequest{SessionID: f.me.ID, To: "ghost,peer", Body: "x"})
	require.Error(t, listed)
	assert.Equal(t, strings.Replace(plain.Error(), `"ghost" — no session in this project answers to it. `,
		`"ghost,peer" — no session in this project answers to it. `+mailOneRecipientHint, 1), listed.Error(),
		"the hint is the only addition to the local text")
	assert.Equal(t, 404, mailHTTPStatus(t, listed))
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

// A session whose title spells a reserved identity — "human", or a
// sender-only form like daemon / task:<id> — can never read its mailbox
// (resolveMailCaller refuses it), and a sender-only recipient makes
// Store.Append refuse the whole broadcast. Group expansion therefore skips
// those sessions: @program:<name> and @idle deliver to the addressable
// members only (Codex on #8248).
func TestMailSend_GroupExpansionSkipsReservedTitles(t *testing.T) {
	f := newMailFixture(t)
	daemonish := f.mkSession(t, f.repoA, "daemon")
	operatorish := f.mkSession(t, f.repoA, "human")
	f.persistRows(t, f.repoA, f.me, f.peer, f.lurker, daemonish, operatorish)

	got := f.send(t, SendMailRequest{SessionID: f.me.ID, To: "@program:claude", Body: "roll call"})
	assert.ElementsMatch(t, []string{"me", "peer", "lurker"}, got.Recipients,
		"the daemon/human-titled sessions expand to nothing the store would refuse or they could not read")

	daemonish.SetStatusForTest(session.Ready)
	operatorish.SetStatusForTest(session.Ready)
	f.peer.SetStatusForTest(session.Ready)
	got = f.send(t, SendMailRequest{SessionID: f.me.ID, To: "@idle", Body: "who is free"})
	assert.ElementsMatch(t, []string{"peer"}, got.Recipients)

	var check CheckMailResponse
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.peer.ID}, &check))
	assert.Len(t, check.Messages, 2, "peer got both group copies")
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

// The wait bound names the CLI flag's real cap, not a raw millisecond count.
func TestMailCheck_WaitBoundNamesTheFlagCap(t *testing.T) {
	f := newMailFixture(t)
	var resp CheckMailResponse
	err := f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.peer.ID, WaitMs: maxMailWaitMs + 1}, &resp)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--wait can be at most 30m")
	assert.Equal(t, 400, mailHTTPStatus(t, err))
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
	assert.False(t, got.CreatedAt.IsZero())
	assert.NotEmpty(t, got.ID)
}

// A full mailbox is its own class — api.md wants the cap named, not a generic
// 500 — and it refuses only mail to that mailbox (#8833).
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
	assert.Contains(t, err.Error(), `mailbox "peer"`, "the refusal names the full mailbox")
	assert.Contains(t, err.Error(), "`af mail check`", "and what clears it")
	assert.NotContains(t, err.Error(), "af mail list", "not advice the sender cannot act on")
	assert.Equal(t, 507, mailHTTPStatus(t, err))

	// peer's full mailbox does not stop mail to me.
	got := f.send(t, SendMailRequest{SessionID: f.peer.ID, To: "me", Body: "still works"})
	assert.Equal(t, []string{"me"}, got.Recipients)
}

// A session titled after a reserved address — "human", or a sender-only
// form like daemon / task:<id> — could otherwise stamp `from` as the
// operator or a system sender and consume mail never addressed to a
// session. The title grammar permits the spellings (Codex on #8248);
// the mailbox refuses the identity itself, on sends AND reads.
func TestMail_ReservedTitleCannotSendOrRead(t *testing.T) {
	f := newMailFixture(t)
	reserved := f.mkSession(t, f.repoA, "human")
	senderOnly := f.mkSession(t, f.repoA, "daemon")
	taskNamed := f.mkSession(t, f.repoA, "task:abc123")
	root := f.mkSession(t, f.repoA, "root")
	// refreshLocked re-derives tracked sessions from disk on the first RPC —
	// persist every row before asserting.
	f.persistRows(t, f.repoA, f.me, f.peer, f.lurker, reserved, senderOnly, taskNamed, root)

	for _, bad := range []*session.Instance{reserved, senderOnly, taskNamed} {
		err := f.sendErr(t, SendMailRequest{SessionID: bad.ID, To: "peer", Body: "x"})
		require.Errorf(t, err, "%s send must be refused", bad.Title)
		assert.Contains(t, err.Error(), MailReservedTitleLead)
		assert.Equal(t, 409, mailHTTPStatus(t, err))

		var check CheckMailResponse
		err = f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: bad.ID}, &check)
		require.Errorf(t, err, "%s check must be refused", bad.Title)
		assert.Contains(t, err.Error(), MailReservedTitleLead)
	}
	// "root" is a reserved TITLE, not a reserved address: whoever owns it is
	// legitimately the repo's root address, so it keeps its mail identity.
	got := f.send(t, SendMailRequest{SessionID: root.ID, To: "peer", Body: "from root"})
	assert.Equal(t, "root", got.From)
}

// Two overlapping non-peek checks for the same caller must not both consume
// one message: the select-and-ack is atomic per mailbox, so exactly one
// claim returns it (Codex on #8248).
func TestMailCheck_ClaimIsAtomic(t *testing.T) {
	f := newMailFixture(t)

	results := make(chan CheckMailResponse, 2)
	for i := 0; i < 2; i++ {
		go func() {
			var resp CheckMailResponse
			_ = f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.peer.ID, WaitMs: 2500}, &resp)
			results <- resp
		}()
	}
	time.Sleep(50 * time.Millisecond)
	f.send(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Body: "once only"})

	total := 0
	deadline := time.After(5 * time.Second)
	for i := 0; i < 2; i++ {
		select {
		case resp := <-results:
			total += len(resp.Messages)
		case <-deadline:
			t.Fatal("a waiting check never returned")
		}
	}
	assert.Equal(t, 1, total, "exactly one of two overlapping claims may return a message")
}

// A check whose context is cancelled while it waits unwinds BEFORE marking —
// the handler half of the disconnect fix; the transport half is the HTTP
// socket wiring r.Context() to the connection (api/mail.go callMailRoute).
func TestMailCheck_CancelledWaitMarksNothing(t *testing.T) {
	f := newMailFixture(t)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		var resp CheckMailResponse
		done <- f.cs.checkMail(ctx, CheckMailRequest{SessionID: f.peer.ID, WaitMs: 30000}, &resp)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("a cancelled wait did not unwind")
	}

	// Mail arriving after the cancel must not be marked by the abandoned wait.
	f.send(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Body: "x"})
	box, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	assert.Equal(t, 1, box.store.UnhandledCount(), "the cancelled check must not have marked the message")
}

// A mark whose ack record landed but never fsynced is STILL consumed —
// markAck indexes a landed line on purpose — so the claim must return the
// item, not hide it behind an error the transports drop the body for
// (Codex on #8248). The seam marks for real first, exactly as markAck does
// on a landed line, then reports the unconfirmed durability.
func TestMailCheck_LandedUnsyncedAckIsStillDelivered(t *testing.T) {
	f := newMailFixture(t)
	f.send(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Body: "one"})
	f.send(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Body: "two"})
	f.send(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Body: "three"})

	prev := mailMarkHandled
	t.Cleanup(func() { mailMarkHandled = prev })
	calls := 0
	mailMarkHandled = func(b *mailBox, id, recipient string) error {
		calls++
		err := b.store.MarkHandled(id, recipient)
		require.NoError(t, err)
		if calls == 1 || calls == 3 {
			return fmt.Errorf("%w: injected fsync failure", mail.ErrDurabilityUnconfirmed)
		}
		return err
	}

	// First mark lands-but-unsyncs: the item is consumed either way, so it
	// IS the returned batch — excluding it would lose delivered mail.
	var check CheckMailResponse
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.peer.ID}, &check))
	require.Len(t, check.Messages, 1)
	assert.Equal(t, "one", check.Messages[0].Body)

	// Mid-batch landed failure: the acked prefix plus the landed item.
	check = CheckMailResponse{}
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.peer.ID}, &check))
	require.Len(t, check.Messages, 2)
	assert.Equal(t, "two", check.Messages[0].Body)
	assert.Equal(t, "three", check.Messages[1].Body)
}

// The other class: an ack that never landed. First-mark failure errors —
// nothing was consumed — and a mid-batch one returns only the acked prefix.
func TestMailCheck_UnwrittenAckStopsTheClaim(t *testing.T) {
	f := newMailFixture(t)
	f.send(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Body: "one"})
	f.send(t, SendMailRequest{SessionID: f.me.ID, To: "peer", Body: "two"})

	prev := mailMarkHandled
	t.Cleanup(func() { mailMarkHandled = prev })
	mailMarkHandled = func(*mailBox, string, string) error {
		return errors.New("disk gone")
	}
	var check CheckMailResponse
	err := f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.peer.ID}, &check)
	require.Error(t, err, "first-mark unwritten failure is an error — nothing was consumed")
	box, berr := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, berr)
	assert.Equal(t, 2, box.store.UnhandledCount(), "both messages stay unhandled")

	// Mid-batch unwritten failure returns only the really-acked prefix.
	calls := 0
	mailMarkHandled = func(b *mailBox, id, recipient string) error {
		calls++
		if calls == 1 {
			return b.store.MarkHandled(id, recipient)
		}
		return errors.New("disk gone")
	}
	check = CheckMailResponse{}
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.peer.ID}, &check))
	require.Len(t, check.Messages, 1)
	assert.Equal(t, "one", check.Messages[0].Body)
	assert.Equal(t, 1, box.store.UnhandledCount(), "only the unwritten message remains")
}

// A send whose record landed but never fsynced IS stored — AppendWithDispatches
// indexes a landed line on purpose (mail/mail.go) — so the send must answer the
// stored id plus the committed-outcome warning and still wake waiters, never a
// bare failure that loses the id and invites a retry duplicating the accepted
// message (#8302). The seam appends for real, exactly as a landed line does,
// then reports the unconfirmed durability.
func TestMailSend_LandedUnsyncedAppendStillReportsStored(t *testing.T) {
	f := newMailFixture(t)

	// Open the repo's box so a generation channel exists to capture.
	_, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	gen := f.mgr.mailGeneration(f.repoA)
	require.NotNil(t, gen)

	prev := mailAppendWithDispatches
	t.Cleanup(func() { mailAppendWithDispatches = prev })
	mailAppendWithDispatches = func(b *mailBox, m mail.Message, ds []mail.Dispatch) (mail.Message, error) {
		stored, err := b.store.AppendWithDispatches(m, ds)
		require.NoError(t, err)
		return stored, fmt.Errorf("%w: injected fsync failure", mail.ErrDurabilityUnconfirmed)
	}

	var resp SendMailResponse
	require.NoError(t, f.cs.sendMail(SendMailRequest{SessionID: f.me.ID, To: "peer", Body: "landed"}, &resp))
	require.NotEmpty(t, resp.ID, "a landed send must still answer the stored id")
	committed, warning := resp.CommittedOutcome()
	require.True(t, committed, "the send must report committed-with-warning, not a bare failure")
	assert.Contains(t, warning, "durability unconfirmed")
	assert.Equal(t, "peer", resp.To)
	assert.Equal(t, "me", resp.From)
	assert.Equal(t, []string{"peer"}, resp.Recipients)

	// The accepted message wakes long-pollers: the pre-send generation closed.
	select {
	case <-gen:
	case <-time.After(3 * time.Second):
		t.Fatal("a landed-but-unsynced send did not wake the repo's mail generation")
	}

	// And the record really is delivered: the recipient's check claims it —
	// a retry that appended a second copy would deliver it twice.
	var check CheckMailResponse
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: f.peer.ID}, &check))
	require.Len(t, check.Messages, 1)
	assert.Equal(t, resp.ID, check.Messages[0].ID)
	assert.Equal(t, "landed", check.Messages[0].Body)
}

// mailStoreError's backstop: the landed-but-unsynced sentinel maps to the
// committed carrier — classified mutation_committed, never an opaque 500
// (#8302). sendMail/finishDispatch intercept it first; this is the fallback
// that keeps a bare leak from any future path honest.
func TestMailStoreError_DurabilityUnconfirmedIsCommitted(t *testing.T) {
	err := mailStoreError(fmt.Errorf("%w: fsync: disk went away", mail.ErrDurabilityUnconfirmed))
	assert.True(t, isMutationCommitted(err), "a bare durability leak must classify committed, not opaque-500")
	assert.ErrorContains(t, err, "durability unconfirmed")
}

// The composition #8302's guard missed: the message lands and is indexed,
// but a follow-up riding the same store call fails with a PLAIN error (a
// dispatch record that failed to land — appendLine's not-landed path, not
// ErrDurabilityUnconfirmed). The send must still answer the stored id plus
// the committed-outcome marker, wake waiters, and let a retry dedupe against
// the id — never a bare failure that drops the id and invites a duplicate.
// The seam drives the real composition: the message and its dispatch record
// really land, then a plain error stands in for the unlanded dispatch
// record's "append mail record" class (errors.Join(nil, derr)).
func TestMailSend_LandedMessageWithPlainFollowupErrorReportsStored(t *testing.T) {
	f := newMailFixture(t)
	// A worker reporting to me makes sendMail's briefRedisps produce a
	// dispatch record that rides the message's store call — the exact
	// composition whose plain follow-up error the old error.Is guard missed.
	worker := f.mkReportSession(t, f.repoA, "worker", "me")

	_, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	gen := f.mgr.mailGeneration(f.repoA)
	require.NotNil(t, gen)

	prev := mailAppendWithDispatches
	t.Cleanup(func() { mailAppendWithDispatches = prev })
	mailAppendWithDispatches = func(b *mailBox, m mail.Message, ds []mail.Dispatch) (mail.Message, error) {
		stored, aerr := b.store.AppendWithDispatches(m, ds)
		require.NoError(t, aerr)
		require.NotEmpty(t, stored.ID)
		require.Len(t, ds, 1, "the brief re-dispatch rides the message's store call")
		// The message LANDED; the dispatch record riding the same call failed
		// to land — a plain error, NOT the ErrDurabilityUnconfirmed class.
		return stored, errors.New("append mail record: injected ENOSPC")
	}

	var resp SendMailResponse
	require.NoError(t, f.cs.sendMail(SendMailRequest{SessionID: f.me.ID, To: "worker", Body: "landed"}, &resp))
	require.NotEmpty(t, resp.ID, "a landed message must still answer the stored id even with a plain follow-up error")
	committed, warning := resp.CommittedOutcome()
	require.True(t, committed, "a landed message with a plain follow-up error must report committed-with-warning, not a bare failure")
	assert.Contains(t, warning, "append mail record")
	assert.Equal(t, "worker", resp.To)
	assert.Equal(t, "me", resp.From)
	assert.Equal(t, []string{"worker"}, resp.Recipients)

	// The accepted message wakes long-pollers: the pre-send generation closed.
	select {
	case <-gen:
	case <-time.After(3 * time.Second):
		t.Fatal("a landed send with a plain follow-up error did not wake the repo's mail generation")
	}

	// And the record really is delivered — a retry that appended a second
	// copy would deliver it twice.
	var check CheckMailResponse
	require.NoError(t, f.cs.checkMail(context.Background(), CheckMailRequest{SessionID: worker.ID}, &check))
	require.Len(t, check.Messages, 1)
	assert.Equal(t, resp.ID, check.Messages[0].ID)
	assert.Equal(t, "landed", check.Messages[0].Body)
}

// A genuine failure — the message never landed (stored.ID empty) — is the
// one case the new guard routes to mailStoreError as a bare failure keyed to
// the store's typed error class, never committed. A plain unlanded send
// error stays opaque so the client retries against an empty store.
func TestMailSend_UnlandedMessageIsBareFailureNotCommitted(t *testing.T) {
	f := newMailFixture(t)

	prev := mailAppendWithDispatches
	t.Cleanup(func() { mailAppendWithDispatches = prev })
	mailAppendWithDispatches = func(b *mailBox, m mail.Message, ds []mail.Dispatch) (mail.Message, error) {
		return mail.Message{}, errors.New("append mail record: disk gone")
	}

	var resp SendMailResponse
	err := f.cs.sendMail(SendMailRequest{SessionID: f.me.ID, To: "peer", Body: "nope"}, &resp)
	require.Error(t, err)
	assert.Empty(t, resp.ID, "nothing landed, so no id is answered")
	committed, _ := resp.CommittedOutcome()
	assert.False(t, committed, "an unlanded message is a genuine failure, not committed")
}
