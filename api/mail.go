package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
)

// The `af mail` CLI (#8235 PR 2): send/check/list/show against the local
// daemon's mailbox, or — under a remote target — the targeted daemon's
// (#8235 PR 7): a sandbox session's AF_DAEMON_URL/AF_DAEMON_TOKEN reaches
// the callback routes with the same identity guarantees the local socket
// gives. The sender is NEVER a flag — the daemon stamps it from the caller's
// identity (api.md "Sender identity"): a session sends as its own title, a
// terminal outside any af session as `human`, a credential bound to a
// session as that session.
//
// Identity follows the proposal model: the client resolves its own pane to a
// session and claims session_id; the local socket trusts the claim exactly as
// it does for send-prompt and `archive --self` today. The daemon resolves the
// claim and stamps the canonical title — the wire field can only ever narrow
// the caller to a real session it could already act on. A bound credential's
// claim is replaced server-side by the session it is bound to.

var MailCmd = &cobra.Command{
	Use:   "mail",
	Short: "Send and read durable per-project mail between agents",
	Long: "The mailbox is how agents exchange messages without typing into each other's " +
		"panes. Mail is stored durably per project; the daemon stamps the sender from the " +
		"caller's identity — a session sends as its title, a terminal outside any af session " +
		"as \"human\", and a sandbox's callback credential as the session it is bound to.\n\n" +
		"Scope follows the shared project contract: --repo names a project, otherwise the " +
		"current directory's project is used.",
}

// --- identity ----------------------------------------------------------------

// mailIdentity is what the client puts on the wire: a claimed session id, or
// nothing plus a project scope for the `human` caller. The scope is the
// repository identity the daemon keys its mail store by — sent as repo_id
// when the client knows it, as repo_path for the daemon to resolve on its
// own host when the client cannot (a remote target's paths are not this
// machine's).
type mailIdentity struct {
	sessionID string
	repoID    string
	repoPath  string
}

// mailCaller resolves who the invocation acts as. Inside an af session pane
// the caller IS that session — it claims its stable id and the daemon stamps
// its canonical title. Outside one (a terminal, an ordinary tmux pane), the
// caller is `human`, and the project comes from --repo or the cwd. An af
// pane whose row fails to resolve is an error, never a silent demotion to
// human — a mail stamped "human" when the caller was really a session
// misattributes the sender.
func mailCaller() (mailIdentity, error) {
	if apiclient.IsRemoteTarget() {
		return mailRemoteCaller()
	}
	data, err := mailSelfSession()
	if err != nil {
		return mailIdentity{}, err
	}
	if repoFlag != "" {
		repo, err := repoFromFlag()
		if err != nil {
			return mailIdentity{}, err
		}
		// A session caller MAY pass --repo; the daemon verifies the claimed
		// session belongs to that project and refuses a cross-project reach.
		return mailIdentity{sessionID: mailSessionID(data), repoID: repo.ID}, nil
	}
	if data != nil {
		return mailIdentity{sessionID: data.ID}, nil
	}
	repo, err := optionalCurrentRepo()
	if err != nil {
		return mailIdentity{}, err
	}
	if repo == nil {
		return mailIdentity{}, mailUsage("--repo is required: the current directory is not a git repository — pass --repo <path> to target a project")
	}
	return mailIdentity{repoID: repo.ID}, nil
}

// mailSelfSession resolves the calling pane to a session row, or nil when the
// caller is not inside an af session. Mirrors proposalSessionFromFlagOrSelf's
// self path with one difference: a non-af tmux pane is an ordinary terminal —
// it acts as human rather than failing. Only a SUCCESSFUL lookup of a non-af
// name earns that fallback: a caller inside tmux whose identity cannot be
// classified (missing TMUX_PANE, a failed tmux query, an AF_SESSION conflict)
// might be a broken af pane, and an af pane must never silently become the
// operator (Codex on #8248).
func mailSelfSession() (*session.InstanceData, error) {
	return selfSessionForCaller("af mail", "act as human", mailUsage)
}

