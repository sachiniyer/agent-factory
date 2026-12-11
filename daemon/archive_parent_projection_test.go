package daemon

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// registerArchivableChild is registerArchivable for a session that has a parent:
// the child carries the durable ParentID the daemon's create path stamps, and
// the projection under test resolves it to the parent's TITLE at read time.
// It does NOT seed its own disk record — the caller must write a combined disk
// seed that includes every registered title, so refreshLocked (called by
// resolveActionSession during archive) does not drop in-memory instances whose
// disk record was overwritten by a single-record seedDiskInstance call.
func registerArchivableChild(t *testing.T, m *Manager, repoID, repoPath, title, parentID string) (*session.Instance, string) {
	t.Helper()
	wtPath := filepath.Join(filepath.Dir(repoPath), "wt-"+sanitizeArchiveTitle(title))
	branch := "af/" + sanitizeArchiveTitle(title)
	out, err := exec.Command("git", "-C", repoPath, "worktree", "add", "-b", branch, wtPath).CombinedOutput()
	require.NoError(t, err, string(out))

	gw, err := sessiongit.NewGitWorktreeFromStorage(repoPath, wtPath, title, branch, "", false, true)
	require.NoError(t, err)

	inst, err := session.NewInstance(session.InstanceOptions{
		Title:    title,
		Path:     repoPath,
		Program:  "claude",
		ParentID: parentID,
	})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	inst.SetGitWorktreeForTest(gw)
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Ready)

	m.mu.Lock()
	m.instances[daemonInstanceKey(repoID, title)] = inst
	m.mu.Unlock()
	return inst, wtPath
}

// seedDiskInstances writes multiple titles' disk records in ONE instances.json,
// so refreshLocked preserves every in-memory instance whose disk row exists
// (seedDiskInstance writes a single-record file, so calling it for two titles
// drops the first's record and the refresh drops the first from m.instances).
func seedDiskInstances(t *testing.T, repoID, repoPath string, titles ...string) {
	t.Helper()
	rows := make([]session.InstanceData, len(titles))
	for i, title := range titles {
		rows[i] = session.InstanceData{Title: title, Path: repoPath, Status: session.Running}
	}
	seeded, err := json.Marshal(rows)
	require.NoError(t, err)
	require.NoError(t, config.LoadState().SaveInstances(repoID, seeded))
}

// TestArchiveSessionFillsParentTreeProjectionOnResponseAndEvent pins the
// contract that `af sessions archive` prints the record "the way `af sessions
// get` does" (#8260/#8263): the archive response row and the EventSessionArchived
// payload both carry the resolved parent TITLE (not just the durable parent_id)
// and the effective `report_to` default, so a parented child does not show a
// parentless tree on the one surface whose documented contract is to match
// get/list. Before the fix the archive path called ToInstanceData without
// FillTreeFields, so `parent` stayed "" (dropped by omitempty on the wire) and
// the event consumer reconciled a row whose tree projection was silently lost
// until the next snapshot.
func TestArchiveSessionFillsParentTreeProjectionOnResponseAndEvent(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	parent, _ := registerArchivable(t, manager, repoID, repoPath, "tree-parent")
	child, _ := registerArchivableChild(t, manager, repoID, repoPath, "tree-child", parent.ID)
	// Write a combined disk seed so refreshLocked (inside resolveActionSession)
	// preserves both in-memory instances rather than dropping the parent whose
	// single-record seed was overwritten.
	seedDiskInstances(t, repoID, repoPath, "tree-parent", "tree-child")

	_, events := manager.events.subscribe()

	_, archived, err := manager.ArchiveSession(ArchiveSessionRequest{Title: "tree-child", RepoID: repoID})
	require.NoError(t, err)

	// The returned row — which ArchiveSession narrows via ForClients — must
	// carry the resolved parent title and the effective report_to default,
	// the same projection get/list would show.
	assert.Equal(t, parent.ID, archived.ParentID, "durable parent_id survives")
	assert.Equal(t, "tree-parent", archived.Parent,
		"the archive response row resolves parent to the parent's title")
	assert.Equal(t, "tree-parent", archived.ReportTo,
		"the archive response row stamps the effective report_to (parent's title for a pre-field child)")

	// The EventSessionArchived payload must agree with the response row so an
	// event consumer reconciling the upsert sees the same tree projection.
	ev := drainNextSessionEvent(t, events, agentproto.EventSessionArchived)
	assert.Equal(t, parent.ID, ev.ParentID)
	assert.Equal(t, "tree-parent", ev.Parent,
		"the archive event payload resolves parent to the parent's title")
	assert.Equal(t, "tree-parent", ev.ReportTo,
		"the archive event payload stamps the effective report_to")
	assert.Equal(t, archived.Parent, ev.Parent,
		"response row and event payload agree on parent")
	assert.Equal(t, archived.ReportTo, ev.ReportTo,
		"response row and event payload agree on report_to")

	// The snapshot for the very same row must match — the archive response does
	// not drift from what `af sessions get`/`af sessions list` show.
	rows, _ := manager.SnapshotWithSkipped(repoID)
	var snapRow session.InstanceData
	for _, r := range rows {
		if r.ID == child.ID {
			snapRow = r
		}
	}
	require.Equal(t, child.ID, snapRow.ID, "archived child is in the snapshot")
	assert.Equal(t, archived.Parent, snapRow.Parent,
		"archive response and snapshot agree on parent")
	assert.Equal(t, archived.ReportTo, snapRow.ReportTo,
		"archive response and snapshot agree on report_to")
}

