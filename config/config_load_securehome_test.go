package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The diagnostic/startup divergence this file pins: loadConfig calls
// secureAFHomeForPath (chmod 0700 the default AF home) before reading anything
// and refuses when it cannot; LoadConfigReadOnly did not, so on a home a user
// can read but cannot chmod — a foreign-owned default, or a default on a
// read-only filesystem — `af config validate` printed "config OK" and `af doctor`
// PASSed its config row while af refused to start. A diagnostic that disagrees
// with the thing it diagnoses is worse than no diagnostic (#3660 review).
//
// A real test cannot stage a foreign-owned home without spawning a second user
// or running as root against a root-owned home (under which chmod succeeds
// anyway, defeating the repro). The two seams below inject the two predicted
// refusal causes the way doctor/skew_test.go's stubForeignProcess stages a
// foreign process — "staged rather than observed". They exercise the prediction
// logic (the bug) faithfully: the divergence is "the running user does not own
// the chmod target", which is exactly what overriding afHomeSelfUID simulates.

// withSelfUID pins afHomeSelfUID to uid for the test and restores it afterwards.
func withSelfUID(t *testing.T, uid int) {
	t.Helper()
	prev := afHomeSelfUID
	afHomeSelfUID = func() int { return uid }
	t.Cleanup(func() { afHomeSelfUID = prev })
}

// withForeignUID makes the staged (self-owned) home read as foreign-owned by the
// running user — the divergence a non-root test cannot stage on disk.
func withForeignUID(t *testing.T) {
	t.Helper()
	withSelfUID(t, os.Getuid()+1)
}

// withReadOnlyFS forces afHomeReadOnlyFS to report readOnly, staging the EROFS
// refusal without mounting a filesystem read-only.
func withReadOnlyFS(t *testing.T, readOnly bool) {
	t.Helper()
	prev := afHomeReadOnlyFS
	afHomeReadOnlyFS = func(string) (bool, error) { return readOnly, nil }
	t.Cleanup(func() { afHomeReadOnlyFS = prev })
}

// stageConcreteDefault seeds a concrete default ~/.agent-factory under a fake
// $HOME (AGENT_FACTORY_HOME empty) with a VALID, parseable config.toml — the
// arrangement secureAFHomeForPath actually chmod-repairs at startup and the one
// seedHome cannot reach (it pins a CUSTOM home the diagnostic never repairs).
// Returns the AF home path. Mirrors stageDefaultAFHome but always mode 0755 and
// a real config, so LoadConfigReadOnly's verdict defaults to "loaded", isolating
// the preflight as the only thing under test.
func stageConcreteDefault(t *testing.T, content string) string {
	t.Helper()
	return stageDefaultAFHome(t, content, 0o755)
}

// --- secureAFHomeRefusalForReadOnly: the prediction, every branch ----------

// TestSecureAFHomeRefusalForReadOnly_DefaultHomeForeignOwnedIsRefused is the
// headline: a concrete default home the running user does not own is exactly
// the state secureAFHomeForPath refuses (chmod → EPERM), so the prediction must
// return an error naming the refusal and its remedy — never nil.
func TestSecureAFHomeRefusalForReadOnly_DefaultHomeForeignOwnedIsRefused(t *testing.T) {
	afHome := stageConcreteDefault(t, "default_program = 'claude'\n")
	withForeignUID(t)

	err := secureAFHomeRefusalForReadOnly(afHome)
	require.Error(t, err, "a foreign-owned default home is the state startup refuses to secure")
	assert.Contains(t, err.Error(), "failed to secure config directory")
	assert.Contains(t, err.Error(), "does not own it")
	assert.Contains(t, err.Error(), "0700")
	assert.Contains(t, err.Error(), "AGENT_FACTORY_HOME")
}

// TestSecureAFHomeRefusalForReadOnly_DefaultHomeOwnedIsNotRefused pins the
// all-clear: a concrete default home owned by the running user (the common
// case, including the legacy 0755 home #2197 silently repairs) must NOT be
// refused — startup chmods it to 0700 and succeeds, so the diagnostic agreeing
// means no refusal here either.
func TestSecureAFHomeRefusalForReadOnly_DefaultHomeOwnedIsNotRefused(t *testing.T) {
	afHome := stageConcreteDefault(t, "default_program = 'claude'\n")
	withReadOnlyFS(t, false) // be explicit that the real filesystem is writable

	err := secureAFHomeRefusalForReadOnly(afHome)
	assert.NoError(t, err, "a self-owned default home is chmod-repairable; the diagnostic must not refuse it")
}

