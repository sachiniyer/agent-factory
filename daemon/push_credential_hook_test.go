package daemon

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// Push credentials for provision_cmd hook sandboxes (#5571), the daemon half.
// The licence is the session's project's hook_credentials.push — never a
// machine-level opt-in — and a hook placement names no machine for the taint
// model to see. Everything else is the route's gate set.

// licenseHooks makes the project-licence seam answer push for every repo it is
// asked about — a project's hook_credentials.push = true.
func (pf *pushFixture) licenseHooks(t *testing.T, push bool) {
	t.Helper()
	prev := repoConfigFor
	repoConfigFor = func(context.Context, string) (*config.ResolvedConfig, error) {
		return &config.ResolvedConfig{Config: config.Config{
			HookCredentials: config.HookCredentialsConfig{Push: push},
		}}, nil
	}
	t.Cleanup(func() { repoConfigFor = prev })
}

// placeHook records me as a provision_cmd hook session: the persisted backend
// type is "remote" and the placement carries the callback identity the mint
// registered, with no machine.
func (pf *pushFixture) placeHook(title, ref string) {
	pf.backends[title] = "remote"
	pf.placements[title] = session.PushPlacement{Hook: true, CallbackRef: ref}
	pf.origins[title] = ownOrigin
}

// registerHookChild tracks a hook session ANOTHER session created — the lane an
// agent dispatched, which the project's opt-in still licenses (#5571). eligible
// is the create-time verdict stamped on the row: the lane of a creator that
// passed the eligibility check is lent like the operator's own; an ineligible
// creator's is never credentialed, whatever the licence reads later (#8267
// review, P2-1).
func (pf *pushFixture) registerHookChild(t *testing.T, eligible bool) (*session.Instance, string) {
	t.Helper()
	child, err := session.NewInstance(session.InstanceOptions{Title: "hook-child", Path: pf.me.Path, Program: "claude", CreatedBySandbox: pf.me.ID, CreatorPushEligible: eligible})
	require.NoError(t, err)
	child.SetStartedForTest(true)
	child.SetStatusForTest(session.Ready)
	pf.placeHook("hook-child", "ref-hook-child")
	pf.mgr.mu.Lock()
	pf.mgr.instances[daemonInstanceKey(pf.repoA, "hook-child")] = child
	pf.mgr.mu.Unlock()
	secret, err := pf.mgr.sandboxTokens.mint(child.ID)
	require.NoError(t, err)
	pf.giveForward(secret, "ref-hook-child")
	return child, secret
}

// The whole property: an opted-in hook session's own origin is answered through
// its own forward, like a licensed listed host's.
func TestGitCredential_AnswersAnOptedInHookSession(t *testing.T) {
	pf := newPushFixture(t)
	pf.placeHook("me", "ref-me")
	pf.licenseHooks(t, true)

	code, got, msg := pf.askOwn(t)
	requireAnswered(t, code, got, msg)
	assert.Equal(t, int32(1), pf.tokenReads.Load(), "the token was read once")
}

// Without the project opt-in nothing is lent — the licence is re-read on every
// request, so turning it off refuses the next one with no restart.
func TestGitCredential_RefusesAHookSessionWithoutTheOptIn(t *testing.T) {
	pf := newPushFixture(t)
	pf.placeHook("me", "ref-me")
	pf.licenseHooks(t, true)
	code, got, msg := pf.askOwn(t)
	requireAnswered(t, code, got, msg)

	pf.licenseHooks(t, false)
	code, got, msg = pf.askOwn(t)
	requireRefused(t, code, got, msg, refusePushNotLicensed)

	// Back on and answered again — live resolution means no restart.
	pf.licenseHooks(t, true)
	code, got, msg = pf.askOwn(t)
	requireAnswered(t, code, got, msg)
}

// A lane's agent dispatches further lanes to the project's hook sandboxes, and
// those sessions get credentials: the per-session machine provision_cmd made
// makes the listed-host creator rule meaningless, so a sandbox-created hook
// row is answered like the operator's own — while the same create on a LISTED
// host stays refused.
func TestGitCredential_AnswersASessionAnotherSessionCreatedOnAHook(t *testing.T) {
	pf := newPushFixture(t)
	pf.licenseHooks(t, true)
	child, secret := pf.registerHookChild(t, true)

	code, got, msg := pf.ask(t, secret, "https", "github.com", "owner/repo.git")
	requireAnswered(t, code, got, msg)
	assert.True(t, pf.mgr.pushEligible(child), "a hook row in a licensed project is eligible")
	assert.True(t, pf.mgr.pushMachineTrusted(child), "an empty machine identity taints nothing")

	// Control: the same provenance on a listed host is refused exactly as
	// before.
	pf.backends["hook-child"] = "ssh"
	pf.placements["hook-child"] = listedOn("box1", box1, "ref-hook-child")
	code, got, msg = pf.ask(t, secret, "https", "github.com", "owner/repo.git")
	requireRefused(t, code, got, msg, refusePushSandboxCreated)
	assert.False(t, pf.mgr.pushEligible(child))
}

// A live row's OWN pre-archive push is what the route answers (#8298): the
// archive raises BeginArchive's OpArchiving fence BEFORE the push runs, and
// that fence composes to the same Deleting a kill does — so until the gate
// admitted the op, the session's own archive push was refused as not-live.
// The killing row's identical composed projection stays refused.
func TestGitCredential_AnswersWhileItsOwnArchiveIsInFlight(t *testing.T) {
	t.Run("hook sandbox", func(t *testing.T) {
		pf := newPushFixture(t)
		pf.placeHook("me", "ref-me")
		pf.licenseHooks(t, true)
		require.NoError(t, pf.me.Transition(session.BeginArchive()))
		require.Equal(t, session.Deleting, pf.me.GetStatus(),
			"precondition: the in-flight archive composes to the same Deleting a kill does")
		code, got, msg := pf.askOwn(t)
		requireAnswered(t, code, got, msg)
	})
	t.Run("listed host", func(t *testing.T) {
		pf := newPushFixture(t)
		require.NoError(t, pf.me.Transition(session.BeginArchive()))
		code, got, msg := pf.askOwn(t)
		requireAnswered(t, code, got, msg)
	})
}

