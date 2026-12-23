package daemon

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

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

func storedLiveness(t *testing.T, repoID, title string) session.Liveness {
	t.Helper()
	raw, err := config.LoadRepoInstances(repoID)
	require.NoError(t, err)
	var rows []session.InstanceData
	require.NoError(t, json.Unmarshal(raw, &rows))
	for _, r := range rows {
		if r.Title == title {
			return r.Liveness
		}
	}
	t.Fatalf("row %q not stored", title)
	return 0
}

func pollFlip(manager *Manager, repoID string, inst *session.Instance, to session.Status) {
	before := inst.GetLiveness()
	inst.SetStatusForTest(to)
	manager.persistPollChangeWithIdleEvidence(repoID, inst, before, time.Time{}, "", false, false)
}

// TestPollStatusFlipsCostNoWrite pins #6976: a running↔ready flip — the change
// behind the once-a-second whole-file rewrites — writes nothing, however often
// it happens and however many rows the file holds.
func TestPollStatusFlipsCostNoWrite(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	rows := flipTestRows(t, manager, repoID, repoPath, 3)
	writes := countRowWrites(t)
	for range 10 {
		for _, inst := range rows {
			pollFlip(manager, repoID, inst, session.Running)
			pollFlip(manager, repoID, inst, session.Ready)
		}
	}
	require.Zero(t, writes.Load(), "60 running↔ready flips wrote rows")
}

// TestPollNonFlipLivenessChangeStillWritesAtOnce: leaving the two idle states
// is written on its tick, as before, and that write carries the row's current
// state.
func TestPollNonFlipLivenessChangeStillWritesAtOnce(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := flipTestRows(t, manager, repoID, repoPath, 1)[0]
	pollFlip(manager, repoID, inst, session.Running)
	before := inst.GetLiveness()
	require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveLost)))
	manager.persistPollChangeWithIdleEvidence(repoID, inst, before, time.Time{}, "", false, false)
	require.Equal(t, session.LiveLost, storedLiveness(t, repoID, inst.Title))
}

// TestStatusOnlyFlipCoversEveryPendingField: every InstanceData field that
// records a task run or pending work keeps its row's flips written. A new
// field whose name says it is pending work fails here until statusOnlyFlip
// lists it, so the rule cannot silently forget one.
func TestStatusOnlyFlipCoversEveryPendingField(t *testing.T) {
	plain := session.InstanceData{Liveness: session.LiveReady, BackendType: "local"}
	require.True(t, statusOnlyFlip(session.LiveRunning, plain))
	require.True(t, statusOnlyFlip(session.LiveReady, session.InstanceData{Liveness: session.LiveRunning}),
		"an empty backend is the legacy local encoding")
	require.False(t, statusOnlyFlip(session.LiveLimitReached, plain))
	require.False(t, statusOnlyFlip(session.LivenessUnset, plain))
	lost := plain
	lost.Liveness = session.LiveLost
	require.False(t, statusOnlyFlip(session.LiveRunning, lost))
	remote := plain
	remote.BackendType = "remote"
	require.False(t, statusOnlyFlip(session.LiveRunning, remote))

	pendingName := regexp.MustCompile(`Pending|^Kill|StateUnknown$|InFlight|^TaskRunActive$|^UserKilled$`)
	typ := reflect.TypeOf(plain)
	checked := 0
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if !f.IsExported() || !pendingName.MatchString(f.Name) {
			continue
		}
		d := plain
		v := reflect.ValueOf(&d).Elem().Field(i)
		switch v.Kind() {
		case reflect.Bool:
			v.SetBool(true)
		case reflect.String:
			v.SetString("x")
		case reflect.Pointer:
			v.Set(reflect.New(f.Type.Elem()))
		case reflect.Slice:
			v.Set(reflect.MakeSlice(f.Type, 1, 1))
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			v.SetInt(1)
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			v.SetUint(1)
		default:
			t.Fatalf("field %s has kind %s; teach this test to set it", f.Name, v.Kind())
		}
		require.False(t, statusOnlyFlip(session.LiveRunning, d),
			"%s is set, so a flip of this row must still be written; add it to statusOnlyFlip", f.Name)
		checked++
	}
	require.GreaterOrEqual(t, checked, 15, "anti-vacuous: the pending fields were found")
}
