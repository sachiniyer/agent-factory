package daemon

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// An ordinary resume of a session af paused can adopt a restarted agent-server
// (#8413). The adoption ends the in-flight task run, and the resume gate owes
// the owning task that news exactly as the host-wake and reattach paths do.

// adoptingWakeServer is the session's agent-server, plus the adoption a resume's
// rebind performs: the first liveness probe — the rebind's, on the resume path —
// settles a restart-adoption on the row before it answers.
func adoptingWakeServer(t *testing.T, inst *atomic.Pointer[session.Instance]) *cpuScriptServer {
	t.Helper()
	base := newCPUScriptServer(t, nil)
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/agent/alive" {
			if i := inst.Load(); i != nil {
				once.Do(i.NoteAdoptedRestartForTest)
			}
		}
		base.srv.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return &cpuScriptServer{srv: srv}
}

// pausedTaskSession registers a hook session af paused mid task run: the row a
// daemon holds for it, with the endpoint its resume rebinds to.
func pausedTaskSession(t *testing.T, fx *idlePauseFixture, m *Manager, srv *cpuScriptServer, title, taskID string) *session.Instance {
	t.Helper()
	seedCronTask(t, taskID, fx.repo)
	inst, err := session.FromInstanceData(session.InstanceData{
		ID: "id-" + title, Title: title, Path: fx.repo, Program: "claude", TaskID: taskID,
		Status: session.Running, Liveness: session.LiveReady, BackendType: "remote",
		Paused: &session.PausedData{Since: time.Now(), Reason: "idle for 15m"},
		RuntimeCleanup: &session.RuntimeCleanupData{Hook: &session.HookRuntimeCleanupData{
			DeleteCmd: fx.log("delete.sh"), Slug: title, Agent: "claude",
			Endpoint: &session.HookEndpointData{URL: srv.srv.URL, Token: "test-token"},
		}},
	})
	require.NoError(t, err)
	inst.ReconcileTaskRunState(true, false, false)
	require.True(t, inst.IsPaused(), "fixture: the row is paused")
	require.True(t, inst.TaskRunActive(), "fixture: a task run is in flight")
	fx.seedStorage(t, inst)
	m.mu.Lock()
	m.instances[daemonInstanceKey(fx.repoID, title)] = inst
	m.mu.Unlock()
	return inst
}

func TestEnsureRemoteAwakeStampsTheTaskRunAnAdoptionInterrupted(t *testing.T) {
	fx := newIdlePauseFixture(t, "15m", "exit 0", "exit 0")
	m, _ := newManagerCapturingLogs(t, config.DefaultConfig())
	var target atomic.Pointer[session.Instance]
	srv := adoptingWakeServer(t, &target)
	inst := pausedTaskSession(t, fx, m, srv, "nightly", "task-wake")
	target.Store(inst)

	require.NoError(t, m.ensureRemoteAwake(fx.repoID, inst))
	require.False(t, inst.IsPaused(), "the resume completed")
	require.False(t, inst.TaskRunActive(), "the adoption ended the in-flight run")
	assert.Equal(t, taskStatusAbortedRuntimeReplaced, lastRunStatus(t, "task-wake"),
		"the owning task records the run the adoption interrupted")
	assert.False(t, inst.ConsumeTaskRunInterrupted(), "the resume consumed the stamp")
}

// A failed wake settles nothing: the row stays paused and whatever stamp it
// carries is left for the operation that does bring it back.
func TestEnsureRemoteAwakeFailedWakeSettlesNothing(t *testing.T) {
	fx := newIdlePauseFixture(t, "15m", "exit 0", "exit 7")
	m, _ := newManagerCapturingLogs(t, config.DefaultConfig())
	srv := newCPUScriptServer(t, nil)
	inst := pausedTaskSession(t, fx, m, srv, "nightly", "task-wake")
	inst.NoteAdoptedRestartForTest()

	require.Error(t, m.ensureRemoteAwake(fx.repoID, inst))
	require.True(t, inst.IsPaused())
	assert.Empty(t, lastRunStatus(t, "task-wake"), "a failed wake records nothing on the task")
	assert.True(t, inst.ConsumeTaskRunInterrupted(), "the stamp is still owed")
}