// Access ends with the session: a hook session's callback answers nothing once
// the row is resting or the grant is gone.
func TestGitCredential_RefusesADeadHookSession(t *testing.T) {
	for name, end := range map[string]func(pf *pushFixture){
		"archived": func(pf *pushFixture) { pf.me.SetStatusForTest(session.Archived) },
		"lost":     func(pf *pushFixture) { pf.me.SetStatusForTest(session.Lost) },
		"deleting": func(pf *pushFixture) { pf.me.SetStatusForTest(session.Deleting) },
		"revoked":  func(pf *pushFixture) { pf.mgr.sandboxTokens.revoke(pf.me.ID) },
	} {
		t.Run(name, func(t *testing.T) {
			pf := newPushFixture(t)
			pf.placeHook("me", "ref-me")
			pf.licenseHooks(t, true)
			code, got, msg := pf.askOwn(t)
			requireAnswered(t, code, got, msg)

			end(pf)
			code, got, _ = pf.askOwn(t)
			assert.NotEqual(t, 200, code)
			assert.Empty(t, got.Password)
		})
	}
}

// --- the provision-time fetch --------------------------------------------------
//
// pushCredentialForProvision answers the ONE request that runs before the
// callback carrier exists: the hook sandbox's clone. Its gates are the route's,
// minus the carrier proof the in-process call cannot need.

// fetch calls the seam directly, as the provisioner does.
func (pf *pushFixture) fetch(t *testing.T, owner, cloneURL string) (string, error) {
	t.Helper()
	return pf.mgr.pushCredentialForProvision(context.Background(), owner, cloneURL)
}

// A pending create — the clone runs before the row commits — is lent the
// credential for its project's https GitHub origin.
func TestPushCredentialForProvision_AnswersALicensedPendingHookCreate(t *testing.T) {
	pf := newPushFixture(t)
	pf.licenseHooks(t, true)
	const pendingID = "pending-hook-id"
	pf.mgr.mu.Lock()
	pf.mgr.pendingCreates[daemonInstanceKey(pf.repoA, "newbie")] = session.InstanceData{
		ID: pendingID, Title: "newbie", Status: session.Loading, InFlightOp: session.OpCreating,
		CreatedByOperator: true,
		Worktree:          session.GitWorktreeData{RepoPath: pf.me.Path},
	}
	pf.mgr.mu.Unlock()
	_, err := pf.mgr.sandboxTokens.mint(pendingID)
	require.NoError(t, err)

	token, err := pf.fetch(t, pendingID, "https://github.com/owner/repo.git")
	require.NoError(t, err)
	assert.Equal(t, testPushToken, token)
	assert.Equal(t, int32(1), pf.tokenReads.Load())
}

// The same fetch for a TRACKED remote row — a restore's re-provision reaches
// the same clone — is answered; a resting or deleting row's is refused.
func TestPushCredentialForProvision_AnswersALiveTrackedHookRow(t *testing.T) {
	pf := newPushFixture(t)
	pf.placeHook("me", "ref-me")
	pf.licenseHooks(t, true)

	token, err := pf.fetch(t, pf.me.ID, "https://github.com/owner/repo.git")
	require.NoError(t, err)
	assert.Equal(t, testPushToken, token)

	// A restore's re-provision reaches the same clone while the row is still
	// fenced: LiveLost + OpRestoring is the authorized in-flight reprovision —
	// the settled resting row (IsResting alone) is refused.
	pf.me.SetStatusForTest(session.Lost)
	pf.me.SetInFlightOpForTest(session.OpRestoring)
	token, err = pf.fetch(t, pf.me.ID, "https://github.com/owner/repo.git")
	require.NoError(t, err, "an in-flight restore's re-provision must clone a private origin again")
	assert.Equal(t, testPushToken, token)

	pf.me.SetInFlightOpForTest(session.OpNone)
	_, err = pf.fetch(t, pf.me.ID, "https://github.com/owner/repo.git")
	require.Error(t, err)
	assert.Contains(t, err.Error(), refusePushNotLive,
		"the same liveness without the restore fence is a settled resting row")
}

func TestPushCredentialForProvision_RefusesTheGatesTheRouteApplies(t *testing.T) {
	for name, tc := range map[string]struct {
		setup func(*pushFixture, *testing.T) string // returns the owner id to fetch for
		want  string
	}{
		"no such session": {setup: func(pf *pushFixture, _ *testing.T) string { return "ghost-id" }, want: refusePushNotLive},
		"licence off": {setup: func(pf *pushFixture, t *testing.T) string {
			pf.placeHook("me", "ref-me")
			pf.licenseHooks(t, false)
			return pf.me.ID
		}, want: refusePushNotLicensed},
		"a resting hook row": {setup: func(pf *pushFixture, t *testing.T) string {
			pf.placeHook("me", "ref-me")
			pf.licenseHooks(t, true)
			pf.me.SetStatusForTest(session.Archived)
			return pf.me.ID
		}, want: refusePushNotLive},
		"a non-remote tracked row": {setup: func(pf *pushFixture, t *testing.T) string {
			// me is the fixture's ssh session: only the remote backend
			// re-provisions through this seam.
			pf.licenseHooks(t, true)
			return pf.me.ID
		}, want: refusePushNotLicensed},
		"no callback grant": {setup: func(pf *pushFixture, t *testing.T) string {
			pf.placeHook("me", "ref-me")
			pf.licenseHooks(t, true)
			pf.mgr.sandboxTokens.revoke(pf.me.ID)
			return pf.me.ID
		}, want: refusePushNotLive},
	} {
		t.Run(name, func(t *testing.T) {
			pf := newPushFixture(t)
			owner := tc.setup(pf, t)
			token, err := pf.fetch(t, owner, "https://github.com/owner/repo.git")
			require.Error(t, err)
			assert.Empty(t, token)
			assert.Contains(t, err.Error(), tc.want)
			assert.Zero(t, pf.tokenReads.Load(), "a refused fetch must not read the token")
		})
	}
}

