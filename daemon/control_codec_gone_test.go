package daemon

import (
	"context"
	"encoding/gob"
	"io"
	"net"
	"net/rpc"
	"sync/atomic"
	"syscall"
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

// resetAfterConn fails every read with ECONNRESET once reset is set — what a
// Unix socket reports when the client closes with a reply still unread.
type resetAfterConn struct {
	net.Conn
	reset atomic.Bool
}

func (c *resetAfterConn) Read(p []byte) (int, error) {
	if c.reset.Load() {
		return 0, syscall.ECONNRESET
	}
	return c.Conn.Read(p)
}

// readOneCall sends header+body for seq over clientConn and reads them through
// codec, returning the argv the codec stored.
func readOneCall(t *testing.T, codec *gobServerCodec, enc *gob.Encoder, seq uint64) *PruneSessionsRequest {
	t.Helper()
	sent := make(chan error, 1)
	go func() {
		if err := enc.Encode(&rpc.Request{ServiceMethod: "Control.PruneSessions", Seq: seq}); err != nil {
			sent <- err
			return
		}
		sent <- enc.Encode(&PruneSessionsRequest{RepoID: "r1"})
	}()
	var header rpc.Request
	require.NoError(t, codec.ReadRequestHeader(&header))
	body := &PruneSessionsRequest{}
	require.NoError(t, codec.ReadRequestBody(body))
	require.NoError(t, <-sent)
	return body
}

// TestControlCallContextEndsOnAnyHeaderError (#8994 review): net/rpc ends its
// read loop on EVERY header error and then waits for the handlers before it
// closes the codec, so a reset — not only EOF — must end the call's context
// at the read, or the scan runs to the end for nobody.
func TestControlCallContextEndsOnAnyHeaderError(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close() })
	conn := &resetAfterConn{Conn: serverConn}
	codec := newGobServerCodec(conn, nil, nil)
	t.Cleanup(func() { _ = codec.Close() })

	body := readOneCall(t, codec, gob.NewEncoder(clientConn), 1)
	ctx := controlCallContext(body)
	require.NoError(t, ctx.Err())

	conn.reset.Store(true)
	err := codec.ReadRequestHeader(&rpc.Request{})
	require.ErrorIs(t, err, syscall.ECONNRESET)
	assert.Error(t, ctx.Err(), "a reset ends the read loop, so it must end the call's context")
}

// TestControlCallContextsDoNotOutliveTheConnection (#8994 review): a client
// that reuses a Seq makes argvBySeq forget the first call's argv, so its
// response can never release that entry; Close must, or it stays in the
// package-level map for the daemon's life.
func TestControlCallContextsDoNotOutliveTheConnection(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close() })
	go func() { _, _ = io.Copy(io.Discard, clientConn) }() // read the responses
	codec := newGobServerCodec(serverConn, nil, nil)

	enc := gob.NewEncoder(clientConn)
	first := readOneCall(t, codec, enc, 7)
	second := readOneCall(t, codec, enc, 7)
	require.NotEqual(t, context.Background(), controlCallContext(first))
	require.NotEqual(t, context.Background(), controlCallContext(second))

	require.NoError(t, codec.WriteResponse(&rpc.Response{ServiceMethod: "Control.PruneSessions", Seq: 7}, &PruneSessionsResponse{}))
	require.NoError(t, codec.Close())
	for _, argv := range []*PruneSessionsRequest{first, second} {
		_, held := controlCallContexts.Load(argv)
		assert.False(t, held, "an entry outlived its connection")
	}
}
