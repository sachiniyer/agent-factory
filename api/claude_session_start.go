package api

import (
	"encoding/json"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The Claude conversation follow (#8670). af's runtime Claude plugin — the
// --plugin-dir af passes only on an agent tab's launch — registers an async
// SessionStart hook that runs this command. It reports the conversation Claude
// started or resumed to the daemon for the session and tab the pane belongs
// to, so a /clear or /resume moves the record a restart resumes.
//
// It never delays or fails Claude's start: the hook is async, every outcome
// exits 0 with no output, and the whole run is bounded. Nothing from the
// transcript is read.

// claudeSessionStartDeadline bounds one run, retries included. SessionStart
// often fires while the create, restore or account move that launched Claude
// still owns the record; the daemon answers retry then, and the hook asks
// again until the deadline.
var (
	claudeSessionStartDeadline   = 60 * time.Second
	claudeSessionStartRetryEvery = 2 * time.Second
	claudeSessionStartSleep      = time.Sleep
)

// claudeSessionStartInput is the part of Claude's SessionStart hook input af
// reads. agent_id is present only when a hook fires inside a subagent or an
// in-process teammate, whose conversation is never the pane's.
type claudeSessionStartInput struct {
	HookEventName string `json:"hook_event_name"`
	SessionID     string `json:"session_id"`
	Source        string `json:"source"`
	AgentID       string `json:"agent_id"`
}

// Seams for the command's tests.
var (
	followClaudeConversationVia = routedFollowClaudeConversation
	claudeSessionStartSelf      = resolveSelfSession
)

// NewClaudeSessionStartCmd is `af internal claude-session-start`.
func NewClaudeSessionStartCmd() *cobra.Command {
	return &cobra.Command{
		Use:           "claude-session-start",
		Short:         "Report a Claude session's conversation from af's SessionStart hook",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		Run: func(cmd *cobra.Command, _ []string) {
			startedAt := time.Now()
			done := make(chan struct{})
			go func() {
				defer close(done)
				reportClaudeSessionStart(cmd.InOrStdin(), startedAt)
			}()
			select {
			case <-done:
			case <-time.After(claudeSessionStartDeadline):
			}
		},
	}
}

// reportClaudeSessionStart sends one SessionStart report, retrying while the
// daemon asks it to or cannot be reached, until the deadline.
func reportClaudeSessionStart(stdin io.Reader, startedAt time.Time) {
	var in claudeSessionStartInput
	if err := json.NewDecoder(io.LimitReader(stdin, 1<<20)).Decode(&in); err != nil {
		return
	}
	if in.HookEventName != "SessionStart" || in.AgentID != "" || in.SessionID == "" {
		return
	}
	generation := os.Getenv(tmux.EnvMarkerGeneration)
	if generation == "" {
		return
	}
	tmuxName, err := currentTmuxName()
	if err != nil {
		return
	}
	deadline := startedAt.Add(claudeSessionStartDeadline)
	for {
		if claudeSessionStartSettled(tmuxName, generation, in, startedAt) {
			return
		}
		if time.Now().Add(claudeSessionStartRetryEvery).After(deadline) {
			return
		}
		claudeSessionStartSleep(claudeSessionStartRetryEvery)
	}
}

// claudeSessionStartSettled makes one attempt and reports whether it is final:
// a daemon that answered without asking for a retry, or one too old to know
// the route.
func claudeSessionStartSettled(tmuxName, generation string, in claudeSessionStartInput, startedAt time.Time) bool {
	self, err := claudeSessionStartSelf()
	if err != nil || self == nil || self.ID == "" {
		return false
	}
	resp, err := followClaudeConversationVia(daemon.FollowClaudeConversationRequest{
		ID:             self.ID,
		TmuxName:       tmuxName,
		Generation:     generation,
		ConversationID: in.SessionID,
		Source:         in.Source,
		StartedAt:      startedAt,
	})
	if err != nil {
		return apiclient.IsRouteNotServed(err)
	}
	return !resp.Retry
}

func routedFollowClaudeConversation(req daemon.FollowClaudeConversationRequest) (daemon.FollowClaudeConversationResponse, error) {
	if !apiclient.IsRemoteTarget() {
		return daemon.FollowClaudeConversation(req)
	}
	c, err := remoteSessionClient()
	if err != nil {
		return daemon.FollowClaudeConversationResponse{}, err
	}
	defer c.CloseIdleConnections()
	return c.FollowClaudeConversation(req)
}