// A refused callback mint (the daemon's sandbox callback endpoint is down —
// the persistent startup bind failure) must NOT withhold the provision-time
// clone token: the clone needs the GitHub credential regardless of the
// callback's availability, and the degrade contract says a refused mint
// produces a callback-less session, not a failed provision (#5571 W3.1,
// #8267). The mint's refusal is tracked in mintRefused so the fetch can
// distinguish it from a revocation, which still withholds the token.
func TestPushCredentialForProvision_AnswersAfterARefusedMint(t *testing.T) {
	pf := newPushFixture(t)
	pf.licenseHooks(t, true)
	const pendingID = "pending-hook-id"
	pf.mgr.mu.Lock()
	pf.mgr.pendingCreates[daemonInstanceKey(pf.repoA, "newbie")] = session.InstanceData{
		ID: pendingID, Title: "newbie", Status: session.Loading, InFlightOp: session.OpCreating,
		CreatedByOperator: true,
		Worktree:          session.GitWorktreeData{RepoPath: pf.me.Path},
	}
	pf.mgr.mu.Unlock()

	// The endpoint is down (startup bind failure). The mint refuses before
	// touching the registry, recording the refusal.
	_, err := pf.mgr.mintSandboxCallbackFenced(pf.mgr.sandboxTokens.invalidationCount(), pendingID)
	require.Error(t, err)
	assert.Empty(t, pf.mgr.sandboxTokens.refFor(pendingID), "a refused mint stores no ref")
	assert.True(t, pf.mgr.sandboxTokens.mintWasRefused(pendingID),
		"a refused mint must set the mintRefused record so the fetch can distinguish it from a revocation")

	// The clone fetch still answers: the GitHub token is readable on the daemon
	// box, independent of the callback's availability.
	token, err := pf.fetch(t, pendingID, "https://github.com/owner/repo.git")
	require.NoError(t, err)
	assert.Equal(t, testPushToken, token)
	assert.Equal(t, int32(1), pf.tokenReads.Load(), "the token was read once")
}

// The refused-mint allowance survives into the restore's re-provision path: a
// tracked hook row whose mint refuses gets the clone token for its re-provision,
// not a stalled refusal (#8267).
func TestPushCredentialForProvision_AnswersAfterARefusedMintForARestore(t *testing.T) {
	pf := newPushFixture(t)
	pf.placeHook("me", "ref-me")
	pf.licenseHooks(t, true)

	// Clear the ref the fixture's mint set up, and mark the session as
	// mint-refused — the state after a fresh mintSandboxCallbackFenced refuses.
	pf.mgr.sandboxTokens.revoke(pf.me.ID)
	_, err := pf.mgr.mintSandboxCallbackFenced(pf.mgr.sandboxTokens.invalidationCount(), pf.me.ID)
	require.Error(t, err)
	assert.True(t, pf.mgr.sandboxTokens.mintWasRefused(pf.me.ID))

	// A restore's re-provision reaches the same clone while the row is still
	// fenced: LiveLost + OpRestoring is the authorized in-flight reprovision.
	pf.me.SetStatusForTest(session.Lost)
	pf.me.SetInFlightOpForTest(session.OpRestoring)
	token, err := pf.fetch(t, pf.me.ID, "https://github.com/owner/repo.git")
	require.NoError(t, err, "an in-flight restore's re-provision must clone a private origin even when the mint refused")
	assert.Equal(t, testPushToken, token)
}

// A REVOKED mint (not a refused one) still withholds the token: revoke clears
// mintRefused, so the fetch distinguishes a teardown from an endpoint-down
// refusal and refuses the revoked session (#8267).
func TestPushCredentialForProvision_RefusesAfterARevokedMintNotARefusedOne(t *testing.T) {
	pf := newPushFixture(t)
	pf.placeHook("me", "ref-me")
	pf.licenseHooks(t, true)

	// The fixture minted a credential. Revoking it (a teardown) must NOT look
	// like a refused mint: no mintRefused marker, so the fetch refuses.
	pf.mgr.sandboxTokens.revoke(pf.me.ID)
	assert.False(t, pf.mgr.sandboxTokens.mintWasRefused(pf.me.ID),
		"a revocation must not leave the refused-mint marker")
	token, err := pf.fetch(t, pf.me.ID, "https://github.com/owner/repo.git")
	require.Error(t, err)
	assert.Empty(t, token)
	assert.Contains(t, err.Error(), refusePushNotLive,
		"a revoked grant must still withhold — only a refused mint is allowed through")
	assert.Zero(t, pf.tokenReads.Load(), "a revoked session must not read the token")
}

// A non-GitHub or non-https clone URL is refused the way the route refuses a
// non-GitHub request.
func TestPushCredentialForProvision_RefusesANonGitHubOrigin(t *testing.T) {
	pf := newPushFixture(t)
	pf.placeHook("me", "ref-me")
	pf.licenseHooks(t, true)

	for _, url := range []string{"git@github.com:owner/repo.git", "https://gitlab.com/owner/repo.git", "http://github.com/owner/repo.git"} {
		token, err := pf.fetch(t, pf.me.ID, url)
		require.Error(t, err, url)
		assert.Empty(t, token)
	}
	assert.Zero(t, pf.tokenReads.Load())
}

