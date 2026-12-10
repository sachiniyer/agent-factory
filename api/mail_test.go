package api

// The exit-code contract of `af mail` (api.md "Errors"), pinned against the
// strings the daemon actually puts on the wire: the gob socket flattens every
// handler error to its message text, so mailExitCode keys on the daemon's
// exported refusal leads and the mail package's sentinel texts — drift in
// either is a client-visible break these tests catch.

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/mail"
)

func TestMailExitCode_MapsRefusalsByClass(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		// Exit 3: the 10,000-unhandled cap is a resource condition, not a refusal.
		{"unhandled cap", fmt.Errorf("rpc: %s: 10000 unhandled message(s) held; run af mail list --unhandled", mail.ErrUnhandledCap), 3},

		// Exit 2: every request refusal.
		{"unknown recipient", fmt.Errorf("%s \"ghost\" — no session in this project answers to it", daemon.MailUnknownRecipientLead), 2},
		{"empty group", fmt.Errorf("%s: @idle — no live sessions are idle right now", daemon.MailEmptyGroupLead), 2},
		{"foreign mailbox list", fmt.Errorf("%s: the caller is \"lurker\"", daemon.MailForeignMailboxLead), 2},
		{"cross project", fmt.Errorf("%s: session \"me\" belongs to project abc", daemon.MailCrossProjectLead), 2},
		{"dispatched not wired", fmt.Errorf("%s: it expands from each session's report_to", daemon.MailDispatchedLead), 2},
		{"bad request", fmt.Errorf("%s: --wait can be at most 30m (wait_ms must be between 0 and 1800000)", daemon.MailBadRequestLead), 2},
		{"reserved title", fmt.Errorf("%s: session title %q spells a reserved mail address", daemon.MailReservedTitleLead, "human"), 2},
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

// A 404 carrying a mail refusal body is the refusal — only the bare mux
// catch-all ("unknown route") means the daemon predates mail (#8248 review).
func TestMailRouteError_Handler404SurfacesItsRefusal(t *testing.T) {
	muxMiss := fmt.Sprintf("unknown route %q", "/v1/CheckMail")

	// The catch-all stays a missing route — transport failure, exit 1.
	err := mailRouteError("CheckMail", &apiclient.RouteNotServedError{
		Route: "/v1/CheckMail", Detail: muxMiss})
	assert.True(t, apiclient.IsRouteNotServed(err))
	assert.Equal(t, 1, mailExitCode(err))

	// A handler-refusal 404 surfaces its own text and exit code.
	detail := daemon.MailUnknownProjectLead + ": no registered project or session has repo id zz — run `af projects add <path>`"
	err = mailRouteError("CheckMail", &apiclient.RouteNotServedError{
		Route: "/v1/CheckMail", Detail: detail})
	assert.False(t, apiclient.IsRouteNotServed(err))
	assert.Equal(t, detail, err.Error())
	assert.Equal(t, 2, mailExitCode(err))

	// Anything that is not a 404 passes through untouched.
	sentinel := errors.New("boom")
	assert.Equal(t, sentinel, mailRouteError("CheckMail", sentinel))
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

func TestMailVerbGuard_RefusesRemoteTarget(t *testing.T) {
	t.Setenv("AF_DAEMON_URL", "http://box.example:8443")
	err := mailVerbGuard("af mail check")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "local-only")
	assert.Contains(t, err.Error(), "http://box.example:8443")
	// The remote-target refusal is a request refusal — exit 2, not the
	// transport-failure 1 a plain error would take.
	assert.Equal(t, 2, mailExitCode(err))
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
