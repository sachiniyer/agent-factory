package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/agentaccount"
	"github.com/sachiniyer/agent-factory/session"
)

// The hook lane's creator rule (#5571): when a sandbox-credentialed create on
// the hook backend would land an account-bearing session — an account resolved
// AND the project lending its provision_cmd hook sandboxes the account — the
// creator must itself be a session the operator's rules would lend the account
// to. These tests pin the shape rule, the caller-side eligibility, and that the
// create path asks the question at the point the resolved account exists.

// A sandbox create on the hook backend carries no sandbox-only shape gate —
// parity with a local agent's create (#5571): a host pick, --here, an account
// selection and a bare remote backend all reach the generic create path, where
// the hook lane's creator rules (gateAgentCredentialedHookCreate and the push
// verdict in createSession) apply to every sandbox-provenance create.
func TestScopedHookCreateHasNoSandboxShapeGate(t *testing.T) {
	f := newScopeFixture(t)
	var reached []CreateSessionRequest
	cs := &controlServer{manager: f.mgr}
	cs.createSessionFn = func(_ context.Context, req CreateSessionRequest, resp *CreateSessionResponse) error {
		reached = append(reached, req)
		resp.Instance = session.InstanceData{ID: "created-1", Title: req.Title}
		return nil
	}
	csGate := withAuth(newHTTPMux(cs), &authGate{
		expectedToken: func() (string, error) { return "operator-token", nil },
		sandboxTokens: &f.mgr.sandboxTokens,
	}, nil)
	for name, body := range map[string]string{
		"bare hook":        `{"title":"x","backend":"hook"}`,
		"hook with host":   `{"title":"x","backend":"hook","host":"box1"}`,
		"hook with here":   `{"title":"x","backend":"hook","in_place":true}`,
		"hook with acct":   `{"title":"x","backend":"hook","account":"work"}`,
		"ssh no host pick": `{"title":"x","backend":"ssh"}`,
		"docker on a host": `{"title":"x","backend":"docker","host":"box1"}`,
	} {
		req, err := http.NewRequest(http.MethodPost, "/v1/CreateSession", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+f.secret)
		rec := httptest.NewRecorder()
		csGate.ServeHTTP(rec, f.forwards.carry(req))
		require.Equalf(t, http.StatusOK, rec.Code, "%s must reach the create path a local agent's does: %s", name, rec.Body.String())
	}
	assert.Len(t, reached, 6, "every admitted shape was dispatched to the generic create")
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

// The remote arm's second conjunct (#8272 credential review, P2-1): a hook
// caller's row records the create-time verdict on its OWN creator — a lane an
// ineligible session dispatched can never hold an account itself, so it
// cannot lend one to a child either. The stamp, not the live licence, decides.
func TestAccountHoldableHonoursTheCreatorStampForAHookCaller(t *testing.T) {
	f := newScopeFixture(t)
	prev := accountCarriedForPlacement
	t.Cleanup(func() { accountCarriedForPlacement = prev })
	accountCarriedForPlacement = func(string, string, string) (bool, error) { return true, nil }

	mkHook := func(title string, createdBySandbox string, eligible bool) *session.Instance {
		t.Helper()
		inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: f.me.Path, Program: "claude",
			CreatedBySandbox: createdBySandbox, CreatorAccountEligible: eligible})
		require.NoError(t, err)
		f.backends[title] = "remote"
		return inst
	}

	assert.True(t, f.mgr.accountHoldable(mkHook("operator-hook", "", false)),
		"an operator-created hook session under a live licence holds")
	assert.True(t, f.mgr.accountHoldable(mkHook("eligible-hook", "creator", true)),
		"a lane stamped eligible at its create holds")
	assert.False(t, f.mgr.accountHoldable(mkHook("ineligible-hook", "creator", false)),
		"a lane stamped ineligible never holds — the stamp is the veto every send honours")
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
	f.me.Host = "box1" // the flag-recorded pick an ssh caller carries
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

	// The distinct refusal for the ssh caller whose pick was never a listed
	// name (#8272 credential review, P3-1): the licence cannot be checked
	// against an unrecorded host, so the refusal says THAT and names the
	// remedy — dispatch from a listed-host session — instead of reporting the
	// caller as generically ineligible.
	f.me.Host = ""
	err = f.mgr.refuseAgentCredentialedHookCreate(f.me.ID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), refuseAgentHookCreateNoRecordedHostText)
	assert.Contains(t, err.Error(), "recorded no listed host")
	assert.Contains(t, err.Error(), "--host")
	assert.True(t, sandboxRefusalMessage(err.Error()), "a typed refusal either way")
	f.me.Host = "box1"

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
	f.me.Host = "box1" // a listed pick, so an ineligible verdict lands the generic text

	prevLicence, prevCarried, prevPlacement := hookAgentLicenceForRoot, accountCarriedForPlacement, accountPlacementSendLicence
	t.Cleanup(func() {
		hookAgentLicenceForRoot, accountCarriedForPlacement, accountPlacementSendLicence = prevLicence, prevCarried, prevPlacement
	})
	hookAgentLicenceForRoot = func(string) bool { return true }
	accountPlacementSendLicence = func(*session.Instance) error { return nil }

	req := func() CreateSessionRequest {
		return CreateSessionRequest{Title: "lane", RepoPath: f.me.Path, Program: "claude",
			Backend: "hook", Account: "work", CreatedBySandbox: f.me.ID}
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

	// The licence decides only the REFUSAL, never whether the verdict stamps
	// (#8272 credential review, P2-1): with the licence off the ineligible
	// create still proceeds — stamped — so the licence turning on later cannot
	// hand it the account. What the stamp lands is covered end-to-end by
	// TestHookCreatorVerdictIsStampedOnTheRowWhateverTheLicenceRead.
	hookAgentLicenceForRoot = func(string) bool { return false }
	accountCarriedForPlacement = func(string, string, string) (bool, error) { return false, nil }
	_, err = f.mgr.createSession(context.Background(), req())
	if err != nil {
		assert.NotContains(t, err.Error(), refuseAgentCredentialedHookCreateText,
			"the licence read gates only the refusal — the verdict stamps regardless: %v", err)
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

// The demanded property end to end (#8272 credential review, P2-1): an
// ineligible creator's hook lane made while hook_credentials.agent was off
// never receives the account when the licence turns on — the verdict is
// stamped on the row at create time and every send honours the stamp rather
// than the live licence alone — while an eligible creator's lane carries the
// account through.
//
// The fixture resolves the REAL licence on (the in-repo provision_cmd
// contract plus the global opt-in) while the gate's seam reads it off, so the
// create runs the exact flip the finding describes: licence off at the gate,
// on at the factory. The factory capture proves what the spec — and the
// persisted row — hand every later send.
func TestHookCreatorVerdictIsStampedOnTheRowWhateverTheLicenceRead(t *testing.T) {
	f := newScopeFixture(t)
	f.me.Host = "box1"

	require.NoError(t, os.MkdirAll(filepath.Join(f.me.Path, config.InRepoConfigDirName), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(f.me.Path, config.InRepoConfigDirName, config.ConfigFileName),
		[]byte(`{"remote_hooks":{"provision_cmd":"/bin/true","delete_cmd":"/bin/true"}}`), 0o644))
	cfg, err := config.LoadConfig()
	require.NoError(t, err)
	cfg.HookCredentials.Agent = true
	require.NoError(t, config.SaveConfig(cfg))
	home, err := config.GetConfigDir()
	require.NoError(t, err)
	_, err = agentaccount.Register(home, "claude", "work")
	require.NoError(t, err)

	var captured session.InstanceOptions
	reached := false
	restore := session.SetBackendFactoryForTest(func(opts session.InstanceOptions, _ string) (session.Backend, error) {
		captured, reached = opts, true
		backend := session.NewFakeBackend()
		backend.CompleteStart()
		return readyFakeBackend{backend}, nil
	})
	t.Cleanup(restore)

	prevLicence, prevCarried, prevPlacement := hookAgentLicenceForRoot, accountCarriedForPlacement, accountPlacementSendLicence
	t.Cleanup(func() {
		hookAgentLicenceForRoot, accountCarriedForPlacement, accountPlacementSendLicence = prevLicence, prevCarried, prevPlacement
	})
	// The licence reads OFF at the gate — its transient state is the whole
	// point: it gates only the refusal, never the verdict.
	hookAgentLicenceForRoot = func(string) bool { return false }
	accountPlacementSendLicence = func(*session.Instance) error { return nil }

	req := func(title string) CreateSessionRequest {
		return CreateSessionRequest{Title: title, RepoPath: f.me.Path, Program: "claude",
			Backend: "hook", Account: "work", CreatedBySandbox: f.me.ID}
	}

	// The ineligible lane, made while the licence was off: the verdict stamps
	// false and the row keeps it — the licence the factory resolves on cannot
	// un-make it.
	accountCarriedForPlacement = func(string, string, string) (bool, error) { return false, nil }
	reached = false
	data, err := f.mgr.createSession(context.Background(), req("lane-ineligible"))
	require.NoError(t, err)
	require.True(t, reached, "the licence-off create proceeds — the gate stamps rather than skips")
	assert.False(t, captured.CreatorAccountEligible)
	assert.False(t, data.CreatorAccountEligible, "the stamp is durable provenance, not a read")

	// The eligible lane stamps true — the same account the operator's create
	// would carry.
	accountCarriedForPlacement = func(string, string, string) (bool, error) { return true, nil }
	reached = false
	data, err = f.mgr.createSession(context.Background(), req("lane-eligible"))
	require.NoError(t, err)
	require.True(t, reached)
	assert.True(t, captured.CreatorAccountEligible)
	assert.True(t, data.CreatorAccountEligible)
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
	assert.Equal(t, f.me.ID, captured.CreatedBySandbox,
		"the row records which sandbox credential created it — the field the creator gate reads")
	assert.Equal(t, "hook", captured.Backend)
}
