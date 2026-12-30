package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// W3.5 (#5571): the sandbox credential admits a local agent's af surface, bounded
// to its project. These tests drive REAL credentialed requests through the real
// mux and gate, because the binding is a chain (registry → gate → context →
// handler) and calling a handler with a hand-built context would prove the filter
// and none of the wiring.

// The scope table, pinned exactly. A route joins it only by a deliberate edit
// here AND an owner constraint in sandboxConstrainedRoutes. Under parity the
// table is the session, tab, task and mail route families a local agent's af
// reaches; what stays out is every route that is operator authority by nature
// (accounts, config, the project registry, proposals, daemon state).
func TestSandboxScopeTableIsPinned(t *testing.T) {
	want := []string{
		"/v1/AddTask", "/v1/AnswerQuestion", "/v1/ArchiveSession", "/v1/AskQuestion", "/v1/AttachProposal", "/v1/CheckMail",
		"/v1/CheckpointProposal", "/v1/CloseTab", "/v1/ConfirmHandoffDelivery",
		"/v1/CreateSession", "/v1/CreateTab", "/v1/DeliverPrompt", "/v1/DetachProposal", "/v1/FinishDispatch", "/v1/FollowClaudeConversation", "/v1/GetMail",
		"/v1/GetQuestion",
		"/v1/GitCredential", "/v1/HandoffSession", "/v1/HandoffSessionV2", "/v1/KillSession", "/v1/ListBackends",
		"/v1/ListMail", "/v1/ListOnComplete", "/v1/ListPrograms", "/v1/ListQuestions", "/v1/ListTasks", "/v1/PreviewSession",
		"/v1/PruneSessions", "/v1/PullProposalChanges", "/v1/ReadProposalDoc", "/v1/RemoveTask", "/v1/RenameTab", "/v1/ReorderTab", "/v1/ReparentSession", "/v1/RestartTask",
		"/v1/RestoreArchived", "/v1/RestoreSession", "/v1/ResumeFromLimit", "/v1/SendMail", "/v1/SendPrompt",
		"/v1/SetAttention", "/v1/SetConversation", "/v1/Snapshot", "/v1/SuggestSessionName", "/v1/TriggerTask",
		"/v1/UpdateTask",
	}
	var got []string
	for path := range sandboxAllowedPaths {
		got = append(got, path)
	}
	sort.Strings(got)
	// The agent guidance relies on this table too: a sandbox session is taught
	// only the proposal verbs its working copy uses (#8654), because only their
	// routes are here (session.guidanceCaps.WorkingCopy).
	assert.Equal(t, want, got, "the sandbox scope changed: every entry needs its own handler-side owner constraint")

	for _, path := range []string{
		// Accounts, tokens, config: other identities and operator state.
		"/v1/ListAccounts", "/v1/RegisterAccount", "/v1/AccountLogin", "/v1/QuotaReport",
		"/v1/GetConfig", "/v1/ExplainConfig", "/v1/SetConfigValue", "/v1/UnsetConfigValue",
		// Projects, paths, hosts and machine attestation: the operator's layout
		// and the daemon host's registry, none of which a session's agent owns.
		"/v1/ListProjects", "/v1/ListDirectory", "/v1/RegisterProject", "/v1/DeleteProject",
		"/v1/RebindProject", "/v1/RebindProjectGuarded", "/v1/SetProjectColor",
		"/v1/CheckHost", "/v1/ResetPushTrust",
		// Proposals beyond the working copy's five verbs (#8654): listing the
		// project's proposals, writing the store's files, and the editor's save.
		"/v1/ListProposals", "/v1/GetProposal", "/v1/StartProposal",
		"/v1/AddProposalDoc", "/v1/RemoveProposalDoc",
		"/v1/SaveProposalDoc", "/v1/WriteProposalDoc",
		// Handoff admin, streaming previews, daemon lifecycle and poll leases.
		"/v1/HandoffStatus", "/v1/HandoffReset", "/v1/Preview", "/v1/WorkspaceFacts",
		"/v1/PauseStatusPoll", "/v1/ResumeStatusPoll", "/v1/health",
		// A web tab's own port: the pane's mint and Open's redirect (#8816, #8941).
		"/v1/tab-origin", "/v1/tab-open",
	} {
		assert.Falsef(t, sandboxAllowedPath(path), "%s must never be reachable with a sandbox credential", path)
	}
}

type scopeFixture struct {
	mgr    *Manager
	repoA  string // the credential owner's project
	repoB  string // another project
	me     *session.Instance
	peer   *session.Instance // same project, off-box
	local  *session.Instance // same project, runs on the daemon host
	other  *session.Instance // another project, off-box
	secret string
	gated  http.Handler
	// forwards stands in for each session's own supervised tunnel: call sends a
	// request through its token owner's own forward.
	forwards *ownForwards
	// backends is the persisted backend type per session title (the seam).
	backends map[string]string
	rows     func(insts ...*session.Instance) []byte
}

