package daemon

import (
	"fmt"

	"github.com/sachiniyer/agent-factory/proposal"
)

// The proposal routes (docs/dev/proposals/proposal-mode/api.md). A request that
// is not session-only names its project with exactly one of SessionID, RepoID or
// RepoPath; RepoPath is a path on the daemon host.

type ListProposalsRequest struct {
	SessionID string `json:"session_id,omitempty"`
	RepoID    string `json:"repo_id,omitempty"`
	RepoPath  string `json:"repo_path,omitempty"`
}

type ListProposalsResponse struct {
	Proposals []proposal.Summary `json:"proposals"`
}

type GetProposalRequest struct {
	SessionID string `json:"session_id,omitempty"`
	RepoID    string `json:"repo_id,omitempty"`
	RepoPath  string `json:"repo_path,omitempty"`
	Slug      string `json:"slug"`
}

type GetProposalResponse = proposal.Detail

type StartProposalRequest struct {
	SessionID string `json:"session_id"`
	Slug      string `json:"slug"`
	// Docs lists the doc names to create; empty means the built-in templates.
	Docs []string `json:"docs,omitempty"`
	// DeliverRules asks the daemon to deliver the proposal's rules to the
	// session's agent as a prompt, the way a CLI run inside the session shows
	// them. The web sets it; a request without it gets the rules back in the
	// reply only, and rules_delivery reports what the delivery did.
	DeliverRules bool `json:"deliver_rules,omitempty"`
}

type StartProposalResponse = proposal.Summary

type AttachProposalRequest struct {
	SessionID string `json:"session_id"`
	// Slug is the proposal to attach to; empty reports the current one.
	Slug string `json:"slug,omitempty"`
	// DeliverRules is StartProposal's flag: the daemon briefs the agent itself.
	DeliverRules bool `json:"deliver_rules,omitempty"`
	// WorkingCopy says the caller keeps a working copy of the docs: the af in
	// an off-box session's sandbox (#8654). A sandbox credential must set it,
	// so an older in-sandbox af, which would point the agent at no docs, is
	// refused instead.
	WorkingCopy bool `json:"working_copy,omitempty"`
}

type AttachProposalResponse = proposal.Summary

type DetachProposalRequest struct {
	SessionID string `json:"session_id"`
}

type DetachProposalResponse = proposal.DetachResult

type AddProposalDocRequest struct {
	SessionID string `json:"session_id,omitempty"`
	RepoID    string `json:"repo_id,omitempty"`
	RepoPath  string `json:"repo_path,omitempty"`
	Slug      string `json:"slug"`
	Name      string `json:"name"`
	// Author is human, agent or external; agent needs SessionID.
	Author string `json:"author"`
}

type AddProposalDocResponse = proposal.DocResult

type RemoveProposalDocRequest struct {
	SessionID string `json:"session_id,omitempty"`
	RepoID    string `json:"repo_id,omitempty"`
	RepoPath  string `json:"repo_path,omitempty"`
	Slug      string `json:"slug"`
	Doc       string `json:"doc"`
	// Author is human, agent or external; agent needs SessionID.
	Author string `json:"author"`
}

type RemoveProposalDocResponse = proposal.DocResult

type ReadProposalDocRequest struct {
	SessionID string `json:"session_id,omitempty"`
	RepoID    string `json:"repo_id,omitempty"`
	RepoPath  string `json:"repo_path,omitempty"`
	Slug      string `json:"slug"`
	Doc       string `json:"doc"`
}

type ReadProposalDocResponse = proposal.ReadResult

type SaveProposalDocRequest struct {
	SessionID string `json:"session_id,omitempty"`
	RepoID    string `json:"repo_id,omitempty"`
	RepoPath  string `json:"repo_path,omitempty"`
	Slug      string `json:"slug"`
	Doc       string `json:"doc"`
	Text      string `json:"text"`
	// Base is the commit of the last read or save of this doc.
	Base string `json:"base"`
	// Writer names the editor that sent the save (a Docs tab's sync) and Seq counts its saves
	// upward. A save whose Seq is not above the highest the daemon has seen from that Writer
	// for the doc is refused (409, proposal_stale_save): a request that outlived its client
	// must not land after the writer's later saves. Both omitted: no fence.
	Writer string `json:"writer,omitempty"`
	Seq    int64  `json:"seq,omitempty"`
}

type SaveProposalDocResponse = proposal.SaveDocResult

type WriteProposalDocRequest struct {
	SessionID string `json:"session_id,omitempty"`
	RepoID    string `json:"repo_id,omitempty"`
	RepoPath  string `json:"repo_path,omitempty"`
	Slug      string `json:"slug"`
	Doc       string `json:"doc"`
	Text      string `json:"text"`
	// Author is human, agent or external; agent needs SessionID.
	Author string `json:"author"`
}

type WriteProposalDocResponse = proposal.DocResult

type PullProposalChangesRequest struct {
	SessionID string `json:"session_id"`
	// Slug names the proposal a working copy holds (#8654): when the session
	// is attached to another one, nothing changes and the cursor stays. A
	// sandbox credential must send it; empty otherwise means the attached one.
	Slug string `json:"slug,omitempty"`
}

type PullProposalChangesResponse = proposal.Changes

type CheckpointProposalRequest struct {
	SessionID string `json:"session_id"`
	// WorkingCopy makes this an off-box session's checkpoint of its working
	// copy (#8654): only Docs, each doc it changed with the commit it read the
	// doc at, is committed, and an empty Docs commits nothing. Without it the
	// daemon commits the store's files on disk, which a sandbox cannot see, so
	// a sandbox credential must set it. A flag rather than nil-versus-empty
	// Docs, because gob decodes an empty slice as nil.
	WorkingCopy bool                 `json:"working_copy,omitempty"`
	Docs        []proposal.DocUpload `json:"docs,omitempty"`
	// Slug names the proposal the working copy's docs belong to: when the
	// session is attached to another one, nothing is written, so one
	// proposal's text never lands in another. A sandbox credential must send
	// it with working_copy.
	Slug string `json:"slug,omitempty"`
}

type CheckpointProposalResponse = proposal.Checkpoint

func errUnknownProposalMethod(method string) error {
	return fmt.Errorf("internal: %q is not a proposal route", method)
}