// mailSessionID is the stable id a session claims; an af pane without one was
// created by an af too old to carry it and cannot act as itself.
func mailSessionID(data *session.InstanceData) string {
	if data == nil {
		return ""
	}
	return data.ID
}

// mailRemoteCaller resolves the caller against a remote target. A credential
// bound to a session — the AF_DAEMON_URL/AF_DAEMON_TOKEN pair af injects into
// a sandbox — IS the caller: the claim only has to agree, since the daemon
// binds the session again server-side. An unbound credential is the operator
// acting as `human`, the same sessionless identity the local socket's peer
// gets — but its project must be named for the TARGET daemon to resolve,
// because this machine's cwd and registry mean nothing there.
func mailRemoteCaller() (mailIdentity, error) {
	row, ok, err := pollCredentialBoundCaller()
	if err != nil {
		return mailIdentity{}, err
	}
	if ok {
		return mailIdentity{sessionID: row.ID}, nil
	}
	if repoFlag == "" {
		return mailIdentity{}, mailUsage(fmt.Sprintf(
			"--repo is required against the daemon at %s: this machine's current directory names no project on that host",
			apiclient.RemoteTargetURL()))
	}
	repoID, repoPath, err := mailRemoteRepoScope(repoFlag)
	if err != nil {
		return mailIdentity{}, err
	}
	return mailIdentity{repoID: repoID, repoPath: repoPath}, nil
}

// mailRemoteRepoScope resolves --repo for a remote target into the identity
// the mail wire scopes by: the REPOSITORY id the daemon keys its mail store
// and session registry by — not the prj_… registry id
// resolveRemoteProjectSelector answers for the project-admin routes. A prj_
// selector looks the project up in the target's own registry and takes its
// durable recorded RepoID (mailProjectRepoScope); a path selector goes on
// the wire verbatim as repo_path — this machine's filesystem cannot resolve
// it, so the daemon resolves it on its own host, exactly as the request
// contract intends.
func mailRemoteRepoScope(selector string) (repoID, repoPath string, err error) {
	if config.ValidateProjectID(selector) != nil {
		p, err := remoteProjectPath(selector)
		if err != nil {
			return "", "", err
		}
		return "", p, nil
	}
	projects, err := routedListProjects()
	if err != nil {
		return "", "", err
	}
	return mailProjectRepoScope(selector, projects)
}

// mailProjectRepoScope picks the mail wire scope of a registered project in
// the target daemon's registry: its durable RepoID when one is written down
// (#3530), else its recorded root sent as repo_path for the daemon to
// resolve. A prj_ id the registry does not carry is a usage refusal.
func mailProjectRepoScope(selector string, projects []config.Project) (string, string, error) {
	for _, p := range projects {
		if p.ID == selector {
			if p.RepoID != "" {
				return p.RepoID, "", nil
			}
			return "", p.Root, nil
		}
	}
	return "", "", mailUsage(fmt.Sprintf(
		"%s is not a project registered on the daemon at %s; run `af projects list` to see its projects",
		selector, apiclient.RemoteTargetURL()))
}

// --- routing & exit codes -------------------------------------------------------

