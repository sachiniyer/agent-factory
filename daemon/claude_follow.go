package daemon

import (
	"context"
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// FollowClaudeConversationRequest is what af's SessionStart hook in a Claude
// session's agent tab reports (#8670): the session's stable id, the pane's
// tmux session and AF_SESSION_GEN, the conversation Claude started or resumed,
// the SessionStart source, and when the hook began.
type FollowClaudeConversationRequest struct {
	ID             string    `json:"id"`
	TmuxName       string    `json:"tmux_name"`
	Generation     string    `json:"generation"`
	ConversationID string    `json:"conversation_id"`
	Source         string    `json:"source"`
	StartedAt      time.Time `json:"started_at"`
}

// FollowClaudeConversationResponse says whether the record changed, and for a
// refusal whether the hook should retry (an operation owns the record) and why.
type FollowClaudeConversationResponse = session.ClaudeHookResult

func (req FollowClaudeConversationRequest) report() session.ClaudeHookReport {
	return session.ClaudeHookReport{
		TmuxName:       req.TmuxName,
		Generation:     req.Generation,
		ConversationID: req.ConversationID,
		Source:         req.Source,
		StartedAt:      req.StartedAt,
	}
}

// FollowClaudeConversation is the control-socket method a local session's
// hook calls; the HTTP route below serves remote and sandbox callers.
func (s *controlServer) FollowClaudeConversation(req FollowClaudeConversationRequest, resp *FollowClaudeConversationResponse) error {
	return s.followClaudeConversationScoped(context.Background(), req, resp)
}

// followClaudeConversationScoped is the route's handler. A sandbox credential
// may report only for its own bound session.
func (s *controlServer) followClaudeConversationScoped(ctx context.Context, req FollowClaudeConversationRequest, resp *FollowClaudeConversationResponse) error {
	owner, sandboxed := sandboxOwner(ctx)
	if sandboxed && req.ID != owner {
		return fmt.Errorf("a sandbox credential reports only for its own session")
	}
	if err := s.requireStateMutationAdmission(); err != nil {
		return err
	}
	if sandboxed {
		if _, _, err := s.manager.authorizeSandboxSession(owner, req.ID, ""); err != nil {
			return err
		}
	}
	return s.manager.followClaudeConversation(req, resp)
}

// followClaudeConversation applies the report to the session's agent tab: on
// this host under the locks every record writer takes, or, for a session whose
// pane runs in a sandbox, by forwarding it to that sandbox's agent-server.
func (m *Manager) followClaudeConversation(req FollowClaudeConversationRequest, resp *FollowClaudeConversationResponse) error {
	if req.ID == "" {
		return fmt.Errorf("a session id is required")
	}
	inst, repoID, title, _, _, err := m.resolveActionSession(req.ID, "", "")
	if err != nil {
		return err
	}
	if inst == nil {
		return fmt.Errorf("session %q not found", title)
	}
	if inst.Capabilities().Workspace == session.WorkspaceRemote {
		// The daemon's own row holds the record a swap or handoff carries, so
		// its freeze holds here as it does on the sandbox's own row.
		if reason := inst.ConversationFollowFrozen(); reason != "" {
			*resp = session.ClaudeHookResult{Retry: true, Reason: reason}
			return nil
		}
		*resp, err = inst.ForwardClaudeHookReport(req.report())
		return err
	}
	// The pane check asks tmux, so it runs before the locks a kill or archive
	// waits on; the commit re-checks the tab under them.
	pane, err := inst.VerifyClaudeHookPane(req.report())
	if err != nil {
		*resp = session.ClaudeHookResultOf(false, err)
		return nil
	}
	key := daemonInstanceKey(repoID, inst.Title)
	opLock := m.opLockFor(key)
	opLock.Lock()
	defer opLock.Unlock()
	m.mu.Lock()
	tracked := m.instances[key]
	m.mu.Unlock()
	if tracked != inst {
		*resp = session.ClaudeHookResult{Retry: true, Reason: "the session changed while its operation lock was taken"}
		return nil
	}
	// opLock -> start lock -> the instance's own mutex, as the Codex follow
	// and set-conversation take them: the write persists the whole row.
	repoStartLock := m.startLockForRepo(repoID)
	repoStartLock.Lock()
	defer repoStartLock.Unlock()
	prev := inst.AgentConversation()
	recorded, err := inst.FollowClaudeConversation(pane, req.report())
	*resp = session.ClaudeHookResultOf(recorded, err)
	if !recorded {
		return nil
	}
	data := inst.ToInstanceData()
	if err := persistInstanceData(repoID, data); err != nil {
		inst.SetAgentConversation(prev)
		m.warn().Printf("session %q: its Claude pane reported conversation %s, but the record could not be saved: %v; the hook retries", title, req.ConversationID, err)
		*resp = session.ClaudeHookResult{Retry: true, Reason: "the record could not be saved"}
		return nil
	}
	m.publishEvent(agentproto.EventSessionUpdated, data)
	m.info().Printf("session %q: its Claude pane is on conversation %s (SessionStart %s); recorded it (#8670)", title, req.ConversationID, req.Source)
	return nil
}

// FollowConversation is the agent-server end of a forwarded report: this
// server owns the pane, so it checks the report against its own agent tab and
// records it; the next snapshot carries the record to the daemon.
func (hs *headlessServer) FollowConversation(req session.ClaudeHookReport, resp *session.ClaudeHookResult) error {
	if hs.inst == nil {
		*resp = session.ClaudeHookResult{Retry: true, Reason: "the workspace has no session yet"}
		return nil
	}
	*resp = session.ClaudeHookResultOf(hs.inst.FollowClaudeConversationNow(req))
	return nil
}

// FollowClaudeConversation sends a hook report over the local control socket.
// A daemon that predates the route has nothing to record, which is a settled
// answer: it never asks for a retry.
func FollowClaudeConversation(req FollowClaudeConversationRequest) (FollowClaudeConversationResponse, error) {
	var resp FollowClaudeConversationResponse
	// NoEnsure: a hook never starts a daemon.
	err := callDaemonNoEnsure("FollowClaudeConversation", req, &resp)
	if isRPCMethodMissing(err) {
		log.DebugLog.Printf("claude conversation follow: the daemon does not serve FollowClaudeConversation; nothing recorded: %v", err)
		return FollowClaudeConversationResponse{}, nil
	}
	return resp, err
}
