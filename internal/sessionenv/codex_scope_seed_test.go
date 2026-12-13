package sessionenv

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// codexScopeWithCredential is a synced codex scope: a CODEX_HOME holding only
// the account's auth.json, as provisioning leaves it (#8341).
func codexScopeWithCredential(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, codexCredentialFile), []byte(`{"OPENAI_API_KEY":"sk-fixture"}`), 0o600))
	return dir
}

// codexWorktree is a real directory to trust, spelled the way codex looks it
// up: canonical.
func codexWorktree(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo-wt")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	return resolved
}

func readCodexConfig(t *testing.T, dir string) (string, map[string]any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, codexConfigFile))
	require.NoError(t, err)
	doc, err := decodeCodexConfig(data)
	require.NoError(t, err, "the seeded config must parse the way codex reads it")
	return string(data), doc
}

// captureCodexSeedWarnings collects warnCodexSeed output so a test can assert
// a skip was reported without writing to the test's stderr.
func captureCodexSeedWarnings(t *testing.T) *[]string {
	t.Helper()
	var mu sync.Mutex
	got := &[]string{}
	old := warnCodexSeed
	warnCodexSeed = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		*got = append(*got, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() { warnCodexSeed = old })
	return got
}

// The whole seed is one table: trust for the pane's own workspace, the exact
// shape codex writes for "Trust and continue" (measured on codex-cli 0.174.0:
// [projects."<path>"] trust_level = "trusted"). Nothing about approvals,
// sandbox mode or hooks is written (#8341).
func TestSeedCodexScopeDir_TrustsOnlyTheWorkspace(t *testing.T) {
	dir := codexScopeWithCredential(t)
	worktree := codexWorktree(t)
	require.True(t, seedCodexScopeDir(dir, worktree))

	raw, doc := readCodexConfig(t, dir)
	assert.Equal(t, fmt.Sprintf("[projects.%q]\ntrust_level = \"trusted\"\n", worktree), raw)
	level, ok := codexProjectTrustLevel(doc, worktree)
	require.True(t, ok)
	assert.Equal(t, "trusted", level)
	assert.Len(t, doc, 1, "only the projects table is seeded")
	assert.Len(t, doc["projects"], 1, "only the session's own workspace is trusted")
	for _, key := range []string{"approval_policy", "sandbox_mode", "hooks", "notice"} {
		_, present := doc[key]
		assert.False(t, present, "the seed never writes %s", key)
	}

	info, err := os.Stat(filepath.Join(dir, codexConfigFile))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "a new config is private")
}

// Codex looks a cwd up by its canonical path first; the seed keys trust the
// same way, so a workspace reached through a symlink still matches.
func TestSeedCodexScopeDir_KeysTheCanonicalPath(t *testing.T) {
	dir := codexScopeWithCredential(t)
	worktree := codexWorktree(t)
	link := filepath.Join(t.TempDir(), "via-link")
	require.NoError(t, os.Symlink(worktree, link))
	require.True(t, seedCodexScopeDir(dir, link))

	_, doc := readCodexConfig(t, dir)
	_, ok := codexProjectTrustLevel(doc, worktree)
	assert.True(t, ok, "trust keys on the resolved workspace")
	_, ok = codexProjectTrustLevel(doc, link)
	assert.False(t, ok, "the symlink spelling is not what codex looks up")
}

// A scope without a synced login is not a scope af provisioned for codex: no
// credential, or an empty one, seeds nothing.
func TestSeedCodexScopeDir_RequiresCredential(t *testing.T) {
	dir := t.TempDir()
	worktree := codexWorktree(t)
	assert.False(t, seedCodexScopeDir(dir, worktree))
	_, err := os.Stat(filepath.Join(dir, codexConfigFile))
	assert.True(t, os.IsNotExist(err))

	require.NoError(t, os.WriteFile(filepath.Join(dir, codexCredentialFile), nil, 0o600))
	assert.False(t, seedCodexScopeDir(dir, worktree))
	_, err = os.Stat(filepath.Join(dir, codexConfigFile))
	assert.True(t, os.IsNotExist(err))

	// And no working directory is nothing to trust.
	require.NoError(t, os.WriteFile(filepath.Join(dir, codexCredentialFile), []byte("{}"), 0o600))
	assert.False(t, seedCodexScopeDir(dir, ""))
	_, err = os.Stat(filepath.Join(dir, codexConfigFile))
	assert.True(t, os.IsNotExist(err))
}

