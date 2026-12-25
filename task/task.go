package task

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/config"
)

// taskIDPattern restricts a task ID to characters that are safe to use as a
// single path segment. Legitimate IDs from GenerateID are 8 lowercase hex
// characters; the wider class accommodates any future ID scheme while
// preventing path-traversal segments like "..", "/", or "\".
var taskIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// maxTaskIDLength caps the size of an accepted task ID. Legitimate IDs are
// 8 chars; the cap is loose enough for future schemes while bounding the
// size of values that flow into filesystem paths and error messages.
const maxTaskIDLength = 128

// ValidateTaskID enforces the shape of a task identifier before it is used
// to construct filesystem paths (lock files, log files, scheduler units).
// Returns an error when the id is empty, exceeds maxTaskIDLength, or
// contains any character outside [a-zA-Z0-9_-] — in particular "." (used
// in traversal), "/", or "\". Mirrors config.ValidateRepoID.
func ValidateTaskID(taskID string) error {
	if taskID == "" {
		return fmt.Errorf("invalid task id: empty")
	}
	if len(taskID) > maxTaskIDLength {
		return fmt.Errorf("invalid task id: length %d exceeds maximum %d", len(taskID), maxTaskIDLength)
	}
	if !taskIDPattern.MatchString(taskID) {
		return fmt.Errorf("invalid task id: must match %s", taskIDPattern.String())
	}
	return nil
}

