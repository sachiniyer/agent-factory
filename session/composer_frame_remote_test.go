package session

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// #8235: a sandbox's composer frame comes over the composer-frame route only
// from an agent-server that advertises it, for the agent tab the sandbox
// knows by id; a failed read answers "cannot tell" without another network
// call for composerFrameBackoff, and a read never waits longer than
// composerFrameTimeout.

// frameServer is a remoteAgentServer over w whose advertisement is cached and
// whose agent tab id is synced, as the status sweep leaves a live sandbox.
func frameServer(t *testing.T, w *tabWireServer, url string, features ...string) *remoteAgentServer {
	t.Helper()
	s := &remoteAgentServer{rc: w.client(t, url)}
	s.idPlaneKnown, s.features, s.agentTabSynced = true, features, "agent-tab"
	return s
}

func TestRemoteComposerFrame_ReadsTheFrameWhereAdvertised(t *testing.T) {
	w := newTabWireServer(t).route("/v1/agent/composer-frame", map[string]any{"grid": "❯ \n", "cursor_col": 2, "cursor_row": 0})
	srv := httptest.NewServer(w.mux)
	defer srv.Close()
	s := frameServer(t, w, srv.URL, ComposerFrameFeature)

	frame, err := s.ComposerFrameByID("agent-tab")
	require.NoError(t, err)
	assert.Equal(t, tmux.ComposerFrame{Grid: "❯ \n", CursorCol: 2, CursorRow: 0}, frame)
	w.mu.Lock()
	assert.Equal(t, "agent-tab", w.bodies["/v1/agent/composer-frame"]["tab_id"])
	w.mu.Unlock()
}

func TestRemoteComposerFrame_UnsupportedWithoutTheTokenOrTheSyncedAgentTab(t *testing.T) {
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(http.ResponseWriter, *http.Request) { calls.Add(1) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	w := newTabWireServer(t)

	old := frameServer(t, w, srv.URL, tabAPIFeature)
	_, err := old.ComposerFrameByID("agent-tab")
	assert.ErrorIs(t, err, ErrComposerFrameUnsupported, "an older agent-server")

	unknown := frameServer(t, w, srv.URL, ComposerFrameFeature)
	unknown.idPlaneKnown = false
	_, err = unknown.ComposerFrameByID("agent-tab")
	assert.ErrorIs(t, err, ErrComposerFrameUnsupported, "an advertisement not yet fetched is not probed here")

	unsynced := frameServer(t, w, srv.URL, ComposerFrameFeature)
	_, err = unsynced.ComposerFrameByID("another-tab")
	assert.ErrorIs(t, err, ErrComposerFrameUnsupported, "a tab the sandbox does not know by id")

	assert.Zero(t, calls.Load(), "none of these may reach the network")
}

func TestRemoteComposerFrame_FailureBacksOffWithoutANetworkCall(t *testing.T) {
	var calls atomic.Int32
	w := newTabWireServer(t)
	w.mux.HandleFunc("/v1/agent/composer-frame", func(rw http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		rw.WriteHeader(http.StatusBadGateway)
	})
	srv := httptest.NewServer(w.mux)
	defer srv.Close()
	s := frameServer(t, w, srv.URL, ComposerFrameFeature)

	_, err := s.ComposerFrameByID("agent-tab")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrComposerFrameUnsupported)
	_, err = s.ComposerFrameByID("agent-tab")
	require.Error(t, err)
	assert.Equal(t, int32(1), calls.Load(), "the second read inside the backoff answers without a call")

	s.mu.Lock()
	s.frameFailUntil = time.Now().Add(-time.Nanosecond)
	s.mu.Unlock()
	_, err = s.ComposerFrameByID("agent-tab")
	require.Error(t, err)
	assert.Equal(t, int32(2), calls.Load(), "after the backoff the sandbox is asked again")
}

func TestRemoteComposerFrame_AHungSandboxCostsOneBoundedRead(t *testing.T) {
	orig := composerFrameTimeout
	composerFrameTimeout = 200 * time.Millisecond
	t.Cleanup(func() { composerFrameTimeout = orig })
	release := make(chan struct{})
	w := newTabWireServer(t)
	w.mux.HandleFunc("/v1/agent/composer-frame", func(http.ResponseWriter, *http.Request) { <-release })
	srv := httptest.NewServer(w.mux)
	defer srv.Close()
	defer close(release)
	s := frameServer(t, w, srv.URL, ComposerFrameFeature)

	start := time.Now()
	_, err := s.ComposerFrameByID("agent-tab")
	require.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second, "bounded by composerFrameTimeout, not remoteAgentCallTimeout")
	start = time.Now()
	_, err = s.ComposerFrameByID("agent-tab")
	require.Error(t, err)
	assert.Less(t, time.Since(start), 100*time.Millisecond, "the backoff answers at once")
}

