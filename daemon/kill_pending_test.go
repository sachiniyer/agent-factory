package daemon

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/session"
)

// #8381: a recorded kill whose teardown keeps failing used to retry forever with
// the row still reading lost or ready, and wrote the same lines to the log on
// every cycle.
func TestFailingKillShowsOnTheRowAndLogsEachCauseOnce(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "stuck")
	killedAt := nowFunc()
	_, events := fx.m.events.subscribe()

	_, err := fx.m.KillSession(KillSessionRequest{Title: "stuck", RepoID: fx.repoID})
	require.Error(t, err)

	row := recordFor(t, fx.repoID, "stuck")
	require.NotNil(t, row)
	require.NotNil(t, row.KillPending, "the failure is durable as soon as the kill returns")
	assert.True(t, killedAt.Equal(row.KillPending.Since))
	assert.Equal(t, session.KillPendingRetrying, row.KillPending.State)
	assert.Equal(t, 1, row.KillPending.Failures)
	assert.Contains(t, row.KillPending.LastCause, "connect timed out")
	assert.NotContains(t, row.KillPending.LastCause, "--forget-record", "the cause is not where the way out goes")
	assert.Empty(t, row.KillPending.Remedy, "one failure is not a reason to give the record up")

	var published session.InstanceData
	for published.KillPending == nil {
		select {
		case ev := <-events:
			if ev.Type == agentproto.EventSessionUpdated {
				require.NoError(t, json.Unmarshal(ev.Data, &published))
			}
		default:
			t.Fatal("event-driven clients were not told that the kill failed")
		}
	}
	assert.Equal(t, 1, published.KillPending.Failures)

	poll := func(times int) {
		for range times {
			fx.advance(10 * time.Minute)
			fx.m.RefreshStatuses()
			fx.m.backgroundMutationWG.Wait()
		}
	}
	lines := func(text string) int {
		return strings.Count(fx.logs.warnings.String()+fx.logs.errors.String(), text)
	}
	poll(12)
	row = recordFor(t, fx.repoID, "stuck")
	require.NotNil(t, row)
	assert.Equal(t, session.KillPendingFailing, row.KillPending.State)
	assert.Greater(t, row.KillPending.Failures, 6)
	assert.True(t, killedAt.Equal(row.KillPending.Since), "the age is the kill's, not the last attempt's")
	assert.Contains(t, row.KillPending.Remedy, "--forget-record -- stuck")
	assert.Equal(t, row.KillPending.Failures, inst.KillPendingSnapshot().Failures)

	assert.Equal(t, 1, lines("finishing interrupted kill of session"))
	assert.Equal(t, 1, lines("looks persistent"))
	booked := lines("finishing kill of")
	poll(6)
	assert.Equal(t, booked, lines("finishing kill of"), "the same cause is not news")

	session.SetRuntimeTeardownForTest(inst, func() error {
		return fmt.Errorf("ssh: host key changed: %w", session.ErrWorkspaceStateUnknown)
	})
	poll(3)
	assert.Equal(t, booked+1, lines("finishing kill of"), "a new cause is, once")
	assert.Contains(t, recordFor(t, fx.repoID, "stuck").KillPending.LastCause, "host key changed")
}

// The count and the age belong to the kill, so a daemon restart keeps both, and a
// second explicit kill is one more attempt at the same one.
func TestKillPendingSurvivesARestartAndASecondKill(t *testing.T) {
	manager, _, repoID, repoPath := newStatusTestManagerCapturingLogs(t)
	seedUnbuildableHandleTombstone(t, repoID, "old-id", "old", repoPath)
	require.NoError(t, manager.refreshLocked())
	manager.RefreshStatuses()

	first := recordFor(t, repoID, "old")
	require.NotNil(t, first)
	require.NotNil(t, first.KillPending)
	assert.True(t, first.KillPending.Since.IsZero(), "a tombstone from before the field has no age to claim")
	assert.Equal(t, session.KillPendingStopped, first.KillPending.State)
	assert.Contains(t, first.KillPending.Remedy, "--forget-record -- old")

	restarted, _ := newManagerCapturingLogs(t, manager.cfg)
	require.NoError(t, restarted.refreshLocked())
	restarted.RefreshStatuses()
	assert.Equal(t, 2, recordFor(t, repoID, "old").KillPending.Failures)

	_, err := restarted.KillSession(KillSessionRequest{Title: "old", RepoID: repoID})
	require.Error(t, err)
	again := recordFor(t, repoID, "old").KillPending
	assert.Equal(t, 3, again.Failures)
	assert.True(t, again.Since.IsZero())
}
