package config

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Property 1: remote_env is global-only — a checked-in [remote_env] table or
// remote_env leaf in a repo config must fail the load, never be ignored.
func TestRemoteEnvInRepoConfigIsLoadError(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())

	repo := t.TempDir()
	writeInRepoTomlConfig(t, repo, "[remote_env]\nnames = [\"NPM_TOKEN\"]\n")
	_, _, err := LoadInRepoConfig(repo)
	require.Error(t, err, "a repo [remote_env] table must fail the load")
	assert.Contains(t, err.Error(), "remote_env")

	repo = t.TempDir()
	writeInRepoTomlConfig(t, repo, "remote_env = { names = [\"NPM_TOKEN\"] }\n")
	_, _, err = LoadInRepoConfig(repo)
	require.Error(t, err, "an inline remote_env table must fail the load")
}

// The same refusal applies to the additive per-host leaf: [hosts] itself is
// global-only, so a repo cannot reach hosts.x.remote_env either.
func TestRemoteEnvPerHostLeafInRepoIsLoadError(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repo := t.TempDir()
	writeInRepoTomlConfig(t, repo, "[hosts.box]\nhost = 'box'\nremote_env = [\"TOKEN\"]\n")
	_, _, err := LoadInRepoConfig(repo)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hosts")
}

func TestValidateRemoteEnvNames(t *testing.T) {
	require.NoError(t, ValidateRemoteEnvNames("k", []string{"A", "B_2", "_C"}))
	require.NoError(t, ValidateRemoteEnvNames("k", nil))
	for _, bad := range [][]string{
		{"NAME=secret"}, // a pasted assignment — and the error must not echo it
		{"9BAD"},
		{"HAS SPACE"},
		{""},
		{"HAS-DASH"},
	} {
		err := ValidateRemoteEnvNames("remote_env.names", bad)
		require.Error(t, err, "%v should be refused", bad)
		require.NotContains(t, err.Error(), "secret", "a rejected entry must never echo back")
	}
}

func TestRemoteEnvConfigured(t *testing.T) {
	assert.False(t, RemoteEnvConfigured(RemoteEnvConfig{}))
	assert.True(t, RemoteEnvConfigured(RemoteEnvConfig{Names: []string{"A"}}))
	assert.True(t, RemoteEnvConfigured(RemoteEnvConfig{File: "/p"}))
	assert.True(t, RemoteEnvConfigured(RemoteEnvConfig{Names: []string{"A"}, File: "/p"}))
}

func TestRemoteEnvManifestRow(t *testing.T) {
	var found *ManifestEntry
	for i, e := range configManifest {
		if e.Key == "remote_env" {
			found = &configManifest[i]
			break
		}
	}
	require.NotNil(t, found, "remote_env must appear in the manifest")
	assert.True(t, found.Settable)
	assert.True(t, found.Sources.Has(SourceGlobal), "remote_env must be settable from the global config")
	assert.False(t, found.Sources.Has(SourceRepoShared), "remote_env must never be reachable from a repo config")
}

// The global [remote_env] table loads; a bad name in it is warn-and-dropped,
// not fatal — sanitizeRemoteEnv's contract.
func TestRemoteEnvGlobalTableLoadsAndSanitizes(t *testing.T) {
	writeTempConfig(t, "[remote_env]\nnames = [\"GOOD_NAME\", \"BAD NAME\"]\nfile = \"~/operator.env\"\n")
	cfg, err := LoadConfig()
	require.NoError(t, err)
	assert.Empty(t, cfg.RemoteEnv.Names, "a list containing a bad name is dropped whole")
	assert.Equal(t, "~/operator.env", cfg.RemoteEnv.File)

	writeTempConfig(t, "[remote_env]\nnames = [\"GOOD_NAME\", \"ALSO_GOOD\"]\n")
	cfg, err = LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, []string{"ALSO_GOOD", "GOOD_NAME"}, cfg.RemoteEnv.Names)
}

// `af config set remote_env.names` / `remote_env.file` write the grouped table
// and validate eagerly.
func TestRemoteEnvConfigSetLeaves(t *testing.T) {
	path := writeTempConfig(t, "schema_version = 1\n")

	_, err := SetGlobalConfigValue("remote_env.names", "NPM_TOKEN, CLERK_KEY")
	require.NoError(t, err)
	_, err = SetGlobalConfigValue("remote_env.file", "~/.config/af/remote.env")
	require.NoError(t, err)

	cfg, err := LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, []string{"CLERK_KEY", "NPM_TOKEN"}, cfg.RemoteEnv.Names)
	assert.Equal(t, "~/.config/af/remote.env", cfg.RemoteEnv.File)

	got, _ := os.ReadFile(path)
	assert.Contains(t, string(got), "[remote_env]")
	assert.Contains(t, string(got), "names")

	// A bad name refuses the leaf write and leaves the file untouched.
	before, _ := os.ReadFile(path)
	_, err = SetGlobalConfigValue("remote_env.names", "NAME=secret")
	require.Error(t, err)
	after, _ := os.ReadFile(path)
	assert.Equal(t, string(before), string(after))
}

// `af config set remote_env '<json>'` writes the whole table at once.
func TestRemoteEnvConfigSetWholeTable(t *testing.T) {
	writeTempConfig(t, "schema_version = 1\n")

	_, err := SetGlobalConfigValue("remote_env", `{"names":["MY_TOKEN"],"file":"/x.env"}`)
	require.NoError(t, err)
	cfg, err := LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, []string{"MY_TOKEN"}, cfg.RemoteEnv.Names)
	assert.Equal(t, "/x.env", cfg.RemoteEnv.File)

	// A whole-table write with a bad leaf name is refused up front too.
	_, err = SetGlobalConfigValue("remote_env", `{"names":["BAD NAME"]}`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "remote_env.names")
}

// The additive per-host leaf validates through the hosts whole-table write.
func TestRemoteEnvHostLeafViaHostsWrite(t *testing.T) {
	writeTempConfig(t, "schema_version = 1\n")

	_, err := SetGlobalConfigValue("hosts", `{"box":{"host":"box.example.com","remote_env":["HOST_TOKEN"]}}`)
	require.NoError(t, err)
	cfg, err := LoadConfig()
	require.NoError(t, err)
	box, ok := cfg.Hosts["box"]
	require.True(t, ok, "hosts.box must load")
	assert.Equal(t, []string{"HOST_TOKEN"}, box.RemoteEnv)

	_, err = SetGlobalConfigValue("hosts", `{"box":{"host":"box.example.com","remote_env":["BAD NAME"]}}`)
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "remote_env"), "error should name the leaf: %v", err)
}
