package session

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session/git"
)

// setupStatusServer is an agent-server whose launch succeeds and whose
// setup-status answer the test moves.
type setupStatusServer struct {
	mu     sync.Mutex
	status *agentSetupStatusResp // nil: the route does not exist (an older server)
	hang   chan struct{}         // non-nil: every check blocks until it closes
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
		st, hang := s.status, s.hang
		s.mu.Unlock()
		if hang != nil {
			<-hang
		}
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
	interval, check, giveUp := remoteSetupPollInterval, remoteSetupCheckTimeout, remoteSetupGiveUpAfter
	remoteSetupPollInterval, remoteSetupCheckTimeout, remoteSetupGiveUpAfter = 5*time.Millisecond, 200*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() {
		remoteSetupPollInterval, remoteSetupCheckTimeout, remoteSetupGiveUpAfter = interval, check, giveUp
	})
}

// The defect (#5571 W2.6): an off-box row has no worktree on the daemon, so
// PostWorktreeHooksDone was nil and the readiness budget ran while the
// sandbox's post_worktree_commands did. After a launch the row now follows the
// run: the hooks-done channel stays open while it runs, the row shows since
// when and the last output, and a failed entry's note lands on the row.
func TestRemoteSetupHoldsReadinessAndReportsTheRun(t *testing.T) {
	fastRemoteSetupPoll(t)
	srv := &setupStatusServer{}
	elapsed := int64((3 * time.Minute).Milliseconds())
	srv.set(agentSetupStatusResp{Running: true, ElapsedMS: elapsed, Output: []string{"npm install"}})
	s, inst := srv.start(t)

	require.NoError(t, s.Launch(true))
	done := inst.PostWorktreeHooksDone()
	require.NotNil(t, done, "a running sandbox setup must hold the readiness budget")

	running := inst.ToInstanceData().SetupRunning
	require.NotNil(t, running, "the row shows the setup running")
	assert.WithinDuration(t, time.Now().Add(-3*time.Minute), running.Since, 5*time.Second,
		"since is the host's elapsed time placed on the daemon's clock")
	assert.Equal(t, []string{"npm install"}, running.Output)
	publish, persist := inst.TakeSetupRunningChange()
	assert.True(t, publish, "the poll publishes the new projection")
	assert.False(t, persist, "a running setup alone writes nothing to disk")
	assert.Nil(t, inst.ToInstanceData().ForStorage().SetupRunning, "a running setup is never persisted")

	srv.set(agentSetupStatusResp{Running: true, ElapsedMS: elapsed, Output: []string{"building", "linking"}})
	require.Eventually(t, func() bool {
		r := inst.SetupRunningSnapshot()
		return r != nil && len(r.Output) == 2
	}, 5*time.Second, 5*time.Millisecond, "the row follows the running entry's output")
	select {
	case <-done:
		t.Fatal("the readiness budget was released while setup still runs")
	default:
	}
	publish, persist = inst.TakeSetupRunningChange()
	assert.True(t, publish, "a new output line is published")
	assert.False(t, persist, "but not persisted: storage drops setup_running")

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
	_, persist = inst.TakeSetupRunningChange()
	assert.True(t, persist, "a new failure note is persisted")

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
	srv.set(agentSetupStatusResp{Running: true})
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
	require.NoError(t, json.Unmarshal([]byte(`{"running":true,"elapsed_ms":1500,"output":["a"],"failed":["b"]}`), &st))
	assert.Equal(t, agentSetupStatusResp{Running: true, ElapsedMS: 1500, Output: []string{"a"}, Failed: []string{"b"}}, st)
}

// A host whose clock is far off the daemon's still gets a sane age: the age
// crosses as elapsed time, so neither an hour behind nor ahead skews it.
func TestRemoteSetupAgeIgnoresHostClock(t *testing.T) {
	inst := &Instance{Title: "sb"}
	require.NotNil(t, inst.beginRemoteSetup(nil, agentSetupStatusResp{Running: true, ElapsedMS: 90_000}))
	since := inst.SetupRunningSnapshot().Since
	assert.WithinDuration(t, time.Now().Add(-90*time.Second), since, 5*time.Second)
	assert.False(t, since.After(time.Now()), "never a negative age")
}

// The row's note is capped: past the budget a note keeps its head — entry,
// status and log path — and drops the quoted output; the log path is never
// lost, and a repeat of a capped note is still recognised.
func TestRemoteSetupNoteIsBoundedButKeepsTheLogPath(t *testing.T) {
	inst := &Instance{Title: "sb"}
	var notes []string
	for n := range 12 {
		head := fmt.Sprintf(`post_worktree_commands entry "step %d" failed: exit status 1 (full output: /h/logs/hooks/post-worktree-%d.log)`, n, n)
		notes = append(notes, head+git.HookFailedOutputMarker+strings.Repeat("x", 1000))
	}
	inst.beginRemoteSetup(nil, agentSetupStatusResp{Failed: notes})
	inst.beginRemoteSetup(nil, agentSetupStatusResp{Failed: notes}) // seen again
	got := inst.SetupHookFailed()
	assert.LessOrEqual(t, len(got), remoteSetupNoteBudget+12*200, "the note stays bounded")
	for n := range 12 {
		assert.Equal(t, 1, strings.Count(got, fmt.Sprintf("post-worktree-%d.log", n)), "every entry's log path is kept, once")
	}
}