// callMailRoute reaches the local daemon's mailbox, starting the daemon when
// needed — or the targeted daemon's under a remote target (#8235 PR 7):
// there is no remote gob control socket, so every mail verb then rides the
// HTTP listener a sandbox credential is admitted to.
//
// CheckMail alone rides the HTTP socket rather than the control socket: it is
// the one verb whose handler mutates the store — marking handled — AFTER a
// wait that can run for minutes, and net/rpc cannot cancel an in-flight call
// when the caller's connection dies. An interrupted `check --wait` over gob
// would keep waiting, wake on the next send, and mark mail handled that
// nobody read; the HTTP route ties the handler's context to the connection,
// so a disconnect aborts the wait before the marks (Codex on #8248).
var callMailRoute = func(method string, req, resp any) error {
	if apiclient.IsRemoteTarget() {
		return remoteMailCall(method, req, resp)
	}
	if !mailRouteWaits(method, req) {
		return daemon.CallMail(method, req, resp)
	}
	if err := daemon.EnsureDaemon(); err != nil {
		return err
	}
	client, err := apiclient.New()
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()

	// EnsureDaemon returns when the CONTROL socket answers ping; the HTTP
	// listener binds and the session restore complete after that, so against
	// a cold daemon this call can land in the startup window (Codex on
	// #8248). Retry exactly the two provably-safe failures — a request that
	// never left the process (TransportError.NotSent, e.g. an unbound
	// socket) and the daemon's own lifecycle admission refusal, which is
	// answered before the handler runs — inside one bounded window. An
	// uncertain outcome, like a long poll cut mid-wait, is never replayed:
	// its marks may have landed.
	deadline := time.Now().Add(mailCheckAdmissionWait)
	for {
		err = client.CallMail(method, req, resp)
		if err == nil ||
			(!daemon.IsDaemonAdmissionRetryable(err) && !apiclient.IsTransportErrorNotSent(err)) ||
			!time.Now().Before(deadline) {
			return err
		}
		time.Sleep(mailCheckAdmissionPoll)
	}
}

// mailRouteWaits reports whether a call can hold its handler for minutes —
// CheckMail always may, and a GetQuestion with a wait (`af ask wait`) does —
// so it must ride the HTTP socket, whose handler context dies with the
// connection, rather than the uncancellable gob one.
func mailRouteWaits(method string, req any) bool {
	if method == "CheckMail" {
		return true
	}
	r, ok := req.(daemon.GetQuestionRequest)
	return ok && r.WaitMs > 0
}

// mailCheckAdmissionWait bounds how long a cold-starting daemon gets to
// finish binding its HTTP listener and restoring sessions before `af mail
// check` reports the refusal; mailCheckAdmissionPoll is the retry cadence.
const (
	mailCheckAdmissionWait = 15 * time.Second
	mailCheckAdmissionPoll = 250 * time.Millisecond
)

// remoteMailCall drives one mail verb against the targeted daemon. Every
// other routed verb's rules hold (api/sessionsremote.go): never spawn or
// dial a local daemon, and name an uncertain mutation outcome rather than
// re-send. A check --wait can run its full wait_ms on the daemon, so the
// request deadline gets the wait as its floor plus slack for the reply to
// come back.
func remoteMailCall(method string, req, resp any) error {
	c, err := remoteSessionClient()
	if err != nil {
		return err
	}
	defer c.CloseIdleConnections()
	var floor time.Duration
	switch r := req.(type) {
	case daemon.CheckMailRequest:
		floor = time.Duration(r.WaitMs)*time.Millisecond + mailRemoteWaitSlack
	case daemon.GetQuestionRequest:
		floor = time.Duration(r.WaitMs)*time.Millisecond + mailRemoteWaitSlack
	}
	err = c.CallMailWait(floor, method, req, resp)
	return remoteMutationError("af mail", err)
}

// mailRemoteWaitSlack gives a remote `check --wait` response room to come
// back after the daemon's own wait deadline fires.
const mailRemoteWaitSlack = 15 * time.Second

