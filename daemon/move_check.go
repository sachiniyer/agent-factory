package daemon

import (
	"fmt"
)

// CheckSessionMoveMethod answers whether a session can move to a backend now,
// without moving it (#8656): the TUI and web ask it when their confirmation
// opens, and `af sessions handoff --backend … --dry-run` prints it. Like the
// move, it is not served to sandbox callers.
const CheckSessionMoveMethod = "CheckSessionMove"

// MoveCheckBudget is how long a client waits for CheckSessionMove: the
// admission's own bounds on the sandbox calls and the snapshot probe.
const MoveCheckBudget = 3 * moveAdmissionTimeout

// CheckSessionMoveResponse is the move's admission, as data. Refusals are
// every reason the move would be refused, ignored files aside — text for
// people, which may change, not codes to match on; Ignored is the
// complete list of the sandbox's ignored files on a move back, which the move
// refuses unless they are confirmed for discarding (discard_ignored_paths).
type CheckSessionMoveResponse struct {
	OK       bool     `json:"ok"`
	Refusals []string `json:"refusals"`
	Ignored  []string `json:"ignored"`
}

// CheckSessionMove serves CheckSessionMoveMethod. It takes no session lock and
// writes nothing; it asks the sandbox on a move back, within that call's own
// bound.
func (s *controlServer) CheckSessionMove(req HandoffSessionRequest, resp *CheckSessionMoveResponse) error {
	if err := validateRPCRepoID(req.RepoID); err != nil {
		return err
	}
	result, err := s.manager.CheckSessionMove(req)
	if err != nil {
		return err
	}
	*resp = result
	resp.OK = true
	return nil
}

// CheckSessionMove runs a move's admission for req without its locks.
func (m *Manager) CheckSessionMove(req HandoffSessionRequest) (CheckSessionMoveResponse, error) {
	target, err := moveRequestTarget(req)
	if err != nil {
		return CheckSessionMoveResponse{}, err
	}
	instance, repoID, title, _, _, err := m.resolveActionSession(req.ID, req.Title, req.RepoID)
	if err != nil {
		return CheckSessionMoveResponse{}, err
	}
	if instance == nil {
		return CheckSessionMoveResponse{}, fmt.Errorf("session %q not found", req.Title)
	}
	toType := moveBackendTargets[target]
	// Discarding is assumed so the ignored files come back as data, not as a
	// refusal; the move itself still refuses them unless they are confirmed.
	facts, refusals := m.moveRefusals(instance, daemonInstanceKey(repoID, title), toType, toType == "local", nil)
	resp := CheckSessionMoveResponse{Refusals: refusals, Ignored: []string{}}
	if refusals == nil {
		resp.Refusals = []string{}
	}
	if toType == "local" && facts.Ignored != nil {
		resp.Ignored = facts.Ignored
	}
	return resp, nil
}
