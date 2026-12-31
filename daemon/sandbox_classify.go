package daemon

import (
	"reflect"
	"strings"

	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/proposal"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// Every string a sandbox can read back is CLASSIFIED, once, here (#5571 W3.5).
//
// The response boundary treats three kinds of string differently, and each earlier
// attempt that classified by guess drifted (a `program` field slipped past a key
// list; an `archived_path` that is sometimes a host path and sometimes a branch
// derived from the caller's title could not carry one class):
//
//   - classCaller: a sandbox supplied it (a title, a prompt, a tab name, a branch
//     derived from a title). It comes back VERBATIM, never scrubbed — scrubbing it
//     would make the response depend on whether the caller's own text is in the
//     host's layout, an existence oracle across projects.
//   - classDaemon: reserved for CLOSED-VOCABULARY values the daemon chooses from a
//     fixed set: ids, enums, statuses. Each entry names its vocabulary. A closed
//     vocabulary cannot embed a path, a message or caller text, so there is nothing
//     for the scrub to do to it.
//   - classWithheld: every FREE-FORM daemon string (a path, a message, a tmux name,
//     a name derived from caller text) and anything that can embed caller text. It
//     is omitted from sandbox responses; the typed projection removes it.
//   - classCredential: the one value a route exists to hand its OWN session — the
//     push credential (#5571 W7.8). It comes back verbatim: scrubbing a token for
//     layout strings could only corrupt it, and nothing in it describes the host.
//     A test confines this class to GitCredentialResponse.
//
// Classification follows the value's ORIGIN, not its container: a value a sandbox
// can write is caller text wherever it is read back. A daemon-composed string that
// can embed caller text is withheld or built only from daemon facts, never
// classDaemon.
//
// The scrub (sandbox_scrub.go) is a pure BACKSTOP behind this: with every
// free-form daemon string omitted, it should find nothing in a success body, and
// the differential and store-then-read tests assert exactly that.
//
// The table is keyed by the Go TYPE that owns the field and the field's JSON name,
// and the boundary walks each response by the route's response type. Two tests make
// an unclassified field impossible to miss: every string-kind field reachable from
// an admitted route's response type must have an entry (the projected
// InstanceData and Task are measured by what their projection lets through), and
// no entry may name a field that no longer exists. A string with no entry is
// scrubbed at runtime, but the test fails first.

type stringClass int8

const (
	classDaemon stringClass = iota + 1
	classCaller
	classWithheld
	classCredential
)

// fieldSpec is one classified field. vocab is required for classDaemon: the closed
// vocabulary it draws from.
type fieldSpec struct {
	class stringClass
	vocab string
}

var (
	callerText = fieldSpec{class: classCaller}
	withheld   = fieldSpec{class: classWithheld}
)

func closedVocab(vocab string) fieldSpec { return fieldSpec{class: classDaemon, vocab: vocab} }

// sandboxStringClasses classifies the string fields a sandbox response can carry.
var sandboxStringClasses = map[reflect.Type]map[string]fieldSpec{
	// The projected session row (sandboxSafeInstanceData). Program is not here: it
	// is omitted by the projection.
	reflect.TypeFor[session.InstanceData](): {
		"id": closedVocab("session id"), "task_id": closedVocab("task id"),
		"title": callerText, "branch": callerText,
		"lifecycle_action": closedVocab("lifecycle action enum"), "current_agent": closedVocab("supported agent names"),
		"backend_type": closedVocab("backend enum"), "idle_reason": closedVocab("idle reason enum"),
		"last_prompt_delivery_status": closedVocab("delivery status enum"),
		// Host is the listed-host name the sandbox itself supplied via --host, so it
		// is caller text that comes back verbatim in the CREATE response
		// (projectSandboxCreateResponse preserves it; the shared snapshot projection
		// withholds it, so a sibling session's operator-chosen host never leaks).
		// The create's post-create guard (api/sessions.go) audits it against the
		// pick. caller, not classDaemon, so the backstop scrub does not treat a
		// guessed host as a layout existence oracle.
		"host": callerText,
	},
	// The create response's note about the host user's default_backend: the
	// sandbox did not set that key and cannot change it (projectSandboxCreateResponse).
	reflect.TypeFor[CreateSessionResponse](): {"backend_note": withheld},
	// The projected task (sandboxSafeTask), now the parity projection: it keeps
	// every field a local agent's `af tasks` view carries, withholding the
	// daemon's path/repo identity, internal provenance, and the audit trail;
	// last_run_status is projected to its closed head (sandboxRunStatusHead).
	reflect.TypeFor[task.Task](): {
		"id": closedVocab("task id"), "name": callerText, "prompt": callerText, "cron_expr": callerText,
		"target_session": callerText, "last_run_status": closedVocab("run status heads"),
		"watch_cmd": callerText, "on_complete": closedVocab("on_complete enum"),
		"deliver": closedVocab("deliver enum"),
		// Host is the listed-host name the caller may pick with --host — caller
		// text it sends back, like a session row's host.
		"host": callerText, "program": closedVocab("supported agent names"),
		"last_run_target": callerText, "last_run_id": closedVocab("session id"),
		// The last failed run's status is projected to its head like
		// last_run_status (#8342).
		"last_failed_run_status": closedVocab("run status heads"), "added_by": closedVocab("session id"),
		"unschedulable_reason": closedVocab("unschedulable reason enum"),
		"arming":               closedVocab("arming enum"),
		// Withheld by the projection but still reachable from the type: the
		// daemon's absolute path, the bound repo identity, and internal
		// provenance. The audit trail is withheld too, but it is a slice, not a
		// string field — nothing to classify.
		"project_path": withheld, "repo_id": withheld, "sandbox_owner": withheld,
	},
	reflect.TypeFor[SnapshotResponse](): {"boot_id": closedVocab("daemon boot id"), "caller": closedVocab("session id")},
	// The paging cursor is never returned to a sandbox (HandleSnapshot withholds
	// next_before); the type walk still reaches it, so it is declared withheld.
	reflect.TypeFor[SnapshotCursor]():                {"id": withheld},
	reflect.TypeFor[DeliveryAlarm]():                 {"task_id": withheld, "task_name": withheld, "target_session": withheld, "last_error": withheld},
	reflect.TypeFor[SkippedRepo]():                   {"repo_id": withheld, "reason": withheld},
	reflect.TypeFor[MutationOutcome]():               {"code": closedVocab("outcome code enum"), "warning": withheld},
	reflect.TypeFor[ArchiveSessionResponse]():        {"archived_path": withheld, "warning": withheld},
	reflect.TypeFor[session.ArchivedWorkspaceData](): {"branch": callerText, "dir": withheld, "host": withheld},
	reflect.TypeFor[CreateTabResponse]():             {"id": closedVocab("tab id"), "name": callerText, "tmux_name": withheld},
	reflect.TypeFor[CloseTabResponse]():              {"name": callerText},
	reflect.TypeFor[RenameTabResponse]():             {"name": callerText},
	reflect.TypeFor[ReorderTabResponse]():            {"name": callerText},
	reflect.TypeFor[SendPromptResponse]():            {"status": closedVocab("delivery status enum")},
	// The refusal clause is daemon-composed text, not a closed vocabulary — it
	// could embed a detail a sandbox must not read. Withheld like warning above.
	reflect.TypeFor[SetConversationResponse]():  {"reason": withheld},
	reflect.TypeFor[session.ClaudeHookResult](): {"reason": withheld},
	// SetAttention answers with the one session the owner id resolved to: its id and
	// its title, which the sandbox itself supplied. The reason a caller sets is never
	// echoed. A projected sibling row drops attention entirely.
	reflect.TypeFor[SetAttentionResponse](): {"id": closedVocab("session id"), "title": callerText},
	// The caller's OWN row carries its own attention request (sandboxSafeAttention,
	// for the keyed clear). The reason is the agent's own words, an `af ask`
	// question put to it, or a dialog-hold notice composed from a closed kind and a
	// size — caller text or daemon text with no layout in it, so it comes back
	// verbatim. Origin is withheld by the projection.
	reflect.TypeFor[session.Attention](): {"reason": callerText, "origin": withheld},
	// The push credential goes back to the session that asked for it, for its own
	// origin only (push_credential.go); the username is GitHub's fixed one.
	reflect.TypeFor[GitCredentialResponse](): {
		"username": closedVocab("GitHub's fixed token username"),
		"password": fieldSpec{class: classCredential},
	},
	// Mail (#8235 PR 7). A stored message is caller text end to end — the
	// sender chose to, subject, body, reply_to, payload and the recipients;
	// `from` is stamped but only ever repeats a session's caller-chosen title
	// (or "human"). Ids and the type enum are the closed vocabularies. payload
	// is a json.RawMessage — the class applies to its whole decoded subtree.
	reflect.TypeFor[mail.Message](): {
		"id": closedVocab("mail message id"), "type": closedVocab("mail type enum"),
		"from": callerText, "to": callerText, "recipients": callerText,
		"subject": callerText, "body": callerText, "reply_to": callerText, "payload": callerText,
	},
	reflect.TypeFor[SendMailResponse](): {
		"id": closedVocab("mail message id"), "to": callerText, "from": callerText, "recipients": callerText,
	},
	reflect.TypeFor[FinishDispatchResponse](): {
		"id": closedVocab("mail message id"), "to": callerText, "from": callerText,
		"recipients": callerText, "reply_to": closedVocab("mail message id"),
	},
	// Questions (#8448). Every word of a question and its answer is caller
	// text — the asker wrote the question and options, the answerer the
	// choices and text; from/to are titles or human. Ids and the state enum
	// are closed — from_session_id too: only AskQuestion stamps it, from the
	// resolved caller, and sendMail refuses one in a plain send (#8668). The
	// repo id is daemon layout, withheld like everywhere else.
	reflect.TypeFor[AskQuestionResponse](): {
		"id": closedVocab("mail message id"), "from": callerText, "to": callerText,
	},
	reflect.TypeFor[QuestionView](): {
		"id": closedVocab("mail message id"), "repo_id": withheld, "from": callerText, "to": callerText,
		"from_session_id": closedVocab("session id"), "question": callerText, "header": callerText, "state": closedVocab("question state enum"),
	},
	reflect.TypeFor[mail.QuestionOption](): {"label": callerText, "description": callerText},
	reflect.TypeFor[AnswerView](): {
		"id": closedVocab("mail message id"), "from": callerText, "choices": callerText, "text": callerText,
	},
	// --- parity verbs -----------------------------------------------------------
	// A branch af does not own, left in the repo by a kill/restore: a branch name
	// is caller text, like the projected row's branch.
	reflect.TypeFor[session.KeptBranch]():      {"name": callerText},
	reflect.TypeFor[RestoreArchivedResponse](): {"worktree_path": withheld},
	reflect.TypeFor[RestoreSessionResponse]():  {"worktree_path": withheld},
	// The agent pane's own text: the session's output, not the daemon's.
	reflect.TypeFor[PreviewSessionResponse](): {"text": callerText},
	// Reason strings are daemon-composed outcome text — withheld like warning.
	reflect.TypeFor[ResumeFromLimitResponse]():        {"reason": withheld},
	reflect.TypeFor[ConfirmHandoffDeliveryResponse](): {"reason": withheld},
	// What the replacement can read of the previous conversation: carry/fresh
	// reasons are daemon-composed text.
	reflect.TypeFor[session.HandoffConversation](): {"carry_failure": withheld, "resume_unverified": withheld},
	reflect.TypeFor[HandoffSessionResponse](): {
		// from_account is the operator's account name, daemon-read; to_account is
		// the account the caller named in the request.
		"from_account": withheld, "to_account": callerText,
		"from": closedVocab("supported agent names"), "to": closedVocab("supported agent names"),
		"head_sha": closedVocab("git sha"),
		// A backend move's fields (#8656): the scoped route refuses a move, so
		// they are always empty there; withheld, the projection drops them.
		"from_backend": withheld, "to_backend": withheld,
		"workspace": withheld, "left_behind": withheld, "ignored_deleted": withheld,
	},
	reflect.TypeFor[DeliverPromptResponse](): {
		"status":          closedVocab("deliver status enum"),
		"delivery_status": closedVocab("delivery status enum"),
	},
	// The prune accounting: session identities and titles are the caller's own
	// project's rows; repo ids and reason/warning text stay withheld.
	reflect.TypeFor[PruneSessionsResponse](): {"older_than": callerText, "warnings": withheld},
	reflect.TypeFor[PruneCandidate]():        {"id": closedVocab("session id"), "title": callerText, "repo_id": withheld, "branch": callerText},
	reflect.TypeFor[PruneSkippedEntry]():     {"id": closedVocab("session id"), "title": callerText, "repo_id": withheld, "reason": withheld},
	reflect.TypeFor[PrunedEntry]():           {"id": closedVocab("session id"), "title": callerText, "repo_id": withheld, "branch": callerText},
	reflect.TypeFor[PruneIncompleteEntry]():  {"id": closedVocab("session id"), "title": callerText, "repo_id": withheld, "step": withheld, "reason": withheld},
	// A forgotten row's trail: the workspace path it names is a daemon-host
	// path, the occupant/tmux/detail strings are daemon-composed verdict text —
	// everything past the row's own identity is withheld.
	reflect.TypeFor[PruneForgottenEntry](): {
		"id": closedVocab("session id"), "title": callerText, "repo_id": withheld,
		"workspace_path": withheld, "host": callerText, "backend": closedVocab("backend enum"),
		"occupant": withheld, "tmux_sessions": withheld, "note": withheld, "detail": withheld,
	},
	reflect.TypeFor[SuggestSessionNameResponse](): {"name": closedVocab("namegen wordlist")},
	// The capability pickers a create's flow consults. Wire values and enums are
	// closed; host names are the caller's own --host vocabulary; labels, reasons,
	// notes and the ssh address are daemon/operator text — withheld.
	reflect.TypeFor[ListBackendsResponse](): {
		"default":        closedVocab("backend enum"),
		"default_status": closedVocab("backend availability enum"),
		"default_reason": withheld,
		"default_source": withheld,
		"default_note":   withheld,
		"default_host":   callerText,
	},
	reflect.TypeFor[BackendOption](): {
		"name": closedVocab("backend enum"), "label": withheld,
		"status": closedVocab("backend availability enum"), "reason": withheld,
		"callback_unavailable_reason": withheld,
		"readiness":                   closedVocab("host readiness enum"), "note": withheld,
	},
	reflect.TypeFor[HostOption](): {
		"name": callerText, "address": withheld,
		"status": closedVocab("backend availability enum"), "reason": withheld,
		"readiness": closedVocab("host readiness enum"), "note": withheld,
	},
	reflect.TypeFor[ListProgramsResponse]():            {"default": closedVocab("supported agent names")},
	reflect.TypeFor[ProgramOption]():                   {"name": closedVocab("supported agent names")},
	reflect.TypeFor[apiproto.ListOnCompleteResponse](): {},
	reflect.TypeFor[apiproto.OnCompleteOption]():       {"value": closedVocab("on_complete enum"), "hint": withheld},
	// Proposals (#8654). A doc's text, its name, the slug and a patch are
	// project content a sandbox session can write itself, so they are caller
	// text; titles of attached sessions are caller text as everywhere. Commits
	// are git shas. The store path, the rules that embed it, and daemon
	// composed tab and delivery text are withheld.
	reflect.TypeFor[proposal.Summary](): {
		"slug": callerText, "path": withheld, "docs": callerText, "attached_sessions": callerText,
		"last_edit": closedVocab("RFC 3339 time"), "rules": withheld, "tab": callerText,
		"tab_error": withheld, "rules_delivery": closedVocab("rules delivery enum"), "rules_error": withheld,
	},
	reflect.TypeFor[proposal.DetachResult](): {"slug": callerText, "tab": callerText},
	reflect.TypeFor[proposal.ReadResult](): {
		"slug": callerText, "doc": callerText, "text": callerText, "commit": closedVocab("git sha"),
	},
	// Next is af-composed text that names the proposal folder on the daemon's
	// host (#8965). It is withheld; the working copy rebuilds it from edits and
	// remaining with its own path (Changes.SetNext in wcChanges).
	reflect.TypeFor[proposal.Changes](): {
		"slug": callerText, "from": closedVocab("git sha"), "to": closedVocab("git sha"), "next": withheld,
	},
	reflect.TypeFor[proposal.Edit](): {
		"commit": closedVocab("git sha"), "author": closedVocab("proposal author enum"),
		"session": closedVocab("session id"), "at": closedVocab("RFC 3339 time"),
		"files": callerText, "patch": callerText,
	},
	reflect.TypeFor[proposal.Checkpoint](): {
		"slug": callerText, "commit": closedVocab("git sha"), "cursor": closedVocab("git sha"),
	},
	reflect.TypeFor[proposal.DocCheckpoint](): {
		"doc": callerText, "status": closedVocab("upload status enum"), "text": callerText,
		"theirs": callerText, "base": closedVocab("git sha"),
	},
}

// sandboxRunStatusHeads is the closed vocabulary of a task run status's head (the
// word before the first ':'). The rest of a status is a free-form message that can
// carry a path or caller text, so a sandbox is shown only the head.
var sandboxRunStatusHeads = map[string]bool{
	"started": true, "sent": true, "sent-unverified": true, "sent-unconfirmed": true, "mailed": true, "errored": true, "deferred": true, "parked": true,
	"dropped": true, "stopped": true, "skipped": true, "ok": true,
	// aborted is the head of the interrupted-run family the daemon persists on
	// shutdown draining (taskStatusAbortedShutdown) and runtime replacement
	// (taskStatusAbortedRuntimeReplaced). It is its own head (no ':'), so a
	// closed-vocabulary consumer needs it listed — same rule as the sent-* heads.
	"aborted": true,
	// target-lost marks a task whose target session refused the threshold of
	// consecutive deliveries for being Lost or Dead (#8150) — its own head.
	"target-lost": true,
	// held marks a fire the daemon is holding (taskStatusHeldPrefix, #7518): a
	// placed-and-prompted row whose agent the daemon cannot prove stopped is not
	// delivered again on a guess. It is its own head (no ':' inside the head), so
	// a closed-vocabulary consumer needs it listed — its tail embeds a session
	// title, which the head-only projection drops, like aborted's tail.
	"held": true,
}

// sandboxRunStatusHead projects a run status to its closed head, or "" when the head
// is not in the vocabulary.
func sandboxRunStatusHead(status string) string {
	head, _, _ := strings.Cut(status, ":")
	head = strings.TrimSpace(head)
	if sandboxRunStatusHeads[head] {
		return head
	}
	return ""
}

// sandboxResponseTypes is the response type of every route admitted to the sandbox
// scope. The boundary walks a response by it, and a test requires an entry for
// every admitted route.
var sandboxResponseTypes = map[string]reflect.Type{
	"/v1/Snapshot":                 reflect.TypeFor[SnapshotResponse](),
	"/v1/SendPrompt":               reflect.TypeFor[SendPromptResponse](),
	"/v1/SetAttention":             reflect.TypeFor[SetAttentionResponse](),
	"/v1/ReparentSession":          reflect.TypeFor[ReparentSessionResponse](),
	"/v1/ArchiveSession":           reflect.TypeFor[ArchiveSessionResponse](),
	"/v1/CreateSession":            reflect.TypeFor[CreateSessionResponse](),
	"/v1/CreateTab":                reflect.TypeFor[CreateTabResponse](),
	"/v1/CloseTab":                 reflect.TypeFor[CloseTabResponse](),
	"/v1/RenameTab":                reflect.TypeFor[RenameTabResponse](),
	"/v1/ReorderTab":               reflect.TypeFor[ReorderTabResponse](),
	"/v1/ListTasks":                reflect.TypeFor[ListTasksResponse](),
	"/v1/AddTask":                  reflect.TypeFor[AddTaskResponse](),
	"/v1/RemoveTask":               reflect.TypeFor[RemoveTaskResponse](),
	"/v1/GitCredential":            reflect.TypeFor[GitCredentialResponse](),
	"/v1/KillSession":              reflect.TypeFor[KillSessionResponse](),
	"/v1/RestoreArchived":          reflect.TypeFor[RestoreArchivedResponse](),
	"/v1/RestoreSession":           reflect.TypeFor[RestoreSessionResponse](),
	"/v1/PreviewSession":           reflect.TypeFor[PreviewSessionResponse](),
	"/v1/ResumeFromLimit":          reflect.TypeFor[ResumeFromLimitResponse](),
	"/v1/ConfirmHandoffDelivery":   reflect.TypeFor[ConfirmHandoffDeliveryResponse](),
	"/v1/SetConversation":          reflect.TypeFor[SetConversationResponse](),
	"/v1/FollowClaudeConversation": reflect.TypeFor[FollowClaudeConversationResponse](),
	"/v1/HandoffSession":           reflect.TypeFor[HandoffSessionResponse](),
	"/v1/HandoffSessionV2":         reflect.TypeFor[HandoffSessionResponse](),
	"/v1/PruneSessions":            reflect.TypeFor[PruneSessionsResponse](),
	"/v1/DeliverPrompt":            reflect.TypeFor[DeliverPromptResponse](),
	"/v1/ListBackends":             reflect.TypeFor[ListBackendsResponse](),
	"/v1/ListPrograms":             reflect.TypeFor[ListProgramsResponse](),
	"/v1/SuggestSessionName":       reflect.TypeFor[SuggestSessionNameResponse](),
	"/v1/ListOnComplete":           reflect.TypeFor[apiproto.ListOnCompleteResponse](),
	"/v1/UpdateTask":               reflect.TypeFor[UpdateTaskResponse](),
	"/v1/TriggerTask":              reflect.TypeFor[TriggerTaskResponse](),
	"/v1/RestartTask":              reflect.TypeFor[RestartTaskResponse](),
	"/v1/SendMail":                 reflect.TypeFor[SendMailResponse](),
	"/v1/CheckMail":                reflect.TypeFor[CheckMailResponse](),
	"/v1/ListMail":                 reflect.TypeFor[ListMailResponse](),
	"/v1/GetMail":                  reflect.TypeFor[GetMailResponse](),
	"/v1/FinishDispatch":           reflect.TypeFor[FinishDispatchResponse](),
	"/v1/AskQuestion":              reflect.TypeFor[AskQuestionResponse](),
	"/v1/GetQuestion":              reflect.TypeFor[GetQuestionResponse](),
	"/v1/ListQuestions":            reflect.TypeFor[ListQuestionsResponse](),
	"/v1/AnswerQuestion":           reflect.TypeFor[AnswerQuestionResponse](),
	"/v1/AttachProposal":           reflect.TypeFor[AttachProposalResponse](),
	"/v1/DetachProposal":           reflect.TypeFor[DetachProposalResponse](),
	"/v1/ReadProposalDoc":          reflect.TypeFor[ReadProposalDocResponse](),
	"/v1/PullProposalChanges":      reflect.TypeFor[PullProposalChangesResponse](),
	"/v1/CheckpointProposal":       reflect.TypeFor[CheckpointProposalResponse](),
}

// jsonField is one JSON-visible field of a struct type, with the struct type that
// declares it (embedded structs are flattened, as encoding/json does).
type jsonField struct {
	owner reflect.Type
	name  string
	typ   reflect.Type
}

// jsonFieldsOf returns t's JSON-visible fields by JSON name.
func jsonFieldsOf(t reflect.Type) map[string]jsonField {
	out := map[string]jsonField{}
	var collect func(reflect.Type)
	collect = func(st reflect.Type) {
		for i := 0; i < st.NumField(); i++ {
			f := st.Field(i)
			tag := f.Tag.Get("json")
			if tag == "-" || !f.IsExported() && !f.Anonymous {
				continue
			}
			name := strings.Split(tag, ",")[0]
			if f.Anonymous && name == "" {
				ft := f.Type
				if ft.Kind() == reflect.Ptr {
					ft = ft.Elem()
				}
				if ft.Kind() == reflect.Struct {
					collect(ft)
					continue
				}
			}
			if name == "" {
				name = f.Name
			}
			out[name] = jsonField{owner: st, name: name, typ: f.Type}
		}
	}
	collect(t)
	return out
}

// derefType unwraps pointers.
func derefType(t reflect.Type) reflect.Type {
	for t != nil && t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	return t
}
