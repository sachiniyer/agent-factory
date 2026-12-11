package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/sessionenv"
)

// Access-token-only off-box copies of rotating logins (#8340): every send of a
// claude or codex login carries no refresh token, nothing a scope writes comes
// back, and the scope converges to what the registry would send.

// accessOnly is what a send of a claude registry file puts on the wire.
func accessOnly(t *testing.T, agent, data string) string {
	t.Helper()
	out, err := offBoxCredential(agent, accountCredentialRel[agent][0], []byte(data))
	require.NoError(t, err)
	return string(out)
}

// noRefreshOnSend stands in for the broker's refresh at a send, so these tests
// never depend on a status file, and records that it ran.
func noRefreshOnSend(t *testing.T) *[]sessionenv.Account {
	t.Helper()
	var calls []sessionenv.Account
	saved := refreshBeforeOffBoxSend
	refreshBeforeOffBoxSend = func(acct sessionenv.Account) { calls = append(calls, acct) }
	t.Cleanup(func() { refreshBeforeOffBoxSend = saved })
	return &calls
}

func TestSyncIn_ClaudeScopeHoldsNoRefreshToken(t *testing.T) {
	noRefreshOnSend(t)
	acct := writeAccount(t, "claude", testSecretA)
	w := workspaceOn(t, acct, "box1")
	require.NoError(t, w.syncAccountIn(time.Minute))

	host := scopeCred(t, w)
	assert.NotContains(t, host, "rt-AAAA", "the refresh token never leaves the box")
	assert.NotContains(t, host, "refreshToken")
	assert.Contains(t, host, `"accessToken":"AAAA"`)
	assert.Contains(t, host, `"accountUuid":"acct-A"`, "everything but the refresh token travels")
	assert.Equal(t, accessOnly(t, "claude", testSecretA), host)
	assert.Equal(t, testSecretA, registryCred(t, w), "the registry keeps the whole login")
	assert.Equal(t, accountVersion([]byte(host)), w.syncedVersion[testCredRel],
		"the baseline is the copy the scope received")
}

func TestSyncIn_CodexScopeHoldsABlankRefreshToken(t *testing.T) {
	noRefreshOnSend(t)
	acct := writeAccount(t, "codex", fakeCodexAuth("c1", "acct-codex"))
	w := workspaceOn(t, acct, "box1")
	require.NoError(t, w.syncAccountIn(time.Minute))

	host, err := os.ReadFile(filepath.Join(w.AccountDir(), "auth.json"))
	require.NoError(t, err)
	assert.NotContains(t, string(host), "rt-c1")
	assert.Contains(t, string(host), `"refresh_token":""`, "codex requires the key, so it is blanked")
	assert.Contains(t, string(host), `"access_token":"at-c1"`)
}

// A login that cannot be reduced is never sent whole: the sync is refused and
// the scope receives nothing.
func TestSyncIn_RefusesALoginItCannotReduce(t *testing.T) {
	noRefreshOnSend(t)
	acct := writeAccount(t, "claude", `{"token":"rt-secret"}`)
	w := workspaceOn(t, acct, "box1")
	err := w.syncAccountIn(time.Minute)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "access-token-only")
	assert.NotContains(t, err.Error(), "rt-secret")
	assert.NoFileExists(t, filepath.Join(w.AccountDir(), testCredRel))
	assert.Nil(t, w.syncedVersion)
}

// Other agents sync exactly as before.
func TestSyncIn_GeminiIsUnchanged(t *testing.T) {
	calls := noRefreshOnSend(t)
	acct := writeAccount(t, "gemini", testGeminiCred)
	w := workspaceOn(t, acct, "box1")
	require.NoError(t, w.syncAccountIn(time.Minute))
	host, err := os.ReadFile(filepath.Join(w.AccountDir(), accountCredentialRel["gemini"][0]))
	require.NoError(t, err)
	assert.Equal(t, testGeminiCred, string(host))
	assert.Len(t, *calls, 1, "the refresh hook is asked; only the broker decides it does not rotate")
}

