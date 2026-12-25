package daemon

// Mail from a sandbox session (#8235 PR 7): a bound credential IS the caller
// — exactly the identity a local session of the same project holds, with no
// narrower sandbox-only rules. These tests drive credentialed requests
// through the real mux and gate (sandbox_scope_test.go's fixture), pinning
// the single sandbox-specific contract: `from` and the mailbox read come
// from the bound session, whatever the request claims.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
)

// mailCall is f.call plus the success envelope decode.
func (f *scopeFixture) mailCall(t *testing.T, token, path, body string, data any) (int, string) {
	t.Helper()
	code, out := f.call(t, token, path, body)
	if code == http.StatusOK && data != nil {
		var env struct {
			Data json.RawMessage `json:"data"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &env))
		require.NoError(t, json.Unmarshal(env.Data, data))
	}
	return code, out
}

// mkBoundSession registers one more session in the credential's project —
// with a report_to — persists the rows the way the manager's targeted writes
// leave them, and mints the credential the test calls with.
func (f *scopeFixture) mkBoundSession(t *testing.T, title, reportTo string) (*session.Instance, string) {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{
		Title: title, Path: f.me.Path, Program: "claude", ReportTo: reportTo,
	})
	require.NoError(t, err)
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)
	f.backends[title] = "ssh"
	f.mgr.mu.Lock()
	f.mgr.instances[daemonInstanceKey(f.repoA, title)] = inst
	f.mgr.mu.Unlock()
	raw, err := json.Marshal([]session.InstanceData{
		{ID: f.me.ID, Title: f.me.Title, Path: f.me.Path, Status: session.Running},
		{ID: f.peer.ID, Title: f.peer.Title, Path: f.me.Path, Status: session.Running},
		{ID: f.local.ID, Title: f.local.Title, Path: f.me.Path, Status: session.Running},
		{ID: inst.ID, Title: title, Path: f.me.Path, Status: session.Running, ReportTo: reportTo},
	})
	require.NoError(t, err)
	require.NoError(t, config.LoadState().SaveInstances(f.repoA, raw))
	secret, err := f.mgr.sandboxTokens.mint(inst.ID)
	require.NoError(t, err)
	return inst, secret
}

// The bound credential sends AS its session: `from` is the session's own
// title, the project is its own, and the claim fields a request carries are
// replaced — a request naming another session and another project still
// lands in the caller's project stamped with the caller's title.
func TestSandboxMail_SendStampsTheBoundSession(t *testing.T) {
	f := newScopeFixture(t)

	var send SendMailResponse
	code, out := f.mailCall(t, f.secret, "/v1/SendMail",
		`{"to":"peer","subject":"s","body":"hi","session_id":"`+f.other.ID+`","repo_id":"`+f.repoB+`"}`, &send)
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, f.me.Title, send.From, "the bound session's title is stamped, never the claimed session's")
	assert.Equal(t, "peer", send.To)
	assert.Equal(t, []string{"peer"}, send.Recipients)

	// And the peer's own credential reads the message back — the same-project
	// round trip a local session gets.
	peerSecret, err := f.mgr.sandboxTokens.mint(f.peer.ID)
	require.NoError(t, err)
	var check CheckMailResponse
	code, out = f.mailCall(t, peerSecret, "/v1/CheckMail", `{"peek":true}`, &check)
	require.Equal(t, http.StatusOK, code, out)
	require.Len(t, check.Messages, 1)
	assert.Equal(t, send.ID, check.Messages[0].ID)
	assert.Equal(t, f.me.Title, check.Messages[0].From)
	assert.Equal(t, "hi", check.Messages[0].Body)
}

// Naming a sender is the one thing a bound credential may never do — `from`
// can only ever be the bound session, so a request that supplies one is
// refused outright.
func TestSandboxMail_SendCannotNameASender(t *testing.T) {
	f := newScopeFixture(t)
	for _, body := range []string{
		`{"to":"peer","body":"hi","from":"ghost"}`,
		`{"to":"peer","body":"hi","from":"me"}`,
		`{"to":"peer","body":"hi","from":"human"}`,
	} {
		code, out := f.call(t, f.secret, "/v1/SendMail", body)
		assert.Equalf(t, http.StatusForbidden, code, "%s: naming a sender is refused (got %s)", body, out)
	}
}

// The mailbox read is the bound session's own — the same rule a local
// session lives under: --to another address is a named refusal, a message
// the caller is not a party to is refused by get, and check only ever sees
// the caller's unhandled mail.
func TestSandboxMail_ReadsOnlyItsOwnMailbox(t *testing.T) {
	f := newScopeFixture(t)

	// Seed a message me is no party to: operator -> peer in the same project.
	var foreignSend SendMailResponse
	code, out := f.mailCall(t, "operator-token", "/v1/SendMail",
		`{"repo_id":"`+f.repoA+`","to":"peer","body":"for peer only"}`, &foreignSend)
	require.Equal(t, http.StatusOK, code, out)

	code, out = f.call(t, f.secret, "/v1/ListMail", `{"to":"peer"}`)
	assert.Equal(t, http.StatusForbidden, code, out)
	code, out = f.call(t, f.secret, "/v1/GetMail", `{"id":"`+foreignSend.ID+`"}`)
	assert.Equal(t, http.StatusForbidden, code, out)

	// me's own mailbox holds only its own mail: nothing of peer's leaks in.
	var list ListMailResponse
	code, out = f.mailCall(t, f.secret, "/v1/ListMail", `{}`, &list)
	require.Equal(t, http.StatusOK, code, out)
	assert.Empty(t, list.Messages)

	// Once mail is addressed to the bound session the reads answer it — full
	// parity with the local shape.
	var send SendMailResponse
	code, out = f.mailCall(t, "operator-token", "/v1/SendMail",
		`{"repo_id":"`+f.repoA+`","to":"me","subject":"yours","body":"for me"}`, &send)
	require.Equal(t, http.StatusOK, code, out)
	var got mail.Message
	code, out = f.mailCall(t, f.secret, "/v1/GetMail", `{"id":"`+send.ID+`"}`, &got)
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, "yours", got.Subject)
	code, out = f.mailCall(t, f.secret, "/v1/ListMail", `{"to":"me"}`, &list)
	require.Equal(t, http.StatusOK, code, out)
	require.Len(t, list.Messages, 1)
	assert.Equal(t, send.ID, list.Messages[0].ID)
}

// `to` resolves inside the bound session's project only — a title that lives
// in another project is an unknown recipient even when the request also
// names that project's repo id: the scope field is replaced by the owner's.
func TestSandboxMail_ToResolvesInTheBoundProjectOnly(t *testing.T) {
	f := newScopeFixture(t)
	for _, body := range []string{
		`{"to":"foreign","body":"hi"}`,
		`{"to":"foreign","body":"hi","repo_id":"` + f.repoB + `"}`,
		`{"to":"foreign","body":"hi","repo_path":"/anywhere"}`,
	} {
		code, out := f.call(t, f.secret, "/v1/SendMail", body)
		assert.Equalf(t, http.StatusNotFound, code, "%s must not reach another project (got %s)", body, out)
	}
}

// check --wait keeps the local bound — the same 30 minutes a local caller
// gets, no sandbox-specific cap.
func TestSandboxMail_CheckWaitKeepsTheLocalBound(t *testing.T) {
	f := newScopeFixture(t)
	code, out := f.call(t, f.secret, "/v1/CheckMail",
		fmt.Sprintf(`{"wait_ms":%d,"peek":true}`, maxMailWaitMs+1))
	assert.Equal(t, http.StatusBadRequest, code, out)
	code, out = f.call(t, f.secret, "/v1/CheckMail", `{"wait_ms":1,"peek":true}`)
	assert.Equal(t, http.StatusOK, code, out)
}

// FinishDispatch closes only the bound session's own dispatch and reports to
// that session's effective report_to — a same-project peer's open dispatch
// is untouched, and a claimed session/repo is replaced.
func TestSandboxMail_FinishDispatchClosesOnlyItsOwn(t *testing.T) {
	f := newScopeFixture(t)
	worker, secret := f.mkBoundSession(t, "worker", "peer")

	box, err := f.mgr.mailStoreFor(f.repoA)
	require.NoError(t, err)
	mine, opened, err := box.store.OpenDispatch(mail.Dispatch{
		SessionID: worker.ID, Title: worker.Title, ReportTo: "peer", Via: mail.DispatchViaBrief})
	require.NoError(t, err)
	require.True(t, opened)
	_, opened, err = box.store.OpenDispatch(mail.Dispatch{
		SessionID: f.peer.ID, Title: f.peer.Title, ReportTo: "me", Via: mail.DispatchViaSendPrompt})
	require.NoError(t, err)
	require.True(t, opened)

	var fin FinishDispatchResponse
	code, out := f.mailCall(t, secret, "/v1/FinishDispatch",
		`{"type":"done","summary":"shipped","session_id":"`+f.other.ID+`","repo_id":"`+f.repoB+`"}`, &fin)
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, worker.Title, fin.From, "the finish reports as the bound session")
	assert.Equal(t, "peer", fin.To, "the report goes to the bound session's report_to")
	assert.Equal(t, []string{"peer"}, fin.Recipients)
	assert.Equal(t, mine.ID, fin.ReplyTo, "the closed dispatch is stamped as reply_to")

	_, stillOpen := box.store.OpenDispatchForSession(worker.ID)
	assert.False(t, stillOpen, "the caller's own dispatch closes")
	_, stillOpen = box.store.OpenDispatchForSession(f.peer.ID)
	assert.True(t, stillOpen, "a same-project peer's dispatch is untouched")

	// The peer reads the report as ordinary mail — the report reached its
	// report_to, not anywhere else.
	peerSecret, err := f.mgr.sandboxTokens.mint(f.peer.ID)
	require.NoError(t, err)
	var check CheckMailResponse
	code, out = f.mailCall(t, peerSecret, "/v1/CheckMail", `{"peek":true}`, &check)
	require.Equal(t, http.StatusOK, code, out)
	require.Len(t, check.Messages, 1)
	assert.Equal(t, fin.ID, check.Messages[0].ID)
	assert.Equal(t, worker.Title, check.Messages[0].From)
	assert.Equal(t, "done", string(check.Messages[0].Type))
}

// A credential whose session is no longer tracked — never committed, or
// already gone — gets the scope's refusal on every mail route, before the
// handlers' own gates.
func TestSandboxMail_GoneSessionIsRefused(t *testing.T) {
	f := newScopeFixture(t)
	ghost, err := f.mgr.sandboxTokens.mint("ghost-session-id")
	require.NoError(t, err)
	for route, body := range map[string]string{
		"/v1/SendMail":       `{"to":"peer","body":"x"}`,
		"/v1/CheckMail":      `{}`,
		"/v1/ListMail":       `{}`,
		"/v1/GetMail":        `{"id":"x"}`,
		"/v1/FinishDispatch": `{"type":"done"}`,
	} {
		_, out := f.call(t, ghost, route, body)
		assert.Containsf(t, out, scopeRefusal, "%s must refuse a credential whose session is gone", route)
	}
}

// sandboxErrorMessage decodes an error envelope's message and code.
func sandboxErrorMessage(t *testing.T, out string) (string, string) {
	t.Helper()
	var env struct {
		Error struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &env), out)
	return env.Error.Message, env.Error.Code
}

// An unknown recipient tells the sandbox which name was rejected — the one it
// sent — and why, but never the project's session list (#8862). The local
// refusal names that roster; the sandbox text is the lead, the caller's own
// quoted name and constant words.
func TestSandboxMail_UnknownRecipientEchoesTheNameNotTheRoster(t *testing.T) {
	f := newScopeFixture(t)
	roster := []string{f.peer.Title, f.local.Title, "Sessions in this project", "af sessions list"}
	long := strings.Repeat("é", maxEchoedRecipientBytes) // two bytes a rune: the cut lands mid-rune
	for name, tc := range map[string]struct{ path, body, to string }{
		"a mistyped title": {"/v1/SendMail", `{"to":"ws-operability2-sb","body":"hi"}`, "ws-operability2-sb"},
		"a comma list":     {"/v1/SendMail", `{"to":"ws-cleanup-sb,peer","body":"hi"}`, "ws-cleanup-sb,peer"},
		"a long name":      {"/v1/SendMail", `{"to":"` + long + `","body":"hi"}`, long},
		"a question":       {"/v1/AskQuestion", `{"to":"ghost","question":"q?","options":[{"label":"a"}]}`, "ghost"},
	} {
		t.Run(name, func(t *testing.T) {
			code, out := f.call(t, f.secret, tc.path, tc.body)
			require.Equal(t, http.StatusNotFound, code, out)
			msg, errCode := sandboxErrorMessage(t, out)
			assert.Equal(t, sandboxUnknownRecipientMessage(tc.to), msg)
			assert.True(t, strings.HasPrefix(msg, MailUnknownRecipientLead+" "), "the lead the CLI keys its exit code on survives")
			assert.Contains(t, msg, "one recipient per send")
			assert.Equal(t, "mail_refusal", errCode)
			for _, title := range roster {
				if !strings.Contains(tc.to, title) {
					assert.NotContains(t, msg, title, "the roster stays withheld")
				}
			}
			if len(tc.to) > maxEchoedRecipientBytes {
				assert.NotContains(t, msg, tc.to, "the echo is bounded")
				assert.True(t, strings.Contains(msg, "…") && len(msg) < maxEchoedRecipientBytes+200, msg)
			} else {
				assert.Contains(t, msg, fmt.Sprintf("%q", tc.to))
			}
		})
	}

	// An unrelated mail refusal is still the generic text.
	code, out := f.call(t, f.secret, "/v1/SendMail", `{"to":"peer","body":"hi","from":"ghost"}`)
	require.Equal(t, http.StatusForbidden, code, out)
	msg, _ := sandboxErrorMessage(t, out)
	assert.Equal(t, sandboxGenericRequestMsg, msg)
}
