package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeLegacyRepoConfig materializes the legacy per-repo config at
// ~/.agent-factory/repos/<repoID>/config.json (the file LoadRepoConfig reads)
// with the given RepoConfig. Production code stopped writing here after #800
// pulled writes into the in-repo file; only test fixtures need this writer, so
// it lives in test scope.
func writeLegacyRepoConfig(t *testing.T, repoID string, cfg *RepoConfig) {
	t.Helper()
	dir, path, err := repoConfigPath(repoID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0755))
	data, err := json.MarshalIndent(cfg, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0644))
}

func TestRepoConfigRemoteHooks(t *testing.T) {
	t.Run("save and load with remote hooks", func(t *testing.T) {
		tempHome := t.TempDir()
		t.Setenv("AGENT_FACTORY_HOME", tempHome)

		repoID := "test-repo-id"
		cfg := &RepoConfig{
			RemoteHooks: &RemoteHooks{
				LaunchCmd: "/usr/local/bin/launch.sh",
				DeleteCmd: "/usr/local/bin/delete.sh",
			},
		}

		writeLegacyRepoConfig(t, repoID, cfg)

		loaded, err := LoadRepoConfig(repoID)
		require.NoError(t, err)
		require.NotNil(t, loaded.RemoteHooks)
		assert.Equal(t, "/usr/local/bin/launch.sh", loaded.RemoteHooks.LaunchCmd)
		assert.Equal(t, "/usr/local/bin/delete.sh", loaded.RemoteHooks.DeleteCmd)
	})

	t.Run("save and load without remote hooks", func(t *testing.T) {
		tempHome := t.TempDir()
		t.Setenv("AGENT_FACTORY_HOME", tempHome)

		repoID := "test-repo-no-hooks"
		cfg := &RepoConfig{
			PostWorktreeCommands: []string{"npm install"},
		}

		writeLegacyRepoConfig(t, repoID, cfg)

		loaded, err := LoadRepoConfig(repoID)
		require.NoError(t, err)
		assert.Nil(t, loaded.RemoteHooks)
		assert.Equal(t, []string{"npm install"}, loaded.PostWorktreeCommands)
	})

	t.Run("load nonexistent returns empty config", func(t *testing.T) {
		tempHome := t.TempDir()
		t.Setenv("AGENT_FACTORY_HOME", tempHome)

		loaded, err := LoadRepoConfig("nonexistent")
		require.NoError(t, err)
		assert.Nil(t, loaded.RemoteHooks)
		assert.Nil(t, loaded.PostWorktreeCommands)
	})

	t.Run("load returns error when config dir cannot be resolved", func(t *testing.T) {
		// Use a ~ prefix with no HOME set so GetConfigDir fails.
		t.Setenv("AGENT_FACTORY_HOME", "~/broken")
		t.Setenv("HOME", "")

		loaded, err := LoadRepoConfig("any-repo")
		assert.Error(t, err)
		assert.Nil(t, loaded)
		assert.Contains(t, err.Error(), "failed to get config dir")
	})

	t.Run("both remote hooks and post worktree commands", func(t *testing.T) {
		tempHome := t.TempDir()
		t.Setenv("AGENT_FACTORY_HOME", tempHome)

		repoID := "test-repo-both"
		cfg := &RepoConfig{
			PostWorktreeCommands: []string{"npm install", "make build"},
			RemoteHooks: &RemoteHooks{
				LaunchCmd: "/bin/launch",
				DeleteCmd: "/bin/delete",
			},
		}

		writeLegacyRepoConfig(t, repoID, cfg)

		loaded, err := LoadRepoConfig(repoID)
		require.NoError(t, err)
		require.NotNil(t, loaded.RemoteHooks)
		assert.Equal(t, "/bin/launch", loaded.RemoteHooks.LaunchCmd)
		assert.Equal(t, 2, len(loaded.PostWorktreeCommands))
	})
}