func newScopeFixture(t *testing.T) *scopeFixture {
	t.Helper()
	mgr, repoA, repoPath := newStatusTestManager(t)
	// DeliverPrompt's absent-target branch and any real create this fixture
	// reaches provision through session.New — keep them on the fake backend so
	// a parity test can exercise the auto-create path without touching tmux.
	installInstantBackend(t)
	// The fixture's manager serves like a running daemon: the mail handlers'
	// requireManagerReady gate is real, and a not-ready fixture would answer
	// every route with the startup refusal instead of exercising it.
	mgr.readyOnce.Do(func() { close(mgr.ready) })
	const repoB = "zz-other-project-0001"

	backends := map[string]string{}
	prev := instanceBackendType
	instanceBackendType = func(i *session.Instance) string { return backends[i.Title] }
	t.Cleanup(func() { instanceBackendType = prev })

	f := &scopeFixture{mgr: mgr, repoA: repoA, repoB: repoB, backends: backends}
	mk := func(repoID, title, backend string) *session.Instance {
		inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: repoPath, Program: "claude"})
		require.NoError(t, err)
		inst.SetStartedForTest(true)
		inst.SetStatusForTest(session.Ready)
		backends[title] = backend
		mgr.mu.Lock()
		mgr.instances[daemonInstanceKey(repoID, title)] = inst
		mgr.mu.Unlock()
		return inst
	}
	f.me = mk(repoA, "me", "ssh")
	f.peer = mk(repoA, "peer", "sandbox")
	f.local = mk(repoA, "local-one", "local")
	f.other = mk(repoB, "foreign", "ssh")

	rows := func(insts ...*session.Instance) []byte {
		var data []session.InstanceData
		for _, i := range insts {
			data = append(data, session.InstanceData{ID: i.ID, Title: i.Title, Path: repoPath, Status: session.Running})
		}
		raw, err := json.Marshal(data)
		require.NoError(t, err)
		return raw
	}
	f.rows = rows
	require.NoError(t, config.LoadState().SaveInstances(repoA, rows(f.me, f.peer, f.local)))
	require.NoError(t, config.LoadState().SaveInstances(repoB, rows(f.other)))

	secret, err := mgr.sandboxTokens.mint(f.me.ID)
	require.NoError(t, err)
	f.secret = secret
	f.forwards = installOwnForwards(t, &mgr.sandboxTokens)
	// Listed hosts the tests create on or pick from (a sandbox create honors
	// --host exactly as a local agent's does). Persist them as well: the task
	// store's host check (task.validateTaskHost) reads the global config file,
	// not the live posture.
	cfg := *mgr.Config()
	cfg.Hosts = map[string]config.HostConfig{"h1": {Host: "h1.example"}, "box1": {Host: "box1.example"}}
	mgr.storeLivePosture(&cfg)
	require.NoError(t, config.SaveConfig(&cfg))
	mux := newHTTPMux(&controlServer{manager: mgr})
	f.gated = withAuth(mux, &authGate{
		expectedToken: func() (string, error) { return "operator-token", nil },
		sandboxTokens: &mgr.sandboxTokens,
	}, nil)
	return f
}

func (f *scopeFixture) call(t *testing.T, token, path, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.gated.ServeHTTP(rec, f.forwards.carry(req))
	return rec.Code, rec.Body.String()
}

// restorePeer re-adds the peer row after a kill consumed it — the SAME row,
// id and all, so the next request is answered about the same world (a test
// that mutated the fixture would otherwise read a difference of state as a
// difference of the input).
func (f *scopeFixture) restorePeer(t *testing.T) {
	t.Helper()
	key := daemonInstanceKey(f.repoA, "peer")
	f.mgr.mu.Lock()
	if _, ok := f.mgr.instances[key]; !ok {
		f.peer.SetStartedForTest(true)
		f.peer.SetStatusForTest(session.Ready)
		f.mgr.instances[key] = f.peer
		require.NoError(t, config.LoadState().SaveInstances(f.repoA, f.rows(f.me, f.peer, f.local)))
	}
	f.mgr.mu.Unlock()
}

const scopeRefusal = "not permitted for a sandbox credential"

func (f *scopeFixture) assertRefused(t *testing.T, path, body, why string) {
	t.Helper()
	code, out := f.call(t, f.secret, path, body)
	assert.Containsf(t, out, scopeRefusal, "%s %s: %s (status %d)", path, body, why, code)
}

func titlesOf(insts []session.InstanceData) []string {
	var out []string
	for _, d := range insts {
		out = append(out, d.Title)
	}
	sort.Strings(out)
	return out
}

