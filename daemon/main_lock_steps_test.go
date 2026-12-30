package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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

	var line string
	for _, l := range strings.Split(warn.String(), "\n") {
		if strings.Contains(l, "reserveCreateWithWorktreeAdmission") {
			line = l
		}
	}
	require.NotEmpty(t, line, "the reservation's hold is logged")
	require.Contains(t, line, "; slowest step: git worktree list, ")
}
