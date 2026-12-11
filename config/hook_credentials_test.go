package config

import (
	"path/filepath"
	"testing"

	aflog "github.com/sachiniyer/agent-factory/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// [hook_credentials] is the identity-policy table (#5571): `agent` lends a
// project's provision_cmd hook sandboxes the session's registered account.
// It parses as a table, merges field-wise across the global and personal
// per-project layers — never a checked-in repo file — and is written by
// `af config set hook_credentials.agent`. The in-repo rejection itself is
// covered by the manifest-derived sweep (inRepoGlobalOnlyKeys is computed
// from the same Sources set this table declares).
func TestHookCredentialsParsesAndLayers(t *testing.T) {
	home, repoRoot, project := registeredTestProject(t)
	writeGlobalTOML(t, home, "[hook_credentials]\nagent = true\n")

	resolved, err := ResolveConfig(repoRoot)
	require.NoError(t, err)
	assert.True(t, resolved.HookCredentials.Agent, "the global opt-in resolves")

	value, ok := resolved.ResolvedValue("hook_credentials")
	require.True(t, ok)
	assert.Equal(t, SourceGlobal.String(), value.Origins["agent"].Layer)

	// The personal per-project layer narrows the global opt-in field-wise —
	// the same MergeTableByField merge account_handoff runs.
	writePersonalConfig(t, project.ID, "[hook_credentials]\nagent = false\n")
	resolved, err = ResolveConfig(repoRoot)
	require.NoError(t, err)
	assert.False(t, resolved.HookCredentials.Agent,
		"a personal agent = false narrows the global opt-in for this project")

	leaf, ok := resolved.ResolvedValuePath("hook_credentials.agent")
	require.True(t, ok)
	assert.Equal(t, SourceProjectPersonal.String(), leaf.Winner.Layer)
	assert.Equal(t, false, leaf.Value)
}

// An absent table resolves to the compiled default — nothing is lent — and a
// global save round-trips through the same LoadConfig path `af config set`
// writes to.
func TestHookCredentialsDefaultAndSetRoundTrip(t *testing.T) {
	home, repoRoot, _ := registeredTestProject(t)
	_ = home

	resolved, err := ResolveConfig(repoRoot)
	require.NoError(t, err)
	assert.False(t, resolved.HookCredentials.Agent, "an absent table lends nothing")
	assert.Equal(t, defaultHookCredentialsConfig(), resolved.HookCredentials)

	cfg, err := LoadConfig()
	require.NoError(t, err)
	cfg.HookCredentials.Agent = true
	require.NoError(t, SaveConfig(cfg))

	reloaded, err := LoadConfig()
	require.NoError(t, err)
	assert.True(t, reloaded.HookCredentials.Agent,
		"the table a global save wrote loads back — the file `af config set hook_credentials.agent true` maintains")
}

// [hook_credentials] (#5571) is the opt-in that lends the daemon's GitHub
// authority to a provision_cmd hook sandbox. It is settable globally or per
// personal project, off by default, and a repository can never carry it — the
// same identity-policy boundary push_credentials enforces.

func TestHookCredentialsAreOffByDefault(t *testing.T) {
	cfg, err := parseConfigTOML([]byte("schema_version = 1\n"), "config.toml")
	require.NoError(t, err)
	assert.False(t, cfg.HookCredentials.Push, "nothing is lent unless the operator says so")
}

func TestHookCredentialsLoadFromTheGlobalConfig(t *testing.T) {
	cfg, err := parseConfigTOML([]byte("[hook_credentials]\npush = true\n"), "config.toml")
	require.NoError(t, err)
	assert.True(t, cfg.HookCredentials.Push)

	cfg, err = parseConfigTOML([]byte("[hook_credentials]\npush = false\n"), "config.toml")
	require.NoError(t, err)
	assert.False(t, cfg.HookCredentials.Push)
}

func TestHookCredentialsSetThroughTheConfigWriter(t *testing.T) {
	writeTempConfig(t, "schema_version = 1\n")
	_, err := SetGlobalConfigValue("hook_credentials.push", "true")
	require.NoError(t, err)
	cfg, err := LoadConfig()
	require.NoError(t, err)
	assert.True(t, cfg.HookCredentials.Push)

	// The whole-table JSON spelling writes the same leaf.
	_, err = SetGlobalConfigValue("hook_credentials", `{"push":false}`)
	require.NoError(t, err)
	cfg, err = LoadConfig()
	require.NoError(t, err)
	assert.False(t, cfg.HookCredentials.Push)
}

// A repository must never grant its own hook sandboxes the operator's GitHub
// authority: a checked-in [hook_credentials] is a load error, not silently
// ignored — the #3174 boundary, identical to push_credentials and
// account_handoff.
func TestHookCredentialsAreRejectedInRepo(t *testing.T) {
	for name, body := range map[string]string{
		"table":      "[hook_credentials]\npush = true\n",
		"table off":  "[hook_credentials]\npush = false\n",
		"dotted key": "hook_credentials = {push = true}\n",
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("AGENT_FACTORY_HOME", home)
			repo := t.TempDir()
			writeInRepoTomlConfig(t, repo, body)
			_, _, err := LoadInRepoConfig(repo)
			require.Error(t, err, "an in-repo hook credential grant must not load")
			assert.Contains(t, err.Error(), "hook_credentials")
			assert.Contains(t, err.Error(), "global setting",
				"identity-policy tables get the actionable global-only rejection, not a generic unknown-key error")
			assert.NotContains(t, err.Error(), "unknown key")
			assert.Contains(t, err.Error(), filepath.Join(home, TomlConfigFileName))
		})
	}
}