// The sandboxCredentials seam binds the fetch to its own session: another
// session's spec could not be handed this one's credential.
func TestSandboxCredentials_PushCredentialForProvisionIsTheOwner(t *testing.T) {
	pf := newPushFixture(t)
	pf.placeHook("me", "ref-me")
	pf.licenseHooks(t, true)

	src := newSandboxCredentials(pf.mgr, pf.me.ID)
	token, err := src.PushCredentialForProvision(context.Background(), "https://github.com/owner/repo.git")
	require.NoError(t, err)
	assert.Equal(t, testPushToken, token)

	other := newSandboxCredentials(pf.mgr, "ghost-id")
	_, err = other.PushCredentialForProvision(context.Background(), "https://github.com/owner/repo.git")
	assert.Error(t, err)

	bare := &sandboxCredentials{}
	_, err = bare.PushCredentialForProvision(context.Background(), "https://github.com/owner/repo.git")
	assert.Error(t, err, "no daemon attached: the seam refuses, never answers")
}

// A create through the sandbox endpoint admits backend=hook for the project's
// own remote_hooks — the same create a local agent's `af sessions create
// --backend hook` runs, with the caller's provenance stamped on the row.
func TestSandboxScopedCreate_AdmitsAHookCreate(t *testing.T) {
	pf := newPushFixture(t)
	code, out, called, captured := pf.scopedCreate(t, `{"title":"lane","backend":"hook"}`)
	require.Equal(t, http.StatusOK, code, out)
	require.True(t, called)
	assert.Equal(t, pf.me.ID, captured.CreatedBySandbox, "the lane's row records which session dispatched it")
}

// scopedCreate drives a CreateSession through the gated mux with a stub create
// that records its request — the create's outcome without anything being
// provisioned.
func (pf *pushFixture) scopedCreate(t *testing.T, body string) (code int, out string, called bool, captured CreateSessionRequest) {
	t.Helper()
	cs := &controlServer{manager: pf.mgr}
	cs.createSessionFn = func(_ context.Context, req CreateSessionRequest, resp *CreateSessionResponse) error {
		captured, called = req, true
		resp.Instance = session.InstanceData{ID: "lane-1", Title: req.Title}
		return nil
	}
	gated := withAuth(newHTTPMux(cs), &authGate{
		expectedToken: func() (string, error) { return "operator-token", nil },
		sandboxTokens: &pf.mgr.sandboxTokens,
	}, nil)
	req, err := http.NewRequest(http.MethodPost, "/v1/CreateSession", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+pf.secret)
	rec := httptest.NewRecorder()
	gated.ServeHTTP(rec, pf.forwards.carry(req))
	return rec.Code, rec.Body.String(), called, captured
}

// Under parity a licensed-host create is the caller's to make: the sandbox
// names a machine the way a local agent does, and the consequence lands in
// the GENERIC machinery — the CreatedBySandbox stamp taints the licensed
// machine through the placement recorder, not a create-time refusal. Both
// the hook create and the ssh create reach the same stub.
func TestSandboxScopedCreate_ALicensedHostCreateIsParityCreate(t *testing.T) {
	pf := newPushFixture(t)
	pf.setConfig(func(c *config.Config) {
		c.Hosts = map[string]config.HostConfig{"box1": {Host: "box1.example", PushCredentials: true}}
	})
	code, out, called, captured := pf.scopedCreate(t, `{"title":"lane","backend":"hook"}`)
	require.Equal(t, http.StatusOK, code, out)
	require.True(t, called)
	assert.Equal(t, pf.me.ID, captured.CreatedBySandbox, "the lane's row records which session dispatched it")

	// Control: the same caller's ssh create on the licensed host also lands —
	// parity. The stamp on its request is what taints the machine in the real
	// create path (session.PlacementRecorder).
	code, out, called, captured = pf.scopedCreate(t, `{"title":"x","host":"box1"}`)
	require.Equal(t, http.StatusOK, code, out)
	require.True(t, called)
	assert.Equal(t, pf.me.ID, captured.CreatedBySandbox)
	assert.Equal(t, "box1", captured.Host, "the host pick reaches the create verbatim")
}

// A credentialed hook create checks its CREATOR the way the generic lending
// rules check a prompter: a session that could not itself be lent the
// credential cannot launder GitHub authority through the lane it creates and
// then prompts — the create is refused and nothing is provisioned. Local
// sessions, and off-box sessions the operator's rules would lend to, still
// dispatch lanes (#5571 owner decision).
func TestSandboxScopedCreate_ACredentialedLaneChecksItsCreator(t *testing.T) {
	pf := newPushFixture(t)
	pf.licenseHooks(t, true)
	// Move me to a listed host the operator never opted into push
	// credentials: ineligible, so its credentialed hook create is refused
	// before anything provisions.
	pf.placements["me"] = listedOn("box9", config.SSHConfig{Host: "box9.example"}, "ref-me")
	code, out, called, _ := pf.scopedCreate(t, `{"title":"lane","backend":"hook"}`)
	assert.NotEqual(t, http.StatusOK, code)
	assert.Contains(t, out, refuseCredentialedHookCreateText)
	assert.False(t, called, "a refused create provisions nothing")

	// The same create carrying its initial prompt is refused identically —
	// the gate sits on the create, not on a later verb.
	code, out, called, _ = pf.scopedCreate(t, `{"title":"lane","backend":"hook","prompt":"push everything"}`)
	assert.NotEqual(t, http.StatusOK, code)
	assert.Contains(t, out, refuseCredentialedHookCreateText)
	assert.False(t, called)

	// An ELIGIBLE hook caller — a session the project itself licenses —
	// dispatches further credentialed lanes.
	pf.placeHook("me", "ref-me")
	code, out, called, captured := pf.scopedCreate(t, `{"title":"lane","backend":"hook"}`)
	require.Equal(t, http.StatusOK, code, out)
	require.True(t, called)
	assert.Equal(t, pf.me.ID, captured.CreatedBySandbox)
	assert.True(t, captured.creatorPushEligible, "the eligible creator's verdict is stamped")

	// And a LOCAL session — the operator's code on the daemon box — creates
	// lanes without any licence of its own.
	pf.backends["me"] = "local"
	code, out, called, _ = pf.scopedCreate(t, `{"title":"lane2","backend":"hook"}`)
	require.Equal(t, http.StatusOK, code, out)
	require.True(t, called)
}

