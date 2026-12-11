package daemon

import (
	"errors"
	"net/rpc"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests for #8286's mixed-version rule on the socket transport — the same
// fail-closed gate the HTTP client applies (apiclient/prune_forget_test.go
// covers that twin). A forget-carrying prune goes to
// PruneSessionsForgetRecord so the method itself is the capability check: a
// daemon that predates it answers net/rpc's "can't find method", which is
// definitive proof it would have decoded the request without forget_only —
// an apply bound only by forget_only would arrive with only EMPTY and read
// as an UNRESTRICTED plan-and-apply. The refusal lands instead. No Ping
// probe decides, because a probe is never affine with the mutation it
// predicts.

func TestPruneSessionsForgetRefusesOnAPreCapabilityDaemon(t *testing.T) {
	var methodSent string
	old := callPruneSessionsRPC
	callPruneSessionsRPC = func(method string, _ PruneSessionsRequest, _ *PruneSessionsResponse) daemonCallAttempt {
		methodSent = method
		// net/rpc's verbatim answer when the method set has no such method.
		return daemonCallAttempt{
			err:            rpc.ServerError("rpc: can't find method Control.PruneSessionsForgetRecord"),
			requestStarted: true,
		}
	}
	t.Cleanup(func() { callPruneSessionsRPC = old })

	_, err := PruneSessions(PruneSessionsRequest{
		RepoID: "r1", OlderThan: "720h", Apply: true, ForgetRecord: true,
		ForgetOnly: []string{"stale-1"},
	})
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrPruneForgetUnsupported),
		"a daemon that lacks the forget method must refuse the send, got %v", err)
	assert.Equal(t, "PruneSessionsForgetRecord", methodSent,
		"a forget-carrying request must reach the forget method — that is the capability check")
}

func TestPruneSessionsForgetKeepsOtherTransportErrorsActionable(t *testing.T) {
	old := callPruneSessionsRPC
	callPruneSessionsRPC = func(_ string, _ PruneSessionsRequest, _ *PruneSessionsResponse) daemonCallAttempt {
		return daemonCallAttempt{err: errors.New("socket unreadable"), requestStarted: true}
	}
	t.Cleanup(func() { callPruneSessionsRPC = old })

	_, err := PruneSessions(PruneSessionsRequest{
		RepoID: "r1", OlderThan: "720h", Apply: true, ForgetRecord: true,
	})
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrPruneForgetUnsupported),
		"only 'can't find method' maps to the sentinel — an unrelated transport error stays itself, got %v", err)
}

func TestPruneSessionsUnflaggedUsesThePlainMethod(t *testing.T) {
	var methodSent string
	old := callPruneSessionsRPC
	callPruneSessionsRPC = func(method string, _ PruneSessionsRequest, _ *PruneSessionsResponse) daemonCallAttempt {
		methodSent = method
		return daemonCallAttempt{err: errors.New("no daemon in sandbox")}
	}
	t.Cleanup(func() { callPruneSessionsRPC = old })

	_, err := PruneSessions(PruneSessionsRequest{RepoID: "r1", OlderThan: "720h"})
	require.Error(t, err, "no daemon answers in the test sandbox")
	assert.Equal(t, "PruneSessions", methodSent,
		"a flag-free prune keeps every daemon vintage")
	assert.False(t, errors.Is(err, ErrPruneForgetUnsupported))
}
