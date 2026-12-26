package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/sachiniyer/agent-factory/task"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// daemonCalls tracks stubbed invocations of the daemon task RPCs so tests can
// assert that task CRUD dispatches to the daemon (#1029 PR 3) without dialing —
// or spawning — a real daemon. Task writes are now daemon-owned: the CLI sends
// the write to the daemon, which persists tasks.json and reloads its own
// scheduler/watchers in-process, so `writes` counts successful add/update/remove
// RPC dispatches (each of which subsumes the old separate reload poke).
type daemonCalls struct {
	writes     int
	addErr     error
	updateErr  error
	removeErr  error
	triggered  []string
	restarted  []string
	restartErr error
	runErr     error
	// lastUpdate records the field-level patch the CLI sent on the most recent
	// UpdateTask dispatch (#1700), so tests can assert `af tasks update` ships
	// ONLY the flags the user passed and never a full-struct copy.
	lastUpdate task.TaskUpdate
	// lastExpect records the project expectation the CLI sent on the most recent
	// mutating dispatch, so tests can assert the client-side scope check is
	// carried to the daemon rather than dropped (#1893 review). A dropped
	// expectation is invisible on the happy path and silently reopens the race.
	lastExpect task.ProjectExpectation
}

// stubDaemon swaps the daemon task-RPC indirections for in-memory stubs and
// restores them on test cleanup. The write stubs perform the REAL disk write
// (task.AddTask/UpdateTask/RemoveTask) so the tests' on-disk assertions
// (task.LoadTasks/GetTask) still hold exactly as they did when the CLI wrote
// disk directly — the behavior under test is only that the write now dispatches
// through the daemon RPC. Injecting an *Err short-circuits before the write to
// model an RPC failure. The read stub defaults to ErrDaemonUnavailable so
// list/get fall back to the disk the tests seed; read-path tests override it.
func stubDaemon(t *testing.T) *daemonCalls {
	t.Helper()
	// See useTempConfig: an af-pane test run carries a resolvable caller.
	t.Setenv("TMUX", "")
	// The stubs intercept the LOCAL control-socket indirections only; a remote
	// target bypasses them, so an ambient AF_DAEMON_URL would silently change
	// the route under test.
	localTarget(t)
	calls := &daemonCalls{}

	origAdd := daemonAddTask
	origUpdate := daemonUpdateTask
	origRemove := daemonRemoveTask
	origRestart := daemonRestartTask
	origTrigger := daemonTriggerTask
	origList := daemonListTasksNoSpawn

	daemonAddTask = func(tk task.Task, _ task.Actor, _ string) error {
		if calls.addErr != nil {
			return calls.addErr
		}
		if err := task.AddTask(tk); err != nil {
			return err
		}
		calls.writes++
		return nil
	}
	daemonUpdateTask = func(id string, update task.TaskUpdate, expect task.ProjectExpectation, _ task.Actor) (task.Task, error) {
		calls.lastExpect = expect
		if calls.updateErr != nil {
			return task.Task{}, calls.updateErr
		}
		merged, err := task.UpdateTask(id, update, expect)
		if err != nil {
			return task.Task{}, err
		}
		calls.writes++
		calls.lastUpdate = update
		return merged, nil
	}
	daemonRemoveTask = func(id string, expect task.ProjectExpectation) error {
		calls.lastExpect = expect
		if calls.removeErr != nil {
			return calls.removeErr
		}
		if err := task.RemoveTask(id, expect); err != nil {
			return err
		}
		calls.writes++
		return nil
	}
	daemonRestartTask = func(id string, expect task.ProjectExpectation) error {
		calls.restarted = append(calls.restarted, id)
		calls.lastExpect = expect
		return calls.restartErr
	}
	daemonTriggerTask = func(id string, expect task.ProjectExpectation, _ task.Actor) error {
		calls.triggered = append(calls.triggered, id)
		calls.lastExpect = expect
		return calls.runErr
	}
	daemonListTasksNoSpawn = func() ([]task.Task, error) {
		return nil, daemon.ErrDaemonUnavailable
	}
	t.Cleanup(func() {
		daemonAddTask = origAdd
		daemonUpdateTask = origUpdate
		daemonRemoveTask = origRemove
		daemonRestartTask = origRestart
		daemonTriggerTask = origTrigger
		daemonListTasksNoSpawn = origList
	})
	return calls
}

// useTempConfig redirects AGENT_FACTORY_HOME to a temp dir so task
// persistence is isolated per-test. TMUX is cleared too: a test run inside
// an af pane would otherwise carry the caller's pane identity, and the
// session claim `tasks add` now sends (#8235 PR 3) resolves it — or refuses
// — against the test's empty daemon home.
func useTempConfig(t *testing.T) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	t.Setenv("TMUX", "")
	// The temp home isolates the saved target; the flag/env spellings need an
	// explicit pin or an ambient AF_DAEMON_URL turns the local-socket tests
	// into remote dials.
	localTarget(t)
}

// resetUpdateFlags clears the package-level update flag variables so
// tests don't leak state into each other.
func resetUpdateFlags(t *testing.T) {
	t.Helper()
	reset := func() {
		taskUpdateNameFlag = ""
		taskUpdatePromptFlag = ""
		taskUpdatePromptFileFlag = ""
		tasksUpdateCmd.Flags().Lookup("prompt-file").Changed = false
		tasksUpdateCmd.Flags().Lookup("prompt").Changed = false
		taskUpdateCronFlag = ""
		taskUpdateWatchCmdFlag = ""
		taskUpdateTargetSessionFlag = ""
		taskUpdateMaxConcurrentRunsFlag = 0
		taskUpdateProjectPathFlag = ""
		taskUpdateEnabledFlag = ""
		taskUpdateProgramFlag = ""
		// --target-session, --max-concurrent-runs, and --project-path use
		// Changed() semantics (zero values are either meaningful or invalid), so
		// the cobra-level Changed markers must reset too.
		tasksUpdateCmd.Flags().Lookup("target-session").Changed = false
		tasksUpdateCmd.Flags().Lookup("max-concurrent-runs").Changed = false
		tasksUpdateCmd.Flags().Lookup("project-path").Changed = false
	}
	t.Cleanup(reset)
	reset()
}

// resetAddFlags clears the package-level add flag variables so tests don't
// leak state into each other.
func resetAddFlags(t *testing.T) {
	t.Helper()
	reset := func() {
		taskAddNameFlag = ""
		taskAddPromptFlag = ""
		taskAddCronFlag = ""
		taskAddWatchCmdFlag = ""
		taskAddTargetSessionFlag = ""
		taskAddMaxConcurrentRunsFlag = 0
		taskAddProgramFlag = ""
		repoFlag = ""
	}
	t.Cleanup(reset)
	reset()
}

// captureStdout redirects os.Stdout while fn runs and returns what jsonOut
// printed, so a test can assert on the command's JSON output.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	orig := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	fn()

	require.NoError(t, w.Close())
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(data)
}