// TestSecureAFHomeRefusalForReadOnly_DefaultHomeReadOnlyFSIsRefused covers the
// EROFS variant the bug report names and the uid check alone cannot catch: a
// default home the user DOES own, on a read-only-mounted filesystem. startup's
// os.Chmod returns EROFS even for the owner, so the prediction must refuse too.
func TestSecureAFHomeRefusalForReadOnly_DefaultHomeReadOnlyFSIsRefused(t *testing.T) {
	afHome := stageConcreteDefault(t, "default_program = 'claude'\n")
	withReadOnlyFS(t, true)

	err := secureAFHomeRefusalForReadOnly(afHome)
	require.Error(t, err, "a default home on a read-only filesystem is refused by startup's chmod")
	assert.Contains(t, err.Error(), "failed to secure config directory")
	assert.Contains(t, err.Error(), "read-only")
}

// TestSecureAFHomeRefusalForReadOnly_RootAgainstForeignOwnedDefaultIsNotRefused
// closes the privileged-caller divergence: root (uid 0) can chmod a default home
// it does not own, so secureAFHomeForPath boots against a foreign-owned default
// (it leans on os.Chmod's own EPERM, which root never hits) and the diagnostic
// must agree — the ownership refusal is for an UNPRIVILEGED non-owner only.
// withSelfUID(0) stages root; the home's real owner is the running user, so the
// uid comparison reads foreign (0 != os.Getuid) yet the refusal is suppressed.
// (When the runner itself is root the home is root-owned and the comparison does
// not read foreign — the same staging limit every seam here has.)
func TestSecureAFHomeRefusalForReadOnly_RootAgainstForeignOwnedDefaultIsNotRefused(t *testing.T) {
	afHome := stageConcreteDefault(t, "default_program = 'claude'\n")
	withSelfUID(t, 0)
	withReadOnlyFS(t, false)

	assert.NoError(t, secureAFHomeRefusalForReadOnly(afHome),
		"root can chmod a foreign-owned default; the diagnostic must not refuse what startup accepts")
}

// TestSecureAFHomeRefusalForReadOnly_RootReadOnlyFSIsStillRefused pins that the
// privileged-caller exemption is ownership-only: a read-only filesystem defeats
// chmod for everyone, root included (EROFS), so the read-only refusal still
// fires under uid 0.
func TestSecureAFHomeRefusalForReadOnly_RootReadOnlyFSIsStillRefused(t *testing.T) {
	afHome := stageConcreteDefault(t, "default_program = 'claude'\n")
	withSelfUID(t, 0)
	withReadOnlyFS(t, true)

	err := secureAFHomeRefusalForReadOnly(afHome)
	require.Error(t, err, "EROFS defeats chmod even for root; the read-only refusal must still fire")
	assert.Contains(t, err.Error(), "read-only")
}

// TestSecureAFHomeRefusalForReadOnly_CustomHomeIsNeverRefused pins the no-false-
// refusal side for custom homes: secureAFHomeForPath leaves a custom
// AGENT_FACTORY_HOME alone (broad caller-owned directories like "~" are
// supported), so neither diverges, so the prediction must stay nil — even when
// the uid seam claims foreign ownership, because there is no chmod target.
func TestSecureAFHomeRefusalForReadOnly_CustomHomeIsNeverRefused(t *testing.T) {
	fastShell(t)
	t.Setenv("HOME", t.TempDir()) // keep the concrete default out of the runner's real home
	custom := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(custom, TomlConfigFileName), []byte("default_program = 'claude'\n"), 0o644))
	t.Setenv("AGENT_FACTORY_HOME", custom)
	withForeignUID(t) // even claimed foreign, a custom home has no chmod target

	assert.NoError(t, secureAFHomeRefusalForReadOnly(custom),
		"a custom AGENT_FACTORY_HOME is never chmod-repaired; it must not be refused here")
}

// TestSecureAFHomeRefusalForReadOnly_DefaultNameSymlinkIsNotRefused: when the
// default name itself is a symlink, secureAFHomeForPath returns early (it
// neither chmods the target nor blocks startup over that mode) and so does the
// prediction. A foreign-uid claim must not refuse this arrangement either.
func TestSecureAFHomeRefusalForReadOnly_DefaultNameSymlinkIsNotRefused(t *testing.T) {
	fastShell(t)
	userHome := t.TempDir()
	target := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(target, TomlConfigFileName), []byte("default_program = 'claude'\n"), 0o644))
	require.NoError(t, os.Symlink(target, filepath.Join(userHome, ".agent-factory")))
	t.Setenv("HOME", userHome)
	t.Setenv("AGENT_FACTORY_HOME", "")
	withForeignUID(t)

	assert.NoError(t, secureAFHomeRefusalForReadOnly(filepath.Join(userHome, ".agent-factory")),
		"a default-name symlink is caller-owned; startup does not chmod it and neither does this")
}

