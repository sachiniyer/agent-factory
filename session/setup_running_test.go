package session

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupStatusServer is an agent-server whose launch succeeds and whose
// setup-status answer the test moves.
type setupStatusServer struct {
	mu     sync.Mutex
	status *agentSetupStatusResp // nil: the route does not exist (an older server)
}

func (s *setupStatusServer) set(st agentSetupStatusResp) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = &st
}

func (s *setupStatusServer) start(t *testing.T) (*remoteAgentServer, *Instance) {
	t.Helper()
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, data any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "error": nil})
	}
	mux.HandleFunc("/v1/health", func(w http.ResponseWriter, _ *http.Request) { reply(w, map[string]any{"ok": true}) })
	mux.HandleFunc("/v1/agent/launch", func(w http.ResponseWriter, _ *http.Request) { reply(w, map[string]any{"ok": true}) })
	mux.HandleFunc(agentSetupStatusPath, func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		st := s.status
		s.mu.Unlock()
		if st == nil {
			http.NotFound(w, nil)
			return
		}
		reply(w, st)
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	inst := &Instance{Title: "sb", Tabs: []*Tab{newRemoteAgentTab()}}
	rc, err := newRemoteAgentClient(AgentServerEndpoint{URL: ts.URL, Token: "test-token"}, "sb")
	require.NoError(t, err)
	inst.remoteClient = rc
	return &remoteAgentServer{rc: rc, inst: inst}, inst
}

func fastRemoteSetupPoll(t *testing.T) {
	interval, failures := remoteSetupPollInterval, remoteSetupPollFailures
	remoteSetupPollInterval, remoteSetupPollFailures = 5*time.Millisecond, 3
	t.Cleanup(func() { remoteSetupPollInterval, remoteSetupPollFailures = interval, failures })
}

// The defect (#5571 W2.6): an off-box row has no worktree on the daemon, so
// PostWorktreeHooksDone was nil and the readiness budget ran while the
// sandbox's post_worktree_commands did. After a launch the row now follows the
// run: the hooks-done channel stays open while it runs, the row shows since
// when and the last output, and a failed entry's note lands on the row.
func TestRemoteSetupHoldsReadinessAndReportsTheRun(t *testing.T) {
	fastRemoteSetupPoll(t)
	srv := &setupStatusServer{}
	since := time.Now().Add(-3 * time.Minute).Truncate(time.Second)
	srv.set(agentSetupStatusResp{Running: true, Since: since, Output: []string{"npm install"}})
	s, inst := srv.start(t)

	require.NoError(t, s.Launch(true))
	done := inst.PostWorktreeHooksDone()
	require.NotNil(t, done, "a running sandbox setup must hold the readiness budget")

	running := inst.ToInstanceData().SetupRunning
	require.NotNil(t, running, "the row shows the setup running")
	assert.True(t, running.Since.Equal(since), "since is the sandbox's own start, not when the daemon asked")
	assert.Equal(t, []string{"npm install"}, running.Output)
	assert.True(t, inst.TakeSetupRunningChange(), "the poll publishes the new projection")
	assert.Nil(t, inst.ToInstanceData().ForStorage().SetupRunning, "a running setup is never persisted")

	srv.set(agentSetupStatusResp{Running: true, Since: since, Output: []string{"building", "linking"}})
	require.Eventually(t, func() bool {
		r := inst.SetupRunningSnapshot()
		return r != nil && len(r.Output) == 2
	}, 5*time.Second, 5*time.Millisecond, "the row follows the running entry's output")
	select {
	case <-done:
		t.Fatal("the readiness budget was released while setup still runs")
	default:
	}

	note := `post_worktree_commands entry "make" failed: exit status 2 (full output: /h/logs/hooks/post-worktree-1.log) — last output: boom`
	srv.set(agentSetupStatusResp{Running: false, Failed: []string{note}})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the readiness budget was not released once setup ended")
	}
	assert.Nil(t, inst.SetupRunningSnapshot(), "the row stops showing the setup once it ends")
	assert.Equal(t, note, inst.SetupHookFailed(), "the failed entry is reported on the row, with its log")
	assert.Nil(t, inst.PostWorktreeHooksDone(), "nothing left in flight")

	// The same failure seen again (a relaunch) is not noted twice.
	require.NoError(t, s.Launch(false))
	assert.Equal(t, 1, strings.Count(inst.SetupHookFailed(), note))
}

// An agent-server that predates the route, or a setup already over, leaves
// the readiness wait exactly as before: no channel, the budget arms at once.
func TestRemoteSetupNothingToFollow(t *testing.T) {
	fastRemoteSetupPoll(t)
	old := &setupStatusServer{}
	s, inst := old.start(t)
	require.NoError(t, s.Launch(true))
	assert.Nil(t, inst.PostWorktreeHooksDone())
	assert.Nil(t, inst.ToInstanceData().SetupRunning)

	finished := &setupStatusServer{}
	finished.set(agentSetupStatusResp{})
	s, inst = finished.start(t)
	require.NoError(t, s.Launch(true))
	assert.Nil(t, inst.PostWorktreeHooksDone())
}

// A sandbox that stops answering releases the budget after a bounded number
// of checks rather than holding it until the hook grace.
func TestRemoteSetupStopsFollowingAnUnansweringServer(t *testing.T) {
	fastRemoteSetupPoll(t)
	srv := &setupStatusServer{}
	srv.set(agentSetupStatusResp{Running: true, Since: time.Now()})
	s, inst := srv.start(t)
	require.NoError(t, s.Launch(true))
	done := inst.PostWorktreeHooksDone()
	require.NotNil(t, done)

	srv.mu.Lock()
	srv.status = nil // every check now fails
	srv.mu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("an unanswering sandbox held the readiness budget")
	}
	assert.Nil(t, inst.SetupRunningSnapshot())
}

// The wire names daemon/agentserver_headless_workspace.go's
// agentSetupStatusResponse serves.
func TestRemoteSetupStatusWireNames(t *testing.T) {
	var st agentSetupStatusResp
	require.NoError(t, json.Unmarshal([]byte(`{"running":true,"since":"1970-01-01T00:00:01Z","output":["a"],"failed":["b"]}`), &st))
	assert.Equal(t, agentSetupStatusResp{Running: true, Since: time.Unix(1, 0).UTC(), Output: []string{"a"}, Failed: []string{"b"}}, st)
}