// seedTask persists a single task for update tests.
func seedTask(t *testing.T, tsk task.Task) {
	t.Helper()
	require.NoError(t, task.AddTask(tsk))
}

// setupAddRepo creates a throwaway git repo so resolveRepo() inside
// tasksAddCmd succeeds. Returns the repo's CANONICAL path.
//
// Canonicalized because of the #1918 class: production resolves a repo path to
// its physical location (config.resolveMainRepoRoot shells out to `git rev-parse
// --show-toplevel`), so a helper handing out an unresolved path makes every
// assertion about a path derived from it compare /var/… against /private/var/…
// on macOS, where t.TempDir() sits under a symlinked /var. The resolved spelling
// is the one production reports, so hand that out and the class cannot recur
// through this helper — the same reasoning as testguard.SocketTempDir, and what
// mkRepo already does. A no-op on Linux, which is exactly why this hid.
//
// repoFlag deliberately keeps the UNRESOLVED path: passing a symlinked --repo is
// a real thing users do, and resolving it is the command's job to demonstrate.
func setupAddRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	real := initRepoAt(t, repo)
	repoFlag = repo
	return real
}

// initRepoAt creates a git repository at an exact path — including one whose
// directory name carries leading or trailing whitespace — and returns its
// symlink-resolved location.
func initRepoAt(t *testing.T, repo string) string {
	t.Helper()
	require.NoError(t, exec.Command("git", "init", repo).Run(), "git init")
	require.NoError(t, exec.Command("git", "-C", repo, "config", "user.email", "test@example.com").Run())
	require.NoError(t, exec.Command("git", "-C", repo, "config", "user.name", "Test User").Run())
	require.NoError(t, exec.Command("git", "-C", repo, "commit", "--allow-empty", "-m", "init").Run())
	real, err := filepath.EvalSymlinks(repo)
	require.NoError(t, err)
	return real
}

func TestTasksAdd_PersistsTaskViaDaemon(t *testing.T) {
	useTempConfig(t)
	resetAddFlags(t)
	calls := stubDaemon(t)
	repo := setupAddRepo(t)

	taskAddNameFlag = "nightly"
	taskAddPromptFlag = "do the nightly sweep"
	taskAddCronFlag = "0 3 * * *"
	taskAddProgramFlag = tmux.ProgramAmp

	err := tasksAddCmd.RunE(tasksAddCmd, nil)
	require.NoError(t, err)

	tasks, err := task.LoadTasks()
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	assert.Equal(t, "nightly", tasks[0].Name)
	assert.True(t, tasks[0].Enabled)
	assert.Equal(t, tmux.ProgramAmp, tasks[0].Program)
	resolvedRepo, err := filepath.EvalSymlinks(repo)
	require.NoError(t, err)
	resolvedProject, err := filepath.EvalSymlinks(tasks[0].ProjectPath)
	require.NoError(t, err)
	assert.Equal(t, resolvedRepo, resolvedProject)

	assert.Equal(t, 1, calls.writes, "add must dispatch the write to the daemon")
}

// TestTasksAdd_DaemonWriteFailureFailsAdd pins the daemon-owned-write contract
// (#1029 PR 3): the daemon is now the sole task writer, so a failed AddTask RPC
// fails the CLI command — there is no client-side disk write to fall back to.
// This replaces the old eventual-consistency "failed reload poke is fine" test,
// which no longer applies now that the write itself goes through the daemon.
func TestTasksAdd_DaemonWriteFailureFailsAdd(t *testing.T) {
	useTempConfig(t)
	resetAddFlags(t)
	calls := stubDaemon(t)
	calls.addErr = errors.New("simulated daemon RPC failure")
	setupAddRepo(t)

	taskAddNameFlag = "rpc-fail"
	taskAddPromptFlag = "p"
	taskAddCronFlag = "0 9 * * *"
	taskAddProgramFlag = "claude"

	err := tasksAddCmd.RunE(tasksAddCmd, nil)
	require.Error(t, err, "a failed daemon write RPC must fail the add")
	assert.Contains(t, err.Error(), "failed to add task")
	assert.Zero(t, calls.writes, "no successful write is recorded when the RPC fails")
}

func TestTasksAdd_CommittedReloadFailureIsNotRetryable(t *testing.T) {
	useTempConfig(t)
	resetAddFlags(t)
	stubDaemon(t)
	repo := setupAddRepo(t)

	daemonAddTask = func(tk task.Task, _ task.Actor, _ string) error {
		require.NoError(t, task.AddTask(tk))
		return committedTaskMutationTestError{}
	}
	taskAddNameFlag = "committed-add"
	taskAddPromptFlag = "p"
	taskAddCronFlag = "0 9 * * *"
	taskAddProgramFlag = "claude"

	err := tasksAddCmd.RunE(tasksAddCmd, nil)
	require.NoError(t, err, "a durable add must not be reported as a retryable command failure")
	tasks, err := task.LoadTasks()
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	assert.Equal(t, "committed-add", tasks[0].Name)
	assert.Equal(t, repo, tasks[0].ProjectPath)
}

// TestTasksAdd_RejectsEmptyPrompt is the regression guard for #517: Cobra's
// MarkFlagRequired only checks flag presence, so --prompt "" (or
// whitespace-only) used to slip through and create a task that no-ops when
// triggered.
func TestTasksAdd_RejectsEmptyPrompt(t *testing.T) {
	for _, prompt := range []string{"", "   ", "\t\n"} {
		t.Run(fmt.Sprintf("prompt=%q", prompt), func(t *testing.T) {
			useTempConfig(t)
			resetAddFlags(t)
			calls := stubDaemon(t)
			setupAddRepo(t)

			taskAddNameFlag = "blank"
			taskAddPromptFlag = prompt
			taskAddCronFlag = "0 9 * * *"
			taskAddProgramFlag = "claude"

			err := tasksAddCmd.RunE(tasksAddCmd, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "prompt must be non-empty")

			assert.Zero(t, calls.writes, "no daemon write is dispatched when validation fails")

			tasks, err := task.LoadTasks()
			require.NoError(t, err)
			assert.Empty(t, tasks, "no task record must be persisted when prompt fails validation")
		})
	}
}

func TestTasksAdd_RejectsInvalidCron(t *testing.T) {
	useTempConfig(t)
	resetAddFlags(t)
	calls := stubDaemon(t)
	setupAddRepo(t)

	taskAddNameFlag = "badcron"
	taskAddPromptFlag = "p"
	taskAddCronFlag = "61 * * * *"
	taskAddProgramFlag = "claude"

	err := tasksAddCmd.RunE(tasksAddCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid cron expression")
	assert.Zero(t, calls.writes)
}

// TestTasksAdd_InvalidRepoNamesPathNotRequired is half of the #892 regression:
// when --repo is provided but points at a non-git directory, the error must name
// the offending path and must NOT claim "--repo is required" — the user did
// provide it. Previously every resolveRepo() failure was relabeled "required",
// contradicting the user's own command.
func TestTasksAdd_InvalidRepoNamesPathNotRequired(t *testing.T) {
	useTempConfig(t)
	resetAddFlags(t)
	calls := stubDaemon(t)

	// An existing directory that is not a git repository.
	notARepo := t.TempDir()
	repoFlag = notARepo

	taskAddNameFlag = "x"
	taskAddPromptFlag = "do it"
	taskAddCronFlag = "0 9 * * *"
	taskAddProgramFlag = "claude"

	err := tasksAddCmd.RunE(tasksAddCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), notARepo, "error must name the invalid --repo path")
	assert.Contains(t, err.Error(), "not a valid git repository")
	assert.NotContains(t, err.Error(), "--repo is required", "must not claim --repo is missing when it was provided")
	assert.Zero(t, calls.writes, "no daemon write is dispatched when repo resolution fails")
}

