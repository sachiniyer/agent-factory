package task

import (
	"time"

	"github.com/sachiniyer/agent-factory/config"
)

// The target-lost machinery (#8150). A task aimed at a Lost or Dead session
// used to retry it forever on the task's own cadence — a minutely cron firing
// a refusal every minute, visible only as a daemon log line. This file owns
// the task row's side of the fix: the persisted consecutive-refusal count
// (TargetLostRefusals), the writer that stamps last_run_status "target-lost"
// once the run reaches TargetLostRefusalThreshold, the clearer a delivery
// that reaches the target calls, and the gate both delivery paths consult so
// retries to the marked target pace at TargetLostBackoff. The status itself
// is additive — it lands in last_run_status, so af tasks list/get, the TUI,
// and the web show it with no new UI element.
const (
	// TargetLostStatus is the last_run_status a task carries once its target
	// session has refused TargetLostRefusalThreshold consecutive deliveries
	// for being Lost or Dead. It is its own colon-less head — the closed
	// vocabulary a sandbox projects (sandboxRunStatusHeads) lists it.
	TargetLostStatus = "target-lost"

	// TargetLostRefusalThreshold is the consecutive Lost/Dead refusal count
	// that marks a task's delivery target lost.
	TargetLostRefusalThreshold = 3

	// TargetLostBackoff is the slowest cadence a task whose target is marked
	// lost may attempt deliveries at: one attempt per window, measured from
	// the last recorded refusal, until a delivery reaches the target and
	// clears both the count and the marker.
	TargetLostBackoff = 30 * time.Minute
)

// RecordTargetLostRefusal records one delivery refused because the task's
// target session is Lost or Dead. The count is daemon-owned history like
// DroppedEvents: consecutive only, reset by ClearTargetLostRefusals on any
// outcome that reached the target, and cleared when a retarget points the
// task at a different session (TaskUpdate.apply).
//
// Once the count reaches the threshold the row's last_run_status is stamped
// "target-lost" through the unkeyed run-status transition — a refusal arriving
// late against a newer run is still counted but cannot clobber that run's
// status — and LastRunAt takes the refusal's time, which is what the backoff
// gate measures the retry window from. marked reports that this call stamped
// the status, so the caller's own error-status write knows to leave it alone.
func RecordTargetLostRefusal(taskID string, at time.Time, target string) (marked bool, err error) {
	if err := ValidateTaskID(taskID); err != nil {
		return false, err
	}
	path, err := getTasksPathFn()
	if err != nil {
		return false, err
	}
	if err := ensureTasksSchemaMigrated(path); err != nil {
		return false, err
	}
	lockErr := config.WithFileLock(path, func() error {
		tasks, err := loadTasksLocked(path)
		if err != nil {
			return err
		}
		for i := range tasks {
			if tasks[i].ID != taskID {
				continue
			}
			tasks[i].TargetLostRefusals++
			if tasks[i].TargetLostRefusals >= TargetLostRefusalThreshold &&
				runStatusTransition(tasks[i], RunKey{}, TargetLostStatus, &at) {
				tasks[i].LastRunAt = &at
				tasks[i].LastRunStatus = TargetLostStatus
				tasks[i].LastRunTarget = target
				// The unkeyed write advances the run clock the same way
				// recordRunStatusForTarget's mutate does — never backward.
				stamp := at
				if tasks[i].LastRunStartedAt != nil && tasks[i].LastRunStartedAt.After(stamp) {
					stamp = *tasks[i].LastRunStartedAt
				}
				tasks[i].LastRunID, tasks[i].LastRunStartedAt = "", &stamp
				marked = true
			}
			_, err := writeTasks(tasks)
			return err
		}
		return &NotFoundError{ID: taskID}
	})
	return marked, lockErr
}

// ClearTargetLostRefusals ends a task's consecutive Lost/Dead refusal run. The
// delivery path calls it once a send gets far enough to prove the target
// answered — sent, deferred, or parked all mean the session is live again —
// which is the reset the issue's "a successful delivery resets both" names:
// the count and, through the next attempt's own status write, the marker. A
// row at zero skips the write entirely so a routine delivery pays no extra
// store write.
func ClearTargetLostRefusals(taskID string) error {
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
			if tasks[i].ID != taskID {
				continue
			}
			if tasks[i].TargetLostRefusals == 0 {
				return nil
			}
			tasks[i].TargetLostRefusals = 0
			_, err := writeTasks(tasks)
			return err
		}
		return &NotFoundError{ID: taskID}
	})
}

// BackedOffToLostTarget reports whether the task's deliveries are inside the
// target-lost backoff window: the consecutive-refusal count has reached the
// threshold and less than TargetLostBackoff has passed since the last recorded
// refusal (LastRunAt carries that stamp). next is the earliest instant the
// next attempt may fire, which the watch drainer sleeps until rather than
// guessing at a poll interval. The count — not the status — is the gate's
// input: a later lifecycle write (a watcher stopping) may move the status
// while the target is still lost, and the count is what a successful delivery
// alone resets.
func BackedOffToLostTarget(t Task, now time.Time) (next time.Time, gated bool) {
	if t.TargetLostRefusals < TargetLostRefusalThreshold || t.LastRunAt == nil {
		return time.Time{}, false
	}
	next = t.LastRunAt.Add(TargetLostBackoff)
	return next, now.Before(next)
}
