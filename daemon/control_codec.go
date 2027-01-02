package daemon

import (
	"bufio"
	"context"
	"encoding/gob"
	"errors"
	"io"
	"net"
	"net/rpc"
	"sync"
)

// gobServerCodec mirrors net/rpc's unexported gobServerCodec — ServeConn
// builds that one internally, so hooking reply completion (#5182) means
// supplying the codec ourselves through ServeCodec. The wire format is
// unchanged: gob request/response header, gob body, one buffered flush per
// message.
type gobServerCodec struct {
	rwc     io.ReadWriteCloser
	dec     *gob.Decoder
	enc     *gob.Encoder
	encBuf  *bufio.Writer
	pending *pendingUntracks
	closed  bool

	// curSeq is the Seq of the most recently read request header. Reads are
	// serialized on the connection's single read loop, so it needs no mutex.
	// argvBySeq maps that Seq to the argv pointer net/rpc decoded the request
	// into — the same pointer the service method receives as req and teardown
	// handlers park their unregister under (trackTeardownRequester).
	// WriteResponse consumes it, so an errored response — where sendResponse
	// replaces the handler's reply with the invalidRequest sentinel — still
	// finds and releases exactly its own call's registration (#5186).
	curSeq    uint64
	seqMu     sync.Mutex
	argvBySeq map[uint64]any

	// calls is the daemon's in-flight handler registry (#7393). Every request
	// header read successfully is answered by exactly one WriteResponse —
	// net/rpc answers even an unreadable body or unknown method — so a call is
	// recorded at the header and released at its response, and stays on record
	// for exactly as long as its handler runs. doneBySeq holds the release for
	// each Seq; a slice, so a client that reuses a Seq cannot orphan an entry.
	calls     *inflightCalls
	doneBySeq map[uint64][]func()

	// gone is done once the peer can no longer be read — it closed the
	// connection or went away (#8994). net/rpc gives a handler no context, so
	// a handler that wants to stop when its client leaves looks this up by its
	// argv pointer (controlCallContext).
	gone     context.Context
	markGone context.CancelFunc
	// held is every argv this codec stored in controlCallContexts and has not
	// released, guarded by seqMu. Close releases what is left, so no entry
	// outlives its connection — a client reusing a Seq would otherwise orphan
	// one in the package-level map, where argvBySeq's overwrite cannot reach.
	held map[any]struct{}
}

// controlCallContexts maps a control-socket call's argv pointer to its
// connection's gone context, for as long as the call is in flight.
var controlCallContexts sync.Map

// controlCallContext is the context a control-socket handler taking a pointer
// request runs under: done once the client that sent argv has gone away. Any
// other argv — an HTTP request, a direct call — gets context.Background().
func controlCallContext(argv any) context.Context {
	if ctx, ok := controlCallContexts.Load(argv); ok {
		return ctx.(context.Context)
	}
	return context.Background()
}

func newGobServerCodec(conn net.Conn, pending *pendingUntracks, calls *inflightCalls) *gobServerCodec {
	encBuf := bufio.NewWriter(conn)
	gone, markGone := context.WithCancel(context.Background())
	return &gobServerCodec{
		gone:      gone,
		markGone:  markGone,
		rwc:       conn,
		dec:       gob.NewDecoder(conn),
		enc:       gob.NewEncoder(encBuf),
		encBuf:    encBuf,
		pending:   pending,
		argvBySeq: make(map[uint64]any),
		held:      make(map[any]struct{}),
		calls:     calls,
		doneBySeq: make(map[uint64][]func()),
	}
}

func (c *gobServerCodec) ReadRequestHeader(r *rpc.Request) error {
	err := c.dec.Decode(r)
	if err == nil {
		c.curSeq = r.Seq
		if c.calls != nil {
			done := c.calls.begin("control RPC " + r.ServiceMethod)
			c.seqMu.Lock()
			c.doneBySeq[r.Seq] = append(c.doneBySeq[r.Seq], done)
			c.seqMu.Unlock()
		}
		return nil
	}
	// EVERY header error ends net/rpc's read loop (readRequestHeader returns
	// keepReading=false for all of them; only errors after a good header —
	// an unreadable body, an unknown method — get an in-band response and
	// reading resumes). ServeCodec then waits for every handler before it
	// calls Close, so the calls still running learn their client is gone here
	// or not at all — on a reset or a corrupt header as much as on EOF (#8994).
	c.markGone()
	// A peer that can no longer be read can never receive a reply still owed —
	// a parked unregister keyed to that reply would hold its requester exempt
	// forever even though nothing is listening (Codex on #5186). Only the
	// end-of-stream cases drain: after a corrupt header the peer may still be
	// reading the replies it is owed.
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		if c.pending != nil {
			c.pending.drain()
		}
	}
	return err
}

