package daemon

import (
	"context"
	"errors"
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

// taskFireWorktreeSetupAttempts bounds how many session-create attempts one
// task fire may make when its start keeps failing in a way that provably left
// nothing behind: inside git worktree setup (#7969), or waiting for the
// repository's worktree admission (#8342). The worktree-setup transient — `git
// worktree add` losing its index reset to background git maintenance — clears
// in well under a second. An admission wait is already bounded by
// opLockTimeout per attempt, so three attempts give a fire about one and a half
// minutes to get behind another worktree operation in its repository instead
// of losing the occurrence after the first thirty seconds. A var so a test can
// shrink the boundary.
var taskFireWorktreeSetupAttempts = 3

// taskFireWorktreeSetupBackoff is the pause between those attempts. A var so
// a test shrinks it.
var taskFireWorktreeSetupBackoff = time.Second

// testHookWorktreeSetupRetryParked runs on the retrying fire's own goroutine
// each time the fire enters its backoff park, before the park's wait loop
// starts counting. A test uses it to prove a fire IS parked — signalling from
// inside the hook — and to hold that park open while it observes a concurrent
// fire, so fire-versus-fire isolation is shown causally rather than by wall
// clock (#7974). It is a no-op in production: the park's timing, its drain and
// cancel checks, and the retry's attempt count are untouched.
var testHookWorktreeSetupRetryParked = func() {}

// worktreeSetupRetriable marks the one start failure a task fire may
// re-attempt: the create died inside git worktree setup AND its failed-create
// teardown proved it left nothing behind — no worktree dir, registration,
// branch, or record (#7969). It wraps the ordinary failure so the error a final
// attempt returns is byte-identical to the pre-retry one. Daemon-internal: the
// retry happens inside this manager, before the result crosses the control
// socket, so the classification never has to survive net/rpc's flattening.
type worktreeSetupRetriable struct{ err error }

func (e *worktreeSetupRetriable) Error() string { return e.err.Error() }
func (e *worktreeSetupRetriable) Unwrap() error { return e.err }

// worktreeAdmissionTimeoutError is a create that gave up waiting for the
// repository's worktree admission (#8342). It is minted at the one place that
// wait times out, in reserveCreateWithWorktreeAdmission, which waits BEFORE the
// title reservation, the archived-title rename, the pending-create journal and
// every other mutation a create makes — so the attempt provably left nothing
// behind: no reservation, no branch, no worktree, no record. That is what lets
// a task fire re-attempt it. Error() is the refusal's own text, unchanged.
type worktreeAdmissionTimeoutError struct{ err error }

func (e *worktreeAdmissionTimeoutError) Error() string { return e.err.Error() }
func (e *worktreeAdmissionTimeoutError) Unwrap() error { return e.err }

// taskFireRetriableCause names why a failed create attempt may be re-run for a
// task fire, or reports false when it may not. Both causes are failures whose
// attempt provably left nothing behind; see the two types above.
func taskFireRetriableCause(err error) (string, bool) {
	var setup *worktreeSetupRetriable
	if errors.As(err, &setup) {
		return "failed inside git worktree setup and its cleanup proved nothing was left behind", true
	}
	var admission *worktreeAdmissionTimeoutError
	if errors.As(err, &admission) {
		return "timed out waiting for another worktree operation in this repository before it reserved or created anything", true
	}
	return "", false
}

// CreateSession runs one session create — a task fire's retry loop around
// createSession (#7969, #8342). Only a task-originated request may be
// re-attempted, and only after a failure that provably left nothing behind:
// start died inside git worktree setup and the failed attempt's own cleanup
// proved it left no worktree, registration, branch or record; or the create
// timed out waiting for the repository's worktree admission, which it waits for
// before it reserves or mutates anything. Everything else — admission control,
// project binding or expectation mismatch, a missing program, an account or
// sandbox refusal, a title conflict, and any start failure outside the worktree
// step — keeps today's single attempt, as does a settled-but-errored or unknown
// cleanup verdict (something may remain, so nothing is re-run on top of it).
// Each retried attempt re-derives its title from the request's TitleBase
// exactly as a fresh fire would: the released reservation hands the same title
// back out, so a retry never mints a gap or duplicate suffix the next fire
// would not also produce.
//
// A fire that exhausts its attempts returns the last attempt's error exactly as
// a single-shot create would; the run records it as "errored: …", and the task
// store keeps that as the task's last failed run, which the next tick's
// "started" does not overwrite (#8342).
func (m *Manager) CreateSession(ctx context.Context, req CreateSessionRequest) (session.InstanceData, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	data, err := m.createSession(ctx, req)
	for attempt := 1; req.TaskOrigin && attempt < taskFireWorktreeSetupAttempts; attempt++ {
		cause, retriable := taskFireRetriableCause(err)
		if !retriable {
			break
		}
		m.warn().Printf("task %s: session create attempt %d of %d %s; retrying in %s: %v",
			req.TaskID, attempt, taskFireWorktreeSetupAttempts, cause, taskFireWorktreeSetupBackoff, err)
		if parkForCreateRetry(ctx, taskFireWorktreeSetupBackoff) {
			if ctxErr := ctx.Err(); ctxErr != nil && !daemonDrainingFn() {
				return session.InstanceData{}, ctxErr
			}
			m.warn().Printf("task %s: the daemon is stopping during a session create retry; abandoning it — the fire's marker replays the occurrence on restart", req.TaskID)
			return session.InstanceData{}, errDaemonStopping()
		}
		data, err = m.createSession(ctx, req)
	}
	if cause, retriable := taskFireRetriableCause(err); req.TaskOrigin && retriable {
		// Every attempt failed retriably. Log the bound before returning the
		// error exactly as a non-retried create would have.
		m.warn().Printf("task %s: session create attempt %d of %d %s; giving up, and the run records the failure: %v",
			req.TaskID, taskFireWorktreeSetupAttempts, taskFireWorktreeSetupAttempts, cause, err)
	}
	var setup *worktreeSetupRetriable
	if errors.As(err, &setup) {
		// The mark is a daemon-internal signal, never part of the error's
		// meaning: unwrap it so the last attempt's failure reads exactly like a
		// single-shot failure on the wire and in the recorded run status.
		// (worktreeAdmissionTimeoutError needs no unwrap: it sits beneath the
		// pre-flight wrapper and its text is the refusal's own.)
		err = setup.err
	}
	return data, err
}

// parkForCreateRetry waits out one worktree-setup retry gap the way parkFor
// waits out a deferred delivery: it reports true the moment the daemon starts
// to stop, however much of d is left. It also answers the create's own
// context — an abandoned or cancelled create must not sleep out the backoff —
// which parkFor's daemon-drain check alone does not cover.
func parkForCreateRetry(ctx context.Context, d time.Duration) (stopped bool) {
	testHookWorktreeSetupRetryParked()
	deadline := time.Now().Add(d)
	for {
		if daemonDrainingFn() || ctx.Err() != nil {
			return true
		}
		left := time.Until(deadline)
		if left <= 0 {
			return false
		}
		select {
		case <-ctx.Done():
			return true
		case <-time.After(min(left, cronParkStopPoll)):
		}
	}
}