// TestArchiveSessionFillsEmptyParentForTopLevel pins that a top-level session
// (no parent) archives with an empty `parent` and the default `report_to` =
// "human" — the fill must not invent a parent that never existed. It is the
// complement to TestArchiveSessionFillsParentTreeProjectionOnResponseAndEvent:
// a live parent fills the title; no parent fills "human".
func TestArchiveSessionFillsEmptyParentForTopLevel(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	_, _ = registerArchivable(t, manager, repoID, repoPath, "top-session")

	_, events := manager.events.subscribe()

	_, archived, err := manager.ArchiveSession(ArchiveSessionRequest{Title: "top-session", RepoID: repoID})
	require.NoError(t, err)

	assert.Empty(t, archived.Parent, "a top-level session archives with no parent title")
	assert.Equal(t, "human", archived.ReportTo,
		"a top-level session's effective report_to defaults to human")

	ev := drainNextSessionEvent(t, events, agentproto.EventSessionArchived)
	assert.Empty(t, ev.Parent, "the archive event payload has no parent for a top-level session")
	assert.Equal(t, "human", ev.ReportTo,
		"the archive event payload defaults report_to to human for a top-level session")
}

// TestArchiveSessionFillsEmptyParentWhenParentIsGone pins that archiving a
// parented child whose parent has already been removed from the manager shows
// an EMPTY parent — the honest answer for a dead parent — not a stale title.
// FillTreeFields resolves against the manager's current row set, and a parent
// that no longer has a row in m.instances is simply absent from the index.
func TestArchiveSessionFillsEmptyParentWhenParentIsGone(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	parent, _ := registerArchivable(t, manager, repoID, repoPath, "gone-parent")
	registerArchivableChild(t, manager, repoID, repoPath, "orphan-child", parent.ID)
	seedDiskInstances(t, repoID, repoPath, "gone-parent", "orphan-child")

	// Remove the parent from the manager (as a kill would), so the id→title
	// index cannot resolve it. Also drop it from the disk seed so refreshLocked
	// does not resurrect it.
	manager.mu.Lock()
	delete(manager.instances, daemonInstanceKey(repoID, "gone-parent"))
	manager.mu.Unlock()
	seedDiskInstances(t, repoID, repoPath, "orphan-child")

	_, archived, err := manager.ArchiveSession(ArchiveSessionRequest{Title: "orphan-child", RepoID: repoID})
	require.NoError(t, err)

	assert.Equal(t, parent.ID, archived.ParentID, "the durable parent_id is preserved")
	assert.Empty(t, archived.Parent,
		"a gone parent projects empty — no stale title is resolved")
	assert.Equal(t, "human", archived.ReportTo,
		"a child whose parent is gone defaults report_to to human")
}