// The near-expiry refresh runs before the copy is derived: the scope gets the
// token the refresh produced, not the one about to lapse.
func TestSyncIn_RefreshesBeforeItDerives(t *testing.T) {
	acct := writeAccount(t, "claude", testSecretA)
	fresh := fakeClaudeCred("FRESH", "acct-A")
	saved := refreshBeforeOffBoxSend
	refreshBeforeOffBoxSend = func(got sessionenv.Account) {
		assert.Equal(t, acct, got)
		require.NoError(t, os.WriteFile(filepath.Join(got.Dir, testCredRel), []byte(fresh), 0o600))
	}
	t.Cleanup(func() { refreshBeforeOffBoxSend = saved })

	w := workspaceOn(t, acct, "box1")
	require.NoError(t, w.syncAccountIn(time.Minute))
	assert.Equal(t, accessOnly(t, "claude", fresh), scopeCred(t, w))
}

// The broker's refresh reaches the scope as a new access-only copy; the
// registry's refresh token never does.
func TestReconcile_PushesTheRegistrysRefreshAccessOnly(t *testing.T) {
	noRefreshOnSend(t)
	acct := writeAccount(t, "claude", testSecretA)
	w := workspaceOn(t, acct, "box1")
	require.NoError(t, w.syncAccountIn(time.Minute))

	refreshed := fakeClaudeCred("BROKERED", "acct-A")
	writeRegistryCred(t, w, refreshed)
	res, err := w.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{testCredRel}, res.Pushed)
	assert.Zero(t, res.Written)
	assert.Equal(t, accessOnly(t, "claude", refreshed), scopeCred(t, w))
	assert.NotContains(t, scopeCred(t, w), "rt-BROKERED")
	assert.Equal(t, refreshed, registryCred(t, w))

	// Converged: the next pass moves nothing.
	res, err = w.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Empty(t, res.Pushed)
	assert.Empty(t, res.Skipped)
}

// Whatever the scope writes into a rotating login — an agent rewrite, a login
// made inside the sandbox — never reaches the registry; the scope converges
// back to the registry's copy.
func TestReconcile_NeverTakesARotatingLoginBack(t *testing.T) {
	noRefreshOnSend(t)
	acct := writeAccount(t, "claude", testSecretA)
	w := workspaceOn(t, acct, "box1")
	require.NoError(t, w.syncAccountIn(time.Minute))

	writeScopeCred(t, w, fakeClaudeCred("SCOPE", "acct-A"))
	res, err := w.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Zero(t, res.Written)
	assert.Equal(t, []string{testCredRel}, res.Skipped)
	assert.Equal(t, []string{testCredRel}, res.Pushed)
	assert.Equal(t, testSecretA, registryCred(t, w), "the registry never takes the scope's copy")
	assert.Equal(t, accessOnly(t, "claude", testSecretA), scopeCred(t, w))
}

// A workspace rebuilt after a daemon restart holds no baseline. A scope that
// still has a whole login from before access-only sends converges to the
// access-only copy; one that already holds it re-arms its baseline.
func TestReconcile_RestoredWorkspaceConvergesToAccessOnly(t *testing.T) {
	noRefreshOnSend(t)
	acct := writeAccount(t, "claude", testSecretA)
	w := workspaceOn(t, acct, "box1")
	require.NoError(t, os.MkdirAll(w.AccountDir(), 0o700))
	writeScopeCred(t, w, testSecretA) // a whole copy, synced before #8340

	res, err := w.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{testCredRel}, res.Pushed)
	assert.Equal(t, accessOnly(t, "claude", testSecretA), scopeCred(t, w))
	assert.Equal(t, testSecretA, registryCred(t, w))

	w.syncedVersion = nil
	res, err = w.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{testCredRel}, res.Adopted)
	assert.Empty(t, res.Pushed)
	assert.Empty(t, res.Skipped)
}

// A registry login that can no longer be reduced is not pushed — and the
// scope's copy is never replaced by a whole one.
func TestReconcile_RefusesToPushALoginItCannotReduce(t *testing.T) {
	noRefreshOnSend(t)
	acct := writeAccount(t, "claude", testSecretA)
	w := workspaceOn(t, acct, "box1")
	require.NoError(t, w.syncAccountIn(time.Minute))
	before := scopeCred(t, w)

	writeRegistryCred(t, w, `{"token":"rt-whole"}`)
	res, err := w.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Empty(t, res.Pushed)
	assert.Equal(t, before, scopeCred(t, w))
}

