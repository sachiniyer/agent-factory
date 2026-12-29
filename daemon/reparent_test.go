package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedTreeRows writes the instances' own records — ids and parent links
// included — as the repo's instances.json, so a refresh keeps every one.
func seedTreeRows(t *testing.T, repoID string, insts ...*session.Instance) {
	t.Helper()
	rows := make([]session.InstanceData, len(insts))
	for i, inst := range insts {
		rows[i] = inst.ToInstanceData().ForStorage()
	}
	raw, err := json.Marshal(rows)
	require.NoError(t, err)
	require.NoError(t, config.LoadState().SaveInstances(repoID, raw))
}

// storedRow reads one row's persisted record.
func storedRow(t *testing.T, repoID, id string) session.InstanceData {
	t.Helper()
	rows, err := loadRepoInstanceData(repoID)
	require.NoError(t, err)
	for _, r := range rows {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("no stored row %s", id)
	return session.InstanceData{}
}

func storedParentID(t *testing.T, repoID, id string) string {
	t.Helper()
	return storedRow(t, repoID, id).ParentID
}

// drainSessionEventFor waits for an event of type want about row id.
func drainSessionEventFor(t *testing.T, ch <-chan agentproto.Event, want agentproto.EventType, id string) session.InstanceData {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.Type != want {
				continue
			}
			var data session.InstanceData
			require.NoError(t, json.Unmarshal(ev.Data, &data))
			if data.ID == id {
				return data
			}
		case <-deadline:
			t.Fatalf("no %s event for %s within the deadline", want, id)
			return session.InstanceData{}
		}
	}
}

func requireRefusal(t *testing.T, err error, status int, lead string) {
	t.Helper()
	require.Error(t, err)
	var me *mailError
	require.True(t, errors.As(err, &me), "a typed refusal: %v", err)
	assert.Equal(t, status, me.status)
	assert.Contains(t, err.Error(), lead)
}

// ReparentSession (#8899) moves a session under another of its project or to
// the top layer, durably, announces the moved row with its new shown_under,
// and refuses a cycle, a miss and a request naming no single target.
func TestReparentSessionMovesAndRefuses(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	a, _ := registerArchivable(t, m, repoID, repoPath, "tree-a")
	b, _ := registerArchivable(t, m, repoID, repoPath, "tree-b")
	c, _ := registerArchivableChild(t, m, repoID, repoPath, "tree-c", b.ID)
	seedTreeRows(t, repoID, a, b, c)
	reportTo := storedRow(t, repoID, c.ID).ReportTo
	_, events := m.events.subscribe()

	out, err := m.ReparentSession(ReparentSessionRequest{Title: "tree-c", RepoID: repoID, Parent: "tree-a"}, false)
	require.NoError(t, err)
	assert.Equal(t, a.ID, out.ParentID)
	assert.Equal(t, "tree-a", out.Parent)
	assert.Equal(t, a.ID, out.ShownUnder)
	assert.Equal(t, a.ID, storedParentID(t, repoID, c.ID), "the move is durable")
	ev := drainSessionEventFor(t, events, agentproto.EventSessionUpdated, c.ID)
	assert.Equal(t, a.ID, ev.ShownUnder, "the event carries the new shown_under")

	_, err = m.ReparentSession(ReparentSessionRequest{Title: "tree-a", RepoID: repoID, Parent: "tree-c"}, false)
	requireRefusal(t, err, http.StatusConflict, ReparentCycleLead)
	_, err = m.ReparentSession(ReparentSessionRequest{Title: "tree-c", RepoID: repoID, ParentID: c.ID}, false)
	requireRefusal(t, err, http.StatusConflict, ReparentCycleLead)
	_, err = m.ReparentSession(ReparentSessionRequest{Title: "tree-c", RepoID: repoID, Parent: "nope"}, false)
	requireRefusal(t, err, http.StatusNotFound, ReparentMissLead)
	_, err = m.ReparentSession(ReparentSessionRequest{Title: "tree-c", RepoID: repoID}, false)
	requireRefusal(t, err, http.StatusBadRequest, ReparentTargetLead)
	_, err = m.ReparentSession(ReparentSessionRequest{Title: "tree-c", RepoID: repoID, Parent: "tree-a", Top: true}, false)
	requireRefusal(t, err, http.StatusBadRequest, ReparentTargetLead)
	assert.Equal(t, a.ID, storedParentID(t, repoID, c.ID), "a refusal moves nothing")

	out, err = m.ReparentSession(ReparentSessionRequest{ID: c.ID, Top: true}, false)
	require.NoError(t, err)
	assert.Empty(t, out.ParentID)
	assert.Empty(t, out.ShownUnder)
	assert.Empty(t, storedParentID(t, repoID, c.ID))
	assert.Equal(t, reportTo, storedRow(t, repoID, c.ID).ReportTo, "report_to is never touched")
}