func (c *gobServerCodec) ReadRequestBody(body any) error {
	if err := c.dec.Decode(body); err != nil {
		return err
	}
	if body != nil {
		c.seqMu.Lock()
		c.argvBySeq[c.curSeq] = body
		// Close marks gone before it takes seqMu to release held, so a body
		// read racing Close cannot store an entry nothing would release.
		if c.gone.Err() == nil {
			c.held[body] = struct{}{}
			controlCallContexts.Store(body, c.gone)
		}
		c.seqMu.Unlock()
	}
	return nil
}

// WriteResponse encodes the reply and flushes it into the socket — a nil
// return means this answer is already past us and cannot be lost on our side.
// The request's argv pointer — recorded at ReadRequestBody — is what the
// teardown handler parked its unregister under, so releasing by it frees the
// exemption of the call this response answers and no other, on success and on
// handler error alike. A multiplexed Ping reply, a request that never reached
// a handler (unreadable body, unknown method — net/rpc answers those without
// dispatching), or any non-teardown response simply finds no parked entry
// (#5182, Codex on #5186).
func (c *gobServerCodec) WriteResponse(r *rpc.Response, body any) error {
	c.seqMu.Lock()
	argv, registered := c.argvBySeq[r.Seq]
	if registered {
		delete(c.argvBySeq, r.Seq)
		delete(c.held, argv)
		controlCallContexts.Delete(argv)
	}
	var done func()
	if dones := c.doneBySeq[r.Seq]; len(dones) > 0 {
		done = dones[0]
		if len(dones) == 1 {
			delete(c.doneBySeq, r.Seq)
		} else {
			c.doneBySeq[r.Seq] = dones[1:]
		}
	}
	c.seqMu.Unlock()
	// The handler has returned by the time its response is written, whether
	// or not the write below succeeds.
	if done != nil {
		done()
	}
	// Only the gate's own refusal may lead with a lifecycle refusal's code
	// (#7480).
	r.Error = controlSocketErrorText(r.Error)
	if err := c.enc.Encode(r); err != nil {
		return c.fail(err)
	}
	if err := c.enc.Encode(body); err != nil {
		return c.fail(err)
	}
	if err := c.encBuf.Flush(); err != nil {
		return c.fail(err)
	}
	if registered && c.pending != nil {
		c.pending.releaseFor(argv)
	}
	return nil
}

// fail closes the codec on a response-write error. net/rpc's sendResponse
// discards the returned error and continues serving the connection, so an
// encoder that can no longer write would keep every parked unregister exempt
// forever — no response can release what can never be sent. Closing drains
// the whole pending set (the transport is dead; nothing it owed can be
// delivered) and fails the read loop, which is how ServeCodec learns to stop
// (Codex on #5186).
func (c *gobServerCodec) fail(err error) error {
	_ = c.encBuf.Flush()
	_ = c.Close()
	return err
}

func (c *gobServerCodec) Close() error {
	if c.closed {
		return nil
	}
	c.closed = true
	c.markGone()
	c.seqMu.Lock()
	for argv := range c.held {
		controlCallContexts.Delete(argv)
	}
	clear(c.held)
	c.seqMu.Unlock()
	// The connection is dead: anything still parked belongs to a reply the
	// client will never read — release it rather than exempt the requester
	// forever (#5182).
	if c.pending != nil {
		c.pending.drain()
	}
	// argvBySeq is intentionally NOT nilled: the read goroutine can still be
	// inside ReadRequestBody while a concurrent WriteResponse failure closes
	// us, and assigning into a nil map panics. The map dies with the codec.
	return c.rwc.Close()
}