// A file the scope lost is restored — as the access-only copy.
func TestReconcile_RestoresALostLoginAccessOnly(t *testing.T) {
	noRefreshOnSend(t)
	acct := writeAccount(t, "claude", testSecretA)
	w := workspaceOn(t, acct, "box1")
	require.NoError(t, w.syncAccountIn(time.Minute))
	require.NoError(t, os.Remove(filepath.Join(w.AccountDir(), testCredRel)))

	res, err := w.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{testCredRel}, res.Pushed)
	assert.Equal(t, accessOnly(t, "claude", testSecretA), scopeCred(t, w))
}

// Teardown takes nothing back from a rotating login's scope, and still
// removes it.
func TestTeardown_WritesNoRotatingLoginBack(t *testing.T) {
	noRefreshOnSend(t)
	acct := writeAccount(t, "claude", testSecretA)
	w := workspaceOn(t, acct, "box1")
	require.NoError(t, w.syncAccountIn(time.Minute))
	writeScopeCred(t, w, fakeClaudeCred("SCOPE", "acct-A"))

	require.NoError(t, w.teardownAccount(time.Minute))
	assert.Equal(t, testSecretA, registryCred(t, w))
	assert.NoDirExists(t, w.AccountDir())
}

// The commit is the backstop: whatever path reaches it, a rotating login is
// refused there too.
func TestCommitPulledCredential_RefusesRotatingLogins(t *testing.T) {
	for _, rel := range []string{".credentials.json", "auth.json"} {
		path := filepath.Join(t.TempDir(), rel)
		require.NoError(t, os.WriteFile(path, []byte(testSecretA), 0o600))
		commit, err := commitPulledCredential(path, rel, accountVersion([]byte(testSecretA)), []byte(fakeClaudeCred("x", "acct-A")))
		require.NoError(t, err)
		assert.False(t, commit.committed, rel)
		assert.ErrorIs(t, commit.refused, errRotatingWriteBack, rel)
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, testSecretA, string(got), rel)
	}
}

// The handoff's staged scope is an access-only copy of the incoming account,
// refreshed first if it is near expiry.
func TestStageAccountNext_StagesAnAccessOnlyCopy(t *testing.T) {
	calls := noRefreshOnSend(t)
	f := newSwapFixture(t)
	next, err := selectAccountInNamespace("claude", "alt")
	require.NoError(t, err)
	versions, _, err := f.w.stageAccountNext(time.Minute, next, "test-swap-1", true)
	require.NoError(t, err)

	staged, err := os.ReadFile(filepath.Join(f.stagedDir(), credFile))
	require.NoError(t, err)
	assert.Equal(t, accessOnly(t, "claude", secretAlt), string(staged))
	assert.NotContains(t, string(staged), "refreshToken")
	assert.Equal(t, accountVersion(staged), versions[credFile], "the swapped-in baseline is the staged copy")
	require.NotEmpty(t, *calls)
	assert.Equal(t, "alt", (*calls)[len(*calls)-1].Name)
}

// A resumed sandbox gets the current access-only copy before the wake returns
// to the operation that asked for it.
func TestPushSyncedAccountOnWake_ConvergesBeforeReturning(t *testing.T) {
	calls := noRefreshOnSend(t)
	acct := writeAccount(t, "claude", testSecretA)
	w := workspaceOn(t, acct, "box1")
	require.NoError(t, w.syncAccountIn(time.Minute))
	p := &sandboxProvisioner{account: w}
	inst := &Instance{Title: "woken"}
	inst.SetBackend(&sshBackend{provisioner: p})

	refreshed := fakeClaudeCred("WHILE-ASLEEP", "acct-A")
	writeRegistryCred(t, w, refreshed)
	*calls = nil
	inst.pushSyncedAccountOnWake()
	assert.Len(t, *calls, 1, "a near-expiry login is refreshed before the push")
	assert.Equal(t, accessOnly(t, "claude", refreshed), scopeCred(t, w))

	// A non-rotating account, or no synced scope, is left to the loop.
	gem := writeAccount(t, "gemini", testGeminiCred)
	gw := workspaceOn(t, gem, "box1")
	require.NoError(t, gw.syncAccountIn(time.Minute))
	gi := &Instance{Title: "gem"}
	gi.SetBackend(&sshBackend{provisioner: &sandboxProvisioner{account: gw}})
	*calls = nil
	gi.pushSyncedAccountOnWake()
	assert.Empty(t, *calls)
	(&Instance{Title: "local"}).pushSyncedAccountOnWake()
}