// mailListOrEmpty normalizes a response's list field to non-nil so every
// mail verb prints `[]` for "nothing to show", never `null`. Gob decoding
// loses the empty-vs-nil distinction the store kept, and JSON output is the
// contract — a script checking `.messages == []` must not trip on `null`.
func mailListOrEmpty[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

// mailMessagesOrEmpty is mailListOrEmpty for a message list plus each
// message's own recipients — a stored message always has recipients, so the
// inner normalize only guarantees the `[]` shape, never invents data.
func mailMessagesOrEmpty(msgs []mail.Message) []mail.Message {
	msgs = mailListOrEmpty(msgs)
	for i := range msgs {
		msgs[i].Recipients = mailListOrEmpty(msgs[i].Recipients)
	}
	return msgs
}

// mailUsage marks a refusal raised before the request ever left this process
// — a bad flag value, an unresolvable project — which exits like the daemon's
// own request refusals rather than like a transport failure.
type mailUsageError struct{ msg string }

func (e *mailUsageError) Error() string { return e.msg }

func mailUsage(msg string) error { return &mailUsageError{msg} }

// mailExitCode maps a failure to its documented exit code (api.md "Errors"):
// 3 a full mailbox (the 10,000-unhandled cap per recipient), 2 request refusals (unknown recipient, empty
// group, over-limit or malformed input, foreign mailbox), 1 transport and
// daemon-level failures (the daemon-unreachable guidance is a 1).
//
// The gob socket flattens every handler error to its message text, so the
// daemon's stable refusal leads (daemon/mail.go) and the mail package's
// sentinel texts are the wire contract this matches on.
func mailExitCode(err error) int {
	var usage *mailUsageError
	if errors.As(err, &usage) {
		return 2
	}
	// A remote refusal's class rides the envelope code — the sandbox scrub
	// may have replaced the message the leads below would match.
	var outcome *apiclient.MailOutcomeError
	if errors.As(err, &outcome) {
		if outcome.Code == apiproto.ErrorCodeMailUnhandledCap {
			return 3
		}
		return 2
	}
	msg := err.Error()
	if strings.Contains(msg, mail.ErrUnhandledCap.Error()) {
		return 3
	}
	for _, lead := range mailRefusalLeads {
		if strings.Contains(msg, lead) {
			return 2
		}
	}
	return 1
}

// mailRefusalLeads is every exit-2 refusal text. The daemon's exported leads
// cover the policy refusals; the mail package's sentinel texts cover the
// store's own refusals, wrapped or not.
var mailRefusalLeads = []string{
	daemon.MailUnknownRecipientLead,
	daemon.MailStartingRecipientLead,
	daemon.MailEmptyGroupLead,
	daemon.MailBadRequestLead,
	daemon.MailForeignMailboxLead,
	daemon.MailCrossProjectLead,
	daemon.MailDispatchedLead,
	daemon.MailReservedTitleLead,
	daemon.MailUnknownProjectLead,
	daemon.MailNoReportToLead,
	"the calling session",
	"unknown mail type",
	mail.ErrBodyTooLarge.Error(),
	mail.ErrPayloadTooLarge.Error(),
	mail.ErrPayloadNotObject.Error(),
	mail.ErrSubjectNotSingleLine.Error(),
	mail.ErrInvalidAddress.Error(),
	mail.ErrNotFound.Error(),
	mail.ErrNotRecipient.Error(),
	mail.ErrUnknownType.Error(),
	// af ask (#8448).
	daemon.AskNoSuchQuestionLead,
	daemon.AskOwnQuestionLead,
	daemon.AskBadAddresseeLead,
	mail.ErrInvalidQuestion.Error(),
	mail.ErrInvalidAnswer.Error(),
	mail.ErrNotQuestion.Error(),
	mail.ErrAlreadyAnswered.Error(),
}

// mailCommitted reports a committed send/finish as success-with-warning: the
// daemon answered the stored message (id and all) plus the committed-outcome
// marker — durability unconfirmed — which both transports rebuild as an
// error carrying apiproto's marker. Reporting the response with its warning
// filled (never the bare error) is what stops a retry from duplicating the
// accepted record (#8302) — the same classification `af sessions kill` gives
// a committed teardown. When only the marker arrived — an error envelope
// carries no body — the warning takes the error's own text.
func mailCommitted(outcome *daemon.MutationOutcome, err error) error {
	if err != nil && apiclient.IsMutationCommitted(err) {
		if outcome.Code == "" {
			outcome.Code = apiproto.ErrorCodeMutationCommitted
		}
		if outcome.Warning == "" {
			outcome.Warning = err.Error()
		}
		return nil
	}
	return err
}

// runMail is the proposal-model wrapper: initialize logging, run the verb,
// print JSON out or the JSON error. Non-1 exits follow the af doctor pattern:
// silence cobra, close the log mode-aware, then os.Exit — an os.Exit skips
// defers, and a skipped log.Close would drop the "wrote logs to" hint.
func runMail(fn func() (any, error)) error {
	log.Initialize(false)
	defer log.Close()
	// fail reports the error and exits by its class: a refusal is a 2, the
	// cap a 3, a transport fault the default 1.
	fail := func(err error) error {
		_ = jsonError(err)
		if code := mailExitCode(err); code != 1 {
			if envelopeOutput {
				log.CloseQuiet()
			} else {
				log.Close()
			}
			os.Exit(code)
		}
		return err
	}
	out, err := fn()
	if err != nil {
		return fail(err)
	}
	return jsonOut(out)
}

// --- flag state -----------------------------------------------------------------

var (
	mailSendToFlag       string
	mailSendTypeFlag     string
	mailSendSubjectFlag  string
	mailSendBodyFlag     string
	mailSendBodyFileFlag string
	mailSendPayloadFlag  string
	mailSendReplyToFlag  string
	mailSendNoWakeFlag   bool

	mailCheckTypesFlag []string
	mailCheckFromFlag  string
	mailCheckPeekFlag  bool
	mailCheckWaitFlag  time.Duration
	mailCheckLimitFlag int

	mailListToFlag        string
	mailListFromFlag      string
	mailListUnhandledFlag bool
	mailListSinceFlag     time.Duration
	mailListLimitFlag     int

	mailFinishSummaryFlag     string
	mailFinishSummaryFileFlag string
	mailFinishPayloadFlag     string
)

// --- send ---------------------------------------------------------------------

var mailSendCmd = &cobra.Command{
	Use:   "send --to <addr> [--body <text> | --body-file <path>]",
	Short: "Store a mail message to a session, human or a group",
	Long: "Store a mail message into the project's mailbox; \"stored\" is the whole delivery " +
		"receipt — there is no delivered or read state to wait on.\n\n" +
		"--to is a session title, human, or a group: @idle, @program:<name>. A message " +
		"body comes from --body or --body-file <path>; --body-file - reads stdin. The daemon " +
		"stamps the sender from the caller's identity; there is no --from.\n\n" +
		"A direct message to one session wakes it once it is idle: af types one line " +
		"telling it to run af mail check, after the mail has been quiet for a minute and at " +
		"most once every 10 minutes per recipient (done, failed and blocked skip the 10-minute " +
		"limit). Group sends, --type status and mail to yourself never wake anyone, nor does " +
		"mail over an hour old or a recipient with more than 50 unhandled messages. " +
		"--no-wake leaves this message out.",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runMail(func() (any, error) {
			msgType := mailSendTypeFlag
			if msgType == "" {
				msgType = string(mail.TypeMessage)
			}
			if msgType != string(mail.TypeMessage) && msgType != string(mail.TypeStatus) {
				return nil, mailUsage(fmt.Sprintf(
					"--type %q must be %q or %q — the completion and question types are sent by dedicated verbs in a later milestone",
					msgType, mail.TypeMessage, mail.TypeStatus))
			}
			var body string
			switch {
			case mailSendBodyFlag != "":
				body = mailSendBodyFlag
			case mailSendBodyFileFlag != "":
				var raw []byte
				var err error
				if mailSendBodyFileFlag == "-" {
					raw, err = io.ReadAll(cmd.InOrStdin())
				} else {
					raw, err = os.ReadFile(mailSendBodyFileFlag)
				}
				if err != nil {
					return nil, mailUsage(fmt.Sprintf("cannot read the message body from %s: %v", mailSendBodyFileFlag, err))
				}
				body = string(raw)
			}
			if body == "" && mailSendSubjectFlag == "" {
				return nil, mailUsage("the message is empty — pass --body, --body-file, or at least --subject")
			}
			var payload json.RawMessage
			if mailSendPayloadFlag != "" {
				var obj map[string]any
				if err := json.Unmarshal([]byte(mailSendPayloadFlag), &obj); err != nil {
					return nil, mailUsage(fmt.Sprintf("--payload is not a JSON object: %v", err))
				}
				payload = json.RawMessage(mailSendPayloadFlag)
			}
			caller, err := mailCaller()
			if err != nil {
				return nil, err
			}
			var resp daemon.SendMailResponse
			err = callMailRoute("SendMail", daemon.SendMailRequest{
				SessionID: caller.sessionID,
				RepoID:    caller.repoID,
				RepoPath:  caller.repoPath,
				To:        mailSendToFlag,
				Type:      msgType,
				Subject:   mailSendSubjectFlag,
				Body:      body,
				ReplyTo:   mailSendReplyToFlag,
				Payload:   payload,
				NoWake:    mailSendNoWakeFlag,
			}, &resp)
			resp.Recipients = mailListOrEmpty(resp.Recipients)
			return resp, mailCommitted(&resp.MutationOutcome, err)
		})
	},
}

