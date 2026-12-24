package api

// The exit-code contract of `af mail` (api.md "Errors"), pinned against the
// strings the daemon actually puts on the wire: the gob socket flattens every
// handler error to its message text, so mailExitCode keys on the daemon's
// exported refusal leads and the mail package's sentinel texts — drift in
// either is a client-visible break these tests catch.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
)

func TestMailExitCode_MapsRefusalsByClass(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		// Exit 3: the 10,000-unhandled cap is a resource condition, not a refusal.
		{"unhandled cap", fmt.Errorf("rpc: %s: mailbox \"w1\" holds 10000 unhandled message(s), so nothing was sent; \"w1\" clears it by running `af mail check`", mail.ErrUnhandledCap), 3},
		// An older daemon's wording (one cap per project, before #8833).
		{"unhandled cap, older daemon", errors.New("rpc: mail store is at the 10,000 unhandled-message cap: 10000 unhandled message(s) held; run af mail list --unhandled and handle some before sending"), 3},

		// Exit 2: every request refusal.
		{"unknown recipient", fmt.Errorf("%s \"ghost\" — no session in this project answers to it", daemon.MailUnknownRecipientLead), 2},
		{"empty group", fmt.Errorf("%s: @idle — no live sessions are idle right now", daemon.MailEmptyGroupLead), 2},
		{"foreign mailbox list", fmt.Errorf("%s: the caller is \"lurker\"", daemon.MailForeignMailboxLead), 2},
		{"cross project", fmt.Errorf("%s: session \"me\" belongs to project abc", daemon.MailCrossProjectLead), 2},
		{"dispatched not wired", fmt.Errorf("%s: it expands from each session's report_to", daemon.MailDispatchedLead), 2},
		{"bad request", fmt.Errorf("%s: --wait can be at most 30m (wait_ms must be between 0 and 1800000)", daemon.MailBadRequestLead), 2},
		{"reserved title", fmt.Errorf("%s: session title %q spells a reserved mail address", daemon.MailReservedTitleLead, "human"), 2},
		{"sessionless finish", fmt.Errorf("%s: af mail done reports a session's completion — use `af mail send --to <addr>`", daemon.MailNoReportToLead), 2},
		{"stale session claim", errors.New("the calling session \"ghost\" is not tracked by the daemon"), 2},
		{"body too large", fmt.Errorf("%s: 70000 bytes; commit a file and send its path instead", mail.ErrBodyTooLarge), 2},
		{"payload too large", fmt.Errorf("%s: 9000 bytes; commit a file and send its path instead", mail.ErrPayloadTooLarge), 2},
		{"payload not object", mail.ErrPayloadNotObject, 2},
		{"subject multiline", mail.ErrSubjectNotSingleLine, 2},
		{"message not found", fmt.Errorf("%s: \"01ABC\"", mail.ErrNotFound), 2},
		{"not recipient", mail.ErrNotRecipient, 2},
		{"invalid address", fmt.Errorf("%w: %q is a group address", mail.ErrInvalidAddress, "@x"), 2},
		{"unknown type", errors.New("unknown mail type \"bogus\" (want one of [message status question answer done failed blocked])"), 2},

		// Exit 1: transport and daemon-level failures are the default.
		{"daemon unreachable", errors.New("dial unix /home/x/.agent-factory/daemon.sock: connect: no such file or directory"), 1},
		{"generic server error", errors.New("open mail store for this project: permission denied"), 1},
		{"nil-adjacent internal", errors.New("unexpected fault"), 1},
	} {
		assert.Equalf(t, tc.want, mailExitCode(tc.err), "%s: %v", tc.name, tc.err)
	}
}

// A local refusal (bad flag value, unresolvable project) is a mailUsageError —
// it exits like the daemon's own request refusals, not like a transport fault.
func TestMailExitCode_UsageErrorsAreRefusals(t *testing.T) {
	assert.Equal(t, 2, mailExitCode(mailUsage("--payload is not a JSON object: unexpected end")))
	// Wrapped is still the same class.
	assert.Equal(t, 2, mailExitCode(fmt.Errorf("check: %w", mailUsage("bad wait"))))
}

// A 404 carrying a mail refusal body surfaces the refusal — apiclient
// classifies it at the transport now (only the mux catch-all's own
// `unknown route` sentence is RouteNotServedError), so the lead match is
// all mailExitCode needs (#8248 review, #8253 play-test F1).
func TestMailExitCode_Handler404LeadStillMapsToRefusal(t *testing.T) {
	detail := daemon.MailUnknownProjectLead + ": no registered project or session has repo id zz — run `af projects add <path>`"
	assert.Equal(t, 2, mailExitCode(errors.New(detail)))
	assert.Equal(t, 1, mailExitCode(&apiclient.RouteNotServedError{
		Route: "/v1/CheckMail", Detail: fmt.Sprintf("unknown route %q", "/v1/CheckMail")}))
}

