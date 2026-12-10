package daemon

// Task control-plane request/response types. Split out of control_types.go so
// the task RPCs' shapes — and the audit actor every mutating one now carries
// (#3623) — read as one surface.

import (
	"github.com/sachiniyer/agent-factory/task"
)

type ReloadTasksRequest struct{}
type ReloadTasksResponse struct {
	OK bool `json:"ok"`
}

// Task CRUD RPCs (#1029 PR 3). They promote task writes to the daemon so it is
// the sole task writer among clients — exactly the model sessions already
// follow — and the write and the scheduler/watcher refresh happen atomically
// in-process (no separate ReloadTasks poke). The on-disk tasks.json format is
// unchanged; the daemon reuses the same task.AddTask/UpdateTask/RemoveTask
// (config.WithFileLock + saveTasks) that clients used to call directly.

// ListTasksRequest asks the daemon for the full task list. There is
// deliberately no repo filter: the daemon returns every repo's tasks and the
// CLI applies its --repo filter, matching the disk-read fallback
// (task.LoadTasks). It is the read side of the task single-writer model, mirror
// of Snapshot for sessions.
type ListTasksRequest struct{}
type ListTasksResponse struct {
	Tasks []task.Task `json:"tasks"`
}

// AddTaskRequest carries a fully-populated task.Task to append. The CLI/TUI
// still build and validate the struct (flag parsing, ID generation, program
// resolution); the daemon re-validates via task.AddTask and owns the write.
type AddTaskRequest struct {
	Task task.Task `json:"task"`
	// Actor is the SURFACE this create came from ("cli", "tui", "api", …),
	// recorded in the task's audit trail (#3623). A client that declares nothing
	// is resolved from the transport instead — see taskActor. It is a label for a
	// human reading the trail, not an authentication claim: every caller that can
	// reach this RPC can already write the task store.
	Actor string `json:"actor,omitempty"`
	// ValidatePath asks THIS daemon to check the task's project path on its own
	// host before storing it (#5859): the path must be a git repository here. It is
	// opt-in because the daemon has always stored unresolved paths for callers that
	// validated on their own machine; a REMOTE client cannot (the path is on the
	// daemon's host), so the apiclient sets it for every remote target.
	ValidatePath bool `json:"validate_path,omitempty"`
	// SessionID is the caller's session claim — the stable id of the af session
	// whose pane ran the add (#8235 PR 3) — resolved the way
	// CreateSessionRequest.SessionID is so the daemon records it as the task's
	// added_by, the record a task-spawned session's parent_id hangs from.
	// Empty for an operator add (TUI, web, a terminal outside any session).
	SessionID string `json:"session_id,omitempty"`
}
type AddTaskResponse struct {
	OK bool `json:"ok"`
	// Task is the record as stored — ID, expanded ProjectPath and bound RepoID
	// included (W9.7 follow-up). A client that keeps a local view of the task
	// list updates it from THIS, not from the request it sent, so a path the
	// daemon expanded or a binding it resolved is the one the client scopes by.
	// Absent from daemons that predate it, and from a committed-with-warning
	// reply (an error carries no body).
	Task *task.Task `json:"task,omitempty"`
	MutationOutcome
}

// UpdateTaskRequest carries a FIELD-LEVEL patch (#1700): the ID of the task to
// edit and a task.TaskUpdate holding only the field(s) the caller intends to
// change. The daemon merges the patch onto the freshly-loaded record under the
// file lock, leaving every unspecified field as-stored — so a single-field edit
// (the enable/disable toggle sends just Enabled) cannot clobber a concurrent
// edit another client made to a different field. This replaces the prior
// full-struct read-modify-write, which re-applied every user field from the
// caller's possibly-stale copy. Daemon-owned fields (LastRunAt/LastRunStatus/
// DroppedEvents/TargetLostRefusals/CreatedAt) are never patchable — their
// dedicated task-store operations stay their writers.
//
// Expect optionally carries the project the caller authorized the id against,
// re-verified under the same lock — see task.ProjectExpectation.
type UpdateTaskRequest struct {
	ID     string                  `json:"id"`
	Update task.TaskUpdate         `json:"update"`
	Expect task.ProjectExpectation `json:"expect,omitempty"`
	// Actor is the surface this patch came from — see AddTaskRequest.Actor. It is
	// what makes "who disabled this task, and when?" answerable at all (#3623).
	Actor string `json:"actor,omitempty"`
	// ValidatePath: see AddTaskRequest.ValidatePath. It applies only when the
	// patch changes the project path.
	ValidatePath bool `json:"validate_path,omitempty"`
}

// UpdateTaskResponse returns the merged record the write produced, so the CLI
// can print the authoritative post-edit task and the daemon publishes the full
// task (not the partial patch) on its EventTaskUpdated.
type UpdateTaskResponse struct {
	OK   bool      `json:"ok"`
	Task task.Task `json:"task"`
	MutationOutcome
}

// Expect optionally carries the project the caller authorized the id against,
// re-verified under the same lock — see task.ProjectExpectation.
type RemoveTaskRequest struct {
	ID     string                  `json:"id"`
	Expect task.ProjectExpectation `json:"expect,omitempty"`
}
type RemoveTaskResponse struct {
	OK bool `json:"ok"`
	MutationOutcome
}

// RestartTaskRequest asks the daemon to stop and replace one enabled watch
// task from its current on-disk definition. Expect carries the same project
// compare-and-swap as the other id-addressed task mutations.
type RestartTaskRequest struct {
	ID     string                  `json:"id"`
	Expect task.ProjectExpectation `json:"expect,omitempty"`
}
type RestartTaskResponse struct {
	OK bool `json:"ok"`
}

// TriggerTaskRequest asks the daemon to fire a task NOW through the same
// RunTask firing path the in-daemon scheduler uses (#1029 PR 3 / #1169-class
// fix). The handler preserves RunTask's guards: watch tasks and disabled tasks
// are refused.
// Expect optionally carries the project the caller authorized the id against,
// re-verified against the same load that produces the fired record — see
// task.ProjectExpectation.
type TriggerTaskRequest struct {
	ID     string                  `json:"id"`
	Expect task.ProjectExpectation `json:"expect,omitempty"`
	// Actor is the surface this manual fire came from — see
	// AddTaskRequest.Actor. The daemon records it as a `triggered` entry in the
	// task's audit trail (#6318), which is what makes "who ran this
	// off-schedule?" answerable. Scheduled cron and watch-line fires carry no
	// actor and write no entry — they are not actor actions.
	Actor string `json:"actor,omitempty"`
}

// TriggerTask fires a task through RunTask, whose deliver path can reach
// Manager.CreateSession's committed auto-create via DeliverPrompt's
// absent-target branch (#3357): a sandbox was provisioned but its
// teardown/startup could not be confirmed, so the recorded-for-inspection row
// is durable. net/rpc flattens a returned error to a plain string, and the
// legacy task-CRUD prefixes do not cover a trigger's deliver outcome, so the
// marker would not survive for callDaemon to classify. The committed outcome
// rides this envelope so callDaemon's CommittedOutcome() carrier check
// reconstructs it — mirroring CreateSession/KillSession/ArchiveSession and the
// DeliverPrompt handler (#3357). VALUE embed, never a pointer: gob elides zero
// values (see control_expect_gob_test.go and #1700).
type TriggerTaskResponse struct {
	OK bool `json:"ok"`
	MutationOutcome
}
