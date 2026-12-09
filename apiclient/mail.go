package apiclient

// CallMail calls one mailbox route, for example "SendMail", on the daemon
// this client targets. The mailbox is local-only (#8235 PR 2): callers reach
// it through the unix socket, so in practice this serves the targeted-daemon
// testing path rather than a remote target.
func (c *Client) CallMail(method string, req, resp any) error {
	return c.call(method, req, resp)
}
