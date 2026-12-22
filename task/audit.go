package task

import (
	"time"

	"github.com/sachiniyer/agent-factory/config"
)

// The per-task audit trail (#3623).
//
// `enabled` is an instant, not a history. When two hourly tasks went dark for 18
// days, the leading explanation was that an operator had disabled and later
// re-enabled them during a fleet pause — and that explanation was UNFALSIFIABLE
// from the box, because nothing anywhere records a task being enabled or
// disabled. The report could not name a root cause. That is not a gap in the
// report; it is the defect.
//
// So every mutation leaves a line: when, from which surface, and which fields
// moved. It is deliberately small — this answers "did someone turn this off, and
// when?", not "what did the prompt used to say" — and deliberately bounded, so a
// task edited in a loop cannot grow tasks.json without limit.
//
// It is written by the STORE, inside the same locked operation that commits the
// change, and diffs the record that was actually stored against the record that
// actually replaced it. A trail assembled by each calling surface would drift
// from what was written the first time a surface forgot to log; this one cannot
// describe a change that did not happen, or miss one that did.

// AuditLimit is how many entries one task retains. Twenty covers the question
// the trail exists to answer — "what happened to this task recently, and who
// did it" — across a plausible run of edits, while bounding what a task adds to
// tasks.json to a few hundred bytes.
const AuditLimit = 20

// Actor names the SURFACE a mutation came through. It is a label for a human
// reading the trail, not an authentication claim: every one of these surfaces
// already has full write access to the task store, so a client that misreported
// itself could equally well have written the record directly.
type Actor string

const (
	// ActorUnknown is what an undeclared mutation records. It is a real,
	// visible value rather than an empty one: "some surface that does not
	// declare itself" is an answer, and blanking it would read as "no audit
	// entry" to anyone scanning the trail.
	ActorUnknown Actor = "unknown"
	ActorCLI     Actor = "cli"
	ActorAPI     Actor = "api"
	ActorTUI     Actor = "tui"
	// ActorDaemonUpgrade covers writes the daemon makes on its own behalf during
	// an upgrade or migration, which is precisely the class of change a user
	// never made and would otherwise be unable to distinguish from one they did.
	ActorDaemonUpgrade Actor = "daemon-upgrade"
)

// Audit actions. Enable and disable are their own actions rather than an
// "updated" entry naming the enabled field, because the DIRECTION is the whole
// question: "was this turned off?" cannot be answered by a trail that only says
// the field moved.
const (
	AuditCreated  = "created"
	AuditUpdated  = "updated"
	AuditEnabled  = "enabled"
	AuditDisabled = "disabled"
	// AuditTriggered records a MANUAL fire (#6318): `af tasks trigger`, the
	// TUI's run-now, the web's trigger, or the shared HTTP route, each naming
	// its surface in Actor. Scheduled cron and watch-line fires are not actor
	// actions and never produce this entry — the daemon records it only on the
	// control path a client can reach.
	AuditTriggered = "triggered"
)

// AuditEntry is one recorded mutation.
type AuditEntry struct {
	At    time.Time `json:"at"`
	Actor Actor     `json:"actor"`
	// Action is one of the Audit* constants above.
	Action string `json:"action"`
	// Fields lists the JSON names of the fields this mutation changed, in a
	// stable order. Empty for a create, which changed everything by definition.
	Fields []string `json:"fields,omitempty"`
}

// ParseActor maps a declared actor string onto a known surface, falling back to
// ActorUnknown for an empty or unrecognized value. Every actor that reaches the
// store goes through it, so an unrecognized label from a newer or hand-rolled
// client is recorded as unknown rather than stored verbatim and later read as a
// surface that exists.
func ParseActor(s string) Actor {
	switch Actor(s) {
	case ActorCLI:
		return ActorCLI
	case ActorAPI:
		return ActorAPI
	case ActorTUI:
		return ActorTUI
	case ActorDaemonUpgrade:
		return ActorDaemonUpgrade
	default:
		return ActorUnknown
	}
}

// appendAudit records one entry on t, bounded to AuditLimit by auditTrim.
func appendAudit(t *Task, actor Actor, action string, fields []string, at time.Time) {
	entry := AuditEntry{At: at, Actor: ParseActor(string(actor)), Action: action, Fields: fields}
	t.Audit = auditTrim(append(t.Audit, entry))
}