// --- check --------------------------------------------------------------------

var mailCheckCmd = &cobra.Command{
	Use:   "check",
	Short: "Read this address's unhandled mail and mark it handled",
	Long: "Return the caller's unhandled mail, oldest first, and mark each message handled. " +
		"Inside an af session the caller is that session; outside one it is \"human\". " +
		"--peek reads without marking. --wait holds the request until mail arrives or the " +
		"duration ends, and returns [] on timeout — coordinators use it in place of polling.",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runMail(func() (any, error) {
			if mailCheckWaitFlag < 0 {
				return nil, mailUsage("--wait cannot be negative — pass a duration like 30s or 5m")
			}
			if mailCheckLimitFlag < 0 {
				return nil, mailUsage("--limit cannot be negative")
			}
			caller, err := mailCaller()
			if err != nil {
				return nil, err
			}
			var resp daemon.CheckMailResponse
			if err := callMailRoute("CheckMail", daemon.CheckMailRequest{
				SessionID: caller.sessionID,
				RepoID:    caller.repoID,
				RepoPath:  caller.repoPath,
				Peek:      mailCheckPeekFlag,
				WaitMs:    mailCheckWaitFlag.Milliseconds(),
				Types:     mailCheckTypesFlag,
				From:      mailCheckFromFlag,
				Limit:     mailCheckLimitFlag,
			}, &resp); err != nil {
				return nil, err
			}
			return mailMessagesOrEmpty(resp.Messages), nil
		})
	},
}

