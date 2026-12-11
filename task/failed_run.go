package task

import (
	"strings"
	"time"
)

// IsFailedRunStatus reports whether a last-run status records a failed run:
// the "errored" family every surface already keys on (#797).
func IsFailedRunStatus(status string) bool {
	return status == "errored" || strings.HasPrefix(status, "errored:")
}

// noteFailedRun keeps a failed run visible after the next run overwrites
// LastRunStatus (#8342). It runs inside every applied last-run status write,
// under the task-file lock, and records the failure only when the write is a
// run outcome: it carries a run time and an "errored" status. A status-only
// write (nil at) is a supervision note — an arming refusal, a watch's
// crash-loop give-up — rather than a run, and leaves the pair alone, as does
// any write that is not a failure: a later "started" never clears it.
//
// The pair only moves forward. A failure stamped earlier than the one already
// recorded is older news and does not replace it.
func noteFailedRun(t *Task, at *time.Time, status string) {
	if at == nil || !IsFailedRunStatus(status) {
		return
	}
	if t.LastFailedRunAt != nil && t.LastFailedRunAt.After(*at) {
		return
	}
	stamp := *at
	t.LastFailedRunAt, t.LastFailedRunStatus = &stamp, status
}