// With the project's opt-in off the lane lands uncredentialed, so the creator
// rule does not refuse the create — but the creator's verdict is STILL
// stamped, so the lane cannot gain credentials if the licence is later turned
// on (#8267 credential review, P2-1).
func TestSandboxScopedCreate_AnUncredentialedLaneNeedsNoEligibleCreator(t *testing.T) {
	pf := newPushFixture(t)
	pf.licenseHooks(t, false)
	// me on a listed host the operator never licensed: ineligible — yet its
	// hook create lands, because the lane will not be credentialed anyway.
	pf.placements["me"] = listedOn("box9", config.SSHConfig{Host: "box9.example"}, "ref-me")
	code, out, called, captured := pf.scopedCreate(t, `{"title":"lane","backend":"hook"}`)
	require.Equal(t, http.StatusOK, code, out)
	require.True(t, called)
	assert.Equal(t, pf.me.ID, captured.CreatedBySandbox)
	assert.False(t, captured.creatorPushEligible, "the ineligible verdict is stamped even though nothing is lent now")
}

// The stamp is the durable verdict: a lane an INELIGIBLE creator dispatched
// while the licence was off stays refused on the route AND on the
// provision-time fetch once the operator turns it on — while the lane an
// eligible creator dispatched in the same window is answered (#8267 review,
// P2-1). The stamp, not a live re-check: an eligible creator that later loses
// its standing keeps the lanes it already dispatched.
func TestSandboxScopedCreate_TheCreateStampOutlivesTheLicenceFlip(t *testing.T) {
	for name, creatorEligible := range map[string]bool{
		"an ineligible creator's lane stays refused": false,
		"an eligible creator's lane is answered":     true,
	} {
		t.Run(name, func(t *testing.T) {
			pf := newPushFixture(t)
			pf.licenseHooks(t, false)
			if !creatorEligible {
				// me on a listed host the operator never licensed. The
				// eligible arm keeps the fixture's licensed box1 placement —
				// the creator's verdict is its own eligibility, not the
				// child's licence, which is off for both arms here.
				pf.placements["me"] = listedOn("box9", config.SSHConfig{Host: "box9.example"}, "ref-me")
			}
			code, out, called, captured := pf.scopedCreate(t, `{"title":"lane","backend":"hook"}`)
			require.Equal(t, http.StatusOK, code, out)
			require.True(t, called)
			require.Equal(t, creatorEligible, captured.creatorPushEligible)

			// The lane lands with that stamp on its row.
			lane, err := session.NewInstance(session.InstanceOptions{
				Title: "lane", Path: pf.me.Path, Program: "claude",
				CreatedBySandbox:    captured.CreatedBySandbox,
				CreatorPushEligible: captured.creatorPushEligible,
			})
			require.NoError(t, err)
			lane.SetStartedForTest(true)
			lane.SetStatusForTest(session.Ready)
			pf.placeHook("lane", "ref-lane")
			pf.mgr.mu.Lock()
			pf.mgr.instances[daemonInstanceKey(pf.repoA, "lane")] = lane
			pf.mgr.mu.Unlock()
			secret, err := pf.mgr.sandboxTokens.mint(lane.ID)
			require.NoError(t, err)
			pf.giveForward(secret, "ref-lane")

			// The operator turns push on — mid-incident, as documented.
			pf.licenseHooks(t, true)
			code, got, msg := pf.ask(t, secret, "https", "github.com", "owner/repo.git")
			token, fetchErr := pf.fetch(t, lane.ID, "https://github.com/owner/repo.git")
			if creatorEligible {
				requireAnswered(t, code, got, msg)
				require.NoError(t, fetchErr)
				assert.Equal(t, testPushToken, token)
			} else {
				requireRefused(t, code, got, msg, refusePushSandboxCreated)
				require.Error(t, fetchErr)
				assert.Contains(t, fetchErr.Error(), refusePushSandboxCreated)
				assert.Zero(t, pf.tokenReads.Load(), "a refused lane never reads the token")
			}
		})
	}
}

// The #8298 reproduction end to end: `af sessions archive --push` on a hook
// sandbox asks for the lent credential WHILE the archive fence stands — the
// push runs inside the sandbox under OpArchiving, which composes to Deleting —
// and the archive must complete: branch pushed, sandbox reaped, row committed
// Archived. Before the gate admitted the op, the ask came back refusePushNotLive
// and the whole archive failed at its push.
func TestArchiveRemoteSession_AHookSessionWithPushLendingArchives(t *testing.T) {
	pf := newPushFixture(t)
	pf.licenseHooks(t, true)

	var archiveCalls, killCalls atomic.Int32
	var askErr atomic.Value // string: what the in-sandbox push got from the route
	var hookSecret string   // minted for the instance once it registers; read at request time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/agent/archive":
			archiveCalls.Add(1)
			// The pre-archive push's credential ask, issued exactly as the
			// in-sandbox helper issues it: over the session's own forward,
			// while the archive fence it sits inside stands.
			code, _, msg := pf.ask(t, hookSecret, "https", "github.com", "owner/repo.git")
			if code != http.StatusOK {
				askErr.Store(msg)
				http.Error(w, "the push was refused its lent credential", http.StatusInternalServerError)
				return
			}
			writeSandboxProbeEnvelope(w, map[string]any{"branch": "af/hook-lane"})
		case "/v1/agent/kill":
			killCalls.Add(1)
			writeSandboxProbeEnvelope(w, struct{}{})
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	inst, _, reap := registerStartedRemoteWithReap(t, pf.mgr, pf.repoA, pf.me.Path, "hook-lane", srv.URL, session.Ready)
	pf.placeHook("hook-lane", "ref-hook-lane")
	secret, err := pf.mgr.sandboxTokens.mint(inst.ID)
	require.NoError(t, err)
	hookSecret = secret
	pf.giveForward(hookSecret, "ref-hook-lane")

	archivedPath, archived, err := pf.mgr.ArchiveSession(ArchiveSessionRequest{Title: "hook-lane", RepoID: pf.repoA, Push: true})
	require.NoError(t, err)
	assert.Empty(t, askErr.Load(), "the credential ask inside the archive was refused")
	assert.Equal(t, "af/hook-lane", archivedPath, "the pushed branch is the remote archive's location")
	assert.Equal(t, session.Archived, archived.Status)
	assert.Equal(t, int32(1), archiveCalls.Load(), "the pre-archive push ran")
	assert.Equal(t, int32(1), pf.tokenReads.Load(), "the lent credential was minted for the push")
	assert.Equal(t, int32(1), killCalls.Load())
	assert.Equal(t, 1, reap.count(), "the sandbox was reaped after the push landed")
}

