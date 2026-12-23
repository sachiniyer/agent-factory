package daemon

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// These tests pin how a pending cron fire reconciles a matched row that the boot
// loader parked Lost (#7518). A cron delivery sends the prompt, then appends the
// row, and only then stamps "started" and clears the marker. A daemon that dies
// in between leaves a prompted row and a pending marker, and the next boot may
// load that row Lost without respawning it. Lost is two different facts there:
//
//   - tmux confirmed the agent's session absent and the respawn was refused (its
//     worktree is gone). The prompt went to a process that no longer exists, so
//     the occurrence must deliver fresh, or it is consumed for nothing.
//   - the socket could not be verified under a possibly-live server. The agent
//     may be working on this very prompt, so delivering would start a second run
//     of the occurrence. The fire is held: nothing delivers, the marker stays,
//     and the row's own restore decides it.
//
// The loader records which one it saw in LostAgentGone (session/
// restore_deferred_lost_test.go pins that half). These seed it directly.

const lostRowTitle = "nightly-lost"

// lostFire seeds a cron task, the row its interrupted fire created, and the
// pending marker bound to that row. The row is Lost with its run in flight;
// shape adjusts it.
func lostFire(t *testing.T, taskID, repoPath string, intendedAt time.Time, shape func(*session.InstanceData)) string {
	t.Helper()
	seedCronTask(t, taskID, repoPath)
	repo, err := config.RepoFromPath(repoPath)
	if err != nil {
		t.Fatalf("RepoFromPath: %v", err)
	}
	row := session.InstanceData{
		ID:            "inst-" + taskID,
		TaskID:        taskID,
		Title:         lostRowTitle + "-" + taskID,
		Path:          repoPath,
		Program:       "claude",
		Liveness:      session.LiveLost,
		TaskRunActive: true,
		CreatedAt:     intendedAt.Add(2 * time.Second),
		UpdatedAt:     intendedAt.Add(2 * time.Second),
	}
	if shape != nil {
		shape(&row)
	}
	if err := appendInstanceData(repo.ID, row); err != nil {
		t.Fatalf("seed session row: %v", err)
	}
	seedPendingFire(t, taskFireMarker{TaskID: taskID, IntendedAt: intendedAt, Title: row.Title, InstanceID: row.ID})
	return repo.ID
}

func proveAgentGone(d *session.InstanceData) { d.LostAgentGone = true }

// settleRow rewrites the seeded row the way its restore would leave it.
func settleRow(t *testing.T, repoID, taskID string, settle func(*session.InstanceData)) {
	t.Helper()
	row := findRow(t, repoID, "inst-"+taskID)
	settle(&row)
	if err := persistInstanceData(repoID, row); err != nil {
		t.Fatalf("persist settled row: %v", err)
	}
}

func findRow(t *testing.T, repoID, id string) session.InstanceData {
	t.Helper()
	rows, err := loadRepoInstanceData(repoID)
	if err != nil {
		t.Fatalf("loadRepoInstanceData: %v", err)
	}
	for _, r := range rows {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("row %s is gone; got %+v", id, rows)
	return session.InstanceData{}
}

// rebound is a restore that reattached the still-running agent.
func rebound(d *session.InstanceData) {
	d.Liveness, d.LostAgentGone = session.LiveRunning, false
}

// respawned is a restore that replaced the agent without replaying its prompt,
// after tmux confirmed its session absent.
func respawned(d *session.InstanceData) {
	d.Liveness, d.LostAgentGone = session.LiveRunning, false
	d.TaskRunActive, d.TaskRunInterrupted, d.TaskRunInterruptedByRespawn = false, true, true
}

// unverifiedRebind is a restore that reattached a live agent whose pane identity
// it could not verify (a timed-out query, or no recorded pid). #4222 still ends
// the run as interrupted, but nothing proves the prompted process gone: it may be
// this very agent.
func unverifiedRebind(d *session.InstanceData) {
	d.Liveness, d.LostAgentGone = session.LiveRunning, false
	d.TaskRunActive, d.TaskRunInterrupted, d.TaskRunInterruptedByRespawn = false, true, false
}

// settling pins what the manager answers about whether anything still settles
// a Lost row.
func settling(t *testing.T, settles bool) {
	t.Helper()
	prev := setTaskFireRowSettles(func(string, *session.InstanceData) bool { return settles })
	t.Cleanup(func() { setTaskFireRowSettles(prev) })
}

func lastRun(t *testing.T, taskID string) *task.Task {
	t.Helper()
	got, err := task.GetTask(taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	return got
}

func requireHeld(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, errTaskFireRuntimeUnknown) || !errors.Is(err, errTaskFireReconcile) {
		t.Fatalf("the fire must be held as an undetermined reconcile; got %v", err)
	}
}

// (b) The missing-worktree shape #7518 reports: the agent is proven gone, so the
// occurrence delivers exactly once, under a new suffix, and the Lost row is left
// for its own rebuild.
func TestRunTask_ReplayDeliversOnceWhenTheLostAgentIsProvenGone(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)
	repoID := lostFire(t, "ab0r7520", repoPath, intendedAt, proveAgentGone)

	if err := runTaskDelivery("ab0r7520", task.ProjectExpectation{}, replayMarker("ab0r7520", intendedAt)); err != nil {
		t.Fatalf("replay runTaskDelivery: %v", err)
	}
	if len(*creates) != 1 {
		t.Fatalf("a proven-gone agent never ran the occurrence, so it must deliver exactly once; creates = %d", len(*creates))
	}
	if got := lastRunStatus(t, "ab0r7520"); got != "started" {
		t.Fatalf("LastRunStatus = %q, want started (the fresh delivery's own run)", got)
	}
	if markerExists(t, "ab0r7520") {
		t.Fatal("the fresh delivery discharges the marker")
	}
	row := findRow(t, repoID, "inst-ab0r7520")
	if row.Liveness != session.LiveLost || !row.LostAgentGone || row.TaskRunInterrupted {
		t.Fatalf("the Lost row belongs to its own rebuild and must be left as it was; got %+v", row)
	}
}

