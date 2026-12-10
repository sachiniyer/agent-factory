package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// The hook lane's creator rule (#5571): when a sandbox-credentialed create on
// the hook backend would land an account-bearing session — an account resolved
// AND the project lending its provision_cmd hook sandboxes the account — the
// creator must itself be a session the operator's rules would lend the account
// to. These tests pin the shape rule, the caller-side eligibility, and that the
// create path asks the question at the point the resolved account exists.

// checkSandboxCreate admits the hook backend as a placement: the hook names no
// listed host and accepts the ordinary per-shape refusals unchanged.
func TestCheckSandboxCreateAdmitsHookCreates(t *testing.T) {
	assert.NoError(t, checkSandboxCreate(CreateSessionRequest{Backend: "hook"}),
		"a bare hook create is the admitted shape")

	assert.ErrorContains(t, checkSandboxCreate(CreateSessionRequest{Backend: "hook", Host: "box1"}),
		"a hook session names no listed host",
		"--host cannot ride with a hook create: provision_cmd decides where it runs")
	assert.ErrorContains(t, checkSandboxCreate(CreateSessionRequest{Backend: "hook", InPlace: true}),
		"--here attaches the daemon host's own working tree")
	assert.ErrorContains(t, checkSandboxCreate(CreateSessionRequest{Backend: "hook", Account: "work"}),
		"a sandbox cannot select an account")

	// The listed-host arm is unchanged: still required off the hook backend.
	assert.ErrorContains(t, checkSandboxCreate(CreateSessionRequest{Backend: "ssh"}),
		"a sandbox creates sessions on a listed host only")
	assert.ErrorContains(t, checkSandboxCreate(CreateSessionRequest{Host: "box1", Backend: "docker"}),
		"the ssh runtime")
}

// accountHoldable is the live-licence answer for the caller's OWN placement:
// the check reads the session package's single licence predicate, and a licence
// that cannot be determined is a determined no (fail closed, #7078).
func TestAccountHoldableIsTheLiveLicenceForTheCallersPlacement(t *testing.T) {
	f := newScopeFixture(t)
	f.backends["me"] = "ssh"

	prev, prevPlacement := accountCarriedForPlacement, accountPlacementSendLicence
	t.Cleanup(func() { accountCarriedForPlacement, accountPlacementSendLicence = prev, prevPlacement })
	var gotType, gotRoot, gotPick string
	accountCarriedForPlacement = func(ty, root, pick string) (bool, error) {
		gotType, gotRoot, gotPick = ty, root, pick
		return true, nil
	}
	accountPlacementSendLicence = func(*session.Instance) error { return nil }
	assert.True(t, f.mgr.accountHoldable(f.me))
	assert.Equal(t, "ssh", gotType, "the caller's own persisted backend type")
	assert.Equal(t, f.me.Path, gotRoot, "its own project")
	assert.Equal(t, f.me.Host, gotPick, "and its own recorded host pick")

	// The recorded-destination half: the alias may still resolve while the
	// caller's workspace sits on the machine the entry was repointed AWAY from
	// — the send licence's own live compare decides, not the name's existence.
	accountPlacementSendLicence = func(*session.Instance) error { return assert.AnError }
	assert.False(t, f.mgr.accountHoldable(f.me),
		"a repointed host entry leaves the caller's workspace unlicensed — not holdable")
	accountPlacementSendLicence = func(*session.Instance) error { return nil }

	accountCarriedForPlacement = func(string, string, string) (bool, error) { return false, assert.AnError }
	assert.False(t, f.mgr.accountHoldable(f.me),
		"an undeterminable licence is not holdable — the rule exists to refuse, so it fails closed")
	assert.False(t, f.mgr.accountHoldable(nil), "a gone caller holds nothing")
}

// refuseAgentCredentialedHookCreate: a local caller is the operator's own code
// (nothing is lent that the box does not already hold); an off-box caller must
// itself be able to carry an account; a gone caller is refused.
func TestRefuseAgentCredentialedHookCreateChecksTheCreator(t *testing.T) {
	f := newScopeFixture(t)

	prev, prevPlacement := accountCarriedForPlacement, accountPlacementSendLicence
	t.Cleanup(func() { accountCarriedForPlacement, accountPlacementSendLicence = prev, prevPlacement })

	// The operator's own box carries no licence question at all.
	f.backends["local-one"] = "local"
	assert.NoError(t, f.mgr.refuseAgentCredentialedHookCreate(f.local.ID),
		"a local session is the operator's code — nothing is lent that the box does not already hold")

	// An off-box caller that could carry the account may dispatch the lane —
	// both an ssh caller on a listed host and a hook caller in an opted-in
	// project answer through the same predicate.
	accountCarriedForPlacement = func(string, string, string) (bool, error) { return true, nil }
	accountPlacementSendLicence = func(*session.Instance) error { return nil }
	assert.NoError(t, f.mgr.refuseAgentCredentialedHookCreate(f.me.ID), "ssh caller, holdable")
	assert.NoError(t, f.mgr.refuseAgentCredentialedHookCreate(f.peer.ID), "remote caller, holdable")

	// ...but an ssh caller whose entry was repointed away from its workspace —
	// alias still resolves, destination no longer licensed — is refused, the
	// same answer its own sends would get.
	accountPlacementSendLicence = func(*session.Instance) error { return assert.AnError }
	err := f.mgr.refuseAgentCredentialedHookCreate(f.me.ID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), refuseAgentCredentialedHookCreateText)
	accountPlacementSendLicence = func(*session.Instance) error { return nil }

	// An off-box caller that could NOT carry the account cannot launder one
	// through a child it then prompts.
	accountCarriedForPlacement = func(string, string, string) (bool, error) { return false, nil }
	err = f.mgr.refuseAgentCredentialedHookCreate(f.me.ID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), refuseAgentCredentialedHookCreateText)
	assert.True(t, sandboxRefusalMessage(err.Error()),
		"a typed refusal — the response boundary withholds the rest")

	// A caller that is gone holds nothing.
	err = f.mgr.refuseAgentCredentialedHookCreate("no-such-session")
	require.Error(t, err)
	assert.Contains(t, err.Error(), refuseAgentCredentialedHookCreateText)
}

