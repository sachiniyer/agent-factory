package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The shared git runner on a stalled origin mount (#8072).
//
// runGitCommandContextWithEnvironment is the funnel every teardown,
// archive-relocation and network git call goes through, and the daemon's
// KillSession runs those calls while it holds its kills-in-flight guard. A
// stalled FUSE/NFS mount can wedge the funnel in two places:
//
//  1. The cmd.Dir gate's stat, which ran as a plain os.Stat before git started,
//     where no deadline can reach it. It is a BoundedStat now (#8086's commit).
//  2. The wait for git itself. Past the bounded stat, `git -C <stalled path>`
//     blocks in the kernel; the deadline SIGKILLs it, but a git wedged in an
//     uninterruptible syscall keeps the SIGKILL pending, and execgroup.Output
//     waits in waitpid forever. The runner now stops waiting at the deadline
//     plus waitAbandonGrace (superviseGitOutput).
//
// So the regression below stalls both: the gate stat's seam (stallStatAt) and
// the wait (stallGitOutput, which never returns, as Wait never returns for a
// git the kernel holds after exec). What it pins is what a kill needs: the call
// returns within the deadline plus the grace, its answer is the timeout every
// caller already reads as unknown, and nothing in it can read as "the origin
// is gone". It does not pin that git ran or succeeded; on a really stalled
// mount git does neither.
//
// It does not cover a stall before exec, in the fork child's chdir(cmd.Dir) on
// Linux. That stall stops the whole runtime, the supervisor's timer included,
// and the runner does not rescue it (#8108).
//
// For the stalled-gate row it also pins where git would have started:
// neutralGitDir, never the inherited cwd. The seam records cmd.Dir, so that is
// observable without git running.

func TestRunGitCommand_StalledOriginReturnsBoundedAsUnknownNotGone(t *testing.T) {
	const (
		deadline = 700 * time.Millisecond
		grace    = 300 * time.Millisecond
	)
	for _, runner := range []struct {
		name string
		run  func(g *GitWorktree, path string, args ...string) (string, error)
	}{
		{"runGitCommandContext", func(g *GitWorktree, path string, args ...string) (string, error) {
			// A deadline-carrying context: only those are supervised. The
			// context.Background() caller, runGitCommand, is unbounded on purpose.
			ctx, cancel := context.WithTimeout(context.Background(), deadline)
			defer cancel()
			return g.runGitCommandContext(ctx, path, args...)
		}},
		{"runGitLocalCommand", func(g *GitWorktree, path string, args ...string) (string, error) {
			return g.runGitLocalCommand(path, args...)
		}},
		{"runGitNetworkCommand", func(g *GitWorktree, path string, args ...string) (string, error) {
			return g.runGitNetworkCommand(path, args...)
		}},
	} {
		for _, gate := range []struct {
			name    string
			stalled bool
		}{
			// The stat stalls too: the gate cannot prove a directory, and git
			// starts in neutralGitDir.
			{"gate stat stalled", true},
			// The stat answered and git then blocked after exec. This row asserts
			// only the bounded return and the unknown-class error. A stall in the
			// fork child's pre-exec chdir(cmd.Dir) on Linux is not modelled here,
			// and the runner does not rescue it (#8108).
			{"gate stat answered", false},
		} {
			t.Run(runner.name+"/"+gate.name, func(t *testing.T) {
				sandboxHome(t)
				shortenLocalTimeout(t, deadline)
				shortenNetworkTimeout(t, deadline)
				shortenWaitAbandonGrace(t, grace)
				// 25ms scales to a 500ms stat bound, inside the deadline, so the
				// stalled gate gives up before git's deadline does.
				useRelocationIdentityTimeoutForTest(t, 25*time.Millisecond)
				target := testguard.CanonicalTempDir(t)
				if gate.stalled {
					stallStatAt(t, target)
				}
				dirs := stallGitOutput(t)

				type result struct {
					out string
					err error
				}
				done := make(chan result, 1)
				start := time.Now()
				go func() {
					out, err := runner.run(&GitWorktree{}, target, "rev-parse", "--show-toplevel")
					done <- result{out, err}
				}()

				var r result
				select {
				case r = <-done:
				case <-time.After(60 * time.Second):
					t.Fatal("the git runner HUNG on a git that cannot be reaped: the daemon's kill path " +
						"wedges while holding killsInFlight, and the session cannot be deleted until restart")
				}
				elapsed := time.Since(start)

				require.Error(t, r.err, "a git that never returned has no answer to give")
				assert.Less(t, elapsed, deadline+grace+10*time.Second,
					"the call must return within its deadline plus waitAbandonGrace")
				assert.GreaterOrEqual(t, elapsed, deadline+grace,
					"the runner must give an ordinary kill-and-reap the whole grace before giving up on it")
				assert.ErrorIs(t, r.err, context.DeadlineExceeded,
					"every teardown and relocation classifier keys on DeadlineExceeded to read unknown")
				assert.ErrorIs(t, r.err, errEndedByContext,
					"the local and network runners report their timeout only for an error the context ended")
				assert.Contains(t, r.err.Error(), "af stopped waiting",
					"the message must say the process is still running, not imply a clean failure")
				assert.NotErrorIs(t, r.err, ErrRepoGone, "a stall is unknown, never a gone origin")
				assert.False(t, definitiveMissingRepository(r.err),
					"a stall must not read as git's own \"cannot change to\" answer")
				assert.False(t, definitiveNonGitRepository(r.err, nil),
					"a stall must not read as git's own \"not a git repository\" answer")

				// Taken on every row: the receive orders the stub's call before the
				// cleanup (see stallGitOutput). Only the stalled-gate row asserts on it.
				dir := enteredStalledGit(t, dirs)
				if gate.stalled {
					assert.Equal(t, neutralGitDir, dir,
						"a gate that could not prove a directory must start git in neutralGitDir; an "+
							"empty cmd.Dir would inherit the daemon's cwd")
				}
			})
		}
	}
}

// TestRunGitCommandContext_UnprovenDirectoryStartsInNeutralDir: a path the gate
// cannot prove is a directory starts git in neutralGitDir, never on the
// inherited cwd. Before #8072 it left cmd.Dir unset, so the child kept the
// daemon's cwd, which can be a managed worktree, and a concurrent reap of that
// worktree would SIGTERM it. The fake git prints its kernel cwd (see
// fakeGitPrintsCwdOnPath), which is the only observable that distinguishes the
// two: git's own output is the same either way.
func TestRunGitCommandContext_UnprovenDirectoryStartsInNeutralDir(t *testing.T) {
	file := filepath.Join(testguard.CanonicalTempDir(t), "not-a-directory")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	for _, tc := range []struct {
		name string
		path string
	}{
		{"gone path", filepath.Join(testguard.CanonicalTempDir(t), "gone")},
		{"regular file", file},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeGitPrintsCwdOnPath(t)

			out, err := (&GitWorktree{}).runGitCommandContext(context.Background(), tc.path, "version")
			require.NoError(t, err)

			got := strings.TrimSpace(out)
			testCwd, _ := os.Getwd()
			assert.NotEqual(t, testCwd, got, "git must not start on the inherited (test-process) cwd")
			assert.Equal(t, neutralGitDir, got, "git must start in neutralGitDir")
		})
	}
}