// A config.toml an operator declared through sandbox_agent_config keeps every
// byte: the trust table is appended, the operator's keys, comments and other
// projects stand, and so does the mode they chose.
func TestSeedCodexScopeDir_AppendsToAnOperatorConfig(t *testing.T) {
	dir := codexScopeWithCredential(t)
	worktree := codexWorktree(t)
	operator := "# operator settings\nmodel = \"gpt-5\"\napproval_policy = \"on-request\"\n\n[projects.\"/srv/other\"]\ntrust_level = \"untrusted\"\n\n[tui]\nnotifications = true"
	path := filepath.Join(dir, codexConfigFile)
	require.NoError(t, os.WriteFile(path, []byte(operator), 0o640))
	require.NoError(t, os.Chmod(path, 0o640))

	require.True(t, seedCodexScopeDir(dir, worktree))
	raw, doc := readCodexConfig(t, dir)
	assert.True(t, strings.HasPrefix(raw, operator), "the operator's bytes are kept as written")
	assert.Equal(t, "on-request", doc["approval_policy"], "the operator's approval policy is theirs, untouched")
	level, _ := codexProjectTrustLevel(doc, "/srv/other")
	assert.Equal(t, "untrusted", level)
	level, _ = codexProjectTrustLevel(doc, worktree)
	assert.Equal(t, "trusted", level)
	tui, _ := doc["tui"].(map[string]any)
	assert.Equal(t, true, tui["notifications"], "a table the file ended in keeps its keys")

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())
}

// An entry for the workspace already there wins, whatever it says: an
// operator's "untrusted" is a decision, not a gap. Nothing is rewritten, and a
// second seed of an already seeded scope rewrites nothing either.
func TestSeedCodexScopeDir_ExistingEntryWinsAndReseedIsANoop(t *testing.T) {
	dir := codexScopeWithCredential(t)
	worktree := codexWorktree(t)
	path := filepath.Join(dir, codexConfigFile)
	operator := fmt.Sprintf("[projects.%q]\ntrust_level = \"untrusted\"\n", worktree)
	require.NoError(t, os.WriteFile(path, []byte(operator), 0o600))
	assert.False(t, seedCodexScopeDir(dir, worktree))
	raw, _ := readCodexConfig(t, dir)
	assert.Equal(t, operator, raw)

	fresh := codexScopeWithCredential(t)
	require.True(t, seedCodexScopeDir(fresh, worktree))
	before, err := os.Stat(filepath.Join(fresh, codexConfigFile))
	require.NoError(t, err)
	assert.False(t, seedCodexScopeDir(fresh, worktree), "a seeded scope needs no second write")
	after, err := os.Stat(filepath.Join(fresh, codexConfigFile))
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after), "no rename replaced the file")
}

// Anything the seed cannot append to without rewriting the operator's file is
// left byte-for-byte, and the skip is reported: a config codex could not
// parse, a projects value that is not a table, an inline projects table (a
// [projects."…"] header cannot extend it), and a symlink at the name.
func TestSeedCodexScopeDir_LeavesWhatItCannotAppendToAlone(t *testing.T) {
	worktree := codexWorktree(t)
	for name, content := range map[string]string{
		"invalid toml":          "model = \n[[",
		"projects not a table":  "projects = \"everything\"\n",
		"inline projects table": "projects = { \"/srv/x\" = { trust_level = \"trusted\" } }\n",
	} {
		t.Run(name, func(t *testing.T) {
			warnings := captureCodexSeedWarnings(t)
			dir := codexScopeWithCredential(t)
			path := filepath.Join(dir, codexConfigFile)
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			assert.False(t, seedCodexScopeDir(dir, worktree))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, content, string(data), "the operator's file is untouched")
			assert.NotEmpty(t, *warnings, "a skipped seed says so")
		})
	}

	t.Run("symlink", func(t *testing.T) {
		warnings := captureCodexSeedWarnings(t)
		dir := codexScopeWithCredential(t)
		target := filepath.Join(t.TempDir(), "elsewhere.toml")
		require.NoError(t, os.WriteFile(target, []byte("model = \"x\"\n"), 0o600))
		require.NoError(t, os.Symlink(target, filepath.Join(dir, codexConfigFile)))
		assert.False(t, seedCodexScopeDir(dir, worktree))
		data, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, "model = \"x\"\n", string(data), "the link's target is never written")
		info, err := os.Lstat(filepath.Join(dir, codexConfigFile))
		require.NoError(t, err)
		assert.Equal(t, os.ModeSymlink, info.Mode()&os.ModeSymlink, "the link stays a link")
		assert.NotEmpty(t, *warnings)
	})
}

