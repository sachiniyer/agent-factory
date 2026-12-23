package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// #8669: a send refused at the dial provably sent nothing. It is recorded not
// delivered at once and durably, it still wakes the host, and a caller's send
// is held for the reconnect inside its deadline.

// refusedTarget is a live hook session reached through a tunnel socket that
// does not exist yet; listen binds a fake agent-server there.
type refusedTarget struct {
	inst  *session.Instance
	sock  string
	sends atomic.Int32
}

func (fx *hostWakeFixture) trackRefused(t *testing.T, title string) *refusedTarget {
	t.Helper()
	rt := &refusedTarget{sock: testguard.SocketPath(t, "t.sock")}
	restore := session.SetProvisionResultFactoryForTest(func(session.InstanceOptions, string, session.BackendKind) (session.ProvisionResult, error) {
		return session.ProvisionResult{
			Backend:  &session.HookBackend{},
			Endpoint: &session.AgentServerEndpoint{URL: "http://af-tunnel.invalid", Token: "test-token", SocketPath: rt.sock},
			Teardown: func() error { return nil },
		}, nil
	})
	t.Cleanup(restore)
	inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: fx.repo, Program: "claude", Backend: session.BackendHook})
	require.NoError(t, err)
	inst.SetStatusForTest(session.Ready)
	inst.SetStartedForTest(true)
	session.SetRuntimeTeardownForTest(inst, func() error { return nil })
	fx.seedStorage(t, inst)
	fx.m.mu.Lock()
	fx.m.instances[daemonInstanceKey(fx.repoID, title)] = inst
	fx.m.mu.Unlock()
	rt.inst = inst
	return rt
}

// listen brings the agent-server back: it answers alive and takes the prompt.
func (rt *refusedTarget) listen(t *testing.T) { rt.listenWithPreview(t, nil) }

// listenWithPreview is listen with a pane preview the test controls.
func (rt *refusedTarget) listenWithPreview(t *testing.T, preview http.HandlerFunc) {
	t.Helper()
	l, err := net.Listen("unix", rt.sock)
	if !assert.NoError(t, err) { // assert: listen may run off the test goroutine
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/agent/alive", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"alive":true},"error":null}`))
	})
	mux.HandleFunc("/v1/agent/send-prompt", func(w http.ResponseWriter, _ *http.Request) {
		rt.sends.Add(1)
		_, _ = w.Write([]byte(`{"data":{"ok":true,"status":"delivered"},"error":null}`))
	})
	if preview != nil {
		mux.HandleFunc("/v1/agent/preview", preview)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
}

func withRefusedSendHold(t *testing.T, hold time.Duration) {
	t.Helper()
	prevHold, prevPoll := refusedSendHold, refusedSendPoll
	refusedSendHold, refusedSendPoll = hold, 20*time.Millisecond
	t.Cleanup(func() { refusedSendHold, refusedSendPoll = prevHold, prevPoll })
}

func storedDeliveryStatus(t *testing.T, repoID, title string) session.PromptDeliveryStatus {
	t.Helper()
	raw, err := config.LoadRepoInstances(repoID)
	require.NoError(t, err)
	var rows []session.InstanceData
	require.NoError(t, json.Unmarshal(raw, &rows))
	for _, row := range rows {
		if row.Title == title {
			return row.LastPromptDeliveryStatus
		}
	}
	t.Fatalf("no stored row %q", title)
	return ""
}

