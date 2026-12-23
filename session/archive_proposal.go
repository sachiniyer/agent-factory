package session

import (
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/log"
)

// An archive that removes a sandbox's session directory removes the proposal
// working copy in it (#8654), and that copy lives outside the git worktree the
// archive pushes. So before such an archive the daemon asks the in-sandbox
// agent-server which of its files were never checkpointed, and refuses while
// there are any. The agent-server answers for every sandbox kind (docker, ssh,
// sandbox, hook) over the transport the archive's own push uses; a remote shell
// exists for ssh/sandbox/provision_cmd sandboxes only.

// AgentProposalUncheckpointedPath is the agent-server route that lists them.
const AgentProposalUncheckpointedPath = "/v1/agent/proposal-uncheckpointed"

// ProposalUncheckpointedResp is that route's reply: the files, relative to Path,
// the working copy's directory in the sandbox.
type ProposalUncheckpointedResp struct {
	Path  string   `json:"path"`
	Files []string `json:"files"`
}

func (s *remoteAgentServer) proposalUncheckpointed() (ProposalUncheckpointedResp, error) {
	var resp ProposalUncheckpointedResp
	err := s.rc.call(AgentProposalUncheckpointedPath, struct{}{}, &resp)
	return resp, err
}

// RefuseDroppingProposalEdits refuses an archive that removes this sandbox
// session's directory while its proposal working copy holds files that were
// never checkpointed. pushAsked is whether the caller passed push, which names
// the way to keep the directory instead. A sandbox that cannot be asked, or
// whose agent-server predates the route, is not refused here: the archive goes
// on as it always has, and its push is what finds an unreachable sandbox.
func (i *Instance) RefuseDroppingProposalEdits(pushAsked bool) error {
	rs, ok := i.AgentServer().(*remoteAgentServer)
	if !ok {
		return nil
	}
	got, err := rs.proposalUncheckpointed()
	if err != nil {
		log.InfoLog.Printf("archive of %q: cannot ask the sandbox for uncheckpointed proposal edits, archiving as before: %v", i.Title, err)
		return nil
	}
	if len(got.Files) == 0 {
		return nil
	}
	keep := ""
	if pushAsked && i.CanPreserveWorkspace() {
		keep = ", archive without --push to keep the session directory on its host,"
	}
	return fmt.Errorf("cannot archive session %q: this archive removes its sandbox, and the proposal working copy there holds text that was never checkpointed: %s in %s. Run af proposal checkpoint in the session (a file that is not a doc of the proposal has to be moved out or added by the user)%s or archive again with --force to drop them",
		i.Title, strings.Join(got.Files, ", "), got.Path, keep)
}
