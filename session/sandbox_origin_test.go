package session

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestContinueOriginBranch is the off-box half of #5571 W8.7: in a fresh
// clone, a session branch origin holds with unmerged work becomes the local
// branch (so the agent-server's `worktree add` continues it) and is reported;
// a merged leftover and an absent branch leave the clone untouched.
func TestContinueOriginBranch(t *testing.T) {
	origin := t.TempDir()
	gitIn(t, origin, "init", "-q", "-b", "main")
	gitIn(t, origin, "commit", "-q", "--allow-empty", "-m", "base")
	gitIn(t, origin, "checkout", "-q", "-b", "af/open")
	gitIn(t, origin, "commit", "-q", "--allow-empty", "-m", "open work")
	open := gitIn(t, origin, "rev-parse", "HEAD")
	gitIn(t, origin, "checkout", "-q", "main")
	gitIn(t, origin, "branch", "af/merged", "main")

	for _, tc := range []struct {
		branch    string
		continued bool
	}{{"af/open", true}, {"af/merged", false}, {"af/absent", false}} {
		t.Run(tc.branch, func(t *testing.T) {
			sessionDir := t.TempDir()
			gitIn(t, sessionDir, "clone", "-q", origin, "workspace")
			w := &sandboxWorkspace{shell: localShell{}, SessionDir: sessionDir, spec: ProvisionSpec{Branch: tc.branch}}
			w.continueOriginBranch(time.Minute)
			require.Equal(t, tc.continued, w.continuedOriginBranch)
			ws := filepath.Join(sessionDir, "workspace")
			if tc.continued {
				require.Equal(t, open, gitIn(t, ws, "rev-parse", "refs/heads/"+tc.branch))
			} else {
				// No local branch: the agent-server starts it from origin HEAD.
				gitErr(t, ws, "rev-parse", "-q", "--verify", "refs/heads/"+tc.branch)
			}
		})
	}
}