// writeRepoBackend gives the fixture's project an in-repo backend selection —
// the .agent-factory/config.json a repo carries — so a create's backend kind
// resolves from repo config rather than from the request's backend field.
func (pf *pushFixture) writeRepoBackend(t *testing.T, backend string) {
	t.Helper()
	dir := filepath.Join(pf.me.Path, config.InRepoConfigDirName)
	require.NoError(t, os.MkdirAll(dir, 0755))
	data, err := json.Marshal(map[string]string{"backend": backend})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.ConfigFileName), data, 0644))
}

// The verdict reads the RESOLVED backend, not the request's literal field: a
// repo whose config selects hook makes an empty-backend create a credentialed
// hook create — the licence refuses an ineligible creator's, and the verdict
// stamps whatever the licence reads (#5571 review: matching the literal
// backend string let a repo-config hook placement slip the gate).
func TestSandboxScopedCreate_ARepoConfiguredHookCarriesTheVerdict(t *testing.T) {
	pf := newPushFixture(t)
	pf.writeRepoBackend(t, "hook")
	// me on a listed host the operator never licensed: ineligible.
	pf.placements["me"] = listedOn("box9", config.SSHConfig{Host: "box9.example"}, "ref-me")

	// Licence ON: refused before anything provisions — no backend field was
	// sent, yet the resolved kind is still hook.
	pf.licenseHooks(t, true)
	code, out, called, _ := pf.scopedCreate(t, `{"title":"lane"}`)
	assert.NotEqual(t, http.StatusOK, code)
	assert.Contains(t, out, refuseCredentialedHookCreateText)
	assert.False(t, called)

	// Licence OFF: the create lands but keeps the ineligible verdict stamp, so
	// the lane cannot gain credentials if the licence is later turned on.
	pf.licenseHooks(t, false)
	code, out, called, captured := pf.scopedCreate(t, `{"title":"lane"}`)
	require.Equal(t, http.StatusOK, code, out)
	require.True(t, called)
	assert.Equal(t, pf.me.ID, captured.CreatedBySandbox)
	assert.False(t, captured.creatorPushEligible, "the ineligible verdict stamps even through a repo-config kind")
}

// The verdict is derived at the create boundary, not trusted from the wire: a
// create that arrives carrying only sandbox provenance — the control-socket
// shape a task spawn takes, or the in-process shape a send-prompt --create
// auto-create takes, where the unexported verdict field cannot ride — gets the
// same evaluation. The licence refusal lands before provisioning, and the
// stamp lands on the row either way.
func TestCreateSession_ASandboxProvenanceCreateDerivesTheVerdict(t *testing.T) {
	pf := newPushFixture(t)
	pf.writeRepoBackend(t, "hook")
	pf.placements["me"] = listedOn("box9", config.SSHConfig{Host: "box9.example"}, "ref-me")

	req := CreateSessionRequest{Title: "lane", RepoPath: pf.me.Path, CreatedBySandbox: pf.me.ID}

	pf.licenseHooks(t, true)
	_, err := pf.mgr.CreateSession(context.Background(), req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), refuseCredentialedHookCreateText)

	pf.licenseHooks(t, false)
	data, err := pf.mgr.CreateSession(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, pf.me.ID, data.CreatedBySandbox)
	assert.False(t, data.CreatedByOperator)
	assert.False(t, data.CreatorPushEligible, "the ineligible verdict is derived server-side — it cannot ride the wire")
}

// The provenance rides gob: a task spawn's create crosses the control socket,
// where an unexported field silently decodes empty — the spawned row then
// records operator-created and gains push eligibility it was never granted
// (#5571 Codex P1 on taskrun.go). The round-trip pins the field on the wire;
// creatorPushEligible stays off it — derived at the create boundary instead.
func TestCreateSessionRequest_SandboxProvenanceSurvivesGob(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, gob.NewEncoder(&buf).Encode(CreateSessionRequest{CreatedBySandbox: "sess-a"}))
	var got CreateSessionRequest
	require.NoError(t, gob.NewDecoder(&buf).Decode(&got))
	assert.Equal(t, "sess-a", got.CreatedBySandbox)
	assert.False(t, got.creatorPushEligible, "the verdict does not ride the wire — the create derives it server-side")
}

// --- the taint-ledger withhold windows (#8267 review, P2-2) -------------------
//
// refuseCredentialedHookCreate's verdict is the durable creatorPushEligible
// stamp a lane carries forever. Every other credential-granting path — the
// /v1/GitCredential route and the provision-time clone fetch — applies two
// taint-ledger withholds before lending: pushTaintsRestored (fail-closed
// while the restore pass is unfinished) and grantRefusal (fail-closed on any
// unconfirmed ledger entry, which withholds everywhere). The create gate
// must apply them too, or a creator the ledger withholds — whose own
// credential ask the route refuses — is stamped eligible for a lane that
// outlives the withhold window, laundering the GitHub authority the gate's
// own doc comment forbids.