// Deleting a session's record moves its children up one layer, in memory
// and on disk, and announces each with its new place (#8899).
func TestDeleteSessionRecordMovesChildrenUpOneLayer(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	gp, _ := registerArchivable(t, m, repoID, repoPath, "tree-gp")
	p, _ := registerArchivableChild(t, m, repoID, repoPath, "tree-p", gp.ID)
	c, _ := registerArchivableChild(t, m, repoID, repoPath, "tree-c", p.ID)
	seedTreeRows(t, repoID, gp, p, c)
	_, events := m.events.subscribe()

	deleted, err := m.deleteSessionRecord(repoID, "tree-p", p.ID, nil, p.ToInstanceData())
	require.NoError(t, err)
	require.True(t, deleted)

	assert.Equal(t, gp.ID, c.TreeNode().ParentID, "the child takes the deleted row's parent")
	assert.Equal(t, gp.ID, storedParentID(t, repoID, c.ID))
	ev := drainSessionEventFor(t, events, agentproto.EventSessionUpdated, c.ID)
	assert.Equal(t, gp.ID, ev.ParentID)
	assert.Equal(t, gp.ID, ev.ShownUnder)
	assert.Equal(t, "tree-gp", ev.Parent)
}

// Archiving a parent rewrites nothing; its children show under its nearest
// live ancestor, and every open client is told (#8899).
func TestArchiveRegroupsChildrenUnderNearestLiveAncestor(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	gp, _ := registerArchivable(t, m, repoID, repoPath, "tree-gp")
	p, _ := registerArchivableChild(t, m, repoID, repoPath, "tree-p", gp.ID)
	c, _ := registerArchivableChild(t, m, repoID, repoPath, "tree-c", p.ID)
	seedTreeRows(t, repoID, gp, p, c)
	_, events := m.events.subscribe()

	_, _, err := m.ArchiveSession(ArchiveSessionRequest{Title: "tree-p", RepoID: repoID})
	require.NoError(t, err)

	ev := drainSessionEventFor(t, events, agentproto.EventSessionUpdated, c.ID)
	assert.Equal(t, p.ID, ev.ParentID, "archive rewrites no link")
	assert.Equal(t, gp.ID, ev.ShownUnder)
	rows, _ := m.SnapshotWithSkipped(repoID)
	for _, r := range rows {
		if r.ID == c.ID {
			assert.Equal(t, gp.ID, r.ShownUnder)
			assert.Equal(t, "tree-p", r.Parent)
		}
	}
	assert.Equal(t, p.ID, storedParentID(t, repoID, c.ID))
}

