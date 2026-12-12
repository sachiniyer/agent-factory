package commands

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/internal/agentaccount"
	"github.com/sachiniyer/agent-factory/internal/credbroker"
)

// writeBrokerStatus records a credential-broker verdict for an account, about
// the credential file it holds now (version) or about none ("").
func writeBrokerStatus(t *testing.T, home, agent, name, state, message, version string) {
	t.Helper()
	path, err := credbroker.StatusPath(home, agent, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{
		"version": 1, "agent": agent, "name": name, "state": state,
		"message": message, "credential_version": version,
		"last_attempt_at": "2026-12-11T10:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// loginWith writes an account's credential file and returns its version.
func loginWith(t *testing.T, home, agent, name, content string) string {
	t.Helper()
	dir, err := agentaccount.Dir(home, agent, name)
	if err != nil {
		t.Fatal(err)
	}
	rel, _ := credbroker.CredentialFile(agent)
	if err := os.WriteFile(filepath.Join(dir, rel), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// `af accounts list` appends the daemon's refresh verdict when it needs
// attention, keeps the existing columns where they were, and says nothing about
// a healthy login, a stale verdict, or an agent the daemon does not refresh.
func TestAccountsListShowsTheRefreshVerdictWhenItNeedsAttention(t *testing.T) {
	home := t.TempDir()
	for _, acct := range [][2]string{{"claude", "broken"}, {"claude", "healthy"}, {"claude", "moved-on"}, {"codex", "dead"}, {"gemini", "other"}} {
		if _, _, err := runAccountsInHome(t, home, "add", acct[0], acct[1]); err != nil {
			t.Fatalf("add %v: %v", acct, err)
		}
	}
	v := loginWith(t, home, "claude", "broken", `{"claudeAiOauth":{}}`)
	writeBrokerStatus(t, home, "claude", "broken", "refresh_failed", "refresh failed: the token endpoint refused the refresh (HTTP 503)", v)
	v = loginWith(t, home, "claude", "healthy", `{"claudeAiOauth":{"a":1}}`)
	writeBrokerStatus(t, home, "claude", "healthy", "ok", "", v)
	loginWith(t, home, "claude", "moved-on", `{"claudeAiOauth":{"now":1}}`)
	writeBrokerStatus(t, home, "claude", "moved-on", "refresh_failed", "refresh failed: an old failure", "0000")
	v = loginWith(t, home, "codex", "dead", `{"tokens":{}}`)
	writeBrokerStatus(t, home, "codex", "dead", "login_required", "the provider no longer accepts the refresh token (HTTP 400, invalid_grant); log in again with af accounts login codex dead", v)

	stdout, _, err := runAccountsInHome(t, home, "list")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	rows := map[string][]string{}
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		fields := strings.Split(line, "\t")
		rows[fields[0]+"/"+fields[1]] = fields
	}
	want := map[string]string{
		"claude/broken": "refresh failed: the token endpoint refused the refresh (HTTP 503)",
		"codex/dead":    "login required: the provider no longer accepts the refresh token (HTTP 400, invalid_grant); log in again with af accounts login codex dead",
	}
	for key, fields := range rows {
		if fields[3] != "logged in" && fields[3] != "not logged in" {
			t.Fatalf("%s: the login state moved out of column four: %q", key, fields)
		}
		note, wantNote := "", want[key]
		if len(fields) > 4 {
			note = fields[len(fields)-1]
		}
		if note != wantNote {
			t.Errorf("%s: refresh column %q, want %q", key, note, wantNote)
		}
	}

	stdout, _, err = runAccountsInHome(t, home, "list", "--json")
	if err != nil {
		t.Fatalf("list --json: %v", err)
	}
	var env struct {
		Data []struct {
			Agent   string          `json:"agent"`
			Name    string          `json:"name"`
			Refresh json.RawMessage `json:"refresh"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("decode: %v\n%s", err, stdout)
	}
	got := map[string]json.RawMessage{}
	for _, e := range env.Data {
		got[e.Agent+"/"+e.Name] = e.Refresh
	}
	for key, wantState := range map[string]string{"claude/broken": "refresh_failed", "claude/healthy": "ok", "codex/dead": "login_required"} {
		var r struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(got[key], &r); err != nil || r.State != wantState {
			t.Errorf("%s: JSON refresh %s, want state %s", key, got[key], wantState)
		}
	}
	for _, key := range []string{"claude/moved-on", "gemini/other"} {
		if len(got[key]) != 0 {
			t.Errorf("%s: JSON carries a refresh verdict it should not: %s", key, got[key])
		}
	}
}