// (a) The case the first version of this fix got wrong. The socket could not be
// verified, so the agent may still be running the prompt: zero new sessions, and
// the marker stays owed. A second look before the restore settles changes
// nothing, and does not rewrite the held status either.
func TestRunTask_ReplayHoldsALostRowWhoseAgentMayBeRunning(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)
	repoID := lostFire(t, "ab0r7521", repoPath, intendedAt, nil)

	requireHeld(t, runTaskDelivery("ab0r7521", task.ProjectExpectation{}, replayMarker("ab0r7521", intendedAt)))
	if len(*creates) != 0 {
		t.Fatalf("a second session would run the occurrence beside an agent that may still be running it; creates = %d", len(*creates))
	}
	if !markerExists(t, "ab0r7521") {
		t.Fatal("a held fire keeps its marker: the occurrence is still owed until the restore settles")
	}
	first := lastRun(t, "ab0r7521")
	if !strings.HasPrefix(first.LastRunStatus, taskStatusHeldPrefix) {
		t.Fatalf("LastRunStatus = %q, want the held status: the run is probably still working, not failed", first.LastRunStatus)
	}
	if !strings.Contains(first.LastRunStatus, lostRowTitle+"-ab0r7521") {
		t.Fatalf("the held status must name the session it waits on; got %q", first.LastRunStatus)
	}

	requireHeld(t, runTaskDelivery("ab0r7521", task.ProjectExpectation{}, replayMarker("ab0r7521", intendedAt)))
	if len(*creates) != 0 {
		t.Fatalf("looking again must not deliver while nothing has settled; creates = %d", len(*creates))
	}
	if again := lastRun(t, "ab0r7521"); again.LastRunAt == nil || first.LastRunAt == nil || !again.LastRunAt.Equal(*first.LastRunAt) {
		t.Fatalf("the same held verdict is not a new run outcome; LastRunAt moved from %v to %v", first.LastRunAt, again.LastRunAt)
	}
	row := findRow(t, repoID, "inst-ab0r7521")
	if row.Liveness != session.LiveLost || row.TaskRunInterrupted {
		t.Fatalf("a held reconcile must leave the row to its restore; got %+v", row)
	}
}

// The no-instance-id match (a marker the create never bound) reaches the same
// arm.
func TestReconcilePendingTaskFire_HoldsALostRowMatchedByTaskAssociation(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	intendedAt := time.Now().Add(-time.Minute)
	lostFire(t, "ab0r7522", repoPath, intendedAt, nil)
	fire := &taskFireMarker{TaskID: "ab0r7522", IntendedAt: intendedAt, Title: lostRowTitle + "-ab0r7522"}
	seedPendingFire(t, *fire)

	done, err := reconcilePendingTaskFire(lastRun(t, "ab0r7522"), fire)
	requireHeld(t, err)
	if done || !markerExists(t, "ab0r7522") {
		t.Fatalf("a task-associated Lost row is held like a bound one; done=%v", done)
	}
}

// (c) The retained-failure classification outranks the Lost projection: an
// uncertain or killed row is consumed as aborted, never delivered fresh, even
// when the loader proved the agent gone.
func TestRunTask_ReplayKeepsRetainedFailurePrecedenceOverLost(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)
	for _, tc := range []struct {
		name   string
		taskID string
		shape  func(*session.InstanceData)
	}{
		{"startup unknown", "ab0r7523", func(d *session.InstanceData) { d.StartupStateUnknown = true }},
		{"startup unknown, agent proven gone", "ab0r7524", func(d *session.InstanceData) { d.StartupStateUnknown, d.LostAgentGone = true, true }},
		{"user killed", "ab0r7525", func(d *session.InstanceData) { d.UserKilled = true }},
		{"user killed, agent proven gone", "ab0r7526", func(d *session.InstanceData) { d.UserKilled, d.LostAgentGone = true, true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(*creates)
			lostFire(t, tc.taskID, repoPath, intendedAt, tc.shape)
			if err := runTaskDelivery(tc.taskID, task.ProjectExpectation{}, replayMarker(tc.taskID, intendedAt)); err != nil {
				t.Fatalf("replay runTaskDelivery: %v", err)
			}
			if got := len(*creates) - before; got != 0 {
				t.Fatalf("a retained-failure row is consumed, never restarted underneath; creates = %d", got)
			}
			if got := lastRunStatus(t, tc.taskID); got != taskStatusAbortedShutdown {
				t.Fatalf("LastRunStatus = %q, want %q", got, taskStatusAbortedShutdown)
			}
			if markerExists(t, tc.taskID) {
				t.Fatal("adoption discharges the marker")
			}
		})
	}
}

// A Lost row whose run already finished was prompted and processed the prompt;
// it is adopted as before, whatever its Lost says.
func TestReconcilePendingTaskFire_AdoptsALostRowWhoseRunFinished(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)
	for _, tc := range []struct {
		name   string
		taskID string
		gone   bool
	}{
		{"agent may be running", "ab0r7527", false},
		{"agent proven gone", "ab0r7528", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(*creates)
			lostFire(t, tc.taskID, repoPath, intendedAt, func(d *session.InstanceData) {
				d.TaskRunActive, d.LostAgentGone = false, tc.gone
			})
			if err := runTaskDelivery(tc.taskID, task.ProjectExpectation{}, replayMarker(tc.taskID, intendedAt)); err != nil {
				t.Fatalf("replay runTaskDelivery: %v", err)
			}
			if got := len(*creates) - before; got != 0 {
				t.Fatalf("a finished run already satisfied the occurrence; creates = %d", got)
			}
			if got := lastRunStatus(t, tc.taskID); got != "started" {
				t.Fatalf("LastRunStatus = %q, want started (adopted)", got)
			}
			if markerExists(t, tc.taskID) {
				t.Fatal("adoption discharges the marker")
			}
		})
	}
}