// Every list-returning mail verb prints `[]` for "nothing to show", never
// `null` — gob decoding loses the store's empty-vs-nil distinction, and JSON
// output is the contract (#8248 review F3). Pinned through marshalHuman, the
// bare-output print path.
func TestMailListOrEmpty_PrintsBracketsNotNull(t *testing.T) {
	var msgs []mail.Message // gob's empty decode: nil
	out, err := marshalHuman(mailMessagesOrEmpty(msgs), "  ")
	require.NoError(t, err)
	assert.Equal(t, "[]", string(out))

	var recips []string // send's / a message's recipients field the same way
	out, err = marshalHuman(mailListOrEmpty(recips), "  ")
	require.NoError(t, err)
	assert.Equal(t, "[]", string(out))

	// A message's own recipients field normalizes the same way inside a list.
	one := []mail.Message{{ID: "01A"}}
	out, err = marshalHuman(mailMessagesOrEmpty(one), "  ")
	require.NoError(t, err)
	assert.Contains(t, string(out), `"id": "01A"`)
	assert.Contains(t, string(out), `"recipients": []`)
}

// The completion verbs (#8235 PR 4): all three hang off `af mail`, share the
// report flags, and are local-only like every mail verb.
func TestMailFinishVerbs_RegisteredAndFlagged(t *testing.T) {
	for _, name := range []string{"done", "failed", "blocked"} {
		cmd, _, err := MailCmd.Find([]string{name})
		require.NoError(t, err)
		require.Equal(t, name, cmd.Name(), "af mail %s must exist", name)
		for _, flag := range []string{"summary", "summary-file", "payload"} {
			assert.NotNilf(t, cmd.Flags().Lookup(flag), "af mail %s must take --%s", name, flag)
		}
	}
}

// A --payload that is not a JSON object is a request refusal (exit 2), the
// same class the daemon's ErrPayloadNotObject maps to.
func TestMailFinishPayload_BadJSONIsUsageRefusal(t *testing.T) {
	for _, bad := range []string{"not json", "[1,2]", `"just a string"`, "null"} {
		_, err := mailFinishPayload(bad)
		require.Errorf(t, err, "payload %q must be refused", bad)
		assert.Contains(t, err.Error(), "--payload is not a JSON object")
		assert.Equal(t, 2, mailExitCode(err))
	}
	payload, err := mailFinishPayload(`{"pr":8254,"head":"abc","report":"r.md"}`)
	require.NoError(t, err)
	assert.JSONEq(t, `{"pr":8254,"head":"abc","report":"r.md"}`, string(payload))
	payload, err = mailFinishPayload("")
	require.NoError(t, err)
	assert.Empty(t, payload)
}

// A remote target routes mail to the targeted daemon (#8235 PR 7): a
// credential the daemon binds to a session claims that session's id — the
// daemon stamps it again server-side, so the claim only has to agree.
func TestMailRemoteCaller_BoundCredentialClaimsItsSession(t *testing.T) {
	t.Setenv("AF_DAEMON_URL", "http://box.example:8443")
	t.Setenv("AF_DAEMON_TOKEN", "sandbox-token")
	prev := callerSessionFn
	callerSessionFn = func(context.Context) (session.InstanceData, bool, error) {
		return session.InstanceData{ID: "sess-9", Title: "me"}, true, nil
	}
	t.Cleanup(func() { callerSessionFn = prev })

	got, err := mailCaller()
	require.NoError(t, err)
	assert.Equal(t, "sess-9", got.sessionID)
	assert.Empty(t, got.repoID, "the bound project is the daemon's answer, not a flag")
}

// An unbound credential against a remote target is the sessionless operator —
// but this machine's cwd names no project there, so --repo is required
// (resolved in the target's own registry). The refusal is a usage refusal,
// exit 2 like the daemon's own request refusals.
func TestMailRemoteCaller_UnboundCredentialNeedsRepo(t *testing.T) {
	t.Setenv("AF_DAEMON_URL", "http://box.example:8443")
	prev := callerSessionFn
	callerSessionFn = func(context.Context) (session.InstanceData, bool, error) {
		return session.InstanceData{}, false, nil
	}
	t.Cleanup(func() { callerSessionFn = prev })
	prevRepo := repoFlag
	repoFlag = ""
	t.Cleanup(func() { repoFlag = prevRepo })

	_, err := mailCaller()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--repo is required")
	assert.Contains(t, err.Error(), "http://box.example:8443")
	assert.Equal(t, 2, mailExitCode(err))
}