type Task struct {
	ID     string `json:"id"`
	Name   string `json:"name,omitempty"`
	Prompt string `json:"prompt"`
	// Exactly one of CronExpr (time trigger) and WatchCmd (event trigger) is
	// set on an enabled task — see ValidateTrigger. A watch task runs WatchCmd
	// as a long-lived script under the daemon; each stdout line it emits is one
	// event (#782 phase 2).
	CronExpr string `json:"cron_expr,omitempty"`
	WatchCmd string `json:"watch_cmd,omitempty"`
	// TargetSession routes deliveries into an existing session by title
	// (auto-created with ProjectPath/Program if missing). Empty keeps the
	// historical behavior of creating a fresh session per run.
	TargetSession string `json:"target_session,omitempty"`
	// Deliver is how a run reaches TargetSession (task/deliver.go): "prompt"
	// types the rendered prompt into the session's composer; "mail" stores it
	// as af mail from task:<id> and lets the daemon's mail pump wake the
	// session. Empty is no choice, resolved per run by ResolveDelivery: mail
	// where af can wake the target, prompt otherwise. "mail" requires a target
	// session. omitempty + additive: no tasks schema bump.
	Deliver string `json:"deliver,omitempty"`
	// MaxConcurrentRuns caps how many sessions this watch task may have in flight
	// at once (#1892). Zero — the default — means unlimited, preserving the
	// historical behavior for every task written before this field existed; a
	// cap is opt-in. Events over the cap are queued durably in FIFO order and
	// delivered as slots free rather than dropped on admission — subject to the
	// event queue's own retention bounds, which every queued event shares.
	//
	// It applies only to a watch task that creates a session per event (see
	// ValidateTrigger): a target_session task delivers into one session, so its
	// deliveries already serialize, and overlapping cron fires already coalesce on
	// RunTask's per-task lock. omitempty + additive: no tasks schema bump.
	MaxConcurrentRuns int `json:"max_concurrent_runs,omitempty"`
	// OnComplete is what happens to a session this task SPAWNED once its run
	// finishes (#2595). Empty — the default — means OnCompleteKeep, so every task
	// written before this field existed behaves exactly as it always has.
	//
	// The problem it solves is that a per-run session had no lifecycle at all: a
	// daily cron task produced one session per fire, each finished its work, went
	// idle, and then held a tmux session and a git worktree forever. The only
	// thing standing between a schedule and unbounded growth was prose in the
	// prompt ("finally, run af sessions archive --self"), which nothing enforces
	// and which `af tasks list` cannot show. This moves the decision onto the
	// task, where it is declared once and visible.
	//
	// Both non-keep verbs are offered because the choice between them is the
	// actual decision, not an implementation detail: archive keeps the session
	// restorable but retains its whole worktree — gitignored build output
	// included — indefinitely, while kill reclaims that disk and prunes the
	// session's owned branch. A run whose output already landed in a pushed
	// branch or a PR usually wants kill; a run that might need inspecting wants
	// archive. af must not pick for the user, so the default does neither.
	OnComplete string `json:"on_complete,omitempty"`
	// Host names a listed host (the operator's global `hosts` table) the sessions
	// this task creates are placed on, over ssh (#5571 W6.3). Empty keeps the
	// historical behavior: the repo's backend / default_host decide. It is a
	// NAME, never an address, and a write that names a host the list does not
	// carry is refused (validateTaskHost). Additive: no tasks schema bump.
	Host        string `json:"host,omitempty"`
	ProjectPath string `json:"project_path"`
	// RepoID is the owning project's repo ID, resolved ONCE at bind time and
	// retained. It is derived, never patchable — AddTask sets it and UpdateTask
	// recomputes it when ProjectPath changes.
	//
	// It exists because config.RepoIDFromRoot is sha256(main-repo-root): the ID
	// is a pure function of a PATH, so it can only be computed while that path
	// still resolves. A task may record a subdirectory or linked worktree of its
	// project (the TUI stores the path the user typed); delete that directory
	// and re-deriving the ID is impossible — the path no longer resolves to any
	// repo, and hashing the stale leaf invents an ID that matches nothing. This
	// field snapshots the resolution performed while the path WAS valid, so a
	// vanished subdirectory can never strand a task outside its own project.
	//
	// Empty on rows written before this field existed; scope matching falls back
	// to resolving ProjectPath for those (see api/scope.go). Not backfilled by a
	// migration on purpose: the backfill would have to shell out to git for
	// every task inside the tasks.json load path, and rows pick the field up as
	// they are next written anyway.
	RepoID string `json:"repo_id,omitempty"`
	// SandboxOwner is the id of the sandbox session whose credential created this
	// task (#5571 W3.5). It is durable provenance the DAEMON writes: AddTaskChecked
	// clears any client-supplied value and stamps its sandboxOwner parameter, which
	// the daemon fills from the authenticated credential (#7048). Every delivery
	// re-checks against it: the target must still be an existing off-box session
	// in the owner's project, and the delivery never auto-creates. Empty for every
	// operator-created task. UpdateTask is refused to a sandbox credential, so it
	// cannot be edited away by the agent it constrains.
	SandboxOwner string `json:"sandbox_owner,omitempty"`
	// AddedBy is the stable session id of the af session that added this task
	// (#8235 PR 3), empty when the operator (or a binary that predates the
	// field) added it. Daemon-stamped provenance like SandboxOwner:
	// resetStoreOwnedFields clears any client-supplied value and AddTaskChecked
	// re-stamps the id its addedBy parameter carries — the caller's resolved
	// session claim, never the client's own bytes. A task-spawned session hangs
	// its parent_id from this record, so the tree's task-created sessions sit
	// under the session that asked for the task.
	AddedBy       string     `json:"added_by,omitempty"`
	Program       string     `json:"program"`
	Enabled       bool       `json:"enabled"`
	CreatedAt     time.Time  `json:"created_at"`
	LastRunAt     *time.Time `json:"last_run_at,omitempty"`
	LastRunStatus string     `json:"last_run_status,omitempty"`
	// LastRunTarget is the session title the last-run delivery targeted (#6590):
	// the identity a restarted daemon re-arms an unproven send's
	// re-verification — sent-unverified or sent-unconfirmed (#6819) — against.
	// The task's own TargetSession is config and may have been retargeted since
	// the verdict was stamped — only the delivery's recorded target can name
	// the session the send actually went to.
	// Daemon-owned, never patchable, stamped with a verdict timestamp; a create
	// clears any client-supplied value (resetStoreOwnedFields, #7059).
	LastRunTarget string `json:"last_run_target,omitempty"`
	// LastRunID / LastRunStartedAt identify the run LastRunStatus describes
	// (see RunKey, RecordRunStatus): daemon-owned, never patchable, and absent on
	// rows written before they existed — a row without a key accepts any writer.
	LastRunID        string     `json:"last_run_id,omitempty"`
	LastRunStartedAt *time.Time `json:"last_run_started_at,omitempty"`
	// LastFailedRunAt / LastFailedRunStatus are the most recent run that failed
	// (#8342): the instant and the "errored: …" status it recorded. Unlike
	// LastRunAt/LastRunStatus they are not overwritten by a later run — only by
	// a newer failure — so a lost fire stays visible in `af tasks get`/`list`
	// after the next tick reports "started". Daemon-owned, never patchable, and
	// cleared on create (resetStoreOwnedFields).
	LastFailedRunAt     *time.Time `json:"last_failed_run_at,omitempty"`
	LastFailedRunStatus string     `json:"last_failed_run_status,omitempty"`
	// DroppedEvents is the cumulative count of watch-source events discarded by
	// the per-minute delivery cap. It is daemon-owned history, not a task
	// definition field: create clears a client-supplied value and updates cannot
	// patch it. Queue overflow/expiry has separate semantics and is not included.
	DroppedEvents int `json:"dropped_events,omitempty"`
	// TargetLostRefusals counts the CONSECUTIVE deliveries refused because the
	// target session was Lost or Dead (#8150). Daemon-owned like DroppedEvents:
	// create clears a client-supplied value, updates cannot patch it — a
	// retarget resets it — and a delivery that reaches the target clears it via
	// ClearTargetLostRefusals. At TargetLostRefusalThreshold the daemon stamps
	// last_run_status "target-lost" and paces retries at TargetLostBackoff.
	TargetLostRefusals int `json:"target_lost_refusals,omitempty"`
	// Audit is the bounded trail of mutations to this task — the one field here
	// that is a HISTORY rather than a current value, and the only way to answer
	// "did someone turn this off?" (#3623). Written by the store inside the same
	// locked operation that commits the change; see task/audit.go.
	Audit []AuditEntry `json:"audit,omitempty"`

	// The fields below are DERIVED AT READ TIME and never persisted — see
	// task/overdue.go for the derivation and saveTasks for the strip that
	// enforces it. They are ordinary fields on the record rather than a side
	// channel because every surface that reads a task needs them, and a health
	// signal that lives somewhere other than the thing it describes is a signal
	// people forget to look at.

	// Overdue reports that this task's last run precedes its most recent
	// scheduled occurrence by more than one slack window.
	Overdue bool `json:"overdue,omitempty"`
	// MissedOccurrences counts the fires the schedule has had since that last
	// run, saturating at MaxMissedOccurrences.
	MissedOccurrences int `json:"missed_occurrences,omitempty"`
	// MissedOccurrencesCapped says MissedOccurrences hit that cap and is a FLOOR,
	// not an exact count. Without it a reader cannot tell "exactly 10000" from
	// "at least 10000", and every surface would render a capped count as precise.
	MissedOccurrencesCapped bool `json:"missed_occurrences_capped,omitempty"`
	// Unschedulable says the scheduler cannot derive a next fire from this task's
	// cron expression — it does not parse, or nothing matches inside the search
	// horizon. Such a task is not late (nothing was ever due) and is emphatically
	// not healthy either, so it needs a field of its own rather than the absence
	// of one.
	Unschedulable bool `json:"unschedulable,omitempty"`
	// UnschedulableReason is WHICH shape it is — one of the Reason* constants —
	// and is empty unless Unschedulable is set. The verdict is deliberately one
	// thing; this is the wording, and it rides the record so that a surface which
	// cannot call UnschedulableReason (the web, a script reading --json) renders
	// the classifier's own answer instead of re-deriving one from cron_expr. Go
	// surfaces keep calling the classifier directly — they have the record and a
	// clock, which is all it needs (#3626).
	UnschedulableReason string `json:"unschedulable_reason,omitempty"`
	// Unassessable says no lateness verdict could be reached: there is no instant
	// to measure from, or none the schedule can be evaluated against. UNKNOWN, not
	// healthy — see ScheduleHealth.Unassessable for both ways in.
	Unassessable bool `json:"unassessable,omitempty"`
	// NextRunAt is what the LIVE scheduler will actually fire next, read off its
	// armed entry rather than recomputed from the expression. Absent when the
	// task is not armed, and that absence is itself the signal.
	NextRunAt *time.Time `json:"next_run_at,omitempty"`
	// NextRunFar says the task is enabled and NextRunAt is more than
	// FarOutThreshold away — typically a dated cron that re-armed for next year
	// (#4843). Stamped from NextRunAt by NextRunFarOut wherever NextRunAt is
	// set, and absent whenever NextRunAt is.
	NextRunFar bool `json:"next_run_far,omitempty"`
	// Arming is the live arming observation: ArmingArmed, ArmingNotArmed, or
	// ArmingUnknown (the zero value) when no daemon answered.
	Arming string `json:"arming,omitempty"`

	// Ordinal is this record's row number in tasks.json — 1-based, derived by
	// the read that produced it (stampOrdinals) and stripped on the way to disk
	// like the health fields above.
	//
	// It is the row's IDENTITY, which is the one thing the record itself does
	// not carry. ID is the natural key and a hand-edited store can duplicate
	// it — the daemon already handles that case explicitly — so a reader pairing
	// two reads of this file by CONTENT is reconstructing an identity it does
	// not have, and content is not unique: each mispairing is fixed by comparing
	// one more field, and the next case finds a pair that agrees on all of them
	// (#3680, off #3626's review). The ordinal is not stored, so the file cannot
	// lie about it, and it cannot collide within one read: row N is the Nth row,
	// once. A stamped per-row id would buy neither — it is exactly as duplicable
	// as ID, because copying a row in an editor copies its stamp too.
	//
	// It identifies a row within ONE tasks.json, and two lists may be paired on
	// it only when both were read from the same file. Two unrelated stores both
	// have a row 3, so pairing across them would hand one machine's "armed" to
	// another machine's task. That is why the observation ApplyLiveArming
	// consumes is a LOCAL one only — app/session_control.go's
	// liveTaskArmingFetcher declines to fetch arming for a remote target,
	// because the definitions beside it are local — and why a future remote read
	// must carry the store's own identity alongside the ordinal rather than
	// compare ordinals from two files.
	//
	// Zero means NOT STAMPED, and nothing pairs on it. That is what lets the
	// field say "unknown" rather than fail open: a record built in memory
	// occupies no row, and an older daemon's response carries no ordinal at all,
	// which JSON decodes to zero. Numbered from zero, every such record would
	// claim to be row 0 and collect the first observation going — a fabricated
	// answer produced by a MISSING field. Numbered from one, that skew degrades
	// to unknown, which is what the rail already renders honestly.
	Ordinal int `json:"ordinal,omitempty"`

	// StoreGeneration identifies the VERSION of tasks.json this record was read
	// from — a digest of the bytes the read decoded, stamped beside the ordinal by
	// the same helper and stripped with it.
	//
	// A row number alone is not an identity, because the file is mutable. Two
	// reads that straddle a write disagree about which task row N is: a removal
	// shifts every row below it up, and if the rows involved are duplicates — same
	// id, same project, same expression, which is exactly the store this feature
	// exists for — nothing about the two records differs, so no comparison of
	// their CONTENT can tell that the reads came from different generations. It
	// took a review round to find that case (#3684), and it is the same shape as
	// the heuristic this change replaced: a guard that needs one more field.
	//
	// So the row is qualified by the generation it was read in, and the two are
	// only ever used together (see ApplyLiveArming's key). Two lists pair only
	// when they saw the same bytes; when they did not, every answer is UNKNOWN,
	// which costs a poll or two of the labelled cron fallback after a task edit
	// and is the honest reading in between.
	//
	// It also settles the remote question by construction rather than by comment:
	// two stores on two machines are two different files, so their rows can never
	// pair. Empty means the record came from no read — see Ordinal for why that
	// has to fail closed.
	//
	// The contract it implies, stated once so a caller cannot get it wrong
	// quietly: a row identity belongs to ONE LIST FROM ONE READ. It is file-wide,
	// so any write retires every row's identity at once, not just the row that
	// changed — which means a list assembled from more than one read (a cached
	// list patched with single records from mutation events, say) is a mixture of
	// generations and pairs only where the generations happen to line up. That
	// degrades to UNKNOWN per row rather than to a wrong answer, which is the
	// right direction, but it is still less than the caller wanted: a consumer
	// that pairs arming should re-read the list, which is what app/sync.go does on
	// every poll. A record delivered on its own — an EventTaskUpdated payload, a
	// mutation response — carries the identity of the write that produced it and
	// is not a member of anyone else's list (#3684 review).
	StoreGeneration string `json:"store_generation,omitempty"`
}