// --- list ---------------------------------------------------------------------

var mailListCmd = &cobra.Command{
	Use:   "list",
	Short: "List this address's mail without marking it handled",
	Long: "List the caller's own mail, oldest first, without marking anything handled — the " +
		"read-only side for humans and debugging. Filters: --from, --unhandled, --since, " +
		"--limit. --to names an address; it must be the caller's own — a caller reads only " +
		"mail addressed to it.",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runMail(func() (any, error) {
			if mailListLimitFlag < 0 {
				return nil, mailUsage("--limit cannot be negative")
			}
			if mailListSinceFlag < 0 {
				return nil, mailUsage("--since cannot be negative — pass a duration like 1h or 30m")
			}
			since := ""
			if mailListSinceFlag > 0 {
				since = mailListSinceFlag.String()
			}
			caller, err := mailCaller()
			if err != nil {
				return nil, err
			}
			var resp daemon.ListMailResponse
			if err := callMailRoute("ListMail", daemon.ListMailRequest{
				SessionID: caller.sessionID,
				RepoID:    caller.repoID,
				RepoPath:  caller.repoPath,
				To:        mailListToFlag,
				From:      mailListFromFlag,
				Unhandled: mailListUnhandledFlag,
				Since:     since,
				Limit:     mailListLimitFlag,
			}, &resp); err != nil {
				return nil, err
			}
			return mailMessagesOrEmpty(resp.Messages), nil
		})
	},
}

// --- done / failed / blocked -----------------------------------------------------

