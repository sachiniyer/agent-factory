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

// Credentials for this file's tests: account "acct-1" is what syncedPair
// registers; a DIFFERENT accountID mints another account whose token must
// never commit (fakeClaudeCred lives in sandbox_account_test.go).
var (
	secretV1 = fakeClaudeCred("v1", "acct-1")
	secretV2 = fakeClaudeCred("v2", "acct-1")
	secretV3 = fakeClaudeCred("v3", "acct-1")
)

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
	wholeCopySync(t)
	a, b := syncedPair(t, secretV1)

	// A's agent rotates its token on the host.
	writeScopeCred(t, a, secretV2)

	res, err := a.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Written)
	assert.Equal(t, secretV2, registryCred(t, a), "the refresh commits to the registry mid-life")

	// B's next reconcile pushes it into B's scope.
	res, err = b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	require.NoError(t, res.PushErr)
	assert.Equal(t, []string{testCredRel}, res.Pushed)
	assert.Equal(t, secretV2, scopeCred(t, b), "the other live session receives the refresh")

	// And the loop runs the other way: B's next rotation reaches A.
	writeScopeCred(t, b, secretV3)
	res, err = b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Written)
	res, err = a.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, secretV3, scopeCred(t, a))
}

// A scope whose write-back loses the CAS — its file changed too — does not
// poison the registry, and the pass then converges the scope to the registry's
// fresher copy. The stale copy never wins, in either direction.
func TestAccountReconcileStaleCopyNeverWins(t *testing.T) {
	wholeCopySync(t)
	a, b := syncedPair(t, secretV1)
	writeScopeCred(t, a, secretV2)
	_, err := a.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)

	// B's agent also wrote its file (a losing rotation attempt — a refresh of
	// the same account, so the content gate passes and the CAS decides it).
	writeScopeCred(t, b, fakeClaudeCred("v-losing", "acct-1"))
	res, err := b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, res.Written, "the stale copy is never written back")
	assert.Equal(t, []string{testCredRel}, res.Skipped)
	assert.Equal(t, []string{testCredRel}, res.Pushed)
	assert.Equal(t, secretV2, registryCred(t, b), "the registry keeps the committed refresh")
	assert.Equal(t, secretV2, scopeCred(t, b), "the scope converges to it")
}

// The push is conditional: a destination that changed between the pull's
// observation and the write is refused, never clobbered — the same
// stale-never-wins rule guarding the host side of the window.
func TestAccountReconcilePushNeverClobbersAConcurrentHostWrite(t *testing.T) {
	wholeCopySync(t)
	a, b := syncedPair(t, secretV1)
	writeScopeCred(t, a, secretV2)
	_, err := a.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)

	// Drive the push directly with a WRONG observed digest, as if B's agent had
	// written between pull and push.
	writeScopeCred(t, b, secretV3)
	applied, skipped, err := b.pushAccountFiles(map[string]string{testCredRel: "not-the-real-digest"}, time.Minute)
	require.NoError(t, err)
	assert.Empty(t, applied)
	assert.Equal(t, []string{testCredRel}, skipped)
	assert.Equal(t, secretV3, scopeCred(t, b), "a file that moved on is never overwritten")
	assert.Equal(t, secretV2, registryCred(t, b), "the registry is untouched")

	// The next honest reconcile converges it: pull reads the real digest, the
	// CAS loses, and the push's digest check now passes.
	_, err = b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, secretV2, scopeCred(t, b))
}

// The install is lossless, not just conditional: a destination that a host
// write occupied anywhere inside the check-and-replace window is refused
// (install's atomic no-clobber), and whatever the host wrote stays in place.
func TestAccountPushNeverClobbersAWriteInsideTheWindow(t *testing.T) {
	wholeCopySync(t)
	a, b := syncedPair(t, secretV1)
	writeScopeCred(t, a, secretV2)
	_, err := a.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)

	// Mark the file for RESTORE ("" = the pull observed it absent), then put
	// a fresh agent write where the pull saw nothing — the state at install
	// time when the agent recreated its file inside the window.
	writeScopeCred(t, b, secretV3)
	applied, skipped, err := b.pushAccountFiles(map[string]string{testCredRel: ""}, time.Minute)
	require.NoError(t, err)
	assert.Empty(t, applied)
	assert.Equal(t, []string{testCredRel}, skipped)
	assert.Equal(t, secretV3, scopeCred(t, b), "a file created inside the window wins the path")
	assert.Equal(t, secretV2, registryCred(t, b), "the registry is untouched")
}