// The gate's place in the create path: after applyDefaultAccount — where the
// account this create would carry is known — and only for a create a sandbox
// credential dispatched. These exercise the real createSession; the create dies
// at a later boundary in every case, so the assertion is WHICH refusal it meets.
func TestCreateSessionAppliesTheHookCreatorGateAfterTheAccountResolves(t *testing.T) {
	f := newScopeFixture(t)

	prevLicence, prevCarried, prevPlacement := hookAgentLicenceForRoot, accountCarriedForPlacement, accountPlacementSendLicence
	t.Cleanup(func() {
		hookAgentLicenceForRoot, accountCarriedForPlacement, accountPlacementSendLicence = prevLicence, prevCarried, prevPlacement
	})
	hookAgentLicenceForRoot = func(string) bool { return true }
	accountPlacementSendLicence = func(*session.Instance) error { return nil }

	req := func() CreateSessionRequest {
		return CreateSessionRequest{Title: "lane", RepoPath: f.me.Path, Program: "claude",
			Backend: "hook", Account: "work", createdBySandbox: f.me.ID}
	}

	// An ineligible caller — its own placement could not carry an account — is
	// refused at the gate, before a worktree or a machine is committed.
	accountCarriedForPlacement = func(string, string, string) (bool, error) { return false, nil }
	_, err := f.mgr.createSession(context.Background(), req())
	require.Error(t, err)
	assert.Contains(t, err.Error(), refuseAgentCredentialedHookCreateText)

	// An eligible caller passes the gate — the create proceeds and fails at a
	// LATER boundary (there is no provision_cmd machine to reach), not here.
	accountCarriedForPlacement = func(string, string, string) (bool, error) { return true, nil }
	_, err = f.mgr.createSession(context.Background(), req())
	if err != nil {
		assert.NotContains(t, err.Error(), refuseAgentCredentialedHookCreateText,
			"an eligible creator is past the gate: %v", err)
	}

	// A project that does NOT lend its hook sandboxes the account asks the
	// caller nothing — the same create fails elsewhere, never at this gate.
	hookAgentLicenceForRoot = func(string) bool { return false }
	accountCarriedForPlacement = func(string, string, string) (bool, error) { return false, nil }
	_, err = f.mgr.createSession(context.Background(), req())
	if err != nil {
		assert.NotContains(t, err.Error(), refuseAgentCredentialedHookCreateText,
			"an unlicensed project's create never reaches the creator gate: %v", err)
	}

	// And a create WITHOUT an account is not credentialed at all — no gate.
	hookAgentLicenceForRoot = func(string) bool { return true }
	noAccount := req()
	noAccount.Account = ""
	_, err = f.mgr.createSession(context.Background(), noAccount)
	if err != nil {
		assert.NotContains(t, err.Error(), refuseAgentCredentialedHookCreateText,
			"an accountless hook create is not credentialed: %v", err)
	}
}

// The scope boundary's own half: a sandbox-credentialed hook create is admitted
// by checkSandboxCreate and stamps the credential as its creator — the field
// the gate inside createSession reads.
func TestScopedHookCreateStampsTheCreatorForTheGate(t *testing.T) {
	f := newScopeFixture(t)
	var captured CreateSessionRequest
	cs := &controlServer{manager: f.mgr}
	cs.createSessionFn = func(_ context.Context, req CreateSessionRequest, resp *CreateSessionResponse) error {
		captured = req
		resp.Instance = session.InstanceData{ID: "created-1", Title: req.Title}
		return nil
	}
	// A hook create: no host, no account — the licence lives on the project's
	// config, which the scoped request's own path resolves.
	body := `{"title":"hook-lane","backend":"hook"}`
	req, err := http.NewRequest(http.MethodPost, "/v1/CreateSession", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+f.secret)
	rec := httptest.NewRecorder()
	csGate := withAuth(newHTTPMux(cs), &authGate{
		expectedToken: func() (string, error) { return "operator-token", nil },
		sandboxTokens: &f.mgr.sandboxTokens,
	}, nil)
	csGate.ServeHTTP(rec, f.forwards.carry(req))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, f.me.ID, captured.createdBySandbox,
		"the row records which sandbox credential created it — the field the creator gate reads")
	assert.Equal(t, "hook", captured.Backend)
}