// A held row does not hide another matched row that is the fire's settled
// product: an earlier replay that already delivered is adopted.
func TestReconcilePendingTaskFire_AnAdoptableRowWinsOverAHeldOne(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	intendedAt := time.Now().Add(-time.Minute)
	repoID := lostFire(t, "ab0r7529", repoPath, intendedAt, nil)
	if err := appendInstanceData(repoID, session.InstanceData{
		ID: "inst-ab0r7529-delivered", TaskID: "ab0r7529", Title: "nightly-delivered", Path: repoPath, Program: "claude",
		Liveness: session.LiveRunning, TaskRunActive: true,
		CreatedAt: intendedAt.Add(time.Minute), UpdatedAt: intendedAt.Add(time.Minute),
	}); err != nil {
		t.Fatalf("seed delivered row: %v", err)
	}
	fire, err := readTaskFireMarker("ab0r7529")
	if err != nil || fire == nil {
		t.Fatalf("readTaskFireMarker: %v", err)
	}

	done, err := reconcilePendingTaskFire(lastRun(t, "ab0r7529"), fire)
	if err != nil || !done {
		t.Fatalf("the delivered row is the fire's product and must be adopted; done=%v err=%v", done, err)
	}
	if got := lastRunStatus(t, "ab0r7529"); got != "started" {
		t.Fatalf("LastRunStatus = %q, want started", got)
	}
}

// (d) A held fire resolves once its row's restore settles: a rebind leaves a
// live row to adopt, and a respawn stamps TaskRunInterrupted, which delivers
// fresh exactly once.
func TestRunTask_HeldReplayResolvesWhenTheRestoreSettles(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)
	for _, tc := range []struct {
		name        string
		taskID      string
		settle      func(*session.InstanceData)
		wantCreates int
	}{
		{"rebind adopts", "ab0r752a", rebound, 0},
		{"respawn delivers fresh", "ab0r752b", respawned, 1},
		{"unverified rebind adopts", "ab0r7530", unverifiedRebind, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(*creates)
			repoID := lostFire(t, tc.taskID, repoPath, intendedAt, nil)
			requireHeld(t, runTaskDelivery(tc.taskID, task.ProjectExpectation{}, replayMarker(tc.taskID, intendedAt)))

			settleRow(t, repoID, tc.taskID, tc.settle)
			if err := runTaskDelivery(tc.taskID, task.ProjectExpectation{}, replayMarker(tc.taskID, intendedAt)); err != nil {
				t.Fatalf("the settled look must resolve the fire: %v", err)
			}
			if got := len(*creates) - before; got != tc.wantCreates {
				t.Fatalf("creates = %d, want %d", got, tc.wantCreates)
			}
			if got := lastRunStatus(t, tc.taskID); got != "started" {
				t.Fatalf("LastRunStatus = %q, want started", got)
			}
			if markerExists(t, tc.taskID) {
				t.Fatal("a resolved fire discharges its marker")
			}
		})
	}
}

// The boot replay looks again on its own while the fire is held, and stops once
// the restore settles. The delay seam stands in for the restore loop's backoff
// and settles the row during the first wait.
func TestReplayTaskFire_LooksAgainUntilTheRestoreSettles(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)
	for _, tc := range []struct {
		name        string
		taskID      string
		settle      func(*session.InstanceData)
		wantCreates int
	}{
		{"rebind adopts", "ab0r752c", rebound, 0},
		{"respawn delivers fresh", "ab0r752d", respawned, 1},
		{"unverified rebind adopts", "ab0r7531", unverifiedRebind, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(*creates)
			repoID := lostFire(t, tc.taskID, repoPath, intendedAt, nil)
			var waits []int
			orig := taskFireRecheckDelay
			taskFireRecheckDelay = func(attempt int) time.Duration {
				waits = append(waits, attempt)
				if attempt == 1 {
					settleRow(t, repoID, tc.taskID, tc.settle)
				}
				return 0
			}
			t.Cleanup(func() { taskFireRecheckDelay = orig })

			replayTaskFire(replayMarker(tc.taskID, intendedAt))
			if len(waits) != 1 {
				t.Fatalf("the replay must wait once while held and stop once settled; waited at attempts %v", waits)
			}
			if got := len(*creates) - before; got != tc.wantCreates {
				t.Fatalf("creates = %d, want %d", got, tc.wantCreates)
			}
			if markerExists(t, tc.taskID) {
				t.Fatal("a resolved fire discharges its marker")
			}
		})
	}
}

// A stop ends the wait at once and leaves the held fire for the next daemon's
// replay.
func TestReplayTaskFire_StopLeavesAHeldFireForTheNextDaemon(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)
	lostFire(t, "ab0r752e", repoPath, intendedAt, nil)
	pinDaemonDraining(t, true)
	orig := taskFireRecheckDelay
	taskFireRecheckDelay = func(int) time.Duration { return time.Hour }
	t.Cleanup(func() { taskFireRecheckDelay = orig })

	done := make(chan struct{})
	go func() { replayTaskFire(replayMarker("ab0r752e", intendedAt)); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a stopping daemon must end the held replay's wait at once")
	}
	if len(*creates) != 0 || !markerExists(t, "ab0r752e") {
		t.Fatalf("a stop delivers nothing and keeps the marker for the next daemon; creates = %d", len(*creates))
	}
}