// After a restart, a parent whose record refresh cannot restore — known only
// on disk, and so absent from the snapshot — is walked through whether it is
// archived or live: its child shows under the parent's nearest shown
// ancestor, in the snapshot and on an event, and its `parent` still names it
// (#8899 review, #8905 Codex).
func TestShownUnderWalksThroughUnrestorableParentAfterRestart(t *testing.T) {
	for _, parentArchived := range []bool{true, false} {
		t.Run(fmt.Sprintf("parentArchived=%v", parentArchived), func(t *testing.T) {
			m, repoID, repoPath := newStatusTestManager(t)
			prev := fromInstanceDataForRefresh
			fromInstanceDataForRefresh = func(d session.InstanceData, _ *session.RestoreContext) (*session.Instance, error) {
				if d.Title == "tree-p" {
					return nil, fmt.Errorf("simulated materialize failure: worktree gone")
				}
				return session.NewInstance(session.InstanceOptions{ID: d.ID, Title: d.Title, Path: repoPath, Program: "claude", ParentID: d.ParentID})
			}
			t.Cleanup(func() { fromInstanceDataForRefresh = prev })
			_ = captureWarnings(t)

			gpID, pID, cID := session.NewInstanceID(), session.NewInstanceID(), session.NewInstanceID()
			parent := session.InstanceData{ID: pID, Title: "tree-p", Path: repoPath, ParentID: gpID, Status: session.Running}
			if parentArchived {
				parent.Status, parent.Liveness = session.Archived, session.LiveArchived
			}
			raw, err := json.Marshal([]session.InstanceData{
				{ID: gpID, Title: "tree-gp", Path: repoPath, Status: session.Running},
				parent,
				{ID: cID, Title: "tree-c", Path: repoPath, ParentID: pID, Status: session.Running},
			})
			require.NoError(t, err)
			require.NoError(t, config.SaveRepoInstances(repoID, raw))
			require.NoError(t, m.RestoreInstances())

			m.mu.Lock()
			_, parentTracked := m.instances[daemonInstanceKey(repoID, "tree-p")]
			child := m.instances[daemonInstanceKey(repoID, "tree-c")]
			m.mu.Unlock()
			require.False(t, parentTracked, "the parent stays on disk only")
			require.NotNil(t, child)

			rows, _ := m.SnapshotWithSkipped(repoID)
			found := false
			for _, r := range rows {
				require.NotEqual(t, pID, r.ID, "the unloaded parent is not in the snapshot")
				if r.ID == cID {
					found = true
					assert.Equal(t, gpID, r.ShownUnder, "shown_under names a row the snapshot has")
					assert.Equal(t, "tree-p", r.Parent)
				}
			}
			require.True(t, found)

			ev := child.ToInstanceData()
			m.fillTreeProjection(&ev)
			assert.Equal(t, gpID, ev.ShownUnder, "an event about the child agrees with the snapshot")
		})
	}
}

// A cycle walk that stops at its bound proves nothing, so the move is
// refused rather than allowed to close a cycle deeper than the walk sees.
func TestReparentRefusesWhenTheCycleWalkIsInconclusive(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	const depth = createParentWalkLimit + 6
	ids := make([]string, depth)
	rows := make([]session.InstanceData, depth)
	for i := range ids {
		ids[i] = session.NewInstanceID()
	}
	for i := range rows {
		rows[i] = session.InstanceData{ID: ids[i], Title: fmt.Sprintf("deep-%d", i), Path: repoPath, Status: session.Running}
		if i > 0 {
			rows[i].ParentID = ids[i-1]
		}
	}
	raw, err := json.Marshal(rows)
	require.NoError(t, err)
	require.NoError(t, config.SaveRepoInstances(repoID, raw))

	_, err = m.resolveReparentTarget(ReparentSessionRequest{ParentID: ids[depth-1]}, repoID, ids[0], "deep-0", false)
	requireRefusal(t, err, http.StatusConflict, ReparentCycleLead)

	got, err := m.resolveReparentTarget(ReparentSessionRequest{ParentID: ids[2]}, repoID, ids[depth-1], "deep-last", false)
	require.NoError(t, err, "a short chain that ends at the top proves the move safe")
	assert.Equal(t, ids[2], got)
}

// A regroup update for a row no longer tracked is dropped, so it can never
// follow the row's session.killed and bring it back in an open client.
func TestPublishTreeUpdateSkipsAnUntrackedRow(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	gone, err := session.NewInstance(session.InstanceOptions{Title: "gone", Path: repoPath, Program: "claude"})
	require.NoError(t, err)
	kept, _ := registerArchivable(t, m, repoID, repoPath, "kept")
	_, events := m.events.subscribe()

	m.publishTreeUpdate(repoID, gone)
	m.publishTreeUpdate(repoID, kept)

	ev := drainNextSessionEvent(t, events, agentproto.EventSessionUpdated)
	assert.Equal(t, kept.ID, ev.ID, "only the tracked row is announced")
}

