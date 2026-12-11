package sessionenv

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func claudeScopeWithCredential(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, claudeCredentialFile), []byte(`{"claudeAiOauth":{"x":1}}`), 0o600))
	return dir
}

func readJSONFile(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	doc := map[string]any{}
	require.NoError(t, json.Unmarshal(data, &doc))
	return doc
}

// A synced scope holds only .credentials.json: the seed must create the state
// file with onboarding done and trust for the pane's worktree, WITHOUT the
// bypass keys when the launch is not in bypass mode (#8296).
func TestMergeClaudeFirstRun_NonBypassSeedsOnboardingAndTrust(t *testing.T) {
	dir := t.TempDir()
	worktree := filepath.Join(t.TempDir(), "repo-wt")
	require.True(t, mergeClaudeFirstRun(dir, worktree, false))

	doc := readJSONFile(t, filepath.Join(dir, claudeConfigFile))
	assert.Equal(t, true, doc["hasCompletedOnboarding"])
	assert.Equal(t, "dark", doc["theme"])
	_, hasBypass := doc["bypassPermissionsModeAccepted"]
	assert.False(t, hasBypass, "non-bypass launch must not seed bypass acceptance")

	projects, ok := doc["projects"].(map[string]any)
	require.True(t, ok)
	project, ok := projects[worktree].(map[string]any)
	require.True(t, ok, "trust must key on the worktree path claude sees")
	assert.Equal(t, true, project["hasTrustDialogAccepted"])
	assert.Equal(t, float64(1), project["projectOnboardingSeenCount"])
	assert.NotNil(t, project["allowedTools"])
	assert.NotNil(t, project["history"])
	_, projectBypass := project["bypassPermissionsModeAccepted"]
	assert.False(t, projectBypass)

	_, err := os.Stat(filepath.Join(dir, claudeSettingsFile))
	assert.True(t, os.IsNotExist(err), "settings.json is only written for bypass launches")
}

// A bypass launch needs both persisted acceptances: .claude.json's
// bypassPermissionsModeAccepted AND settings.json's
// skipDangerousModePermissionPrompt (#8296).
func TestMergeClaudeFirstRun_BypassAddsAcceptanceAndSettings(t *testing.T) {
	dir := t.TempDir()
	worktree := filepath.Join(t.TempDir(), "repo-wt")
	require.True(t, mergeClaudeFirstRun(dir, worktree, true))

	doc := readJSONFile(t, filepath.Join(dir, claudeConfigFile))
	assert.Equal(t, true, doc["bypassPermissionsModeAccepted"])
	project := doc["projects"].(map[string]any)[worktree].(map[string]any)
	assert.Equal(t, true, project["bypassPermissionsModeAccepted"])

	settings := readJSONFile(t, filepath.Join(dir, claudeSettingsFile))
	assert.Equal(t, true, settings["skipDangerousModePermissionPrompt"])
}

// The seed merges, never copies: existing top-level keys, other projects and
// operator choices inside the same project entry survive (#8296).
func TestMergeClaudeFirstRun_MergesIntoExistingFile(t *testing.T) {
	dir := t.TempDir()
	worktree := filepath.Join(t.TempDir(), "repo-wt")
	existing := map[string]any{
		"theme":                  "light",
		"customOperatorKey":      "keep-me",
		"hasCompletedOnboarding": true,
		"projects": map[string]any{
			"/other/path": map[string]any{"history": []any{"old"}, "hasTrustDialogAccepted": true},
			worktree:      map[string]any{"allowedTools": []any{"Bash(ls)"}, "hasTrustDialogAccepted": false},
		},
	}
	data, err := json.Marshal(existing)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, claudeConfigFile), data, 0o600))

	require.True(t, mergeClaudeFirstRun(dir, worktree, false))
	doc := readJSONFile(t, filepath.Join(dir, claudeConfigFile))
	assert.Equal(t, "light", doc["theme"], "operator's theme wins")
	assert.Equal(t, "keep-me", doc["customOperatorKey"])
	projects := doc["projects"].(map[string]any)
	assert.Len(t, projects, 2)
	other := projects["/other/path"].(map[string]any)
	assert.Equal(t, []any{"old"}, other["history"])
	mine := projects[worktree].(map[string]any)
	assert.Equal(t, []any{"Bash(ls)"}, mine["allowedTools"], "existing project keys are not rewritten")
	assert.Equal(t, false, mine["hasTrustDialogAccepted"], "a recorded answer is not overridden")
	assert.Equal(t, float64(1), mine["projectOnboardingSeenCount"], "missing keys are merged in")
}

// A file af cannot parse is the operator's or a declared sandbox_agent_config
// file: leave it alone rather than clobber it (#8296).
func TestMergeClaudeFirstRun_LeavesCorruptFileAlone(t *testing.T) {
	captureClaudeSeedWarnings(t)
	dir := t.TempDir()
	path := filepath.Join(dir, claudeConfigFile)
	require.NoError(t, os.WriteFile(path, []byte(`{"projects": [not json`), 0o600))
	assert.False(t, mergeClaudeFirstRun(dir, t.TempDir(), false))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, `{"projects": [not json`, string(data))

	// A valid JSON file that is not an object is not claude's state file shape.
	require.NoError(t, os.WriteFile(path, []byte(`["list"]`), 0o600))
	assert.False(t, mergeClaudeFirstRun(dir, t.TempDir(), false))
}

