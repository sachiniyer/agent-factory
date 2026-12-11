package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/stretchr/testify/require"
)

// checkByName finds the check row checkRemoteEnv emitted under a name, or nil.
func checkByName(r *Report, name string) *CheckResult {
	for i := range r.Checks {
		if r.Checks[i].Name == name {
			return &r.Checks[i]
		}
	}
	return nil
}

// TestCheckRemoteEnvWarnsOnDangerousNames is the #8236 credential-review
// coverage: injecting GH_TOKEN/HOME/PATH/LD_PRELOAD/SSH_AUTH_SOCK/TMUX_TMPDIR
// hands repository code a lever, so doctor WARNs — names and the reason, a
// prompt to drop the name rather than a refusal, and never a value.
func TestCheckRemoteEnvWarnsOnDangerousNames(t *testing.T) {
	t.Setenv("GH_TOKEN", "token-value-never-logged")
	t.Setenv("HOME", "/home/op")
	report := &Report{}
	checkRemoteEnv(report, &config.Config{
		RemoteEnv: config.RemoteEnvConfig{Names: []string{"GH_TOKEN", "HOME", "NPM_TOKEN"}},
	})

	row := checkByName(report, "remote_env dangerous names")
	if row == nil {
		t.Fatalf("dangerous names configured but no warning row emitted: %+v", report.Checks)
	}
	if row.Status != StatusWarn {
		t.Fatalf("dangerous names row status = %v, want WARN (a prompt, not a refusal)", row.Status)
	}
	for _, name := range []string{"GH_TOKEN", "HOME"} {
		if !strings.Contains(row.Detail, name) {
			t.Errorf("warning must name the dangerous name %s, got: %s", name, row.Detail)
		}
	}
	if strings.Contains(row.Detail, "NPM_TOKEN") {
		t.Errorf("an ordinary provider token is not dangerous — it must not be warned on: %s", row.Detail)
	}
	for _, value := range []string{"token-value-never-logged", "/home/op"} {
		if strings.Contains(row.Detail, value) || strings.Contains(row.Remediation, value) {
			t.Errorf("the warning must carry names only — a value leaked: %s / %s", row.Detail, row.Remediation)
		}
	}
	if row.Remediation == "" {
		t.Error("a warning without a remedy leaves the operator no next step")
	}
	// The configuration itself still resolves and reports its summary row —
	// the warning is advisory beside it, not a replacement.
	if checkByName(report, "remote_env") == nil {
		t.Error("the ordinary remote_env summary row must still be emitted")
	}
}

// TestCheckRemoteEnvQuietOnOrdinaryNames pins the complement: a configuration
// of ordinary provider-token names emits no dangerous-names row at all.
func TestCheckRemoteEnvQuietOnOrdinaryNames(t *testing.T) {
	t.Setenv("NPM_TOKEN", "v")
	t.Setenv("CLERK_SECRET_KEY", "v")
	report := &Report{}
	checkRemoteEnv(report, &config.Config{
		RemoteEnv: config.RemoteEnvConfig{Names: []string{"NPM_TOKEN", "CLERK_SECRET_KEY"}},
	})
	if row := checkByName(report, "remote_env dangerous names"); row != nil {
		t.Fatalf("ordinary names warned as dangerous: %s", row.Detail)
	}
}

// envFile writes a 0600 daemon-owned operator env file under a fresh temp dir
// and returns its path, matching the posture ReadEnvFile accepts.
func envFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "operator.env")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	require.NoError(t, os.Chmod(path, 0o600))
	return path
}

// TestCheckRemoteEnvFailsOnSymlinkEnvFile pins the #8236 security review on
// the doctor surface: an env file that is a symlink fails (a create would
// refuse it), the failure carries the posture remediation — the file's
// situation, not its contents — and never echoes a value the link's target
// might hold. Doctor reaches this via the single guarded open ReadEnvFile
// performs, so the symlink is refused at open time, never followed.
func TestCheckRemoteEnvFailsOnSymlinkEnvFile(t *testing.T) {
	dir := t.TempDir()
	evil := filepath.Join(dir, "evil")
	require.NoError(t, os.WriteFile(evil, []byte("A=evil-value-never-logged\n"), 0o600))
	link := filepath.Join(dir, "operator.env")
	require.NoError(t, os.Symlink(evil, link))

	report := &Report{}
	checkRemoteEnv(report, &config.Config{
		RemoteEnv: config.RemoteEnvConfig{Names: []string{"A"}, File: link},
	})

	row := checkByName(report, "remote_env file")
	require.NotNil(t, row, "a symlink env file must emit a remote_env file row")
	require.Equal(t, StatusFail, row.Status, "a symlink env file is a create-time refusal, so doctor FAILs")
	require.Contains(t, row.Detail, "symlink", "the failure must name the symlink posture")
	require.Contains(t, row.Remediation, "regular file owned by the daemon's user",
		"the remediation must address the file's posture, not its contents")
	// A malformed-link target may itself be a secret; the failure must never
	// echo a value.
	require.NotContains(t, row.Detail, "evil-value-never-logged")
	require.NotContains(t, row.Remediation, "NAME=value")
}

// TestCheckRemoteEnvFailsOnMalformedEnvFile pins the complement: a file whose
// posture is safe (0600, daemon-owned, regular) but whose contents fail to
// parse is a FAIL too — with the parse remediation (fix the file's lines),
// not the posture one. The remediation distinction is what makes the single
// guarded open worth doctor's while: one open, one error, the right next step.
func TestCheckRemoteEnvFailsOnMalformedEnvFile(t *testing.T) {
	// 0600 daemon-owned, but a line with no '=': a parse failure, not posture.
	path := envFile(t, "JUSTANAME\n")

	report := &Report{}
	checkRemoteEnv(report, &config.Config{
		RemoteEnv: config.RemoteEnvConfig{Names: []string{"A"}, File: path},
	})

	row := checkByName(report, "remote_env file")
	require.NotNil(t, row)
	require.Equal(t, StatusFail, row.Status)
	require.Contains(t, row.Remediation, "NAME=value",
		"a parse failure must carry the fix-the-lines remediation")
	require.NotContains(t, row.Remediation, "regular file owned by the daemon's user",
		"a parse failure must not offer the posture remediation")
	// A malformed line may itself be a secret; never echo it.
	require.NotContains(t, row.Detail, "JUSTANAME")
}

// TestCheckRemoteEnvPassesOnSafeEnvFile pins the happy path: a 0600
// daemon-owned regular file with parseable contents does not fail the
// remote_env file row, and a name it supplies resolves as "file".
func TestCheckRemoteEnvPassesOnSafeEnvFile(t *testing.T) {
	t.Setenv("ALSO_FROM_ENV", "v")
	path := envFile(t, "FROM_FILE=fileval\n")
	report := &Report{}
	checkRemoteEnv(report, &config.Config{
		RemoteEnv: config.RemoteEnvConfig{Names: []string{"FROM_FILE", "ALSO_FROM_ENV"}, File: path},
	})
	row := checkByName(report, "remote_env file")
	require.Nil(t, row, "a safe env file must not emit a remote_env file failure row")
	summary := checkByName(report, "remote_env")
	require.NotNil(t, summary)
	require.Contains(t, summary.Detail, "file: FROM_FILE")
}
