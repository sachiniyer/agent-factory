package daemon

import (
	"context"
	"errors"
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

// taskFireWorktreeSetupAttempts bounds how many session-create attempts one
// task fire may make when its start keeps dying inside git worktree setup
// (#7969): the observed transient — `git worktree add` losing its index reset
// to background git maintenance — clears in well under a second, so a couple
// of quick re-attempts cover it while the whole window stays in seconds even
// against a per-minute cron. A var so a test can shrink the boundary.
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

// worktreeSetupRetriable marks the one failure a task fire may re-attempt: the
// create died inside git worktree setup AND its failed-create teardown proved
// it left nothing behind — no worktree dir, registration, branch, or record
// (#7969). It wraps the ordinary failure so the error a final attempt returns
// is byte-identical to the pre-retry one. Daemon-internal: the retry happens
// inside this manager, before the result crosses the control socket, so the
// classification never has to survive net/rpc's flattening.
type worktreeSetupRetriable struct{ err error }

func (e *worktreeSetupRetriable) Error() string { return e.err.Error() }
func (e *worktreeSetupRetriable) Unwrap() error { return e.err }

// CreateSession runs one session create — a task fire's retry loop around
// createSession (#7969). Only a task-originated request may be re-attempted,
// and only when the attempt carries the worktreeSetupRetriable mark: start
// died inside git worktree setup and the failed attempt's own cleanup proved
// it left no worktree, registration, branch or record behind. Everything else
// — admission, project binding or expectation mismatch, a missing program, an
// account or sandbox refusal, a title conflict, and any start failure outside
// the worktree step — keeps today's single attempt, as does a settled-but-
// errored or unknown cleanup verdict (something may remain, so nothing is
// re-run on top of it). Each retried attempt re-derives its title from the
// request's TitleBase exactly as a fresh fire would: the released reservation
// hands the same title back out, so a retry never mints a gap or duplicate
// suffix the next fire would not also produce.
func (m *Manager) CreateSession(ctx context.Context, req CreateSessionRequest) (session.InstanceData, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	data, err := m.createSession(ctx, req)
	var retriable *worktreeSetupRetriable
	for attempt := 1; req.TaskOrigin && errors.As(err, &retriable) && attempt < taskFireWorktreeSetupAttempts; attempt++ {
		m.warn().Printf("task %s: session create attempt %d of %d failed inside git worktree setup and its cleanup proved nothing was left behind; retrying in %s: %v",
			req.TaskID, attempt, taskFireWorktreeSetupAttempts, taskFireWorktreeSetupBackoff, retriable.err)
		if parkForCreateRetry(ctx, taskFireWorktreeSetupBackoff) {
			if ctxErr := ctx.Err(); ctxErr != nil && !daemonDrainingFn() {
				return session.InstanceData{}, ctxErr
			}
			m.warn().Printf("task %s: the daemon is stopping during a worktree-setup retry; abandoning it — the fire's marker replays the occurrence on restart", req.TaskID)
			return session.InstanceData{}, errDaemonStopping()
		}
		data, err = m.createSession(ctx, req)
	}
	if errors.As(err, &retriable) {
		// Every attempt failed inside worktree setup. Log the bound before
		// returning the error exactly as a non-retried create would have.
		m.warn().Printf("task %s: session create attempt %d of %d failed inside git worktree setup; giving up: %v",
			req.TaskID, taskFireWorktreeSetupAttempts, taskFireWorktreeSetupAttempts, retriable.err)
		// The mark is a daemon-internal signal, never part of the error's
		// meaning: unwrap it so the last attempt's failure reads exactly like a
		// single-shot failure on the wire and in the recorded run status.
		err = retriable.err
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