// wholeCopySync runs a test on the generic off-box sync path: whole-file sends
// and write-back through the versioned CAS and the content gate. That is the
// path gemini and devin take in production; claude and codex take the
// access-only one, which the tests above pin. The long-standing tests of the
// generic mechanism drive it with claude-shaped fixtures, whose identity rules
// are the richest, so they opt in here rather than losing that coverage.
func wholeCopySync(t *testing.T) {
	t.Helper()
	saved := offBoxRotating
	offBoxRotating = func(string) bool { return false }
	t.Cleanup(func() { offBoxRotating = saved })
}

// The seam has exactly one production value.
func TestOffBoxRotatingIsTheBrokersSet(t *testing.T) {
	for _, agent := range []string{"claude", "codex", "gemini", "devin", "aider"} {
		want := agent == "claude" || agent == "codex"
		assert.Equal(t, want, offBoxRotating(agent), agent)
	}
}

// A whole handoff on the rotating path: the incoming account lands as its
// access-only copy, the outgoing scope's copy never reaches the registry, and
// the session's next reconcile converges to the incoming account's registry.
func TestSwapOffBoxAccount_RotatingLoginsSwapAccessOnly(t *testing.T) {
	noRefreshOnSend(t)
	f := newSwapFixture(t)
	assert.Equal(t, accessOnly(t, "claude", secretWork), f.hostCred(t, "account"), "premise: the fixture's sync-in was access-only")
	f.refreshOnHost(t, "work-written-on-host")

	res, err := f.inst.SwapOffBoxAccount("alt", false, "")
	require.NoError(t, err)
	assert.Equal(t, accessOnly(t, "claude", secretAlt), f.srv.atCall.next, "B is staged access-only")
	assert.Equal(t, accessOnly(t, "claude", secretAlt), f.hostCred(t, "account"))
	assert.NotContains(t, f.hostCred(t, "account"), "rt-")
	assert.Equal(t, secretWork, readOrEmpty(f.workReg), "nothing of A's scope came home")
	assert.Zero(t, res.WrittenBack)
	assert.NoDirExists(t, f.w.PrevAccountDir())

	refreshed := altCred("alt-brokered")
	require.NoError(t, os.WriteFile(f.altReg, []byte(refreshed), 0o600))
	rec, err := f.w.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{credFile}, rec.Pushed)
	assert.Equal(t, accessOnly(t, "claude", refreshed), f.hostCred(t, "account"))
}

// The #8366 symlink, on a rotating login (#8340): a credential rel the scope
// holds as a symlink is excluded from the read-back, so the pass never dies on
// it, and — the rotating half — nothing is ever taken back through it, even a
// full login the symlink points at. A registry refresh still reaches the
// sibling scope, and a regular file laid down at the rel converges to the
// registry's access-only copy.
func TestAccountReconcileToleratesASymlinkedCredentialPath_Rotating(t *testing.T) {
	noRefreshOnSend(t)
	a, b := syncedPair(t, secretV1)

	scopePath := filepath.Join(b.AccountDir(), testCredRel)
	target := filepath.Join(t.TempDir(), "real-credentials.json")
	require.NoError(t, os.WriteFile(target, []byte(secretV2), 0o600))
	require.NoError(t, os.Remove(scopePath))
	require.NoError(t, os.Symlink(target, scopePath))

	res, err := b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err, "a symlinked credential path must not kill the reconcile pass")
	require.NoError(t, res.PushErr)
	assert.Equal(t, 0, res.Written)
	assert.Equal(t, secretV1, registryCred(t, b), "nothing is taken back through the symlink")

	// The broker's refresh lands in the registry and reaches a.
	writeRegistryCred(t, a, secretV2)
	res, err = a.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	require.NoError(t, res.PushErr)
	assert.Equal(t, accessOnly(t, "claude", secretV2), scopeCred(t, a))

	// b keeps passing every tick while the symlink stands.
	res, err = b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err, "the symlinked scope's pass keeps succeeding every tick")
	require.NoError(t, res.PushErr)

	// A regular file at the rel — even a full login — rejoins and converges.
	require.NoError(t, os.Remove(scopePath))
	writeScopeCred(t, b, secretV1)
	res, err = b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, res.Written)
	assert.Equal(t, accessOnly(t, "claude", secretV2), scopeCred(t, b), "the scope converges to the registry's access-only copy")
	assert.Equal(t, secretV2, registryCred(t, b), "and the registry keeps the refresh only it holds")
}
