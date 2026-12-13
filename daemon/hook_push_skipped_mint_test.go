package daemon

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// A hook provision whose repo-config probe goes unanswered degrades to
// callback-less without ever calling Mint (#8435). Before #8438 that left the
// daemon's registry holding neither a callback ref nor a refused-mint marker,
// and pushCredentialForProvision read the empty state as a revocation: the
// clone of a private origin ran unauthenticated even though the project
// licenses push credentials. These tests drive the real session-side degrade
// branch against the daemon's own credentials object, then ask the seam the
// clone asks — a session-package fake is how #8435's CI stayed green while
// this path was broken.

const skippedMintPendingID = "pending-skipped-mint"

// skippedMintCreate registers a pending hook create and runs mintForProvision's
// degrade branch for it with the daemon's credentials object, returning the
// seam the clone would call.
func skippedMintCreate(t *testing.T, pf *pushFixture) (*sandboxCredentials, session.PushCredentialSource) {
	t.Helper()
	pf.mgr.mu.Lock()
	pf.mgr.pendingCreates[daemonInstanceKey(pf.repoA, "newbie")] = session.InstanceData{
		ID: skippedMintPendingID, Title: "newbie", Status: session.Loading, InFlightOp: session.OpCreating,
		CreatedByOperator: true,
		Worktree:          session.GitWorktreeData{RepoPath: pf.me.Path},
	}
	pf.mgr.mu.Unlock()

	creds := newSandboxCredentials(pf.mgr, skippedMintPendingID)
	unanswered := func(string) (bool, error) {
		return false, fmt.Errorf("git rev-parse: %w", config.ErrRepoProbeUnanswered)
	}
	spec := session.ProvisionSpec{RepoRoot: pf.me.Path}
	cred := session.MintForProvisionWithProbeForTest(&spec, session.BackendHook, creds, unanswered)
	require.False(t, cred.Granted(), "the degrade branch mints nothing")
	require.NotEmpty(t, cred.UnavailableReason)
	require.NotNil(t, spec.PushCredentialSource, "the degrade branch attaches the clone's fetch seam")
	assert.Empty(t, pf.mgr.sandboxTokens.refFor(skippedMintPendingID), "no mint ran, so no ref")
	return creds, spec.PushCredentialSource
}

func TestPushCredentialForProvision_AnswersAfterAMintSkippedByAnUnansweredProbe(t *testing.T) {
	pf := newPushFixture(t)
	pf.licenseHooks(t, true)
	_, src := skippedMintCreate(t, pf)

	assert.True(t, pf.mgr.sandboxTokens.mintWasRefused(skippedMintPendingID),
		"the skipped mint must be recorded the way a refused mint is (#8327)")
	token, err := src.PushCredentialForProvision(context.Background(), "https://github.com/owner/repo.git")
	require.NoError(t, err, "a mint skipped by an unanswered probe is not a revocation — the licensed clone must authenticate")
	assert.Equal(t, testPushToken, token)
	assert.Equal(t, int32(1), pf.tokenReads.Load())
}

func TestPushCredentialForProvision_RefusesAMintSkippedSessionOnceRevoked(t *testing.T) {
	pf := newPushFixture(t)
	pf.licenseHooks(t, true)
	creds, src := skippedMintCreate(t, pf)

	creds.Revoke()
	assert.False(t, pf.mgr.sandboxTokens.mintWasRefused(skippedMintPendingID),
		"a revocation clears the skipped-mint marker — a teardown is not a skip")
	token, err := src.PushCredentialForProvision(context.Background(), "https://github.com/owner/repo.git")
	require.Error(t, err)
	assert.Empty(t, token)
	assert.Contains(t, err.Error(), refusePushNotLive)
	assert.Zero(t, pf.tokenReads.Load(), "a revoked session must not read the token")
}

func TestPushCredentialForProvision_RefusesAMintSkippedSessionWithoutTheLicence(t *testing.T) {
	pf := newPushFixture(t)
	pf.licenseHooks(t, false)
	_, src := skippedMintCreate(t, pf)

	token, err := src.PushCredentialForProvision(context.Background(), "https://github.com/owner/repo.git")
	require.Error(t, err)
	assert.Empty(t, token)
	assert.Contains(t, err.Error(), refusePushNotLicensed,
		"the skipped-mint marker relaxes only the grant gate — the licence still withholds")
	assert.Zero(t, pf.tokenReads.Load(), "an unlicensed project must not read the token")
}
