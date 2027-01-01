package commands

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
)

// migrateHome seeds a hermetic AF home with the given config.toml and returns
// its path.
func migrateHome(t *testing.T, body string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	// LoadConfig probes the user's shell for a claude alias; a plain sh takes
	// the fast `which` path instead of an interactive bash.
	t.Setenv("SHELL", "/bin/sh")
	leaveAmbientRepo(t)
	path := filepath.Join(home, config.TomlConfigFileName)
	require.NoError(t, os.WriteFile(path, []byte(body), 0644))
	return path
}

func runConfigMigrate(t *testing.T) (string, error) {
	t.Helper()
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := configMigrateCmd.RunE(cmd, nil)
	return out.String(), err
}

// bothDeprecationsConfig carries a migratable key AND a removed key — the
// shape a real stale root-agent config takes.
const bothDeprecationsConfig = `schema_version = 1
listen_addr = '0.0.0.0:8443'
require_token = false

[root_agents.'/home/me/two']
[root_agents.'/home/me/one']
`

// TestConfigMigrateReportsMigratedAndRemoved pins the report for the stale
// root-agent config shape: the aliases move and the removed root_agents table
// is excised in the same run — the removal does not block the migration that
// is available, and the command succeeds.
func TestConfigMigrateReportsMigratedAndRemoved(t *testing.T) {
	path := migrateHome(t, bothDeprecationsConfig)

	out, err := runConfigMigrate(t)
	require.NoError(t, err, "an un-migratable key must not fail the run")

	assert.Contains(t, out, "migrated 2 keys and removed 1 key in "+path)
	assert.Contains(t, out, "backup "+path+".bak")
	assert.Contains(t, out, "  listen_addr → network.listen_addr")
	assert.Contains(t, out, "  require_token → network.require_token")
	assert.Contains(t, out, "--- "+path)
	assert.Contains(t, out, "+[network]")
	assert.Contains(t, out, "-[root_agents.'/home/me/one']",
		"the diff shows the removed table leaving")
	assert.Contains(t, out, "the effective configuration is unchanged")
	assert.Contains(t, out, path+".bak holds the original",
		"the recovery hint must name the backup this run wrote, which availableBackupPath numbers when one already exists")
	assert.Less(t, strings.Index(out, "the effective configuration is unchanged"), strings.Index(out, "--- "+path),
		"the summary must frame the diff, not follow it — a moved key renders as a removed and an added line, "+
			"so a reader who meets the raw diff first is alarmed before they are told what it means")
	assert.Contains(t, out, "root_agents → removed",
		"the removed key is reported as removed, with the reason")
	assert.Contains(t, out, "#8247")

	// And the file itself: aliases moved, root_agents excised.
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(content), "[network]")
	assert.NotContains(t, string(content), "root_agents")
}

// TestConfigMigrateSecondRunIsIdempotent pins the re-run: after the aliases
// moved and root_agents was excised, it says there was nothing to migrate and
// names nothing left.
func TestConfigMigrateSecondRunIsIdempotent(t *testing.T) {
	path := migrateHome(t, bothDeprecationsConfig)

	_, err := runConfigMigrate(t)
	require.NoError(t, err)
	migrated, err := os.ReadFile(path)
	require.NoError(t, err)

	out, err := runConfigMigrate(t)
	require.NoError(t, err)
	assert.Contains(t, out, "nothing to migrate in "+path)
	assert.NotContains(t, out, "migrated ")
	assert.NotContains(t, out, "backup ")
	assert.NotContains(t, out, "removed")

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(migrated), string(after), "a second run must not touch the file")
}

// TestConfigMigrateOnACleanConfigSaysNothingToMigrate is the quiet case: a
// config with no deprecated key at all gets one line and no ceremony.
func TestConfigMigrateOnACleanConfigSaysNothingToMigrate(t *testing.T) {
	path := migrateHome(t, "schema_version = 1\n\n[network]\nlisten_addr = '127.0.0.1:8443'\n")

	out, err := runConfigMigrate(t)
	require.NoError(t, err)
	assert.Equal(t, "nothing to migrate in "+path+"\n", out)
}