// putback's restore is lossless on filesystems with NO hard links too (P1):
// a refused displace must reinstall the displaced content — the way install's
// set -C noclobber fallback does — never rm it away, or the next tick would
// install the registry's older copy over the agent's newer write.
func TestAccountPushPutbackRestoresWhenLnFails(t *testing.T) {
	a, b := syncedPair(t, secretV1)
	writeScopeCred(t, a, secretV2)
	_, err := a.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)

	// PATH shims model the P1 failure: ln fails as it does on a no-hardlink
	// filesystem, and sha256sum reports a different digest for the displaced
	// file — the mid-window write the re-verify exists to catch. putback must
	// land the displaced content back via the noclobber-create fallback —
	// the old bare-ln putback would rm it and leave the path empty.
	shim := t.TempDir()
	writeFile := func(name, body string) {
		require.NoError(t, os.WriteFile(filepath.Join(shim, name), []byte(body), 0o755))
	}
	writeFile("ln", "#!/bin/sh\nexit 1\n")
	writeFile("sha256sum", "#!/bin/sh\n"+
		"PATH=\"${PATH#"+shim+":}\"; export PATH\n"+
		"case \"$1\" in *.afq.*) printf 'deadbeef  -\\n' ;; *) sha256sum \"$1\" ;; esac\n")
	t.Setenv("PATH", shim+":"+os.Getenv("PATH"))

	writeScopeCred(t, b, secretV1) // digest matches the pull's observation
	applied, skipped, err := b.pushAccountFiles(map[string]string{testCredRel: accountVersion([]byte(secretV1))}, time.Minute)
	require.NoError(t, err)
	assert.Empty(t, applied)
	assert.Equal(t, []string{testCredRel}, skipped)
	assert.Equal(t, secretV1, scopeCred(t, b),
		"the displaced file is restored by the no-hardlink fallback, never rm'ed away")

	// When install's mv -n is refused too — an mv without the flag, or a
	// read-only directory — the displaced file is renamed back by a bare mv
	// rather than deleted: the credential is lost only when restoring it was
	// impossible.
	writeFile("mv", "#!/bin/sh\n"+
		"PATH=\"${PATH#"+shim+":}\"; export PATH\n"+
		"case \"$1\" in -n) exit 1 ;; *) mv \"$@\" ;; esac\n")
	writeScopeCred(t, b, secretV1)
	applied, skipped, err = b.pushAccountFiles(map[string]string{testCredRel: accountVersion([]byte(secretV1))}, time.Minute)
	require.NoError(t, err)
	assert.Empty(t, applied)
	assert.Equal(t, []string{testCredRel}, skipped)
	assert.Equal(t, secretV1, scopeCred(t, b),
		"a failed install falls back to renaming the displaced file back — it is never deleted on a restore failure")
}

// A pass that dies mid-install leaves .afq.*/.afsync.* leftovers holding
// credential bytes (P2-a): the next pass sweeps its own suffixes before it
// stages anything.
func TestAccountPushSweepsItsLeftoverQuarantineFiles(t *testing.T) {
	wholeCopySync(t)
	a, b := syncedPair(t, secretV1)
	writeScopeCred(t, a, secretV2)
	_, err := a.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)

	dir := b.AccountDir()
	for _, name := range []string{testCredRel + ".afq.4242", testCredRel + ".afsync.777", "stray.afq.1"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("leftover-bytes"), 0o600))
	}

	applied, _, err := b.pushAccountFiles(map[string]string{testCredRel: accountVersion([]byte(secretV1))}, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, []string{testCredRel}, applied)
	assert.Equal(t, secretV2, scopeCred(t, b))
	for _, name := range []string{testCredRel + ".afq.4242", testCredRel + ".afsync.777", "stray.afq.1"} {
		assert.NoFileExists(t, filepath.Join(dir, name), "the pass sweeps its own suffixes, whatever left them")
	}
}