// Killing a parent and its child together (#8905 review P2): the child's
// kill built its evidence before the parent's kill moved it up, so the
// evidence still names the killed parent. The grandchild must still land
// under the surviving ancestor, whether the child is tracked (its in-memory
// node) or known only on disk (its stored row, read under the row lock).
func TestKillingParentAndChildTogetherMovesGrandchildToSurvivor(t *testing.T) {
	for _, childTracked := range []bool{true, false} {
		t.Run(fmt.Sprintf("childTracked=%v", childTracked), func(t *testing.T) {
			m, repoID, repoPath := newStatusTestManager(t)
			g, _ := registerArchivable(t, m, repoID, repoPath, "tree-g")
			a, _ := registerArchivableChild(t, m, repoID, repoPath, "tree-a", g.ID)
			b, _ := registerArchivableChild(t, m, repoID, repoPath, "tree-b", a.ID)
			c, _ := registerArchivableChild(t, m, repoID, repoPath, "tree-c", b.ID)
			seedTreeRows(t, repoID, g, a, b, c)

			staleB := b.ToInstanceData()
			require.Equal(t, a.ID, staleB.ParentID)

			deleted, err := m.deleteSessionRecord(repoID, "tree-a", a.ID, nil, a.ToInstanceData())
			require.NoError(t, err)
			require.True(t, deleted)
			m.mu.Lock()
			delete(m.instances, daemonInstanceKey(repoID, "tree-a"))
			if !childTracked {
				delete(m.instances, daemonInstanceKey(repoID, "tree-b"))
			}
			m.mu.Unlock()
			require.Equal(t, g.ID, storedParentID(t, repoID, b.ID), "the first kill moved the child up")

			deleted, err = m.deleteSessionRecord(repoID, "tree-b", b.ID, nil, staleB)
			require.NoError(t, err)
			require.True(t, deleted)

			assert.Equal(t, g.ID, c.TreeNode().ParentID, "the grandchild lands under the survivor, not the killed parent")
			assert.Equal(t, g.ID, storedParentID(t, repoID, c.ID))
		})
	}
}

// A move whose new parent is killed after the target check is refused
// (#8905 review P3): the kill's record delete lands between the move's
// target check and its write, and the move's re-check under the row lock
// finds the record gone.
func TestReparentRefusesATargetKilledDuringTheMove(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	p, _ := registerArchivable(t, m, repoID, repoPath, "tree-p")
	x, _ := registerArchivable(t, m, repoID, repoPath, "tree-x")
	seedTreeRows(t, repoID, p, x)
	storage, err := session.NewStorage(config.LoadState(), repoID)
	require.NoError(t, err)
	testHookReparentAfterResolve = func() {
		// The kill's record delete, landing after the target check passed.
		deleted, derr := storage.DeleteInstanceByStableID("tree-p", p.ID)
		require.NoError(t, derr)
		require.True(t, deleted)
	}
	t.Cleanup(func() { testHookReparentAfterResolve = nil })

	_, err = m.ReparentSession(ReparentSessionRequest{ID: x.ID, ParentID: p.ID}, false)
	requireRefusal(t, err, http.StatusNotFound, ReparentMissLead)
	assert.Contains(t, err.Error(), "removed while the move was in progress", "the re-check refused, not the target check")
	assert.Empty(t, x.TreeNode().ParentID, "a refused move leaves the link alone")
	assert.Empty(t, storedParentID(t, repoID, x.ID))
}

