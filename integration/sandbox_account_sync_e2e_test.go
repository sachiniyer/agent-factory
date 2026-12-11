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
	"github.com/sachiniyer/agent-factory/internal/credbroker"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// TestSandboxAccountSyncE2E is the W7.3 regression net for session-scoped
// account sync on a listed host (#5571, #3103): a real `af --daemon` runs two
// sessions on a containerized sshd under ONE fake claude account, and the
// reconcile loop fans a registry refresh out to every live session's scope —
// while never touching the remote user's global agent config — then removes the
// scope when each session dies.
//
// claude rotates its refresh token, so since #8340 every scope holds an
// access-token-only copy (credbroker.AccessOnly) and the daemon's credential
// broker is the one refresher: a refresh lands in the REGISTRY and is pushed
// out, and nothing a scope writes is ever taken back. The credentials are
// fakes the test writes itself, with an expiry in 2100 so the broker never
// finds one due; the registry "refresh" is the test writing the file exactly
// where the broker commits it, and the scope-side write is the test writing
// where the sandboxed agent would.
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
	// What a scope may hold: the registry's copy with every refresh token gone.
	scoped := func(token string) string {
		t.Helper()
		out, err := credbroker.AccessOnly("claude", []byte(cred(token)))
		if err != nil {
			t.Fatalf("derive the access-only copy: %v", err)
		}
		if strings.Contains(string(out), "refreshToken") || strings.Contains(string(out), "rt-") {
			t.Fatalf("the access-only copy still carries a refresh token")
		}
		return string(out)
	}
	scopeCred := func(dir string) string {
		return host.exec(t, "cat "+dir+"/.credentials.json 2>/dev/null")
	}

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
	if got := scopeCred(dirA); got != scoped("e2e-fake-v1") {
		t.Fatalf("the synced credential on the host is not the registry's access-only copy (refresh token present: %t)", strings.Contains(got, "refreshToken"))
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

	// --- a write inside A's scope is never taken back --------------------------
	// An agent rewrite or a login made inside the sandbox carries a refresh
	// token: the registry must never receive it, and A's scope converges back
	// to the registry's access-only copy.
	host.execOK(t, "printf '%s' '"+strings.ReplaceAll(cred("e2e-scope-write"), "'", "'\\''")+"' > "+dirA+"/.credentials.json")
	waitFor(t, "session A's scope to converge back to the registry's copy", 90*time.Second, func() bool {
		return scopeCred(dirA) == scoped("e2e-fake-v1")
	})
	if raw, err := os.ReadFile(registryCredPath); err != nil || string(raw) != cred("e2e-fake-v1") {
		t.Fatalf("the registry changed after a scope-side write (read error %v)", err)
	}

	// --- a refresh in the registry reaches A and B, without a teardown ---------
	// The broker commits a refresh to the registry; the reconcile pushes its
	// access-only copy to every scope on the account.
	writeFile(t, registryCredPath, cred("e2e-rotated-v2"), 0600)
	waitFor(t, "the registry's refresh to reach session A", 90*time.Second, func() bool {
		return scopeCred(dirA) == scoped("e2e-rotated-v2")
	})
	waitFor(t, "the registry's refresh to reach session B", 90*time.Second, func() bool {
		return scopeCred(dirB) == scoped("e2e-rotated-v2")
	})

	// --- kill A: its scope leaves the host -------------------------------------
	post("/v1/KillSession", daemon.KillSessionRequest{Title: "sync-a", RepoID: config.RepoIDForPath(repo)}, &daemon.KillSessionResponse{})
	waitFor(t, "session A's scope to be removed on kill", 60*time.Second, func() bool {
		return host.exec(t, "ls -d /root/.af-sessions/sync-a.*/account 2>/dev/null") == ""
	})
	// The fan-out still works with A gone, and killing A took nothing back:
	// the registry still holds the refresh token only it ever had.
	if raw, err := os.ReadFile(registryCredPath); err != nil || string(raw) != cred("e2e-rotated-v2") {
		t.Fatalf("killing session A changed the registry (read error %v)", err)
	}
	writeFile(t, registryCredPath, cred("e2e-rotated-v3"), 0600)
	waitFor(t, "the next refresh to reach session B", 90*time.Second, func() bool {
		return scopeCred(dirB) == scoped("e2e-rotated-v3")
	})
	// No refresh token reached the host. Searched by VALUE everywhere: every
	// refresh token this test ever wrote — the registry's and the one written
	// inside A's scope — starts "rt-e2e-", which nothing but a leak can put on
	// the host. The key NAME cannot be searched for outside the account scopes:
	// the af binary the provisioner installs at <sessionDir>/af handles claude's
	// credential format and carries "refreshToken" as a string literal.
	if got := host.exec(t, "grep -rl 'rt-e2e-' /root/.af-sessions /root/.claude 2>/dev/null"); got != "" {
		t.Fatalf("a refresh token reached the host: %s", got)
	}
	if got := host.exec(t, "grep -rl refreshToken /root/.af-sessions/*/account 2>/dev/null"); got != "" {
		t.Fatalf("an account scope on the host holds a refresh token key: %s", got)
	}

	// --- kill B: nothing of the account remains on the host --------------------
	post("/v1/KillSession", daemon.KillSessionRequest{Title: "sync-b", RepoID: config.RepoIDForPath(repo)}, &daemon.KillSessionResponse{})
	waitFor(t, "session B's scope to be removed on kill", 60*time.Second, func() bool {
		return host.exec(t, "ls -d /root/.af-sessions/sync-b.*/account 2>/dev/null") == ""
	})
	if got := host.exec(t, "find /root/.af-sessions -name '.credentials.json' 2>/dev/null"); got != "" {
		t.Fatalf("a credential file survives on the host: %s", got)
	}
}
