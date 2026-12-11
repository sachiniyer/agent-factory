package session

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The broker keeps refreshing an account while its only off-box scope sleeps;
// the wake converges the scope to the registry before the operation that woke
// it proceeds, so the agent never resumes on a spent refresh token (#8340).
func TestPushSyncedAccountOnWake_ConvergesToTheRegistry(t *testing.T) {
	noRefreshOnSend(t)
	acct := writeAccount(t, "claude", testSecretA)
	w := workspaceOn(t, acct, "box1")
	require.NoError(t, w.syncAccountIn(time.Minute))
	inst := &Instance{Title: "woken"}
	inst.SetBackend(&sshBackend{provisioner: &sandboxProvisioner{account: w}})

	refreshed := fakeClaudeCred("WHILE-ASLEEP", "acct-A")
	writeRegistryCred(t, w, refreshed)
	inst.pushSyncedAccountOnWake()
	assert.Equal(t, accessOnly(t, "claude", refreshed), scopeCred(t, w), "as its access-only copy")

	// The broker does not refresh gemini, so its scope is left to the loop.
	gem := writeAccount(t, "gemini", testGeminiCred)
	gw := workspaceOn(t, gem, "box1")
	require.NoError(t, gw.syncAccountIn(time.Minute))
	gi := &Instance{Title: "gem"}
	gi.SetBackend(&sshBackend{provisioner: &sandboxProvisioner{account: gw}})
	rel := accountCredentialRel["gemini"][0]
	moved := fakeGeminiOAuthCreds("g2", "acct-gem")
	require.NoError(t, os.WriteFile(gw.spec.Account.Dir+"/"+rel, []byte(moved), 0o600))
	gi.pushSyncedAccountOnWake()
	host, err := os.ReadFile(gw.AccountDir() + "/" + rel)
	require.NoError(t, err)
	assert.Equal(t, testGeminiCred, string(host))

	// No synced scope: nothing to do, nothing to fail.
	(&Instance{Title: "local"}).pushSyncedAccountOnWake()
}

// resumeRemote converges the account after the host is proven awake and before
// its success return — the only exit after that point — so EnsureRemoteAwake
// cannot release the waking operation first.
func TestResumeRemote_PushesTheSyncedAccountBeforeReleasing(t *testing.T) {
	src, err := os.ReadFile("paused.go")
	require.NoError(t, err)
	body := string(src)
	start := strings.Index(body, "func (i *Instance) resumeRemote(")
	require.GreaterOrEqual(t, start, 0)
	end := strings.Index(body[start:], "\n}\n")
	require.Greater(t, end, 0)
	fn := body[start : start+end]
	push := strings.Index(fn, "i.pushSyncedAccountOnWake()")
	require.Greater(t, push, 0, "resumeRemote converges the synced account")
	assert.Greater(t, push, strings.Index(fn, "i.paused = nil"), "after the host is proven awake")
	last := strings.LastIndex(fn, "return")
	assert.Equal(t, strings.LastIndex(fn, "return nil"), last, "the success return is the last exit")
	assert.Less(t, push, last)
	assert.NotContains(t, fn[push:], "return fmt", "no failure exit after the push")
}
