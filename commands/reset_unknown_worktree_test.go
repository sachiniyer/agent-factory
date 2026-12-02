package commands

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	git "github.com/sachiniyer/agent-factory/session/git"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #8142 C1 — within one `af reset`, a worktree whose state cannot be proven
// keeps its registration and its branch.
//
// On master the per-worktree refusal covered only that worktree's own
// RemoveWorktreeDir call: a sibling's repo-wide `git worktree prune` still
// dropped the refused worktree's registration (git reads an uninspectable
// gitdir target as gone), and the branch pass then deleted its branch — so
// the printed "nothing was pruned or deleted for it" was a lie by the time
// reset exited. These tests seed a real repo, a real throwaway AF home, and
// a genuinely unreadable worktree parent (chmod 000), then drive the real
// planFactoryReset → executeFactoryReset path.

// seedUnreadablePairRepo builds a repo holding two AF session worktrees —
// "refused", under a parent dir the test will chmod 000, and "sibling" — and
// writes their records in the order refusedFirst selects, so the plan's
// worktree pass visits them in that order.
func seedUnreadablePairRepo(t *testing.T, home string, refusedFirst bool) (repo, repoID, wtParent, refusedWT, siblingWT string) {
	t.Helper()
	repo = t.TempDir()
	runGit(t, repo, "init", "-q")
	writeFile(t, filepath.Join(repo, "README.md"), "hi")
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-q", "-m", "init")
	runGit(t, repo, "branch", "-M", "master")

	wtParent = t.TempDir()
	refusedWT = filepath.Join(wtParent, "wt")
	runGit(t, repo, "worktree", "add", "-q", "-b", "af-refused", refusedWT)
	siblingWT = filepath.Join(home, "worktrees", "sibling")
	runGit(t, repo, "worktree", "add", "-q", "-b", "af-sibling", siblingWT)

	repoID = config.RepoIDFromRoot(repo)
	refusedRec := session.InstanceData{
		Title: "refused", Path: repo, Liveness: session.LiveReady,
		Worktree: session.GitWorktreeData{
			RepoPath: repo, WorktreePath: refusedWT,
			BranchName: "af-refused", BranchCreatedByUs: boolPtr(true),
		},
	}
	siblingRec := session.InstanceData{
		Title: "sibling", Path: repo, Liveness: session.LiveReady,
		Worktree: session.GitWorktreeData{
			RepoPath: repo, WorktreePath: siblingWT,
			BranchName: "af-sibling", BranchCreatedByUs: boolPtr(true),
		},
	}
	recs := []session.InstanceData{refusedRec, siblingRec}
	if !refusedFirst {
		recs = []session.InstanceData{siblingRec, refusedRec}
	}
	raw, err := json.Marshal(recs)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.SaveRepoInstances(repoID, raw); err != nil {
		t.Fatal(err)
	}
	return repo, repoID, wtParent, refusedWT, siblingWT
}

// THE SIBLING PRUNE, END TO END, BOTH ORDERS. However the worktree pass
// reaches them, the refused worktree must exit the reset with its directory,
// its git registration, its branch and its session record all intact — and
// the reset must SAY it kept the branch — while the healthy sibling is
// removed completely, so the guard never widens into skipping real work.
func TestFactoryReset_UnreadableWorktreeKeepsRegistrationAndBranch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod-based EACCES is bypassed by root; this scenario needs a non-root uid")
	}
	for _, refusedFirst := range []bool{true, false} {
		name := "refused worktree removed before its sibling"
		if !refusedFirst {
			name = "refused worktree removed after its sibling"
		}
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("AGENT_FACTORY_HOME", home)
			t.Chdir(t.TempDir())

			repo, repoID, wtParent, refusedWT, siblingWT := seedUnreadablePairRepo(t, home, refusedFirst)
			require.NoError(t, os.Chmod(wtParent, 0o000))
			t.Cleanup(func() { _ = os.Chmod(wtParent, 0o755) })

			plan, err := planFactoryReset()
			require.NoError(t, err)
			require.Len(t, plan.worktreeTargets, 2)
			first := refusedWT
			if !refusedFirst {
				first = siblingWT
			}
			require.Equal(t, first, plan.worktreeTargets[0].path,
				"the plan must visit the worktrees in the order this subtest seeds")

			summary, err := executeFactoryReset(plan)
			require.Error(t, err, "a refused worktree must make the reset report a partial failure")
			assert.True(t, errors.Is(err, git.ErrWorktreeStillRegistered),
				"the refusal must stay classifiable, got %v", err)

			require.NoError(t, os.Chmod(wtParent, 0o755))

			// The refused worktree kept EVERYTHING.
			assert.DirExists(t, refusedWT, "the refused worktree's checkout must survive")
			assert.FileExists(t, filepath.Join(refusedWT, ".git"),
				"its .git pointer must still bind a live registration, not dangle")
			listing := runGit(t, repo, "worktree", "list", "--porcelain")
			assert.Contains(t, listing, refusedWT,
				"the refused worktree's registration must survive every prune in the run")
			assert.True(t, branchExists(repo, "af-refused"),
				"the branch pass must not delete a refused worktree's branch")
			assert.Equal(t, []string{"refused"}, loadInstanceTitles(t, repoID),
				"exactly the refused session's record must be retained")

			// And reset SAID so — the refusal message is still true at exit.
			assert.Contains(t, err.Error(), "kept branch af-refused",
				"the reset must report that it skipped the refused worktree's branch")
			var printed strings.Builder
			printResetSummary(&printed, summary)
			assert.Contains(t, printed.String(), "branch(es) were kept",
				"the summary must report the kept branch")

			// The healthy sibling was fully removed: dir, registration,
			// branch, record — the guard must not widen into skipping work.
			assert.NoDirExists(t, siblingWT)
			assert.NotContains(t, listing, siblingWT)
			assert.False(t, branchExists(repo, "af-sibling"))

			assert.Equal(t, 1, summary.blocked, "one worktree was refused")
			assert.Equal(t, 1, summary.branches, "only the sibling's branch was deleted")
			assert.Equal(t, 0, summary.unverified, "no branch delete was attempted and left unproven")
		})
	}
}