// A held fire never stops the task firing. The next scheduled or manual fire
// delivers its own occurrence and retires the held marker, and a replay of the
// held occurrence then has nothing to deliver.
func TestRunTask_NewFireSupersedesAHeldOne(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)
	lostFire(t, "ab0r752f", repoPath, intendedAt, nil)

	if err := RunTask("ab0r752f", task.ProjectExpectation{}); err != nil {
		t.Fatalf("a new fire must not wait on a held one: %v", err)
	}
	if len(*creates) != 1 {
		t.Fatalf("the new fire delivers its own occurrence exactly once; creates = %d", len(*creates))
	}
	if got := lastRunStatus(t, "ab0r752f"); got != "started" {
		t.Fatalf("LastRunStatus = %q, want started", got)
	}
	if markerExists(t, "ab0r752f") {
		t.Fatal("the new fire's own delivery discharges its marker")
	}

	if err := runTaskDelivery("ab0r752f", task.ProjectExpectation{}, replayMarker("ab0r752f", intendedAt)); err != nil {
		t.Fatalf("replay of the superseded occurrence: %v", err)
	}
	if len(*creates) != 1 {
		t.Fatalf("nothing may deliver the superseded occurrence later as well; creates = %d", len(*creates))
	}
}

// R1 on the load path: a load whose reattach could not verify the pane's
// identity ends the run interrupted, but the row is live and nothing proves its
// agent gone. It is adopted, not run a second time. The same row Lost is held.
func TestReconcilePendingTaskFire_AnInterruptThatProvesNothing(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)

	lostFire(t, "ab0r7532", repoPath, intendedAt, unverifiedRebind)
	if err := runTaskDelivery("ab0r7532", task.ProjectExpectation{}, replayMarker("ab0r7532", intendedAt)); err != nil {
		t.Fatalf("replay runTaskDelivery: %v", err)
	}
	if len(*creates) != 0 {
		t.Fatalf("an unproven interrupt on a live row is adopted; creates = %d", len(*creates))
	}
	if got := lastRunStatus(t, "ab0r7532"); got != "started" {
		t.Fatalf("LastRunStatus = %q, want started (adopted)", got)
	}

	lostFire(t, "ab0r7533", repoPath, intendedAt, func(d *session.InstanceData) {
		unverifiedRebind(d)
		d.Liveness = session.LiveLost
	})
	requireHeld(t, runTaskDelivery("ab0r7533", task.ProjectExpectation{}, replayMarker("ab0r7533", intendedAt)))
	if len(*creates) != 0 || !markerExists(t, "ab0r7533") {
		t.Fatalf("an unproven interrupt on a Lost row is held; creates = %d", len(*creates))
	}
}

// R2: a hold lasts only while something is still settling the row. When nothing
// is (lost-restore gave up, or never retries a sandbox row whose reattach
// failed), the row is adopted at once, as it always was, and the occurrence is
// not run a second time.
func TestReconcilePendingTaskFire_AdoptsARowNothingWillSettle(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)
	settling(t, false)
	for _, tc := range []struct {
		name   string
		taskID string
		shape  func(*session.InstanceData)
	}{
		{"run in flight", "ab0r7534", nil},
		{"unproven interrupt", "ab0r7535", func(d *session.InstanceData) {
			unverifiedRebind(d)
			d.Liveness = session.LiveLost
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(*creates)
			lostFire(t, tc.taskID, repoPath, intendedAt, tc.shape)
			if err := runTaskDelivery(tc.taskID, task.ProjectExpectation{}, replayMarker(tc.taskID, intendedAt)); err != nil {
				t.Fatalf("a row nothing will settle is adopted, not held: %v", err)
			}
			if got := len(*creates) - before; got != 0 {
				t.Fatalf("nothing proves the agent gone, so nothing is delivered again; creates = %d", got)
			}
			if got := lastRunStatus(t, tc.taskID); got != "started" {
				t.Fatalf("LastRunStatus = %q, want started (adopted)", got)
			}
			if markerExists(t, tc.taskID) {
				t.Fatal("adoption discharges the marker")
			}
		})
	}

	// A proven-gone agent still delivers fresh: settling only decides a hold.
	lostFire(t, "ab0r7536", repoPath, intendedAt, proveAgentGone)
	if err := runTaskDelivery("ab0r7536", task.ProjectExpectation{}, replayMarker("ab0r7536", intendedAt)); err != nil {
		t.Fatalf("replay runTaskDelivery: %v", err)
	}
	if len(*creates) != 1 {
		t.Fatalf("a proven-gone agent's occurrence delivers once whatever settles its row; creates = %d", len(*creates))
	}
}