// The personal-project layer wins over the global file leaf-wise, so a project
// can opt out of a global opt-in (and a global-less project can opt in).
func TestHookCredentialsPersonalMergesPerLeaf(t *testing.T) {
	home, repoRoot, project := registeredTestProject(t)
	writeGlobalTOML(t, home, "[hook_credentials]\npush = true\n")
	writePersonalConfig(t, project.ID, "[hook_credentials]\npush = false\n")

	resolved, err := ResolveConfig(repoRoot)
	require.NoError(t, err)
	assert.False(t, resolved.HookCredentials.Push, "the personal leaf wins over the global leaf")

	leaf, ok := resolved.ResolvedValuePath("hook_credentials.push")
	require.True(t, ok)
	assert.Equal(t, SourceProjectPersonal.String(), leaf.Winner.Layer)

	// A personal-only opt-in applies where the global file is silent.
	writeGlobalTOML(t, home, "schema_version = 1\n")
	writePersonalConfig(t, project.ID, "[hook_credentials]\npush = true\n")
	resolved, err = ResolveConfig(repoRoot)
	require.NoError(t, err)
	assert.True(t, resolved.HookCredentials.Push)
}

func TestHookCredentialsSetThroughTheProjectWriter(t *testing.T) {
	_, repoRoot, project := registeredTestProject(t)
	_, err := SetProjectConfigValue(project.ID, "hook_credentials.push", "true")
	require.NoError(t, err)
	resolved, err := ResolveConfig(repoRoot)
	require.NoError(t, err)
	assert.True(t, resolved.HookCredentials.Push)

	_, err = SetProjectConfigValue(project.ID, "hook_credentials.push", "false")
	require.NoError(t, err)
	resolved, err = ResolveConfig(repoRoot)
	require.NoError(t, err)
	assert.False(t, resolved.HookCredentials.Push)
}

// A leaf the table does not define warns rather than fails — the forward-
// compatibility contract W7.3's agent key relies on, and the same one
// account_handoff applies to a typo.
func TestHookCredentialsUnknownLeafWarns(t *testing.T) {
	_, _, project := registeredTestProject(t)
	writePersonalConfig(t, project.ID, "[hook_credentials]\npsuh = true\n")

	warnings := captureLog(t, &aflog.WarningLog)
	cfg, err := LoadProjectConfig(project.ID)
	require.NoError(t, err, "an unrecognized leaf warns but does not fail the load — the #4599 contract")
	require.NotNil(t, cfg)
	assert.Contains(t, warnings.String(), "psuh")
	assert.Contains(t, warnings.String(), "hook_credentials")
}