// THE LONE UNREADABLE WORKTREE. With no sibling at all, the branch pass on
// master still attempted `git branch -D` — which git happened to refuse on a
// checked-out branch, surfacing as a spurious "could not be confirmed
// deleted" error. The skip must be DELIBERATE: no delete attempted, the keep
// reported, and registration, branch and record all intact.
func TestFactoryReset_LoneUnreadableWorktreeKeepsRegistrationAndBranch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod-based EACCES is bypassed by root; this scenario needs a non-root uid")
	}
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	t.Chdir(t.TempDir())

	repo := t.TempDir()
	runGit(t, repo, "init", "-q")
	runGit(t, repo, "commit", "-q", "--allow-empty", "-m", "init")
	runGit(t, repo, "branch", "-M", "master")

	wtParent := t.TempDir()
	loneWT := filepath.Join(wtParent, "wt")
	runGit(t, repo, "worktree", "add", "-q", "-b", "af-lone", loneWT)

	repoID := config.RepoIDFromRoot(repo)
	recs := []session.InstanceData{{
		Title: "lone", Path: repo, Liveness: session.LiveReady,
		Worktree: session.GitWorktreeData{
			RepoPath: repo, WorktreePath: loneWT,
			BranchName: "af-lone", BranchCreatedByUs: boolPtr(true),
		},
	}}
	raw, err := json.Marshal(recs)
	require.NoError(t, err)
	require.NoError(t, config.SaveRepoInstances(repoID, raw))

	require.NoError(t, os.Chmod(wtParent, 0o000))
	t.Cleanup(func() { _ = os.Chmod(wtParent, 0o755) })

	plan, err := planFactoryReset()
	require.NoError(t, err)

	summary, err := executeFactoryReset(plan)
	require.Error(t, err, "a refused worktree must make the reset report a partial failure")
	assert.True(t, errors.Is(err, git.ErrWorktreeStillRegistered),
		"the refusal must stay classifiable, got %v", err)

	// The skip is deliberate and reported — not an unverified failure.
	assert.Equal(t, 0, summary.unverified,
		"the branch pass must not attempt a delete it cannot prove")
	assert.NotContains(t, err.Error(), "delete branch af-lone",
		"no branch delete may be attempted on a refused worktree's branch")
	assert.Contains(t, err.Error(), "kept branch af-lone",
		"the reset must report that it kept the refused worktree's branch")
	var printed strings.Builder
	printResetSummary(&printed, summary)
	assert.Contains(t, printed.String(), "branch(es) were kept",
		"the summary must report the kept branch")

	require.NoError(t, os.Chmod(wtParent, 0o755))

	assert.DirExists(t, loneWT, "the refused worktree's checkout must survive")
	listing := runGit(t, repo, "worktree", "list", "--porcelain")
	assert.Contains(t, listing, loneWT, "its registration must survive")
	assert.True(t, branchExists(repo, "af-lone"), "its branch must survive")
	assert.Equal(t, []string{"lone"}, loadInstanceTitles(t, repoID),
		"its session record must be retained")
	assert.Equal(t, 1, summary.blocked)
	assert.Equal(t, 0, summary.branches, "no branch was deleted")
}
