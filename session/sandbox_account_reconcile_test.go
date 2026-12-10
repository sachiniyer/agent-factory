package session

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

const testCredRel = ".credentials.json"

func scopeCred(t *testing.T, w *sandboxWorkspace) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(w.AccountDir(), testCredRel))
	require.NoError(t, err)
	return string(b)
}

func registryCred(t *testing.T, w *sandboxWorkspace) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(w.spec.Account.Dir, testCredRel))
	require.NoError(t, err)
	return string(b)
}

func writeScopeCred(t *testing.T, w *sandboxWorkspace, data string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(w.AccountDir(), testCredRel), []byte(data), 0o600))
}

func writeRegistryCred(t *testing.T, w *sandboxWorkspace, data string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(w.spec.Account.Dir, testCredRel), []byte(data), 0o600))
}

// syncedPair is two live sessions' scopes on ONE account — the two "hosts" are
// two local temp dirs, so every real tar/sh command runs against real files.
func syncedPair(t *testing.T, secret string) (*sandboxWorkspace, *sandboxWorkspace) {
	t.Helper()
	acct := writeAccount(t, tmux.ProgramClaude, secret)
	a := workspaceOn(t, acct, "box1")
	b := workspaceOn(t, acct, "box1")
	require.NoError(t, a.syncAccountIn(time.Minute))
	require.NoError(t, b.syncAccountIn(time.Minute))
	return a, b
}

// The headline property: a refresh written on one session reaches every other
// live session on the account, via the registry, without either tearing down.
func TestAccountReconcilePropagatesARefreshToLiveSessions(t *testing.T) {
	a, b := syncedPair(t, testSecretA)

	// A's agent rotates its token on the host.
	writeScopeCred(t, a, "rotated-v2")

	res, err := a.reconcileAccount(time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Written)
	assert.Equal(t, "rotated-v2", registryCred(t, a), "the refresh commits to the registry mid-life")

	// B's next reconcile pushes it into B's scope.
	res, err = b.reconcileAccount(time.Minute)
	require.NoError(t, err)
	require.NoError(t, res.PushErr)
	assert.Equal(t, []string{testCredRel}, res.Pushed)
	assert.Equal(t, "rotated-v2", scopeCred(t, b), "the other live session receives the refresh")

	// And the loop runs the other way: B's next rotation reaches A.
	writeScopeCred(t, b, "rotated-v3")
	res, err = b.reconcileAccount(time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Written)
	res, err = a.reconcileAccount(time.Minute)
	require.NoError(t, err)
	assert.Equal(t, "rotated-v3", scopeCred(t, a))
}

// A scope whose write-back loses the CAS — its file changed too — does not
// poison the registry, and the pass then converges the scope to the registry's
// fresher copy. The stale copy never wins, in either direction.
func TestAccountReconcileStaleCopyNeverWins(t *testing.T) {
	a, b := syncedPair(t, testSecretA)
	writeScopeCred(t, a, "rotated-v2")
	_, err := a.reconcileAccount(time.Minute)
	require.NoError(t, err)

	// B's agent also wrote its file (a losing rotation attempt).
	writeScopeCred(t, b, "losing-write")
	res, err := b.reconcileAccount(time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 0, res.Written, "the stale copy is never written back")
	assert.Equal(t, []string{testCredRel}, res.Skipped)
	assert.Equal(t, []string{testCredRel}, res.Pushed)
	assert.Equal(t, "rotated-v2", registryCred(t, b), "the registry keeps the committed refresh")
	assert.Equal(t, "rotated-v2", scopeCred(t, b), "the scope converges to it")
}

// The push is conditional: a destination that changed between the pull's
// observation and the write is refused, never clobbered — the same
// stale-never-wins rule guarding the host side of the window.
func TestAccountReconcilePushNeverClobbersAConcurrentHostWrite(t *testing.T) {
	a, b := syncedPair(t, testSecretA)
	writeScopeCred(t, a, "rotated-v2")
	_, err := a.reconcileAccount(time.Minute)
	require.NoError(t, err)

	// Drive the push directly with a WRONG observed digest, as if B's agent had
	// written between pull and push.
	writeScopeCred(t, b, "fresh-host-write")
	applied, skipped, err := b.pushAccountFiles(map[string]string{testCredRel: "not-the-real-digest"}, time.Minute)
	require.NoError(t, err)
	assert.Empty(t, applied)
	assert.Equal(t, []string{testCredRel}, skipped)
	assert.Equal(t, "fresh-host-write", scopeCred(t, b), "a file that moved on is never overwritten")
	assert.Equal(t, "rotated-v2", registryCred(t, b), "the registry is untouched")

	// The next honest reconcile converges it: pull reads the real digest, the
	// CAS loses, and the push's digest check now passes.
	_, err = b.reconcileAccount(time.Minute)
	require.NoError(t, err)
	assert.Equal(t, "rotated-v2", scopeCred(t, b))
}

