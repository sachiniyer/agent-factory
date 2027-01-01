package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	aflog "github.com/sachiniyer/agent-factory/log"
)

// #8979: a config that still sets the removed network.preview_listen_addr keeps
// loading, in every spelling, and warns once per source with the migrate remedy
// rather than a generic unknown-key warning.
func TestRemovedPreviewListenAddr_StillLoadsAndWarnsOnce(t *testing.T) {
	for name, body := range map[string]string{
		"grouped": "schema_version = 1\n[network]\npreview_listen_addr = '127.0.0.1:8444'\ntab_origin_ports = 'off'\n",
		"flat":    "schema_version = 1\npreview_listen_addr = '127.0.0.1:8444'\n",
		"dotted":  "schema_version = 1\nnetwork.preview_listen_addr = ''\n",
	} {
		t.Run(name, func(t *testing.T) {
			warnings := captureLog(t, &aflog.WarningLog)
			source := "removed-preview-" + name + ".toml"
			for range 2 {
				_, err := parseConfigTOML([]byte(body), source)
				require.NoError(t, err)
			}
			assert.Equal(t, 1, strings.Count(warnings.String(), RemovedPreviewListenAddrMessage), warnings.String())
			assert.NotContains(t, warnings.String(), "unknown key")
		})
	}

	warnings := captureLog(t, &aflog.WarningLog)
	_, err := parseConfig([]byte(`{"preview_listen_addr":"127.0.0.1:8444"}`), "removed-preview.json")
	require.NoError(t, err)
	assert.Contains(t, warnings.String(), RemovedPreviewListenAddrMessage, "a JSON config warns too")
	assert.NotContains(t, warnings.String(), "unknown key")

	// The global loader the daemon starts with.
	migrateHome(t, "schema_version = 1\n[network]\npreview_listen_addr = '127.0.0.1:8444'\n")
	_, err = LoadConfig()
	require.NoError(t, err)
}

// `af config set`/`unset` refuse the key, in both spellings, like every other
// removed key, and leave the file alone.
func TestRemovedPreviewListenAddr_SetAndUnsetAreRefused(t *testing.T) {
	const body = "schema_version = 1\n[network]\npreview_listen_addr = '127.0.0.1:8444'\n"
	path := migrateHome(t, body)
	for _, key := range []string{"network.preview_listen_addr", "preview_listen_addr"} {
		_, err := SetGlobalConfigValue(key, "127.0.0.1:8444")
		require.EqualError(t, err, RemovedPreviewListenAddrMessage, key)
		_, err = UnsetGlobalConfigValue(key)
		require.EqualError(t, err, RemovedPreviewListenAddrMessage, key)
	}
	assert.Equal(t, body, readFile(t, path))
}

// `af config migrate` strips both spellings and leaves the rest of the file.
func TestMigrateRemovesPreviewListenAddr(t *testing.T) {
	path := migrateHome(t, "schema_version = 1\npreview_listen_addr = '127.0.0.1:8444'\n\n[network]\nrequire_token = true\npreview_listen_addr = ''\n")

	result, err := MigrateGlobalConfig()
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"preview_listen_addr", "network.preview_listen_addr"}, result.Removed)
	content := readFile(t, path)
	assert.NotContains(t, content, "preview_listen_addr")
	assert.Contains(t, content, "require_token = true")
	cfg, err := parseConfigTOML([]byte(content), path)
	require.NoError(t, err)
	assert.True(t, cfg.RequireToken)
}
