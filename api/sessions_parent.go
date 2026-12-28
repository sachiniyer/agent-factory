package api

// The session-tree create flags and the read-time `parent` projection
// (#8235 PR 3): --parent overrides the identity-stamped parent, --report-to
// the stamped completion-mail address, and the disk-fallback reads fill the
// resolved title and effective report_to exactly as the daemon snapshot does
// — through the shared session.FillTreeFields, so the two cannot drift on
// what a dead parent or an unstored default shows.

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
)

var (
	createParentFlag   string
	createReportToFlag string
)

// titleFlag is a string flag whose metavar names what it takes. `--parent
// title` in help reads as a session title where `--parent string` read as a
// freeform value — and the literal `none` the flag also takes belongs to the
// usage prose, not the placeholder (#8253 play-test F3).
type titleFlag struct{ target *string }

func (f *titleFlag) String() string { return *f.target }

func (f *titleFlag) Set(v string) error {
	*f.target = v
	return nil
}

func (f *titleFlag) Type() string { return "title" }

// createUsageError marks a refusal raised before the request left this
// process — a bad flag value, an unresolvable calling pane — which exits
// like the daemon's own request refusals rather than like a transport
// failure. Same class as mailUsageError; create maps it to the documented
// exit 2.
type createUsageError struct{ msg string }

func (e *createUsageError) Error() string { return e.msg }

func createUsage(msg string) error { return &createUsageError{msg} }

// createRefusalLeads is every exit-2 refusal text the daemon can return for
// a create — the stable leads daemon/manager_create_dispatch.go stamps,
// flattened over net/rpc to the message text this matches on (the same wire
// contract mailRefusalLeads documents for mail).
var createRefusalLeads = []string{
	daemon.CreateParentCycleLead,
	daemon.CreateParentForeignLead,
	daemon.CreateParentMissLead,
	daemon.CreateCallerMissLead,
	daemon.CreateReportToLead,
}

// createExitCode maps a create failure to its documented exit code (api.md
// "Errors"): 2 for a request refusal — a --parent cycle or cross-project or
// unmatched name, a bad --report-to, a session claim that no longer resolves
// — and 1 for transport and daemon-level failures.
func createExitCode(err error) int {
	return refusalExitCode(err, createRefusalLeads)
}

// refusalExitCode is createExitCode over any verb's refusal leads: 2 for a
// refusal raised locally, carried by the envelope code, or named by one of
// leads in the flattened daemon text; 1 for everything else.
func refusalExitCode(err error, leads []string) int {
	var usage *createUsageError
	if errors.As(err, &usage) {
		return 2
	}
	// A remote refusal's class rides the envelope code — the sandbox scrub
	// may have replaced the message the leads below would match.
	var outcome *apiclient.MailOutcomeError
	if errors.As(err, &outcome) {
		return 2
	}
	msg := err.Error()
	for _, lead := range leads {
		if strings.Contains(msg, lead) {
			return 2
		}
	}
	return 1
}

// createFail is sessions create's error reporter: refusals exit like the
// daemon's own (api.md "Errors": a --parent cycle or cross-project name is
// 2 / 409), everything else returns for cobra's exit 1. The class rides the
// error text — the daemon's stable leads flattened over the socket, or
// createUsageError raised before the request left — so the exit code is the
// same whether the refusal formed locally or inside the daemon.
func createFail(err error) error {
	return refusalFail(err, createRefusalLeads)
}

// refusalFail is createFail over any verb's refusal leads.
func refusalFail(err error, leads []string) error {
	_ = jsonError(err)
	if code := refusalExitCode(err, leads); code != 1 {
		if envelopeOutput {
			log.CloseQuiet()
		} else {
			log.Close()
		}
		os.Exit(code)
	}
	return err
}

// createDispatchFlags turns the tree's create flags into request fields and
// resolves the session claim (#8235 PR 3). --report-to checks its grammar
// here, where a bad flag can still be a plain refusal — the daemon
// re-checks it (plus the recipient's existence in the project) when it
// stamps report_to. The claim is what makes a create inside an af pane hang
// the new session under that session rather than top-level; nothing is
// claimed for a caller outside an af session or against a remote daemon.
func createDispatchFlags() (reportTo, parent, sessionID string, err error) {
	reportTo = strings.TrimSpace(createReportToFlag)
	if reportTo != "" {
		if verr := mail.ValidateRecipient(reportTo); verr != nil {
			return "", "", "", createUsage(fmt.Sprintf("--report-to: %v", verr))
		}
	}
	sessionID, err = createSessionClaim()
	if err != nil {
		return "", "", "", err
	}
	return reportTo, strings.TrimSpace(createParentFlag), sessionID, nil
}

// selfSessionID is the session claim the identity-stamping verbs send (#8235
// PR 3): the calling pane's stable id, or "" when the caller is not inside an
// af session — or the target is remote, where no daemon could resolve a pane
// on this host. The daemon resolves the claim against its own rows exactly
// like a mail sender, so a session-pane create hangs under that session and
// anything else lands top-level.
func selfSessionID(verb, humanAction string) (string, error) {
	if apiclient.IsRemoteTarget() {
		return "", nil
	}
	data, err := selfSessionForCaller(verb, humanAction, createUsage)
	if err != nil {
		return "", err
	}
	if data == nil {
		return "", nil
	}
	return data.ID, nil
}

// createSessionClaim is selfSessionID worded for `sessions create`.
func createSessionClaim() (string, error) {
	return selfSessionID("af sessions create", "create it top-level")
}

// taskSessionClaim is the same claim for `tasks add` — the task's added_by
// record, which a task-spawned session's parent hangs from.
func taskSessionClaim() (string, error) {
	return selfSessionID("af tasks add", "add the task as the operator")
}

// sendPromptSessionClaim is the same claim for `send-prompt --create` — the
// auto-created session's parent is the session whose pane asked for it.
func sendPromptSessionClaim() (string, error) {
	return selfSessionID("af sessions send-prompt", "create it top-level")
}

// fillTreeFields resolves data's tree projections against siblings — the
// same row set the caller's read already loaded (its own repo's instances,
// for the disk-fallback paths). A parent the siblings do not contain reads
// empty, matching the snapshot's answer for a gone parent, and a row that
// never stored report_to gets its effective default — the resolved parent's
// title, else "human" — so pre-field records read like new ones.
func fillTreeFields(data *session.InstanceData, siblings []session.InstanceData) {
	if data == nil {
		return
	}
	rows := []session.InstanceData{*data}
	session.FillTreeFields(rows, session.ParentTitleIndex(siblings))
	*data = rows[0]
}