// Seeding requires the synced credential: hasCompletedOnboarding also skips
// the sign-in step, so seeding without a credential hands the user a dead-end
// prompt (#8296).
func TestSeedClaudeScopeDir_RequiresCredential(t *testing.T) {
	dir := t.TempDir() // no .credentials.json
	t.Chdir(t.TempDir())
	seedClaudeScopeDir(dir, "claude --dangerously-skip-permissions")
	_, err := os.Stat(filepath.Join(dir, claudeConfigFile))
	assert.True(t, os.IsNotExist(err))

	// An empty credential file is no credential either.
	require.NoError(t, os.WriteFile(filepath.Join(dir, claudeCredentialFile), nil, 0o600))
	seedClaudeScopeDir(dir, "claude")
	_, err = os.Stat(filepath.Join(dir, claudeConfigFile))
	assert.True(t, os.IsNotExist(err))
}

func TestSeedClaudeScopeDir_SeedsWithCredential(t *testing.T) {
	dir := claudeScopeWithCredential(t)
	worktree := filepath.Join(t.TempDir(), "wt")
	require.NoError(t, os.MkdirAll(worktree, 0o755))
	t.Chdir(worktree)
	seedClaudeScopeDir(dir, "claude --dangerously-skip-permissions")
	doc := readJSONFile(t, filepath.Join(dir, claudeConfigFile))
	assert.Equal(t, true, doc["hasCompletedOnboarding"])
	assert.Equal(t, true, doc["bypassPermissionsModeAccepted"])
	_, ok := doc["projects"].(map[string]any)[worktree]
	assert.True(t, ok, "trust keys on the pane's actual cwd")
}

func TestClaudeBypassRequested_SpellingVariants(t *testing.T) {
	for command, want := range map[string]bool{
		"claude --dangerously-skip-permissions":            true,
		"/opt/tools/claude --dangerously-skip-permissions": true,
		"claude --permission-mode bypassPermissions":       true,
		"claude --permission-mode=bypassPermissions":       true,
		"claude":                                               false,
		"claude --permission-mode plan":                        false,
		"claude --permission-mode dontAsk":                     false,
		"claude --allow-dangerously-skip-permissions":          false,
		"echo claude && claude --dangerously-skip-permissions": false, // not one literal call
		"claude --dangerously-skip-permissions-$HOME":          false,
	} {
		assert.Equal(t, want, claudeBypassRequested(command), command)
	}
}

// maybeSeedClaudeScope fires only on a claude pane whose admitted environment
// carries the scope dir (#8296): no claude, no scope name, no write.
func TestMaybeSeedClaudeScope_Gates(t *testing.T) {
	dir := claudeScopeWithCredential(t)
	t.Chdir(t.TempDir())

	// Non-claude command: nothing.
	maybeSeedClaudeScope([]string{AccountScopeDirEnv + "=" + dir}, "codex")
	_, err := os.Stat(filepath.Join(dir, claudeConfigFile))
	assert.True(t, os.IsNotExist(err))

	// Name absent from the admitted environment: nothing.
	maybeSeedClaudeScope([]string{"HOME=/tmp"}, "claude --dangerously-skip-permissions")
	_, err = os.Stat(filepath.Join(dir, claudeConfigFile))
	assert.True(t, os.IsNotExist(err))

	// Both present: the pane execs claude under the synced scope.
	maybeSeedClaudeScope([]string{AccountScopeDirEnv + "=" + dir}, "claude --dangerously-skip-permissions")
	doc := readJSONFile(t, filepath.Join(dir, claudeConfigFile))
	assert.Equal(t, true, doc["hasCompletedOnboarding"])
	assert.Equal(t, true, doc["bypassPermissionsModeAccepted"])
}

// The claimed (local account) path seeds through applyNamedAccountScope, after
// the boundary is proven — a failed scope must not write anything.
func TestApplyAccountScope_SeedsClaudeFirstRun(t *testing.T) {
	dir := claudeScopeWithCredential(t)
	t.Chdir(t.TempDir())
	withLookup(t, func(agent, name string) (Account, error) {
		return Account{Agent: agent, Name: name, Dir: dir}, nil
	})

	environ, err := applyAccountScope(nil, "claude", "work", "claude", AccountLaunchProof{})
	require.NoError(t, err)
	doc := readJSONFile(t, filepath.Join(dir, claudeConfigFile))
	assert.Equal(t, true, doc["hasCompletedOnboarding"])
	require.NotEmpty(t, environ)

	// A codex scope never touches claude's files.
	codexDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte("{}"), 0o600))
	withLookup(t, func(agent, name string) (Account, error) {
		return Account{Agent: agent, Name: name, Dir: codexDir}, nil
	})
	_, err = applyAccountScope(nil, "codex", "main", "codex", AccountLaunchProof{})
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(codexDir, claudeConfigFile))
	assert.True(t, os.IsNotExist(err))
}
