package daemon

import (
	"github.com/sachiniyer/agent-factory/internal/runtimetoken"
	"github.com/sachiniyer/agent-factory/proposal"
	"github.com/sachiniyer/agent-factory/session"
)

// ProposalUncheckpointed answers, from inside the sandbox, which files of the
// session's proposal working copy were never checkpointed (#8654): the daemon
// asks before an archive that removes the session directory. A sandbox with no
// working copy answers with none.
func (hs *headlessServer) ProposalUncheckpointed(_ struct{}, resp *session.ProposalUncheckpointedResp) error {
	dir, err := runtimetoken.SessionDir()
	if err != nil {
		return err
	}
	wc, err := proposal.OpenWorkingCopy(dir)
	if err != nil {
		return err
	}
	resp.Path = wc.Path()
	resp.Files, err = wc.Uncheckpointed()
	return err
}
