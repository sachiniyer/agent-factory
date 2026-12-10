package commands

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
	aflog "github.com/sachiniyer/agent-factory/log"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests drive the real `af config get root_agent` CLI command path
// (configGetCmd.RunE) end to end against a registered project carrying a
// typo'd personal [root_agent] leaf, with the same interactive-warning wiring
// the root command's PersistentPreRun installs (configWarningsToStderr +
// SetInteractiveWarningWriter). They confirm the personal unknown-leaf
// warning surfaces on the real CLI stderr (or stays log-only under --json),
// and that the command still exits 0 (warn-only).
//
// The "warning is logged once per process" behavior is pinned by the
// config-package unit tests (TestProjectUnknownLeafInteractiveWarning,
// TestProjectUnknownLeafWarningsMemoIsPerSource); configGetCmd.RunE calls
// log.Initialize(false) at its top, which re-points log.WarningLog at a file
// sink, so a pre-RunE logger swap would be clobbered — these CLI tests
// therefore assert the USER-FACING stderr surface (the interactive writer the
// root command wires), which is the surface the bug's silence was about.

// suppressWarningLog repoints log.WarningLog at a discard buffer for the test
// so the per-test log file does not leak the warning onto the test process's
// stderr. It cannot capture the warning for assertion (log.Initialize inside
// RunE re-points WarningLog at a file), but it keeps test output clean.
func suppressWarningLog(t *testing.T) {
	t.Helper()
	var buf bytes.Buffer
	aflog.CaptureOutput(t, aflog.WarningLog, "", &buf)
}

// wireCLIWarnings replicates rootCmd.PersistentPreRun: when the command is an
// interactive (non-daemon, non-json) invocation, config warnings reach stderr
// via SetInteractiveWarningWriter; under --json they stay log-only. Returns
// the stderr buffer it routes warnings to (nil when log-only) and restores
// the writer on cleanup.
func wireCLIWarnings(t *testing.T, jsonMode bool) *bytes.Buffer {
	t.Helper()
	// configJSONFlag is bound to configGetCmd's --json flag, so
	// configWarningsToStderr(configGetCmd) reads the bound value the same way
	// the real PersistentPreRun reads it on the live command.
	if configWarningsToStderr(configGetCmd) {
		var stderr bytes.Buffer
		config.SetInteractiveWarningWriter(&stderr)
		t.Cleanup(func() { config.SetInteractiveWarningWriter(nil) })
		return &stderr
	}
	config.SetInteractiveWarningWriter(nil)
	t.Cleanup(func() { config.SetInteractiveWarningWriter(nil) })
	return nil
}

// setupPersonalConfigProject git-inits and registers a repo under a fresh AF
// home, writes the global config.toml (baseGlobalTOML, plus a [root_agents]
// entry keyed by the real repo path when addLegacyEntry is set — inert since
// #8247 but still valid TOML a stale config carries), and — when personalTOML
// != "" — the project's personal config. It returns the home and repo root.
func setupPersonalConfigProject(t *testing.T, baseGlobalTOML string, addLegacyEntry bool, personalTOML string) (home, repoRoot string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	t.Setenv("SHELL", "/bin/sh")

	repoRoot = t.TempDir()
	for _, args := range [][]string{
		{"-C", repoRoot, "init", "-q"},
		{"-C", repoRoot, "config", "user.email", "test@example.com"},
		{"-C", repoRoot, "config", "user.name", "Test User"},
		{"-C", repoRoot, "commit", "--allow-empty", "-m", "init"},
	} {
		require.NoError(t, exec.Command("git", args...).Run())
	}

	globalTOML := baseGlobalTOML
	if addLegacyEntry {
		// The inert root_agents map is keyed by repo path; the real repo root is
		// known only now, so it is appended after the repo exists.
		globalTOML += "\n[root_agents]\n\"" + repoRoot + "\" = {}\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(home, config.TomlConfigFileName), []byte(globalTOML), 0644))

	project, err := config.RegisterProject(repoRoot)
	require.NoError(t, err)
	if personalTOML != "" {
		path, err := config.ProjectConfigTomlPath(project.ID)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(personalTOML), 0644))
	}
	return home, repoRoot
}

// TestCLIPersonalConfigTypoWarnsOnStderr is the primary end-to-end: a
// registered project's personal config carries `walll_percent = 90`, and the
// real `af config get` CLI command path warns on stderr (the surface a person
// running af sees), still exits 0, and renders the resolved value.
func TestCLIPersonalConfigTypoWarnsOnStderr(t *testing.T) {
	_, repoRoot := setupPersonalConfigProject(t, "schema_version = 1\n", false,
		"[account_handoff]\nwalll_percent = 90\n")

	setConfigGetReadFlags(t, repoRoot, false, false)
	stderr := wireCLIWarnings(t, false)
	suppressWarningLog(t)

	out, err := runConfigGetForTest(t, "default_program")
	require.NoError(t, err, "an unknown leaf must warn, not fail the load")
	assert.NotContains(t, out, "error", "the typo'd leaf is ignored, not fatal")

	require.NotNil(t, stderr)
	assert.Contains(t, stderr.String(), `warning: personal project config`,
		"the interactive CLI must surface the warning on stderr")
	assert.Contains(t, stderr.String(), `unknown key "walll_percent" under "account_handoff" is ignored`)
	assert.Contains(t, stderr.String(), `did you mean "wall_percent"?`)
	assert.Contains(t, stderr.String(), "the config still loads")
	assert.Contains(t, stderr.String(), "allowed account_handoff keys:")
	assert.NotContains(t, stderr.String(), "in-repo config",
		"the personal warning must not reuse the in-repo wording")
}