func TestRemoteHooksJSON(t *testing.T) {
	t.Run("marshals correctly", func(t *testing.T) {
		// Post-PR7 the only working keys are launch_cmd and delete_cmd.
		hooks := RemoteHooks{
			LaunchCmd: "/path/to/launch.sh",
			DeleteCmd: "/path/to/delete.sh",
		}

		data, err := json.Marshal(hooks)
		require.NoError(t, err)

		var parsed map[string]string
		err = json.Unmarshal(data, &parsed)
		require.NoError(t, err)

		assert.Equal(t, "/path/to/launch.sh", parsed["launch_cmd"])
		assert.Equal(t, "/path/to/delete.sh", parsed["delete_cmd"])
		// The removed tripwire keys are omitempty, so a clean config never
		// serializes them.
		assert.NotContains(t, string(data), "list_cmd")
		assert.NotContains(t, string(data), "attach_cmd")
		assert.NotContains(t, string(data), "terminal_cmd")
	})

	t.Run("unmarshals correctly", func(t *testing.T) {
		jsonStr := `{"launch_cmd":"/a","delete_cmd":"/d"}`
		var hooks RemoteHooks
		err := json.Unmarshal([]byte(jsonStr), &hooks)
		require.NoError(t, err)
		assert.Equal(t, "/a", hooks.LaunchCmd)
		assert.Equal(t, "/d", hooks.DeleteCmd)
	})

	t.Run("stale pre-PR7 keys unmarshal into tripwire fields", func(t *testing.T) {
		// A config written before the provision-and-expose migration still
		// carries list_cmd/attach_cmd/terminal_cmd; they decode into the
		// Removed* tripwire fields so Validate can reject them with a
		// migration message rather than silently dropping them.
		jsonStr := `{"launch_cmd":"/a","delete_cmd":"/d","list_cmd":"/b","attach_cmd":"/c","terminal_cmd":"/e"}`
		var hooks RemoteHooks
		err := json.Unmarshal([]byte(jsonStr), &hooks)
		require.NoError(t, err)
		assert.Equal(t, "/b", hooks.RemovedListCmd)
		assert.Equal(t, "/c", hooks.RemovedAttachCmd)
		assert.Equal(t, "/e", hooks.RemovedTerminalCmd)
	})

	t.Run("omitted when nil in RepoConfig", func(t *testing.T) {
		cfg := RepoConfig{
			PostWorktreeCommands: []string{"test"},
		}
		data, err := json.Marshal(cfg)
		require.NoError(t, err)
		assert.NotContains(t, string(data), "remote_hooks")
	})

	t.Run("config file round-trip", func(t *testing.T) {
		tempHome := t.TempDir()
		t.Setenv("AGENT_FACTORY_HOME", tempHome)

		repoID := "json-roundtrip"
		cfg := &RepoConfig{
			RemoteHooks: &RemoteHooks{
				LaunchCmd: "/x/launch",
				DeleteCmd: "/x/delete",
			},
		}

		writeLegacyRepoConfig(t, repoID, cfg)

		// Read raw file to verify JSON structure
		configDir, err := GetConfigDir()
		require.NoError(t, err)
		path := filepath.Join(configDir, "repos", repoID, RepoConfigFileName)
		raw, err := os.ReadFile(path)
		require.NoError(t, err)

		assert.Contains(t, string(raw), `"remote_hooks"`)
		assert.Contains(t, string(raw), `"launch_cmd"`)
		assert.Contains(t, string(raw), `"/x/launch"`)
	})
}