// Hook output that carries a credential never reaches the row in the clear,
// even from an agent-server that did not redact it itself (#5571 W2.6).
func TestRemoteSetupRedactsCredentials(t *testing.T) {
	const pat = "ghp_" + "0123456789abcdefghijABCDEFGHIJ012345"
	inst := &Instance{Title: "sb"}
	inst.beginRemoteSetup(nil, agentSetupStatusResp{
		Running: true,
		Output:  []string{"cloning https://x:" + pat + "@github.com/o/r"},
		Failed:  []string{`post_worktree_commands entry "a" failed: exit status 1 (full output: /l)` + git.HookFailedOutputMarker + "token " + pat},
	})
	running := inst.SetupRunningSnapshot()
	require.NotNil(t, running)
	assert.NotContains(t, strings.Join(running.Output, "\n"), pat)
	assert.NotContains(t, inst.SetupHookFailed(), pat)
	assert.Contains(t, inst.SetupHookFailed(), "(full output: /l)", "the log path survives redaction")
}

// A status read from a runtime the row no longer has writes nothing: the
// sandbox was replaced, and its setup is not the new one's (#5571 W2.6).
func TestRemoteSetupIgnoresAReplacedRuntime(t *testing.T) {
	fastRemoteSetupPoll(t)
	srv := &setupStatusServer{}
	srv.set(agentSetupStatusResp{Running: true})
	s, inst := srv.start(t)
	require.NoError(t, s.Launch(true))
	done := inst.PostWorktreeHooksDone()
	require.NotNil(t, done)

	inst.mu.Lock()
	inst.remoteClient = nil // what resetRemoteRuntime does
	inst.retireRemoteSetupLocked()
	inst.mu.Unlock()
	srv.set(agentSetupStatusResp{Failed: []string{"post_worktree_commands entry \"old\" failed"}})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the retired watch kept holding the readiness budget")
	}
	assert.Nil(t, inst.SetupRunningSnapshot())
	assert.Empty(t, inst.SetupHookFailed(), "the old sandbox's report wrote on the new row")
	assert.Nil(t, inst.beginRemoteSetup(s.rc, agentSetupStatusResp{Running: true}), "nor can it start a watch")
}

// A sandbox that hangs rather than refusing is bounded by the overall
// deadline, not by a count of full-length calls.
func TestRemoteSetupHungServerIsBoundedByTime(t *testing.T) {
	fastRemoteSetupPoll(t)
	srv := &setupStatusServer{}
	srv.set(agentSetupStatusResp{Running: true})
	s, inst := srv.start(t)
	require.NoError(t, s.Launch(true))
	done := inst.PostWorktreeHooksDone()
	require.NotNil(t, done)
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	srv.mu.Lock()
	srv.hang = hang
	srv.mu.Unlock()
	start := time.Now()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a hung sandbox held the readiness budget")
	}
	assert.Less(t, time.Since(start), 2*time.Second)
}

// While a create waits on readiness the row is only a pending projection;
// the observer is how its progress reaches it, as it changes.
func TestRemoteSetupObserverHearsEachChange(t *testing.T) {
	fastRemoteSetupPoll(t)
	srv := &setupStatusServer{}
	srv.set(agentSetupStatusResp{Running: true, Output: []string{"one"}})
	s, inst := srv.start(t)
	var mu sync.Mutex
	var heard []*SetupRunningData
	stop := inst.ObserveSetupRunning(func(r *SetupRunningData) {
		mu.Lock()
		defer mu.Unlock()
		heard = append(heard, r)
	})
	defer stop()
	require.NoError(t, s.Launch(true))
	srv.set(agentSetupStatusResp{Running: true, Output: []string{"two"}})
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(heard) >= 2
	}, 5*time.Second, 5*time.Millisecond)
	time.Sleep(50 * time.Millisecond) // unchanged polls must not re-notify
	srv.set(agentSetupStatusResp{})
	<-inst.PostWorktreeHooksDone()
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, heard, 3, "begin, one output change, end — nothing for unchanged polls")
	assert.Equal(t, []string{"one"}, heard[0].Output)
	assert.Equal(t, []string{"two"}, heard[1].Output)
	assert.Nil(t, heard[2], "the end is heard as no setup running")
}
