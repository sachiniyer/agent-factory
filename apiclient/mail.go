package apiclient

import (
	"context"
	"time"
)

// CallMail calls one mailbox route, for example "SendMail", on the daemon
// this client targets — the local unix socket, or a remote daemon the
// credential is admitted to (#8235 PR 7).
func (c *Client) CallMail(method string, req, resp any) error {
	return c.call(method, req, resp)
}

// CallMailWait is CallMail with a floor on the remote request deadline: a
// `check --wait` holds its request for wait_ms, which can legitimately
// outrun the generic REST bound, so the call's deadline is at least the
// caller's wait plus slack.
func (c *Client) CallMailWait(minWait time.Duration, method string, req, resp any) error {
	return c.callCtxMin(context.Background(), minWait, method, req, resp)
}
