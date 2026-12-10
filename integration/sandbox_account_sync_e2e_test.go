package integration_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/internal/agentaccount"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// TestSandboxAccountSyncE2E is the W7.3 regression net for session-scoped
// account sync on a listed host (#5571, #3103): a real `af --daemon` runs two
// sessions on a containerized sshd under ONE fake account, and the reconcile
// loop moves a refresh from one live session's scope to the other's through the
// registry — while never touching the remote user's global agent config — then
// removes the scope when each session dies.
//
// The credentials are fakes the test writes itself; the agent is the container's
// stub `claude`, so the "refresh" is the test writing the file on the host,
// exactly where the agent would.
//
// CI only (.github/workflows/sandbox-e2e.yml); SKIPS cleanly without docker.
func TestSandboxAccountSyncE2E(t *testing.T) {
	if testing.Short() {
		t.Skip("real-backend E2E; skipped under -short — see #2052")
	}
	requireDocker(t)

	home := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", home)
	// The reconcile loop is the mechanism under test; it cannot wait its
	// production interval in an e2e.
	t.Setenv("AF_ACCOUNT_RECONCILE_INTERVAL", "2s")

	afBin := buildStaticBinary(t)
	repo := setupGitRepo(t)
	host := startSandboxHost(t, repo)
	writeFile(t, filepath.Join(repo, ".agent-factory", "config.json"), `{"backend":"ssh"}`, 0644)

	// The containerized sshd is the global host list's one entry.
	port, err := strconv.Atoi(host.port)
	if err != nil {
		t.Fatalf("host port %q: %v", host.port, err)
	}
	writeFile(t, filepath.Join(home, config.ConfigFileName),
		mustJSON(t, map[string]any{
			"auto_update": false,
			"hosts": map[string]any{"e2e": map[string]any{
				"host":                  "127.0.0.1",
				"user":                  "root",
				"port":                  port,
				"identity_file":         host.privKey,
				"host_key_verification": "insecure",
			}},
		}), 0644)

	// The account is a registry dir holding a FAKE credential file the test owns.
	acctDir, err := agentaccount.Register(home, "claude", "work")
	if err != nil {
		t.Fatalf("register the fake account: %v", err)
	}
	registryCredPath := filepath.Join(acctDir, ".credentials.json")
	// The fake credential keeps claude's shape — the reconcile's structural
	// gate requires the format to parse and the account identity (accountUuid)
	// to survive a refresh, so rotations keep it and change only the token.
	cred := func(token string) string {
		return `{"claudeAiOauth":{"accessToken":"` + token + `","refreshToken":"rt-` + token + `","expiresAt":4102444800000,"accountUuid":"e2e-acct-1"}}`
	}
	writeFile(t, registryCredPath, cred("e2e-fake-v1"), 0600)

	h := &harness{t: t, bin: afBin, home: home, repo: repo}
	t.Cleanup(func() { stopDaemons(t, afBin, home) })
	h.startDaemon()

	post := func(path string, req, dst any) {
		t.Helper()
		if err := h.tryHTTPPost(path, req, dst); err != nil {
			t.Fatalf("%v", err)
		}
	}
	// The scope dir of one session, by its title's slug — its presence on the
	// host IS the assertion, so a lookup failure is fatal, not an empty string.
	scopeDir := func(title string) string {
		t.Helper()
		out := host.exec(t, "ls -d /root/.af-sessions/"+title+".*/account 2>/dev/null | head -1")
		return strings.TrimSpace(out)
	}
	waitFor(t, "the daemon's first reconcile tick to be armed", 15*time.Second, func() bool {
		return strings.Contains(h.daemonLogTail(), "daemon ready")
	})

	// --- create A: the credentials land in the session's own scope ------------
	post("/v1/CreateSession", daemon.CreateSessionRequest{
		Title: "sync-a", RepoPath: repo, Program: "claude", Host: "e2e", Account: "work",
	}, &daemon.CreateSessionResponse{})
	waitFor(t, "session A's account scope on the host", 60*time.Second, func() bool {
		return scopeDir("sync-a") != ""
	})
	dirA := scopeDir("sync-a")
	if got := host.exec(t, "cat "+dirA+"/.credentials.json"); got != cred("e2e-fake-v1") {
		t.Fatalf("the synced credential on the host is %q", got)
	}
	if got := host.exec(t, "cat /root/.claude/.credentials.json 2>/dev/null"); got != "" {
		t.Fatalf("the remote user's global agent config was written: %q", got)
	}

	// --- create B on the same account -----------------------------------------
	post("/v1/CreateSession", daemon.CreateSessionRequest{
		Title: "sync-b", RepoPath: repo, Program: "claude", Host: "e2e", Account: "work",
	}, &daemon.CreateSessionResponse{})
	waitFor(t, "session B's account scope on the host", 60*time.Second, func() bool {
		return scopeDir("sync-b") != ""
	})
	dirB := scopeDir("sync-b")

	// --- a refresh on A reaches the registry, then B, without a teardown ------
	host.execOK(t, "printf '%s' '"+strings.ReplaceAll(cred("e2e-rotated-v2"), "'", "'\\''")+"' > "+dirA+"/.credentials.json")
	waitFor(t, "the refresh to be written back to the registry", 90*time.Second, func() bool {
		raw, err := os.ReadFile(registryCredPath)
		return err == nil && strings.Contains(string(raw), "e2e-rotated-v2")
	})
	waitFor(t, "the refresh to fan out to session B", 90*time.Second, func() bool {
		return strings.Contains(host.exec(t, "cat "+dirB+"/.credentials.json 2>/dev/null"), "e2e-rotated-v2")
	})

	// --- kill A: its scope leaves the host -------------------------------------
	post("/v1/KillSession", daemon.KillSessionRequest{Title: "sync-a", RepoID: config.RepoIDForPath(repo)}, &daemon.KillSessionResponse{})
	waitFor(t, "session A's scope to be removed on kill", 60*time.Second, func() bool {
		return host.exec(t, "ls -d /root/.af-sessions/sync-a.*/account 2>/dev/null") == ""
	})
	// The fan-out still works with A gone: B's own rotation round-trips and
	// lands back in the registry.
	host.execOK(t, "printf '%s' '"+strings.ReplaceAll(cred("e2e-rotated-v3"), "'", "'\\''")+"' > "+dirB+"/.credentials.json")
	waitFor(t, "session B's refresh to be written back", 90*time.Second, func() bool {
		raw, err := os.ReadFile(registryCredPath)
		return err == nil && strings.Contains(string(raw), "e2e-rotated-v3")
	})

	// --- kill B: nothing of the account remains on the host --------------------
	post("/v1/KillSession", daemon.KillSessionRequest{Title: "sync-b", RepoID: config.RepoIDForPath(repo)}, &daemon.KillSessionResponse{})
	waitFor(t, "session B's scope to be removed on kill", 60*time.Second, func() bool {
		return host.exec(t, "ls -d /root/.af-sessions/sync-b.*/account 2>/dev/null") == ""
	})
	if got := host.exec(t, "find /root/.af-sessions -name '.credentials.json' 2>/dev/null"); got != "" {
		t.Fatalf("a credential file survives on the host: %s", got)
	}
}