// The install is lossless, not just conditional: a destination that a host
// write occupied anywhere inside the check-and-replace window is refused
// (ln's atomic no-clobber), and whatever the host wrote stays in place.
func TestAccountPushNeverClobbersAWriteInsideTheWindow(t *testing.T) {
	a, b := syncedPair(t, testSecretA)
	writeScopeCred(t, a, "rotated-v2")
	_, err := a.reconcileAccount(time.Minute)
	require.NoError(t, err)

	// Mark the file for RESTORE ("" = the pull observed it absent), then put
	// a fresh agent write where the pull saw nothing — the state at install
	// time when the agent recreated its file inside the window.
	writeScopeCred(t, b, "write-inside-window")
	applied, skipped, err := b.pushAccountFiles(map[string]string{testCredRel: ""}, time.Minute)
	require.NoError(t, err)
	assert.Empty(t, applied)
	assert.Equal(t, []string{testCredRel}, skipped)
	assert.Equal(t, "write-inside-window", scopeCred(t, b), "a file created inside the window wins the path")
	assert.Equal(t, "rotated-v2", registryCred(t, b), "the registry is untouched")
}

// A scope restored after a daemon restart carries no baseline. Where host and
// registry still agree, the first reconcile re-arms it and write-backs work
// from then on; where they diverge, neither side can be proven newer, and the
// file is skipped rather than guessed.
func TestAccountReconcileAdoptsARestoredWorkspace(t *testing.T) {
	_, b := syncedPair(t, testSecretA)

	// Simulate B rebuilt post-restart: same scope on the host, no baseline.
	b.syncedVersion = nil
	b.restored = true

	res, err := b.reconcileAccount(time.Minute)
	require.NoError(t, err)
	assert.Equal(t, []string{testCredRel}, res.Adopted, "an unchanged scope re-arms its baseline")
	require.NotNil(t, b.syncedVersion[testCredRel])

	// From then on the restored session writes back like any other.
	writeScopeCred(t, b, "rotated-after-restart")
	res, err = b.reconcileAccount(time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Written)
	assert.Equal(t, "rotated-after-restart", registryCred(t, b))

	// Diverged at restore time: no way to say which side is newer — skipped,
	// not pushed and not adopted.
	d := workspaceOn(t, b.spec.Account, "box1")
	writeRegistryCred(t, b, "registry-version")
	require.NoError(t, d.syncAccountIn(time.Minute))
	writeScopeCred(t, d, "host-version")
	d.syncedVersion = nil
	d.restored = true
	res, err = d.reconcileAccount(time.Minute)
	require.NoError(t, err)
	assert.Equal(t, []string{testCredRel}, res.Skipped)
	assert.Empty(t, res.Adopted)
	assert.Equal(t, "registry-version", registryCred(t, d), "a diverged restored scope never wins on a guess")
	assert.Equal(t, "host-version", scopeCred(t, d), "nor is it clobbered")
}

// A credential the agent deleted from its scope is restored from the registry —
// absence needs no freshness proof because nothing is overwritten.
func TestAccountReconcileRestoresADeletedCredential(t *testing.T) {
	_, b := syncedPair(t, testSecretA)
	require.NoError(t, os.Remove(filepath.Join(b.AccountDir(), testCredRel)))

	res, err := b.reconcileAccount(time.Minute)
	require.NoError(t, err)
	require.NoError(t, res.PushErr)
	assert.Equal(t, []string{testCredRel}, res.Pushed)
	assert.Equal(t, testSecretA, scopeCred(t, b))
}

// A reconcile on a scope that is already gone — the teardown ran first — does
// nothing and fails nothing.
func TestAccountReconcileAfterTeardownIsANoOp(t *testing.T) {
	_, b := syncedPair(t, testSecretA)
	require.NoError(t, os.RemoveAll(b.AccountDir()))

	res, err := b.reconcileAccount(time.Minute)
	require.NoError(t, err)
	require.NoError(t, res.PushErr)
	assert.Equal(t, 0, res.Written)
	assert.Equal(t, testSecretA, registryCred(t, b), "the registry is untouched")
	assert.NoDirExists(t, b.AccountDir(), "nothing is recreated")
}