// R2: what the daemon answers. A row it holds Lost and will retry is settling;
// one whose restore gave up, that it holds unstarted (a sandbox whose reattach
// failed), that a successor holds under the same title, or that it does not hold
// at all, is not. A row already out of Lost in memory is settling: the record on
// disk has not caught up, and the next look reads it.
func TestManagerLostRowSettles(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	installInstantBackend(t)
	const repoID = "repo-7518"
	newLost := func(t *testing.T, title string) *session.Instance {
		t.Helper()
		inst, err := session.NewInstance(session.InstanceOptions{Title: title, TaskID: "task1", Path: t.TempDir(), Program: "claude"})
		if err != nil {
			t.Fatalf("NewInstance: %v", err)
		}
		inst.SetStartedForTest(true)
		if err := inst.Transition(session.ObserveLiveness(session.LiveLost)); err != nil {
			t.Fatalf("transition to lost: %v", err)
		}
		return inst
	}
	ask := func(t *testing.T, inst *session.Instance, row session.InstanceData) bool {
		t.Helper()
		m := &Manager{instances: map[string]*session.Instance{daemonInstanceKey(repoID, inst.Title): inst}}
		return m.lostRowSettles(repoID, &row)
	}

	t.Run("retried by lost-restore", func(t *testing.T) {
		inst := newLost(t, "retried")
		if !ask(t, inst, inst.ToInstanceData()) {
			t.Fatal("lost-restore is still retrying this row")
		}
	})
	t.Run("restore gave up", func(t *testing.T) {
		inst := newLost(t, "gave-up")
		inst.SetLostRestoreFailure(lostRestoreMaxAttempts, errors.New("agent exited at startup"))
		if ask(t, inst, inst.ToInstanceData()) {
			t.Fatal("a durable give-up means nothing will settle the row")
		}
	})
	t.Run("unstarted", func(t *testing.T) {
		inst := newLost(t, "unstarted")
		inst.SetStartedForTest(false)
		if ask(t, inst, inst.ToInstanceData()) {
			t.Fatal("lost-restore never admits an unstarted row")
		}
	})
	t.Run("restore in flight", func(t *testing.T) {
		inst := newLost(t, "restoring")
		if err := inst.Transition(session.MarkRestoring()); err != nil {
			t.Fatalf("raise the restore fence: %v", err)
		}
		if canAutoRestoreLostSession(inst.LifecycleView()) {
			t.Fatal("precondition: the restore loop refuses a row with an op in flight")
		}
		if !ask(t, inst, inst.ToInstanceData()) {
			t.Fatal("a restore in flight is settling the row; it may be about to respawn the agent")
		}
	})
	t.Run("already out of Lost in memory", func(t *testing.T) {
		inst := newLost(t, "rebound")
		row := inst.ToInstanceData()
		if err := inst.Transition(session.ObserveLiveness(session.LiveRunning)); err != nil {
			t.Fatalf("transition to running: %v", err)
		}
		if !ask(t, inst, row) {
			t.Fatal("the row settled in memory; the next look reads it from disk")
		}
	})
	t.Run("a successor under the same title", func(t *testing.T) {
		inst := newLost(t, "successor")
		row := inst.ToInstanceData()
		row.ID = "someone-else"
		if ask(t, inst, row) {
			t.Fatal("the daemon does not hold this row; another session took its title")
		}
	})
	t.Run("not held", func(t *testing.T) {
		m := &Manager{instances: map[string]*session.Instance{}}
		if m.lostRowSettles(repoID, &session.InstanceData{ID: "gone", Title: "gone"}) {
			t.Fatal("a row the daemon does not hold never settles on its own")
		}
	})
}

// holdTaskLock takes the task's flock the way a parked targeted delivery holds
// it, and returns its release.
func holdTaskLock(t *testing.T, taskID string) (release func()) {
	t.Helper()
	dir, err := config.GetConfigDir()
	if err != nil {
		t.Fatalf("GetConfigDir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "locks"), 0o755); err != nil {
		t.Fatalf("mkdir locks: %v", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "locks", "task-"+taskID+".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("open lock: %v", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("flock: %v", err)
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		})
	}
	t.Cleanup(release)
	return release
}

// R4: a look that finds the task's lock taken looks again rather than leave the
// fire to the next boot. Here the task was retargeted while its fire was held,
// so no later fire will ever reconcile its marker; a targeted delivery holds the
// lock for the first look, then the restore settles. A fire that collides with
// the held one keeps its long-standing refusal.
func TestReplayTaskFire_LooksAgainPastABusyTaskLock(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, delivers := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)
	repoID := lostFire(t, "ab0r7537", repoPath, intendedAt, nil)
	requireHeld(t, runTaskDelivery("ab0r7537", task.ProjectExpectation{}, replayMarker("ab0r7537", intendedAt)))
	target := "nightly-target"
	if _, err := task.UpdateTask("ab0r7537", task.TaskUpdate{TargetSession: &target}, task.ProjectExpectation{}); err != nil {
		t.Fatalf("retarget: %v", err)
	}

	release := holdTaskLock(t, "ab0r7537")
	err := RunTask("ab0r7537", task.ProjectExpectation{})
	if !errors.Is(err, errTaskRunActive) || err.Error() != "another run is already active for task ab0r7537" {
		t.Fatalf("a colliding fire keeps its refusal and its message; got %v", err)
	}

	var waits []int
	orig := taskFireRecheckDelay
	taskFireRecheckDelay = func(attempt int) time.Duration {
		waits = append(waits, attempt)
		switch attempt {
		case 1:
			release()
		case 2:
			settleRow(t, repoID, "ab0r7537", rebound)
		}
		return 0
	}
	t.Cleanup(func() { taskFireRecheckDelay = orig })

	replayTaskFire(replayMarker("ab0r7537", intendedAt))
	if len(waits) != 2 {
		t.Fatalf("the replay waits once past the busy lock and once while held; waited at attempts %v", waits)
	}
	if len(*creates) != 0 || len(*delivers) != 0 {
		t.Fatalf("a rebind is adopted; creates = %d, delivers = %d", len(*creates), len(*delivers))
	}
	if markerExists(t, "ab0r7537") {
		t.Fatal("the held fire resolved without waiting for the next boot")
	}
}