// Part 1, through the task path, which does not hold: the verdict is
// not-delivered on the record and on disk, the error is the refundable
// "nothing was sent" class that task runs and mail nudges retry (also after
// net/rpc flattens it to text), and the host's wake still starts.
func TestRefusedSendIsNotDeliveredRetryableAndWakesTheHost(t *testing.T) {
	fx := newHostWakeFixture(t)
	rt := fx.trackRefused(t, "cut")

	status, err := fx.m.sendPromptGuarded(SendPromptRequest{Title: "cut", RepoID: fx.repoID, Prompt: "hi", TaskOrigin: true}, nil)
	require.Error(t, err)
	assert.Equal(t, session.PromptNotDelivered, status)
	assert.True(t, isNotAttemptedErr(err), "a task run or mail nudge retries it: %v", err)
	assert.True(t, isNotAttemptedErr(errors.New(err.Error())), "the classification survives the RPC hop")
	_, recorded := rt.inst.LastPromptDelivery()
	assert.Equal(t, session.PromptNotDelivered, recorded)
	assert.Equal(t, session.PromptNotDelivered, storedDeliveryStatus(t, fx.repoID, "cut"), "stored at once, so a restart keeps it")

	fx.m.backgroundMutationWG.Wait()
	assert.Equal(t, 1, fx.resumes(t), "the wake a failed send triggers still starts")
	assert.False(t, fx.unreachableSendArmed(rt.inst), "nothing is left to settle")
	assert.Zero(t, rt.sends.Load())
}

