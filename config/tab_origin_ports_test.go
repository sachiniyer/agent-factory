package config

import (
	"os"
	"testing"

	aflog "github.com/sachiniyer/agent-factory/log"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTabOriginPorts(t *testing.T) {
	got, err := ParseTabOriginPorts("9100-9102, 9105,9101")
	require.NoError(t, err)
	assert.Equal(t, []int{9100, 9101, 9102, 9105}, got)

	off, err := ParseTabOriginPorts("  ")
	require.NoError(t, err)
	assert.Empty(t, off, "empty is the valid off value")

	for _, bad := range []string{"abc", "9200-9100", "80", "70000", "1024-9999", "9100-", "9100,,9101"} {
		_, err := ParseTabOriginPorts(bad)
		assert.Error(t, err, bad)
	}
}

func TestTabOriginPortsIsAValidatedGlobalKey(t *testing.T) {
	spec, ok := settableKeySpecs["network.tab_origin_ports"]
	require.True(t, ok)
	require.Error(t, spec.validate("network.tab_origin_ports", "9200-9100"))
	require.NoError(t, spec.validate("network.tab_origin_ports", "9100-9119"))
}

// The pool's grouped name changed from network.editor_origin_ports to
// network.tab_origin_ports (#8816). Every spelling an existing file can hold must
// keep loading to the same value, silently, and the new name must load too.
func TestTabOriginPortsEverySpellingLoads(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{name: "new grouped", body: "[network]\ntab_origin_ports = \"9100-9101\""},
		{name: "former grouped", body: "[network]\neditor_origin_ports = \"9100-9101\""},
		{name: "former root dotted", body: "network.editor_origin_ports = \"9100-9101\""},
		{name: "new root dotted", body: "network.tab_origin_ports = \"9100-9101\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warnings := captureLog(t, &aflog.WarningLog)
			cfg, err := parseConfigTOML([]byte(tc.body+"\n"), "tab-ports.toml")
			require.NoError(t, err)
			assert.Equal(t, "9100-9101", cfg.TabOriginPorts)
			assert.Empty(t, warnings.String(), "no spelling of the pool is an unknown or deprecated key")
		})
	}
	t.Run("flat", func(t *testing.T) {
		cfg, err := parseConfigTOML([]byte("editor_origin_ports = \"9100-9101\"\n"), "tab-ports.toml")
		require.NoError(t, err)
		assert.Equal(t, "9100-9101", cfg.TabOriginPorts)
	})
	t.Run("json", func(t *testing.T) {
		cfg, err := parseConfig([]byte(`{"editor_origin_ports":"9100-9101"}`), "config.json")
		require.NoError(t, err)
		assert.Equal(t, "9100-9101", cfg.TabOriginPorts)
	})
}

func TestTabOriginPortsBothGroupedNamesAreRefused(t *testing.T) {
	_, err := parseConfigTOML([]byte("[network]\ntab_origin_ports = \"9100\"\neditor_origin_ports = \"9200\"\n"), "tab-ports.toml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "remove network.editor_origin_ports")
	assert.Contains(t, err.Error(), "keep network.tab_origin_ports")
}

func TestTabOriginPortsKeysResolveToOneSetting(t *testing.T) {
	for _, key := range []string{"network.tab_origin_ports", "network.editor_origin_ports", "editor_origin_ports"} {
		assert.Equal(t, "network.tab_origin_ports", CanonicalConfigKey(key), key)
	}
	cfg := DefaultConfig()
	cfg.TabOriginPorts = "9100-9119"
	for _, key := range []string{"network.tab_origin_ports", "network.editor_origin_ports", "editor_origin_ports"} {
		got, ok := CurrentValue(cfg, key)
		assert.True(t, ok, key)
		assert.Equal(t, "9100-9119", got, key)
	}
}

// `af config set` under either name keeps the spelling the file already uses, so
// no existing setup is rewritten and a rolled-back binary still reads it.
func TestTabOriginPortsSetKeepsTheFilesSpelling(t *testing.T) {
	for _, key := range []string{"network.tab_origin_ports", "network.editor_origin_ports", "editor_origin_ports"} {
		t.Run(key, func(t *testing.T) {
			path := writeTempConfig(t, "# keep\n[network]\neditor_origin_ports = \"9100-9101\"\n")
			result, err := SetGlobalConfigValue(key, "9200-9203")
			require.NoError(t, err)
			assert.Equal(t, "network.tab_origin_ports", result.Key)
			written, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Contains(t, string(written), "editor_origin_ports = '9200-9203'")
			assert.NotContains(t, string(written), "tab_origin_ports")
			assert.Contains(t, string(written), "# keep")
			cfg, err := parseConfigTOML(written, path)
			require.NoError(t, err)
			assert.Equal(t, "9200-9203", cfg.TabOriginPorts)
		})
	}
	t.Run("a file without the setting gets the new name", func(t *testing.T) {
		path := writeTempConfig(t, "schema_version = 1\n")
		_, err := SetGlobalConfigValue("network.editor_origin_ports", "9200-9203")
		require.NoError(t, err)
		written, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Contains(t, string(written), "tab_origin_ports = '9200-9203'")
		assert.NotContains(t, string(written), "editor_origin_ports")
	})
}

func TestTabOriginPortsUnsetRemovesEverySpelling(t *testing.T) {
	for _, key := range []string{"network.tab_origin_ports", "network.editor_origin_ports", "editor_origin_ports"} {
		t.Run(key, func(t *testing.T) {
			path := writeTempConfig(t, "editor_origin_ports = \"9100\"\n[network]\neditor_origin_ports = \"9100\"\nfuture = \"keep\"\n")
			result, err := UnsetGlobalConfigValue(key)
			require.NoError(t, err)
			assert.True(t, result.Removed)
			written, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.NotContains(t, string(written), "origin_ports")
			assert.Contains(t, string(written), "future = \"keep\"")
		})
	}
}
