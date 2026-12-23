package doctor

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
)

// The #3794 twin for the remote-hook resolver: defaultRemoteConfig (now
// remoteConfigFor) treated
// EVERY error from config.RepoFromPath as "not a git repo" and returned
// (nil, "", nil), so checkRemoteSetup emitted a green
// "PASS remote hooks: not configured for this repo" even when the probe
// failed with an answered git refusal (dubious ownership, an unreadable .git,
// an invalid gitfile) — cases in which nothing was established about the repo
// or its hooks. Only config.ErrNotGitRepository is, by the documented contract
// in config/repo.go, a verdict that the path is outside git; every other
// failure must surface as a warning, the same way checkGit and
// checkAgentPrograms now report it. These tests pin the fix.
//
// The fixture (answeredFailureRepo, in setup_git_answered_failure_test.go) is
// the portable member of the answered-failure class: a .git gitfile pointing
// nowhere. chmod 000 needs a non-root runner and means nothing on Windows; a
// safe.directory rejection needs a foreign owner. A .git file pointing nowhere
// runs everywhere.

// TestRemoteHooksAnsweredProbeFailureWarnsNotPasses is the core fix: a repo git
// refuses to serve must NOT produce a false PASS claiming "not configured for
// this repo". It must WARN, surfacing git's own diagnostic, consistent with the
// repo header and agent rows.
func TestRemoteHooksAnsweredProbeFailureWarnsNotPasses(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	repo := setupDoctorRepo(t)
	chdir(t, repo)
	restore := answeredFailureRepo(t, repo)
	defer restore()

	ctx := &scanContext{opts: Options{ConfigDir: home}}
	report := &Report{}
	checkRemoteSetup(ctx, report)

	// No PASS row may claim the hooks are "not configured" — the probe never
	// established that.
	require.False(t, okContains(report, "not configured for this repo"),
		"an answered probe failure must not produce a false PASS: %+v", report.Checks)
	// A WARN row must surface instead, naming the probe failure.
	rows := findCheckRows(report, "remote config")
	require.NotEmpty(t, rows, "an answered probe failure must emit a remote config WARN")
	require.Equal(t, StatusWarn, rows[0].Status)
	require.Contains(t, rows[0].Detail, "could not inspect the repository",
		"the warning should say the repo could not be inspected, not that hooks are not configured")
	require.Contains(t, rows[0].Detail, "git's error",
		"the warning should surface git's own diagnostic, not a bare exit status")
}

// TestRemoteHooksGenuineNonRepoStillPasses is the regression lock: a plain
// directory with no .git is genuinely outside git, so ErrNotGitRepository is
// the correct verdict and the clean PASS ("not configured for this repo") must
// still fire. The fix is a distinction, not a softening.
func TestRemoteHooksGenuineNonRepoStillPasses(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	chdir(t, t.TempDir()) // a directory that is not a repository

	ctx := &scanContext{opts: Options{ConfigDir: home}}
	report := &Report{}
	checkRemoteSetup(ctx, report)

	require.True(t, okContains(report, "not configured for this repo"),
		"a genuine non-repo must still get the clean PASS")
	require.Empty(t, findCheckRows(report, "remote config"),
		"a genuine non-repo must not emit a remote config WARN")
}

// TestRemoteHooksAnsweredProbeFailureIgnoresBrokenRemoteConfig verifies the
// false PASS is gone even when the repo DOES configure a broken [remote_hooks]
// section: when the probe fails, the in-repo config was never read, so the
// broken hooks are not validated and the WARN is about the probe — not about
// the hooks. Before the fix this emitted "PASS remote hooks: not configured"
// while af sessions create for the same repo is refused.
func TestRemoteHooksAnsweredProbeFailureIgnoresBrokenRemoteConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	repo := setupDoctorRepo(t)
	chdir(t, repo)
	// Write a broken [remote_hooks] section: launch_cmd points at a
	// non-existent script and delete_cmd is missing — the exact
	// misconfiguration doctor would WARN about if the probe succeeded.
	writeBrokenRemoteHooksConfig(t, repo)
	restore := answeredFailureRepo(t, repo)
	defer restore()

	ctx := &scanContext{opts: Options{ConfigDir: home}}
	report := &Report{}
	checkRemoteSetup(ctx, report)

	require.False(t, okContains(report, "not configured for this repo"),
		"a probe failure must not produce a false PASS even with broken hooks: %+v", report.Checks)
	require.Empty(t, findCheckRows(report, "remote hook"),
		"the broken hooks must not be validated when the probe failed")
	rows := findCheckRows(report, "remote config")
	require.NotEmpty(t, rows)
	require.Equal(t, StatusWarn, rows[0].Status)
}

// writeBrokenRemoteHooksConfig writes a .agent-factory/config.toml with a
// [remote_hooks] section missing delete_cmd — a misconfiguration doctor would
// WARN about if the repo probe succeeded.
func writeBrokenRemoteHooksConfig(t *testing.T, repoRoot string) {
	t.Helper()
	dir := filepath.Join(repoRoot, config.InRepoConfigDirName)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	body := "[remote_hooks]\nlaunch_cmd = \"/nonexistent/launch.sh\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.TomlConfigFileName), []byte(body), 0o644))
}

// TestRemoteHooksReadTheSharedRepoProbe pins that the section reads the run's
// one memoized probe, so it cannot pass on a second probe that succeeded after
// the repo header's failed (#6995): a healthy repo whose recorded probe failed
// still warns.
func TestRemoteHooksReadTheSharedRepoProbe(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	chdir(t, setupDoctorRepo(t))

	ctx := &scanContext{opts: Options{ConfigDir: home}, repoProbed: true, repoErr: errors.New("fatal: detected dubious ownership")}
	report := &Report{}
	checkRemoteSetup(ctx, report)

	require.False(t, okContains(report, "not configured for this repo"))
	rows := findCheckRows(report, "remote config")
	require.NotEmpty(t, rows)
	require.Equal(t, StatusWarn, rows[0].Status)
}