// A path is a TOML key here, so every character that could end the key or
// start a new line of TOML is escaped, and the entry reads back as written.
func TestMergeCodexProjectTrust_EscapesTheKey(t *testing.T) {
	for _, key := range []string{
		`/srv/with "quotes"`,
		`/srv/back\slash`,
		"/srv/new\nline]\n[evil]\nx = 1",
		"/srv/tab\tand\x7fdel",
		"/srv/ünïcode ✓",
	} {
		dir := codexScopeWithCredential(t)
		require.True(t, mergeCodexProjectTrust(dir, key), "%q", key)
		_, doc := readCodexConfig(t, dir)
		level, ok := codexProjectTrustLevel(doc, key)
		assert.True(t, ok, "%q", key)
		assert.Equal(t, "trusted", level)
		_, injected := doc["evil"]
		assert.False(t, injected, "no key text becomes a table")
	}
}

// Sessions on one account start together: every writer's entry survives, and
// the file parses after all of them (the lock #8314 built for claude).
func TestMergeCodexProjectTrust_ConcurrentSeedsAllLand(t *testing.T) {
	setClaudeSeedLockWait(t, raceTestSeedLockWait)
	dir := codexScopeWithCredential(t)
	const writers = 16
	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mergeCodexProjectTrust(dir, fmt.Sprintf("/srv/wt-%02d", i))
		}()
	}
	wg.Wait()
	_, doc := readCodexConfig(t, dir)
	for i := range writers {
		level, _ := codexProjectTrustLevel(doc, fmt.Sprintf("/srv/wt-%02d", i))
		assert.Equal(t, "trusted", level, "writer %d", i)
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		assert.NotContains(t, entry.Name(), ".tmp", "no staging file is left behind")
	}
}

// maybeSeedCodexScope fires only on a codex pane whose admitted environment
// names the synced scope AND points CODEX_HOME at that same scope — the home
// codex will actually read. The launch command's approval flags change
// nothing about what is seeded.
func TestMaybeSeedCodexScope_Gates(t *testing.T) {
	dir := codexScopeWithCredential(t)
	worktree := codexWorktree(t)
	t.Chdir(worktree)
	scoped := []string{AccountScopeDirEnv + "=" + dir, codexHomeVar + "=" + dir}

	noConfig := func() bool {
		_, err := os.Stat(filepath.Join(dir, codexConfigFile))
		return os.IsNotExist(err)
	}
	maybeSeedCodexScope(scoped, "claude")
	assert.True(t, noConfig(), "a claude pane never writes codex's config")
	maybeSeedCodexScope([]string{codexHomeVar + "=" + dir}, "codex")
	assert.True(t, noConfig(), "no scope name, no seed")
	maybeSeedCodexScope([]string{AccountScopeDirEnv + "=" + dir}, "codex")
	assert.True(t, noConfig(), "no CODEX_HOME: codex reads another home")
	maybeSeedCodexScope([]string{AccountScopeDirEnv + "=" + dir, codexHomeVar + "=" + t.TempDir()}, "codex")
	assert.True(t, noConfig(), "CODEX_HOME elsewhere: the scope is not codex's home")

	maybeSeedCodexScope(scoped, "codex --dangerously-bypass-approvals-and-sandbox --dangerously-bypass-hook-trust")
	raw, doc := readCodexConfig(t, dir)
	assert.Equal(t, fmt.Sprintf("[projects.%q]\ntrust_level = \"trusted\"\n", worktree), raw,
		"a bypass launch seeds the same trust and nothing more: its flags already carry the bypass")
	_, present := doc["approval_policy"]
	assert.False(t, present)
}

// The claimed (local account) path does not seed codex: its scope is the
// account's registry directory, shared by every session on the account, and
// nothing session-specific is written there (#8341).
func TestApplyAccountScope_NeverSeedsALocalCodexRegistry(t *testing.T) {
	dir := codexScopeWithCredential(t)
	t.Chdir(codexWorktree(t))
	withLookup(t, func(agent, name string) (Account, error) {
		return Account{Agent: agent, Name: name, Dir: dir}, nil
	})
	_, err := applyAccountScope(nil, "codex", "main", "codex", AccountLaunchProof{})
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(dir, codexConfigFile))
	assert.True(t, os.IsNotExist(err), "the registry's config.toml is not touched")
}
