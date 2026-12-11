package doctor

import (
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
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
