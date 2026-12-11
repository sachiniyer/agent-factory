package daemon

// Tests for the session-tree dispatch record (#8235 PR 3): parent_id stamped
// from the creator's identity — the pane session claim, the task's added_by,
// the sandbox credential's owner — report_to defaulted from it, and the
// --parent / --report-to overrides' documented refusals (api.md "Errors":
// a cycle or a cross-project name is 2 / 409, an unknown name 2 / 404).

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dispatchFixture is the minimal Manager a dispatch resolution needs: the
// tracked-row map the claim and parent resolvers read and the pending-create
// set, over a fresh AF home so every disk fallback reads empty.
func dispatchFixture(t *testing.T) (*Manager, *config.RepoContext) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	m := &Manager{
		instances:      map[string]*session.Instance{},
		pendingCreates: map[string]session.InstanceData{},
	}
	return m, &config.RepoContext{ID: "repoA", Root: "/repoA", IdentityRoot: "/repoA"}
}

// seedDispatchSession registers a tracked row. A repo with no instances.json
// on disk is a repo the loader does not enumerate, so the row survives
// resolveActionSession's refresh via the vanished-repo preservation exactly
// as a real daemon's row does.
func seedDispatchSession(m *Manager, repoID, id, title string) {
	m.instances[daemonInstanceKey(repoID, title)] = &session.Instance{ID: id, Title: title, Path: "/" + repoID}
}

func mailErrorStatus(t *testing.T, err error) int {
	t.Helper()
	var me *mailError
	require.ErrorAs(t, err, &me)
	return me.HTTPStatus()
}

// A create with no session claim, no task, and no overrides is top-level:
// the operator's own create stamps no parent and reports to human.
func TestResolveCreateDispatchSessionlessCreateIsTopLevel(t *testing.T) {
	m, repo := dispatchFixture(t)
	d, err := m.resolveCreateDispatch(CreateSessionRequest{}, repo, "lone", "new-id-1")
	require.NoError(t, err)
	assert.Empty(t, d.parentID)
	assert.Empty(t, d.parentTitle)
	assert.Equal(t, "human", d.reportTo, "a top-level session's completion mail reports to the operator")
}

// A create run inside another session's pane stamps that session — resolved
// by stable id like a mail sender, never trusted from the client's bytes —
// and report_to defaults to the parent's title.
func TestResolveCreateDispatchClaimStampsParent(t *testing.T) {
	m, repo := dispatchFixture(t)
	seedDispatchSession(m, repo.ID, "caller-id", "caller")
	d, err := m.resolveCreateDispatch(
		CreateSessionRequest{SessionID: "caller-id"}, repo, "child", "new-id-1")
	require.NoError(t, err)
	assert.Equal(t, "caller-id", d.parentID)
	assert.Equal(t, "caller", d.parentTitle)
	assert.Equal(t, "caller", d.reportTo, "report_to defaults to the parent's title")
}

// A claim that resolves in ANOTHER project cannot parent — the tree cannot
// span projects — so the create lands top-level rather than refusing: a pane
// in project A creating into project B is a legitimate top-level shape.
func TestResolveCreateDispatchClaimInAnotherProjectStaysTopLevel(t *testing.T) {
	m, repo := dispatchFixture(t)
	seedDispatchSession(m, "repoB", "caller-id", "caller")
	d, err := m.resolveCreateDispatch(
		CreateSessionRequest{SessionID: "caller-id"}, repo, "child", "new-id-1")
	require.NoError(t, err)
	assert.Empty(t, d.parentID)
	assert.Equal(t, "human", d.reportTo)
}

// A claim that resolves nowhere refuses the whole create — a pane-side
// caller must never silently become the operator (PR 2's rule).
func TestResolveCreateDispatchUnresolvedClaimRefuses(t *testing.T) {
	m, repo := dispatchFixture(t)
	_, err := m.resolveCreateDispatch(
		CreateSessionRequest{SessionID: "ghost-id"}, repo, "child", "new-id-1")
	require.Error(t, err)
	assert.ErrorContains(t, err, CreateCallerMissLead)
	assert.Equal(t, http.StatusNotFound, mailErrorStatus(t, err))
}

// --parent none forces top-level even when a claim would stamp one.
func TestResolveCreateDispatchParentNoneForcesTopLevel(t *testing.T) {
	m, repo := dispatchFixture(t)
	seedDispatchSession(m, repo.ID, "caller-id", "caller")
	d, err := m.resolveCreateDispatch(
		CreateSessionRequest{SessionID: "caller-id", Parent: "none"}, repo, "child", "new-id-1")
	require.NoError(t, err)
	assert.Empty(t, d.parentID)
	assert.Equal(t, "human", d.reportTo)
}

