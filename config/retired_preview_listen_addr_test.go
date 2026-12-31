package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	aflog "github.com/sachiniyer/agent-factory/log"
)

// withoutRetiredPreviewWarning drops the retired-key warning's lines from a
// captured log, for tests that pin other warnings exactly. It is logged once per
// source per process, so whether it shows up depends on test order.
func withoutRetiredPreviewWarning(logged string) string {
	var kept []string
	for _, line := range strings.SplitAfter(logged, "\n") {
		if !strings.Contains(line, RetiredPreviewListenAddrMessage) {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "")
}

// #8972: a config that still sets network.preview_listen_addr keeps loading, in
// either spelling and with the pool off, and says once per source that the key
// does nothing.
func TestRetiredPreviewListenAddr_StillLoadsAndWarnsOnce(t *testing.T) {
	for name, body := range map[string]string{
		"grouped":       "schema_version = 1\n[network]\npreview_listen_addr = '127.0.0.1:8444'\ntab_origin_ports = 'off'\n",
		"flat alias":    "schema_version = 1\npreview_listen_addr = '127.0.0.1:8444'\n[network]\ntab_origin_ports = 'off'\n",
		"network-bound": "schema_version = 1\n[network]\npreview_listen_addr = '0.0.0.0:8444'\n",
	} {
		t.Run(name, func(t *testing.T) {
			warnings := captureLog(t, &aflog.WarningLog)
			source := "retired-" + strings.ReplaceAll(name, " ", "-") + ".toml"
			cfg, err := parseConfigTOML([]byte(body), source)
			require.NoError(t, err)
			assert.NotEmpty(t, cfg.PreviewListenAddr, "the value still decodes; nothing reads it")
			_, err = parseConfigTOML([]byte(body), source)
			require.NoError(t, err)
			assert.Equal(t, 1, strings.Count(warnings.String(), RetiredPreviewListenAddrMessage), warnings.String())
			assert.Contains(t, warnings.String(), "config file "+source)
		})
	}

	warnings := captureLog(t, &aflog.WarningLog)
	_, err := parseConfigTOML([]byte("schema_version = 1\n[network]\npreview_listen_addr = ''\n"), "retired-empty.toml")
	require.NoError(t, err)
	assert.NotContains(t, warnings.String(), RetiredPreviewListenAddrMessage, "an empty value is not worth a warning")

	warnings = captureLog(t, &aflog.WarningLog)
	_, err = parseConfig([]byte(`{"preview_listen_addr":"127.0.0.1:8444"}`), "retired.json")
	require.NoError(t, err)
	assert.Contains(t, warnings.String(), RetiredPreviewListenAddrMessage, "a JSON config warns too")
}

// `af config set` still accepts the key, with the warning, and every save of it
// reports that it has no effect, whatever the daemon did; unset is quiet.
func TestRetiredPreviewListenAddr_SetWarnsAndHasNoEffect(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, TomlConfigFileName), []byte("schema_version = 1\n"), 0o600))

	for _, key := range []string{"network.preview_listen_addr", "preview_listen_addr"} {
		res, err := SetGlobalConfigValue(key, "127.0.0.1:8444")
		require.NoError(t, err, key)
		assert.Contains(t, strings.Join(res.Warnings, "\n"), RetiredPreviewListenAddrMessage, key)
	}
	assert.Equal(t, EffectNone, KeyEffectClass("network.preview_listen_addr"))
	assert.Equal(t, EffectNone, KeyEffectClass("preview_listen_addr"))
	for _, o := range []ApplyOutcome{
		{DaemonApply: DaemonApplyApplied},
		{DaemonApply: DaemonApplyNotReached},
		{DaemonApply: DaemonApplyUnconfirmed},
		{DaemonApply: DaemonApplyFailed},
	} {
		assert.Equal(t, "Saved — this setting no longer has any effect.", EffectNotice("network.preview_listen_addr", o))
		assert.Equal(t, ApplyStatusApplied, o.StatusForKey("network.preview_listen_addr"))
	}

	res, err := UnsetGlobalConfigValue("network.preview_listen_addr")
	require.NoError(t, err)
	assert.True(t, res.Removed)
}