// The mail wire scopes by the REPOSITORY id, not the prj_… registry id a
// project-admin route would take: a prj_ selector resolves to the project's
// recorded RepoID (or its root as repo_path when nothing was written down),
// and a path goes on the wire verbatim for the daemon to resolve on ITS host
// (Codex on PR 7).
func TestMailRemoteRepoScope_ResolvesToRepositoryIdentity(t *testing.T) {
	t.Setenv("AF_DAEMON_URL", "http://box.example:8443")
	projects := []config.Project{
		{ID: "prj_a1", Root: "/repo/alpha", RepoID: "repo_alpha"},
		{ID: "prj_b2", Root: "/repo/beta"}, // never resolved — no RepoID recorded
	}

	id, path, err := mailProjectRepoScope("prj_a1", projects)
	require.NoError(t, err)
	assert.Equal(t, "repo_alpha", id)
	assert.Empty(t, path)

	id, path, err = mailProjectRepoScope("prj_b2", projects)
	require.NoError(t, err)
	assert.Empty(t, id)
	assert.Equal(t, "/repo/beta", path, "an unresolved record sends its root for the daemon to resolve")

	_, _, err = mailProjectRepoScope("prj_zz", projects)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a project registered")
	assert.Equal(t, 2, mailExitCode(err), "a bad selector is a usage refusal")

	// A path selector never consults the registry — it is sent as repo_path.
	id, path, err = mailRemoteRepoScope("/anywhere/on/the/remote/host")
	require.NoError(t, err)
	assert.Empty(t, id)
	assert.Equal(t, "/anywhere/on/the/remote/host", path)
}

// A remote mail refusal arrives as an envelope code, not a message the
// leads can match — the sandbox scrub replaces daemon-composed error text.
// The code still maps to the documented exit codes.
func TestMailExitCode_MapsRemoteOutcomeCodes(t *testing.T) {
	assert.Equal(t, 2, mailExitCode(&apiclient.MailOutcomeError{
		Code: apiproto.ErrorCodeMailRefusal, Message: "the request was not accepted"}))
	assert.Equal(t, 3, mailExitCode(&apiclient.MailOutcomeError{
		Code: apiproto.ErrorCodeMailUnhandledCap, Message: "the daemon could not complete this request"}))
	// Wrapped the way remoteMutationError would leave it.
	assert.Equal(t, 2, mailExitCode(fmt.Errorf("af mail: %w", &apiclient.MailOutcomeError{
		Code: apiproto.ErrorCodeMailRefusal, Message: "x"})))
}

// Inside tmux, a pane identity that cannot be classified — a failed tmux
// query, missing TMUX_PANE, an AF_SESSION conflict — must surface as an
// error, not silently become the operator: a broken af pane would otherwise
// stamp `from: human` and consume operator mail (Codex on #8248).
func TestMailSelfSession_TmuxLookupErrorIsRefusal(t *testing.T) {
	t.Setenv("TMUX", "/tmp/tmux-1000/default,1234,0")
	prev := currentTmuxName
	currentTmuxName = func() (string, error) { return "", errors.New("tmux query failed") }
	t.Cleanup(func() { currentTmuxName = prev })

	_, err := mailSelfSession()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot identify the calling pane")
	assert.Equal(t, 2, mailExitCode(err))
}

// Only a SUCCESSFUL lookup of a non-af tmux name falls back to human — a
// terminal in a random tmux session is an ordinary operator shell.
func TestMailSelfSession_NonAfPaneIsHuman(t *testing.T) {
	t.Setenv("TMUX", "/tmp/tmux-1000/default,1234,0")
	prev := currentTmuxName
	currentTmuxName = func() (string, error) { return "scratch-term", nil }
	t.Cleanup(func() { currentTmuxName = prev })

	data, err := mailSelfSession()
	require.NoError(t, err)
	assert.Nil(t, data)
}

// No tmux at all — a plain terminal — is the sessionless operator.
func TestMailSelfSession_NoTmuxIsHuman(t *testing.T) {
	t.Setenv("TMUX", "")
	prev := currentTmuxName
	currentTmuxName = func() (string, error) { return "", errors.New("must not be called") }
	t.Cleanup(func() { currentTmuxName = prev })

	data, err := mailSelfSession()
	require.NoError(t, err)
	assert.Nil(t, data)
}