// The credential-bound caller's IDENTITY answers through the whole registration
// window (#6690): a still-provisioning create is not in m.instances yet, but
// its provisional row is in pendingCreates carrying the final stable id the
// credential was minted for, so the snapshot answers --self with that one row —
// never the project, and never authority: every acting route keeps requiring
// the committed row until the create commits (#6708 review). And a credential
// whose owner is in NEITHER map is gone, not still registering — the wire says
// so (CallerGone) so the client fails fast instead of polling a window that
// cannot close.
func TestSandboxScope_SnapshotResolvesPendingCallerAndFlagsGone(t *testing.T) {
	f := newScopeFixture(t)
	snap := func(token string) SnapshotResponse {
		code, out := f.call(t, token, "/v1/Snapshot", `{}`)
		require.Equal(t, http.StatusOK, code, out)
		var env struct {
			Data SnapshotResponse `json:"data"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &env))
		return env.Data
	}
	idsOf := func(insts []session.InstanceData) []string {
		var out []string
		for _, d := range insts {
			out = append(out, d.ID)
		}
		return out
	}

	// A pending create: not in m.instances, already carrying the final id.
	const pendingID = "pending-caller-id"
	f.mgr.mu.Lock()
	f.mgr.pendingCreates[daemonInstanceKey(f.repoA, "newbie")] = session.InstanceData{
		ID: pendingID, Title: "newbie", Status: session.Loading, InFlightOp: session.OpCreating,
	}
	f.mgr.mu.Unlock()
	pendingSecret, err := f.mgr.sandboxTokens.mint(pendingID)
	require.NoError(t, err)

	// Its snapshot answers IDENTITY only: the caller's own provisional row,
	// never the project — the create may never commit.
	got := snap(pendingSecret)
	assert.Equal(t, pendingID, got.Caller)
	assert.False(t, got.CallerGone, "a pending owner is still registering, not gone")
	assert.Equal(t, []string{pendingID}, idsOf(got.Instances),
		"a still-registering caller sees its own row only, never the project")

	// And its authority has not started: every route that lets the credential
	// ACT keeps requiring a committed session (#6708 review) — the same
	// refusal it got before the pending row was answerable at all.
	for name, tc := range map[string][2]string{
		"prompt a sibling":  {"/v1/SendPrompt", `{"prompt":"hi","title":"peer"}`},
		"archive a sibling": {"/v1/ArchiveSession", `{"title":"peer"}`},
		"act on itself":     {"/v1/SendPrompt", `{"prompt":"hi","id":"` + pendingID + `"}`},
		"create":            {"/v1/CreateSession", `{"title":"x","host":"h1"}`},
		"add a task":        {"/v1/AddTask", `{"task":{"prompt":"p","cron_expr":"* * * * *","target_session":"peer"}}`},
		"list tasks":        {"/v1/ListTasks", `{}`},
		"remove a task":     {"/v1/RemoveTask", `{"id":"t-x"}`},
		"send mail":         {"/v1/SendMail", `{"to":"peer","body":"x"}`},
		"check mail":        {"/v1/CheckMail", `{}`},
		"list mail":         {"/v1/ListMail", `{}`},
		"get mail":          {"/v1/GetMail", `{"id":"x"}`},
		"finish a dispatch": {"/v1/FinishDispatch", `{"type":"done"}`},
		"ask a question":    {"/v1/AskQuestion", `{"question":"q","options":[{"label":"a"}]}`},
		"get a question":    {"/v1/GetQuestion", `{"id":"x"}`},
		"list questions":    {"/v1/ListQuestions", `{}`},
		"answer a question": {"/v1/AnswerQuestion", `{"id":"x","text":"t"}`},
		"attach a proposal": {"/v1/AttachProposal", `{"slug":"p","working_copy":true}`},
		"detach":            {"/v1/DetachProposal", `{}`},
		"read a doc":        {"/v1/ReadProposalDoc", `{"slug":"p","doc":"goals"}`},
		"pull changes":      {"/v1/PullProposalChanges", `{"slug":"p"}`},
		"checkpoint":        {"/v1/CheckpointProposal", `{"working_copy":true,"slug":"p"}`},
	} {
		code, out := f.call(t, pendingSecret, tc[0], tc[1])
		assert.Containsf(t, out, scopeRefusal,
			"%s (%s %s) must be refused until the owner's session commits (status %d)", name, tc[0], tc[1], code)
	}

	// A committed credential cannot act on ANOTHER session's still-pending
	// row either — naming the pending title resolves nothing for acting.
	f.assertRefused(t, "/v1/SendPrompt", `{"prompt":"hi","title":"newbie"}`, "a sibling's pending create")
	f.assertRefused(t, "/v1/ArchiveSession", `{"title":"newbie"}`, "a sibling's pending create")

	// A credential whose owner is in neither map: killed, removed, or lost
	// with a create that never committed.
	goneSecret, err := f.mgr.sandboxTokens.mint("ghost-caller-id")
	require.NoError(t, err)
	gone := snap(goneSecret)
	assert.Equal(t, "ghost-caller-id", gone.Caller)
	assert.True(t, gone.CallerGone, "an untracked owner must be flagged gone, not left ambiguous")
	assert.Empty(t, gone.Instances)

	// The ordinary case is unchanged: a tracked owner still answers with no flag.
	live := snap(f.secret)
	assert.Equal(t, f.me.ID, live.Caller)
	assert.False(t, live.CallerGone)

	// A commit landing mid-flight can never read as gone: the committed and
	// pending checks share one acquisition of m.mu, so the caller is judged
	// absent from BOTH sets at one instant or not at all (#6708 review). Commit
	// the create the way the real path does — the completed Instance keeps the
	// pending row's id, lands in m.instances, and the pending entry drops — and
	// the SAME credential's next snapshot answers through the committed path,
	// never CallerGone.
	newbie, err := session.NewInstance(session.InstanceOptions{
		ID: pendingID, Title: "newbie", Path: f.me.Path, Program: "claude",
	})
	require.NoError(t, err)
	newbie.SetStartedForTest(true)
	newbie.SetStatusForTest(session.Ready)
	f.backends["newbie"] = "ssh"
	f.mgr.mu.Lock()
	f.mgr.instances[daemonInstanceKey(f.repoA, "newbie")] = newbie
	delete(f.mgr.pendingCreates, daemonInstanceKey(f.repoA, "newbie"))
	f.mgr.mu.Unlock()
	committed := snap(pendingSecret)
	assert.Equal(t, pendingID, committed.Caller)
	assert.False(t, committed.CallerGone, "a just-committed session is never reported gone")
	assert.Contains(t, idsOf(committed.Instances), pendingID,
		"the committed row projects through the normal project path")
}

func TestSandboxScope_SnapshotIsTheOwnersProjectOnly(t *testing.T) {
	f := newScopeFixture(t)
	snap := func(token string) SnapshotResponse {
		code, out := f.call(t, token, "/v1/Snapshot", `{}`)
		require.Equal(t, http.StatusOK, code, out)
		var env struct {
			Data SnapshotResponse `json:"data"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &env))
		return env.Data
	}
	// Anti-vacuous: the operator sees every project.
	assert.Equal(t, []string{"foreign", "local-one", "me", "peer"}, titlesOf(snap("operator-token").Instances))

	assert.Nil(t, snap("operator-token").Capabilities, "an operator credential reads its capabilities from /v1/health, so Snapshot adds none")

	got := snap(f.secret)
	require.NotNil(t, got.Capabilities, "a sandbox credential is denied /v1/health, so the host-pick capability rides on the Snapshot it is admitted to (#5892)")
	assert.True(t, got.Capabilities.HostPick)
	// Every host-pick bit the daemon honors for the scope is advertised: under
	// parity the sandbox's AddTask keeps the caller's Task.Host and /v1/
	// DeliverPrompt is admitted, so TaskHost and DeliverHostPick name fields a
	// sandbox credential can demonstrably send and have honored.
	assert.True(t, got.Capabilities.TaskHost, "the sandbox AddTask honors the caller's host pick, so TaskHost is advertised")
	assert.True(t, got.Capabilities.DeliverHostPick, "/v1/DeliverPrompt is admitted, so DeliverHostPick is advertised")
	assert.Equal(t, []string{"local-one", "me", "peer"}, titlesOf(got.Instances), "the project's sessions, and no other project's")
	assert.Equal(t, f.me.ID, got.Caller)
	for _, d := range got.Instances {
		assert.Empty(t, d.Path, "the projection must still withhold the daemon host's layout")
	}

	// Naming another project's repo id changes nothing: the filter is the owner's.
	code, out := f.call(t, f.secret, "/v1/Snapshot", `{"repo_id":"`+f.repoB+`"}`)
	require.Equal(t, http.StatusOK, code, out)
	var env struct {
		Data SnapshotResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &env))
	assert.NotContains(t, titlesOf(env.Data.Instances), "foreign")
}

// authorize runs the same resolution every session verb runs before it delegates.
func (f *scopeFixture) authorize(owner *session.Instance, id, title string) error {
	_, _, err := f.mgr.authorizeSandboxSession(owner.ID, id, title)
	return err
}

func (f *scopeFixture) assertAuthorizes(t *testing.T, id, title string, why string) {
	t.Helper()
	assert.NoErrorf(t, f.authorize(f.me, id, title), "%s (id=%q title=%q)", why, id, title)
}

func (f *scopeFixture) assertDenies(t *testing.T, id, title string, why string) {
	t.Helper()
	err := f.authorize(f.me, id, title)
	require.Errorf(t, err, "%s (id=%q title=%q)", why, id, title)
}