func TestInstanceComposerFrameAdvertised(t *testing.T) {
	assert.False(t, (&Instance{}).ComposerFrameAdvertised(), "a local session")
	w := newTabWireServer(t)
	inst := &Instance{agentSrv: frameServer(t, w, "http://127.0.0.1:1", ComposerFrameFeature)}
	assert.True(t, inst.ComposerFrameAdvertised())
	inst = &Instance{agentSrv: frameServer(t, w, "http://127.0.0.1:1", tabAPIFeature)}
	assert.False(t, inst.ComposerFrameAdvertised())
}

// The mail pump's send budget (WithSendPromptBudget) bounds a remote send
// that stalls; without one a send keeps agentSendPromptCallTimeout.
func TestRemoteSendPrompt_BudgetBoundsAStalledSend(t *testing.T) {
	release := make(chan struct{})
	w := newTabWireServer(t)
	w.mux.HandleFunc("/v1/agent/send-prompt", func(http.ResponseWriter, *http.Request) { <-release })
	srv := httptest.NewServer(w.mux)
	defer srv.Close()
	defer close(release)
	s := frameServer(t, w, srv.URL, ComposerFrameFeature)

	_, ok := SendPromptBudget(context.Background())
	assert.False(t, ok, "an ordinary send carries no budget")
	ctx := WithSendPromptBudget(context.Background(), 200*time.Millisecond)
	start := time.Now()
	status, err := sendPromptWithStatusCtx(ctx, s, "You have 1 new af message. Run: af mail check")
	require.Error(t, err)
	assert.Equal(t, PromptCouldNotConfirm, status, "cut short, the line may have landed")
	assert.Less(t, time.Since(start), 5*time.Second, "bounded by the budget, not agentSendPromptCallTimeout")
}

// A failed nudge send backs the sandbox off like a failed read: no network
// call, and "cannot tell" (never Unsupported) even from an older sandbox, so
// its text-only fallback is held too.
func TestInstanceBackOffComposerReads(t *testing.T) {
	var calls atomic.Int32
	w := newTabWireServer(t)
	w.mux.HandleFunc("/", func(http.ResponseWriter, *http.Request) { calls.Add(1) })
	srv := httptest.NewServer(w.mux)
	defer srv.Close()
	for _, features := range [][]string{{ComposerFrameFeature}, {tabAPIFeature}} {
		rs := frameServer(t, w, srv.URL, features...)
		inst := &Instance{agentSrv: rs}
		inst.BackOffComposerReads()
		_, err := rs.ComposerFrameByID("agent-tab")
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrComposerFrameUnsupported, "features %v", features)
	}
	assert.Zero(t, calls.Load())
	(&Instance{}).BackOffComposerReads() // a local session: a no-op
}

// SendPromptWithEvidenceCtx hands its context's send budget to the remote
// send: through an Instance whose agent-server is a real remote client, a
// stalled send-prompt returns within the budget. The handler answers after
// stallFor, so a link that drops the budget fails the bound in seconds
// instead of hanging for agentSendPromptCallTimeout.
func TestInstanceSendPromptWithEvidenceCtx_CarriesTheSendBudget(t *testing.T) {
	const stallFor = 12 * time.Second
	reached := make(chan struct{}, 1)
	w := newTabWireServer(t)
	w.mux.HandleFunc("/v1/agent/send-prompt", func(rw http.ResponseWriter, r *http.Request) {
		reached <- struct{}{}
		// Drain the body so the server notices the client hanging up and the
		// handler ends with the budget rather than at stallFor.
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(stallFor):
		case <-r.Context().Done():
		}
	})
	srv := httptest.NewServer(w.mux)
	defer srv.Close()
	inst, err := NewInstance(InstanceOptions{Title: "sb", Path: t.TempDir(), Program: "claude",
		RemoteAgentServer: &AgentServerEndpoint{URL: srv.URL, Token: w.token}})
	require.NoError(t, err)
	require.IsType(t, &remoteAgentServer{}, inst.AgentServer())

	ctx := WithSendPromptBudget(context.Background(), 300*time.Millisecond)
	start := time.Now()
	status, err := inst.SendPromptWithEvidenceCtx(ctx, "You have 1 new af message. Run: af mail check", time.Now)
	elapsed := time.Since(start)
	require.Error(t, err)
	assert.Equal(t, PromptCouldNotConfirm, status)
	assert.Len(t, reached, 1, "the send reached the sandbox")
	assert.Less(t, elapsed, 5*time.Second, "the budget reached the remote send")
}
