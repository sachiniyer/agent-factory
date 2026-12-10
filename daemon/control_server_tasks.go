package daemon

// The task CRUD control plane. Split out of control_server.go alongside its
// request/response types (control_types_tasks.go) so the handlers, the audit
// actor each mutating one now records, and the schedule-health annotation on
// every task the daemon hands back read as one surface (#3623).

import (
	"context"
	"fmt"
	"net/http"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/task"
)

// ListTasks returns the full task list read from tasks.json (#1029 PR 3).
// Deliberately NOT gated on requireManagerReady: task state lives on disk,
// independent of the instance restore, so a read is always safe and always
// current even while the daemon is warming up.
//
// Every record carries its schedule health: LoadTasks derives overdue/missed
// from the record itself, and withLiveArming adds what only this process can
// see — whether the task is actually armed, and what the armed entry will fire
// next (#3623).
func (s *controlServer) ListTasks(_ ListTasksRequest, resp *ListTasksResponse) error {
	// The two halves are taken under ONE hold of the task-control lock, which is
	// what every task mutation holds across its write AND its scheduler reload.
	// Without it the read straddles a mutation: a removal committing between the
	// load and the arming lookup returns the deleted task paired with "not
	// armed", and doctor raises an actionable alarm about a task that no longer
	// exists. armingSnapshot's own lock cannot help — it makes the scheduler's two
	// structures agree with each other, not with a task list loaded a moment
	// earlier. Publishing task events before the reload makes an event-driven
	// refetch land in exactly this window.
	//
	// It stays ungated on manager readiness (see above): the lock serializes this
	// read against task writes only, so a read during instance restore still
	// answers.
	if s.scheduler != nil {
		unlock, err := s.lockTaskControl()
		if err != nil {
			return err
		}
		defer unlock()
	}
	tasks, err := task.LoadTasks()
	if err != nil {
		return err
	}
	resp.Tasks = s.withLiveArming(tasks)
	return nil
}

// AddTask is the net/rpc entry point; the HTTP route calls addTask directly so
// the request context (and with it the transport the actor falls back to)
// survives. Same split as CloseTab/KillSession.
func (s *controlServer) AddTask(req AddTaskRequest, resp *AddTaskResponse) error {
	return s.addTask(context.Background(), req, resp)
}

// UpdateTask is the net/rpc entry point; see AddTask.
func (s *controlServer) UpdateTask(req UpdateTaskRequest, resp *UpdateTaskResponse) error {
	return s.updateTask(context.Background(), req, resp)
}

// AddTask persists a new task and re-arms the schedule set (#1029 PR 3). The
// write goes through task.AddTask (config.WithFileLock + saveTasks) — the same
// path clients used to call directly — so the on-disk format is unchanged; the
// difference is the daemon now owns it and refreshes its own scheduler/watchers
// in the same call.
func (s *controlServer) addTask(ctx context.Context, req AddTaskRequest, resp *AddTaskResponse) error {
	if err := s.requireMutationAdmission(); err != nil {
		return err
	}
	unlock, err := s.lockTaskControl()
	if err != nil {
		return err
	}
	defer unlock()
	// A remote client sends the project path as typed (W9.7); ~ is the DAEMON
	// host's home, and every later reader (the repo-id binding, the runner's
	// git check) needs the expanded form.
	req.Task.ProjectPath = config.ExpandTilde(req.Task.ProjectPath)
	if req.ValidatePath {
		if err := validateTaskProjectPath(req.Task.ProjectPath); err != nil {
			return err
		}
	}
	var validate func(task.Task) error
	targetLocked := false
	if s.manager != nil {
		s.manager.taskTargetMu.Lock()
		targetLocked = true
		defer func() {
			if targetLocked {
				s.manager.taskTargetMu.Unlock()
			}
		}()
		repoID := taskRepoIDForValidation(req.Task.ProjectPath)
		validation := s.manager.prepareTaskTargetValidation(
			repoID, req.Task.TargetSession, req.Task.Enabled,
		)
		validate = func(candidate task.Task) error {
			return s.manager.validateEnabledTaskTarget(candidate, validation)
		}
	}
	// The sandbox owner is the daemon's credential, never the caller's:
	// resetStoreOwnedFields clears any client-supplied value and AddTaskChecked
	// re-stamps this one. An empty owner is an operator-created task.
	owner, _ := sandboxOwner(ctx)
	// addedBy is the session-side provenance a task-spawned session parents
	// under (#8235 PR 3): the credential's owner for a sandbox add, else the
	// caller's session claim — resolved against the daemon's own rows like a
	// create's claim, never the client's bytes. An unresolved claim refuses
	// the add rather than recording an operator add for a pane-side caller.
	addedBy := owner
	if addedBy == "" && req.SessionID != "" && s.manager != nil {
		_, _, _, id, _, err := s.manager.resolveActionSession(req.SessionID, "", "")
		if err != nil {
			return &mailError{http.StatusNotFound, fmt.Sprintf(
				"%s %q is not tracked by the daemon — it may have been killed or archived; run outside a session to add the task as the operator (%v)",
				CreateCallerMissLead, req.SessionID, err)}
		}
		addedBy = id
	}
	created, err := task.AddTaskChecked(req.Task, taskActor(ctx, req.Actor), validate, owner, addedBy)
	if targetLocked {
		s.manager.taskTargetMu.Unlock()
		targetLocked = false
	}
	if err != nil {
		return err
	}
	resp.OK = true
	resp.Task = &created
	// The task-file write is the durable commit. Publish it before the
	// non-transactional scheduler/watch reload so other clients never remain
	// stale when that follow-up fails.
	s.manager.publishEvent(agentproto.EventTaskCreated, created)
	// Scoped to the row just written (#3837). A create names its own task and
	// nothing else, so it must not perform the store-wide re-arm that would
	// resurrect every watcher another task's breaker had stopped for good.
	if reloadErr := s.reloadTaskSchedulesLocked(oneWatchTask(created.ID, true)); reloadErr != nil {
		// Returned as an ERROR, not through the envelope: net/rpc does not send
		// the response body when a handler errors, and the HTTP route turns this
		// into an error envelope carrying the shared committed code — which is
		// what every existing consumer reads. The envelope covers the handlers
		// that answer OK; these answer with an error (#3036).
		// Carries the stored id: an error has no response body, and a caller that
		// did not choose the id (a sandbox credential's add) could otherwise never
		// address the task that now exists (#5890).
		return &mutationCommittedError{err: fmt.Errorf(
			"%s %w", taskAddCommittedErrorPrefix, reloadErr), storedID: created.ID}
	}
	return nil
}