// SendPrompt and ArchiveSession share one resolution: a session of the
// credential's project, whatever backend it runs on — the project binding is
// the only constraint a scoped session verb carries (#5571 parity). The
// mutating handlers are not executed here — the authorization is what
// changed, and a refused request never reaches them.
func TestSandboxScope_SessionVerbsStayInTheProject(t *testing.T) {
	f := newScopeFixture(t)
	f.assertAuthorizes(t, "", "peer", "a session of the project, by title")
	f.assertAuthorizes(t, f.peer.ID, "", "by id")
	f.assertAuthorizes(t, f.me.ID, "", "itself")
	f.assertAuthorizes(t, "", "", "naming nothing means itself, never any")
	f.assertAuthorizes(t, f.local.ID, "", "a daemon-host session of the project — parity with a local agent")
	f.assertAuthorizes(t, "", "local-one", "a daemon-host session of the project, by title")

	f.assertDenies(t, f.other.ID, "", "another project, by id")
	f.assertDenies(t, "", "foreign", "another project, by title: the repo is the owner's whatever is named")
	f.assertDenies(t, "no-such-id", "", "an unknown id never falls back to a title match")

	// Through the real mux, a refused request answers with the scope's refusal.
	f.assertRefused(t, "/v1/SendPrompt", `{"prompt":"hi","id":"`+f.other.ID+`"}`, "another project, by id")
	f.assertRefused(t, "/v1/SendPrompt", `{"prompt":"hi","title":"foreign","repo_id":"`+f.repoB+`"}`, "another project, by title and repo")
	f.assertRefused(t, "/v1/ArchiveSession", `{"id":"`+f.other.ID+`"}`, "another project")

	// A project session on the daemon host reaches the real handler — the send
	// itself may fail on the fake pane, but never with the scope's refusal.
	code, out := f.call(t, f.secret, "/v1/SendPrompt", `{"prompt":"hi","title":"local-one"}`)
	assert.NotContainsf(t, out, scopeRefusal, "a local-backend project session is a legal target (status %d): %s", code, out)
}

// Tab verbs act inside the caller's project: any session there is a legal
// target, exactly as for a local agent's `af tabs` (#5571 parity).
func TestSandboxScope_TabVerbsActInsideTheProject(t *testing.T) {
	f := newScopeFixture(t)
	f.assertAuthorizes(t, f.me.ID, "", "the own session")
	f.assertAuthorizes(t, f.peer.ID, "", "a peer in the SAME project: tabs are project-wide now")
	f.assertDenies(t, f.other.ID, "", "another project")
	f.assertDenies(t, "", "foreign", "another project, by title")

	// Request bodies decode strictly, so each route gets only its own fields:
	// a body with a foreign field never reaches the authorization.
	extra := map[string]string{
		"/v1/CreateTab":  `,"command":"x"`,
		"/v1/CloseTab":   `,"tab_name":"t"`,
		"/v1/RenameTab":  `,"tab_name":"t","new_name":"n"`,
		"/v1/ReorderTab": `,"tab_name":"t","new_index":1`,
	}
	for route, fields := range extra {
		f.assertRefused(t, route, `{"id":"`+f.other.ID+`"`+fields+`}`, "another project's tabs")

		// A peer's tab request is authorized: the real handler may fail on the
		// fixture's fake sessions, but never with the scope's refusal.
		code, out := f.call(t, f.secret, route, `{"id":"`+f.peer.ID+`"`+fields+`}`)
		assert.NotContainsf(t, out, scopeRefusal, "%s on a project session (status %d): %s", route, code, out)
	}
	// Every tab KIND is likewise the caller's to request — a web or vscode tab
	// on a project session is refused by nothing in the scope.
	code, out := f.call(t, f.secret, "/v1/CreateTab", `{"id":"`+f.me.ID+`","kind":"web","port":3000}`)
	assert.NotContainsf(t, out, scopeRefusal, "a web tab is the caller's to request (status %d): %s", code, out)
}

// A sandbox create is a parity create: any backend the project resolves, a
// host pick or none, an account pick, --here — everything a local agent's
// `af sessions create` carries reaches the real create verbatim. What the
// scope adds is binding, not shape: the repo is the caller's project and the
// row records the caller as its creator.
func TestSandboxScope_CreateSessionIsAParityCreate(t *testing.T) {
	f := newScopeFixture(t)
	var captured []CreateSessionRequest
	cs := &controlServer{manager: f.mgr}
	cs.createSessionFn = func(_ context.Context, req CreateSessionRequest, resp *CreateSessionResponse) error {
		captured = append(captured, req)
		resp.Instance = session.InstanceData{ID: "child-1", Title: req.Title, Host: req.Host}
		return nil
	}
	f.gated = withAuth(newHTTPMux(cs), &authGate{
		expectedToken: func() (string, error) { return "operator-token", nil },
		sandboxTokens: &f.mgr.sandboxTokens,
	}, nil)

	for name, body := range map[string]string{
		"no host, no backend":  `{"title":"x","prompt":"p"}`,
		"host pick":            `{"title":"x","host":"h1"}`,
		"local backend":        `{"title":"x","backend":"local"}`,
		"ssh backend":          `{"title":"x","backend":"ssh","host":"h1"}`,
		"hook backend":         `{"title":"x","backend":"hook"}`,
		"account pick":         `{"title":"x","host":"h1","account":"someone-else"}`,
		"in place":             `{"title":"x","in_place":true}`,
		"whitespace host kept": `{"title":"x","host":"  "}`,
	} {
		code, out := f.call(t, f.secret, "/v1/CreateSession", body)
		assert.Equalf(t, http.StatusOK, code, "%s: %s", name, out)
	}
	require.Len(t, captured, 8)
	var hookReq, accountReq, inPlaceReq *CreateSessionRequest
	for i, req := range captured {
		assert.Equalf(t, f.me.ID, req.CreatedBySandbox, "create %d records the caller as the child's creator", i)
		assert.Equalf(t, f.me.Path, req.RepoPath, "create %d is bound to the caller's project", i)
		if req.Backend == "hook" {
			hookReq = &captured[i]
		}
		if req.Account == "someone-else" {
			accountReq = &captured[i]
		}
		if req.InPlace {
			inPlaceReq = &captured[i]
		}
	}
	require.NotNil(t, hookReq)
	assert.Empty(t, hookReq.Host, "a hook create names no host — the request reached the create as sent")
	require.NotNil(t, accountReq)
	assert.Equal(t, "h1", accountReq.Host, "the account pick rides with the host pick, verbatim")
	require.NotNil(t, inPlaceReq)

	// The one refusal: another project's path is never the caller's to name —
	// the request's repo_path is replaced wholesale, so a path that resolves
	// to a different project cannot steer the create.
	otherPath := setupControlRepo(t)
	code, out := f.call(t, f.secret, "/v1/CreateSession", `{"title":"x","repo_path":"`+otherPath+`"}`)
	require.Equal(t, http.StatusOK, code, out, "the caller's repo_path is replaced by the project's, not consulted")
	assert.Equal(t, f.me.Path, captured[len(captured)-1].RepoPath)
}

