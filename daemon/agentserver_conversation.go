package daemon

import (
	"time"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// Conversation identity for the in-sandbox agent-server (#5571 W7.2): the server
// runs the local runtime, so it is the process that injects a Claude session id
// or captures a Codex rollout, and the launch/snapshot responses report it.

// agentServerCaptureTimeout bounds the first attempt's wait for Codex to write
// the rollout that names its conversation.
//
// It is not the whole capture: Codex writes that rollout only when the
// conversation's first prompt lands — measured on codex-cli 0.174.0, a pane
// that sat at its composer for minutes had no sessions/ directory at all — so a
// session created without a prompt, or whose prompt came later, minted its
// rollout after a one-shot window had closed and never recorded its id
// (#8341). After the first window the capture re-asks every
// agentServerCaptureRearm, each time for agentServerCaptureRetryTimeout, until
// it records an id, its runtime is replaced or killed, or the server stops —
// the re-ask the daemon's own loop gives a local row (#6769). Vars, not
// consts, so tests can shorten them.
var (
	agentServerCaptureTimeout      = 30 * time.Second
	agentServerCaptureRearm        = 10 * time.Second
	agentServerCaptureRetryTimeout = 2 * time.Second
)

func codexHomeFor(program, workDir string) string {
	if home, err := tmux.CodexHomeFromCommand(program, workDir); err == nil && home != "" {
		return home
	}
	return ""
}

// stopConversationCaptures ends every capture loop this server started. Safe
// to call more than once, and on a server a test built by hand.
func (hs *headlessServer) stopConversationCaptures() {
	hs.captureStopOnce.Do(func() {
		if hs.captureStop != nil {
			close(hs.captureStop)
		}
	})
}

// captureCodexConversation discovers the Codex conversation id in the
// background — the capture the daemon Manager runs for a local session — and
// records it on the instance, from which Snapshot reports it. Bound to the
// process generation it was started for, so a replaced agent cannot inherit it.
func (hs *headlessServer) captureCodexConversation(snap session.ConversationCaptureSnapshot) {
	token := hs.inst.AgentRuntimeToken()
	if token.Agent() != tmux.ProgramCodex {
		return
	}
	// The clocks are read here, not in the goroutine, so a test restoring
	// them never races a loop winding down.
	first, rearm, retry := agentServerCaptureTimeout, agentServerCaptureRearm, agentServerCaptureRetryTimeout
	stop := hs.captureStop
	go hs.codexConversationCaptureLoop(snap, token, first, rearm, retry, stop)
}

func (hs *headlessServer) codexConversationCaptureLoop(snap session.ConversationCaptureSnapshot, token session.AgentRuntimeToken, first, rearm, retry time.Duration, stop <-chan struct{}) {
	var lastWarned string
	warn := func(format string, err error) {
		if err.Error() == lastWarned {
			return
		}
		lastWarned = err.Error()
		log.WarningLog.Printf(format, hs.inst.Title, err)
	}
	timeout := first
	for {
		if !hs.codexCaptureStillOwed(token) {
			return
		}
		// The same chokepoint as the daemon's loop: settle the evidence first
		// (re-verifying a kept identity, #7123), and say so when there is
		// none rather than waiting out the window in silence (#7124 review
		// F5) — a server restarted over a surviving tmux session rebuilds its
		// instance with no launch record at all. Its own wording, not the
		// loop's: the set-conversation repair the daemon's loop names is
		// refused for a row that runs off its host, and this server serves no
		// such route (#7131). Each distinct failure is warned once.
		if err := hs.inst.CheckConversationCaptureEvidence(); err != nil {
			warn("agent-server: conversation capture for %q has recorded nothing, so restoring this session starts a fresh conversation: %v", err)
		} else {
			// Adoption is attributed to the launched runtime's own open files,
			// not merely to a new rollout naming the right directory (#6847).
			conv, err := session.CaptureAgentConversation(token.Agent(), hs.inst.BindConversationCaptureRuntime(snap), timeout)
			if err != nil {
				warn("agent-server: conversation capture for %q failed: %v", err)
			} else if conv.HasID() {
				hs.inst.SetAgentConversationForRuntime(token, conv)
				return
			}
		}
		timeout = retry
		timer := time.NewTimer(rearm)
		select {
		case <-stop:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// codexCaptureStillOwed is the loop's gate: the runtime it was started for is
// still the instance's, the session is neither killed nor archived, and no id
// is recorded yet — by this loop or any other path.
func (hs *headlessServer) codexCaptureStillOwed(token session.AgentRuntimeToken) bool {
	inst := hs.inst
	if inst == nil || inst.UserKilled() || inst.IsArchived() {
		return false
	}
	return inst.AgentRuntimeToken() == token && !inst.AgentConversation().HasID()
}