// A child whose create commits while its parent is being killed — after the
// kill built its view, before its last m.mu section — is moved up too, in
// memory and on disk, and a pending entry already settled is left alone
// (#8905 review P2).
func TestKillMovesUpAChildCommittedDuringTheKill(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	g, _ := registerArchivable(t, m, repoID, repoPath, "tree-g")
	p, _ := registerArchivableChild(t, m, repoID, repoPath, "tree-p", g.ID)
	seedTreeRows(t, repoID, g, p)

	var c *session.Instance
	testHookKillBeforeLateRepoint = func() {
		// The child's commit: tracked and appended under m.mu, its settled
		// pending entry still present, all naming the parent being killed.
		c, _ = registerArchivableChild(t, m, repoID, repoPath, "tree-c", p.ID)
		require.NoError(t, appendInstanceData(repoID, c.ToInstanceData()))
		m.mu.Lock()
		m.pendingCreates[daemonInstanceKey(repoID, "tree-c")] = session.InstanceData{ID: c.ID, Title: "tree-c", ParentID: p.ID}
		m.mu.Unlock()
	}
	t.Cleanup(func() { testHookKillBeforeLateRepoint = nil })
	_, events := m.events.subscribe()

	deleted, err := m.deleteSessionRecord(repoID, "tree-p", p.ID, nil, p.ToInstanceData())
	require.NoError(t, err)
	require.True(t, deleted)

	ev := drainSessionEventFor(t, events, agentproto.EventSessionUpdated, c.ID)
	assert.Equal(t, g.ID, ev.ParentID, "the late child's move is announced")
	assert.Equal(t, g.ID, ev.ShownUnder)
	assert.Equal(t, g.ID, c.TreeNode().ParentID, "the late child is moved up in memory")
	assert.Equal(t, g.ID, storedParentID(t, repoID, c.ID), "and on disk")
	m.mu.Lock()
	settled := m.pendingCreates[daemonInstanceKey(repoID, "tree-c")]
	m.mu.Unlock()
	assert.Equal(t, p.ID, settled.ParentID, "a settled pending entry is skipped")
}

// The kill's record delete stays bounded (#1917): a row-write lock held past
// InstanceDeleteLockTimeout returns the retryable lock timeout the kill paths
// already handle, and the record stays.
func TestKillRecordDeleteIsBoundedByTheRowLock(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	p, _ := registerArchivable(t, m, repoID, repoPath, "tree-p")
	seedTreeRows(t, repoID, p)
	prev := session.InstanceDeleteLockTimeout
	session.InstanceDeleteLockTimeout = 200 * time.Millisecond
	t.Cleanup(func() { session.InstanceDeleteLockTimeout = prev })

	rowLock := m.rowWriteLockForRepo(repoID)
	rowLock.Lock()
	start := time.Now()
	deleted, err := m.deleteSessionRecord(repoID, "tree-p", p.ID, nil, p.ToInstanceData())
	rowLock.Unlock()

	require.ErrorIs(t, err, config.ErrLockTimeout)
	assert.False(t, deleted)
	assert.Less(t, time.Since(start), 5*time.Second, "the wait is bounded")
	assert.Equal(t, p.ID, storedRow(t, repoID, p.ID).ID, "the record stays for a retry")
}