// A hook create still carries the generic credential rules (#8267): while the
// project's licence is on, a creator the rules would not lend to is refused;
// while it is off the create lands with the ineligible verdict stamped, so the
// child cannot gain credentials when the licence is turned on later. Both
// cases reach the SAME verdict the creator's own push eligibility produced.
func TestSandboxScope_AHookCreateStampsTheCreatorsEligibility(t *testing.T) {
	f := newScopeFixture(t)
	var captured CreateSessionRequest
	cs := &controlServer{manager: f.mgr}
	cs.createSessionFn = func(_ context.Context, req CreateSessionRequest, resp *CreateSessionResponse) error {
		captured = req
		resp.Instance = session.InstanceData{ID: "lane-1", Title: req.Title}
		return nil
	}
	f.gated = withAuth(newHTTPMux(cs), &authGate{
		expectedToken: func() (string, error) { return "operator-token", nil },
		sandboxTokens: &f.mgr.sandboxTokens,
	}, nil)

	// Licence OFF (no hook_credentials.push in the fixture config): the create
	// lands, and the ineligible-creator verdict is stamped for later.
	code, out := f.call(t, f.secret, "/v1/CreateSession", `{"title":"lane","backend":"hook"}`)
	require.Equal(t, http.StatusOK, code, out)
	assert.Equal(t, f.me.ID, captured.CreatedBySandbox)
	assert.False(t, captured.creatorPushEligible, "the caller is ineligible: the verdict is stamped even with nothing lent now")
}

func TestSandboxScope_TasksDeliverPromptsInsideTheProject(t *testing.T) {
	f := newScopeFixture(t)
	f.useScheduler()
	addTask := func(taskJSON string) string { return `{"task":` + taskJSON + `}` }

	// Under parity every trigger shape a local agent can add is the sandbox's
	// to add: a watch task, a spawn task with no target, a targeted delivery.
	// Ids are the caller's to choose, as a local agent's add supplies them.
	for name, taskJSON := range map[string]string{
		"watch task":            `{"id":"t-watch-add","prompt":"p","watch_cmd":"./watch.sh","target_session":"peer"}`,
		"no target (spawns)":    `{"id":"t-spawn","prompt":"p","cron_expr":"* * * * *"}`,
		"a daemon-host target":  `{"id":"t-local","prompt":"p","cron_expr":"* * * * *","target_session":"local-one"}`,
		"a host pick":           `{"id":"t-host","prompt":"p","cron_expr":"* * * * *","host":"h1"}`,
		"an on_complete policy": `{"id":"t-oc","prompt":"p","cron_expr":"* * * * *","on_complete":"kill"}`,
		// A target title is not validated at add time (a local agent's is not
		// either): the stored record resolves it in the task's own project at
		// delivery, so a name another project owns delivers nowhere foreign.
		"an unknown target":    `{"id":"t-unknown","prompt":"p","cron_expr":"* * * * *","target_session":"does-not-exist"}`,
		"foreign-named target": `{"id":"t-xname","prompt":"p","cron_expr":"* * * * *","target_session":"foreign"}`,
	} {
		code, out := f.call(t, f.secret, "/v1/AddTask", addTask(taskJSON))
		assert.Equalf(t, http.StatusOK, code, "%s: %s", name, out)
	}
	// The generic validation a local agent's add gets is the sandbox's too:
	// exactly one trigger per task, so cron+watch is refused by the task
	// rules, not the scope.
	code, out := f.call(t, f.secret, "/v1/AddTask", addTask(
		`{"id":"t-both","prompt":"p","watch_cmd":"./w.sh","cron_expr":"* * * * *","target_session":"peer"}`))
	assert.NotEqual(t, http.StatusOK, code, "both triggers set: %s", out)
	assert.NotContains(t, out, scopeRefusal, "the refusal is the task rule, not the scope")
	// A caller-named project_path is not honored either: the record is stamped
	// to the owner's project, so no body field moves it across the boundary.
	code, out = f.call(t, f.secret, "/v1/AddTask",
		addTask(`{"id":"t-xpath","prompt":"p","cron_expr":"* * * * *","target_session":"peer","project_path":"/elsewhere"}`))
	require.Equal(t, http.StatusOK, code, out)
	stamped, err := task.GetTask("t-xpath")
	require.NoError(t, err)
	assert.Equal(t, f.me.Path, stamped.ProjectPath, "the stamped project is the owner's, not the body's")

	// ListTasks / RemoveTask see only the owner's project.
	path := f.me.Path
	mine := task.Task{ID: "t-mine", Prompt: "p", CronExpr: "0 * * * *", TargetSession: "peer", ProjectPath: path, RepoID: f.repoA}
	// The store derives a task's RepoID from its project path, so another
	// project's task needs a path in another real repository.
	otherPath := setupControlRepo(t)
	otherRepo, err := config.RepoFromPath(otherPath)
	require.NoError(t, err)
	require.NotEqual(t, f.repoA, otherRepo.ID, "anti-vacuous: a genuinely different project identity")
	foreign := task.Task{ID: "t-foreign", Prompt: "p", CronExpr: "0 * * * *", TargetSession: "foreign", ProjectPath: otherPath}
	// Same PATH as the owner but a different project identity is not a shape the
	// store can produce; the scope keys on the retained RepoID in any case.
	assert.False(t, sandboxTaskInProject(task.Task{ProjectPath: path, RepoID: f.repoB}, sandboxProject{repoID: f.repoA, path: path}),
		"scope keys on the project identity, never the path")
	assert.False(t, sandboxTaskInProject(task.Task{ProjectPath: path}, sandboxProject{repoID: f.repoA, path: path}),
		"a task with no retained identity fails closed")
	watch := task.Task{ID: "t-watch", Prompt: "p", WatchCmd: "./w.sh", ProjectPath: path, RepoID: f.repoA}
	for _, tk := range []task.Task{mine, foreign, watch} {
		require.NoError(t, task.AddTask(tk))
	}
	_, listOut := f.call(t, f.secret, "/v1/ListTasks", `{}`)
	assert.Contains(t, listOut, "t-mine")
	assert.Contains(t, listOut, "t-watch", "a watch task in the caller's project is listed — parity")
	assert.NotContains(t, listOut, "t-foreign", "another project's tasks must not be listed")
	assert.NotContains(t, listOut, path, "the daemon's project path must not reach a sandbox")
	assert.NotContains(t, listOut, f.repoA, "nor the retained repo id")
	_, opOut := f.call(t, "operator-token", "/v1/ListTasks", `{}`)
	assert.Contains(t, opOut, "t-foreign", "anti-vacuous: the operator sees every project's tasks")

	f.assertRefused(t, "/v1/RemoveTask", `{"id":"t-foreign"}`, "another project's task")
	f.assertRefused(t, "/v1/RemoveTask", `{"id":"no-such-task"}`, "a task that does not exist")
	// ONE answer for both: the id space is not an existence oracle.
	_, a := f.call(t, f.secret, "/v1/RemoveTask", `{"id":"t-foreign"}`)
	_, b := f.call(t, f.secret, "/v1/RemoveTask", `{"id":"no-such-task"}`)
	assert.Equal(t, a, b)
	still, gerr := task.GetTask("t-foreign")
	require.NoError(t, gerr, "a refused removal must leave the other project's task")
	assert.NotNil(t, still)
	// The project's own watch task is the caller's to remove — parity.
	code, out = f.call(t, f.secret, "/v1/RemoveTask", `{"id":"t-watch"}`)
	assert.Equal(t, http.StatusOK, code, out)
	_, gerr = task.GetTask("t-watch")
	assert.Error(t, gerr, "the project's watch task was removed")
}