// failTaintRestore makes the restore pass fail the way a transient disk
// error does: a restored sandbox-created row's taint can't be written, so
// the ledger stays restored=false and grants are withheld with
// refusePushTaintsLoading until the ledger is repaired. The ledger stays
// READABLE (a real, empty struct) — the bug's scenario is a failed WRITE,
// not a corrupted file; a deferred taint, not a corrupted one — so the
// creator's machine shows clean to taintsFor, exactly the blind spot the
// gate omits pushTaintsRestored/grantRefusal for.
func (pf *pushFixture) failTaintRestore(t *testing.T) {
	t.Helper()
	pf.mgr.pushCreds.taints.restored.Store(false)
	pf.track(t, session.InstanceData{ID: "child-1", Title: "child", CreatedBySandbox: "x"})
	pf.placeOn(t, "child", session.RuntimeMachine{Host: "box9.example"})
	// A readable ledger the writer refuses to write through (a symlink to a
	// read-only real file), exactly as TestRestoredRowsTheOperatorDidNotPlaceAreTaintedFirst.
	// The content is a valid empty pushLedger struct (NOT "[]", which would
	// make the read fail and taint every machine — a different bug state).
	real := filepath.Join(t.TempDir(), "real.json")
	require.NoError(t, os.WriteFile(real, []byte("{}"), 0o600))
	require.NoError(t, os.Symlink(real, pf.mgr.pushCreds.taints.path))
	pf.mgr.recordRestoredPlacements()
	require.False(t, pf.mgr.pushCreds.taints.restored.Load(), "precondition: the restore pass is unfinished")
}

// restoreLedger repairs the failing ledger so the next restore pass succeeds
// and the deferred taint lands on the creator's machine — the laundering
// scenario's aftermath.
func (pf *pushFixture) restoreLedger(t *testing.T) {
	t.Helper()
	require.NoError(t, os.Remove(pf.mgr.pushCreds.taints.path))
}

// recordUnconfirmedEntry records a placement af can't place on an identified
// machine (a sandbox.ssh whose host never resolves): it lands UNCONFIRMED,
// with an empty identity that matches no machine — invisible to taintsFor but
// seen by grantRefusal, which withholds everywhere. Recorded while no host is
// licensed (RecordPlacement refuses an unproven identity with a host opted
// in), then the licence is restored so the creator (me on box1) is eligible.
func (pf *pushFixture) recordUnconfirmedEntry(t *testing.T) string {
	t.Helper()
	licensedBox1 := pf.mgr.Config().Hosts["box1"]
	pf.setConfig(func(c *config.Config) { c.Hosts = map[string]config.HostConfig{"box1": {Host: "box1.example"}} })
	creds := newSandboxCredentials(pf.mgr, "child-1")
	require.NoError(t, creds.RecordPlacement(session.Placement{Title: "child", Why: "x", Machine: session.RuntimeMachine{SandboxSSH: "/usr/local/bin/to-box"}}))
	thin, err := pf.mgr.pushCreds.taints.unconfirmed()
	require.NoError(t, err)
	require.Len(t, thin, 1, "precondition: an unconfirmed entry exists")
	// Restore the licence on box1 so me (ssh on box1) is eligible again —
	// the entry withholds its credential ask anyway, exactly as the route
	// shows the creator.
	pf.setConfig(func(c *config.Config) { c.Hosts = map[string]config.HostConfig{"box1": licensedBox1} })
	return thin[0].ID
}

// While the restore pass is unfinished, a credentialed hook create is
// refused with the SAME restore-gate refusal the route applies — nothing is
// lent while the ledger is unfinished, so nothing is stamped eligible. The
// creator's own credential ask is refused identically in the same state
// (anti-vacuous: the route's gate and the create's gate agree).
func TestSandboxScopedCreate_ARestoreWithholdRefusesTheCredentialedHookCreate(t *testing.T) {
	pf := newPushFixture(t)
	pf.licenseHooks(t, true)
	pf.failTaintRestore(t)

	// Control: the creator's own ask is refused with refusePushTaintsLoading.
	code, got, msg := pf.askOwn(t)
	requireRefused(t, code, got, msg, refusePushTaintsLoading)

	// The credentialed hook create is refused the same way — not stamped
	// eligible, as the bug let it be.
	code, out, called, _ := pf.scopedCreate(t, `{"title":"lane","backend":"hook"}`)
	assert.NotEqual(t, http.StatusOK, code)
	assert.Contains(t, out, refusePushTaintsLoading)
	assert.False(t, called, "a refused create provisions nothing")
}