// unstampedOrdinal is the Ordinal of a record no read has numbered. See
// Task.Ordinal for why the zero value has to mean "unknown" rather than "row 0".
const unstampedOrdinal = 0

// IsWatch reports whether the task is event-triggered (WatchCmd) rather than
// time-triggered (CronExpr).
func (t Task) IsWatch() bool {
	return strings.TrimSpace(t.WatchCmd) != ""
}

// ValidateTrigger enforces the trigger contract from #782: a task with both
// CronExpr and WatchCmd set is always invalid (ambiguous), and an enabled
// task must have exactly one of the two. A disabled task with neither is
// tolerated as a draft so hand-edited or legacy records never brick the
// store.
//
// An enabled cron task must additionally carry a non-empty prompt (#1000). A
// cron fire has no event line to fall back to, so the runtime skips an empty
// prompt and produces a session that silently does nothing. Watch tasks are
// exempt: an empty prompt defaults to the emitted line (see RenderWatchPrompt).
// Disabled drafts are still tolerated regardless of prompt.
func (t Task) ValidateTrigger() error {
	hasCron := strings.TrimSpace(t.CronExpr) != ""
	hasWatch := strings.TrimSpace(t.WatchCmd) != ""
	if hasCron && hasWatch {
		return fmt.Errorf("task %s sets both cron_expr and watch_cmd; exactly one trigger is allowed", t.ID)
	}
	if t.Enabled && !hasCron && !hasWatch {
		return fmt.Errorf("task %s is enabled but has neither cron_expr nor watch_cmd; exactly one trigger is required", t.ID)
	}
	if t.Enabled && hasCron && strings.TrimSpace(t.Prompt) == "" {
		return fmt.Errorf("task %s is an enabled cron task but has an empty prompt; a prompt is required", t.ID)
	}
	// A concurrency cap is meaningful only where sessions can actually pile up:
	// a watch task that creates one per event (#1892). Rejecting it elsewhere is
	// deliberate — accepting it would leave a setting that reads as enforced but
	// silently does nothing, which is the gotcha class this repo designs away.
	if t.MaxConcurrentRuns < 0 {
		return fmt.Errorf("task %s has a negative max_concurrent_runs (%d); use 0 for unlimited or a positive cap", t.ID, t.MaxConcurrentRuns)
	}
	if t.MaxConcurrentRuns > 0 {
		if !hasWatch {
			return fmt.Errorf("task %s sets max_concurrent_runs but is not a watch task; the cap bounds a watch task's in-flight sessions, and overlapping cron fires already coalesce", t.ID)
		}
		if CanonicalTargetSession(t.TargetSession) != "" {
			return fmt.Errorf("task %s sets both max_concurrent_runs and target_session; deliveries into one session already serialize, so drop the cap or drop the target session", t.ID)
		}
	}
	// on_complete governs a session this task SPAWNED, so it is meaningful only
	// where the task spawns one (#2595). Rejecting it elsewhere follows the cap's
	// precedent above for the same reason: a setting that reads as enforced but
	// silently does nothing is the gotcha class this repo designs away.
	switch onComplete := t.SessionLifecycle(); onComplete {
	case OnCompleteKeep:
	case OnCompleteArchive, OnCompleteKill:
		if CanonicalTargetSession(t.TargetSession) != "" {
			return fmt.Errorf("task %s sets both on_complete=%s and target_session; a target session is one long-lived session you named for reuse, and %sing it after every run would destroy the thing the target exists to reuse — drop on_complete, or drop the target session to get a session per run", t.ID, onComplete, onComplete)
		}
	default:
		return fmt.Errorf("task %s has an unknown on_complete %q; use one of %s", t.ID, t.OnComplete, strings.Join(OnCompleteValues(), ", "))
	}
	return t.validateDeliver()
}