// Through a sandbox credential a foreign target reads exactly like an
// unknown one — 404 and the same miss text apart from the echoed name — so
// reparent cannot probe another project's sessions, while the agent still
// reads why its own mistakes were refused (#8862's echo) and its in-project
// moves go through (#8899).
func TestSandboxReparentForeignTargetReadsAsUnknown(t *testing.T) {
	f := newScopeFixture(t)
	for _, tc := range []struct{ foreign, unknown string }{
		{`{"parent":"foreign"}`, `{"parent":"does-not-exist"}`},
		{`{"parent_id":"` + f.other.ID + `"}`, `{"parent_id":"no-such-id"}`},
	} {
		fc, fb := f.call(t, f.secret, "/v1/ReparentSession", tc.foreign)
		uc, ub := f.call(t, f.secret, "/v1/ReparentSession", tc.unknown)
		assert.Equal(t, http.StatusNotFound, fc, "%s is the miss: %s", tc.foreign, fb)
		assert.Equal(t, http.StatusNotFound, uc, "%s is the miss: %s", tc.unknown, ub)
		norm := func(body string) string {
			for _, name := range []string{"foreign", "does-not-exist", f.other.ID, "no-such-id"} {
				body = strings.ReplaceAll(body, name, "NAME")
			}
			return body
		}
		assert.Equal(t, norm(ub), norm(fb), "%s answers with the body of %s", tc.foreign, tc.unknown)
		assert.Contains(t, fb, ReparentMissLead, "the agent reads the miss, not a generic refusal")
		assert.Contains(t, fb, "peer", "the miss lists this project's sessions")
		assert.NotContains(t, fb, f.other.Path, "and nothing of the other project")
	}

	code, body := f.call(t, f.secret, "/v1/ReparentSession", `{"parent_id":"`+f.me.ID+`"}`)
	assert.Equal(t, http.StatusConflict, code, body)
	assert.Contains(t, body, ReparentCycleLead)
	code, body = f.call(t, f.secret, "/v1/ReparentSession", `{}`)
	assert.Equal(t, http.StatusBadRequest, code, body)
	assert.Contains(t, body, ReparentTargetLead)
	assert.Contains(t, body, `"code":"mail_refusal"`, "the refusal class rides the envelope: the CLI exits 2")
	assert.Empty(t, f.me.TreeNode().ParentID, "no refusal moved the caller")

	// Positive controls with the same credential: the target resolves
	// in-project by title and by id, and top moves back.
	code, body = f.call(t, f.secret, "/v1/ReparentSession", `{"parent":"peer"}`)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, f.peer.ID, f.me.TreeNode().ParentID)
	code, body = f.call(t, f.secret, "/v1/ReparentSession", `{"top":true}`)
	require.Equal(t, http.StatusOK, code, body)
	assert.Empty(t, f.me.TreeNode().ParentID)
	code, body = f.call(t, f.secret, "/v1/ReparentSession", `{"parent_id":"`+f.peer.ID+`"}`)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, f.peer.ID, f.me.TreeNode().ParentID)
}

// A move that waited for its op lock while a backend move swapped the
// session's instance acts on the tracked one, never the detached pointer it
// resolved first; a session replaced by another id is refused (#8909 Codex,
// the shape of #8910).
func TestReparentAfterABackendMoveWritesTheTrackedRow(t *testing.T) {
	m, repoID, repoPath := newStatusTestManager(t)
	lead, _ := registerArchivable(t, m, repoID, repoPath, "tree-lead")
	old, _ := registerArchivable(t, m, repoID, repoPath, "tree-mover")
	seedTreeRows(t, repoID, lead, old)
	twin, err := session.NewInstance(session.InstanceOptions{ID: old.ID, Title: "tree-mover", Path: repoPath, Program: "codex"})
	require.NoError(t, err)
	twin.SetBackend(session.NewFakeBackend())
	twin.SetStartedForTest(true)
	twin.SetStatusForTest(session.Ready)
	key := daemonInstanceKey(repoID, "tree-mover")
	swap := func(next *session.Instance) {
		testHookReparentAfterResolve = func() {
			m.mu.Lock()
			m.instances[key] = next
			m.mu.Unlock()
		}
	}
	t.Cleanup(func() { testHookReparentAfterResolve = nil })

	swap(twin)
	out, err := m.ReparentSession(ReparentSessionRequest{Title: "tree-mover", RepoID: repoID, ParentID: lead.ID}, false)
	require.NoError(t, err)
	assert.Equal(t, lead.ID, out.ParentID)
	assert.Equal(t, lead.ID, twin.TreeNode().ParentID, "the tracked session moved")
	assert.Empty(t, old.TreeNode().ParentID, "the detached instance is untouched")
	assert.Equal(t, "codex", storedRow(t, repoID, old.ID).Program, "the stored row is the tracked session's")

	other, err := session.NewInstance(session.InstanceOptions{Title: "tree-mover", Path: repoPath, Program: "aider"})
	require.NoError(t, err)
	swap(other)
	_, err = m.ReparentSession(ReparentSessionRequest{Title: "tree-mover", RepoID: repoID, Top: true}, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "replaced by another session")
	assert.Equal(t, lead.ID, storedParentID(t, repoID, old.ID), "a refused move writes nothing")
}
