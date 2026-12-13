package apiclient

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
)

func isolate(t *testing.T) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	t.Setenv(envDaemonURL, "")
	t.Setenv(envDaemonToken, "")
	oldU, oldT := FlagDaemonURL, FlagDaemonToken
	FlagDaemonURL, FlagDaemonToken = "", ""
	t.Cleanup(func() { FlagDaemonURL, FlagDaemonToken = oldU, oldT })
}

func TestSavedTargetPrecedenceFlagEnvSaved(t *testing.T) {
	isolate(t)
	require.False(t, IsRemoteTarget())
	require.Equal(t, TargetLocal, ResolveTargetInfo().Source)

	require.NoError(t, SaveTarget(SavedTarget{URL: "http://saved:8443", Token: "saved-tok"}))
	info := ResolveTargetInfo()
	require.Equal(t, "http://saved:8443", info.URL)
	require.Equal(t, TargetSaved, info.Source)
	require.True(t, info.HasToken)
	require.True(t, IsRemoteTarget())

	t.Setenv(envDaemonURL, "http://env:1")
	info = ResolveTargetInfo()
	require.Equal(t, "http://env:1", info.URL)
	require.Equal(t, TargetEnv, info.Source)

	FlagDaemonURL = "http://flag:2"
	info = ResolveTargetInfo()
	require.Equal(t, "http://flag:2", info.URL)
	require.Equal(t, TargetFlag, info.Source)
}

// A saved token must never ride along to a host named some other way.
func TestSavedTokenIsNeverPairedWithAFlagOrEnvURL(t *testing.T) {
	isolate(t)
	require.NoError(t, SaveTarget(SavedTarget{URL: "http://saved:8443", Token: "saved-tok"}))

	FlagDaemonURL = "http://other:1"
	_, tok := resolveTarget()
	require.Empty(t, tok, "the saved token must not be sent to a flag-named host")

	FlagDaemonURL = ""
	t.Setenv(envDaemonURL, "http://other:1")
	_, tok = resolveTarget()
	require.Empty(t, tok, "nor to an env-named host")

	t.Setenv(envDaemonURL, "")
	t.Setenv(envDaemonToken, "rotated")
	u, tok := resolveTarget()
	require.Equal(t, "http://saved:8443", u)
	require.Equal(t, "rotated", tok, "an explicit token overrides the saved one for the saved url")
}

func TestHasDaemonTokenIgnoresTheSavedOperatorToken(t *testing.T) {
	isolate(t)
	require.NoError(t, SaveTarget(SavedTarget{URL: "http://saved:8443", Token: "saved-tok"}))
	require.False(t, HasDaemonToken(), "a saved operator token is not a sandbox identity")
}

func TestSavedTargetFileIs0600(t *testing.T) {
	isolate(t)
	require.NoError(t, SaveTarget(SavedTarget{URL: "http://saved:8443", Token: "t"}))
	path, err := SavedTargetPath()
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

// Fail closed: a damaged saved target must not turn into "use the local daemon".
func TestDamagedSavedTargetFailsClosed(t *testing.T) {
	for name, mutate := range map[string]func(path string){
		"loose mode": func(p string) { require.NoError(t, os.Chmod(p, 0o644)) },
		"malformed":  func(p string) { require.NoError(t, os.WriteFile(p, []byte("{nope"), 0o600)) },
		"bad url":    func(p string) { require.NoError(t, os.WriteFile(p, []byte(`{"url":"ftp://x"}`), 0o600)) },
	} {
		t.Run(name, func(t *testing.T) {
			isolate(t)
			require.NoError(t, SaveTarget(SavedTarget{URL: "http://saved:8443", Token: "t"}))
			path, _ := SavedTargetPath()
			mutate(path)
			require.True(t, IsRemoteTarget(), "must not read as local")
			_, err := NewTargeted()
			require.Error(t, err)
			require.True(t, strings.Contains(err.Error(), "af target clear") || strings.Contains(err.Error(), "chmod") || strings.Contains(err.Error(), "af target set"))
		})
	}
}

func TestSaveTargetRejectsInvalidURLAndClearIsIdempotent(t *testing.T) {
	isolate(t)
	require.Error(t, SaveTarget(SavedTarget{URL: "not a url"}))
	require.NoError(t, ClearSavedTarget())
	require.NoError(t, SaveTarget(SavedTarget{URL: "http://saved:8443"}))
	require.NoError(t, ClearSavedTarget())
	require.False(t, IsRemoteTarget())
}

// #3672: SaveTarget writes client-target.json through the refusing writer, so a
// symlinked saved target is an arrangement af will not honour on write. The
// deleter ClearSavedTarget backs `af target clear` must refuse the same link
// rather than unlinking it — otherwise clear destroys the user's link while the
// secret-bearing JSON survives at the link's target, outside AF home and af's
// knowledge, and `af target clear` reports success. Both ends act on the link
// or neither does.
func TestClearSavedTargetRefusesToUnlinkASymlink(t *testing.T) {
	isolate(t)

	// Place the credential JSON in a directory outside the AF home, then make
	// the saved-target path a symlink to it — the dotfiles-style arrangement
	// the #3672 asymmetry is about.
	target := filepath.Join(t.TempDir(), "client-target.json")
	require.NoError(t, os.WriteFile(target, []byte(`{"url":"http://saved:8443","token":"super-secret-token"}`+"\n"), 0o600))

	link, err := SavedTargetPath()
	require.NoError(t, err)
	require.NoError(t, os.Symlink(target, link))

	// The write half already refused the link; assert it for the pairing.
	require.ErrorIs(t, SaveTarget(SavedTarget{URL: "http://saved:8443", Token: "rotated"}), config.ErrManagedFileSymlink,
		"the writer refuses a symlink, as the pairing requires")

	// The delete half must refuse the same link, not unlink it.
	err = ClearSavedTarget()
	require.Error(t, err)
	assert.ErrorIs(t, err, config.ErrManagedFileSymlink)
	assert.Contains(t, err.Error(), link, "the error names the link")
	assert.Contains(t, err.Error(), target, "and the target it points at")

	info, lerr := os.Lstat(link)
	require.NoError(t, lerr)
	assert.Equal(t, os.ModeSymlink, info.Mode()&os.ModeSymlink,
		"the link the user made survives a refused clear")

	got, rerr := os.ReadFile(target)
	require.NoError(t, rerr)
	assert.True(t, strings.Contains(string(got), "super-secret-token"),
		"and the credential JSON at the target is untouched")
}

// A regular saved target is removed, and clearing nothing is still not an error,
// so the guard did not turn clear into a no-op for the ordinary paths.
func TestClearSavedTargetRemovesRegularFileAndClearsNothingIsNotAnError(t *testing.T) {
	isolate(t)

	require.NoError(t, SaveTarget(SavedTarget{URL: "http://saved:8443", Token: "t"}))
	link, err := SavedTargetPath()
	require.NoError(t, err)
	require.NoError(t, ClearSavedTarget())
	assert.NoFileExists(t, link, "a regular saved target is removed")

	// Clearing an already-absent path is the idempotent path ENOENT passes through.
	require.NoError(t, ClearSavedTarget())
}