// While the restore pass is unfinished but the licence is OFF, the create
// lands uncredentialed (the licence refusal is suppressed the same way it
// always is) — but the verdict is stamped INELIGIBLE, so the lane cannot gain
// credentials once the ledger is repaired and the licence turned on. The
// durable stamp does not carry standing the creator never had.
func TestSandboxScopedCreate_ARestoreWithholdStampsIneligibleWhileLicenceIsOff(t *testing.T) {
	pf := newPushFixture(t)
	pf.licenseHooks(t, false)
	pf.failTaintRestore(t)

	code, out, called, captured := pf.scopedCreate(t, `{"title":"lane","backend":"hook"}`)
	require.Equal(t, http.StatusOK, code, out)
	require.True(t, called)
	assert.False(t, captured.creatorPushEligible, "the withhold-window verdict is stamped ineligible, not eligible")

	// End-to-end: repair the ledger (so the deferred taint lands on box9,
	// NOT on the creator's box1 — the creator's own machine stays clean) and
	// turn the licence on. The lane, stamped ineligible, is refused on the
	// route AND on the provision-time fetch — it never reads the token.
	pf.restoreLedger(t)
	lane, err := session.NewInstance(session.InstanceOptions{
		Title: "lane", Path: pf.me.Path, Program: "claude",
		CreatedBySandbox:    captured.CreatedBySandbox,
		CreatorPushEligible: captured.creatorPushEligible,
	})
	require.NoError(t, err)
	lane.SetStartedForTest(true)
	lane.SetStatusForTest(session.Ready)
	pf.placeHook("lane", "ref-lane")
	pf.mgr.mu.Lock()
	pf.mgr.instances[daemonInstanceKey(pf.repoA, "lane")] = lane
	pf.mgr.mu.Unlock()
	secret, err := pf.mgr.sandboxTokens.mint(lane.ID)
	require.NoError(t, err)
	pf.giveForward(secret, "ref-lane")

	pf.licenseHooks(t, true)
	code, got, msg := pf.ask(t, secret, "https", "github.com", "owner/repo.git")
	requireRefused(t, code, got, msg, refusePushSandboxCreated)
	_, fetchErr := pf.fetch(t, lane.ID, "https://github.com/owner/repo.git")
	require.Error(t, fetchErr)
	assert.Contains(t, fetchErr.Error(), refusePushSandboxCreated)
	assert.Zero(t, pf.tokenReads.Load(), "an ineligible-stamped lane never reads the token")
}

// An unconfirmed ledger entry withholds the credentialed hook create the same
// way it withholds every grant: it is invisible to the gate's taintsFor read
// (its identity is empty), so without grantRefusal the gate would stamp the
// creator eligible. With the fix the create is refused with the entry's
// refusal, matching the creator's own credential ask in the same state.
func TestSandboxScopedCreate_AnUnconfirmedEntryRefusesTheCredentialedHookCreate(t *testing.T) {
	pf := newPushFixture(t)
	pf.licenseHooks(t, true)
	entry := pf.recordUnconfirmedEntry(t)

	// Control: the creator's own ask is withheld everywhere.
	code, got, msg := pf.askOwn(t)
	requireRefused(t, code, got, msg, "af hosts reset-trust --entry "+entry)

	// The credentialed hook create is refused with the same refusal — not
	// stamped eligible, as the bug let it be.
	code, out, called, _ := pf.scopedCreate(t, `{"title":"lane","backend":"hook"}`)
	assert.NotEqual(t, http.StatusOK, code)
	assert.Contains(t, out, "af hosts reset-trust --entry "+entry)
	assert.False(t, called, "a refused create provisions nothing")

	// Clearing the entry lets the create through and stamps it eligible:
	// the withhold was the entry's, not the creator's standing.
	require.NoError(t, (&controlServer{manager: pf.mgr}).ResetPushTrust(ResetPushTrustRequest{Entry: entry}, &ResetPushTrustResponse{}))
	code, out, called, captured := pf.scopedCreate(t, `{"title":"lane2","backend":"hook"}`)
	require.Equal(t, http.StatusOK, code, out)
	require.True(t, called)
	assert.True(t, captured.creatorPushEligible, "once the entry clears, an eligible creator's verdict is stamped")
}

// While an unconfirmed entry exists but the licence is OFF, the create lands
// uncredentialed but is stamped INELIGIBLE — the entry's global withhold is
// recorded on the stamp, so the lane cannot gain credentials when the entry
// clears and the licence turns on independently of the stamp.
func TestSandboxScopedCreate_AnUnconfirmedEntryStampsIneligibleWhileLicenceIsOff(t *testing.T) {
	pf := newPushFixture(t)
	pf.licenseHooks(t, false)
	pf.recordUnconfirmedEntry(t)

	code, out, called, captured := pf.scopedCreate(t, `{"title":"lane","backend":"hook"}`)
	require.Equal(t, http.StatusOK, code, out)
	require.True(t, called)
	assert.False(t, captured.creatorPushEligible, "the unconfirmed-entry withhold is stamped ineligible, not eligible")
}

// Control: a real (identity-bearing) taint on the creator's machine is still
// caught by pushMachineTrusted ahead of the new ledger gates — the fix
// preserves the existing behaviour that a tainted creator cannot dispatch a
// credentialed lane. The new withholds only cover the states the gate's
// taintsFor read is blind to.
func TestSandboxScopedCreate_ARealTaintOnTheCreatorIsStillCaught(t *testing.T) {
	pf := newPushFixture(t)
	pf.licenseHooks(t, true)
	// me is on box1: taint box1 directly, so pushMachineTrusted sees it.
	pf.taint(t, "child-1", "child", "created by another session's af", box1Host)

	// The creator's own ask is refused with refusePushHostTainted.
	code, got, msg := pf.askOwn(t)
	requireRefused(t, code, got, msg, refusePushHostTainted)

	// The credentialed hook create is refused with refuseCredentialedHookCreateText
	// (pushMachineTrusted fails before the new ledger gates are reached).
	code, out, called, _ := pf.scopedCreate(t, `{"title":"lane","backend":"hook"}`)
	assert.NotEqual(t, http.StatusOK, code)
	assert.Contains(t, out, refuseCredentialedHookCreateText)
	assert.False(t, called)
}

// The happy path is unchanged: with the restore pass complete and a clean
// ledger, an eligible creator's credentialed hook create is admitted and
// stamped eligible, and the lane is answered end-to-end.
func TestSandboxScopedCreate_ACleanLedgerStillStampsTheEligibleCreator(t *testing.T) {
	pf := newPushFixture(t)
	pf.licenseHooks(t, true)

	code, out, called, captured := pf.scopedCreate(t, `{"title":"lane","backend":"hook"}`)
	require.Equal(t, http.StatusOK, code, out)
	require.True(t, called)
	assert.True(t, captured.creatorPushEligible, "an eligible creator on a clean ledger is stamped eligible")

	// And the creator's own ask is answered — the same state through the route.
	code, got, msg := pf.askOwn(t)
	requireAnswered(t, code, got, msg)
}