// watchLinePlaceholder is the template token in a watch task's prompt that is
// replaced with the emitted stdout line at delivery time.
const watchLinePlaceholder = "{{line}}"

// RenderWatchPrompt renders the prompt for one watch event. An empty (or
// whitespace-only) prompt defaults to the raw emitted line; otherwise every
// {{line}} occurrence in the prompt is substituted with the line.
func RenderWatchPrompt(prompt, line string) string {
	if strings.TrimSpace(prompt) == "" {
		return line
	}
	return strings.ReplaceAll(prompt, watchLinePlaceholder, line)
}

// AddTask appends a task with no declared actor, recording the create in the
// audit trail as ActorUnknown. Production writers go through the daemon, which
// calls AddTaskChecked with the surface the request came from; this wrapper
// exists for callers that genuinely have no surface to name.
func AddTask(t Task) error {
	_, err := AddTaskChecked(t, ActorUnknown, nil, "", "")
	return err
}

// ErrTaskIDExists is returned when an add names the ID of a task already in the
// store. The store refuses it atomically, under the tasks-file lock: an append
// that shadowed an existing row would let a second record re-arm, replace or
// impersonate the first (#5571 W3.5, Codex P1 on #5823).
var ErrTaskIDExists = errors.New("a task with this id already exists")

