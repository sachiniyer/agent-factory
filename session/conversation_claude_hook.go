package session

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// ConversationCaptureClaudeHook marks a Claude conversation id the agent tab's
// own Claude reported from af's SessionStart hook (#8670). Claude says which
// conversation its pane is on, so the restore treats the record as the pane's
// own even where a newer conversation in a shared directory could be anyone's.
const ConversationCaptureClaudeHook = "claude_hook"

// ClaudeHookReport is what af's SessionStart hook reports from a pane: the
// conversation Claude started or resumed, how it got there, the pane's tmux
// session and AF_SESSION_GEN, and when the hook began.
type ClaudeHookReport struct {
	TmuxName       string    `json:"tmux_name"`
	Generation     string    `json:"generation"`
	ConversationID string    `json:"conversation_id"`
	Source         string    `json:"source"`
	StartedAt      time.Time `json:"started_at"`
}

// ClaudeHookResult is the answer to a report, on the daemon route and on the
// agent-server's: whether the record changed, and for a refusal whether the
// hook should retry and why.
type ClaudeHookResult struct {
	Recorded bool   `json:"recorded"`
	Retry    bool   `json:"retry,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// ClaudeHookResultOf folds FollowClaudeConversation's answer into the wire
// result.
func ClaudeHookResultOf(recorded bool, err error) ClaudeHookResult {
	if err != nil {
		return ClaudeHookResult{Retry: errors.Is(err, ErrClaudeHookBusy), Reason: err.Error()}
	}
	return ClaudeHookResult{Recorded: recorded}
}

// AgentFollowConversationPath is the agent-server route a daemon forwards a
// sandbox session's report to: the in-sandbox server owns the pane and the
// record its snapshot reports back.
const AgentFollowConversationPath = "/v1/agent/follow-conversation"

// ForwardClaudeHookReport hands a remote session's report to its agent-server,
// which checks it against the pane it owns and records it; its next snapshot
// carries the record back. An agent-server that predates the route answers
// with an error the hook ignores.
func (i *Instance) ForwardClaudeHookReport(r ClaudeHookReport) (ClaudeHookResult, error) {
	i.mu.RLock()
	rc := i.remoteClient
	i.mu.RUnlock()
	if rc == nil {
		return ClaudeHookResult{Retry: true, Reason: "the session's agent-server is not connected"}, nil
	}
	var resp ClaudeHookResult
	if err := rc.call(AgentFollowConversationPath, r, &resp); err != nil {
		return ClaudeHookResult{}, err
	}
	return resp, nil
}

// ErrClaudeHookBusy is a refusal the hook retries: an operation owns the
// record right now, and the report applies once it settles. SessionStart often
// fires while the create, restore or account move that launched Claude is
// still in flight, which is exactly when a resume can come up under a new id.
var ErrClaudeHookBusy = errors.New("busy")

// claudeHookFollowedSources are the SessionStart sources that put the pane on
// the reported conversation. compact keeps the id; fork is left out because a
// /fork background copy or a conversation moved to the background also
// reports it while the pane stays where it was.
var claudeHookFollowedSources = map[string]bool{"startup": true, "resume": true, "clear": true}

var claudeSessionIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// claudeHookPaneGeneration reads the AF_SESSION_GEN the agent tab's tmux
// session was launched with. A var so tests need no tmux server.
var claudeHookPaneGeneration = func(ts *tmux.TmuxSession) (string, bool, error) {
	return ts.GenerationMarker()
}

// ClaudeHookPane is a report's pane, verified by VerifyClaudeHookPane: this
// session's agent tab, in the generation the hook ran in, and the agent
// runtime that pane belonged to when it was checked.
type ClaudeHookPane struct {
	ts      *tmux.TmuxSession
	runtime AgentRuntimeToken
}

// VerifyClaudeHookPane binds a report to this session's agent tab and to the
// pane generation the hook ran in: a shell or process tab is its own tmux
// session, and a report that crossed a respawn into a new tmux session carries
// the old generation. It asks tmux under a bound, so a caller runs it before
// taking any lock a kill or archive waits on.
//
// An account swap or handoff respawns the agent on the same tmux handle, so the
// runtime token is taken with the frozen check under one lock: a check during
// a replacement is busy, and one before it fails the token at commit. Either
// way an old runtime's report never lands on its replacement's record.
func (i *Instance) VerifyClaudeHookPane(r ClaudeHookReport) (ClaudeHookPane, error) {
	i.mu.RLock()
	ts := i.tmuxLocked()
	runtime := AgentRuntimeToken{agent: i.resolvedAgentLocked(), generation: i.agentRuntimeGeneration}
	frozen := i.conversationFollowFrozenLocked()
	i.mu.RUnlock()
	if ts == nil || r.TmuxName == "" || ts.SanitizedName() != r.TmuxName {
		return ClaudeHookPane{}, fmt.Errorf("the report did not come from session %q's agent tab", i.Title)
	}
	if frozen != "" {
		return ClaudeHookPane{}, fmt.Errorf("%w: %s", ErrClaudeHookBusy, frozen)
	}
	gen, present, err := claudeHookPaneGeneration(ts)
	if err != nil {
		return ClaudeHookPane{}, fmt.Errorf("%w: could not read the agent tab's pane generation: %v", ErrClaudeHookBusy, err)
	}
	if !present || r.Generation == "" || gen != r.Generation {
		return ClaudeHookPane{}, fmt.Errorf("the report came from another generation of session %q's agent tab", i.Title)
	}
	return ClaudeHookPane{ts: ts, runtime: runtime}, nil
}

// FollowClaudeConversation records the conversation the agent tab's Claude
// reported from af's SessionStart hook, from the pane VerifyClaudeHookPane
// verified. It reports whether the record changed; an error is a refusal, and
// ErrClaudeHookBusy is one worth retrying. A report older than the hook report
// already recorded is ignored, so two quick /clears cannot land out of order.
func (i *Instance) FollowClaudeConversation(pane ClaudeHookPane, r ClaudeHookReport) (bool, error) {
	if !claudeHookFollowedSources[r.Source] {
		return false, nil
	}
	if !claudeSessionIDPattern.MatchString(r.ConversationID) {
		return false, fmt.Errorf("conversation id is not a Claude session id")
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if pane.ts == nil || i.tmuxLocked() != pane.ts {
		return false, fmt.Errorf("session %q's agent tab changed while the report was checked", i.Title)
	}
	if reason := i.conversationFollowFrozenLocked(); reason != "" {
		return false, fmt.Errorf("%w: %s", ErrClaudeHookBusy, reason)
	}
	if agent := i.resolvedAgentLocked(); agent != tmux.ProgramClaude {
		return false, fmt.Errorf("session %q's agent tab runs %q, not claude", i.Title, agent)
	}
	if !i.runtimeTokenLiveLocked(pane.runtime) {
		return false, fmt.Errorf("session %q's agent was replaced while the report was checked", i.Title)
	}
	prev := i.Tabs[0].Conversation
	if prev.CaptureKind == ConversationCaptureClaudeHook && !r.StartedAt.After(prev.CapturedAt) {
		return false, nil
	}
	return i.setAgentConversationLocked(AgentConversationData{
		Agent:       tmux.ProgramClaude,
		ID:          strings.ToLower(r.ConversationID),
		CapturedAt:  r.StartedAt,
		CaptureKind: ConversationCaptureClaudeHook,
	}), nil
}

// FollowClaudeConversationNow is VerifyClaudeHookPane then
// FollowClaudeConversation, for a caller holding no lock around them.
func (i *Instance) FollowClaudeConversationNow(r ClaudeHookReport) (bool, error) {
	pane, err := i.VerifyClaudeHookPane(r)
	if err != nil {
		return false, err
	}
	return i.FollowClaudeConversation(pane, r)
}

// SetClaudeHookPaneGenerationForTest pins the pane generation the follow reads,
// for tests whose agent tab is a name-only handle. The returned func restores
// the real read.
func SetClaudeHookPaneGenerationForTest(generation string) func() {
	prev := claudeHookPaneGeneration
	claudeHookPaneGeneration = func(*tmux.TmuxSession) (string, bool, error) { return generation, true, nil }
	return func() { claudeHookPaneGeneration = prev }
}