// TestSecureAFHomeRefusalForReadOnly_AliasSymlinkIntoForeignDefaultIsRefused
// closes the gap the bug report's uid-check sketch leaves open: an
// AGENT_FACTORY_HOME that is a symlink INTO the concrete default still has the
// concrete default as its chmod target (startup chmods the default's real path,
// never the alias), so a foreign-owned concrete default behind an alias must be
// refused. Lstat'ing the alias home itself would read a symlink and skip;
// Lstat'ing the repair target (concreteDefaultAFHome) is what makes the alias
// arrangement covered.
func TestSecureAFHomeRefusalForReadOnly_AliasSymlinkIntoForeignDefaultIsRefused(t *testing.T) {
	fastShell(t)
	userHome := t.TempDir()
	afHome := filepath.Join(userHome, ".agent-factory")
	require.NoError(t, os.Mkdir(afHome, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(afHome, TomlConfigFileName), []byte("default_program = 'claude'\n"), 0o644))
	t.Setenv("HOME", userHome)
	aliasBase := t.TempDir()
	alias := filepath.Join(aliasBase, "af-alias")
	require.NoError(t, os.Symlink(afHome, alias))
	t.Setenv("AGENT_FACTORY_HOME", alias)
	withForeignUID(t)

	err := secureAFHomeRefusalForReadOnly(alias)
	require.Error(t, err, "an alias into a foreign-owned concrete default is refused at startup; the diagnostic must agree")
	assert.Contains(t, err.Error(), "failed to secure config directory")
	assert.Contains(t, err.Error(), "does not own it")
}

// TestSecureAFHomeRefusalForReadOnly_AliasSymlinkIntoSecuredDefaultIsNotRefused
// closes the alias-needs-no-chmod divergence: when AGENT_FACTORY_HOME is a
// symlink INTO the concrete default and that target already has mode 0700,
// secureAFHomeForPath returns from its symlink branch without chmoding — so the
// home boots even on a read-only filesystem, and the read-only refusal this
// predicts would refuse a state startup accepts. Mirroring startup's
// alias-and-mode condition keeps the diagnostic in agreement. (The complementary
// foreign-owned-alias case at mode 0755 above still refuses: a non-0700 alias
// target makes startup chmod.)
func TestSecureAFHomeRefusalForReadOnly_AliasSymlinkIntoSecuredDefaultIsNotRefused(t *testing.T) {
	fastShell(t)
	userHome := t.TempDir()
	afHome := filepath.Join(userHome, ".agent-factory")
	require.NoError(t, os.Mkdir(afHome, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(afHome, TomlConfigFileName), []byte("default_program = 'claude'\n"), 0o644))
	t.Setenv("HOME", userHome)
	aliasBase := t.TempDir()
	alias := filepath.Join(aliasBase, "af-alias")
	require.NoError(t, os.Symlink(afHome, alias))
	t.Setenv("AGENT_FACTORY_HOME", alias)
	withReadOnlyFS(t, true) // even read-only: startup would not chmod a 0700 alias target

	assert.NoError(t, secureAFHomeRefusalForReadOnly(alias),
		"a 0700 alias target needs no chmod; the diagnostic must not refuse what startup boots unchanged")
}

// TestSecureAFHomeRefusalForReadOnly_MissingHomeIsNotRefused: a missing home is
// first-run, not a chmod refusal — startup creates it (a write the read-only
// diagnostic must not perform) and the read path reports Missing. The prediction
// must stay nil so it does not manufacture a separate refusal there.
func TestSecureAFHomeRefusalForReadOnly_MissingHomeIsNotRefused(t *testing.T) {
	fastShell(t)
	t.Setenv("HOME", t.TempDir()) // a $HOME with no .agent-factory => missing default
	t.Setenv("AGENT_FACTORY_HOME", "")
	withForeignUID(t)

	assert.NoError(t, secureAFHomeRefusalForReadOnly(filepath.Join(t.TempDir(), ".agent-factory")),
		"a missing home is first-run, not a chmod refusal; let the read path report Missing")
}

// TestAfHomeReadOnlyFSProbe_RealFilesystemIsNotReadOnly is a smoke check that
// the real platform probe (the production default behind the seam) reads a
// writable temp directory as not read-only — the only assertion possible
// without mounting a read-only filesystem, pinning that the seam's default is
// wired to a real, non-fabricated read.
func TestAfHomeReadOnlyFSProbe_RealFilesystemIsNotReadOnly(t *testing.T) {
	readOnly, err := afHomeReadOnlyFSProbe(t.TempDir())
	require.NoError(t, err)
	assert.False(t, readOnly, "a writable temp directory must not read as a read-only filesystem")
	_ = runtime.GOOS // probe is platform-split; this assert runs on every platform
}

