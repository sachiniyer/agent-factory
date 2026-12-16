package session

import (
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// #8526: the periodic account reconcile — the pass the daemon's reconcile loop
// runs on every live synced-account session, and the credential broker runs on
// every scope of an account it just refreshed, both on the daemon-start phase —
// holds the provisioner's reapMu across a remote round trip. The carrier lookup
// used to need that same lock, gave up after ~10ms, and so refused a callback
// credential that arrived through its OWN forward. This drives the real step
// and parks it inside its remote read, so the window is held open
// deterministically rather than raced for.
func TestCallbackCarrierRefAnswersWhileTheAccountReconcileHoldsTheLock(t *testing.T) {
	wholeCopySync(t)
	acct := writeAccount(t, tmux.ProgramClaude, secretV1)
	dir := t.TempDir()
	own := &sandboxProvisioner{sessionDir: dir, reverseFwds: []string{"/h/a.sock:/d.sock"}, callbackRef: "ref-own"}
	own.runCommandFn = func(d time.Duration, script string, stdin io.Reader, combined bool) ([]byte, error) {
		return localShell{}.Run(d, script, stdin, combined)
	}
	w := &sandboxWorkspace{shell: own, SessionDir: dir, spec: ProvisionSpec{Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target}}
	require.NoError(t, w.syncAccountIn(time.Minute))
	own.account = w
	other := &sandboxProvisioner{reverseFwds: []string{"/h/b.sock:/d.sock"}, callbackRef: "ref-other"}
	pgidOwn, pgidOther := startCarrierTunnel(t, own), startCarrierTunnel(t, other)

	// The reconcile's remote read parks until released.
	entered, release := make(chan struct{}), make(chan struct{})
	own.runCommandFn = func(d time.Duration, script string, stdin io.Reader, combined bool) ([]byte, error) {
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-release
		return localShell{}.Run(d, script, stdin, combined)
	}
	inst := &Instance{Title: "t", backend: &sshBackend{provisioner: own, cleanup: &SSHRuntimeCleanupData{SessionDir: dir}}, started: true, Host: "box1", Tabs: []*Tab{newRemoteAgentTab()}}
	passDone := make(chan error, 1)
	go func() { passDone <- inst.ReconcileSyncedAccount(nil) }()
	released := false
	defer func() {
		if !released {
			close(release)
			<-passDone
		}
	}()
	select {
	case <-entered:
	case err := <-passDone:
		t.Fatalf("the reconcile pass never reached its remote read: %v", err)
	}
	require.False(t, own.reapMu.TryLock(), "the pass holds reapMu across its remote read — the window #8526 refused in")

	ref, ok := CallbackCarrierRef(pgidOwn)
	assert.True(t, ok, "a credential on its own forward is answered while a reconcile holds the tunnel lock")
	assert.Equal(t, "ref-own", ref)

	// The binding is not loosened in the window: another session's forward
	// still names that session, and no forward names nothing.
	ref, ok = CallbackCarrierRef(pgidOther)
	require.True(t, ok)
	assert.Equal(t, "ref-other", ref, "another session's forward never names the owner")
	_, ok = CallbackCarrierRef(pgidOwn + pgidOther)
	assert.False(t, ok, "a group that is no session's tunnel carries nothing")

	close(release)
	released = true
	require.NoError(t, <-passDone)
}