// A session outside the credential's scope and one that does not exist are the
// same refusal, byte for byte: no existence oracle across projects, for
// SendPrompt, ArchiveSession and AddTask alike.
func TestSandboxScope_OutOfScopeAndNonexistentAreIndistinguishable(t *testing.T) {
	f := newScopeFixture(t)
	for _, tc := range []struct{ route, tmpl string }{
		{"/v1/SendPrompt", `{"prompt":"hi","title":"%s"}`},
		{"/v1/ArchiveSession", `{"title":"%s"}`},
		{"/v1/KillSession", `{"title":"%s"}`},
		{"/v1/RestoreSession", `{"title":"%s"}`},
	} {
		var bodies []string
		for _, title := range []string{"foreign", "does-not-exist", "also-foreign"} {
			code, out := f.call(t, f.secret, tc.route, fmt.Sprintf(tc.tmpl, title))
			assert.Contains(t, out, scopeRefusal, "%s %s", tc.route, title)
			assert.NotContains(t, out, "not found", "%s %s must not say whether the session exists", tc.route, title)
			bodies = append(bodies, fmt.Sprintf("%d %s", code, out))
		}
		assert.Equal(t, bodies[0], bodies[1], "%s: another project's session vs nonexistent", tc.route)
		assert.Equal(t, bodies[0], bodies[2], "%s: out-of-scope names are one refusal", tc.route)
	}
}

func TestSandboxScope_DeniedRoutesNeverReachAHandler(t *testing.T) {
	f := newScopeFixture(t)
	for _, path := range []string{
		"/v1/GetConfig", "/v1/SetConfigValue", "/v1/ListAccounts", "/v1/RegisterAccount", "/v1/AccountLogin",
		"/v1/ListProjects", "/v1/ListDirectory", "/v1/RegisterProject", "/v1/DeleteProject",
		"/v1/StartProposal", "/v1/QuotaReport", "/v1/ResetPushTrust",
	} {
		code, _ := f.call(t, f.secret, path, `{}`)
		assert.Equalf(t, http.StatusUnauthorized, code, "%s must be refused at the gate for a sandbox credential", path)
	}
}

// The operator's own authority is untouched by the scoping.
func TestSandboxScope_OperatorIsNotNarrowed(t *testing.T) {
	f := newScopeFixture(t)
	code, out := f.call(t, "operator-token", "/v1/SendPrompt", `{"prompt":"hi","id":"`+f.other.ID+`"}`)
	assert.NotContains(t, out, scopeRefusal, "the operator may address any project's session (status %d)", code)
}

// A sandbox-owned task delivers through the same machinery as any task
// (#5571 parity): the target resolves in the task's own project at delivery
// time, a send into it goes through the generic path, and a sandbox-specific
// refusal never appears. The task's provenance — which sandbox session owned
// it — still rides the delivery so an auto-created target records its creator.
func TestSandboxTaskDeliversLikeAnyTask(t *testing.T) {
	f := newScopeFixture(t)

	// The targeted path: the request the daemon's delivery RPC receives carries
	// the task's owner as provenance and resolves the title in the task's repo.
	var delivered DeliverPromptRequest
	prev := deliverPromptForTask
	deliverPromptForTask = func(req DeliverPromptRequest) (taskPromptDeliveryResult, error) {
		delivered = req
		return taskPromptDeliveryResult{status: "sent", deliveryStatus: session.PromptDelivered}, nil
	}
	t.Cleanup(func() { deliverPromptForTask = prev })

	tk := &task.Task{ID: "t1", SandboxOwner: f.me.ID, ProjectPath: f.me.Path, RepoID: f.repoA, TargetSession: "peer"}
	status, _, err := deliverTaskPromptRun(tk, "p", false, new(task.RunKey))
	require.NoError(t, err)
	assert.Equal(t, "sent", status)
	assert.Equal(t, f.me.ID, delivered.SandboxOwner, "the task's owner rides the delivery as provenance")
	assert.Equal(t, "peer", delivered.Title)
	assert.Equal(t, f.me.Path, delivered.RepoPath, "the delivery resolves in the task's project")
	assert.Equal(t, f.repoA, delivered.TaskRepoID)

	// The in-manager path: a send into an existing project session carries no
	// scope refusal — the generic delivery machinery answers (the send itself
	// may fail on the fixture's fake pane, just not with a sandbox refusal).
	_, _, _, _, err = f.mgr.deliverPromptWithOutcome(DeliverPromptRequest{
		Title: "peer", RepoPath: f.me.Path, Prompt: "x", TaskOrigin: true,
		TaskRepoID: f.repoA, SandboxOwner: f.me.ID,
	})
	if err != nil {
		assert.NotContains(t, err.Error(), scopeRefusal, "a project target is a legal delivery for a sandbox-owned task")
	}
}

