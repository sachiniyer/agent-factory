package config

import (
	"testing"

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