func (s *controlServer) updateTask(ctx context.Context, req UpdateTaskRequest, resp *UpdateTaskResponse) error {
	if err := s.requireMutationAdmission(); err != nil {
		return err
	}
	unlock, err := s.lockTaskControl()
	if err != nil {
		return err
	}
	defer unlock()
	if req.Update.ProjectPath != nil {
		expanded := config.ExpandTilde(*req.Update.ProjectPath)
		req.Update.ProjectPath = &expanded
		if req.ValidatePath {
			if err := validateTaskProjectPath(expanded); err != nil {
				return err
			}
		}
	}
	var validate func(task.Task) (string, error)
	targetLocked := false
	if s.manager != nil {
		s.manager.taskTargetMu.Lock()
		targetLocked = true
		defer func() {
			if targetLocked {
				s.manager.taskTargetMu.Unlock()
			}
		}()
		// Legacy rows have no retained RepoID. Resolve the current authoritative
		// ProjectPath before UpdateTaskChecked takes the tasks-file lock (git must
		// never run under that lock), then lend that identity to validation. The
		// task-control lock makes this stable against every supported writer; the
		// path equality check fails closed if an out-of-band edit races us.
		existing, getErr := task.GetTask(req.ID)
		if getErr != nil {
			return getErr
		}
		legacyPath := ""
		legacyRepoID := ""
		if existing.RepoID == "" && req.Update.ProjectPath == nil {
			legacyPath = existing.ProjectPath
			legacyRepoID = taskRepoIDForValidation(legacyPath)
		}
		validationRepoID := existing.RepoID
		if req.Update.ProjectPath != nil {
			validationRepoID = taskRepoIDForValidation(*req.Update.ProjectPath)
		} else if validationRepoID == "" {
			validationRepoID = legacyRepoID
		}
		validationTarget := existing.TargetSession
		if req.Update.TargetSession != nil {
			validationTarget = *req.Update.TargetSession
		}
		validationEnabled := existing.Enabled
		if req.Update.Enabled != nil {
			validationEnabled = *req.Update.Enabled
		}
		validation := s.manager.prepareTaskTargetValidation(
			validationRepoID, validationTarget, validationEnabled,
		)
		validateTargetRelationship := req.Update.Enabled != nil ||
			req.Update.TargetSession != nil || req.Update.ProjectPath != nil
		validate = func(candidate task.Task) (string, error) {
			if candidate.RepoID == "" && candidate.ProjectPath == legacyPath {
				candidate.RepoID = legacyRepoID
			}
			if validateTargetRelationship {
				if err := s.manager.validateEnabledTaskTarget(candidate, validation); err != nil {
					return "", err
				}
			}
			return candidate.RepoID, nil
		}
	}
	merged, err := task.UpdateTaskChecked(req.ID, req.Update, req.Expect, taskActor(ctx, req.Actor), validate)
	if targetLocked {
		s.manager.taskTargetMu.Unlock()
		targetLocked = false
	}
	if err != nil {
		return err
	}
	resp.OK = true
	resp.Task = merged
	// Publish at the durable commit boundary, before the non-transactional
	// schedule refresh. If refresh fails, the caller receives the committed
	// outcome below and every other client still learns to refetch this value.
	// The payload is the authoritative merged record, not the partial patch.
	s.manager.publishEvent(agentproto.EventTaskUpdated, merged)
	// Scoped to the row just written, and a re-arm of it only when the patch
	// carried Enabled — the enable/disable IS the gesture that re-arms a watcher
	// that stopped for good, while an ordinary edit (prompt, target) is not
	// (#3837). A watch_cmd/project_path/name edit restarts the watcher either
	// way: that is a signature change, not a re-arm.
	reloadErr := s.reloadTaskSchedulesLocked(oneWatchTask(req.ID, req.Update.Enabled != nil))
	if reloadErr == nil {
		// Answer with the record as it now stands, arming included: a caller who
		// just disabled a task learns that the disarm actually happened (#3623).
		resp.Task = s.liveTaskRecord(merged)
		return nil
	}
	// See AddTask: an erroring handler sends no response body, so the error is
	// the only channel that reaches both transports.
	return &mutationCommittedError{err: fmt.Errorf(
		"%s %w", taskUpdateCommittedErrorPrefix, reloadErr)}
}