// AddTaskChecked is AddTask with a final pre-commit validator. The validator
// runs after RepoID derivation and trigger validation, under the tasks-file
// lock, so an error guarantees that no task was appended. It must not shell out
// or recursively access the task store. The daemon uses this to make target-
// session lifecycle validation atomic with archive fencing (#2646). On success
// it returns the canonical record that was appended, including derived fields
// such as RepoID, so callers do not publish a stale request projection.
//
// actor names the surface the create came from; it is recorded as this task's
// first audit entry (#3623).
//
// sandboxOwner is the id of the sandbox session whose credential created this
// task (#5571 W3.5), or empty for an operator-created task. resetStoreOwnedFields
// clears any client-supplied value on the embedded Task; this parameter re-stamps
// the daemon's own value from the credential after the reset, so a client cannot
// forge which credential a task's deliveries are held to. The daemon's addTask
// passes the owner from the authenticated context; direct callers pass empty.
//
// addedBy is the stable id of the session that asked for this task — the
// daemon's resolution of the caller's session claim (#8235 PR 3), or empty
// for an operator add. Same trust shape as sandboxOwner: re-stamped after the
// reset, so a client cannot forge whose session a task-spawned session
// parents under.
func AddTaskChecked(t Task, actor Actor, validate func(Task) error, sandboxOwner, addedBy string) (Task, error) {
	if err := ValidateTaskID(t.ID); err != nil {
		return Task{}, err
	}
	// Everything the STORE owns is reset here, as a class rather than one field
	// at a time — see resetStoreOwnedFields.
	t.resetStoreOwnedFields(nowFn())
	// Re-stamp sandbox provenance after the reset cleared any client-supplied
	// value. The daemon stamps the owner from the credential; an empty value is
	// an operator-created task.
	t.SandboxOwner = sandboxOwner
	t.AddedBy = addedBy
	// Canonicalize before validating so validation judges exactly what will be
	// stored — a whitespace-only target session must not validate as "no target
	// session" and then behave as one at delivery time (#1892).
	t.canonicalizeTargetSession()
	t.canonicalizeOnComplete()
	t.canonicalizeDeliver()
	t.Host = strings.TrimSpace(t.Host)
	if err := t.ValidateTrigger(); err != nil {
		return Task{}, err
	}
	if err := validateTaskHost(t.Host); err != nil {
		return Task{}, err
	}
	// Empty Program means "fall back to the configured default_program at
	// run time"; only validate when an explicit per-task override was set.
	if t.Program != "" {
		if err := config.ValidateProgramEnum("task program", "task program", t.Program, ""); err != nil {
			return Task{}, err
		}
	}
	path, err := getTasksPathFn()
	if err != nil {
		return Task{}, err
	}
	if err := ensureTasksSchemaMigrated(path); err != nil {
		return Task{}, err
	}
	// Resolve the owning project's ID now, while ProjectPath is known to
	// resolve, and retain it — see Task.RepoID. Outside the lock: this shells
	// out to git. A path that does not resolve leaves RepoID empty rather than
	// failing the add, so callers that bind a task to a not-yet-existing path
	// keep working; scope matching falls back to resolving the path for those.
	t.RepoID = repoIDForPath(t.ProjectPath)
	lockErr := config.WithFileLock(path, func() error {
		tasks, err := loadTasksLocked(path)
		if err != nil {
			return err
		}
		for i := range tasks {
			if tasks[i].ID == t.ID {
				return fmt.Errorf("%w: %q", ErrTaskIDExists, t.ID)
			}
		}
		if validate != nil {
			if err := validate(t); err != nil {
				return err
			}
		}
		// Stamped inside the lock, immediately before the append, so the audit
		// timestamp is the commit's and an entry can never exist for a create
		// that a validator or a failed write rolled back.
		appendAudit(&t, actor, AuditCreated, nil, nowFn())
		tasks = append(tasks, t)
		generation, err := writeTasks(tasks)
		if err != nil {
			return err
		}
		// Identified from the write, which is the only thing that knows both
		// halves: the append happens under the tasks-file lock, so this slice IS
		// the file that was just written. Without it a create publishes "no row"
		// for a record the very next read identifies, so EventTaskCreated and
		// GetTask disagree about the same task in fields a client can see — the
		// same reason RepoID is derived and returned rather than echoed back from
		// the request. saveTasks strips both halves, so neither reaches disk.
		t = stampRowIdentity(tasks, generation)[len(tasks)-1]
		return nil
	})
	if lockErr != nil {
		return Task{}, lockErr
	}
	return t, nil
}

