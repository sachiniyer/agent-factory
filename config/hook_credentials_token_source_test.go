package config

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The token source for lent push credentials (#8655): two leaves of
// [hook_credentials] that resolve as one setting.

func TestPushTokenSourceParsesGlobally(t *testing.T) {
	cfg, err := parseConfigTOML([]byte("[hook_credentials]\npush = true\npush_token_file = \"/etc/af/token\"\n"), "config.toml")
	require.NoError(t, err)
	setting, value, ok := cfg.HookCredentials.PushTokenSource()
	assert.True(t, ok)
	assert.Equal(t, PushTokenFileSetting, setting)
	assert.Equal(t, "/etc/af/token", value)

	cfg, err = parseConfigTOML([]byte("[hook_credentials]\npush_token_command = \"vault read -field=token x\"\n"), "config.toml")
	require.NoError(t, err)
	setting, value, ok = cfg.HookCredentials.PushTokenSource()
	assert.True(t, ok)
	assert.Equal(t, PushTokenCommandSetting, setting)
	assert.Equal(t, "vault read -field=token x", value)

	cfg, err = parseConfigTOML([]byte("[hook_credentials]\npush = true\n"), "config.toml")
	require.NoError(t, err)
	_, _, ok = cfg.HookCredentials.PushTokenSource()
	assert.False(t, ok, "no source set: push lends the daemon's own login, unchanged")
}

func TestPushTokenSourceBothAtOneLevelIsALoadError(t *testing.T) {
	body := "[hook_credentials]\npush_token_file = \"/etc/af/token\"\npush_token_command = \"echo x\"\n"
	_, err := parseConfigTOML([]byte(body), "config.toml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "both push_token_file and push_token_command")

	_, _, project := registeredTestProject(t)
	writePersonalConfig(t, project.ID, body)
	_, err = LoadProjectConfig(project.ID)
	require.Error(t, err, "a personal file naming both sources must not load")
	assert.Contains(t, err.Error(), "both push_token_file and push_token_command")
}

func TestPushTokenFileMustBeAbsolute(t *testing.T) {
	_, err := parseConfigTOML([]byte("[hook_credentials]\npush_token_file = \"token\"\n"), "config.toml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "absolute path")
}

// The project's source wins WHOLE: a personal command replaces a global file,
// not merges with it — and the other way round.
func TestPushTokenSourceProjectWinsWhole(t *testing.T) {
	home, repoRoot, project := registeredTestProject(t)
	writeGlobalTOML(t, home, "[hook_credentials]\npush = true\npush_token_file = \"/etc/af/global-token\"\n")

	resolved, err := ResolveConfig(repoRoot)
	require.NoError(t, err)
	setting, value, ok := resolved.HookCredentials.PushTokenSource()
	require.True(t, ok)
	assert.Equal(t, PushTokenFileSetting, setting, "the global source resolves for a project that sets none")
	assert.Equal(t, "/etc/af/global-token", value)

	writePersonalConfig(t, project.ID, "[hook_credentials]\npush_token_command = \"print-project-token\"\n")
	resolved, err = ResolveConfig(repoRoot)
	require.NoError(t, err)
	assert.Empty(t, resolved.HookCredentials.PushTokenFile, "the global file is dropped, not merged with the project's command")
	setting, value, ok = resolved.HookCredentials.PushTokenSource()
	require.True(t, ok)
	assert.Equal(t, PushTokenCommandSetting, setting)
	assert.Equal(t, "print-project-token", value)
	assert.True(t, resolved.HookCredentials.Push, "the other leaves still merge leaf-wise")
	leaf, ok := resolved.ResolvedValuePath(PushTokenCommandSetting)
	require.True(t, ok)
	assert.Equal(t, SourceProjectPersonal.String(), leaf.Winner.Layer)
	_, ok = resolved.ResolvedValuePath(PushTokenFileSetting)
	assert.False(t, ok, "the dropped leaf carries no provenance claiming it resolved")

	// The reverse: a global command, a personal file.
	writeGlobalTOML(t, home, "[hook_credentials]\npush = true\npush_token_command = \"print-global-token\"\n")
	writePersonalConfig(t, project.ID, "[hook_credentials]\npush_token_file = \"/etc/af/project-token\"\n")
	resolved, err = ResolveConfig(repoRoot)
	require.NoError(t, err)
	assert.Empty(t, resolved.HookCredentials.PushTokenCommand)
	setting, value, _ = resolved.HookCredentials.PushTokenSource()
	assert.Equal(t, PushTokenFileSetting, setting)
	assert.Equal(t, "/etc/af/project-token", value)
}

func TestPushTokenSourceIsRejectedInRepo(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	for _, body := range []string{
		"[hook_credentials]\npush_token_file = \"/etc/af/token\"\n",
		"[hook_credentials]\npush_token_command = \"echo tok\"\n",
	} {
		repo := t.TempDir()
		writeInRepoTomlConfig(t, repo, body)
		_, _, err := LoadInRepoConfig(repo)
		require.Error(t, err, "a checked-in token source must not load")
		assert.Contains(t, err.Error(), "hook_credentials")
		assert.Contains(t, err.Error(), filepath.Join(home, TomlConfigFileName))
	}
}

func TestPushTokenSourceSetThroughTheConfigWriter(t *testing.T) {
	writeTempConfig(t, "schema_version = 1\n")
	_, err := SetGlobalConfigValue(PushTokenFileSetting, "/etc/af/token")
	require.NoError(t, err)
	cfg, err := LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, "/etc/af/token", cfg.HookCredentials.PushTokenFile)

	_, err = SetGlobalConfigValue(PushTokenFileSetting, "relative/token")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "absolute path")

	_, err = SetGlobalConfigValue(PushTokenCommandSetting, "echo tok")
	require.Error(t, err, "a second source at the same level is refused, not written")
	assert.Contains(t, err.Error(), "both push_token_file and push_token_command")

	// An empty value clears the leaf (global table leaves have no unset).
	_, err = SetGlobalConfigValue(PushTokenFileSetting, "")
	require.NoError(t, err)
	_, err = SetGlobalConfigValue(PushTokenCommandSetting, "echo tok")
	require.NoError(t, err)
	cfg, err = LoadConfig()
	require.NoError(t, err)
	setting, _, _ := cfg.HookCredentials.PushTokenSource()
	assert.Equal(t, PushTokenCommandSetting, setting)
}

func TestPushTokenSourceSetPerProject(t *testing.T) {
	_, repoRoot, _ := registeredTestProject(t)
	_, err := SetProjectConfigValue(repoRoot, PushTokenCommandSetting, "print-project-token")
	require.NoError(t, err)
	_, err = SetProjectConfigValue(repoRoot, PushTokenFileSetting, "/etc/af/token")
	require.Error(t, err, "a second source in the project's file is refused, not written")
	assert.Contains(t, err.Error(), "both push_token_file and push_token_command")
	_, err = UnsetProjectConfigValue(repoRoot, PushTokenCommandSetting)
	require.NoError(t, err)
	_, err = SetProjectConfigValue(repoRoot, PushTokenFileSetting, "/etc/af/token")
	require.NoError(t, err)
	resolved, err := ResolveConfig(repoRoot)
	require.NoError(t, err)
	setting, value, _ := resolved.HookCredentials.PushTokenSource()
	assert.Equal(t, PushTokenFileSetting, setting)
	assert.Equal(t, "/etc/af/token", value)
}

func TestPushTokenSourceConfiguredAnywhere(t *testing.T) {
	_, _, project := registeredTestProject(t)
	assert.False(t, PushTokenSourceConfiguredAnywhere(context.Background(), &Config{}), "no source anywhere")
	assert.True(t, PushTokenSourceConfiguredAnywhere(context.Background(), &Config{HookCredentials: HookCredentialsConfig{PushTokenFile: "/etc/af/t"}}),
		"a global source counts")
	writePersonalConfig(t, project.ID, "[hook_credentials]\npush_token_command = \"print-token\"\n")
	assert.True(t, PushTokenSourceConfiguredAnywhere(context.Background(), &Config{}), "a project's personal source counts")
	writePersonalConfig(t, project.ID, "[hook_credentials\n")
	assert.True(t, PushTokenSourceConfiguredAnywhere(context.Background(), &Config{}), "an unreadable personal file can't rule a source out")

	// A scan the request's context has ended is a refusal, never a wait.
	writePersonalConfig(t, project.ID, "[hook_credentials]\npush = true\n")
	require.False(t, PushTokenSourceConfiguredAnywhere(context.Background(), &Config{}), "control: nothing configured")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.True(t, PushTokenSourceConfiguredAnywhere(ctx, &Config{}), "an unanswered scan can't rule a source out")
}

// Security review on #8662, item 1: a blank or whitespace personal leaf is
// NOT a project source. Clearing a project's own token must fall back to the
// global narrow source, never resolve to "no source" — which lends the
// daemon's full login. Every combination: either global source, either
// personal leaf, blank or whitespace, written in the file or through
// `af config set --project … ”`.
func TestPushTokenSourceBlankProjectLeafKeepsTheGlobalSource(t *testing.T) {
	globals := map[string]struct {
		toml, setting, value string
	}{
		"global file":    {"push_token_file = \"/etc/af/global-token\"", PushTokenFileSetting, "/etc/af/global-token"},
		"global command": {"push_token_command = \"print-global-token\"", PushTokenCommandSetting, "print-global-token"},
	}
	for gname, g := range globals {
		for _, leaf := range []string{"push_token_file", "push_token_command"} {
			for blankName, blank := range map[string]string{"blank": "", "whitespace": "   "} {
				for _, how := range []string{"file", "config set"} {
					t.Run(gname+"/"+leaf+"/"+blankName+"/"+how, func(t *testing.T) {
						home, repoRoot, project := registeredTestProject(t)
						writeGlobalTOML(t, home, "[hook_credentials]\npush = true\n"+g.toml+"\n")
						if how == "file" {
							writePersonalConfig(t, project.ID, "[hook_credentials]\n"+leaf+" = \""+blank+"\"\n")
						} else {
							// First a real project source, then cleared the way
							// the load error tells people to.
							first := "/etc/af/project-token"
							if leaf == "push_token_command" {
								first = "print-project-token"
							}
							_, err := SetProjectConfigValue(repoRoot, "hook_credentials."+leaf, first)
							require.NoError(t, err)
							resolved, err := ResolveConfig(repoRoot)
							require.NoError(t, err)
							_, v, _ := resolved.HookCredentials.PushTokenSource()
							require.Equal(t, first, v, "control: the project source wins while it is set")
							_, err = SetProjectConfigValue(repoRoot, "hook_credentials."+leaf, blank)
							require.NoError(t, err)
						}
						resolved, err := ResolveConfig(repoRoot)
						require.NoError(t, err)
						setting, value, ok := resolved.HookCredentials.PushTokenSource()
						require.True(t, ok, "a cleared project leaf must not resolve to the machine login")
						assert.Equal(t, g.setting, setting)
						assert.Equal(t, g.value, value)
						leafValue, ok := resolved.ResolvedValuePath(g.setting)
						require.True(t, ok)
						assert.Equal(t, SourceGlobal.String(), leafValue.Winner.Layer, "the provenance names the global layer")
						other := PushTokenFileSetting
						if g.setting == PushTokenFileSetting {
							other = PushTokenCommandSetting
						}
						_, ok = resolved.ResolvedValuePath(other)
						assert.False(t, ok, "the unused leaf claims no provenance")
					})
				}
			}
		}
	}
}

// writeCorruptProjectRecord adds a newer-schema record that makes the whole
// registry unreadable (the shape TestResolveConfigDegradesOnUnreadableRegistry
// uses).
func writeCorruptProjectRecord(t *testing.T, home string) {
	t.Helper()
	dir := filepath.Join(home, ProjectRegistryDirName, "prj_cccccccccccccccccccccccccccccccc")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, projectMetadataFileName), []byte(`{"schema_version": 999,
  "id": "prj_cccccccccccccccccccccccccccccccc", "checkout_id": "chk_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "root": "/repo", "checkout_root": "/repo", "relative_root": "."}`), 0o644))
	_, err := ListProjects()
	require.Error(t, err, "the record must genuinely make the registry unreadable")
}

