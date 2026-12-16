package daemon

import (
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// waitSandboxEndpointStopped waits for the endpoint's Serve to return.
func waitSandboxEndpointStopped(t *testing.T, ep *sandboxEndpoint) {
	t.Helper()
	select {
	case <-ep.stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the sandbox callback endpoint's Serve did not return after its listener closed")
	}
}

// An endpoint whose listener dies without a close must stop reporting the
// callback healthy and stop minting against its socket (#8460). Before the fix
// the serve goroutine only logged: the bound socket stayed set, so the picker
// said "" (healthy), Mint handed out grants naming a socket nothing accepted
// on, RestoreCallback re-registered credentials as restored, and the fence a
// grant revalidates against never moved.
func TestSandboxEndpointDeathStopsCallbackHealthAndMinting(t *testing.T) {
	m := &Manager{}
	sock := filepath.Join(testguard.SocketTempDir(t), "cb.sock")
	ep, err := m.startSandboxCallbackEndpoint(http.NotFoundHandler(), sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ep.close() })

	require.Empty(t, m.callbackUnavailableReason(), "a bound endpoint reports callbacks available")
	creds := newSandboxCredentials(m, "sess-before")
	before, err := creds.Mint()
	require.NoError(t, err, "a bound endpoint mints")
	require.Equal(t, sock, before.Socket)
	require.NoError(t, before.Revalidate())
	ref := m.sandboxTokens.refFor("sess-before")
	require.NotEmpty(t, ref)

	// Kill the listener out from under Serve: it returns a non-ErrServerClosed
	// error, exactly as an unexpected accept failure does.
	require.NoError(t, ep.ln.Close())
	waitSandboxEndpointStopped(t, ep)

	reason := m.callbackUnavailableReason()
	assert.NotEmpty(t, reason, "a dead endpoint must not be reported healthy")
	assert.Contains(t, reason, "stopped unexpectedly", "the status must say why callbacks are unavailable")

	_, err = newSandboxCredentials(m, "sess-after").Mint()
	require.Error(t, err, "a dead endpoint must not mint")
	assert.Contains(t, err.Error(), "stopped unexpectedly")
	assert.Empty(t, m.sandboxTokens.refFor("sess-after"), "a refused mint leaves no credential")
	assert.True(t, m.sandboxTokens.mintWasRefused("sess-after"),
		"the refusal is recorded so the provision-time clone still degrades rather than fails")

	assert.Error(t, before.Revalidate(),
		"a grant issued before the death must fail revalidation: its socket no longer accepts")

	err = newSandboxCredentials(m, "sess-restored").RestoreCallback(ref)
	require.Error(t, err, "a restore against a dead endpoint must not report the callback restored")
	assert.Empty(t, m.sandboxTokens.refFor("sess-restored"))
}

// A graceful close is not a death: it records no cause and leaves the fence
// alone (the daemon's shutdown clears the bound socket itself).
func TestSandboxEndpointCloseIsNotADeath(t *testing.T) {
	m := &Manager{}
	sock := filepath.Join(testguard.SocketTempDir(t), "cb.sock")
	ep, err := m.startSandboxCallbackEndpoint(http.NotFoundHandler(), sock)
	require.NoError(t, err)
	fence := m.sandboxTokens.invalidationCount()

	require.NoError(t, ep.close())
	waitSandboxEndpointStopped(t, ep)

	assert.Nil(t, m.sandboxEndpointDeath.Load(), "a close must not be reported as an unexpected stop")
	assert.Equal(t, fence, m.sandboxTokens.invalidationCount(), "a close must not advance the fence")
}

// A death reported for a socket that is no longer the bound one must not undo
// the later bind.
func TestSandboxEndpointStaleDeathKeepsTheCurrentBind(t *testing.T) {
	m := &Manager{}
	m.setSandboxEndpointSocket("/af-home/new.sock")
	fence := m.sandboxTokens.invalidationCount()

	m.sandboxEndpointDied("/af-home/old.sock", errors.New("accept: boom"))

	assert.Empty(t, m.callbackUnavailableReason())
	assert.Equal(t, fence, m.sandboxTokens.invalidationCount())

	// The current one dying does take effect, with its cause.
	m.sandboxEndpointDied("/af-home/new.sock", errors.New("accept: boom"))
	assert.Contains(t, m.callbackUnavailableReason(), "accept: boom")
	assert.NotEqual(t, fence, m.sandboxTokens.invalidationCount())

	// A rebind clears the recorded cause.
	m.setSandboxEndpointSocket("/af-home/new.sock")
	assert.Empty(t, m.callbackUnavailableReason())
	assert.Nil(t, m.sandboxEndpointDeath.Load())
}
