package session

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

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
	commit := func(name string) {
		require.NoError(t, os.WriteFile(filepath.Join(origin, name), []byte(name), 0o644))
		gitIn(t, origin, "add", name)
		gitIn(t, origin, "commit", "-q", "-m", name)
	}
	gitIn(t, origin, "checkout", "-q", "-b", "af/open")
	commit("open.txt")
	open := gitIn(t, origin, "rev-parse", "HEAD")
	gitIn(t, origin, "checkout", "-q", "-b", "af/squashed", "main")
	commit("squashed.txt")
	gitIn(t, origin, "checkout", "-q", "main")
	gitIn(t, origin, "branch", "af/merged", "main")
	gitIn(t, origin, "merge", "-q", "--squash", "af/squashed")
	gitIn(t, origin, "commit", "-q", "-m", "squash")
	commit("later.txt")

	for _, tc := range []struct {
		branch    string
		continued bool
	}{{"af/open", true}, {"af/merged", false}, {"af/squashed", false}, {"af/absent", false}} {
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

// TestUnreachableOriginHint is #5571 W2.12 (LG-20): a clone failure names what
// in origin the remote host cannot reach — a path on the daemon's machine, a
// loopback name, or a dotless host that may be a daemon-side ssh_config alias.
func TestUnreachableOriginHint(t *testing.T) {
	for _, tc := range []struct{ url, want string }{
		{"/srv/repo", "is a path on the daemon's machine"},
		{"file:///srv/repo.git", "is a path on the daemon's machine"},
		{"../repo", "is a path on the daemon's machine"},
		{"~/repo", "is a path on the daemon's machine"},
		{"repo", "is a path on the daemon's machine"},
		{"some/dir:with-colon", "is a path on the daemon's machine"},
		{"work-gh:org/repo.git", `host "work-gh" has no domain`},
		{"git@work-gh:org/repo.git", `host "work-gh" has no domain`},
		{"ssh://git@buildbox:2222/org/repo.git", `host "buildbox" has no domain`},
		{"ssh://localhost/srv/repo.git", `host "localhost" is a loopback name`},
		{"http://127.0.0.1:3000/org/repo.git", `host "127.0.0.1" is a loopback name`},
		{"ssh://[::1]/srv/repo.git", `host "::1" is a loopback name`},
		{"https://github.com/org/repo.git", ""},
		{"git@github.com:org/repo.git", ""},
		{"ssh://git@git.example.com:2222/org/repo.git", ""},
		{"ssh://[2001:db8::1]/repo.git", ""},
	} {
		got := unreachableOriginHint(tc.url)
		if tc.want == "" {
			assert.Empty(t, got, tc.url)
		} else {
			assert.Contains(t, got, tc.want, tc.url)
		}
	}
}

// TestCloneWorkspaceNamesUnreachableOrigin pins the hint on a real failed
// clone: the error names the path origin as the daemon's and keeps git's own
// output.
func TestCloneWorkspaceNamesUnreachableOrigin(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "not-on-this-host")
	w := &sandboxWorkspace{shell: localShell{}, SessionDir: t.TempDir(), spec: ProvisionSpec{CloneURL: missing}}
	err := w.cloneWorkspace(time.Minute, time.Minute)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is a path on the daemon's machine, which the remote host cannot read")
	assert.Contains(t, err.Error(), "does not exist", "git's own diagnostic is kept")
}

// echoingFailShell fails every command with output that echoes a URL, as git
// does when a clone cannot reach its origin.
type echoingFailShell struct{ out string }

func (s echoingFailShell) Run(time.Duration, string, io.Reader, bool) ([]byte, error) {
	return []byte(s.out), errors.New("exit status 128")
}

// TestCloneWorkspaceRedactsOriginCredential: an origin URL carrying a password
// must not reach the clone-failure error, neither from the URL af prints nor
// from git's echoed output.
func TestCloneWorkspaceRedactsOriginCredential(t *testing.T) {
	// The brief's URL (a dotless host, so the hinted message) and one with a
	// domain, which gets the generic message.
	for _, url := range []string{"https://user:secret@host/x.git", "https://user:secret@git.example.com/x.git"} {
		w := &sandboxWorkspace{
			shell:      echoingFailShell{out: "fatal: unable to access '" + url + "/': Could not resolve host"},
			SessionDir: t.TempDir(), spec: ProvisionSpec{CloneURL: url},
		}
		err := w.cloneWorkspace(time.Minute, time.Minute)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), ":secret@", url)
		assert.Contains(t, err.Error(), "user:[redacted-secret]@", url)
	}
}
