package app

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
)

// attentionActionInstance builds a started, mock-backed live instance carrying
// an attention request, for the `!` dismiss-verb tests (#8449 TP-1). It returns
// the request's SetAt — the keyed-clear timestamp the RPC must name.
func attentionActionInstance(t *testing.T, title string) (*session.Instance, time.Time) {
	inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: t.TempDir(), Program: "test"})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Ready)
	setAt := time.Now()
	_, err = inst.SetAttention("which file?", setAt)
	require.NoError(t, err)
	require.NotNil(t, inst.Attention())
	return inst, setAt
}

// TestHandleDismissAttention_QuietRow_NoDispatch: pressing ! on a session that
// is not asking surfaces a notice and never fires the clear RPC.
func TestHandleDismissAttention_QuietRow_NoDispatch(t *testing.T) {
	h := newTestHome(t)
	info, errorLogs := captureHomeMessageLogs(t)
	inst, err := session.NewInstance(session.InstanceOptions{Title: "worker", Path: t.TempDir(), Program: "test"})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Ready)
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)

	called := false
	restore := SetAttentionClearerForTest(func(daemon.SetAttentionRequest) error {
		called = true
		return nil
	})
	defer restore()

	_, _ = h.handleDismissAttention()
	require.False(t, called, "a quiet row must not dispatch the clear RPC")
	require.Contains(t, info.String(), "session 'worker' is not asking for attention",
		"the truthful reason for declining the action remains visible at INFO")
	require.Empty(t, errorLogs.String(),
		"a designed action refusal must not be indistinguishable from an operation failure")
}

// TestHandleDismissAttention_MarkedRow_SendsKeyedClear: pressing ! on an
// attention-marked row dispatches the daemon's keyed clear — Clear plus the
// set_at of the request the row showed, so a newer request survives it (the
// web chip ×'s exact contract).
func TestHandleDismissAttention_MarkedRow_SendsKeyedClear(t *testing.T) {
	h := newTestHome(t)
	inst, setAt := attentionActionInstance(t, "worker")
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)

	var gotRequest daemon.SetAttentionRequest
	restore := SetAttentionClearerForTest(func(request daemon.SetAttentionRequest) error {
		gotRequest = request
		return nil
	})
	defer restore()

	_, cmd := h.handleDismissAttention()
	require.NotNil(t, cmd, "a marked row must dispatch a dismiss command")
	msg := cmd()
	done, ok := msg.(attentionDismissedMsg)
	require.True(t, ok, "the command must emit attentionDismissedMsg")
	require.NoError(t, done.err)
	require.Equal(t, daemon.SetAttentionRequest{
		ID: inst.ID, Title: inst.Title, RepoID: h.repoID,
		Clear: true, SetAt: setAt.UTC().Format(time.RFC3339Nano),
	}, gotRequest, "the clear must be keyed to the request the row showed")
	require.Empty(t, gotRequest.Reason, "a dismiss never raises — it sends no reason")
	require.Equal(t, setAt.UTC(), done.setAt.UTC(),
		"the completion message carries the same key for the optimistic local clear")
}

// TestHandleDismissAttention_NoRow_Notice: ! with no session under the cursor
// answers with the row-verb notice and fires nothing.
func TestHandleDismissAttention_NoRow_Notice(t *testing.T) {
	h := newTestHome(t)
	info, _ := captureHomeMessageLogs(t)

	called := false
	restore := SetAttentionClearerForTest(func(daemon.SetAttentionRequest) error {
		called = true
		return nil
	})
	defer restore()

	_, _ = h.handleDismissAttention()
	require.False(t, called)
	require.Contains(t, info.String(), "No session under the cursor")
}

// TestDismissAttentionCmd_SurfacesError: a daemon rejection is carried back on
// the completion message (handled into the error box; the request stays).
func TestDismissAttentionCmd_SurfacesError(t *testing.T) {
	h := newTestHome(t)
	restore := SetAttentionClearerForTest(func(daemon.SetAttentionRequest) error {
		return errors.New("session is not live")
	})
	defer restore()

	target := sessionActionTarget{id: "worker-id", title: "worker", repoID: h.repoID}
	msg := h.dismissAttentionCmd(target, time.Now(), false)()
	done, ok := msg.(attentionDismissedMsg)
	require.True(t, ok)
	require.Error(t, done.err)
}

// TestHandleAttentionDismissed_ClearsLocallyKeyed: on a successful dismiss the
// local row's request clears immediately — keyed, so a newer request the agent
// raised since the keypress survives the optimistic clear too.
func TestHandleAttentionDismissed_ClearsLocallyKeyed(t *testing.T) {
	h := newTestHome(t)
	inst, setAt := attentionActionInstance(t, "worker")
	h.store.AddInstance(inst)
	target := captureSessionActionTarget(inst, h.repoID)

	_, _ = h.handleAttentionDismissed(attentionDismissedMsg{target: target, setAt: setAt})
	require.Nil(t, inst.Attention(), "a successful dismiss must clear the local request")
}

func TestHandleAttentionDismissed_KeepsNewerRequest(t *testing.T) {
	h := newTestHome(t)
	inst, setAt := attentionActionInstance(t, "worker")
	h.store.AddInstance(inst)
	target := captureSessionActionTarget(inst, h.repoID)

	newer := setAt.Add(time.Minute)
	_, err := inst.SetAttention("a newer question", newer)
	require.NoError(t, err)

	_, _ = h.handleAttentionDismissed(attentionDismissedMsg{target: target, setAt: setAt})
	require.NotNil(t, inst.Attention(),
		"the keyed clear must not retire a request raised after the one it named")
	require.Equal(t, "a newer question", inst.Attention().Reason)
}

func TestHandleAttentionDismissed_FailureKeepsRequest(t *testing.T) {
	h := newTestHome(t)
	inst, setAt := attentionActionInstance(t, "worker")
	h.store.AddInstance(inst)
	target := captureSessionActionTarget(inst, h.repoID)

	_, _ = h.handleAttentionDismissed(attentionDismissedMsg{
		target: target, setAt: setAt,
		err: errors.New("daemon refused"),
	})
	require.NotNil(t, inst.Attention(), "a failed dismiss must not clear the local request")
}
