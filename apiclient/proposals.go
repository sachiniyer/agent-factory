package apiclient

import "github.com/sachiniyer/agent-factory/daemon"

// CallProposal calls one proposal route, for example "ListProposals", on the
// daemon this client targets.
func (c *Client) CallProposal(method string, req, resp any) error {
	return c.call(method, req, resp)
}

// The proposal verbs behind the TUI's proposal picker (#8449 TP-8), as typed
// calls over the same routes the web's Proposal modal and the CLI's
// `af proposal start|attach|detach` use. Each sends exactly the request it is
// given; the TUI addresses the project by session_id, as the web does.

// ListProposals lists the proposals of a project, newest edit first, over
// /v1/ListProposals.
func (c *Client) ListProposals(req daemon.ListProposalsRequest) (daemon.ListProposalsResponse, error) {
	var resp daemon.ListProposalsResponse
	if err := c.call("ListProposals", req, &resp); err != nil {
		return daemon.ListProposalsResponse{}, err
	}
	return resp, nil
}

// StartProposal creates a proposal from the doc templates and attaches the
// session to it, over /v1/StartProposal.
func (c *Client) StartProposal(req daemon.StartProposalRequest) (daemon.StartProposalResponse, error) {
	var resp daemon.StartProposalResponse
	if err := c.call("StartProposal", req, &resp); err != nil {
		return daemon.StartProposalResponse{}, err
	}
	return resp, nil
}

// AttachProposal attaches the session to an existing proposal, over
// /v1/AttachProposal.
func (c *Client) AttachProposal(req daemon.AttachProposalRequest) (daemon.AttachProposalResponse, error) {
	var resp daemon.AttachProposalResponse
	if err := c.call("AttachProposal", req, &resp); err != nil {
		return daemon.AttachProposalResponse{}, err
	}
	return resp, nil
}

// DetachProposal drops the session's proposal attachment and closes its Docs
// tabs, over /v1/DetachProposal.
func (c *Client) DetachProposal(req daemon.DetachProposalRequest) (daemon.DetachProposalResponse, error) {
	var resp daemon.DetachProposalResponse
	if err := c.call("DetachProposal", req, &resp); err != nil {
		return daemon.DetachProposalResponse{}, err
	}
	return resp, nil
}

// GetProposal reads a proposal's docs and open-question count, over
// /v1/GetProposal — what the TUI's read-only Docs view (#8449 TP-9) draws its
// doc strip from.
func (c *Client) GetProposal(req daemon.GetProposalRequest) (daemon.GetProposalResponse, error) {
	var resp daemon.GetProposalResponse
	if err := c.call("GetProposal", req, &resp); err != nil {
		return daemon.GetProposalResponse{}, err
	}
	return resp, nil
}

// ReadProposalDoc reads one doc's text, over /v1/ReadProposalDoc.
func (c *Client) ReadProposalDoc(req daemon.ReadProposalDocRequest) (daemon.ReadProposalDocResponse, error) {
	var resp daemon.ReadProposalDocResponse
	if err := c.call("ReadProposalDoc", req, &resp); err != nil {
		return daemon.ReadProposalDocResponse{}, err
	}
	return resp, nil
}