// `root` is an ordinary session title since the root agent was removed
// (#8250): the send help must name a session title, human, or a group — never
// "root" as a special recipient (#8260). Checked on all three places `af mail
// send --help` and `af mail --help` get their wording from.
func TestMailSendHelp_DoesNotNameRootAsSpecialRecipient(t *testing.T) {
	toFlag := mailSendCmd.Flags().Lookup("to")
	require.NotNil(t, toFlag)
	for _, text := range []struct{ name, help string }{
		{"mail send Short (the `af mail --help` send line)", mailSendCmd.Short},
		{"mail send Long", mailSendCmd.Long},
		{"--to flag usage", toFlag.Usage},
	} {
		assert.NotContainsf(t, text.help, "root", "%s must not name \"root\" as a special recipient", text.name)
		assert.Containsf(t, text.help, "human", "%s must still name human", text.name)
	}
	assert.Contains(t, mailSendCmd.Long, "@idle")
	assert.Contains(t, mailSendCmd.Long, "@program:")
}

// --payload must render its metavar `json` on every verb that takes it:
// pflag takes the FIRST back-quoted word in a flag's usage as the metavar,
// so a `done` in backticks rendered `--payload done` on the finish verbs
// (#8254 play-test F1). The verb names stay out of the usage prose.
func TestMailFinishHelp_PayloadMetavarIsJson(t *testing.T) {
	for name, cmd := range map[string]*cobra.Command{
		"send":    mailSendCmd,
		"done":    mailDoneCmd,
		"failed":  mailFailedCmd,
		"blocked": mailBlockedCmd,
	} {
		usage := cmd.Flags().FlagUsages()
		assert.Containsf(t, usage, "--payload json", "af mail %s --help must show `--payload json`", name)
		assert.NotContainsf(t, usage, "--payload "+name, "the verb name is prose, not the metavar")
	}
}

// committedMailTestError stands in for the committed outcome both transports
// rebuild: MutationCommitted() bool is the marker apiclient.IsMutationCommitted
// reads.
type committedMailTestError struct{ msg string }

func (e committedMailTestError) Error() string           { return e.msg }
func (e committedMailTestError) MutationCommitted() bool { return true }

// `af mail send` on a landed-but-unsynced store reports the stored id with the
// warning — committed, clean exit — instead of failing: the record IS indexed
// and will be delivered, so a hard failure would invite a retry that
// duplicates the accepted message (#8302). The seam answers the way a current
// daemon's gob reply does: response fields set plus the committed marker.
func TestMailSend_DurabilityUnconfirmedReportsStoredWithWarning(t *testing.T) {
	setupRepoForCmd(t)
	// Hermetic caller resolution: no tmux means the human caller, whatever
	// pane the test runs inside.
	t.Setenv("TMUX", "")

	prevRoute := callMailRoute
	t.Cleanup(func() { callMailRoute = prevRoute })
	callMailRoute = func(method string, req, resp any) error {
		require.Equal(t, "SendMail", method)
		r := resp.(*daemon.SendMailResponse)
		r.ID = "01LANDED"
		r.To = "peer"
		r.From = "human"
		r.Recipients = []string{"peer"}
		r.Code = apiproto.ErrorCodeMutationCommitted
		r.Warning = "mail record landed but durability unconfirmed: fsync: injected"
		return committedMailTestError{r.Warning}
	}

	prevTo, prevBody := mailSendToFlag, mailSendBodyFlag
	mailSendToFlag, mailSendBodyFlag = "peer", "hi"
	t.Cleanup(func() { mailSendToFlag, mailSendBodyFlag = prevTo, prevBody })

	out, err := runCmdCaptureStdout(t, mailSendCmd, nil)
	require.NoError(t, err, "a committed send must not exit as a failure — the record is stored")

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	assert.Equal(t, "01LANDED", parsed["id"], "the stored message id must reach the caller")
	assert.Equal(t, "mutation_committed", parsed["code"])
	assert.Contains(t, parsed["warning"], "durability unconfirmed")
}

// mailCommitted leaves a daemon-supplied warning untouched, fills warning and
// code from the error when only the marker arrived (an error envelope carries
// no body), and passes a plain failure through unchanged.
func TestMailCommitted_FillsWarningOnlyWhenEmpty(t *testing.T) {
	var resp daemon.SendMailResponse

	require.NoError(t, mailCommitted(&resp.MutationOutcome, nil))

	resp.Code = apiproto.ErrorCodeMutationCommitted
	resp.Warning = "daemon's own text"
	require.NoError(t, mailCommitted(&resp.MutationOutcome, committedMailTestError{"client-side text"}))
	assert.Equal(t, "daemon's own text", resp.Warning)

	resp = daemon.SendMailResponse{}
	require.NoError(t, mailCommitted(&resp.MutationOutcome, committedMailTestError{"flattened text"}))
	assert.Equal(t, apiproto.ErrorCodeMutationCommitted, resp.Code)
	assert.Equal(t, "flattened text", resp.Warning)

	plain := errors.New("instance not found")
	assert.Equal(t, plain, mailCommitted(&resp.MutationOutcome, plain),
		"a non-committed failure must stay a hard failure")
}