// TestRemoteHooksValidate covers the post-PR7 provision-and-expose contract:
// launch_cmd and delete_cmd are both required (the #738 fail-fast guard against
// exec.Command's cryptic "exec: no command"), and any of the removed pre-PR7
// keys (list_cmd/attach_cmd/terminal_cmd) must be rejected with an actionable
// migration error rather than silently ignored.
func TestRemoteHooksValidate(t *testing.T) {
	full := func() RemoteHooks {
		return RemoteHooks{
			LaunchCmd: "/bin/launch",
			DeleteCmd: "/bin/delete",
		}
	}

	t.Run("launch_cmd + delete_cmd is valid", func(t *testing.T) {
		assert.NoError(t, full().Validate())
	})

	t.Run("provision_cmd alone is a complete config", func(t *testing.T) {
		h := full()
		h.LaunchCmd = ""
		h.ProvisionCmd = "./.agent-factory/hooks/provision.sh"
		assert.NoError(t, h.Validate(), "the ssh-host contract needs no launch_cmd (#2847)")
		assert.True(t, h.UsesProvisionCmd())
	})

	cases := []struct {
		name    string
		mutate  func(*RemoteHooks)
		wantMsg string
	}{
		// Since #2847 a repo may be on EITHER contract, so "no launch_cmd" is only
		// an error when there is no provision_cmd either — and the message has to
		// name both, or it sends a provision_cmd user to fix the wrong key.
		{"neither command", func(h *RemoteHooks) { h.LaunchCmd = "" },
			"remote_hooks.provision_cmd or remote_hooks.launch_cmd is required — provision_cmd returns an " +
				"ssh host and af runs the agent-server itself; launch_cmd returns an {\"url\",\"token\"} " +
				"endpoint you stood up yourself (see docs/remote-hooks.md)"},
		{"whitespace launch_cmd is still neither", func(h *RemoteHooks) { h.LaunchCmd = "   " },
			"remote_hooks.provision_cmd or remote_hooks.launch_cmd is required — provision_cmd returns an " +
				"ssh host and af runs the agent-server itself; launch_cmd returns an {\"url\",\"token\"} " +
				"endpoint you stood up yourself (see docs/remote-hooks.md)"},
		{"both contracts at once", func(h *RemoteHooks) { h.ProvisionCmd = "./provision.sh" },
			"remote_hooks.provision_cmd and remote_hooks.launch_cmd are alternatives, not layers — " +
				"provision_cmd returns an ssh host and af runs the agent-server itself, launch_cmd returns an " +
				"{\"url\",\"token\"} endpoint the script stands up. Set exactly one (see docs/remote-hooks.md)"},
		{"empty delete_cmd", func(h *RemoteHooks) { h.DeleteCmd = "" }, "remote_hooks.delete_cmd is required"},
		{"whitespace delete_cmd", func(h *RemoteHooks) { h.DeleteCmd = "   " }, "remote_hooks.delete_cmd is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := full()
			tc.mutate(&h)
			err := h.Validate()
			require.Error(t, err)
			assert.EqualError(t, err, tc.wantMsg)
		})
	}
}

