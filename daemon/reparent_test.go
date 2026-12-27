package daemon

import (
	"encoding/json"
	"errors"
	"net/http"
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
