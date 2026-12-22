package doctor

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
)

func pushTokenRows(r *Report) []CheckResult {
	var out []CheckResult
	for _, c := range r.Checks {
		if strings.HasPrefix(c.Name, "push token source") {
			out = append(out, c)
		}
	}
	return out
}

func registerPushTokenProject(t *testing.T) config.Project {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, exec.Command("git", "init", "-q", repo).Run())
	p, err := config.RegisterProject(repo)
	require.NoError(t, err)
	return p
}

// Doctor names the source a project resolves to — a file by its path, a
// command only as "a command" — and never a token.
func TestReportPushTokenSources(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())

	// Silent without push or a source.
	r := &Report{}
	reportPushTokenSources(r, &config.Config{})
	assert.Empty(t, pushTokenRows(r))

	// Push on, no source: the daemon's login, said so.
	r = &Report{}
	reportPushTokenSources(r, &config.Config{HookCredentials: config.HookCredentialsConfig{Push: true}})
	rows := pushTokenRows(r)
	require.Len(t, rows, 1)
	assert.Contains(t, rows[0].Detail, "daemon box's own GitHub login")

	// A global 0600 file: info, no warning.
	good := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(good, []byte("github_pat_FAKEdoctor0000\n"), 0o600))
	r = &Report{}
	reportPushTokenSources(r, &config.Config{HookCredentials: config.HookCredentialsConfig{Push: true, PushTokenFile: good}})
	rows = pushTokenRows(r)
	require.Len(t, rows, 1)
	assert.Equal(t, StatusInfo, rows[0].Status)
	assert.Contains(t, rows[0].Detail, good)
	assert.NotContains(t, rows[0].Detail, "github_pat_FAKEdoctor", "doctor never reads the token out")

	// A group-readable file warns; a project's command is shown without its text.
	loose := filepath.Join(t.TempDir(), "loose")
	require.NoError(t, os.WriteFile(loose, []byte("github_pat_FAKEdoctor0000\n"), 0o600))
	require.NoError(t, os.Chmod(loose, 0o644))
	p := registerPushTokenProject(t)
	_, err := config.SetProjectConfigValue(p.Root, config.PushTokenCommandSetting, "echo github_pat_FAKEinline")
	require.NoError(t, err)
	r = &Report{}
	reportPushTokenSources(r, &config.Config{HookCredentials: config.HookCredentialsConfig{PushTokenFile: loose}})
	rows = pushTokenRows(r)
	var warned, project bool
	for _, row := range rows {
		assert.NotContains(t, row.Detail, "github_pat_FAKE", "neither a token nor a command's text is shown")
		if row.Status == StatusWarn {
			warned = true
			assert.Contains(t, row.Detail, "group or others")
			assert.Contains(t, row.Remediation, "chmod 600")
		}
		if strings.Contains(row.Detail, "project: a command") {
			project = true
			assert.Contains(t, row.Name, p.Root)
		}
		if row.Status == StatusInfo {
			assert.Contains(t, row.Detail, "a source alone lends nothing", "push is off")
		}
	}
	assert.True(t, warned, "the loose token file is a warning")
	assert.True(t, project, "the project's own source is shown")
}