// A scope restored after a daemon restart carries no baseline. Where host and
// registry still agree, the first reconcile re-arms it and write-backs work
// from then on; where they diverge, nothing proves which side is newer, so the
// registry — the designated authority — converges the scope and the file
// rejoins sync rather than staying dead for the session (P2-b).
func TestAccountReconcileAdoptsARestoredWorkspace(t *testing.T) {
	wholeCopySync(t)
	_, b := syncedPair(t, secretV1)

	// Simulate B rebuilt post-restart: same scope on the host, no baseline.
	b.syncedVersion = nil
	b.restored = true

	res, err := b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{testCredRel}, res.Adopted, "an unchanged scope re-arms its baseline")
	require.NotNil(t, b.syncedVersion[testCredRel])

	// From then on the restored session writes back like any other.
	writeScopeCred(t, b, secretV2)
	res, err = b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Written)
	assert.Equal(t, secretV2, registryCred(t, b))

	// Diverged at restore time: no way to say which side is newer — the
	// registry converges the scope to its copy, and the file syncs again.
	d := workspaceOn(t, b.spec.Account, "box1")
	writeRegistryCred(t, b, secretV1)
	require.NoError(t, d.syncAccountIn(time.Minute))
	writeScopeCred(t, d, secretV3)
	d.syncedVersion = nil
	d.restored = true
	res, err = d.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{testCredRel}, res.Skipped, "a diverged file is not written back on a guess")
	assert.Empty(t, res.Adopted)
	assert.Equal(t, secretV1, registryCred(t, d), "the registry's copy is never guessed at")
	assert.Equal(t, secretV1, scopeCred(t, d), "the scope converges to the authority — it does not stay dead")
	assert.Equal(t, accountVersion([]byte(secretV1)), d.syncedVersion[testCredRel], "the baseline re-arms to the converged version")

	// And the file really rejoined sync: its next refresh writes back.
	writeScopeCred(t, d, fakeClaudeCred("v4", "acct-1"))
	res, err = d.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Written, "a converged file participates in write-back again")
}