// repoIDForPath returns only a Git-proven repository ID, leaving non-Git and
// unavailable paths unbound with an empty ID instead of a display fallback hash.
//
// An ID that no repo actually has is worse than no ID at all, because a caller
// cannot tell the two apart.
func repoIDForPath(projectPath string) string {
	if strings.TrimSpace(projectPath) == "" {
		return ""
	}
	repo, err := config.RepoFromPath(projectPath)
	if err != nil {
		return ""
	}
	return repo.ID
}

// RemoveTask deletes a task. expect optionally asserts, inside the same locked
// operation, that the task is still bound to the project the caller authorized
// it against — see ProjectExpectation.
func RemoveTask(id string, expect ProjectExpectation) error {
	return RemoveTaskChecked(id, expect, nil)
}

// RemoveTaskChecked is RemoveTask with an admission predicate evaluated against
// the record loaded UNDER the tasks-file lock, immediately before the delete. A
// scoped caller (a sandbox credential bounded to one project) authorizes the
// task there, not on a record it read earlier: a rebind or an update that lands
// between a read and the delete can then never carry the removal across its
// boundary (#5889). A non-nil admit error aborts with nothing changed.
func RemoveTaskChecked(id string, expect ProjectExpectation, admit func(Task) error) error {
	if err := ValidateTaskID(id); err != nil {
		return err
	}
	path, err := getTasksPathFn()
	if err != nil {
		return err
	}
	if err := ensureTasksSchemaMigrated(path); err != nil {
		return err
	}
	return config.WithFileLock(path, func() error {
		tasks, err := loadTasksLocked(path)
		if err != nil {
			return err
		}

		filtered := make([]Task, 0, len(tasks))
		found := false
		for _, t := range tasks {
			if t.ID == id {
				// Admission and verification run against the record just loaded
				// under the lock, not one the caller carried in — that freshness
				// is the whole point.
				if admit != nil {
					if err := admit(t); err != nil {
						return err
					}
				}
				if err := expect.Verify(t); err != nil {
					return err
				}
				found = true
				continue
			}
			filtered = append(filtered, t)
		}

		if !found {
			return &NotFoundError{ID: id}
		}

		return saveTasks(filtered)
	})
}

// DeleteAllTasks removes the entire task store, leaving zero scheduled
// cron/watch tasks. It is the wipe primitive for `af reset` (#1736): the whole
// file is removed rather than emptied, and LoadTasks treats a missing file as
// an empty list, so the next daemon start comes up with no schedules.
// Idempotent — a missing store is a clean no-op, so a second `af reset` does
// not error.
//
// The caller (`af reset`) stops the daemon first, so no live writer holds the
// store; taking the file lock still guards against a concurrent CLI writer.
func DeleteAllTasks() error {
	path, err := getTasksPathFn()
	if err != nil {
		return err
	}
	return config.WithFileLock(path, func() error {
		// Unlinks the PATH, including when it is a symlink — unchanged by #3672,
		// which moved the write side to follow. The asymmetry is deliberate and
		// mild here: a wipe that removed the target instead would leave the link
		// dangling and the next `af tasks add` refusing it, and one that removed
		// both would delete a file in the user's dotfiles. Unlinking the link
		// loses no data (the target keeps its content, and af stops reading it),
		// so the conservative answer stands until #3672 says otherwise.
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to remove tasks file: %w", err)
		}
		return nil
	})
}

func GetTask(id string) (*Task, error) {
	if err := ValidateTaskID(id); err != nil {
		return nil, err
	}
	tasks, err := LoadTasks()
	if err != nil {
		return nil, err
	}

	for _, t := range tasks {
		if t.ID == id {
			return &t, nil
		}
	}

	return nil, &NotFoundError{ID: id}
}