// Codex 4608961740 on 6c617f9d6: the replay can look while the row's restore is
// in flight. The restore runs under OpRestoring with the row still Lost, and the
// restore loop's admission refuses any op in flight, so reading admission as
// "nothing will settle it" would adopt the row mid-recovery and lose the
// occurrence if that restore then respawns. Through the daemon's own answer, the
// look holds; the restore's outcome then decides. A respawn delivers exactly
// once, and a rebind is adopted with no delivery.
func TestReplayTaskFire_HoldsThroughARestoreInFlight(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installInstantBackend(t)
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)
	for _, tc := range []struct {
		name        string
		taskID      string
		settle      func(*session.InstanceData)
		wantCreates int
	}{
		{"then respawns", "ab0r7538", respawned, 1},
		{"then rebinds", "ab0r7539", rebound, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(*creates)
			repoID := lostFire(t, tc.taskID, repoPath, intendedAt, nil)

			// The daemon holds the row Lost, with its restore in flight.
			inst, err := session.NewInstance(session.InstanceOptions{
				ID: "inst-" + tc.taskID, Title: lostRowTitle + "-" + tc.taskID, TaskID: tc.taskID, Path: t.TempDir(), Program: "claude",
			})
			if err != nil {
				t.Fatalf("NewInstance: %v", err)
			}
			inst.SetStartedForTest(true)
			if err := inst.Transition(session.ObserveLiveness(session.LiveLost)); err != nil {
				t.Fatalf("transition to lost: %v", err)
			}
			if err := inst.Transition(session.MarkRestoring()); err != nil {
				t.Fatalf("raise the restore fence: %v", err)
			}
			m := &Manager{instances: map[string]*session.Instance{daemonInstanceKey(repoID, inst.Title): inst}}
			prev := setTaskFireRowSettles(m.lostRowSettles)
			t.Cleanup(func() { setTaskFireRowSettles(prev) })

			var waits []int
			orig := taskFireRecheckDelay
			taskFireRecheckDelay = func(attempt int) time.Duration {
				waits = append(waits, attempt)
				if attempt == 1 {
					// The first look held, beside the restore. Now it lands.
					if got := len(*creates) - before; got != 0 {
						t.Fatalf("a look during the restore delivers nothing; creates = %d", got)
					}
					if !markerExists(t, tc.taskID) {
						t.Fatal("a look during the restore keeps the marker; adopting it there loses the occurrence to a respawn")
					}
					if err := inst.Transition(session.ConfirmLive()); err != nil {
						t.Fatalf("confirm the restore live: %v", err)
					}
					settleRow(t, repoID, tc.taskID, tc.settle)
				}
				return 0
			}
			t.Cleanup(func() { taskFireRecheckDelay = orig })

			replayTaskFire(replayMarker(tc.taskID, intendedAt))
			if len(waits) != 1 {
				t.Fatalf("the replay holds once, through the restore, then resolves; waited at attempts %v", waits)
			}
			if got := len(*creates) - before; got != tc.wantCreates {
				t.Fatalf("creates = %d, want %d", got, tc.wantCreates)
			}
			if markerExists(t, tc.taskID) {
				t.Fatal("the resolved fire discharges its marker")
			}
		})
	}
}

// Codex 4609079862 on 50f3e13c8: a run interrupted without proof (an earlier
// unverified reattach) whose row a later load parked Lost with its agent proven
// gone. The loader's proof covers it: tmux confirmed the session absent, so the
// prompted process is gone, and the occurrence delivers exactly once. That holds
// whether or not anything is still settling the row.
func TestRunTask_ALoadsProofCoversAnInterruptedRun(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)
	for _, tc := range []struct {
		name    string
		taskID  string
		settles bool
	}{
		{"its restore still retrying", "ab0r753a", true},
		{"its restore gave up", "ab0r753b", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settling(t, tc.settles)
			before := len(*creates)
			lostFire(t, tc.taskID, repoPath, intendedAt, func(d *session.InstanceData) {
				unverifiedRebind(d)
				d.Liveness, d.LostAgentGone = session.LiveLost, true
			})
			if err := runTaskDelivery(tc.taskID, task.ProjectExpectation{}, replayMarker(tc.taskID, intendedAt)); err != nil {
				t.Fatalf("a proven-gone agent's occurrence is owed, not held: %v", err)
			}
			if got := len(*creates) - before; got != 1 {
				t.Fatalf("the prompted process is proven gone, so the occurrence delivers exactly once; creates = %d", got)
			}
			if markerExists(t, tc.taskID) {
				t.Fatal("the fresh delivery discharges the marker")
			}
		})
	}
}

// deleteRow removes a persisted row the way a completed kill does.
func deleteRow(t *testing.T, repoID, id string) {
	t.Helper()
	if err := config.UpdateRepoInstances(repoID, func(raw json.RawMessage) (json.RawMessage, error) {
		var rows []session.InstanceData
		if err := json.Unmarshal(raw, &rows); err != nil {
			return nil, err
		}
		kept := rows[:0]
		for _, r := range rows {
			if r.ID != id {
				kept = append(kept, r)
			}
		}
		return json.Marshal(kept)
	}); err != nil {
		t.Fatalf("delete row %s: %v", id, err)
	}
}

// Re-review R1: a fire held on a persisted row is consumed, never delivered
// again, when that row is killed. A kill still in flight leaves its tombstone,
// which retained-failure precedence already consumes. A completed kill deletes
// the row, so the marker remembers which row it was held on, and the next look
// finds it gone.
func TestRunTask_AHeldFireWhoseSessionIsKilledIsConsumed(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)
	for _, tc := range []struct {
		name       string
		taskID     string
		kill       func(t *testing.T, repoID, taskID string)
		wantStatus string
	}{
		{"the kill completes", "ab0r753c", func(t *testing.T, repoID, taskID string) {
			deleteRow(t, repoID, "inst-"+taskID)
		}, taskStatusAbortedHeldSessionRemoved},
		{"the kill is still a tombstone", "ab0r753d", func(t *testing.T, repoID, taskID string) {
			settleRow(t, repoID, taskID, func(d *session.InstanceData) { d.UserKilled = true })
		}, taskStatusAbortedShutdown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(*creates)
			repoID := lostFire(t, tc.taskID, repoPath, intendedAt, nil)
			requireHeld(t, runTaskDelivery(tc.taskID, task.ProjectExpectation{}, replayMarker(tc.taskID, intendedAt)))
			if m, err := readTaskFireMarker(tc.taskID); err != nil || m == nil || m.HeldInstanceID != "inst-"+tc.taskID {
				t.Fatalf("the marker must remember the row it was held on; got %+v (err %v)", m, err)
			}

			tc.kill(t, repoID, tc.taskID)
			if err := runTaskDelivery(tc.taskID, task.ProjectExpectation{}, replayMarker(tc.taskID, intendedAt)); err != nil {
				t.Fatalf("the look after the kill: %v", err)
			}
			if got := len(*creates) - before; got != 0 {
				t.Fatalf("the user killed the run the occurrence went to; it must not run again; creates = %d", got)
			}
			if got := lastRunStatus(t, tc.taskID); got != tc.wantStatus {
				t.Fatalf("LastRunStatus = %q, want %q", got, tc.wantStatus)
			}
			if markerExists(t, tc.taskID) {
				t.Fatal("the consumed fire discharges its marker")
			}
		})
	}
}