// An explicit --parent resolves by title inside the new session's project
// and stamps the parent's STABLE id (titles are reused after a kill; the id
// is what the read-time projection resolves).
func TestResolveCreateDispatchExplicitParent(t *testing.T) {
	m, repo := dispatchFixture(t)
	seedDispatchSession(m, repo.ID, "maker-id", "maker")
	d, err := m.resolveCreateDispatch(
		CreateSessionRequest{Parent: "maker"}, repo, "child", "new-id-1")
	require.NoError(t, err)
	assert.Equal(t, "maker-id", d.parentID)
	assert.Equal(t, "maker", d.parentTitle)
	assert.Equal(t, "maker", d.reportTo)
}

// Naming the session being created is the only self-cycle reachable at
// create time — the new id is fresh — and it is the documented 409 refusal.
func TestResolveCreateDispatchSelfParentRefused(t *testing.T) {
	m, repo := dispatchFixture(t)
	_, err := m.resolveCreateDispatch(
		CreateSessionRequest{Parent: "child"}, repo, "child", "new-id-1")
	require.Error(t, err)
	assert.ErrorContains(t, err, CreateParentCycleLead)
	assert.Equal(t, http.StatusConflict, mailErrorStatus(t, err))
}

// --parent naming a session in ANOTHER project is the cross-project refusal:
// 409, and the message names the other project so the operator can act.
func TestResolveCreateDispatchCrossProjectParentRefused(t *testing.T) {
	m, repo := dispatchFixture(t)
	seedDispatchSession(m, "repoB", "maker-id", "maker")
	_, err := m.resolveCreateDispatch(
		CreateSessionRequest{Parent: "maker"}, repo, "child", "new-id-1")
	require.Error(t, err)
	assert.ErrorContains(t, err, CreateParentForeignLead)
	assert.ErrorContains(t, err, "/repoB", "the refusal names where the title actually lives")
	assert.Equal(t, http.StatusConflict, mailErrorStatus(t, err))
}

// --parent naming nothing anywhere is the unknown-recipient refusal: 404.
func TestResolveCreateDispatchUnknownParentRefused(t *testing.T) {
	m, repo := dispatchFixture(t)
	_, err := m.resolveCreateDispatch(
		CreateSessionRequest{Parent: "nobody"}, repo, "child", "new-id-1")
	require.Error(t, err)
	assert.ErrorContains(t, err, CreateParentMissLead)
	assert.Equal(t, http.StatusNotFound, mailErrorStatus(t, err))
}

// A sandbox credential cannot probe titles outside its project: the same
// --parent that earns an operator the cross-project 409 earns it the plain
// 404 miss — the status cannot distinguish "in another project" from
// "nowhere", matching authorizeSandboxSession's uniform out-of-scope
// refusal (Codex review on #8253).
func TestResolveCreateDispatchSandboxParentForeignIsUniformMiss(t *testing.T) {
	m, repo := dispatchFixture(t)
	seedDispatchSession(m, "repoB", "maker-id", "maker")
	req := CreateSessionRequest{Parent: "maker"}
	req.CreatedBySandbox = "owner-id"
	_, err := m.resolveCreateDispatch(req, repo, "child", "new-id-1")
	require.Error(t, err)
	assert.ErrorContains(t, err, CreateParentMissLead)
	assert.NotContains(t, err.Error(), "another project")
	assert.Equal(t, http.StatusNotFound, mailErrorStatus(t, err))
}

// A task-spawned session's parent is the session that ADDED the task —
// recorded as added_by when the task was written — resolved inside the
// spawn's own project.
func TestResolveCreateDispatchTaskSpawnParentsUnderAdder(t *testing.T) {
	m, repo := dispatchFixture(t)
	seedDispatchSession(m, repo.ID, "adder-id", "adder")
	_, err := task.AddTaskChecked(task.Task{
		ID: "task0001", Name: "n", Prompt: "p", ProjectPath: "/repoA",
	}, task.ActorCLI, nil, "", "adder-id")
	require.NoError(t, err)
	d, err := m.resolveCreateDispatch(
		CreateSessionRequest{TaskID: "task0001"}, repo, "child", "new-id-1")
	require.NoError(t, err)
	assert.Equal(t, "adder-id", d.parentID)
	assert.Equal(t, "adder", d.parentTitle)
	assert.Equal(t, "adder", d.reportTo)
}

// An operator-added task yields no parent: the adder's session id is the
// only provenance the tree accepts, and an empty record stamps nothing.
func TestResolveCreateDispatchOperatorTaskStaysTopLevel(t *testing.T) {
	m, repo := dispatchFixture(t)
	_, err := task.AddTaskChecked(task.Task{
		ID: "task0002", Name: "n", Prompt: "p", ProjectPath: "/repoA",
	}, task.ActorCLI, nil, "", "")
	require.NoError(t, err)
	d, err := m.resolveCreateDispatch(
		CreateSessionRequest{TaskID: "task0002"}, repo, "child", "new-id-1")
	require.NoError(t, err)
	assert.Empty(t, d.parentID)
	assert.Equal(t, "human", d.reportTo)
}