// mailFinishCmd builds one completion-contract verb (#8235 PR 4): it sends
// `done`, `failed`, or `blocked` to the calling session's effective
// report_to, closing its current dispatch. There is no --to — the report
// goes where the session's dispatch record points, which is the whole
// contract: a session cannot choose who its completion reaches.
func mailFinishCmd(kind mail.Type) *cobra.Command {
	return &cobra.Command{
		Use:   string(kind) + " [--summary <text> | --summary-file <path>] [--payload <json>]",
		Short: "Report this session as " + string(kind) + " to its dispatcher",
		Long: fmt.Sprintf("Close this session's current dispatch and send %q to its report_to — "+
			"the address its dispatcher's notices and your report both reach.\n\n"+
			"--summary (or --summary-file <path>; - reads stdin) is the report text. --payload carries "+
			"a machine-readable JSON object (max 8 KiB). For a code lane's `done` the payload "+
			"convention is {\"pr\": <n>, \"head\": \"<sha>\", \"report\": \"<path>\"} — documented, "+
			"not enforced.\n\n"+
			"Run inside an af session (or as one a sandbox callback credential is bound to); outside one there is no report_to and the verb is refused "+
			"(use `af mail send --to <addr>` to mail an address directly).", kind),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runMail(func() (any, error) {
				var summary string
				switch {
				case mailFinishSummaryFlag != "":
					summary = mailFinishSummaryFlag
				case mailFinishSummaryFileFlag != "":
					var raw []byte
					var err error
					if mailFinishSummaryFileFlag == "-" {
						raw, err = io.ReadAll(cmd.InOrStdin())
					} else {
						raw, err = os.ReadFile(mailFinishSummaryFileFlag)
					}
					if err != nil {
						return nil, mailUsage(fmt.Sprintf("cannot read the summary from %s: %v", mailFinishSummaryFileFlag, err))
					}
					summary = string(raw)
				}
				payload, err := mailFinishPayload(mailFinishPayloadFlag)
				if err != nil {
					return nil, err
				}
				caller, err := mailCaller()
				if err != nil {
					return nil, err
				}
				var resp daemon.FinishDispatchResponse
				err = callMailRoute("FinishDispatch", daemon.FinishDispatchRequest{
					SessionID: caller.sessionID,
					RepoID:    caller.repoID,
					RepoPath:  caller.repoPath,
					Type:      string(kind),
					Summary:   summary,
					Payload:   payload,
				}, &resp)
				resp.Recipients = mailListOrEmpty(resp.Recipients)
				return resp, mailCommitted(&resp.MutationOutcome, err)
			})
		},
	}
}

var (
	mailDoneCmd    = mailFinishCmd(mail.TypeDone)
	mailFailedCmd  = mailFinishCmd(mail.TypeFailed)
	mailBlockedCmd = mailFinishCmd(mail.TypeBlocked)
)

// mailFinishPayload validates the --payload flag: empty stays empty, and
// anything present must decode as a JSON object — the store enforces the
// same shape, so catching it here fails before the call rather than after.
func mailFinishPayload(flag string) (json.RawMessage, error) {
	if flag == "" {
		return nil, nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(flag), &obj); err != nil || obj == nil {
		if err == nil {
			err = fmt.Errorf("got a non-object value")
		}
		return nil, mailUsage(fmt.Sprintf("--payload is not a JSON object: %v", err))
	}
	return json.RawMessage(flag), nil
}

// --- show ---------------------------------------------------------------------

var mailShowCmd = &cobra.Command{
	Use:   "show <id>",
	Short: "Print one mail message by id",
	Long: "Print one stored message. The caller must have sent it or be among its " +
		"recipients — anything else is a named refusal, not an empty answer.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runMail(func() (any, error) {
			caller, err := mailCaller()
			if err != nil {
				return nil, err
			}
			var resp daemon.GetMailResponse
			if err := callMailRoute("GetMail", daemon.GetMailRequest{
				SessionID: caller.sessionID,
				RepoID:    caller.repoID,
				RepoPath:  caller.repoPath,
				ID:        args[0],
			}, &resp); err != nil {
				return nil, err
			}
			resp.Recipients = mailListOrEmpty(resp.Recipients)
			return resp, nil
		})
	},
}

