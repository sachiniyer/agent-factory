package daemon

import (
	"context"
	"errors"

	"github.com/sachiniyer/agent-factory/proposal"
)

// The proposal routes a sandbox credential reaches (#8654): the five an
// off-box session's own af needs to keep a working copy of its proposal in
// its sandbox. The credential's session replaces the request's session_id,
// so a bound caller attaches, reads, pulls and checkpoints only as itself, in
// its own project. Reads are limited to the proposal it is attached to, and
// a checkpoint commits only the text it sends, never the store's files on
// disk. The operator's socket and token keep the unscoped handlers.

// Each refusal text is a constant (sandboxRefusal).
const (
	refuseProposalUnavailable = "that proposal is not available to this credential"
	refuseProposalNotAttached = "this session is not attached to a proposal: run af proposal attach <slug>"
	refuseProposalOldClient   = "the af in this sandbox is too old to keep a proposal working copy; it needs the daemon's af version"
	refuseProposalOtherSlug   = "this session is attached to another proposal than the working copy's: nothing was changed"
)

// proposalScopedError keeps the one failure a bound caller must be able to
// read. Any other error goes through the response boundary's generic text.
func proposalScopedError(err error) error {
	switch {
	case errors.Is(err, proposal.ErrNotAttached):
		return sandboxRefusal(refuseProposalNotAttached)
	case errors.Is(err, proposal.ErrOtherProposal):
		return sandboxRefusal(refuseProposalOtherSlug)
	}
	return err
}

// proposalOwner is the bound session a scoped proposal request acts as. Like
// every acting route, it requires the session to be tracked: a create that has
// not committed has no authority yet.
func (s *controlServer) proposalOwner(ctx context.Context) (owner string, bound bool, err error) {
	owner, bound = sandboxOwner(ctx)
	if bound {
		_, err = s.manager.sandboxProjectOf(owner)
	}
	return owner, bound, err
}

func (s *controlServer) attachProposalScoped(ctx context.Context, req AttachProposalRequest, resp *AttachProposalResponse) error {
	owner, ok, err := s.proposalOwner(ctx)
	if !ok {
		return s.AttachProposal(req, resp)
	} else if err != nil {
		return err
	}
	if !req.WorkingCopy {
		return sandboxRefusal(refuseProposalOldClient)
	}
	if err := s.requireStateMutationAdmission(); err != nil {
		return err
	}
	svc := s.manager.proposalService()
	// One answer for a slug that is missing, malformed or in another project:
	// the session's own project is the only one it can name.
	if req.Slug != "" {
		if _, err := svc.Get(proposal.Target{SessionID: owner}, req.Slug); err != nil {
			return sandboxRefusal(refuseProposalUnavailable)
		}
	}
	out, err := svc.AttachWorkingCopy(owner, req.Slug)
	if err != nil {
		return proposalScopedError(err)
	}
	*resp = *out
	return nil
}

func (s *controlServer) detachProposalScoped(ctx context.Context, req DetachProposalRequest, resp *DetachProposalResponse) error {
	owner, ok, err := s.proposalOwner(ctx)
	if err != nil {
		return err
	} else if ok {
		req.SessionID = owner
	}
	return s.DetachProposal(req, resp)
}

func (s *controlServer) readProposalDocScoped(ctx context.Context, req ReadProposalDocRequest, resp *ReadProposalDocResponse) error {
	owner, ok, err := s.proposalOwner(ctx)
	if !ok {
		return s.ReadProposalDoc(req, resp)
	} else if err != nil {
		return err
	}
	// The same refusal for a slug in another project, one this session is not
	// attached to, and no attachment at all: the route is no existence oracle.
	if slug, err := s.manager.proposalService().Attached(owner); err != nil || slug == "" || slug != req.Slug {
		return sandboxRefusal(refuseProposalUnavailable)
	}
	return s.ReadProposalDoc(ReadProposalDocRequest{SessionID: owner, Slug: req.Slug, Doc: req.Doc}, resp)
}

func (s *controlServer) pullProposalChangesScoped(ctx context.Context, req PullProposalChangesRequest, resp *PullProposalChangesResponse) error {
	owner, ok, err := s.proposalOwner(ctx)
	if !ok {
		return s.PullProposalChanges(req, resp)
	} else if err != nil {
		return err
	}
	// The working copy names its proposal, so a session attached elsewhere
	// since never pulls another proposal's edits into it.
	if req.Slug == "" {
		return sandboxRefusal(refuseProposalOldClient)
	}
	return proposalScopedError(s.PullProposalChanges(PullProposalChangesRequest{SessionID: owner, Slug: req.Slug}, resp))
}

func (s *controlServer) checkpointProposalScoped(ctx context.Context, req CheckpointProposalRequest, resp *CheckpointProposalResponse) error {
	owner, ok, err := s.proposalOwner(ctx)
	if !ok {
		return s.CheckpointProposal(req, resp)
	} else if err != nil {
		return err
	}
	// Without working_copy this is an older af's on-disk checkpoint, which
	// would commit the store's files, edited by local sessions, under this
	// session's name.
	// Without slug the docs could land in a proposal the session was attached
	// to after the working copy was made.
	if !req.WorkingCopy || req.Slug == "" {
		return sandboxRefusal(refuseProposalOldClient)
	}
	return proposalScopedError(s.CheckpointProposal(CheckpointProposalRequest{SessionID: owner, WorkingCopy: true, Docs: req.Docs, Slug: req.Slug}, resp))
}