// The same kill landing between two looks of the boot replay.
func TestReplayTaskFire_AKillBetweenLooksConsumesTheFire(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)
	repoID := lostFire(t, "ab0r7540", repoPath, intendedAt, nil)
	var waits []int
	orig := taskFireRecheckDelay
	taskFireRecheckDelay = func(attempt int) time.Duration {
		waits = append(waits, attempt)
		if attempt == 1 {
			deleteRow(t, repoID, "inst-ab0r7540")
		}
		return 0
	}
	t.Cleanup(func() { taskFireRecheckDelay = orig })

	replayTaskFire(replayMarker("ab0r7540", intendedAt))
	if len(waits) != 1 {
		t.Fatalf("the replay holds once, then the kill consumes the fire; waited at attempts %v", waits)
	}
	if len(*creates) != 0 {
		t.Fatalf("hold, kill completes, look: zero sessions; creates = %d", len(*creates))
	}
	if got := lastRunStatus(t, "ab0r7540"); got != taskStatusAbortedHeldSessionRemoved {
		t.Fatalf("LastRunStatus = %q, want %q", got, taskStatusAbortedHeldSessionRemoved)
	}
	if markerExists(t, "ab0r7540") {
		t.Fatal("the consumed fire discharges its marker")
	}
}

// Re-review R2: no sandbox restore can prove its agent gone, so a sandbox row is
// never held: a hold could only end in adoption, later. It is adopted at once,
// as on master, even while something is still settling it.
func TestReconcilePendingTaskFire_AdoptsASandboxRowAtOnce(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)
	settling(t, true)
	for _, tc := range []struct {
		name   string
		taskID string
		shape  func(*session.InstanceData)
	}{
		{"run in flight", "ab0r7541", func(d *session.InstanceData) { d.BackendType = "docker" }},
		{"unproven interrupt", "ab0r7542", func(d *session.InstanceData) {
			unverifiedRebind(d)
			d.Liveness, d.BackendType = session.LiveLost, "docker"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !session.IsSandboxBackendType("docker") {
				t.Fatal("precondition: docker is a sandbox backend")
			}
			before := len(*creates)
			lostFire(t, tc.taskID, repoPath, intendedAt, tc.shape)
			if err := runTaskDelivery(tc.taskID, task.ProjectExpectation{}, replayMarker(tc.taskID, intendedAt)); err != nil {
				t.Fatalf("a sandbox row is adopted, not held: %v", err)
			}
			if got := len(*creates) - before; got != 0 {
				t.Fatalf("nothing proves the agent gone, so nothing is delivered again; creates = %d", got)
			}
			if got := lastRunStatus(t, tc.taskID); got != "started" {
				t.Fatalf("LastRunStatus = %q, want started (adopted)", got)
			}
			if markerExists(t, tc.taskID) {
				t.Fatal("adoption discharges the marker")
			}
		})
	}
}

// A row on disk but not materialized into m.instances this boot — its repo is in
// the skip set because its rows failed to load — is still settling: the row may
// materialize on a later poll, and its own restore then decides the fire. A row
// whose repo is NOT in the skip set was genuinely deleted, so nothing will
// settle it. The skip set is what distinguishes "not yet materialized" from
// "nothing will ever settle it" (#7518).
func TestManagerLostRowSettles_BootUnmaterializedRowInSkippedRepo(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	const repoID = "repo-7550"
	row := session.InstanceData{ID: "inst-1", Title: "nightly", Liveness: session.LiveLost, TaskRunActive: true}

	t.Run("repo in skip set (row not materialized)", func(t *testing.T) {
		m := &Manager{
			instances:    map[string]*session.Instance{},
			skippedRepos: []SkippedRepo{{RepoID: repoID, Reason: SkippedRepoReasonRowsFailedToLoad, FailedRows: 1}},
		}
		if !m.lostRowSettles(repoID, &row) {
			t.Fatal("a row on disk but not materialized this boot is still settling: the boot recorded the repo as rows-failed, so the row may yet load")
		}
	})
	t.Run("repo not in skip set (row genuinely absent)", func(t *testing.T) {
		m := &Manager{instances: map[string]*session.Instance{}}
		if m.lostRowSettles(repoID, &row) {
			t.Fatal("a row the daemon does not hold and whose repo is not skipped was genuinely deleted; nothing will settle it")
		}
	})
	t.Run("corrupted repo in skip set (file later repaired)", func(t *testing.T) {
		m := &Manager{
			instances:    map[string]*session.Instance{},
			skippedRepos: []SkippedRepo{{RepoID: repoID, Reason: SkippedRepoReasonCorruptedInstancesJSON}},
		}
		if !m.lostRowSettles(repoID, &row) {
			t.Fatal("a row from a repo the boot could not load — for any skip reason — is still settling, not adopted for nothing")
		}
	})
}