// A sandbox-owned task with no target spawns a session per run, exactly as an
// operator's does (#5571 parity) — and the spawned row records the task's
// owner as its creator, the same provenance a sandbox's own create carries.
func TestSandboxTaskWithoutTargetSpawnsAStampedSession(t *testing.T) {
	var captured CreateSessionRequest
	prev := createSessionForTask
	createSessionForTask = func(req CreateSessionRequest) (*session.InstanceData, error) {
		captured = req
		return &session.InstanceData{ID: "spawn-1", Title: req.TitleBase + "-run", CreatedAt: time.Now()}, nil
	}
	t.Cleanup(func() { createSessionForTask = prev })

	tk := &task.Task{ID: "t1", SandboxOwner: "sess-a", ProjectPath: t.TempDir()}
	_, _, err := deliverTaskPromptRun(tk, "p", false, new(task.RunKey))
	require.NoError(t, err)
	assert.Equal(t, "sess-a", captured.CreatedBySandbox, "the spawned session records the task's sandbox owner as its creator")
}

// The provenance is stamped by the daemon from the credential, over anything
// the caller sent: the task lands in the owner's project, owned by the
// caller's session — while every other field is the caller's, as a local
// agent's add carries it (id, trigger shape, target, host, on_complete).
func TestStampSandboxTaskOverwritesCallerProvenance(t *testing.T) {
	proj := sandboxProject{repoID: "r1", path: "/proj"}
	got := stampSandboxTask(task.Task{
		ID: "caller-chosen", Prompt: "p", CronExpr: "0 * * * *", TargetSession: " peer ",
		SandboxOwner: "someone-else", Host: "h1", RepoID: "r-other", ProjectPath: "/elsewhere", OnComplete: "kill",
	}, "sess-a", proj)
	assert.Equal(t, "caller-chosen", got.ID, "the ID is the caller's, as a local agent's is")
	assert.Equal(t, "sess-a", got.SandboxOwner)
	assert.Equal(t, " peer ", got.TargetSession, "the target is the caller's, verbatim")
	assert.Equal(t, "/proj", got.ProjectPath)
	assert.Empty(t, got.RepoID, "the retained identity is re-derived by the store from the stamped path")
	assert.Equal(t, "h1", got.Host)
	assert.Equal(t, "kill", got.OnComplete)
}

func TestSandboxSafeTaskWithholdsHostState(t *testing.T) {
	full := task.Task{
		ID: "t", Name: "n", Prompt: "p", CronExpr: "0 * * * *", TargetSession: "peer", Enabled: true,
		WatchCmd: "./w.sh", OnComplete: "kill", Host: "h1", ProjectPath: "/host/proj", RepoID: "r1",
		Program: "claude", SandboxOwner: "sess-a", MaxConcurrentRuns: 3, AddedBy: "sess-b",
	}
	got := sandboxSafeTask(full)
	assert.Equal(t, "t", got.ID)
	assert.Equal(t, "peer", got.TargetSession)
	assert.Empty(t, got.ProjectPath, "the daemon's path stays withheld")
	assert.Empty(t, got.RepoID, "the retained project identity stays withheld")
	assert.Empty(t, got.SandboxOwner, "the internal provenance stays withheld")
	// Parity: the task's own fields survive — the same shape a local agent's
	// `af tasks list` returns.
	assert.Equal(t, "./w.sh", got.WatchCmd)
	assert.Equal(t, "h1", got.Host)
	assert.Equal(t, "claude", got.Program)
	assert.Equal(t, "kill", got.OnComplete)
	assert.Equal(t, "sess-b", got.AddedBy)
	assert.Equal(t, 3, got.MaxConcurrentRuns)
}

// A sandbox addition can never create, replace or shadow a task it does not
// own (Codex P1 on #5823): the caller's own ID is honored — parity — and the
// store refuses a duplicate atomically under the tasks-file lock, so even a
// deliberate collision leaves the operator's task exactly as it was.
func TestSandboxAddNeverShadowsAnOperatorTask(t *testing.T) {
	f := newScopeFixture(t)
	op := task.Task{
		ID: "op-watch", Prompt: "operator prompt", WatchCmd: "./operator-watch.sh",
		ProjectPath: f.me.Path, RepoID: f.repoB, Enabled: false,
	}
	require.NoError(t, task.AddTask(op))
	before, err := task.GetTask("op-watch")
	require.NoError(t, err)

	proj := sandboxProject{repoID: f.repoA, path: f.me.Path}

	// A fresh ID lands stamped to the caller's project and owner — the owner is
	// the daemon-stamped one, so the write goes through AddTaskChecked the way
	// the scoped route's does.
	fresh := stampSandboxTask(task.Task{ID: "sandbox-new", Prompt: "sandbox prompt", CronExpr: "0 * * * *", TargetSession: "peer"}, f.me.ID, proj)
	_, err = task.AddTaskChecked(fresh, task.ActorCLI, nil, f.me.ID, "")
	require.NoError(t, err)
	stored, err := task.GetTask("sandbox-new")
	require.NoError(t, err)
	assert.Equal(t, f.me.ID, stored.SandboxOwner)

	// A colliding ID is refused by the store itself: the caller's ID is
	// honored, but "honored" means "the same ID, not the same row".
	forced := stampSandboxTask(task.Task{ID: "op-watch", Prompt: "sandbox prompt", CronExpr: "0 * * * *", TargetSession: "peer"}, f.me.ID, proj)
	assert.Equal(t, "op-watch", forced.ID)
	_, err = task.AddTaskChecked(forced, task.ActorCLI, nil, f.me.ID, "")
	require.Error(t, err)
	assert.ErrorIs(t, err, task.ErrTaskIDExists)

	after, err := task.GetTask("op-watch")
	require.NoError(t, err)
	assert.Equal(t, before.WatchCmd, after.WatchCmd, "the operator's watch task must be untouched")
	assert.Equal(t, before.Prompt, after.Prompt)
	assert.Equal(t, before.RepoID, after.RepoID)
	assert.Empty(t, after.SandboxOwner, "the operator's task must not gain sandbox provenance")

	all, err := task.LoadTasks()
	require.NoError(t, err)
	count := 0
	for _, tk := range all {
		if tk.ID == "op-watch" {
			count++
		}
	}
	assert.Equal(t, 1, count, "exactly one task owns the id")
}