// Codex P1 on #8662: the ordinary resolve degrades an unreadable registry to
// "no personal layer", which drops a project's narrow token source and its
// push = false. The strict resolve the push credential uses refuses instead.
func TestResolveConfigForRepoContextStrictRefusesAnUnreadableRegistry(t *testing.T) {
	home, repoRoot, project := registeredTestProject(t)
	writeGlobalTOML(t, home, "[hook_credentials]\npush = true\n")
	writePersonalConfig(t, project.ID, "[hook_credentials]\npush = false\npush_token_file = \"/etc/af/project-token\"\n")
	repo, err := RepoFromPath(repoRoot)
	require.NoError(t, err)

	resolved, err := ResolveConfigForRepoContextStrict(context.Background(), repo)
	require.NoError(t, err, "control: a readable registry resolves")
	_, value, _ := resolved.HookCredentials.PushTokenSource()
	assert.Equal(t, "/etc/af/project-token", value)
	assert.False(t, resolved.HookCredentials.Push)

	writeCorruptProjectRecord(t, home)
	degraded, err := ResolveConfigForRepoContext(context.Background(), repo)
	require.NoError(t, err)
	_, _, ok := degraded.HookCredentials.PushTokenSource()
	require.False(t, ok, "precondition: the ordinary resolve drops the project's source")
	require.True(t, degraded.HookCredentials.Push, "precondition: and its push = false")

	_, err = ResolveConfigForRepoContextStrict(context.Background(), repo)
	require.Error(t, err, "the strict resolve refuses an incomplete personal policy")
}