func init() {
	const repoFlagUsage = "Path to the project's git repository (default: the current directory's project)"
	MailCmd.PersistentFlags().StringVar(&repoFlag, "repo", "", repoFlagUsage)
	MailCmd.PersistentFlags().BoolVar(&envelopeOutput, "json", false, "Wrap output in the {data,error} JSON envelope (default: bare payload)")

	mailSendCmd.Flags().StringVar(&mailSendToFlag, "to", "", "Recipient: a session title, human, or a group (@idle, @program:<name>) (required)")
	_ = mailSendCmd.MarkFlagRequired("to")
	mailSendCmd.Flags().StringVar(&mailSendTypeFlag, "type", "", `Message type: "message" (default) or "status"`)
	mailSendCmd.Flags().StringVar(&mailSendSubjectFlag, "subject", "", "Subject line (single line)")
	mailSendCmd.Flags().StringVar(&mailSendBodyFlag, "body", "", "Message body text")
	mailSendCmd.Flags().StringVar(&mailSendBodyFileFlag, "body-file", "", "Read the message body from a file; - reads stdin")
	mailSendCmd.Flags().StringVar(&mailSendPayloadFlag, "payload", "", "Machine-readable `json` object (max 8 KiB)")
	mailSendCmd.Flags().StringVar(&mailSendReplyToFlag, "reply-to", "", "Message id this answers")
	mailSendCmd.Flags().BoolVar(&mailSendNoWakeFlag, "no-wake", false, "Do not wake the recipient for this message; it waits for the next af mail check")
	mailSendCmd.MarkFlagsMutuallyExclusive("body", "body-file")

	mailCheckCmd.Flags().StringSliceVar(&mailCheckTypesFlag, "type", nil, "Only these message types, comma-separated")
	mailCheckCmd.Flags().StringVar(&mailCheckFromFlag, "from", "", "Only mail sent by this address")
	mailCheckCmd.Flags().BoolVar(&mailCheckPeekFlag, "peek", false, "Read without marking the messages handled")
	mailCheckCmd.Flags().DurationVar(&mailCheckWaitFlag, "wait", 0, "Hold the request until mail arrives or this duration ends (returns [] on timeout)")
	mailCheckCmd.Flags().IntVar(&mailCheckLimitFlag, "limit", 0, "Return at most this many messages (default: all matching)")

	mailListCmd.Flags().StringVar(&mailListToFlag, "to", "", "Address whose mail to list; must be the caller's own")
	mailListCmd.Flags().StringVar(&mailListFromFlag, "from", "", "Only mail sent by this address")
	mailListCmd.Flags().BoolVar(&mailListUnhandledFlag, "unhandled", false, "Only mail the recipient has not handled")
	mailListCmd.Flags().DurationVar(&mailListSinceFlag, "since", 0, "Only mail created within this window (for example 1h or 30m)")
	mailListCmd.Flags().IntVar(&mailListLimitFlag, "limit", 0, "Return at most this many messages (default: all matching)")

	for _, cmd := range []*cobra.Command{mailDoneCmd, mailFailedCmd, mailBlockedCmd} {
		cmd.Flags().StringVar(&mailFinishSummaryFlag, "summary", "", "Report text sent with the finish")
		cmd.Flags().StringVar(&mailFinishSummaryFileFlag, "summary-file", "", "Read the report text from a file; - reads stdin")
		cmd.Flags().StringVar(&mailFinishPayloadFlag, "payload", "", "Machine-readable `json` object (max 8 KiB); the done convention for code lanes is {\"pr\":<n>,\"head\":\"<sha>\",\"report\":\"<path>\"}")
		cmd.MarkFlagsMutuallyExclusive("summary", "summary-file")
	}

	MailCmd.AddCommand(mailSendCmd, mailCheckCmd, mailListCmd, mailShowCmd, mailDoneCmd, mailFailedCmd, mailBlockedCmd)
}