func (s *controlServer) RemoveTask(req RemoveTaskRequest, resp *RemoveTaskResponse) error {
	return s.removeTask(req, resp, nil)
}

// removeTask is RemoveTask with an optional admission predicate evaluated on the
// record loaded under the tasks-file lock, so a scoped caller's authorization is
// atomic with the delete (#5889).
func (s *controlServer) removeTask(req RemoveTaskRequest, resp *RemoveTaskResponse, admit func(task.Task) error) error {
	if err := s.requireMutationAdmission(); err != nil {
		return err
	}
	unlock, err := s.lockTaskControl()
	if err != nil {
		return err
	}
	defer unlock()
	if err := task.RemoveTaskChecked(req.ID, req.Expect, admit); err != nil {
		return err
	}
	resp.OK = true
	// Removal is already durable at this point. Announce that commit even when
	// the scheduler/watch reload cannot apply it in-process.
	s.manager.publishEvent(agentproto.EventTaskRemoved, task.Task{ID: req.ID})
	// Scoped to the row just written (#3837): stop this task's watcher and drop
	// its event queue, leaving every other watcher exactly as it was.
	if reloadErr := s.reloadTaskSchedulesLocked(oneWatchTask(req.ID, true)); reloadErr != nil {
		// Returned as an ERROR, not through the envelope: net/rpc does not send
		// the response body when a handler errors, and the HTTP route turns this
		// into an error envelope carrying the shared committed code — which is
		// what every existing consumer reads. The envelope covers the handlers
		// that answer OK; these answer with an error (#3036).
		return &mutationCommittedError{err: fmt.Errorf(
			"%s %w", taskRemoveCommittedErrorPrefix, reloadErr)}
	}
	return nil
}

// TriggerTask is the net/rpc entry point; the HTTP route calls triggerTask
// directly so the request context (and with it the transport the audit actor
// falls back to) survives. Same split as AddTask/UpdateTask.
func (s *controlServer) TriggerTask(req TriggerTaskRequest, resp *TriggerTaskResponse) error {
	return s.triggerTask(context.Background(), req, resp)
}

// triggerTask fires a task NOW through the shared RunTask firing path — the same
// entrypoint the in-daemon scheduler uses (#1029 PR 3). This unifies the CLI
// `af tasks trigger`, the TUI run-now, and the cron scheduler on one
// daemon-owned firing path, replacing the old in-process daemon.RunTask CLI call
// (#1169-class fix). RunTask preserves the guards: watch tasks and disabled
// tasks are refused.
func (s *controlServer) triggerTask(ctx context.Context, req TriggerTaskRequest, resp *TriggerTaskResponse) error {
	if err := s.requireMutationAdmission(); err != nil {
		return err
	}
	runErr := RunTask(req.ID, req.Expect)
	if runErr != nil {
		// A committed auto-create inside RunTask's deliver path (#3357) durably
		// recorded its session/workspace, so the marker must survive the net/rpc
		// hop that would otherwise flatten it to a plain rpc.ServerError string.
		// The legacy task-CRUD prefixes do not cover a trigger's deliver outcome,
		// so callDaemon could not reclassify it; record it in the envelope so the
		// CommittedOutcome() carrier check reconstructs it the way CreateSession,
		// KillSession, and DeliverPrompt already do. A genuine failure returns
		// unchanged.
		if !resp.record(runErr) {
			return runErr
		}
	} else {
		resp.OK = true
	}
	// The fire is admitted — cleanly, or committed past the point of no return —
	// so record who asked for it in the task's own audit trail (#6318). Only
	// this client-facing handler writes the entry: the scheduler's cron fires
	// and a watch task's line fires go through RunTask directly and are not
	// actor actions, and a REFUSED trigger (a disabled task, a watch task, a
	// bad expectation) returns above with nothing recorded, the same rule
	// every other rejected mutation follows. A trail write that fails is
	// logged, not returned: the run it describes has already committed, and
	// surfacing it as an error would tell the caller the fire did not happen
	// when it did.
	if err := task.RecordTaskTrigger(req.ID, taskActor(ctx, req.Actor)); err != nil {
		log.WarningLog.Printf("task %q fired but its triggered audit entry could not be recorded: %v", req.ID, err)
	}
	return nil
}