// auditTrim keeps at most AuditLimit entries, and its eviction order is the
// answer to "a task triggered in a loop must not push its own history out"
// (#6318): `triggered` entries — routine fires, not configuration history —
// are evicted first, oldest before newest. A non-triggered entry drops only
// when the over-limit trail holds nothing else, which preserves the plain
// keep-the-tail behavior for a trail made entirely of config changes, and
// means `created` in particular survives any number of triggers.
func auditTrim(audit []AuditEntry) []AuditEntry {
	if len(audit) <= AuditLimit {
		return audit
	}
	drop := len(audit) - AuditLimit
	kept := make([]AuditEntry, 0, AuditLimit)
	for _, e := range audit {
		if drop > 0 && e.Action == AuditTriggered {
			drop--
			continue
		}
		kept = append(kept, e)
	}
	// Ran out of triggered entries before covering the overflow: fall back to
	// the plain tail-trim on what survived.
	return append([]AuditEntry(nil), kept[drop:]...)
}

// RecordTaskTrigger appends a `triggered` audit entry naming the surface that
// fired the task (#6318). It is the STORE-side write behind the daemon's
// manual-trigger control path — `af tasks trigger`, the TUI's run-now, the
// web's trigger, and the shared HTTP route all converge there — recorded the
// same way every other audit entry is: inside the locked write that commits
// it, so the trail cannot describe a fire that did not land.
//
// It is deliberately NOT inside RunTask: the scheduler's cron fires and a
// watch task's line fires go through that same path and are not actor actions.
// Only the daemon's client-facing trigger handler calls this, so nothing but a
// manual trigger can write the entry.
func RecordTaskTrigger(taskID string, actor Actor) error {
	if err := ValidateTaskID(taskID); err != nil {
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
		for i := range tasks {
			if tasks[i].ID == taskID {
				appendAudit(&tasks[i], actor, AuditTriggered, nil, nowFn())
				return saveTasks(tasks)
			}
		}
		return &NotFoundError{ID: taskID}
	})
}

// auditUpdate records the difference between the stored record and the record
// that replaces it, and reports whether anything was recorded. A patch that
// changes nothing writes no entry: an empty patch is a well-formed no-op
// (TaskUpdate.IsEmpty), and a trail full of "updated: nothing" would bury the
// entries that matter.
func auditUpdate(before, after *Task, actor Actor, at time.Time) bool {
	fields := changedFields(*before, *after)
	if len(fields) == 0 {
		return false
	}
	action := AuditUpdated
	if before.Enabled != after.Enabled {
		action = AuditDisabled
		if after.Enabled {
			action = AuditEnabled
		}
	}
	appendAudit(after, actor, action, fields, at)
	return true
}

// changedFields names the user-editable fields that differ, using their JSON
// names so the trail reads in the same vocabulary as `af tasks get` and the API.
//
// It mirrors DiffTask's field list deliberately: those are exactly the fields a
// surface can patch, so a field that gains an editor must be added to both. The
// daemon-owned LastRunAt/LastRunStatus/DroppedEvents/TargetLostRefusals are absent because they are
// not mutations anyone made — auditing every delivery outcome would push the
// enable/disable entries this exists for straight out of the bounded window.
// RepoID is absent for the same reason: it is derived from ProjectPath, which is
// already listed, and the daemon also backfills it on legacy rows without any
// user asking. target_session and on_complete are diffed canonical-to-canonical
// rather than raw for the same store-normalization reason — see the inline notes
// on those lines.
func changedFields(before, after Task) []string {
	var fields []string
	add := func(changed bool, name string) {
		if changed {
			fields = append(fields, name)
		}
	}
	add(before.Name != after.Name, "name")
	add(before.Prompt != after.Prompt, "prompt")
	add(before.CronExpr != after.CronExpr, "cron_expr")
	add(before.WatchCmd != after.WatchCmd, "watch_cmd")
	// target_session and on_complete are diffed CANONICAL-TO-CANONICAL, not raw.
	// apply canonicalizes both unconditionally on every write (to repair legacy or
	// hand-edited rows the caller never asked to repair), so a raw `!=` between the
	// freshly-loaded record and the merged one would record a store normalization
	// ("Archive"→"archive", whitespace-only target→"") as a field the caller
	// moved. The caller's entry must name only fields whose POLICY changed, so a
	// genuine patch (keep→kill) is still attributed to the caller while a
	// canonical-equivalent byte-change is not. The byte-change itself is recorded
	// separately by UpdateTaskChecked as an ActorDaemonUpgrade entry, mirroring the
	// repo_id backfill — see that block for the precedent.
	add(CanonicalTargetSession(before.TargetSession) != CanonicalTargetSession(after.TargetSession), "target_session")
	add(before.MaxConcurrentRuns != after.MaxConcurrentRuns, "max_concurrent_runs")
	add(CanonicalOnComplete(before.OnComplete) != CanonicalOnComplete(after.OnComplete), "on_complete")
	add(CanonicalDeliver(before.Deliver) != CanonicalDeliver(after.Deliver), "deliver")
	add(before.ProjectPath != after.ProjectPath, "project_path")
	add(before.Host != after.Host, "host")
	add(before.Program != after.Program, "program")
	add(before.Enabled != after.Enabled, "enabled")
	// Not a wire field — the daemon's scoped update path re-stamps it when an
	// executable edit rewrites what a run launches (TaskUpdate.SandboxOwner).
	add(before.SandboxOwner != after.SandboxOwner, "sandbox_owner")
	return fields
}

