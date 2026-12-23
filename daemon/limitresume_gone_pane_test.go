package daemon

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/stretchr/testify/require"
)

// occupyWorktree starts a markerless process whose cwd is dir: the writer an
// AF_SESSION sweep cannot see and only the worktree scan can.
func occupyWorktree(t *testing.T, dir string) int {
	t.Helper()
	require.NotEmpty(t, dir, "an empty dir would occupy the test's own cwd")
	cmd := exec.Command("sleep", "300")
	cmd.Dir = dir
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := proctree.WorkingDir(cmd.Process.Pid); ok {
			return cmd.Process.Pid
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Skip("this platform does not disclose a child's working directory")
	return 0
}

// #8567: a committed swap parked at its limit whose agent pane af already tore
// down. Every retry's stop closes that pane blind; with a markerless process
// still in the worktree it cannot prove nothing is writing. The scheduler
// must stop after a bounded run of such refusals — fenced, persisted, and
// saying what to do — instead of retrying at the backoff cap forever, and must
// never launch a second agent beside the occupant.
func TestResumeLimitedSessions_GonePaneWithOccupiedWorktreeStopsRetrying(t *testing.T) {
	advance := withFrozenClock(t)
	m, repo, inst, _ := pendingSwapReadyFixture(t, false)
	from, to, pending := inst.PendingAccountSwap()
	require.True(t, pending)
	require.NoError(t, inst.RecordPendingAccountSwapNoticeDelivery(from, to, session.PromptNotDelivered))
	inst.SetLimitReached(nowFunc().Add(-time.Hour))
	require.True(t, inst.LimitReached())

	const name = "af_8567_gone_agent"
	var missing *exec.ExitError
	require.ErrorAs(t, exec.Command("sh", "-c", "exit 1").Run(), &missing)
	missing.Stderr = []byte("can't find session: " + name)
	executor := cmd_test.MockCmdExec{
		RunFunc: func(c *exec.Cmd) error {
			require.NotContains(t, c.String(), "new-session", "no second agent may start beside an occupant")
			if strings.Contains(c.String(), "has-session") {
				return errors.New("session does not exist")
			}
			return nil
		},
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			if strings.Contains(c.String(), "has-session") || strings.Contains(c.String(), "list-panes") {
				return nil, missing
			}
			return nil, nil
		},
	}
	inst.SetBackend(&session.LocalBackend{})
	inst.SetTmuxSession(tmux.NewTmuxSessionFromSanitizedNameWithDeps(name, "claude", tabPtyFactory{t: t, cmdExec: executor}, executor))
	occupyWorktree(t, inst.GetWorktreePath())
	warn := captureWarnings(t)

	// One reading is not proof: the occupant may exit, the table may be
	// briefly unreadable. Below the budget the scheduler backs off as usual.
	for i := 1; i < limitResumeBlindRefusalBudget; i++ {
		m.ResumeLimitedSessions()
		require.False(t, inst.StartupStateUnknown(), "refusal %d of %d must not fence yet", i, limitResumeBlindRefusalBudget)
		require.Contains(t, warn.String(), "backing off")
		advance(limitResumeBackoffMax)
	}
	m.ResumeLimitedSessions()

	require.True(t, inst.StartupStateUnknown(), "consecutive blind refusals at the budget must fence the row")
	require.False(t, accountSwapScheduledResumeEligible(inst), "the fence takes the row off the scheduler")
	_, _, pending = inst.PendingAccountSwap()
	require.True(t, pending, "the committed swap stays owed for the explicit retry")
	require.True(t, persistedInstanceByTitle(t, repo, inst.Title).StartupStateUnknown, "the stop survives a restart")
	logged := warn.String()
	require.Contains(t, logged, "stopped after 3 attempts in a row")
	require.Contains(t, logged, inst.GetWorktreePath())
	require.Contains(t, logged, "af sessions retry-limit --repo ", "the suggested command must carry its project")

	advance(time.Hour)
	before := strings.Count(warn.String(), "auto-resume")
	m.ResumeLimitedSessions()
	require.Equal(t, before, strings.Count(warn.String(), "auto-resume"), "a fenced row is not retried")
}

// Only CONSECUTIVE blind refusals count toward the fence: any other outcome
// in between starts the count over (#8567 review).
func TestLimitResumeBlindRefusalsResetOnAnotherOutcome(t *testing.T) {
	m := &Manager{}
	st := &limitResumeState{}
	require.Equal(t, 1, m.limitResumeBlindRefused(st, true))
	require.Equal(t, 2, m.limitResumeBlindRefused(st, true))
	require.Equal(t, 0, m.limitResumeBlindRefused(st, false))
	require.Equal(t, 1, m.limitResumeBlindRefused(st, true))
}