// The boot-materialization-failure case the bug report describes: a matched Lost
// row is on disk but never entered m.instances because this boot failed to load
// it (the repo is in the skip set). Without consulting the skip set,
// lostRowSettles would answer "not held → not settling" and the reconcile would
// adopt the row, clearing the marker and consuming the occurrence for nothing.
// The fix holds the fire instead, preserving the marker until the row
// materializes and its restore settles (#7518).
func TestReconcilePendingTaskFire_HoldsALostRowOnDiskButAbsentFromManagerMap(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)
	repoID := lostFire(t, "ab0r7551", repoPath, intendedAt, nil)

	m := &Manager{
		instances:    map[string]*session.Instance{},
		skippedRepos: []SkippedRepo{{RepoID: repoID, Reason: SkippedRepoReasonRowsFailedToLoad, FailedRows: 1}},
	}
	prev := setTaskFireRowSettles(m.lostRowSettles)
	t.Cleanup(func() { setTaskFireRowSettles(prev) })

	fire, err := readTaskFireMarker("ab0r7551")
	if err != nil || fire == nil {
		t.Fatalf("readTaskFireMarker: %v (marker=%v)", err, fire)
	}
	done, err := reconcilePendingTaskFire(lastRun(t, "ab0r7551"), fire)
	requireHeld(t, err)
	if done || !markerExists(t, "ab0r7551") {
		t.Fatalf("the fire must be held: the row is on disk but not materialized; done=%v", done)
	}
	if len(*creates) != 0 {
		t.Fatalf("a held fire delivers nothing; creates = %d", len(*creates))
	}
}

// End-to-end: the boot replay holds a fire whose matched Lost row is on disk but
// absent from the manager's map because the boot failed to materialize it. The
// marker survives and nothing is delivered, so the occurrence is not consumed
// for nothing. The control case — same disk state but the repo is not in the
// skip set — adopts the row as before, since nothing will settle it.
func TestRunTask_ReplayHoldsALostRowAbsentFromManagerMap(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)

	for _, tc := range []struct {
		name       string
		taskID     string
		skipped    bool
		wantHeld   bool
		wantStatus string
	}{
		{"repo skipped (boot materialization failed)", "ab0r7552", true, true, taskStatusHeldPrefix},
		{"repo not skipped (row genuinely absent)", "ab0r7553", false, false, "started"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoID := lostFire(t, tc.taskID, repoPath, intendedAt, nil)
			var skip []SkippedRepo
			if tc.skipped {
				skip = []SkippedRepo{{RepoID: repoID, Reason: SkippedRepoReasonRowsFailedToLoad, FailedRows: 1}}
			}
			m := &Manager{
				instances:    map[string]*session.Instance{},
				skippedRepos: skip,
			}
			prev := setTaskFireRowSettles(m.lostRowSettles)
			t.Cleanup(func() { setTaskFireRowSettles(prev) })

			before := len(*creates)
			err := runTaskDelivery(tc.taskID, task.ProjectExpectation{}, replayMarker(tc.taskID, intendedAt))
			if tc.wantHeld {
				requireHeld(t, err)
				if !markerExists(t, tc.taskID) {
					t.Fatal("a held fire keeps its marker: the occurrence is still owed")
				}
				if got := len(*creates) - before; got != 0 {
					t.Fatalf("a held fire delivers nothing; creates = %d", got)
				}
				if got := lastRunStatus(t, tc.taskID); !strings.HasPrefix(got, tc.wantStatus) {
					t.Fatalf("LastRunStatus = %q, want prefix %q", got, tc.wantStatus)
				}
			} else {
				if err != nil {
					t.Fatalf("the row is genuinely absent and should be adopted: %v", err)
				}
				if markerExists(t, tc.taskID) {
					t.Fatal("adoption discharges the marker")
				}
				if got := len(*creates) - before; got != 0 {
					t.Fatalf("nothing proves the agent gone, so nothing is delivered again; creates = %d", got)
				}
				if got := lastRunStatus(t, tc.taskID); got != tc.wantStatus {
					t.Fatalf("LastRunStatus = %q, want %q", got, tc.wantStatus)
				}
			}
		})
	}
}

// A held fire whose row was absent from the manager's map (boot materialization
// failed) resolves once the row's restore settles on disk, exactly like a held
// fire whose row was in the map all along. The marker survives the
// unmaterialized hold, and a later look — after the restore rebinds — adopts
// the live row.
func TestReplayTaskFire_HoldsThroughUnmaterializedRowThenResolves(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupTaskRepo(t)
	creates, _ := stubTaskDelivery(t)
	intendedAt := time.Now().Add(-time.Minute)
	repoID := lostFire(t, "ab0r7554", repoPath, intendedAt, nil)

	m := &Manager{
		instances:    map[string]*session.Instance{},
		skippedRepos: []SkippedRepo{{RepoID: repoID, Reason: SkippedRepoReasonRowsFailedToLoad, FailedRows: 1}},
	}
	prev := setTaskFireRowSettles(m.lostRowSettles)
	t.Cleanup(func() { setTaskFireRowSettles(prev) })

	var waits []int
	orig := taskFireRecheckDelay
	taskFireRecheckDelay = func(attempt int) time.Duration {
		waits = append(waits, attempt)
		if attempt == 1 {
			if got := len(*creates); got != 0 {
				t.Fatalf("a look while the row is unmaterialized delivers nothing; creates = %d", got)
			}
			if !markerExists(t, "ab0r7554") {
				t.Fatal("a look while the row is unmaterialized keeps the marker")
			}
			// The row's restore settles on disk (rebind), and the repo is no
			// longer skipped: its rows all loaded on the poll that materialized
			// it.
			settleRow(t, repoID, "ab0r7554", rebound)
			m.mu.Lock()
			m.skippedRepos = nil
			m.mu.Unlock()
		}
		return 0
	}
	t.Cleanup(func() { taskFireRecheckDelay = orig })

	before := len(*creates)
	replayTaskFire(replayMarker("ab0r7554", intendedAt))
	if len(waits) != 1 {
		t.Fatalf("the replay holds once (unmaterialized), then resolves once the row loads and rebinds; waited at attempts %v", waits)
	}
	if got := len(*creates) - before; got != 0 {
		t.Fatalf("a rebind is adopted, not delivered; creates = %d", got)
	}
	if markerExists(t, "ab0r7554") {
		t.Fatal("the resolved fire discharges its marker")
	}
	if got := lastRunStatus(t, "ab0r7554"); got != "started" {
		t.Fatalf("LastRunStatus = %q, want started (adopted after rebind)", got)
	}
}
