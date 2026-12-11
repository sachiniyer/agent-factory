package session

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session/git"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A seed whose worktree holds af's own runtime session root — a home or
// dotfiles checkout, the natural case being the remote user's $HOME — would
// put every file af writes there after adoption (af-callback.env's token,
// the runtime identity, synced accounts) into the tree archive --push
// sweeps. The check declines it into the cold clone before anything in the
// seed is touched (#8332).
func TestAdoptWorkspaceSeedDeclinesRuntimeContainment(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, seed string) ProvisionSpec
	}{
		{
			"seed is $HOME",
			func(t *testing.T, seed string) ProvisionSpec {
				t.Setenv("HOME", seed)
				return ProvisionSpec{}
			},
		},
		{
			"seed is an ancestor of $HOME",
			func(t *testing.T, seed string) ProvisionSpec {
				home := filepath.Join(seed, "home", "user")
				require.NoError(t, os.MkdirAll(home, 0o755))
				t.Setenv("HOME", home)
				return ProvisionSpec{}
			},
		},
		{
			// A symlinked $HOME is the same directory under another
			// spelling — the comparison is physical.
			"$HOME is a symlink to the seed",
			func(t *testing.T, seed string) ProvisionSpec {
				link := filepath.Join(t.TempDir(), "home")
				require.NoError(t, os.Symlink(seed, link))
				t.Setenv("HOME", link)
				return ProvisionSpec{}
			},
		},
		{
			// A host's workspace_root moves the session root off $HOME —
			// into the seed is still inside it.
			"workspace_root inside the seed",
			func(t *testing.T, seed string) ProvisionSpec {
				t.Setenv("HOME", t.TempDir())
				root := filepath.Join(seed, "runtime")
				require.NoError(t, os.MkdirAll(root, 0o755))
				return ProvisionSpec{WorkspaceRoot: root}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin, _, seed := newSeedRepo(t)
			spec := tc.setup(t, seed)
			spec.CloneURL, spec.WorkspaceSeed, spec.Branch = origin, seed, "siyer/runtime"
			sh := &seedRecordingShell{}
			w := &sandboxWorkspace{shell: sh, spec: spec}

			err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
			var fb *seedFallbackError
			require.True(t, errors.As(err, &fb), "a runtime-containing seed falls back to the clone, got %v", err)
			assert.Contains(t, fb.Error(), "runtime session directory")
			require.Len(t, sh.scripts, 1, "declined at the check — the adopt never ran")
			assert.Equal(t, "main", gitIn(t, seed, "rev-parse", "--abbrev-ref", "HEAD"),
				"a declined seed is left exactly as found")
			assert.Empty(t, w.seedPath)
		})
	}
}

// The adopt re-runs the probe after the lease claim (a host can plant state
// in the check-to-adopt window), so the RUNTIME decline must fire there too
// — and drop this attempt's own lease on the way out.
func TestAdoptScriptDeclinesRuntimeContainment(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	t.Setenv("HOME", seed)
	script := workspaceSeedAdoptScript(seed, "siyer/runtime", "", origin, "", sessionRootDir(ProvisionSpec{}))
	out, err := localShell{}.Run(time.Minute, script, nil, true)
	require.Error(t, err, string(out))
	assert.Contains(t, workspaceSeedFallbackReason(string(out)), "runtime session directory", string(out))
	gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
	assert.NoFileExists(t, filepath.Join(gd, git.SeedLeaseFileName), "the decline drops this attempt's lease")
	assert.Equal(t, "main", gitIn(t, seed, "rev-parse", "--abbrev-ref", "HEAD"))
}

// The containment test compares whole path components: a session root that
// merely shares the seed's name as a string prefix is a sibling, not inside.
func TestAdoptWorkspaceSeedAcceptsASiblingRuntimeRoot(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	t.Setenv("HOME", t.TempDir())
	root := seed + "-runtime"
	require.NoError(t, os.MkdirAll(root, 0o755))
	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/runtime",
			WorkspaceRoot: root,
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second))
	assert.Equal(t, seed, w.seedPath)
}

func TestWorkspaceSeedCheckVerdictRuntimeFallsBack(t *testing.T) {
	w := &sandboxWorkspace{spec: ProvisionSpec{CloneURL: "https://github.com/acme/widgets.git"}}
	err := w.workspaceSeedCheckVerdict("/home/u", "RUNTIME the workspace holds af's runtime session directory\n")
	var fb *seedFallbackError
	require.True(t, errors.As(err, &fb), "RUNTIME is a clone fallback, not a hard refusal: %v", err)
	assert.Contains(t, fb.Error(), "runtime session directory")
}