// resetStoreOwnedFields clears every field on a NEW task that the store owns
// rather than the caller, and stamps the one it must supply. It runs on the
// create path before validation, so what is validated is what will be stored.
//
// The class matters more than any of its members. AddTaskRequest carries a whole
// task.Task, so a client can populate ANY field — and three separate review
// findings on #3623 were the same defect through three different ones, each
// found only after the previous was closed:
//
//   - Audit: a forged trail is not just wrong data. Lateness is measured from the
//     most recent enable IN that trail, so an entry dated in the future pushes the
//     reference past now and switches overdue detection off for that task forever.
//   - LastRunAt / LastRunStatus: daemon-owned by contract (see UpdateTaskStatus,
//     and the surface-parity inventory, which already declared them "never a client
//     input"). scheduleReference prefers a nonzero LastRunAt over CreatedAt, so a
//     forged future run time suppresses detection the same way — a task that has
//     never run claiming it just did. LastRunID / LastRunStartedAt key the run that
//     status describes (RecordRunStatus).
//   - LastRunTarget: the session a delivery's verdict was stamped against (#6590).
//     A restarted daemon re-arms an unproven send's re-verification on it, so a
//     forged title could credit another session's turn to this task (#7059).
//   - LastFailedRunAt / LastFailedRunStatus: the most recent failed run (#8342).
//     A forged value would report a failure that never happened.
//   - DroppedEvents: watcher-owned delivery history. A forged value would claim
//     af discarded source events that it never observed.
//   - TargetLostRefusals: delivery-owned refusal history (#8150). A forged value
//     at the threshold would open the task already backed off to a dead target
//     — and worse, a forged sub-threshold count would mark a healthy target
//     lost early.
//   - SandboxOwner: daemon-stamped provenance (#5571 W3.5). A client-supplied
//     value would forge which credential a task's deliveries are held to: the
//     run path refuses a sandbox-created task with no target session forever, and
//     every delivery is re-authorized against the stored owner. AddTaskChecked
//     re-stamps the field from its sandboxOwner parameter after this reset, so
//     only the daemon's credential can supply it.
//   - AddedBy: daemon-stamped provenance of the same class (#8235 PR 3): the
//     session a task-spawned session parents under. AddTaskChecked re-stamps
//     it from its addedBy parameter — the caller's resolved claim — after
//     this reset, exactly like SandboxOwner above.
//   - RepoID: resolved by the daemon at bind time (Task.RepoID). AddTaskChecked
//     re-derives it from ProjectPath after this reset.
//   - CreatedAt: the fallback reference for a task that has never run. Absent, no
//     verdict can be derived at all and the task reports healthy forever; dated in
//     the future, detection is off until then.
//
// So the rule is stated once, positively: a create supplies the task's DEFINITION,
// and the store supplies its history. TestTaskFieldsAreClassifiedForCreate holds
// every Task field to one side of that line, so a new field cannot skip it. The creation stamp is clamped rather than
// rejected because no client agrees with this clock to the second — a remote
// --daemon-url caller stamps its own — and refusing an add over a second of skew
// is a worse bargain than correcting a value that is never legitimately in the
// future. An EARLIER stamp is kept: that is a migration importing real history.
//
// The derived read-time fields are cleared for consistency rather than for
// safety; saveTasks strips them on the way to disk regardless (see stripDerived),
// but the record this function returns to the caller should not echo a health
// verdict the client invented either.
func (t *Task) resetStoreOwnedFields(now time.Time) {
	t.Audit = nil
	t.LastRunAt = nil
	t.LastRunStatus = ""
	t.LastRunTarget = ""
	t.LastRunID, t.LastRunStartedAt = "", nil
	t.LastFailedRunAt, t.LastFailedRunStatus = nil, ""
	t.DroppedEvents = 0
	t.TargetLostRefusals = 0
	t.SandboxOwner = ""
	t.AddedBy = ""
	t.RepoID = ""
	if t.CreatedAt.IsZero() || t.CreatedAt.After(now) {
		t.CreatedAt = now
	}
	t.stripDerived()
}