// TestRemoteHooksValidatePause covers the idle-pause contract (#5571 W11):
// pause_cmd and resume_cmd are required together — a session af can suspend
// but never wake is a session it has lost — and pause_after parses as a
// duration only alongside pause_cmd.
func TestRemoteHooksValidatePause(t *testing.T) {
	full := func() RemoteHooks {
		return RemoteHooks{
			LaunchCmd: "/bin/launch",
			DeleteCmd: "/bin/delete",
		}
	}

	t.Run("pause_cmd + resume_cmd is valid", func(t *testing.T) {
		h := full()
		h.PauseCmd = "/bin/pause"
		h.ResumeCmd = "/bin/resume"
		assert.NoError(t, h.Validate())
	})

	t.Run("pause_cmd + resume_cmd + pause_after is valid", func(t *testing.T) {
		h := full()
		h.PauseCmd = "/bin/pause"
		h.ResumeCmd = "/bin/resume"
		h.PauseAfter = "30m"
		assert.NoError(t, h.Validate())
	})

	cases := []struct {
		name    string
		mutate  func(*RemoteHooks)
		wantMsg string
	}{
		{"pause_cmd without resume_cmd", func(h *RemoteHooks) { h.PauseCmd = "/bin/pause" },
			"remote_hooks.resume_cmd is required when remote_hooks.pause_cmd is set — " +
				"a paused sandbox cannot be reached over its own network, so af needs the provider-API " +
				"resume path before it may pause anything (see docs/remote-hooks.md)"},
		{"resume_cmd without pause_cmd", func(h *RemoteHooks) { h.ResumeCmd = "/bin/resume" },
			"remote_hooks.resume_cmd is set without remote_hooks.pause_cmd — " +
				"nothing would ever pause; set pause_cmd or remove resume_cmd"},
		{"pause_after without pause_cmd", func(h *RemoteHooks) { h.PauseAfter = "15m" },
			"remote_hooks.pause_after is set without remote_hooks.pause_cmd — " +
				"nothing would ever pause; set pause_cmd or remove pause_after"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := full()
			tc.mutate(&h)
			err := h.Validate()
			require.Error(t, err)
			assert.EqualError(t, err, tc.wantMsg)
		})
	}

	t.Run("bad pause_after duration", func(t *testing.T) {
		h := full()
		h.PauseCmd = "/bin/pause"
		h.ResumeCmd = "/bin/resume"
		h.PauseAfter = "soon"
		err := h.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "pause_after")
		assert.Contains(t, err.Error(), "\"soon\"")
	})
}

// TestRemoteHooksPauseAfterResolution pins the pause_after contract's
// defaults: unset reads as the default window only when pause_cmd is set,
// "0" disables explicitly, and IdlePause is the evaluator's one-line answer.
func TestRemoteHooksPauseAfterResolution(t *testing.T) {
	t.Run("unset defaults to 15m when pause_cmd is set", func(t *testing.T) {
		h := RemoteHooks{PauseCmd: "/bin/pause", ResumeCmd: "/bin/resume"}
		d, err := h.PauseAfterDuration()
		require.NoError(t, err)
		assert.Equal(t, DefaultHookPauseAfter, d)
		window, ok := h.IdlePause()
		assert.True(t, ok)
		assert.Equal(t, DefaultHookPauseAfter, window)
	})

	t.Run("explicit window wins", func(t *testing.T) {
		h := RemoteHooks{PauseCmd: "/bin/pause", ResumeCmd: "/bin/resume", PauseAfter: "1h30m"}
		window, ok := h.IdlePause()
		assert.True(t, ok)
		assert.Equal(t, 90*time.Minute, window)
	})

	t.Run("zero disables even with pause_cmd", func(t *testing.T) {
		h := RemoteHooks{PauseCmd: "/bin/pause", ResumeCmd: "/bin/resume", PauseAfter: "0"}
		d, err := h.PauseAfterDuration()
		require.NoError(t, err)
		assert.Equal(t, time.Duration(0), d)
		_, ok := h.IdlePause()
		assert.False(t, ok)
	})

	t.Run("no pause_cmd is never idle-pausable", func(t *testing.T) {
		h := RemoteHooks{LaunchCmd: "/bin/launch", DeleteCmd: "/bin/delete"}
		d, err := h.PauseAfterDuration()
		require.NoError(t, err)
		assert.Equal(t, time.Duration(0), d)
		_, ok := h.IdlePause()
		assert.False(t, ok)
	})

	t.Run("negative pause_after refuses", func(t *testing.T) {
		h := RemoteHooks{PauseCmd: "/bin/pause", ResumeCmd: "/bin/resume", PauseAfter: "-5m"}
		_, err := h.PauseAfterDuration()
		require.Error(t, err)
	})
}

