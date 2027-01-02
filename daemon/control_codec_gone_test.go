package daemon

import (
	"context"
	"encoding/gob"
	"io"
	"net"
	"net/rpc"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestControlCallContextEndsWhenTheClientGoes (#8994): a control-socket call
// taking a pointer request runs under a context that is live while its client
// is connected and done once the client goes away, so a prune dry run stops
// instead of keeping four git processes busy for nobody. The entry is released
// with the call's response, and an argv the codec never saw reads Background.
func TestControlCallContextEndsWhenTheClientGoes(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	codec := newGobServerCodec(serverConn, nil, nil)
	t.Cleanup(func() { _ = codec.Close() })

	sent := make(chan error, 1)
	go func() {
		enc := gob.NewEncoder(clientConn)
		if err := enc.Encode(&rpc.Request{ServiceMethod: "Control.PruneSessions", Seq: 7}); err != nil {
			sent <- err
			return
		}
		sent <- enc.Encode(&PruneSessionsRequest{RepoID: "r1", OlderThan: "720h"})
	}()

	var header rpc.Request
	require.NoError(t, codec.ReadRequestHeader(&header))
	body := &PruneSessionsRequest{}
	require.NoError(t, codec.ReadRequestBody(body))
	require.NoError(t, <-sent)

	ctx := controlCallContext(body)
	require.NoError(t, ctx.Err(), "the client is still connected")
	assert.Equal(t, context.Background(), controlCallContext(&PruneSessionsRequest{}),
		"an argv the codec never read has no connection to watch")

	// The read loop is already waiting for the next request while the handler
	// runs; the client leaving ends that read, and with it the call's context.
	readErr := make(chan error, 1)
	go func() { readErr <- codec.ReadRequestHeader(&rpc.Request{}) }()
	require.NoError(t, clientConn.Close())
	select {
	case err := <-readErr:
		require.ErrorIs(t, err, io.EOF)
	case <-time.After(5 * time.Second):
		t.Fatal("the read loop did not notice the client leaving")
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the call's context is still live after its client went away")
	}

	_ = codec.WriteResponse(&rpc.Response{ServiceMethod: header.ServiceMethod, Seq: header.Seq}, &PruneSessionsResponse{})
	assert.Equal(t, context.Background(), controlCallContext(body), "the response releases the entry")
}
