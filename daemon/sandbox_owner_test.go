package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The owner binding (#3056): a sandbox callback credential authorizes only what
// belongs to the session that owns it.

// THE STRUCTURAL GUARD. Every route in the sandbox scope must have a handler-side
// owner constraint, and every registered constraint must name a route that is
// actually in the scope.
//
// This is the check that replaces a rule written in prose. #3012's scope was
// governed by exactly such a rule and drifted from it four separate times —
// CreateSession, the repo-path oracles, the path enumerations, the parameterless
// collision oracle — each time because a route was judged against the rule by a
// reader rather than by a test.
func TestEverySandboxRouteEnforcesAnOwnerConstraint(t *testing.T) {
	require.NotEmpty(t, sandboxAllowedPaths,
		"an empty scope makes this test vacuous; if the scope is deliberately empty again, delete the routes from sandboxConstrainedRoutes too and say so here")

	for path := range sandboxAllowedPaths {
		constraint, ok := sandboxConstrainedRoutes[path]
		assert.Truef(t, ok,
			"%s is admitted to the sandbox scope but no handler-side owner constraint is registered for it. "+
				"Admission is not authorization: give the handler a constraint that narrows to sandboxOwner(ctx), "+
				"then register it in sandboxConstrainedRoutes. A route admitted without one is a boundary that "+
				"reads as enforced and is not.", path)
		assert.NotEmptyf(t, constraint, "%s registers an empty constraint description", path)
	}
	for path := range sandboxConstrainedRoutes {
		assert.Truef(t, sandboxAllowedPaths[path],
			"%s registers an owner constraint but is not in the sandbox scope. Either the route was withdrawn and "+
				"this entry is stale, or the opt-in was dropped by accident and the constraint is now dead code.", path)
	}
}

func TestSandboxOwner_AbsentMeansOperatorNotEmptySandbox(t *testing.T) {
	// A bare context is the operator (unix socket, or the operator's own token):
	// unconstrained, and the bool is what says so.
	_, isSandbox := sandboxOwner(context.Background())
	assert.False(t, isSandbox, "a request with no sandbox owner carries operator authority and must not be narrowed")

	owner, isSandbox := sandboxOwner(withSandboxOwner(context.Background(), "sess-a"))
	assert.True(t, isSandbox)
	assert.Equal(t, "sess-a", owner)

	// An empty id must never read as a sandbox: the whole binding treats "no owner"
	// as the operator, so an empty one would widen rather than narrow.
	_, isSandbox = sandboxOwner(withSandboxOwner(context.Background(), ""))
	assert.False(t, isSandbox, "an empty owner must not present as a constrained sandbox caller")
}

func TestAuthGate_BindsTheCredentialToItsOwningSession(t *testing.T) {
	var registry sandboxTokenRegistry
	secretA, err := registry.mint("sess-a")
	require.NoError(t, err)
	secretB, err := registry.mint("sess-b")
	require.NoError(t, err)

	gate := &authGate{
		expectedToken: func() (string, error) { return "operator-token", nil },
		sandboxTokens: &registry,
	}
	forwards := installOwnForwards(t, &registry)
	request := func(token string) *http.Request {
		r := mustRequest(t, http.MethodPost, "/v1/Snapshot")
		r.Header.Set("Authorization", "Bearer "+token)
		return forwards.carry(r)
	}

	// A's credential through B's forward is no one's (#5571 W7.8).
	wrong := mustRequest(t, http.MethodPost, "/v1/Snapshot")
	wrong.Header.Set("Authorization", "Bearer "+secretA)
	_, ok := gate.authorize(forwards.through(wrong, "sess-b"))
	require.False(t, ok, "a credential sent through another session's forward")

	owner, ok := gate.authorize(request(secretA))
	require.True(t, ok)
	assert.Equal(t, "sess-a", owner, "the gate must report WHICH session's credential admitted the request")

	owner, ok = gate.authorize(request(secretB))
	require.True(t, ok)
	assert.Equal(t, "sess-b", owner, "two sandboxes must not resolve to the same owner")

	// The operator's token authorizes with NO owner — that absence is what keeps
	// the operator unconstrained downstream.
	owner, ok = gate.authorize(request("operator-token"))
	require.True(t, ok)
	assert.Empty(t, owner, "the operator's own token must carry no sandbox owner, or it would be narrowed like one")
}

// THE ACCEPTANCE TEST for #3056, widened to the project by W3.5, driven through
// the real mux rather than by calling the handler: a credential minted for a
// session in project A must not be able to see a session in project B.
//
// It goes through newHTTPMux + the real gate on purpose. The binding is a chain —
// registry to gate to request context to handler — and every link is somewhere a
// regression would silently restore full visibility while every unit test still
// passed. Calling s.snapshot with a hand-built context would prove the filter and
// none of the wiring.
func TestSnapshot_SandboxCredentialSeesOnlyItsOwnProject(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	const otherRepoID = "zz-other-project-0002"

	mk := func(rid, title string) *session.Instance {
		inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: repoPath, Program: "claude"})
		require.NoError(t, err)
		inst.SetStartedForTest(true)
		inst.SetStatusForTest(session.Ready)
		seedDiskInstance(t, rid, title, repoPath)
		manager.mu.Lock()
		manager.instances[daemonInstanceKey(rid, title)] = inst
		manager.mu.Unlock()
		return inst
	}
	mine := mk(repoID, "mine")
	sibling := mk(repoID, "sibling")
	theirs := mk(otherRepoID, "theirs")
	require.NotEqual(t, mine.ID, theirs.ID)

	secret, err := manager.sandboxTokens.mint(mine.ID)
	require.NoError(t, err)

	mux := newHTTPMux(&controlServer{manager: manager})
	gated := withAuth(mux, &authGate{
		expectedToken: func() (string, error) { return "operator-token", nil },
		sandboxTokens: &manager.sandboxTokens,
	}, nil)

	forwards := installOwnForwards(t, &manager.sandboxTokens)
	snapshotAs := func(token string) SnapshotResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/Snapshot", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		gated.ServeHTTP(rec, forwards.carry(req))
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		var env struct {
			Data SnapshotResponse `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), "body: %s", rec.Body.String())
		return env.Data
	}

	// The operator sees everything. Asserted FIRST and not as a courtesy: it is what
	// proves the filter below narrowed something, rather than the fixture being
	// empty or the mux answering an error the assertion would not notice.
	all := snapshotAs("operator-token")
	titles := map[string]bool{}
	for _, d := range all.Instances {
		titles[d.Title] = true
	}
	require.True(t, titles["mine"] && titles["sibling"] && titles["theirs"],
		"the operator must see every session, or this test cannot show the sandbox saw fewer; got %v", titles)

	// The sandbox sees its project's sessions and nobody else's.
	own := snapshotAs(secret)
	seen := map[string]bool{}
	for _, d := range own.Instances {
		seen[d.ID] = true
	}
	assert.True(t, seen[mine.ID] && seen[sibling.ID], "the project's own sessions must be visible; saw %v", seen)
	assert.False(t, seen[theirs.ID], "a session of another project leaked into the snapshot")
	assert.Len(t, own.Instances, 2)
	assert.Empty(t, own.DeliveryAlarms,
		"delivery alarms name their target by TITLE, so they are withheld from a sandbox entirely rather than filtered by an id-to-title mapping")
}

// A sandbox reads its OWN session's attention request — local-agent parity,
// identity binding the only sandbox rule (owner decision, 2026-12-10) — and
// never a sibling's, then dismisses its own with the keyed clear the daemon
// requires (#8503). Driven end to end over the real gated mux: the key the
// sandbox sends is the one the real projection served it.
func TestSandboxReadsOnlyItsOwnAttentionAndClearsItKeyed(t *testing.T) {
	f := newScopeFixture(t)
	mineAt, peerAt := time.Unix(1_000, 0).UTC(), time.Unix(2_000, 0).UTC()
	_, err := f.me.SetAttention("pick A or B", mineAt)
	require.NoError(t, err)
	_, err = f.peer.SetAttention("the sibling's private question", peerAt)
	require.NoError(t, err)

	snapshot := func(token string) (SnapshotResponse, string) {
		t.Helper()
		code, body := f.call(t, token, "/v1/Snapshot", `{}`)
		require.Equalf(t, http.StatusOK, code, "body: %s", body)
		var env struct {
			Data SnapshotResponse `json:"data"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &env), "body: %s", body)
		return env.Data, body
	}
	byID := func(rows []session.InstanceData) map[string]session.InstanceData {
		m := map[string]session.InstanceData{}
		for _, d := range rows {
			m[d.ID] = d
		}
		return m
	}

	// The operator sees both requests: proof the fixture raised them, so the
	// sandbox's narrower read below is the projection, not an empty fixture.
	all, _ := snapshot("operator-token")
	require.NotNil(t, byID(all.Instances)[f.peer.ID].Attention, "the fixture must have raised the sibling's request")

	sb, raw := snapshot(f.secret)
	rows := byID(sb.Instances)
	require.Contains(t, rows, f.me.ID)
	require.Contains(t, rows, f.peer.ID, "the sibling row itself stays visible (W3.5 project scope)")
	mine := rows[f.me.ID].Attention
	require.NotNil(t, mine, "the credential's own row must carry its request, or a sandbox can never send a keyed clear")
	assert.Equal(t, "pick A or B", mine.Reason)
	assert.True(t, mine.SetAt.Equal(mineAt), "set_at must survive the wire exactly: it is the clear's key")
	assert.Empty(t, mine.Origin)
	assert.Nil(t, rows[f.peer.ID].Attention, "another session's request must not be readable through a sandbox credential")
	assert.NotContains(t, raw, "the sibling's private question")
	assert.NotContains(t, raw, peerAt.Format(time.RFC3339Nano), "not even the sibling's key")

	// The keyed clear, with the key the sandbox just read, retires its request.
	code, body := f.call(t, f.secret, "/v1/SetAttention",
		fmt.Sprintf(`{"clear":true,"set_at":%q}`, mine.SetAt.Format(time.RFC3339Nano)))
	require.Equalf(t, http.StatusOK, code, "body: %s", body)
	assert.Nil(t, f.me.Attention(), "the keyed clear from the sandbox must retire its own request")
	assert.NotNil(t, f.peer.Attention(), "and touch nobody else's")

	// An unkeyed clear from the sandbox is still refused (#8503).
	_, err = f.me.SetAttention("again", time.Unix(3_000, 0).UTC())
	require.NoError(t, err)
	code, _ = f.call(t, f.secret, "/v1/SetAttention", `{"clear":true}`)
	assert.NotEqual(t, http.StatusOK, code)
	assert.NotNil(t, f.me.Attention(), "an unkeyed clear must leave the request standing")
}

