package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
)

// A slow hold whose holder noted its steps names the slowest of them; a
// sub-step resumes the step it interrupted; a holder that noted no steps gets
// the line it always had (#8861).
func TestMainLockSlowHoldNamesItsSlowestStep(t *testing.T) {
	warn := captureWarnings(t)
	m := &Manager{}
	m.mu.slowAfter = time.Nanosecond

	m.mu.Lock()
	m.mu.noteStep("quick")
	m.mu.noteStep("outer")
	resume := m.mu.subStep("inner")
	time.Sleep(30 * time.Millisecond)
	resume()
	h := m.mu.holder.Load()
	require.Equal(t, "outer", h.step, "the sub-step resumes the step it interrupted")
	m.mu.Unlock()

	got := warn.String()
	require.Contains(t, got, "; slowest step: inner, ")
	require.Contains(t, got, " (#8861)")
	require.Contains(t, h.steps, "quick")
	require.Contains(t, h.steps, "outer")
	require.GreaterOrEqual(t, h.steps["inner"], 30*time.Millisecond)

	warn.Reset()
	holdMainLockBriefly(m, time.Millisecond)
	got = warn.String()
	require.Contains(t, got, "daemon main lock (m.mu) was held for ")
	require.NotContains(t, got, "slowest step", "a holder that noted no steps logs no step")
}

// A create's reservation notes its steps, so its slow-hold line names where
// the time went: here the one git call under the lock, made slow on purpose.
func TestReserveCreateHoldLineNamesItsSlowestStep(t *testing.T) {
	f := newPollRowsFixture(t)
	warn := captureWarnings(t)
	prev := branchesHeldByWorktrees
	branchesHeldByWorktrees = func(repo string) (map[string][]string, error) {
		time.Sleep(300 * time.Millisecond)
		return prev(repo)
	}
	t.Cleanup(func() { branchesHeldByWorktrees = prev })
	f.m.mu.slowAfter = time.Nanosecond
	t.Cleanup(func() { f.m.mu.slowAfter = 0 })

	_, err := f.reserve(t, CreateSessionRequest{RepoPath: f.repoA.WorkspacePath(), TitleBase: "nightly-task", Program: "claude"})
	require.NoError(t, err)

	line := reservationHoldLine(t, warn.String())
	require.Contains(t, line, "; slowest step: git worktree list, ")
}

// refreshLocked names its own parts inside whatever step called it, so a
// wait on instance locks reads apart from the decode and from the flock
// writes; the caller's step resumes after it.
func TestRefreshLockedNotesItsSubSteps(t *testing.T) {
	f := newPollRowsFixture(t)
	f.m.mu.Lock()
	f.m.mu.noteStep("caller")
	require.NoError(t, f.m.refreshLocked())
	h := f.m.mu.holder.Load()
	require.Equal(t, "caller", h.step, "the caller's step resumes after the refresh")
	h.endStep(time.Now())
	steps := h.steps
	f.m.mu.Unlock()
	for _, step := range []string{
		"reading instance files",
		"load-time runtime writes (row-store flock)",
		"sandbox credentials (instance locks)",
		"task-target fence",
		"session tree (instance locks)",
		"missing-record restore (row-store flock)",
		"skipped repos and settlements",
		"task lifecycles (instance locks)",
	} {
		require.Contains(t, steps, step)
	}
}

// A slow decode in a create's reservation is named as the decode, not as
// "refreshing sessions".
func TestReserveCreateHoldLineNamesASlowRefreshPart(t *testing.T) {
	f := newPollRowsFixture(t)
	warn := captureWarnings(t)
	prev := loadAllRepoInstancesForRefresh
	loadAllRepoInstancesForRefresh = func() (config.RepoInstancesPollResult, error) {
		time.Sleep(300 * time.Millisecond)
		return prev()
	}
	t.Cleanup(func() { loadAllRepoInstancesForRefresh = prev })
	f.m.mu.slowAfter = time.Nanosecond
	t.Cleanup(func() { f.m.mu.slowAfter = 0 })

	_, err := f.reserve(t, CreateSessionRequest{RepoPath: f.repoA.WorkspacePath(), TitleBase: "nightly-task", Program: "claude"})
	require.NoError(t, err)

	line := reservationHoldLine(t, warn.String())
	require.Contains(t, line, "; slowest step: reading instance files, ")
}

// reservationHoldLine returns the one slow-hold line whose holder is the
// reservation itself. With the threshold at 1 ns every hold is logged, and
// the short holds around it name the reservation too: as a caller (the
// delete-fence and task-run reads before it) or as the closure that took the
// lock (its release, reserveCreateWithWorktreeAdmission.func4).
func reservationHoldLine(t *testing.T, logged string) string {
	t.Helper()
	const holder = "by daemon.(*Manager).reserveCreateWithWorktreeAdmission ("
	var lines []string
	for _, l := range strings.Split(logged, "\n") {
		if strings.Contains(l, holder) {
			lines = append(lines, l)
		}
	}
	require.Len(t, lines, 1, "exactly one hold is the reservation's own: %q", lines)
	return lines[0]
}