// TestRunGitCommand_UnprovenDirectoryStillGivesTheClassifierGitsExit guards the
// contract the gate exists for. The repo-gone origin probe classifies a missing
// origin from git's own exit: `git -C <path>` fails with "cannot change to …"
// and an *exec.ExitError. Setting cmd.Dir to that path would fail the fork/exec
// with an *os.PathError instead. Starting in neutralGitDir must keep git's
// answer, and definitiveMissingRepository must still recognise it, for a gone
// path and for one that is not a directory.
func TestRunGitCommand_UnprovenDirectoryStillGivesTheClassifierGitsExit(t *testing.T) {
	sandboxHome(t)
	file := filepath.Join(testguard.CanonicalTempDir(t), "not-a-directory")
	require.NoError(t, os.WriteFile(file, nil, 0o644))
	for _, tc := range []struct {
		name string
		path string
	}{
		{"gone path", filepath.Join(testguard.CanonicalTempDir(t), "gone")},
		{"regular file", file},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := (&GitWorktree{}).runGitCommandContext(
				context.Background(), tc.path, "rev-parse", "--show-toplevel")

			require.Error(t, err, "an unusable path must fail git, not silently succeed")
			var exitErr *exec.ExitError
			require.True(t, errors.As(err, &exitErr),
				"git must run and exit non-zero, not fail to start: got %T (%v) out=%q", err, err, out)
			assert.True(t, definitiveMissingRepository(err),
				"the repo-gone classifier must still recognise git's answer, stderr=%q", exitErr.Stderr)
		})
	}
}