// TestCLIPersonalConfigTypoJSONIsLogOnly pins the --json contract: stderr
// carries only the {data,error} envelope, so the unknown-leaf warning stays
// log-only and does NOT leak onto stderr.
func TestCLIPersonalConfigTypoJSONIsLogOnly(t *testing.T) {
	_, repoRoot := setupPersonalConfigProject(t, "schema_version = 1\n", false,
		"[account_handoff]\nwalll_percent = 90\n")

	setConfigGetReadFlags(t, repoRoot, false, true)
	stderr := wireCLIWarnings(t, true)
	suppressWarningLog(t)

	out, err := runConfigGetForTest(t, "default_program")
	require.NoError(t, err, "the load still succeeds under --json")
	// stderr is reserved for the JSON envelope; the warning must not leak there.
	if stderr != nil {
		assert.NotContains(t, stderr.String(), `unknown key "walll_percent"`,
			"--json must keep the unknown-leaf warning off stderr")
	}
	// stdout carries the JSON envelope.
	var envelope struct {
		Data  any `json:"data"`
		Error any `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &envelope))
	assert.NotNil(t, envelope.Data, "the resolved value renders")
	assert.Nil(t, envelope.Error, "a warn-only leaf must not surface as a JSON error")
}

// TestCLIPersonalConfigCleanFileIsSilent confirms the fix does not warn on a
// clean personal table: a correctly-spelled leaf loads with no warning.
func TestCLIPersonalConfigCleanFileIsSilent(t *testing.T) {
	_, repoRoot := setupPersonalConfigProject(t, "schema_version = 1\n", false,
		"[account_handoff]\nconfirm_wall = false\n")

	setConfigGetReadFlags(t, repoRoot, false, false)
	stderr := wireCLIWarnings(t, false)
	suppressWarningLog(t)

	_, err := runConfigGetForTest(t, "default_program")
	require.NoError(t, err)
	require.NotNil(t, stderr)
	assert.Empty(t, stderr.String(), "a clean file must not warn on stderr")
}

// TestCLIPersonalConfigTypoWarnsOnceAcrossRepeatedLoads pins the
// once-per-source memo against the daemon's repeated config reads: a second
// config-get against the same typo'd file does not re-emit the stderr warning.
func TestCLIPersonalConfigTypoWarnsOnceAcrossRepeatedLoads(t *testing.T) {
	_, repoRoot := setupPersonalConfigProject(t, "schema_version = 1\n", false,
		"[account_handoff]\nwalll_percent = 90\n")

	setConfigGetReadFlags(t, repoRoot, false, false)
	stderr := wireCLIWarnings(t, false)
	suppressWarningLog(t)

	// First load: warns.
	_, err := runConfigGetForTest(t, "default_program")
	require.NoError(t, err)
	require.NotNil(t, stderr)
	require.Equal(t, 1, strings.Count(stderr.String(), `unknown key "walll_percent"`))

	// Second load of the same file: the memo holds — no second warning.
	_, err = runConfigGetForTest(t, "default_program")
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(stderr.String(), `unknown key "walll_percent"`),
		"the same (file,table,leaf) warns exactly once per process across repeated CLI loads")
}

// TestCLIPersonalConfigPathIsNamedInWarning confirms the warning names the
// actual personal config file path so the user can find and fix the typo
// without consulting docs.
func TestCLIPersonalConfigPathIsNamedInWarning(t *testing.T) {
	_, repoRoot := setupPersonalConfigProject(t, "schema_version = 1\n", false,
		"[account_handoff]\nwalll_percent = 90\n")
	// Resolve the personal config path the same way the loader does.
	project, err := config.ResolveProjectSelector(repoRoot)
	require.NoError(t, err)
	personalPath, err := config.ProjectConfigTomlPath(project.ID)
	require.NoError(t, err)

	setConfigGetReadFlags(t, repoRoot, false, false)
	stderr := wireCLIWarnings(t, false)
	suppressWarningLog(t)

	_, err = runConfigGetForTest(t, "default_program")
	require.NoError(t, err)
	require.NotNil(t, stderr)
	assert.Contains(t, stderr.String(), filepath.Base(personalPath),
		"the warning must name the personal config file so the user can find it")
	// Sanity: the personal file does carry the typo.
	data, readErr := os.ReadFile(personalPath)
	require.NoError(t, readErr)
	assert.Contains(t, string(data), "walll_percent")
}

// TestCLIConfigGetRefusesTheRemovedRootAgentKeys pins #8247's refusal: both
// root-agent config keys were removed with the feature, so reads name the
// removal and the `af config migrate` remedy rather than resolving a value.
func TestCLIConfigGetRefusesTheRemovedRootAgentKeys(t *testing.T) {
	_, repoRoot := setupPersonalConfigProject(t, "schema_version = 1\n", true,
		"[root_agent]\nenabled = true\n")

	for _, key := range []string{"root_agent", "root_agents", "root_agent.enabled"} {
		setConfigGetReadFlags(t, repoRoot, false, false)
		suppressWarningLog(t)
		_, err := runConfigGetForTest(t, key)
		require.Error(t, err, "config get %s must refuse the removed key", key)
		assert.Contains(t, err.Error(), "the root agent was removed (#8247)")
		assert.Contains(t, err.Error(), "af config migrate")
	}
}