// An operator-authored task rewritten by a sandbox keeps honest spawn
// provenance (Codex P1 on the rewrite path): an executable edit — a new
// prompt, a cleared target — makes the sandbox the creator of whatever the
// task then spawns, so a hook-backend project's licence verdict applies to it
// exactly as a direct create's does. Left at the row's original owner, the
// spawned session would record operator-created and launder a credentialed
// hook create an ineligible caller is refused outright. Metadata edits keep
// the original author: they change no launchable content.
func TestSandboxUpdateTaskRestampsOwnerOnExecutableEdits(t *testing.T) {
	f := newScopeFixture(t)
	f.useScheduler()
	require.NoError(t, task.AddTask(task.Task{
		ID: "t-op", Prompt: "operator prompt", CronExpr: "0 * * * *", ProjectPath: f.me.Path, RepoID: f.repoA,
	}))

	update := func(body string) *task.Task {
		code, out := f.call(t, f.secret, "/v1/UpdateTask", body)
		require.Equal(t, http.StatusOK, code, out)
		stored, err := task.GetTask("t-op")
		require.NoError(t, err)
		return stored
	}

	stored := update(`{"id":"t-op","update":{"name":"renamed","cron_expr":"5 * * * *","enabled":true}}`)
	assert.Empty(t, stored.SandboxOwner, "metadata edits keep the operator's authorship")

	stored = update(`{"id":"t-op","update":{"prompt":"sandbox prompt"}}`)
	assert.Equal(t, f.me.ID, stored.SandboxOwner,
		"the executable edit re-stamps the task's spawn provenance to the caller")
	assert.Equal(t, "sandbox prompt", stored.Prompt)

	stored = update(`{"id":"t-op","update":{"target_session":""}}`)
	assert.Equal(t, f.me.ID, stored.SandboxOwner,
		"clearing the target — turning delivery into spawn-per-run — is executable too")
}

// A send the scoped route authorized is still pinned to the authorized ID:
// sandboxSessionGuard re-verifies under the send's op lock that the instance it
// is about to type into is the one the authorization resolved — a session
// replaced under the same title between the check and the send is never
// reached (Codex P1 on #5823, daemon/delivery.go).
func TestSandboxSendStaysPinnedToTheAuthorizedSessionID(t *testing.T) {
	f := newScopeFixture(t)
	guard := f.mgr.sandboxSessionGuard(f.peer.ID, f.repoA)
	require.NoError(t, guard(f.peer, f.repoA), "anti-vacuous: the authorized session passes its own guard")

	// B takes the title "peer" in the same project; A is gone from the map.
	b, err := session.NewInstance(session.InstanceOptions{Title: "peer", Path: f.me.Path, Program: "claude"})
	require.NoError(t, err)
	b.SetStartedForTest(true)
	b.SetStatusForTest(session.Ready)
	f.mgr.mu.Lock()
	f.mgr.instances[daemonInstanceKey(f.repoA, "peer")] = b
	f.mgr.mu.Unlock()
	require.NotEqual(t, f.peer.ID, b.ID)

	// The guard refuses B outright.
	err = guard(b, f.repoA)
	require.Error(t, err)
	assert.ErrorIs(t, err, errSandboxOutOfScope)

	// And the send, addressed by A's ID with the guard, never resolves the title
	// to B: it is skipped with the not-delivered marker.
	_, err = f.mgr.sendPromptGuarded(SendPromptRequest{
		ID: f.peer.ID, Title: "peer", RepoID: f.repoA, Prompt: "x", TaskOrigin: true,
	}, guard)
	require.Error(t, err)
	assert.Contains(t, err.Error(), notDeliveredMarker)

	// A resolution in another project is refused too.
	assert.ErrorIs(t, guard(f.peer, f.repoB), errSandboxOutOfScope)
}

// TestSandboxScope_AddTaskClearsForgedSandboxOwner is the end-to-end regression
// for the sandbox_owner forgery (#5571 W3.5): AddTaskRequest carries a whole
// task.Task, so a client can populate sandbox_owner. resetStoreOwnedFields
// clears it and AddTaskChecked re-stamps the daemon's own value from the
// credential. An operator's forged value never reaches disk, and a sandbox
// credential that forges another session as owner is stored under its own.
func TestSandboxScope_AddTaskClearsForgedSandboxOwner(t *testing.T) {
	f := newScopeFixture(t)
	f.useScheduler()
	addTask := func(taskJSON string) string { return `{"task":` + taskJSON + `}` }

	// --- operator path: a forged sandbox_owner is cleared -------------------
	//
	// An operator can reach /v1/AddTask with any token-bearing client. Without
	// the fix, a forged sandbox_owner survives the create and the disk write,
	// making the daemon treat an operator task as sandbox-created: runs are
	// refused forever for per-run-session tasks, and deliveries are gated
	// against the attacker-chosen owner.
	code, out := f.call(t, "operator-token", "/v1/AddTask", addTask(
		`{"id":"forged-op","prompt":"p","cron_expr":"0 * * * *","project_path":"`+
			f.me.Path+`","program":"claude","enabled":true,"sandbox_owner":"attacker-session-id"}`))
	require.Equal(t, http.StatusOK, code, out)

	stored, err := task.GetTask("forged-op")
	require.NoError(t, err)
	assert.Empty(t, stored.SandboxOwner,
		"a client-supplied sandbox_owner must not survive the create on the operator path")

	// --- sandbox path: a forged owner is replaced by the credential's --------
	//
	// The body names the peer, a real session in the same project, as the
	// owner. resetStoreOwnedFields clears that, and AddTaskChecked stamps the
	// owner s.addTask reads from the authenticated credential (f.me).
	code, out = f.call(t, f.secret, "/v1/AddTask", addTask(
		`{"id":"t-forged","prompt":"p","cron_expr":"0 * * * *","target_session":"peer","sandbox_owner":"`+f.peer.ID+`"}`))
	require.Equal(t, http.StatusOK, code, out)
	var env struct {
		Data AddTaskResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &env))
	require.NotNil(t, env.Data.Task, "the sandbox create returned a task")
	require.Equal(t, "t-forged", env.Data.Task.ID, "the caller's id is honored, as a local agent's is")

	stored, err = task.GetTask("t-forged")
	require.NoError(t, err)
	assert.Equal(t, f.me.ID, stored.SandboxOwner,
		"the stored owner is the credential's own session, not the forged peer")
	// sandboxSafeTask projects the response to a sandbox credential, and it
	// withholds SandboxOwner entirely: the caller sees neither owner.
	assert.Empty(t, env.Data.Task.SandboxOwner,
		"the sandbox-safe projection withholds SandboxOwner from the response")
}
