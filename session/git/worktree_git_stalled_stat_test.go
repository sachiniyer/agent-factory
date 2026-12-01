package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The gate in runGitCommandContextWithEnvironment that decides whether to set
// cmd.Dir must be a BOUNDED stat, never os.Stat. The runner exists to bound
// filesystem access on paths a stalled FUSE/NFS mount can wedge; os.Stat runs
// synchronously BEFORE the context-controlled git child starts, so the deadline
// (set moments earlier by runGitLocalCommand or runGitNetworkCommand) can never
// reach it. A stalled mount then blocks the call forever, and the daemon's kill
// path — which funnels every cleanup, archive-relocation, and network git call
// through this shared runner — wedges while holding the kills-in-flight guard,
// leaving the session permanently undeletable. The sibling runners
// (runBoundedWorktreeGit, runBoundedBranchGit) already gate on BoundedLstat for
// this exact reason; this is the same fix for the shared funnel.
//
// These tests stall the gate stat's seam (boundedStatPath, which BoundedStat
// wraps), not a real mount: the only observable that distinguishes a bounded stat
// from an unbounded os.Stat is whether the deadline was honored, and the seam is
// how the package makes that observable in a hermetic test
// (branch_prune_stat_wedge_test.go's stallStatAt precedent). A fake `git` that
// prints pwd then makes the fail-closed outcome — cmd.Dir left unset on a timed-
// out stat — directly observable, the same way worktree_git_cwd_test.go observes
// cmd.Dir is SET on the happy path. Deterministic in both directions: revert the
// gate to os.Stat and the seam no longer applies, os.Stat succeeds on the healthy
// real path, cmd.Dir is set, and the cwd assertion fails.

// TestRunGitCommand_StalledGateStatIsBoundedAndFailsClosed is the regression: the
// shared funnel's existing-directory gate must be bounded. A stat that never
// returns must surface as a timed-out, fail-closed "cmd.Dir unset" outcome within
// a bounded time, never as a hang — and it must route through BoundedStat, which
// an unbounded os.Stat would not (the seam stall leaves it succeeding on the real
// path and setting cmd.Dir, caught by the cwd assertion).
func TestRunGitCommand_StalledGateStatIsBoundedAndFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(g *GitWorktree, path string, args ...string) (string, error)
	}{
		{"runGitCommandContext", func(g *GitWorktree, path string, args ...string) (string, error) {
			return g.runGitCommandContext(context.Background(), path, args...)
		}},
		{"runGitLocalCommand", func(g *GitWorktree, path string, args ...string) (string, error) {
			return g.runGitLocalCommand(path, args...)
		}},
		{"runGitNetworkCommand", func(g *GitWorktree, path string, args ...string) (string, error) {
			return g.runGitNetworkCommand(path, args...)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sandboxHome(t)
			// A real, absolute directory: without the fix os.Stat succeeds here
			// (so cmd.Dir = path and the cwd assertion below fails); with the fix
			// BoundedStat consults the stalled seam and times out instead.
			target := testguard.CanonicalTempDir(t)
			fakeGitPrintsCwdOnPath(t)
			stallStatAt(t, target)
			useRelocationIdentityTimeoutForTest(t, 50*time.Millisecond)

			type result struct {
				out string
				err error
			}
			done := make(chan result, 1)
			start := time.Now()
			go func() {
				out, err := tc.run(&GitWorktree{}, target, "version")
				done <- result{out, err}
			}()

			select {
			case r := <-done:
				require.NoError(t, r.err,
					"a stalled gate stat must not surface a git failure: cmd.Dir is left unset but "+
						"git still runs via -C path, so a healthy command still succeeds")
				assert.Less(t, time.Since(start), 30*time.Second,
					"the stalled gate stat must be abandoned at its deadline, not waited on — "+
						"the daemon's kill path holds kills-in-flight across this call")
				got := strings.TrimSpace(r.out)
				testCwd, _ := os.Getwd()
				assert.Equal(t, testCwd, got,
					"a timed-out gate stat must leave cmd.Dir unset (fail-closed): the fake git then "+
						"reports the inherited daemon cwd, not target. A plain os.Stat would succeed on "+
						"the healthy real path and set cmd.Dir = target, which is the regression")
			case <-time.After(60 * time.Second):
				t.Fatal("the git runner HUNG on a stalled gate stat before git started: " +
					"without a bounded stat the daemon's kill path wedges while holding killsInFlight, " +
					"and the session becomes undeletable for the daemon's lifetime")
			}
		})
	}
}

// TestRunGitCommand_GonePathLeavesCmdDirUnsetForClassifier guards the
// repo-gone-classification contract the gate was designed to preserve: a path
// that is not an existing directory must leave cmd.Dir unset so `git -C <gone>`
// runs and fails with an *exec.ExitError (git's own non-zero exit), NOT a
// fork/exec *os.PathError that setting cmd.Dir to a gone path would produce. The
// repo-gone origin probe keys on that ExitError; a bounded stat returns the same
// ENOENT an os.Stat did on a gone path, so classification is unchanged.
func TestRunGitCommand_GonePathLeavesCmdDirUnsetForClassifier(t *testing.T) {
	sandboxHome(t)
	gone := "/nonexistent-repo-gone-path-for-classifier"

	out, err := (&GitWorktree{}).runGitCommandContext(
		context.Background(), gone, "rev-parse", "--show-toplevel")

	var exitErr *exec.ExitError
	require.Error(t, err, "a gone path must fail git, not silently succeed")
	assert.True(t, errors.As(err, &exitErr),
		"a gone path must surface an *exec.ExitError (git ran and exited non-zero), not a "+
			"fork/exec PathError — cmd.Dir must be unset so the repo-gone classifier sees the exit code "+
			"it keys on; got %T (%v) out=%q", err, err, out)
}