// The owner's OWN row must still not describe the daemon host (#3065 review).
//
// Reflective rather than a list of field assertions, and that is the point: the
// projection is default-deny by construction, so this walks every field of the
// result and fails on any populated one that has not been consciously allowed.
// A field ADDED to InstanceData later is caught the moment it starts arriving —
// which a hand-written "assert Path is empty" would never do.
func TestSandboxSafeInstanceData_WithholdsEverythingNotExplicitlyAllowed(t *testing.T) {
	allowed := map[string]bool{
		"ID": true, "TaskID": true, "Title": true, "Branch": true, "Status": true,
		"Liveness": true, "InFlightOp": true, "LifecycleAction": true,
		"CurrentAgent": true, "BackendType": true,
		"TaskRunActive": true, "LimitResetAt": true, "CreatedAt": true, "UpdatedAt": true,
		"IdleReason": true, "LastPromptAttemptAt": true,
		"LastPromptDeliveryStatus": true, "LastPaneChurnAt": true,
	}

	// Populate EVERY field with a non-zero value, so anything that survives the
	// projection is visible. Strings and bools are enough to make the point; the
	// struct/slice fields are set to non-nil so they too show up as populated.
	full := session.InstanceData{
		ID: "sess-a", TaskID: "task-1", Title: "mine", Branch: "af/mine",
		Status: session.Ready, CurrentAgent: "claude", Program: "claude",
		BackendType: "ssh", Host: "box1", TaskRunActive: true, CanKill: true, CanHandoff: true,
		IsRoot: true, UserKilled: true, StartupStateUnknown: true,
		Height: 40, Width: 120,
		IdleReason:               session.IdleReasonDeliveryUnconfirmed,
		LostRestoreFailure:       &session.LostRestoreFailure{Attempts: 6, Error: "host path failed"},
		LastPromptAttemptAt:      time.Unix(100, 0).UTC(),
		LastPromptDeliveryStatus: session.PromptCouldNotConfirm,
		LastPaneChurnAt:          time.Unix(90, 0).UTC(),
		// Hook output can hold tokens and private paths (#5571 W2.6): no
		// sandbox credential reads another session's — or its own — via the row.
		SetupRunning:          &session.SetupRunningData{Since: time.Unix(95, 0).UTC(), Output: []string{"TOKEN=x"}},
		SetupHookFailed:       "post_worktree_commands entry \"make\" failed",
		Path:                  "/home/operator/private/repo",
		TmuxName:              "af-mine",
		Prompt:                "the operator's prompt text",
		PendingHandoffMission: "mission",
		Tabs:                  []session.TabData{{Name: "shell"}},
		Attention: &session.Attention{
			Reason: "pick A or B", SetAt: time.Unix(80, 0).UTC(), Origin: session.AttentionOriginDialogHold,
			SeenIdle: true, IdleSince: time.Unix(85, 0).UTC(),
		},
	}
	full.Worktree.RepoPath = "/home/operator/private/repo"
	full.Worktree.WorktreePath = "/home/operator/private/repo/.af/worktrees/mine"

	got := sandboxSafeInstanceData(full)

	v := reflect.ValueOf(got)
	typ := v.Type()
	require.Greater(t, typ.NumField(), 20, "InstanceData shrank unexpectedly; this guard assumes the wide struct it is protecting")
	var leaked []string
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		if allowed[name] {
			continue
		}
		if !v.Field(i).IsZero() {
			leaked = append(leaked, name)
		}
	}
	assert.Emptyf(t, leaked,
		"sandboxSafeInstanceData passed through %v, which is not in the allowed set. If a new field is genuinely safe "+
			"for a sandbox to learn about its own session, add it to the projection AND to this test's allowed set — "+
			"deliberately. Fields describing the daemon HOST (Path, Worktree, TmuxName) must never be added.", leaked)

	// And the allowed ones actually survive, or the projection would "pass" by
	// returning an empty struct.
	assert.Equal(t, "sess-a", got.ID)
	assert.Equal(t, "mine", got.Title)
	assert.Equal(t, "af/mine", got.Branch)
	assert.Equal(t, session.Ready, got.Status)
	assert.Empty(t, got.Host, "Host is withheld from the shared snapshot projection: a sibling session's operator-chosen host must not leak across sessions; the create-specific projection (projectSandboxCreateResponse) preserves the caller's own --host pick")
	assert.Equal(t, session.IdleReasonDeliveryUnconfirmed, got.IdleReason)
	assert.Equal(t, time.Unix(100, 0).UTC(), got.LastPromptAttemptAt)
	assert.Equal(t, session.PromptCouldNotConfirm, got.LastPromptDeliveryStatus)
	assert.Equal(t, time.Unix(90, 0).UTC(), got.LastPaneChurnAt)
	assert.Nil(t, got.LostRestoreFailure, "restore errors can carry host paths and stay outside sandbox snapshots")
	assert.Empty(t, got.Path, "the host's absolute repo root is the field this projection exists for")
	assert.Empty(t, got.Worktree.WorktreePath, "the worktree carries host paths too, so the whole struct is withheld")
	assert.Nil(t, got.Attention, "the SHARED projection also serves sibling rows: another session's attention request is never readable through a sandbox credential")
	assert.Nil(t, got.SetupRunning, "setup output is withheld from sandbox snapshots (#5571 W2.6)")
	assert.Empty(t, got.SetupHookFailed, "and so is the failure note that quotes it")

	// The credential's OWN row is the one exception, and only for Attention.
	// Deliberate, per the owner decision in effect since 2026-12-10: sandboxes get
	// local-agent parity, and identity binding is the only sandbox-specific rule.
	// A local agent reads its own request; a sandbox agent needs the same read to
	// send the keyed clear the daemon requires (#8503) — set_at names the request
	// it observed. Only Reason and SetAt cross: Origin, SeenIdle and IdleSince are
	// daemon bookkeeping the clear does not need.
	ownAllowed := map[string]bool{"Attention": true}
	for k := range allowed {
		ownAllowed[k] = true
	}
	own := sandboxSafeOwnInstanceData(full)
	ov := reflect.ValueOf(own)
	var ownLeaked []string
	for i := 0; i < typ.NumField(); i++ {
		if name := typ.Field(i).Name; !ownAllowed[name] && !ov.Field(i).IsZero() {
			ownLeaked = append(ownLeaked, name)
		}
	}
	assert.Emptyf(t, ownLeaked, "sandboxSafeOwnInstanceData passed through %v beyond the shared allow-list plus Attention", ownLeaked)
	require.NotNil(t, own.Attention, "the caller's own request must be readable, or `attention --self --clear` cannot name it")
	assert.Equal(t, session.Attention{Reason: "pick A or B", SetAt: time.Unix(80, 0).UTC()}, *own.Attention,
		"only the reason and the set_at key cross; origin and the idle bookkeeping stay daemon-side")
	assert.NotSame(t, full.Attention, own.Attention, "the projection must not alias the manager's row")
	assert.Nil(t, sandboxSafeOwnInstanceData(session.InstanceData{ID: "sess-a"}).Attention, "no request, no attention")
}