// A pulled file that does not look like a refresh of THIS account never
// commits (P2-c): garbage, a foreign-format file, and another account's token
// are all refused, logged, and the scope converges back to the registry's good
// copy — the poison never reaches a sibling session through the registry.
func TestAccountReconcileRefusesNonCredentialContent(t *testing.T) {
	wholeCopySync(t)
	for _, tc := range []struct {
		name   string
		poison string
	}{
		{"not JSON", "not a credential file"},
		{"JSON but wrong shape", `{"token":"garbage"}`},
		{"another account's credential", fakeClaudeCred("v2", "acct-2")},
		{"dropped identity field", `{"claudeAiOauth":{"accessToken":"x","refreshToken":"r","expiresAt":4102444800000}}`},
		// The identity fields all match but the token's type changed — a
		// corrupted credential, not a refresh; committing it would log every
		// sibling out.
		{"null token", `{"claudeAiOauth":{"accessToken":null,"refreshToken":"rt-v1","expiresAt":4102444800000,"accountUuid":"acct-1","subscriptionType":"pro","scopes":["user:inference","user:profile"]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := syncedPair(t, secretV1)
			writeScopeCred(t, a, tc.poison)
			res, err := a.reconcileAccount(time.Minute, nil)
			require.NoError(t, err)
			assert.Equal(t, 0, res.Written)
			assert.Equal(t, []string{testCredRel}, res.Skipped)
			assert.Equal(t, secretV1, registryCred(t, a), "poisoned content never commits")
			assert.Equal(t, secretV1, scopeCred(t, a), "the scope converges back to the good copy")

			// The sibling's next reconcile sees an unchanged registry — the
			// poisoned bytes never reached it.
			res, err = b.reconcileAccount(time.Minute, nil)
			require.NoError(t, err)
			assert.Empty(t, res.Pushed)
			assert.Equal(t, secretV1, scopeCred(t, b))
		})
	}

	// A refresh that only adds a field — the way an agent upgrade extends its
	// file — still commits: the identity fields all match.
	a, b := syncedPair(t, secretV1)
	writeScopeCred(t, a, `{"claudeAiOauth":{"accessToken":"v9","refreshToken":"rt-v9","expiresAt":4102444800000,"accountUuid":"acct-1","subscriptionType":"pro","scopes":["user:inference","user:profile"],"newField":true},"addedByUpgrade":7}`)
	res, err := a.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Written, "a superset refresh is still a refresh")
	res, err = b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Contains(t, scopeCred(t, b), "addedByUpgrade", "and it reaches siblings")
}

// A credential the agent deleted from its scope is restored from the registry —
// absence needs no freshness proof because nothing is overwritten.
func TestAccountReconcileRestoresADeletedCredential(t *testing.T) {
	wholeCopySync(t)
	_, b := syncedPair(t, secretV1)
	require.NoError(t, os.Remove(filepath.Join(b.AccountDir(), testCredRel)))

	res, err := b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	require.NoError(t, res.PushErr)
	assert.Equal(t, []string{testCredRel}, res.Pushed)
	assert.Equal(t, secretV1, scopeCred(t, b))
}

// A reconcile on a scope that is already gone — the teardown ran first — does
// nothing and fails nothing.
func TestAccountReconcileAfterTeardownIsANoOp(t *testing.T) {
	_, b := syncedPair(t, secretV1)
	require.NoError(t, os.RemoveAll(b.AccountDir()))

	res, err := b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	require.NoError(t, res.PushErr)
	assert.Equal(t, 0, res.Written)
	assert.Equal(t, secretV1, registryCred(t, b), "the registry is untouched")
	assert.NoDirExists(t, b.AccountDir(), "nothing is recreated")
}

// A host removed from the list keeps its read-back licence but loses the send
// licence entirely (P2-d): its scope stays reachable and removable, but its
// pull must NOT commit into the registry, its scope converges to nothing, and
// the teardown write-back is refused the same way — only cleanup remains.
func TestAccountReconcileDelistedHostReadsButIsSentNothing(t *testing.T) {
	wholeCopySync(t)
	a, b := syncedPair(t, secretV1)
	writeScopeCred(t, a, secretV2)
	_, err := a.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, secretV2, registryCred(t, a))

	// Delist box1: no entry at all — the licence cannot hold.
	saveDefaultHost(t, map[string]config.HostConfig{}, "")

	res, err := b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err, "the read-back licence still holds")
	require.Error(t, res.PushErr, "the send licence must refuse the convergence push")
	assert.Empty(t, res.Pushed)
	assert.Equal(t, secretV1, scopeCred(t, b), "nothing is sent — the stale copy stays until teardown")

	// A file the delisted host changed must NOT commit into the registry.
	writeScopeCred(t, b, fakeClaudeCred("v-delisted", "acct-1"))
	res, err = b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	require.Error(t, res.PushErr)
	assert.Equal(t, 0, res.Written, "a delisted host's pull never commits")
	assert.Equal(t, []string{testCredRel}, res.Skipped)
	assert.Equal(t, secretV2, registryCred(t, b), "the registry is untouched by the delisted host")

	// The teardown write-back is refused on the same licence.
	wb, err := b.writeBackAccount(time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 0, wb.Written)
	assert.Equal(t, secretV2, registryCred(t, b))
}

// The caller's stop channel is honoured between the pull and the push (P3): a
// session being killed mid-reconcile must not start a credential send after
// its stop fired.
func TestAccountReconcileHonoursTheStopBeforePush(t *testing.T) {
	wholeCopySync(t)
	a, b := syncedPair(t, secretV1)
	writeScopeCred(t, a, secretV2)
	_, err := a.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)

	stop := make(chan struct{})
	close(stop)
	res, err := b.reconcileAccount(time.Minute, stop)
	require.NoError(t, err)
	assert.ErrorIs(t, res.PushErr, errReconcileStopped)
	assert.Empty(t, res.Pushed)
	assert.Equal(t, secretV1, scopeCred(t, b), "a stopped pass sends nothing")
}

// The Instance-level pass: a started session's refresh is pulled to the
// registry by the same call the daemon loop makes.
func TestInstanceReconcileSyncedAccountPullsARefresh(t *testing.T) {
	wholeCopySync(t)
	acct := writeAccount(t, tmux.ProgramClaude, secretV1)
	dir := t.TempDir()
	p := &sandboxProvisioner{sessionDir: dir}
	p.runCommandFn = func(d time.Duration, script string, stdin io.Reader, combined bool) ([]byte, error) {
		return localShell{}.Run(d, script, stdin, combined)
	}
	w := &sandboxWorkspace{shell: p, SessionDir: dir, spec: ProvisionSpec{Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target}}
	require.NoError(t, w.syncAccountIn(time.Minute))
	p.account = w
	inst := &Instance{Title: "t", backend: &sshBackend{provisioner: p, cleanup: &SSHRuntimeCleanupData{SessionDir: dir}}, started: true, Host: "box1", Tabs: []*Tab{newRemoteAgentTab()}}

	writeScopeCred(t, w, secretV2)
	require.NoError(t, inst.ReconcileSyncedAccount(nil))
	assert.Equal(t, secretV2, registryCred(t, w))

	// A killed session declines rather than queueing.
	inst.mu.Lock()
	inst.userKilled = true
	inst.mu.Unlock()
	writeScopeCred(t, w, secretV3)
	require.NoError(t, inst.ReconcileSyncedAccount(nil))
	assert.Equal(t, secretV2, registryCred(t, w), "no pass runs on a killed session")
}

// The guard against the swap fence: a session under a durable in-flight swap
// record never reconciles — the host's live scope may no longer belong to the
// recorded account.
func TestInstanceReconcileSkipsAnInFlightOffBoxSwap(t *testing.T) {
	wholeCopySync(t)
	acct := writeAccount(t, tmux.ProgramClaude, secretV1)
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

	writeScopeCred(t, w, secretV2)
	require.NoError(t, inst.ReconcileSyncedAccount(nil))
	assert.Equal(t, secretV1, registryCred(t, w), "nothing moves while the swap's identity is unproven")

	// The fence lifts the way a settled swap presents it: the record is gone
	// and the startup-unknown state it forced up is resolved too. Clearing
	// only the record leaves the guard's StartupStateUnknown check in place.
	inst.SetOffBoxSwapInFlightForTest(nil)
	inst.startupStateUnknown = false
	require.NoError(t, inst.ReconcileSyncedAccount(nil))
	assert.Equal(t, secretV2, registryCred(t, w), "it reconciles once the fence clears")
}

// Nothing to reconcile: no account, no pass, no error — and no shell round-trip.
func TestReconcileSyncedAccountWithoutAnAccountIsSilent(t *testing.T) {
	p := &sandboxProvisioner{sessionDir: t.TempDir()}
	p.runCommandFn = func(time.Duration, string, io.Reader, bool) ([]byte, error) {
		t.Fatal("no command may run for a session with no synced account")
		return nil, errors.New("unreachable")
	}
	inst := &Instance{Title: "t", backend: &sshBackend{provisioner: p}, started: true}
	require.NoError(t, inst.ReconcileSyncedAccount(nil))
}

// A symlink at a credential rel is honest host state every other half of the loop
// accepts (the launch guard's [ -f ], the push's [ -f ]/sha256sum, the restore-mark's
// os.Stat.IsRegular all follow it). The read-back used to list it with [ -f ] and tar
// it as a TypeSymlink member, which readAccountArchive refuses whole — killing the
// reconcile pass every tick for the session's life (commit 2c9d53ca). Excluding the
// symlink up front reads it back as a per-file absence, so the pass completes and the
// loop keeps converging the rest, while the whole-archive refusal stays intact for a
// genuinely hostile sender.
func TestAccountReconcileToleratesASymlinkedCredentialPath(t *testing.T) {
	wholeCopySync(t)
	a, b := syncedPair(t, secretV1)

	// Replace b's credential with a symlink to a regular file holding the content
	// it synced in — honest host state a dotfile manager or setup hook might plant
	// inside the session's scope.
	scopePath := filepath.Join(b.AccountDir(), testCredRel)
	target := filepath.Join(t.TempDir(), "real-credentials.json")
	require.NoError(t, os.WriteFile(target, []byte(secretV1), 0o600))
	require.NoError(t, os.Remove(scopePath))
	require.NoError(t, os.Symlink(target, scopePath))

	// The pass must NOT fail: the symlinked rel is excluded from the read-back, so
	// no hostile-looking symlink member reaches the archive parser, and the pass
	// runs to its commit/push phases instead of dying in the pull.
	res, err := b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err, "a symlinked credential path must not kill the whole reconcile pass")
	require.NoError(t, res.PushErr)
	assert.Equal(t, 0, res.Written, "the symlinked rel reads as absent — nothing is pulled through it")

	// A refresh committed by another session propagates through the loop without
	// the symlinked scope aborting the pass.
	writeScopeCred(t, a, secretV2)
	res, err = a.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Written)
	assert.Equal(t, secretV2, registryCred(t, a), "the refresh reaches the registry")

	// b's pass keeps succeeding every tick — the loop no longer dies on the
	// symlink. The symlinked credential is treated as a host write that wins the
	// path: the push's digest check sees the symlink's content, not the "" restore
	// marker, so it refuses to clobber it and the file keeps its stale copy. The
	// pass itself completes cleanly, so every other credential file still converges.
	res, err = b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err, "the symlinked scope's pass keeps succeeding every tick")
	require.NoError(t, res.PushErr)
	assert.Equal(t, secretV2, registryCred(t, b), "the registry keeps the refresh a committed")

	// Remove the symlink and lay down a regular file: the scope re-joins sync on
	// the next pass, proving the exclusion is a per-file skip, not a permanent
	// dead state for the rel.
	require.NoError(t, os.Remove(scopePath))
	writeScopeCred(t, b, secretV2)
	res, err = b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, res.Written, "an unchanged regular file is not a refresh")
	assert.Equal(t, secretV2, scopeCred(t, b), "a regular file at the rel converges normally")
}