// TestTasksAdd_AbsentRepoInNonRepoCwdSaysRequired is the other half of #892:
// with no --repo and a cwd that is not a git repo, the error must report that
// --repo is required (the only case where that wording is accurate).
func TestTasksAdd_AbsentRepoInNonRepoCwdSaysRequired(t *testing.T) {
	useTempConfig(t)
	resetAddFlags(t) // leaves repoFlag = ""
	stubDaemon(t)

	// cwd must be outside any git repo so CurrentRepo() fails.
	t.Chdir(t.TempDir())

	taskAddNameFlag = "x"
	taskAddPromptFlag = "do it"
	taskAddCronFlag = "0 9 * * *"
	taskAddProgramFlag = "claude"

	err := tasksAddCmd.RunE(tasksAddCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--repo is required")
}

func TestTasksUpdate_DisablePersistsViaDaemon(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	calls := stubDaemon(t)

	seedTask(t, task.Task{ID: "t1", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})

	taskUpdateEnabledFlag = "false"
	err := tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"t1"})
	require.NoError(t, err)

	got, err := task.GetTask("t1")
	require.NoError(t, err)
	assert.False(t, got.Enabled)
	assert.Equal(t, 1, calls.writes, "update must dispatch the write to the daemon")
}

func TestTasksUpdate_CommittedReadbackFailureIsNotRetryable(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	stubDaemon(t)

	seedTask(t, task.Task{ID: "committed-update", Name: "before", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})
	taskUpdateNameFlag = "after"
	daemonUpdateTask = func(id string, update task.TaskUpdate, expect task.ProjectExpectation, _ task.Actor) (task.Task, error) {
		_, err := task.UpdateTask(id, update, expect)
		require.NoError(t, err)
		// Model another client removing the task after this update committed but
		// before the CLI's post-error readback. The update outcome is still known:
		// retrying it would be wrong even though its final value is no longer readable.
		require.NoError(t, task.RemoveTask(id, expect))
		return task.Task{}, committedTaskMutationTestError{}
	}

	var runErr error
	stdout := captureStdout(t, func() {
		runErr = tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"committed-update"})
	})
	require.NoError(t, runErr, "a committed update must remain successful when its follow-up readback is inconclusive")

	var result struct {
		ID                string `json:"id"`
		MutationCommitted bool   `json:"mutation_committed"`
		ValueReadBack     bool   `json:"value_read_back"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &result), "the degraded success path must still emit valid JSON")
	assert.Equal(t, "committed-update", result.ID)
	assert.True(t, result.MutationCommitted)
	assert.False(t, result.ValueReadBack)
}

func TestTasksUpdate_SwitchWatchToCronAndDisableWithoutPrompt(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	calls := stubDaemon(t)

	seedTask(t, task.Task{
		ID:       "watch1437",
		Name:     "watch",
		WatchCmd: "tail -f events.log",
		Enabled:  true,
	})

	taskUpdateCronFlag = "30 6 * * 1"
	taskUpdateEnabledFlag = "false"
	err := tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"watch1437"})
	require.NoError(t, err)

	got, err := task.GetTask("watch1437")
	require.NoError(t, err)
	assert.Equal(t, "30 6 * * 1", got.CronExpr)
	assert.Empty(t, got.WatchCmd)
	assert.Empty(t, got.Prompt)
	assert.False(t, got.Enabled)
	assert.Equal(t, 1, calls.writes)
}

func TestTasksUpdate_CronChangePersistsViaDaemon(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	calls := stubDaemon(t)

	seedTask(t, task.Task{ID: "t2", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})

	taskUpdateCronFlag = "30 6 * * 1"
	err := tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"t2"})
	require.NoError(t, err)

	got, err := task.GetTask("t2")
	require.NoError(t, err)
	assert.Equal(t, "30 6 * * 1", got.CronExpr)
	assert.Equal(t, 1, calls.writes)
}

func TestTasksUpdate_RejectsInvalidCron(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	calls := stubDaemon(t)

	seedTask(t, task.Task{ID: "t3", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})

	taskUpdateCronFlag = "not a cron"
	err := tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"t3"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid cron expression")

	got, err := task.GetTask("t3")
	require.NoError(t, err)
	assert.Equal(t, "0 9 * * *", got.CronExpr, "cron must remain unchanged on validation failure")
	assert.Zero(t, calls.writes)
}

func TestTasksUpdate_RejectsEmptyPrompt(t *testing.T) {
	for _, prompt := range []string{"   ", "\t\n"} {
		t.Run(fmt.Sprintf("prompt=%q", prompt), func(t *testing.T) {
			useTempConfig(t)
			resetUpdateFlags(t)
			calls := stubDaemon(t)

			seedTask(t, task.Task{
				ID:       "t-whitespace",
				Name:     "test",
				Prompt:   "valid prompt",
				CronExpr: "0 9 * * *",
				Enabled:  true,
			})

			taskUpdatePromptFlag = prompt
			err := tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"t-whitespace"})

			require.Error(t, err, "whitespace-only prompt should be rejected")
			assert.Contains(t, err.Error(), "prompt must be non-empty")

			got, err := task.GetTask("t-whitespace")
			require.NoError(t, err)
			assert.Equal(t, "valid prompt", got.Prompt, "prompt should remain unchanged")
			assert.Zero(t, calls.writes)
		})
	}
}

func TestTasksUpdate_RejectsBlankWatchCmd(t *testing.T) {
	// Whitespace-only --watch-cmd used to pass the != "" presence check,
	// trim to "", and silently clear BOTH triggers. On disabled tasks
	// ValidateTrigger tolerates the no-trigger draft state, so the wipe
	// persisted with no error (#814).
	for _, enabled := range []bool{true, false} {
		for _, watch := range []string{"   ", "\t\n"} {
			t.Run(fmt.Sprintf("enabled=%v/watch=%q", enabled, watch), func(t *testing.T) {
				useTempConfig(t)
				resetUpdateFlags(t)
				calls := stubDaemon(t)

				seedTask(t, task.Task{
					ID:       "wb1",
					Name:     "nightly",
					Prompt:   "sweep",
					CronExpr: "0 3 * * *",
					Enabled:  enabled,
				})

				taskUpdateWatchCmdFlag = watch
				err := tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"wb1"})

				require.Error(t, err, "blank watch-cmd must be rejected")
				assert.Contains(t, err.Error(), "watch-cmd must be non-empty")

				got, err := task.GetTask("wb1")
				require.NoError(t, err)
				assert.Equal(t, "0 3 * * *", got.CronExpr, "existing trigger must survive a rejected update")
				assert.Empty(t, got.WatchCmd)
				assert.Zero(t, calls.writes)
			})
		}
	}
}

func TestTasksUpdate_RejectsBlankCron(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		for _, cron := range []string{"   ", "\t\n"} {
			t.Run(fmt.Sprintf("enabled=%v/cron=%q", enabled, cron), func(t *testing.T) {
				useTempConfig(t)
				resetUpdateFlags(t)
				calls := stubDaemon(t)

				seedTask(t, task.Task{
					ID:       "cb1",
					Name:     "log watch",
					WatchCmd: "tail -f errors.log",
					Enabled:  enabled,
				})

				taskUpdateCronFlag = cron
				err := tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"cb1"})

				require.Error(t, err, "blank cron must be rejected")
				assert.Contains(t, err.Error(), "cron expression must be non-empty")

				got, err := task.GetTask("cb1")
				require.NoError(t, err)
				assert.Equal(t, "tail -f errors.log", got.WatchCmd, "existing trigger must survive a rejected update")
				assert.Empty(t, got.CronExpr)
				assert.Zero(t, calls.writes)
			})
		}
	}
}

func TestTasksUpdate_TrimsCronAndWatchCmd(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	stubDaemon(t)

	seedTask(t, task.Task{ID: "tr1", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})

	taskUpdateWatchCmdFlag = "  tail -f errors.log  "
	require.NoError(t, tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"tr1"}))
	got, err := task.GetTask("tr1")
	require.NoError(t, err)
	assert.Equal(t, "tail -f errors.log", got.WatchCmd, "watch-cmd must be stored trimmed, matching the add path")

	resetUpdateFlags(t)
	taskUpdateCronFlag = "  30 6 * * 1  "
	require.NoError(t, tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"tr1"}))
	got, err = task.GetTask("tr1")
	require.NoError(t, err)
	assert.Equal(t, "30 6 * * 1", got.CronExpr, "cron must be stored trimmed, matching the add path")
	assert.Empty(t, got.WatchCmd)
}

func TestTasksUpdate_RejectsBadEnabledValue(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	calls := stubDaemon(t)

	seedTask(t, task.Task{ID: "t4", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})

	taskUpdateEnabledFlag = "yes"
	err := tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"t4"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--enabled must be 'true' or 'false'")
	assert.Zero(t, calls.writes)
}

func TestTasksRemove_RemovesTaskViaDaemon(t *testing.T) {
	useTempConfig(t)
	calls := stubDaemon(t)

	seedTask(t, task.Task{ID: "t5", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})

	err := tasksRemoveCmd.RunE(tasksRemoveCmd, []string{"t5"})
	require.NoError(t, err)

	tasks, err := task.LoadTasks()
	require.NoError(t, err)
	assert.Empty(t, tasks)
	assert.Equal(t, 1, calls.writes, "remove must dispatch the write to the daemon")
}

func TestTasksRemove_CommittedReloadFailureIsNotRetryable(t *testing.T) {
	useTempConfig(t)
	stubDaemon(t)
	seedTask(t, task.Task{ID: "committed-remove", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})

	daemonRemoveTask = func(id string, expect task.ProjectExpectation) error {
		require.NoError(t, task.RemoveTask(id, expect))
		return committedTaskMutationTestError{}
	}
	err := tasksRemoveCmd.RunE(tasksRemoveCmd, []string{"committed-remove"})
	require.NoError(t, err, "a durable removal must not be reported as a retryable command failure")
	tasks, err := task.LoadTasks()
	require.NoError(t, err)
	assert.Empty(t, tasks)
}

type committedTaskMutationTestError struct{}

func (committedTaskMutationTestError) Error() string           { return "scheduler reload failed after commit" }
func (committedTaskMutationTestError) MutationCommitted() bool { return true }

func TestTasksRemove_MissingTaskErrors(t *testing.T) {
	useTempConfig(t)
	calls := stubDaemon(t)

	err := tasksRemoveCmd.RunE(tasksRemoveCmd, []string{"nope1234"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
	assert.Zero(t, calls.writes, "no daemon write is dispatched when nothing changed")
}

func TestTasksTrigger_RunsThroughDaemon(t *testing.T) {
	useTempConfig(t)
	calls := stubDaemon(t)
	// The task must exist to be triggered: trigger resolves it to check it
	// belongs to the current project (#1893). It used to fire the RPC for an id
	// that was never stored — the daemon rejected it, so nothing reached a
	// scheduler, but the CLI dispatched blind. The seed keeps this test about
	// the RPC dispatch it is named for.
	seedTask(t, task.Task{ID: "t6abcd", Name: "n", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})

	err := tasksRunCmd.RunE(tasksRunCmd, []string{"t6abcd"})
	require.NoError(t, err)
	assert.Equal(t, []string{"t6abcd"}, calls.triggered)
}

// TestTasksTrigger_DuringADaemonStopSaysToRetryAfterItRestarts: a trigger that
// reaches a daemon in the middle of its stop is refused with a clear reason,
// and the CLI prints it as the user's next step, not an opaque abort (#7440).
// The stub returns the text net/rpc delivers for the daemon's refusal.
func TestTasksTrigger_DuringADaemonStopSaysToRetryAfterItRestarts(t *testing.T) {
	useTempConfig(t)
	calls := stubDaemon(t)
	calls.runErr = errors.New("agent-factory daemon is shutting down; retry after it restarts")
	seedTask(t, task.Task{ID: "t7440ab", Name: "n", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})

	var err error
	stderr := captureStderr(t, func() { err = tasksRunCmd.RunE(tasksRunCmd, []string{"t7440ab"}) })

	require.Error(t, err)
	require.True(t, daemon.IsDaemonStoppingErr(err), "the stopping daemon's refusal must reach the caller as such: %v", err)
	assert.Contains(t, stderr, "failed to trigger task: agent-factory daemon is shutting down; retry after it restarts")
}

func TestTasksTrigger_RejectsInvalidTaskID(t *testing.T) {
	useTempConfig(t)
	calls := stubDaemon(t)

	err := tasksRunCmd.RunE(tasksRunCmd, []string{"../evil"})
	require.Error(t, err)
	assert.Empty(t, calls.triggered, "invalid IDs must be rejected before reaching the daemon")
}

func TestTasksRestart_DispatchesThroughDaemon(t *testing.T) {
	useTempConfig(t)
	calls := stubDaemon(t)
	seedTask(t, task.Task{ID: "feed0001", Name: "feed", WatchCmd: "./watch.sh", Enabled: true})

	err := tasksRestartCmd.RunE(tasksRestartCmd, []string{"feed0001"})
	require.NoError(t, err)
	assert.Equal(t, []string{"feed0001"}, calls.restarted)
}

func TestTasksRestart_RejectsInvalidTaskIDBeforeDaemon(t *testing.T) {
	useTempConfig(t)
	calls := stubDaemon(t)

	err := tasksRestartCmd.RunE(tasksRestartCmd, []string{"../evil"})
	require.Error(t, err)
	assert.Empty(t, calls.restarted)
}

// TestTasksAdd_ExactlyOneTrigger pins the #782 CLI contract: --cron and
// --watch-cmd are mutually exclusive and one of them is required.
func TestTasksAdd_ExactlyOneTrigger(t *testing.T) {
	cases := []struct {
		name  string
		cron  string
		watch string
	}{
		{"neither", "", ""},
		{"both", "0 3 * * *", "tail -f log"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useTempConfig(t)
			resetAddFlags(t)
			calls := stubDaemon(t)
			setupAddRepo(t)

			taskAddNameFlag = "trigger-shape"
			taskAddPromptFlag = "p"
			taskAddCronFlag = tc.cron
			taskAddWatchCmdFlag = tc.watch

			err := tasksAddCmd.RunE(tasksAddCmd, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "exactly one of --cron or --watch-cmd")
			assert.Zero(t, calls.writes)

			tasks, err := task.LoadTasks()
			require.NoError(t, err)
			assert.Empty(t, tasks)
		})
	}
}

// TestTasksAdd_WatchTaskAllowsEmptyPrompt verifies the watch-task defaults:
// no prompt is fine (each event delivers the raw emitted line) and the new
// fields persist.
func TestTasksAdd_WatchTaskAllowsEmptyPrompt(t *testing.T) {
	useTempConfig(t)
	resetAddFlags(t)
	calls := stubDaemon(t)
	setupAddRepo(t)

	taskAddNameFlag = "gh-issues"
	taskAddWatchCmdFlag = "gh-issue-watch.sh"
	taskAddTargetSessionFlag = "captain"
	taskAddProgramFlag = "claude"

	err := tasksAddCmd.RunE(tasksAddCmd, nil)
	require.NoError(t, err)

	tasks, err := task.LoadTasks()
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	assert.Equal(t, "gh-issue-watch.sh", tasks[0].WatchCmd)
	assert.Equal(t, "captain", tasks[0].TargetSession)
	assert.Empty(t, tasks[0].CronExpr)
	assert.Empty(t, tasks[0].Prompt)
	assert.True(t, tasks[0].Enabled)
	assert.Equal(t, 1, calls.writes, "add must dispatch the write to the daemon so the watcher starts")
}

// TestTasksUpdate_SwitchingTriggersClearsTheOther verifies that setting one
// trigger via update clears the other, keeping the exactly-one invariant.
func TestTasksUpdate_SwitchingTriggersClearsTheOther(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	stubDaemon(t)

	seedTask(t, task.Task{ID: "sw1", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})

	// cron → watch
	taskUpdateWatchCmdFlag = "tail -f errors.log"
	require.NoError(t, tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"sw1"}))
	got, err := task.GetTask("sw1")
	require.NoError(t, err)
	assert.Equal(t, "tail -f errors.log", got.WatchCmd)
	assert.Empty(t, got.CronExpr, "switching to watch must clear cron")

	// watch → cron
	resetUpdateFlags(t)
	taskUpdateCronFlag = "0 4 * * *"
	require.NoError(t, tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"sw1"}))
	got, err = task.GetTask("sw1")
	require.NoError(t, err)
	assert.Equal(t, "0 4 * * *", got.CronExpr)
	assert.Empty(t, got.WatchCmd, "switching to cron must clear watch-cmd")
}

// TestTasksUpdate_RejectsBothTriggerFlags pins that one update cannot set
// both triggers at once.
func TestTasksUpdate_RejectsBothTriggerFlags(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	stubDaemon(t)

	seedTask(t, task.Task{ID: "bt1", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})

	taskUpdateCronFlag = "0 4 * * *"
	taskUpdateWatchCmdFlag = "tail -f x"
	err := tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"bt1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mutually exclusive")
}

// TestTasksUpdate_SwitchToCronRequiresPrompt covers the watch→cron edge: a
// watch task may have no prompt, but a cron task cannot run without one.
func TestTasksUpdate_SwitchToCronRequiresPrompt(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	stubDaemon(t)

	seedTask(t, task.Task{ID: "sc1", WatchCmd: "tail -f x", Enabled: true})

	taskUpdateCronFlag = "0 4 * * *"
	err := tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"sc1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "needs a prompt")

	// With a prompt in the same update it succeeds.
	resetUpdateFlags(t)
	taskUpdateCronFlag = "0 4 * * *"
	taskUpdatePromptFlag = "scheduled sweep"
	require.NoError(t, tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"sc1"}))
}

// TestTasksUpdate_TargetSessionSetAndClear pins the Changed() semantics:
// --target-session is applied when given — including an explicit empty value,
// which reverts to a-new-session-per-run — and left untouched when absent.
func TestTasksUpdate_TargetSessionSetAndClear(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	stubDaemon(t)

	seedTask(t, task.Task{ID: "ts1", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})

	// Set it.
	require.NoError(t, tasksUpdateCmd.Flags().Set("target-session", "captain"))
	require.NoError(t, tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"ts1"}))
	got, err := task.GetTask("ts1")
	require.NoError(t, err)
	assert.Equal(t, "captain", got.TargetSession)

	// An unrelated update leaves it alone.
	resetUpdateFlags(t)
	taskUpdateNameFlag = "renamed"
	require.NoError(t, tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"ts1"}))
	got, err = task.GetTask("ts1")
	require.NoError(t, err)
	assert.Equal(t, "captain", got.TargetSession, "absent flag must not clear target_session")

	// An explicit empty value clears it.
	resetUpdateFlags(t)
	require.NoError(t, tasksUpdateCmd.Flags().Set("target-session", ""))
	require.NoError(t, tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"ts1"}))
	got, err = task.GetTask("ts1")
	require.NoError(t, err)
	assert.Empty(t, got.TargetSession, "explicit empty value must clear target_session")
}

// TestTasksUpdate_ProgramChange is the regression guard for #866: the CLI
// `tasks update` gained a --program flag so the program field is editable from
// the CLI, matching the TUI and the backend that already persisted it.
func TestTasksUpdate_ProgramChange(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	calls := stubDaemon(t)

	seedTask(t, task.Task{ID: "pr1", Prompt: "p", CronExpr: "0 9 * * *", Program: "claude", Enabled: true})

	out := captureStdout(t, func() {
		taskUpdateProgramFlag = "codex"
		require.NoError(t, tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"pr1"}))
	})

	got, err := task.GetTask("pr1")
	require.NoError(t, err)
	assert.Equal(t, "codex", got.Program, "program must persist through update")
	assert.Equal(t, 1, calls.writes, "update must dispatch the write to the daemon")
	assert.Contains(t, out, `"program": "codex"`, "JSON output must reflect the new program")
}

// TestTasksUpdate_RejectsInvalidProgram pins that --program is validated
// against the same enum the add path uses, and a bad value leaves the task
// untouched.
func TestTasksUpdate_RejectsInvalidProgram(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	calls := stubDaemon(t)

	seedTask(t, task.Task{ID: "pr2", Prompt: "p", CronExpr: "0 9 * * *", Program: "claude", Enabled: true})

	taskUpdateProgramFlag = "not-a-real-agent"
	err := tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"pr2"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--program flag must be one of")

	got, err := task.GetTask("pr2")
	require.NoError(t, err)
	assert.Equal(t, "claude", got.Program, "program must remain unchanged on validation failure")
	assert.Zero(t, calls.writes, "no daemon write is dispatched when validation fails")
}

// TestTasksUpdate_OmittingProgramLeavesUnchanged pins the partial-update
// contract: an update that does not pass --program must not touch the program.
func TestTasksUpdate_OmittingProgramLeavesUnchanged(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	stubDaemon(t)

	seedTask(t, task.Task{ID: "pr3", Prompt: "p", CronExpr: "0 9 * * *", Program: "aider", Enabled: true})

	taskUpdateNameFlag = "renamed"
	require.NoError(t, tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"pr3"}))

	got, err := task.GetTask("pr3")
	require.NoError(t, err)
	assert.Equal(t, "renamed", got.Name)
	assert.Equal(t, "aider", got.Program, "absent --program must not change the program")
}

// TestTasksUpdate_ProjectPathChange closes the CLI half of the project-rebind
// parity gap. --repo authorizes the task in its old project while
// --project-path becomes the existing TaskUpdate.ProjectPath patch that the TUI
// and web already send. A subdirectory stays the working directory, while the
// shared task writer derives its stable RepoID from the repository root.
func TestTasksUpdate_ProjectPathChange(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	calls := stubDaemon(t)
	previousRepoFlag := repoFlag
	t.Cleanup(func() { repoFlag = previousRepoFlag })

	oldProject := setupAddRepo(t)
	newProject := setupAddRepo(t)
	newWorkingDir := filepath.Join(newProject, "automation")
	require.NoError(t, os.Mkdir(newWorkingDir, 0o755))
	repoFlag = oldProject
	seedTask(t, task.Task{
		ID: "move0001", Name: "watcher", WatchCmd: "tail -f events.log",
		ProjectPath: oldProject, Enabled: true,
	})

	require.NoError(t, tasksUpdateCmd.Flags().Set("project-path", newWorkingDir))
	require.NoError(t, tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"move0001"}))

	got, err := task.GetTask("move0001")
	require.NoError(t, err)
	assert.Equal(t, newWorkingDir, got.ProjectPath)
	assert.Equal(t, config.RepoIDFromRoot(newProject), got.RepoID)
	require.NotNil(t, calls.lastUpdate.ProjectPath)
	assert.Equal(t, newWorkingDir, *calls.lastUpdate.ProjectPath)
	assert.True(t, calls.lastExpect.Enforce)
	assert.Equal(t, oldProject, calls.lastExpect.ProjectPath,
		"--repo must keep authorizing the pre-move binding")
	assert.Equal(t, 1, calls.writes)
}

func TestTasksUpdate_ProjectPathRejectsNonRepository(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	calls := stubDaemon(t)
	previousRepoFlag := repoFlag
	t.Cleanup(func() { repoFlag = previousRepoFlag })

	oldProject := setupAddRepo(t)
	seedTask(t, task.Task{
		ID: "move0002", Name: "watcher", WatchCmd: "tail -f events.log",
		ProjectPath: oldProject, Enabled: true,
	})

	notRepo := t.TempDir()
	require.NoError(t, tasksUpdateCmd.Flags().Set("project-path", notRepo))
	err := tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"move0002"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a valid git repository")
	assert.Zero(t, calls.writes, "an invalid destination must not reach the daemon")

	got, getErr := task.GetTask("move0002")
	require.NoError(t, getErr)
	assert.Equal(t, oldProject, got.ProjectPath)
}

// TestTasksUpdate_ProjectPathPreservesWhitespace pins that --project-path is
// resolved exactly as typed. A directory name may legitimately begin or end
// with a space, and the shell makes the user quote one to get it this far, so
// the whitespace is intent. Trimming before resolution would make such a
// repository unreachable — and when the trimmed spelling names a different
// repository, as it does here, it would silently move the task to the wrong
// project rather than failing loudly.
func TestTasksUpdate_ProjectPathPreservesWhitespace(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	calls := stubDaemon(t)
	previousRepoFlag := repoFlag
	t.Cleanup(func() { repoFlag = previousRepoFlag })

	oldProject := setupAddRepo(t)

	// Sibling repositories whose names differ only by a trailing space, so the
	// trimmed spelling resolves to a real — but wrong — destination.
	parent := t.TempDir()
	trimmedTwin := initRepoAt(t, filepath.Join(parent, "repo"))
	spacedRepo := initRepoAt(t, filepath.Join(parent, "repo "))
	require.NotEqual(t, trimmedTwin, spacedRepo, "the two spellings must be distinct repositories")

	repoFlag = oldProject
	seedTask(t, task.Task{
		ID: "move0003", Name: "watcher", WatchCmd: "tail -f events.log",
		ProjectPath: oldProject, Enabled: true,
	})

	require.NoError(t, tasksUpdateCmd.Flags().Set("project-path", spacedRepo))
	require.NoError(t, tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"move0003"}))

	got, err := task.GetTask("move0003")
	require.NoError(t, err)
	assert.Equal(t, spacedRepo, got.ProjectPath,
		"the trailing space is part of the directory name, not padding to strip")
	assert.NotEqual(t, trimmedTwin, got.ProjectPath,
		"trimming would have silently rebound the task to the sibling repository")
	require.NotNil(t, calls.lastUpdate.ProjectPath)
	assert.Equal(t, spacedRepo, *calls.lastUpdate.ProjectPath)
}

// TestTasksUpdate_ProjectPathRejectsAllWhitespace pins the other half: trimming
// still decides whether the flag carries a value at all, so a value that is
// nothing but whitespace is refused instead of being resolved into a cwd-
// relative directory named " ".
func TestTasksUpdate_ProjectPathRejectsAllWhitespace(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	calls := stubDaemon(t)
	previousRepoFlag := repoFlag
	t.Cleanup(func() { repoFlag = previousRepoFlag })

	oldProject := setupAddRepo(t)
	repoFlag = oldProject
	seedTask(t, task.Task{
		ID: "move0004", Name: "watcher", WatchCmd: "tail -f events.log",
		ProjectPath: oldProject, Enabled: true,
	})

	require.NoError(t, tasksUpdateCmd.Flags().Set("project-path", "   "))
	err := tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"move0004"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be non-empty")
	assert.Zero(t, calls.writes, "an empty destination must not reach the daemon")

	got, getErr := task.GetTask("move0004")
	require.NoError(t, getErr)
	assert.Equal(t, oldProject, got.ProjectPath)
}

// --- Read path: list/get non-spawn + disk fallback (#1029 PR 3) ---

// TestTasksList_FallsBackToDiskWhenNoDaemon pins that `tasks list` reads the
// disk when no daemon is reachable — the stub returns ErrDaemonUnavailable by
// default — so the command keeps working in scripts/CI with no daemon running
// and never spawns one.
func TestTasksList_FallsBackToDiskWhenNoDaemon(t *testing.T) {
	useTempConfig(t)
	stubDaemon(t) // daemonListTasksNoSpawn defaults to ErrDaemonUnavailable
	seedTask(t, task.Task{ID: "d1", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})

	tasks, err := listTasks("af tasks list")
	require.NoError(t, err)
	require.Len(t, tasks, 1, "list must fall back to the on-disk task")
	assert.Equal(t, "d1", tasks[0].ID)
}

// TestTasksListCarriesPersistedDroppedEvents pins the command's observable
// contract for #4357. The input is a task record written in the public JSON
// shape, not a Go struct field, so this test failed on the old reader by
// silently discarding the count and emitting a healthy-looking row.
func TestTasksListCarriesPersistedDroppedEvents(t *testing.T) {
	useTempConfig(t)
	stubDaemon(t)
	previousAll := tasksListAllFlag
	tasksListAllFlag = true
	t.Cleanup(func() { tasksListAllFlag = previousAll })

	path, err := task.MigrateOnLoadPath()
	require.NoError(t, err)
	raw := `{"schema_version":1,"tasks":[{"id":"d4357001","name":"watcher","watch_cmd":"tail -f events.log","program":"claude","enabled":true,"created_at":"2026-09-11T12:00:00Z","last_run_status":"dropped: event rate limit exceeded","dropped_events":7}]}`
	require.NoError(t, os.WriteFile(path, []byte(raw), 0644))

	out := captureStdout(t, func() {
		require.NoError(t, tasksListCmd.RunE(tasksListCmd, nil))
	})
	require.Contains(t, out, `"dropped_events": 7`,
		"af tasks list must preserve the durable rate-drop count")
}

// TestTasksList_PrefersDaemonSnapshot pins that when a daemon IS reachable the
// live snapshot is authoritative — even when it diverges from disk — so the CLI
// mirrors the daemon's view rather than a stale disk read.
func TestTasksList_PrefersDaemonSnapshot(t *testing.T) {
	useTempConfig(t)
	stubDaemon(t)
	// Disk holds one task; the daemon reports a DIFFERENT one.
	seedTask(t, task.Task{ID: "ondisk", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})
	daemonListTasksNoSpawn = func() ([]task.Task, error) {
		return []task.Task{{ID: "live", Prompt: "p", CronExpr: "0 1 * * *", Enabled: true}}, nil
	}

	tasks, err := listTasks("af tasks list")
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	assert.Equal(t, "live", tasks[0].ID, "a reachable daemon's snapshot is authoritative")
}

// TestTasksGet_FallsBackToDiskWhenNoDaemon pins the get read path's disk
// fallback and its not-found behavior against the seeded disk state.
func TestTasksGet_FallsBackToDiskWhenNoDaemon(t *testing.T) {
	useTempConfig(t)
	resetScopeFlags(t)
	stubDaemon(t)
	seedTask(t, task.Task{ID: "g1", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})

	got, _, err := resolveTaskArg("af tasks get", "g1")
	require.NoError(t, err)
	assert.Equal(t, "g1", got.ID)

	_, _, err = resolveTaskArg("af tasks get", "missing1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

// TestTasksGet_PrefersDaemonSnapshot pins that a reachable daemon is
// authoritative for get: a match comes from the live snapshot, and a miss
// returns not-found WITHOUT re-reading disk (even though disk holds the id).
func TestTasksGet_PrefersDaemonSnapshot(t *testing.T) {
	useTempConfig(t)
	resetScopeFlags(t)
	stubDaemon(t)
	// Disk holds "shadow"; the daemon does NOT report it.
	seedTask(t, task.Task{ID: "shadow", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})
	daemonListTasksNoSpawn = func() ([]task.Task, error) {
		return []task.Task{{ID: "live", Prompt: "p", CronExpr: "0 1 * * *", Enabled: true}}, nil
	}

	got, _, err := resolveTaskArg("af tasks get", "live")
	require.NoError(t, err)
	assert.Equal(t, "live", got.ID)

	// A daemon miss is authoritative — no disk fallback even though "shadow"
	// exists on disk.
	_, _, err = resolveTaskArg("af tasks get", "shadow")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found",
		"a reachable daemon's miss is authoritative; get must not re-read disk")
}

// TestTasksUpdate_SwitchCappedWatchToCronClearsCap covers the trigger-switch
// regression Codex flagged (#1892): a watch task with a concurrency cap that is
// switched to cron must have the now-invalid cap cleared automatically, exactly
// as the switch clears the old trigger. Otherwise the merged record is a cron
// task with a positive cap and ValidateTrigger rejects the whole update.
func TestTasksUpdate_SwitchCappedWatchToCronClearsCap(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	calls := stubDaemon(t)

	seedTask(t, task.Task{
		ID:                "cap1892a",
		Name:              "capped",
		WatchCmd:          "tail -f events.log",
		MaxConcurrentRuns: 3,
		Enabled:           true,
	})

	taskUpdateCronFlag = "0 9 * * *"
	taskUpdatePromptFlag = "run it"
	require.NoError(t, tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"cap1892a"}))

	got, err := task.GetTask("cap1892a")
	require.NoError(t, err)
	assert.Equal(t, "0 9 * * *", got.CronExpr)
	assert.Empty(t, got.WatchCmd)
	assert.Equal(t, 0, got.MaxConcurrentRuns, "switching to cron must clear the now-invalid cap")
	assert.Equal(t, 1, calls.writes)
}

// TestTasksUpdate_AddTargetSessionToCappedWatchClearsCap: setting a target
// session on a capped watch task serializes its deliveries, so the cap is
// meaningless and ValidateTrigger rejects the pair. The update must clear the cap
// rather than fail.
func TestTasksUpdate_AddTargetSessionToCappedWatchClearsCap(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	calls := stubDaemon(t)

	seedTask(t, task.Task{
		ID:                "cap1892b",
		Name:              "capped",
		WatchCmd:          "tail -f events.log",
		MaxConcurrentRuns: 2,
		Enabled:           true,
	})

	taskUpdateTargetSessionFlag = "shared"
	tasksUpdateCmd.Flags().Lookup("target-session").Changed = true
	require.NoError(t, tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"cap1892b"}))

	got, err := task.GetTask("cap1892b")
	require.NoError(t, err)
	assert.Equal(t, "shared", got.TargetSession)
	assert.Equal(t, 0, got.MaxConcurrentRuns, "adding a target session must clear the now-invalid cap")
	assert.Equal(t, 1, calls.writes)
}

// TestTasksUpdate_ExplicitCapWithCronIsRejected: an explicit --max-concurrent-runs
// alongside --cron is a contradictory request and must be surfaced as an error,
// not silently cleared. Only an untouched stale cap is auto-cleared.
func TestTasksUpdate_ExplicitCapWithCronIsRejected(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	stubDaemon(t)

	seedTask(t, task.Task{ID: "cap1892c", Name: "w", WatchCmd: "tail -f x", Enabled: true})

	taskUpdateCronFlag = "0 9 * * *"
	taskUpdatePromptFlag = "p"
	taskUpdateMaxConcurrentRunsFlag = 3
	tasksUpdateCmd.Flags().Lookup("max-concurrent-runs").Changed = true
	err := tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"cap1892c"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a watch task")
}

// TestTasksUpdate_SetCapOnWatchTask: the normal case still works — setting a cap
// on a plain watch task persists it.
func TestTasksUpdate_SetCapOnWatchTask(t *testing.T) {
	useTempConfig(t)
	resetUpdateFlags(t)
	calls := stubDaemon(t)

	seedTask(t, task.Task{ID: "cap1892d", Name: "w", WatchCmd: "tail -f x", Enabled: true})

	taskUpdateMaxConcurrentRunsFlag = 4
	tasksUpdateCmd.Flags().Lookup("max-concurrent-runs").Changed = true
	require.NoError(t, tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"cap1892d"}))

	got, err := task.GetTask("cap1892d")
	require.NoError(t, err)
	assert.Equal(t, 4, got.MaxConcurrentRuns)
	assert.Equal(t, 1, calls.writes)
}

// TestTasksAdd_RejectsCapOnCronTask: the add path rejects an unenforceable cap
// up front (ValidateTrigger), so a cron task never persists a stored-but-ignored
// cap (#1892).
func TestTasksAdd_RejectsCapOnCronTask(t *testing.T) {
	useTempConfig(t)
	resetAddFlags(t)
	stubDaemon(t)
	setupAddRepo(t)

	taskAddNameFlag = "cron-cap"
	taskAddPromptFlag = "p"
	taskAddCronFlag = "0 9 * * *"
	taskAddMaxConcurrentRunsFlag = 3

	err := tasksAddCmd.RunE(tasksAddCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a watch task")

	tasks, lerr := task.LoadTasks()
	require.NoError(t, lerr)
	assert.Empty(t, tasks, "an unenforceable cap must not persist a task")
}

// TestTasksAdd_WatchTaskWithCapPersists: the happy path — a watch task with a
// cap is accepted and stores the cap.
func TestTasksAdd_WatchTaskWithCapPersists(t *testing.T) {
	useTempConfig(t)
	resetAddFlags(t)
	calls := stubDaemon(t)
	setupAddRepo(t)

	taskAddNameFlag = "dlq"
	taskAddWatchCmdFlag = "./poll.sh"
	taskAddPromptFlag = "Triage: {{line}}"
	taskAddMaxConcurrentRunsFlag = 3

	require.NoError(t, tasksAddCmd.RunE(tasksAddCmd, nil))

	tasks, err := task.LoadTasks()
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	assert.Equal(t, 3, tasks[0].MaxConcurrentRuns)
	assert.Equal(t, 1, calls.writes)
}

// addCronOutputs runs `af tasks add --cron expr` and returns its stdout JSON
// and its stderr.
func addCronOutputs(t *testing.T, expr string) (map[string]any, string) {
	t.Helper()
	resetAddFlags(t)
	taskAddNameFlag, taskAddPromptFlag, taskAddCronFlag = "n", "p", expr
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() { require.NoError(t, tasksAddCmd.RunE(tasksAddCmd, nil)) })
	})
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &out), "stdout must stay parseable JSON: %q", stdout)
	return out, stderr
}

// TestTasksAdd_WarnsOnCronThatMatchesNoDate pins #8874: February 30th is saved,
// with the same JSON on stdout, plus one warning line on stderr naming the fix.
func TestTasksAdd_WarnsOnCronThatMatchesNoDate(t *testing.T) {
	useTempConfig(t)
	stubDaemon(t)
	setupAddRepo(t)

	healthy, healthyErr := addCronOutputs(t, "0 9 * * *")
	assert.Empty(t, healthyErr)
	leap, leapErr := addCronOutputs(t, "0 0 29 2 *")
	assert.Empty(t, leapErr, "a leap day is a real date and must not warn")
	assert.Equal(t, healthy["project_path"], leap["project_path"])

	dead, stderr := addCronOutputs(t, "0 0 30 2 *")
	assert.Equal(t, healthy["project_path"], dead["project_path"], "stdout must be the same JSON as for a healthy add")
	assert.Len(t, dead, len(healthy))
	id, _ := dead["id"].(string)
	require.NotEmpty(t, id)
	assert.Equal(t, "warning: "+noOccurrenceVerdict+"; check its day and month, and change it with `af tasks update "+id+" --cron`\n", stderr)

	tasks, err := task.LoadTasks()
	require.NoError(t, err)
	assert.Len(t, tasks, 3, "the dead task must still be saved")
}

// TestTasksUpdate_WarnsOnlyWhenSettingDeadCron pins the update half of #8874:
// setting a date that does not exist warns (even with --enabled false), and an
// edit that leaves an already-dead expression alone does not.
func TestTasksUpdate_WarnsOnlyWhenSettingDeadCron(t *testing.T) {
	useTempConfig(t)
	stubDaemon(t)
	seedTask(t, task.Task{ID: "t3", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})

	run := func(set func()) (string, string) {
		resetUpdateFlags(t)
		set()
		var stdout string
		stderr := captureStderr(t, func() {
			stdout = captureStdout(t, func() { require.NoError(t, tasksUpdateCmd.RunE(tasksUpdateCmd, []string{"t3"})) })
		})
		var out task.Task
		require.NoError(t, json.Unmarshal([]byte(stdout), &out), "stdout must stay parseable JSON: %q", stdout)
		return out.CronExpr, stderr
	}

	expr, stderr := run(func() { taskUpdateCronFlag = "0 0 29 2 *" })
	assert.Equal(t, "0 0 29 2 *", expr)
	assert.Empty(t, stderr)

	expr, stderr = run(func() { taskUpdateCronFlag = "0 0 30 2 *" })
	assert.Equal(t, "0 0 30 2 *", expr)
	assert.Equal(t, "warning: "+noOccurrenceVerdict+"; check its day and month, and change it with `af tasks update t3 --cron`\n", stderr)

	_, stderr = run(func() { taskUpdateNameFlag = "renamed" })
	assert.Empty(t, stderr, "an edit without --cron must not repeat the verdict")

	_, stderr = run(func() { taskUpdateCronFlag, taskUpdateEnabledFlag = "0 0 31 4 *", "false" })
	assert.Contains(t, stderr, noOccurrenceVerdict, "a disabled task still warns: the date does not exist")
}