// Part 2: a caller's send waits for the reconnect and is then sent, once.
func TestRefusedSendIsHeldAndSentOnceTheHostIsBack(t *testing.T) {
	withRefusedSendHold(t, 30*time.Second)
	fx := newHostWakeFixture(t)
	rt := fx.trackRefused(t, "back")
	go func() {
		time.Sleep(200 * time.Millisecond)
		rt.listen(t)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	status, err := fx.m.sendPromptHeld(ctx, SendPromptRequest{Title: "back", RepoID: fx.repoID, Prompt: "hi"}, nil)
	require.NoError(t, err)
	assert.Equal(t, session.PromptDelivered, status)
	assert.Equal(t, int32(1), rt.sends.Load(), "held, then sent exactly once")
	fx.m.backgroundMutationWG.Wait()
}

// On the deadline the caller is told nothing was sent, with an error.
func TestRefusedSendHeldPastItsDeadlineIsNotDelivered(t *testing.T) {
	withRefusedSendHold(t, 150*time.Millisecond)
	fx := newHostWakeFixture(t)
	rt := fx.trackRefused(t, "gone")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	status, err := fx.m.sendPromptHeld(ctx, SendPromptRequest{Title: "gone", RepoID: fx.repoID, Prompt: "hi"}, nil)
	require.Error(t, err)
	assert.Equal(t, session.PromptNotDelivered, status)
	assert.Contains(t, err.Error(), "prompt not delivered, nothing was sent")
	assert.True(t, isNotAttemptedErr(err))
	assert.Zero(t, rt.sends.Load())
	fx.m.backgroundMutationWG.Wait()
}

// The P1 on #8677: a held send lives exactly as long as its caller. A caller
// that goes away during the hold gets nothing sent after the reconnect, and the
// send it makes again is delivered exactly once.
func TestRefusedSendHeldForACallerThatLeftSendsNothing(t *testing.T) {
	withRefusedSendHold(t, 30*time.Second)
	fx := newHostWakeFixture(t)
	rt := fx.trackRefused(t, "left")
	req := SendPromptRequest{Title: "left", RepoID: fx.repoID, Prompt: "hi"}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(150*time.Millisecond, cancel)
	status, err := fx.m.sendPromptHeld(ctx, req, nil)
	require.Error(t, err)
	assert.Equal(t, session.PromptNotDelivered, status)
	assert.Contains(t, err.Error(), "the caller stopped waiting")
	assert.Contains(t, err.Error(), "nothing was sent")

	rt.listen(t)
	time.Sleep(10 * refusedSendPoll)
	assert.Zero(t, rt.sends.Load(), "nothing is sent after its caller left")

	again, cancelAgain := context.WithCancel(context.Background())
	defer cancelAgain()
	status, err = fx.m.sendPromptHeld(again, req, nil)
	require.NoError(t, err)
	assert.Equal(t, session.PromptDelivered, status)
	assert.Equal(t, int32(1), rt.sends.Load(), "the caller's own retry is the only copy")
	fx.m.backgroundMutationWG.Wait()
}

// Codex P1 on #8677: the caller can leave during the held attempt's pre-send
// pane capture, after the guard passed. The attempt is withdrawn at the
// transport boundary, and nothing is sent.
func TestRefusedSendWhoseCallerLeavesDuringTheCaptureSendsNothing(t *testing.T) {
	withRefusedSendHold(t, 30*time.Second)
	fx := newHostWakeFixture(t)
	rt := fx.trackRefused(t, "capture")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	capturing := make(chan struct{}, 1)
	release := make(chan struct{})
	time.AfterFunc(100*time.Millisecond, func() {
		rt.listenWithPreview(t, func(w http.ResponseWriter, r *http.Request) {
			select {
			case capturing <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
			_, _ = w.Write([]byte(`{"data":{"content":""},"error":null}`))
		})
	})
	go func() {
		<-capturing
		cancel() // the caller leaves mid-capture
		close(release)
	}()

	status, err := fx.m.sendPromptHeld(ctx, SendPromptRequest{Title: "capture", RepoID: fx.repoID, Prompt: "hi"}, nil)
	require.Error(t, err)
	assert.Equal(t, session.PromptNotDelivered, status)
	assert.Contains(t, err.Error(), "nothing was sent")
	assert.Zero(t, rt.sends.Load(), "withdrawn at the transport boundary")
	fx.m.backgroundMutationWG.Wait()
}

// Codex P1 on #8677: a send that reached the transport and timed out there
// shares the hold's context.DeadlineExceeded, but it may have arrived. It keeps
// its own unproven verdict and is never reported as nothing-sent.
func TestHeldSendThatTimesOutInTransportAfterTheDeadlineStaysUnproven(t *testing.T) {
	withRefusedSendHold(t, 400*time.Millisecond)
	fx := newHostWakeFixture(t)
	rt := fx.trackRefused(t, "slow")
	start := time.Now()
	time.AfterFunc(50*time.Millisecond, func() {
		l, err := net.Listen("unix", rt.sock)
		if !assert.NoError(t, err) {
			return
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/agent/alive", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":{"alive":true},"error":null}`))
		})
		mux.HandleFunc("/v1/agent/send-prompt", func(w http.ResponseWriter, _ *http.Request) {
			rt.sends.Add(1)
			time.Sleep(time.Until(start.Add(600 * time.Millisecond))) // past the hold
			_, _ = w.Write([]byte(`{"data":null,"error":{"message":"the submit timed out","code":"deadline_exceeded"}}`))
		})
		srv := &http.Server{Handler: mux}
		go func() { _ = srv.Serve(l) }()
		t.Cleanup(func() { _ = srv.Close() })
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	status, err := fx.m.sendPromptHeld(ctx, SendPromptRequest{Title: "slow", RepoID: fx.repoID, Prompt: "hi"}, nil)
	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded, "the transport's own timeout, the same error the hold's deadline is")
	assert.Equal(t, session.PromptCouldNotConfirm, status)
	assert.NotContains(t, err.Error(), "nothing was sent")
	assert.False(t, isNotAttemptedErr(err), "a send that reached the transport stays charged")
	assert.Equal(t, int32(1), rt.sends.Load())
	fx.m.backgroundMutationWG.Wait()
}

// The local CLI reaches SendPrompt over net/rpc, which has no request context:
// the control connection's end is the caller leaving.
func TestRefusedSendOverTheControlSocketEndsWithItsConnection(t *testing.T) {
	withRefusedSendHold(t, 30*time.Second)
	fx := newHostWakeFixture(t)
	rt := fx.trackRefused(t, "rpc")
	conn := &pendingUntracks{}
	cs := &controlServer{manager: fx.m, pendingReplies: conn}
	time.AfterFunc(150*time.Millisecond, conn.drain) // the CLI process was killed

	var resp SendPromptResponse
	err := cs.SendPrompt(SendPromptRequest{Title: "rpc", RepoID: fx.repoID, Prompt: "hi"}, &resp)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the caller stopped waiting")
	rt.listen(t)
	time.Sleep(10 * refusedSendPoll)
	assert.Zero(t, rt.sends.Load())
	fx.m.backgroundMutationWG.Wait()
}

// The dispatch a refused send opened is retired with it.
func TestRefusedSendIsAnUndeliveredDispatch(t *testing.T) {
	err := &refusedSendError{title: "t", err: session.ErrEndpointRefused}
	assert.True(t, dispatchUndelivered(session.PromptNotDelivered, notAttempted(err)))
}