// randReader is the entropy source for GenerateID. It is a package variable so
// tests can substitute a failing reader; production reads from crypto/rand.
var randReader io.Reader = rand.Reader

// GenerateID returns a random 8-character (4-byte) hex task ID. It returns an
// error when the system entropy source is unavailable instead of silently
// emitting the all-zero "00000000" ID: task IDs are the handle users pass to
// `af tasks get/remove/update <id>`, and duplicate IDs make GetTask/RemoveTask/
// UpdateTask (all first-match) operate on the wrong task — silent data loss.
// Callers must fail the operation loudly rather than persist a zero/colliding
// ID. See #897.
func GenerateID() (string, error) {
	b := make([]byte, 4)
	if _, err := io.ReadFull(randReader, b); err != nil {
		return "", fmt.Errorf("failed to generate random task ID: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// LoadTasksForCurrentRepo returns only the tasks belonging to the git
// repository containing cwd.
func LoadTasksForCurrentRepo() ([]Task, error) {
	repo, err := config.CurrentRepo()
	if err != nil {
		return nil, err
	}
	return LoadTasksForRepo(repo.Root)
}

// LoadTasksForRepo returns only the tasks belonging to the project rooted at
// repoRoot, which must be a main-worktree root as returned by
// config.CurrentRepo / config.RepoFromPath. It is the repo-scoped loader the
// TUI task pane and the in-place project switch (#1461) use to populate the
// automations strip.
//
// Membership is decided by repo IDENTITY, not path strings: a task bound to a
// SUBDIRECTORY or a linked worktree of repoRoot belongs to it, because that is
// what git says (#2098). See repo_scope.go.
func LoadTasksForRepo(repoRoot string) ([]Task, error) {
	return loadTasksForScope(newRepoScope(repoRoot))
}

func loadTasksForScope(scope *repoScope) ([]Task, error) {
	all, err := LoadTasks()
	if err != nil {
		return nil, err
	}
	var filtered []Task
	for _, t := range all {
		matched, _ := scope.matches(t)
		if matched {
			filtered = append(filtered, t)
		}
	}
	return filtered, nil
}

// UpdateTaskStatus updates only the LastRunAt and LastRunStatus fields of the
// task with the given ID. Unlike UpdateTask, it does not re-validate other
// fields (notably Program), so pre-existing tasks whose Program value would
// fail current enum validation can still have their run status bumped by the
// scheduler and TUI dispatch paths. Returns an error if no task with the given
// ID exists.
//
// A nil lastRunAt means "leave LastRunAt untouched" — only LastRunStatus is
// written. Callers that record a supervision-status change (not an event
// delivery) pass nil so a concurrent writer's newer LastRunAt is never reverted
// by a value the caller read outside the file lock (#1215).
// It returns the record as committed, identified against the file the write
// produced. Returning it rather than only an error is what stops the next caller
// that PUBLISHES a status change from announcing the copy it walked in with:
// that copy was identified against the pre-write bytes, so it names a version of
// the store that this very call retired (#3684 review). Callers that only need
// the error discard it.
func UpdateTaskStatus(taskID string, lastRunAt *time.Time, lastRunStatus string) (Task, error) {
	updated, _, err := UpdateTaskStatusIf(taskID, lastRunAt, lastRunStatus, nil)
	return updated, err
}

// UpdateTaskStatusForTarget is UpdateTaskStatus that also stamps the session
// title the delivery targeted as LastRunTarget (#6590). The verdict's
// re-verification must be re-armed against the session the send actually went
// to, and the task's own TargetSession is config that a retarget may have moved
// since — so the delivery records its target with the verdict. The stamp
// applies only with a verdict timestamp: a nil lastRunAt status-only write
// preserves whatever target the verdict write recorded, matching the
// LastRunAt preservation rule.
func UpdateTaskStatusForTarget(taskID string, lastRunAt *time.Time, lastRunStatus, target string) (Task, error) {
	updated, _, err := updateTaskStatusLocked(taskID, lastRunAt, lastRunStatus, nil, func(t *Task) {
		if lastRunAt != nil {
			t.LastRunTarget = target
		}
	})
	return updated, err
}

// UpdateTaskStatusIf is UpdateTaskStatus with a compare-and-set: guard sees the
// task row as committed on disk, under the same file lock the write takes, and
// the write happens only when it returns true (nil guard = always write). It is
// how a status writer keyed to ONE run (#5645) refuses to overwrite another
// run's outcome — the decision and the write cannot be separated by a
// concurrent writer. applied reports whether the row was written; when it was
// not, the returned Task is the unmodified row.
func UpdateTaskStatusIf(taskID string, lastRunAt *time.Time, lastRunStatus string, guard func(Task) bool) (Task, bool, error) {
	return updateTaskStatusLocked(taskID, lastRunAt, lastRunStatus, guard, nil)
}

// updateTaskStatusLocked is the single store write behind every last-run status
// change: guard decides, mutate (optional) adds fields beside the status, and
// both run under the task-file lock against the row as committed.
func updateTaskStatusLocked(taskID string, lastRunAt *time.Time, lastRunStatus string, guard func(Task) bool, mutate func(*Task)) (Task, bool, error) {
	if err := ValidateTaskID(taskID); err != nil {
		return Task{}, false, err
	}
	path, err := getTasksPathFn()
	if err != nil {
		return Task{}, false, err
	}
	if err := ensureTasksSchemaMigrated(path); err != nil {
		return Task{}, false, err
	}
	var updated Task
	applied := false
	lockErr := config.WithFileLock(path, func() error {
		tasks, err := loadTasksLocked(path)
		if err != nil {
			return err
		}

		found := false
		row := -1
		for i := range tasks {
			if tasks[i].ID == taskID {
				if guard != nil && !guard(tasks[i]) {
					updated = tasks[i]
					return nil
				}
				applied = true
				// nil means "preserve the on-disk LastRunAt": a status-only
				// update must not clobber a newer event-delivery timestamp that
				// a concurrent writer committed while this caller held a stale
				// copy (#1215).
				if lastRunAt != nil {
					tasks[i].LastRunAt = lastRunAt
				}
				tasks[i].LastRunStatus = lastRunStatus
				if mutate != nil {
					mutate(&tasks[i])
				}
				// A failed run outcome is also kept as the task's last
				// failed run, which later runs do not overwrite (#8342).
				noteFailedRun(&tasks[i], lastRunAt, lastRunStatus)
				row = i
				found = true
				break
			}
		}

		if !found {
			return &NotFoundError{ID: taskID}
		}
		if !applied {
			return nil
		}

		generation, err := writeTasks(tasks)
		if err != nil {
			return err
		}
		updated = stampRowIdentity(tasks, generation)[row]
		return nil
	})
	if lockErr != nil {
		return Task{}, false, lockErr
	}
	return updated, applied, nil
}

// capApplies reports whether this task's shape can carry a concurrency cap. It
// is the record-shaped call into CapApplies, the one predicate every surface
// asks (#4180): the store's ground truth for the trigger is IsWatch.
func (t Task) capApplies() bool {
	return CapApplies(t.IsWatch(), t.TargetSession)
}

// clearInapplicableCap drops a stale positive cap from a task whose shape can no
// longer carry one.
func (t *Task) clearInapplicableCap() {
	if t.MaxConcurrentRuns > 0 && !t.capApplies() {
		t.MaxConcurrentRuns = 0
	}
}

// onCompleteApplies reports whether this task's shape can carry a spawned-session
// lifecycle: it governs a session the task CREATED, so it is meaningful only when
// the task creates one. A target-session task delivers into a session the user
// named for reuse, which is not the task's to reap.
func (t Task) onCompleteApplies() bool {
	return CanonicalTargetSession(t.TargetSession) == ""
}

// clearInapplicableOnComplete drops a stale lifecycle verb from a task whose
// shape can no longer carry one.
func (t *Task) clearInapplicableOnComplete() {
	if t.SessionLifecycle() != OnCompleteKeep && !t.onCompleteApplies() {
		t.OnComplete = ""
	}
}

// CanonicalTargetSession is THE canonical form of a target session title, and the
// single answer to "does this task have a target session?" (#1892). Every side
// must ask it — the write path, ValidateTrigger, capApplies, and
// deliverTaskPrompt — because a cap is accepted based on this question and then
// enforced based on it again. Two call-sites answering it differently is exactly
// the defect this function exists to remove: validation once read
// TrimSpace(TargetSession) == "" while delivery read the RAW TargetSession == "",
// so a whitespace-only target validated as "creates a session per event" (cap
// accepted and stored) and then took the target-session path at delivery, which
// never passes the cap to CreateSession. The cap was silently ignored.
//
// The rule:
//
//   - An ALL-WHITESPACE value means no target session. It was never a usable
//     title — validateTitleAvailableLocked rejects TrimSpace(title) == "" on
//     every creation path — so it can only ever have been a typo for empty.
//
//   - Any other value is returned BYTE-IDENTICAL. It is NOT trimmed, and this is
//     the load-bearing half. A session title may legally contain leading or
//     trailing spaces: title validation rejects only all-whitespace, and the
//     daemon keys its instances on the exact title bytes. Trimming a nonempty
//     target would therefore silently REDIRECT the task to a different session —
//     a task aimed at " build " would look up "build", miss it, and then fail on
//     auto-create, because " build " and "build" sanitize to the same git branch
//     and collide. Titles are not canonicalized globally, so the stored target
//     must stay byte-identical to what delivery looks up.
func CanonicalTargetSession(target string) string {
	if strings.TrimSpace(target) == "" {
		return ""
	}
	return target
}

// canonicalizeTargetSession puts the stored target into canonical form. Applied
// on every write, unconditionally — see apply.
func (t *Task) canonicalizeTargetSession() {
	t.TargetSession = CanonicalTargetSession(t.TargetSession)
}
