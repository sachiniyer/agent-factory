package session

import (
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