// A sandbox create's parent is the session its callback credential is bound
// to — the credential IS the claim, so no resolution is needed beyond the
// project check.
func TestResolveCreateDispatchSandboxCreateParentsUnderOwner(t *testing.T) {
	m, repo := dispatchFixture(t)
	seedDispatchSession(m, repo.ID, "owner-id", "owner")
	req := CreateSessionRequest{}
	req.CreatedBySandbox = "owner-id"
	d, err := m.resolveCreateDispatch(req, repo, "child", "new-id-1")
	require.NoError(t, err)
	assert.Equal(t, "owner-id", d.parentID)
	assert.Equal(t, "owner", d.reportTo)
}

// --report-to overrides the default; it validates against the recipient
// rules a send's `to` already enforces — grammar first, then existence for a
// session-shaped name, "human" always deliverable.
func TestResolveCreateDispatchReportToOverrideAndValidation(t *testing.T) {
	m, repo := dispatchFixture(t)
	seedDispatchSession(m, repo.ID, "sib-id", "sibling")

	d, err := m.resolveCreateDispatch(
		CreateSessionRequest{ReportTo: "sibling"}, repo, "child", "new-id-1")
	require.NoError(t, err)
	assert.Equal(t, "sibling", d.reportTo)

	d, err = m.resolveCreateDispatch(
		CreateSessionRequest{ReportTo: "human"}, repo, "child", "new-id-1")
	require.NoError(t, err)
	assert.Equal(t, "human", d.reportTo)

	// An override beats the stamped default.
	d, err = m.resolveCreateDispatch(
		CreateSessionRequest{Parent: "sibling", ReportTo: "human"}, repo, "child", "new-id-1")
	require.NoError(t, err)
	assert.Equal(t, "sib-id", d.parentID)
	assert.Equal(t, "human", d.reportTo)

	_, err = m.resolveCreateDispatch(
		CreateSessionRequest{ReportTo: "nobody"}, repo, "child", "new-id-1")
	require.Error(t, err)
	assert.ErrorContains(t, err, CreateReportToLead)
	assert.Equal(t, http.StatusNotFound, mailErrorStatus(t, err))

	// A sender-only address fails the grammar, not the existence check.
	_, err = m.resolveCreateDispatch(
		CreateSessionRequest{ReportTo: "task:abc"}, repo, "child", "new-id-1")
	require.Error(t, err)
	assert.ErrorContains(t, err, CreateReportToLead)
	assert.Equal(t, http.StatusBadRequest, mailErrorStatus(t, err))
}

// A parent persisted only on disk — an archived row refresh skipped — still
// parents: the stamp must name a session in the project, and the persisted
// record is one.
func TestResolveCreateDispatchArchivedParentResolvesFromDisk(t *testing.T) {
	m, repo := dispatchFixture(t)
	raw, err := json.Marshal([]session.InstanceData{{
		ID: "arch-id", Title: "archived", Path: "/repoA",
	}})
	require.NoError(t, err)
	require.NoError(t, config.SaveRepoInstances(repo.ID, raw))
	d, err := m.resolveCreateDispatch(
		CreateSessionRequest{Parent: "archived"}, repo, "child", "new-id-1")
	require.NoError(t, err)
	assert.Equal(t, "arch-id", d.parentID)
	assert.Equal(t, "archived", d.parentTitle)
}

// The snapshot's parent projection: the stored id resolves to the title over
// THIS read's row set — a live parent names it, and once the parent is gone
// (killed, its row dropped) the same row reads empty rather than a stale
// title. Pending rows keep a dispatch-stamped value only when the index
// still knows the id.
func TestSnapshotFillsParentTitleFromRowSet(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	m := &Manager{
		instances:      map[string]*session.Instance{},
		pendingCreates: map[string]session.InstanceData{},
	}
	seedDispatchSession(m, "repoA", "parent-id", "caller")
	m.pendingCreates[daemonInstanceKey("repoA", "child")] = session.InstanceData{
		ID: "child-id", Title: "child", ParentID: "parent-id", ReportTo: "caller",
	}

	rows, _ := m.SnapshotWithSkipped("repoA")
	var child session.InstanceData
	for i := range rows {
		if rows[i].ID == "child-id" {
			child = rows[i]
		}
	}
	require.Equal(t, "child-id", child.ID, "the pending row is in the snapshot")
	assert.Equal(t, "caller", child.Parent, "parent_id resolves to the title")
	assert.Equal(t, "parent-id", child.ParentID)
	assert.Equal(t, "caller", child.ReportTo)

	// The parent is gone (killed): the same row reads empty — the honest
	// answer for a dead parent — while parent_id keeps the durable fact.
	delete(m.instances, daemonInstanceKey("repoA", "caller"))
	rows, _ = m.SnapshotWithSkipped("repoA")
	child = session.InstanceData{}
	for i := range rows {
		if rows[i].ID == "child-id" {
			child = rows[i]
		}
	}
	assert.Empty(t, child.Parent, "a gone parent projects empty")
	assert.Equal(t, "parent-id", child.ParentID)
}
