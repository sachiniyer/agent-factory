package daemon

import (
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// flipTestRows seeds n Ready local sessions on disk and in the manager.
func flipTestRows(t *testing.T, manager *Manager, repoID, repoPath string, n int) []*session.Instance {
	t.Helper()
	titles := make([]string, n)
	for i := range titles {
		titles[i] = fmt.Sprintf("flip-%d", i)
	}
	seedDiskInstances(t, repoID, repoPath, titles...)
	out := make([]*session.Instance, n)
	for i, title := range titles {
		inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: repoPath, Program: "claude"})
		require.NoError(t, err)
		inst.SetStartedForTest(true)
		inst.SetStatusForTest(session.Ready)
		manager.mu.Lock()
		manager.instances[daemonInstanceKey(repoID, title)] = inst
		manager.mu.Unlock()
		out[i] = inst
	}
	return out
}

// countRowWrites counts the rows persistInstancesData is asked to write.
func countRowWrites(t *testing.T) *atomic.Int64 {
	t.Helper()
	var n atomic.Int64
	prev := testHookPersistInstanceData
	testHookPersistInstanceData = func(string, session.InstanceData) error {
		n.Add(1)
		return nil
	}
	t.Cleanup(func() { testHookPersistInstanceData = prev })
	return &n
}

func storedLiveness(t *testing.T, repoID string) map[string]session.Liveness {
	t.Helper()
	raw, err := config.LoadRepoInstances(repoID)
	require.NoError(t, err)
	var rows []session.InstanceData
	require.NoError(t, json.Unmarshal(raw, &rows))
	out := make(map[string]session.Liveness, len(rows))
	for _, r := range rows {
		out[r.Title] = r.Liveness
	}
	return out
}

func pollFlip(manager *Manager, repoID string, inst *session.Instance, to session.Status) {
	before := inst.GetLiveness()
	inst.SetStatusForTest(to)
	manager.persistPollChangeWithIdleEvidence(repoID, inst, before, time.Time{}, "", false, false)
}

// TestPollFlipsCostNoWriteUntilTheBatchedFlush pins #6976: a running↔ready
// flip — the change behind the once-a-second whole-file rewrites — writes
// nothing when it happens, however often it happens, and every deferred flip
// of a repo then lands in ONE write once the oldest is deferredFlipMaxAge old.
func TestPollFlipsCostNoWriteUntilTheBatchedFlush(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	rows := flipTestRows(t, manager, repoID, repoPath, 3)
	now := time.Unix(1_800_000_000, 0)
	oldNow := nowFunc
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = oldNow })
	writes := countRowWrites(t)

	for range 10 {
		for _, inst := range rows {
			pollFlip(manager, repoID, inst, session.Running)
		}
		for _, inst := range rows {
			pollFlip(manager, repoID, inst, session.Ready)
		}
	}
	for _, inst := range rows {
		pollFlip(manager, repoID, inst, session.Running)
	}
	require.Zero(t, writes.Load(), "60 flips wrote rows; a flip must cost no write when it happens")

	now = now.Add(deferredFlipMaxAge - time.Second)
	manager.flushDeferredFlips(false)
	require.Zero(t, writes.Load(), "a flush before the oldest flip is due wrote rows")

	now = now.Add(time.Second)
	manager.flushDeferredFlips(false)
	require.Equal(t, int64(len(rows)), writes.Load(), "the due flush must carry every deferred row of the repo")
	for title, live := range storedLiveness(t, repoID) {
		require.Equal(t, session.LiveRunning, live, "row %q was not flushed with its current liveness", title)
	}

	manager.flushDeferredFlips(true)
	require.Equal(t, int64(len(rows)), writes.Load(), "a flushed flip was written again")
}

// TestPollFlipForcedFlushOnStop: a clean stop writes what is deferred, so only
// a crash can leave a flip unwritten.
func TestPollFlipForcedFlushOnStop(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := flipTestRows(t, manager, repoID, repoPath, 1)[0]
	pollFlip(manager, repoID, inst, session.Running)
	manager.flushDeferredFlips(true)
	require.Equal(t, session.LiveRunning, storedLiveness(t, repoID)[inst.Title])
}

// TestPollNonFlipLivenessChangeStillWritesAtOnce: leaving the two idle states
// is written on the tick it happens, as before, and that write carries — and
// so retires — any flip deferred before it.
func TestPollNonFlipLivenessChangeStillWritesAtOnce(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := flipTestRows(t, manager, repoID, repoPath, 1)[0]
	writes := countRowWrites(t)
	pollFlip(manager, repoID, inst, session.Running)
	require.Zero(t, writes.Load())

	before := inst.GetLiveness()
	require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveLost)))
	manager.persistPollChangeWithIdleEvidence(repoID, inst, before, time.Time{}, "", false, false)
	require.Equal(t, int64(1), writes.Load(), "a Running→Lost change must be written on its tick")

	manager.flushDeferredFlips(true)
	require.Equal(t, int64(1), writes.Load(), "the flip the Lost write carried was written again")
}

// TestDeferrableFlipAdmitsOnlyRowsNothingReadsStoredLivenessFor pins the
// eligibility rule: every row whose stored liveness a restarted daemon acts on
// keeps its synchronous write.
func TestDeferrableFlipAdmitsOnlyRowsNothingReadsStoredLivenessFor(t *testing.T) {
	plain := session.InstanceData{Liveness: session.LiveReady, BackendType: "local"}
	require.True(t, deferrableFlip(session.LiveRunning, plain))
	require.True(t, deferrableFlip(session.LiveReady, session.InstanceData{Liveness: session.LiveRunning}),
		"an empty backend is the legacy local encoding")

	no := map[string]func(*session.InstanceData) session.Liveness{
		"from limit": func(*session.InstanceData) session.Liveness { return session.LiveLimitReached },
		"to lost": func(d *session.InstanceData) session.Liveness {
			d.Liveness = session.LiveLost
			return session.LiveRunning
		},
		"remote backend":  func(d *session.InstanceData) session.Liveness { d.BackendType = "remote"; return session.LiveRunning },
		"task run active": func(d *session.InstanceData) session.Liveness { d.TaskRunActive = true; return session.LiveRunning },
		"owed on_complete": func(d *session.InstanceData) session.Liveness {
			d.PendingOnComplete = &session.PendingOnCompleteData{}
			return session.LiveRunning
		},
		"pending handoff": func(d *session.InstanceData) session.Liveness {
			d.PendingHandoffMission = "brief"
			return session.LiveRunning
		},
		"pending swap": func(d *session.InstanceData) session.Liveness {
			d.PendingAccountSwap = &session.AccountSwapData{}
			return session.LiveRunning
		},
		"kill pending": func(d *session.InstanceData) session.Liveness {
			d.KillPending = &session.KillPendingData{}
			return session.LiveRunning
		},
		"startup unknown": func(d *session.InstanceData) session.Liveness {
			d.StartupStateUnknown = true
			return session.LiveRunning
		},
		"user killed":         func(d *session.InstanceData) session.Liveness { d.UserKilled = true; return session.LiveRunning },
		"from unset liveness": func(*session.InstanceData) session.Liveness { return session.LivenessUnset },
	}
	for name, mutate := range no {
		d := plain
		before := mutate(&d)
		require.False(t, deferrableFlip(before, d), name)
	}
}