// A host removed from the list keeps its read-back licence but loses the send
// licence: the pull half still runs, the push reports its refusal, and the
// scope keeps its (now permanently stale) copy until teardown removes it.
func TestAccountReconcileDelistedHostReadsButIsSentNothing(t *testing.T) {
	a, b := syncedPair(t, testSecretA)
	writeScopeCred(t, a, "rotated-v2")
	_, err := a.reconcileAccount(time.Minute)
	require.NoError(t, err)
	assert.Equal(t, "rotated-v2", registryCred(t, a))

	// Delist box1: no entry at all — the licence cannot hold.
	saveDefaultHost(t, map[string]config.HostConfig{}, "")

	res, err := b.reconcileAccount(time.Minute)
	require.NoError(t, err, "the read-back licence still holds")
	require.Error(t, res.PushErr, "the send licence must refuse")
	assert.Empty(t, res.Pushed)
	assert.Equal(t, testSecretA, scopeCred(t, b), "nothing is sent — the stale copy stays until teardown")
}

// The Instance-level pass: a started session's refresh is pulled to the
// registry by the same call the daemon loop makes.
func TestInstanceReconcileSyncedAccountPullsARefresh(t *testing.T) {
	acct := writeAccount(t, tmux.ProgramClaude, testSecretA)
	dir := t.TempDir()
	p := &sandboxProvisioner{sessionDir: dir}
	p.runCommandFn = func(d time.Duration, script string, stdin io.Reader, combined bool) ([]byte, error) {
		return localShell{}.Run(d, script, stdin, combined)
	}
	w := &sandboxWorkspace{shell: p, SessionDir: dir, spec: ProvisionSpec{Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target}}
	require.NoError(t, w.syncAccountIn(time.Minute))
	p.account = w
	inst := &Instance{Title: "t", backend: &sshBackend{provisioner: p, cleanup: &SSHRuntimeCleanupData{SessionDir: dir}}, started: true, Host: "box1", Tabs: []*Tab{newRemoteAgentTab()}}

	writeScopeCred(t, w, "rotated-via-instance")
	require.NoError(t, inst.ReconcileSyncedAccount())
	assert.Equal(t, "rotated-via-instance", registryCred(t, w))

	// A killed session declines rather than queueing.
	inst.mu.Lock()
	inst.userKilled = true
	inst.mu.Unlock()
	writeScopeCred(t, w, "after-kill")
	require.NoError(t, inst.ReconcileSyncedAccount())
	assert.Equal(t, "rotated-via-instance", registryCred(t, w), "no pass runs on a killed session")
}

// The guard against the swap fence: a session under a durable in-flight swap
// record never reconciles — the host's live scope may no longer belong to the
// recorded account.
func TestInstanceReconcileSkipsAnInFlightOffBoxSwap(t *testing.T) {
	acct := writeAccount(t, tmux.ProgramClaude, testSecretA)
	dir := t.TempDir()
	p := &sandboxProvisioner{sessionDir: dir}
	p.runCommandFn = func(d time.Duration, script string, stdin io.Reader, combined bool) ([]byte, error) {
		return localShell{}.Run(d, script, stdin, combined)
	}
	w := &sandboxWorkspace{shell: p, SessionDir: dir, spec: ProvisionSpec{Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target}}
	require.NoError(t, w.syncAccountIn(time.Minute))
	p.account = w
	inst := &Instance{Title: "t", backend: &sshBackend{provisioner: p, cleanup: &SSHRuntimeCleanupData{SessionDir: dir}}, started: true, Host: "box1", Tabs: []*Tab{newRemoteAgentTab()}}
	inst.SetOffBoxSwapInFlightForTest(&InFlightOffBoxSwapData{SwapID: "s1", From: acct.Name, To: "other"})

	writeScopeCred(t, w, "rotated-under-fence")
	require.NoError(t, inst.ReconcileSyncedAccount())
	assert.Equal(t, testSecretA, registryCred(t, w), "nothing moves while the swap's identity is unproven")

	// The fence lifts the way a settled swap presents it: the record is gone
	// and the startup-unknown state it forced up is resolved too. Clearing
	// only the record leaves the guard's StartupStateUnknown check in place.
	inst.SetOffBoxSwapInFlightForTest(nil)
	inst.startupStateUnknown = false
	require.NoError(t, inst.ReconcileSyncedAccount())
	assert.Equal(t, "rotated-under-fence", registryCred(t, w), "it reconciles once the fence clears")
}

// Nothing to reconcile: no account, no pass, no error — and no shell round-trip.
func TestReconcileSyncedAccountWithoutAnAccountIsSilent(t *testing.T) {
	p := &sandboxProvisioner{sessionDir: t.TempDir()}
	p.runCommandFn = func(time.Duration, string, io.Reader, bool) ([]byte, error) {
		t.Fatal("no command may run for a session with no synced account")
		return nil, errors.New("unreachable")
	}
	inst := &Instance{Title: "t", backend: &sshBackend{provisioner: p}, started: true}
	require.NoError(t, inst.ReconcileSyncedAccount())
}