// --- End-to-end through LoadConfigReadOnly --------------------------------

// TestLoadConfigReadOnly_RefusesForeignOwnedDefaultHome is the bug's repro at
// the loader: a valid, readable config.toml in a default home the running user
// does not own is a state af refuses to start on, so LoadConfigReadOnly — the
// loader behind `af config validate` and `af doctor` — must return an error
// instead of reporting the config as healthy. Before the fix this returned
// err=nil with a loaded Config.
func TestLoadConfigReadOnly_RefusesForeignOwnedDefaultHome(t *testing.T) {
	afHome := stageConcreteDefault(t, "default_program = 'claude'\n")
	tomlPath := filepath.Join(afHome, TomlConfigFileName)
	withForeignUID(t)

	loaded, err := LoadConfigReadOnly()
	require.Error(t, err, "a foreign-owned default home must not read as a healthy config")
	assert.Contains(t, err.Error(), "failed to secure config directory")
	assert.Contains(t, err.Error(), "does not own it")
	assert.Nil(t, loaded.Config, "no config is returned for a state startup refuses")

	// No-write contract: the refusal must not chmod the home, rewrite the
	// config, or leave any artifact — it predicts the refusal, it does not
	// perform it.
	info, statErr := os.Stat(afHome)
	require.NoError(t, statErr)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "the diagnostic must not chmod the home it reports on")
	got, readErr := os.ReadFile(tomlPath)
	require.NoError(t, readErr)
	assert.Equal(t, "default_program = 'claude'\n", string(got), "the diagnostic must not rewrite the config it checks")
	entries, _ := os.ReadDir(afHome)
	assert.Len(t, entries, 1, "the diagnostic must not materialize any file beside the config")
}

// TestLoadConfigReadOnly_RefusesReadOnlyFilesystemDefaultHome is the EROFS end-
// to-end: a default home the user owns on a read-only filesystem is a state
// startup's chmod refuses, so the loader must refuse too rather than report OK.
func TestLoadConfigReadOnly_RefusesReadOnlyFilesystemDefaultHome(t *testing.T) {
	afHome := stageConcreteDefault(t, "default_program = 'claude'\n")
	withReadOnlyFS(t, true)

	loaded, err := LoadConfigReadOnly()
	require.Error(t, err, "a default home on a read-only filesystem is refused by startup's chmod")
	assert.Contains(t, err.Error(), "failed to secure config directory")
	assert.Contains(t, err.Error(), "read-only")
	assert.Nil(t, loaded.Config)

	// No-write: the read-only probe is a statfs read, never a chmod.
	info, statErr := os.Stat(afHome)
	require.NoError(t, statErr)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "the read-only probe must not chmod the home it reports on")
}

// TestLoadConfigReadOnly_AgreesWithStartupOnOwnedDefaultHome pins the no-false-
// refusal guarantee end-to-end: a self-owned, writable default home is the state
// startup chmod-repairs and boots on, so the diagnostic must NOT refuse it — it
// loads the config — while startup on an identical separate home succeeds and
// chmod-repairs (unrelated AF-home hardening). Both agree (no error); only the
// diagnostic's home stays untouched (no-write).
func TestLoadConfigReadOnly_AgreesWithStartupOnOwnedDefaultHome(t *testing.T) {
	afHomeRO := stageConcreteDefault(t, "default_program = 'claude'\n")
	tomlRO := filepath.Join(afHomeRO, TomlConfigFileName)

	loaded, err := LoadConfigReadOnly()
	require.NoError(t, err, "a self-owned writable default home must not be falsely refused")
	require.NotNil(t, loaded.Config)
	assert.Equal(t, "claude", loaded.Config.DefaultProgram)
	// No-write: the diagnostic leaves the home's mode and the config untouched.
	info, _ := os.Stat(afHomeRO)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "the diagnostic must not chmod-repair the home it reports on")
	got, _ := os.ReadFile(tomlRO)
	assert.Equal(t, "default_program = 'claude'\n", string(got))

	// Startup on a separate identical home: recovers, chmod-repairs to 0700.
	afHomeLC := stageDefaultAFHome(t, "default_program = 'claude'\n", 0o755)
	cfg, lcErr := LoadConfig()
	require.NoError(t, lcErr, "startup must boot on a self-owned writable default home")
	require.NotNil(t, cfg)
	assert.Equal(t, "claude", cfg.DefaultProgram, "startup and the diagnostic read the same config")
	lcInfo, _ := os.Stat(afHomeLC)
	assert.Equal(t, os.FileMode(0o700), lcInfo.Mode().Perm(), "startup chmod-repairs the default home (unrelated hardening)")
}