// TestRemoteHooksValidateMigration verifies the tripwire guard: a stale config
// still carrying any pre-PR7 key (list_cmd/attach_cmd/terminal_cmd) fails
// Validate with the provision-and-expose migration message naming the offending
// key, even when launch_cmd/delete_cmd are otherwise valid.
func TestRemoteHooksValidateMigration(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*RemoteHooks)
		wantKey string
	}{
		{"list_cmd set", func(h *RemoteHooks) { h.RemovedListCmd = "/bin/list" }, "remote_hooks.list_cmd"},
		{"attach_cmd set", func(h *RemoteHooks) { h.RemovedAttachCmd = "/bin/attach" }, "remote_hooks.attach_cmd"},
		{"terminal_cmd set", func(h *RemoteHooks) { h.RemovedTerminalCmd = "/bin/terminal" }, "remote_hooks.terminal_cmd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := RemoteHooks{LaunchCmd: "/bin/launch", DeleteCmd: "/bin/delete"}
			tc.mutate(&h)
			err := h.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantKey)
			assert.Contains(t, err.Error(), "was removed in the provision-and-expose migration")
		})
	}
}

func TestResolveHookCommandPath(t *testing.T) {
	const root = "/srv/repos/detail"
	cases := []struct {
		name string
		cmd  string
		want string
	}{
		{"absolute unchanged", "/usr/local/bin/launch.sh", "/usr/local/bin/launch.sh"},
		{"dot-slash relative resolved", "./.agent-factory/hooks/coder-launch.sh", root + "/.agent-factory/hooks/coder-launch.sh"},
		{"bare relative resolved", "infra/launch.sh", root + "/infra/launch.sh"},
		{"parent-relative resolved and cleaned", "../shared/launch.sh", "/srv/repos/shared/launch.sh"},
		{"bare name keeps $PATH lookup", "coder-launch.sh", "coder-launch.sh"},
		{"plain command keeps $PATH lookup", "bash", "bash"},
		{"empty stays empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resolveHookCommandPath(root, tc.cmd))
		})
	}
}

// TestResolveHookCommandPathWhitespace covers leading/trailing whitespace
// around the command token: it is trimmed before the IsAbs/separator decision
// and the join, so absolute paths stay absolute, relative paths still resolve
// under repoRoot, and bare names keep their $PATH lookup (#933).
func TestResolveHookCommandPathWhitespace(t *testing.T) {
	const root = "/srv/repos/detail"
	cases := []struct {
		name string
		cmd  string
		want string
	}{
		{"leading whitespace on absolute path", "   /usr/local/bin/launch.sh", "/usr/local/bin/launch.sh"},
		{"trailing whitespace on absolute path", "/usr/local/bin/launch.sh   ", "/usr/local/bin/launch.sh"},
		{"leading whitespace on relative path", "   ./hooks/launch.sh", root + "/hooks/launch.sh"},
		{"trailing whitespace on relative path", "./hooks/launch.sh   ", root + "/hooks/launch.sh"},
		{"leading whitespace on bare name", "   bash", "bash"},
		{"trailing whitespace on bare name", "bash   ", "bash"},
		{"whitespace-only stays empty", "   ", ""},
		{"empty stays empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resolveHookCommandPath(root, tc.cmd))
		})
	}
}

// TestRemoteHooksResolveCommandPaths verifies the copy semantics: the
// returned hooks carry resolved paths while the receiver is untouched, so
// ResolveConfig can never write rewritten values back through a loaded
// config struct.
func TestRemoteHooksResolveCommandPaths(t *testing.T) {
	orig := RemoteHooks{
		LaunchCmd: "./hooks/launch.sh",
		DeleteCmd: "hooks/delete.sh",
	}
	resolved := orig.resolveCommandPaths("/repo")

	assert.Equal(t, "/repo/hooks/launch.sh", resolved.LaunchCmd)
	assert.Equal(t, "/repo/hooks/delete.sh", resolved.DeleteCmd)

	assert.Equal(t, "./hooks/launch.sh", orig.LaunchCmd, "receiver must not be mutated")
	assert.Equal(t, "hooks/delete.sh", orig.DeleteCmd, "receiver must not be mutated")
}
