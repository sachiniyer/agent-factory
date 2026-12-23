package session

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAdoptWorkspaceSeedContinuesAnOriginBranch is #5571 W8.7 for the
// workspace_seed adopt: a fresh create whose session branch already exists on
// origin with unmerged work checks that work out, and reports it, exactly as
// the clone path's continueOriginBranch does. A merged leftover and an absent
// branch still start from the default branch.
func TestAdoptWorkspaceSeedContinuesAnOriginBranch(t *testing.T) {
	for _, tc := range []struct {
		name      string
		branch    string
		continued bool
	}{
		{"open work on origin", "af/open", true},
		{"merged leftover", "af/merged", false},
		{"absent", "af/absent", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin, work, seed := newSeedRepo(t)
			gitIn(t, work, "branch", "af/merged", "main")
			gitIn(t, work, "push", "-q", "origin", "af/merged")
			gitIn(t, work, "checkout", "-q", "-b", "af/open")
			writeFile(t, work, "open.txt", "open\n")
			gitIn(t, work, "add", "open.txt")
			gitIn(t, work, "commit", "-q", "-m", "open work")
			gitIn(t, work, "push", "-q", "origin", "af/open")
			// main moves on after the seed's snapshot, so the base is fetched.
			gitIn(t, work, "checkout", "-q", "main")
			writeFile(t, work, "later.txt", "later\n")
			gitIn(t, work, "add", "later.txt")
			gitIn(t, work, "commit", "-q", "-m", "later")
			gitIn(t, work, "push", "-q", "origin", "main")

			w := &sandboxWorkspace{
				shell: localShell{},
				spec:  ProvisionSpec{CloneURL: origin, WorkspaceSeed: seed, Branch: tc.branch},
			}
			require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second))

			assert.Equal(t, tc.continued, w.continuedOriginBranch, "the create's note and continued_origin_branch")
			assert.Equal(t, tc.branch, gitIn(t, seed, "rev-parse", "--abbrev-ref", "HEAD"))
			want := gitIn(t, origin, "rev-parse", "refs/heads/main")
			if tc.continued {
				want = gitIn(t, origin, "rev-parse", "refs/heads/"+tc.branch)
			}
			assert.Equal(t, want, gitIn(t, seed, "rev-parse", "HEAD"))
			assertCleanWorktree(t, seed)
		})
	}
}

// TestContinueOriginBranchWarnsWhenTheBranchCannotBeMade: "nothing to
// continue" is silent, but a git branch that fails (a local branch of that
// name already in the clone) is logged, as it was before the rule was shared.
func TestContinueOriginBranchWarnsWhenTheBranchCannotBeMade(t *testing.T) {
	origin, work, _ := newSeedRepo(t)
	gitIn(t, work, "checkout", "-q", "-b", "af/open")
	writeFile(t, work, "open.txt", "open\n")
	gitIn(t, work, "add", "open.txt")
	gitIn(t, work, "commit", "-q", "-m", "open work")
	gitIn(t, work, "push", "-q", "origin", "af/open")

	for _, tc := range []struct {
		name, branch string
		leftover     bool
		warned       bool
	}{
		{"nothing to continue", "af/absent", false, false},
		{"the branch cannot be made", "af/open", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warnings := captureWarningLog(t)
			sessionDir := t.TempDir()
			gitIn(t, sessionDir, "clone", "-q", origin, "workspace")
			if tc.leftover {
				gitIn(t, filepath.Join(sessionDir, "workspace"), "branch", tc.branch)
			}
			w := &sandboxWorkspace{shell: localShell{}, SessionDir: sessionDir, spec: ProvisionSpec{Branch: tc.branch}}
			w.continueOriginBranch(time.Minute)
			assert.False(t, w.continuedOriginBranch)
			assert.Equal(t, tc.warned, strings.Contains(warnings.String(), "to continue failed"), warnings.String())
		})
	}
}

// TestAdoptWorkspaceSeedQuotesTheBranchName: the adopt binds the session
// branch once, shell-quoted, so a legal name holding a quote and $(…) is
// adopted as itself, and the restore arm's "not on origin" message prints it
// without running anything.
func TestAdoptWorkspaceSeedQuotesTheBranchName(t *testing.T) {
	canary := filepath.Join(t.TempDir(), "ran")
	branch := `af/q"x$(touch${IFS}` + canary + `)`
	require.NoError(t, exec.Command("git", "check-ref-format", "refs/heads/"+branch).Run(), "the name must be a legal ref")

	t.Run("create", func(t *testing.T) {
		origin, _, seed := newSeedRepo(t)
		w := &sandboxWorkspace{shell: localShell{}, spec: ProvisionSpec{CloneURL: origin, WorkspaceSeed: seed, Branch: branch}}
		require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second))
		assert.Equal(t, branch, gitIn(t, seed, "symbolic-ref", "--short", "HEAD"))
	})
	t.Run("restore of a branch not on origin", func(t *testing.T) {
		origin, _, seed := newSeedRepo(t)
		w := &sandboxWorkspace{shell: localShell{}, spec: ProvisionSpec{
			CloneURL: origin, WorkspaceSeed: seed, Branch: branch, RestoreBranch: branch,
		}}
		err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "the archived branch "+branch+" is not on origin")
	})
	assert.NoFileExists(t, canary, "no part of the branch name may run")
}