// TestConfigMigrateRefusesAmbiguousSpellings pins the refuse case at the CLI:
// a non-zero exit, the key named, and a file left exactly as it was.
func TestConfigMigrateRefusesAmbiguousSpellings(t *testing.T) {
	const body = `schema_version = 1
listen_addr = '0.0.0.0:8443'

[network]
listen_addr = '127.0.0.1:8443'
`
	path := migrateHome(t, body)

	out, err := runConfigMigrate(t)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"listen_addr"`)
	assert.Contains(t, err.Error(), "Nothing was rewritten")
	assert.Empty(t, out, "a refusal is the error, not a report")

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, body, string(content))
}

// TestConfigMigrateJSONEnvelope keeps the group's --json contract: the result
// on stdout in the shared {data,error} envelope.
func TestConfigMigrateJSONEnvelope(t *testing.T) {
	migrateHome(t, bothDeprecationsConfig)
	prev := configJSONFlag
	configJSONFlag = true
	t.Cleanup(func() { configJSONFlag = prev })

	out, err := runConfigMigrate(t)
	require.NoError(t, err)

	var envelope struct {
		Data  config.MigrationResult `json:"data"`
		Error string                 `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &envelope), "output was %q", out)
	assert.Empty(t, envelope.Error)
	assert.Len(t, envelope.Data.Migrated, 2)
	require.Len(t, envelope.Data.Removed, 1)
	assert.Equal(t, "root_agents", envelope.Data.Removed[0])
	assert.Empty(t, envelope.Data.Left)
	assert.NotEmpty(t, envelope.Data.Backup)
}

// TestConfigMigrateHelpNamesItsTwoRefusals keeps `af config migrate --help`
// honest about the two things it will not do, so the behavior is discoverable
// before the reader hits it.
func TestConfigMigrateHelpNamesItsTwoRefusals(t *testing.T) {
	help := configMigrateCmd.Long
	assert.Contains(t, help, "BOTH spellings")
	assert.Contains(t, help, "root_agents")
	assert.Contains(t, help, "config.toml.bak")
	assert.True(t, strings.Contains(help, "idempotent") || strings.Contains(help, "twice is safe"),
		"the help must say a second run is safe")
}

// TestConfigMigrateHintNamesTheNumberedBackup pins the #3624-review P2: when
// config.toml.bak already exists the copy is numbered, and a hardcoded
// "config.toml.bak" in the recovery hint would point a reader recovering from a
// bad migration at an OLDER file than the one this run just saved.
func TestConfigMigrateHintNamesTheNumberedBackup(t *testing.T) {
	path := migrateHome(t, bothDeprecationsConfig)
	require.NoError(t, os.WriteFile(path+".bak", []byte("an older backup\n"), 0644))

	out, err := runConfigMigrate(t)
	require.NoError(t, err)
	assert.Contains(t, out, path+".bak.1 holds the original")
	assert.NotContains(t, out, path+".bak holds the original")

	preserved, err := os.ReadFile(path + ".bak")
	require.NoError(t, err)
	assert.Equal(t, "an older backup\n", string(preserved), "the existing backup is never overwritten")
}

// TestConfigMigrateRendersTheDowngradeCaution pins that the security caution
// reaches the terminal, not just the JSON envelope.
func TestConfigMigrateRendersTheDowngradeCaution(t *testing.T) {
	migrateHome(t, "schema_version = 1\nrequire_token = true\nrequire_loopback_token = true\n")

	out, err := runConfigMigrate(t)
	require.NoError(t, err)
	assert.Contains(t, out, "caution — ")
	assert.Contains(t, out, "network.require_loopback_token")
	assert.Contains(t, out, "no token")
}

// The removed network.preview_listen_addr is reported with its own issue.
func TestConfigMigrateReportsRemovedPreviewListenAddr(t *testing.T) {
	migrateHome(t, "schema_version = 1\n[network]\npreview_listen_addr = '127.0.0.1:8444'\n")
	out, err := runConfigMigrate(t)
	require.NoError(t, err)
	assert.Contains(t, out, "network.preview_listen_addr → removed · the feature is gone (#8972)")
}
