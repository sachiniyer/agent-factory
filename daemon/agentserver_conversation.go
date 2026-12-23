package daemon

import (
	"errors"
	"fmt"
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

// beginCodexCapture baselines a Codex runtime's store before a spawn, so
// captureCodexConversation can tell the rollout the spawn mints from older ones.
// Correlated against the directory the launch command actually runs the agent
// in (an `env -C DIR codex` moves it off the worktree), not the worktree;
// unscoped when that is not provable (#5861). Shared by the launch and relaunch
// routes, both of which can start a fresh conversation (#5947, #8581). codex is
// false, and nothing is scanned, for any other runtime.
func (hs *headlessServer) beginCodexCapture() (snap session.ConversationCaptureSnapshot, codex bool) {
	if hs.inst == nil || tmux.DetectAgentFromCommand(hs.program) != tmux.ProgramCodex {
		return session.ConversationCaptureSnapshot{}, false
	}
	return session.BeginConversationCaptureAtCodexHomeAndWorkingDir(
		codexHomeFor(hs.program, hs.inst.GetWorktreePath()),
		session.LaunchCaptureWorkingDir(hs.program, hs.inst.GetWorktreePath())), true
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
	retake := false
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
			// The two remedies the daemon's own loop has for a transiently
			// failed baseline — a retake and the baseline-free held query
			// (#7123/#7127/#7131) — live in the attempt helper, so a one-shot
			// pre-spawn store-scan failure (EMFILE, EIO) no longer wedges
			// capture for the sandbox's whole runtime life. This loop is the
			// only capture path for a remote/sandbox Codex session (#8341):
			// keeping the wedged snapshot for the runtime's life is the exact
			// permanent loss the daemon's loop warns about.
			conv, err := hs.codexAgentServerCaptureAttempt(&snap, token, timeout, retake)
			if err != nil {
				warn("agent-server: conversation capture for %q failed: %v", err)
			} else if conv.HasID() {
				hs.inst.SetAgentConversationForRuntime(token, conv)
				return
			}
		}
		timeout = retry
		retake = true
		timer := time.NewTimer(rearm)
		select {
		case <-stop:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// codexAgentServerCaptureAttempt is one attempt of the agent-server's Codex
// conversation capture loop. It mirrors the daemon's
// captureAgentConversationAttempt, porting the two remedies that loop has for a
// transiently failed baseline (#7123/#7127/#7131) so a single pre-spawn
// store-scan failure no longer permanently wedges conversation-id capture for a
// sandbox session — whose only capture path this loop is (#8341/#8374).
//
//   - Retake: a snapshot whose baseline scan failed is rebuilt by re-running the
//     sandbox-local codexHomeFor + BeginConversationCaptureAtCodexHomeAndWorkingDir,
//     not the daemon's inst.RetakeSessionCodexCaptureBaseline — that helper
//     returns an empty snapshot for a row whose workspace is not a local
//     worktree (sessionCodexCaptureStoreFor refuses off-host stores). A retake
//     that binds the same store and working directory (sameCaptureScope) replaces
//     the loop's snapshot, so later attempts diff against a sound baseline.
//   - Held fallback: when the new-since-baseline diff is refused
//     (ErrCodexCaptureChannelUnavailable) or returns no id, the baseline-free
//     HeldAgentConversation asks the runtime which rollout it holds open —
//     exactly the channel a wedged baseline closes.
//
// A recorded id is returned to the loop, which commits it to the instance; the
// daemon persists what its reporting paths carry (launch response, snapshot
// polls, relaunch report), not this attempt.
func (hs *headlessServer) codexAgentServerCaptureAttempt(loopSnap *session.ConversationCaptureSnapshot, token session.AgentRuntimeToken, timeout time.Duration, retake bool) (session.AgentConversationData, error) {
	snap := *loopSnap
	if hs.inst == nil {
		return session.AgentConversationData{}, nil
	}
	agent := token.Agent()
	if agent == "" {
		return session.AgentConversationData{}, nil
	}
	// Remedy A: retake a failed baseline, now that the attempt can use it. One
	// walk per rearm, never per poll. A retake only ever replaces the loop's
	// baseline, never its scope (sameCaptureScope), so a project config that
	// turned invalid cannot switch the watch to another store.
	var retakeErr error
	if retake && snap.CodexBaselineErr() != nil {
		retaken := session.BeginConversationCaptureAtCodexHomeAndWorkingDir(
			codexHomeFor(hs.program, hs.inst.GetWorktreePath()),
			session.LaunchCaptureWorkingDir(hs.program, hs.inst.GetWorktreePath()))
		if retaken.CapturesCodex() {
			if err := sameCaptureScope(snap, retaken); err != nil {
				retakeErr = err
			} else {
				*loopSnap = retaken
				snap = retaken
			}
		}
	}
	// Adoption is attributed to the launched runtime's own open files, not
	// merely to a new rollout naming the right directory (#6847). The binding
	// re-reads the launch evidence on each judgement, so a snapshot armed
	// before the launch recorded it still attributes to that runtime once it
	// has. Reuse one bound snapshot for the diff and the held query below.
	snap = hs.inst.BindConversationCaptureRuntime(snap)
	var conv session.AgentConversationData
	var err error
	baselineErr := snap.CodexBaselineErr()
	// The diff needs a sound before-image. A scope-only snapshot has none, and
	// a failed one can never answer: asking it would only re-read the latched
	// error for the attempt's whole window, before the held query below — which
	// needs no baseline — got its turn. Both go straight to the held query.
	var diffErr error
	if !snap.BaselineFree() && baselineErr == nil {
		if conv, err = session.CaptureAgentConversation(agent, snap, timeout); err != nil {
			if !errors.Is(err, session.ErrCodexCaptureChannelUnavailable) {
				return session.AgentConversationData{}, err
			}
			diffErr = err
		}
	}
	// Remedy B: nothing new appeared, or the diff's channel could not be read.
	// Ask the runtime itself which rollout it holds open — baseline-free, so a
	// wedged or absent before-image decides nothing.
	if !conv.HasID() {
		why := diffUnanswered(baselineErr, retakeErr, diffErr)
		if conv, err = session.HeldAgentConversation(agent, snap); err != nil {
			if why != nil {
				err = fmt.Errorf("%w; %w", err, why)
			}
			return session.AgentConversationData{}, err
		}
		if !conv.HasID() && why != nil {
			return session.AgentConversationData{}, fmt.Errorf("af can record only a rollout the agent holds open, because %w", why)
		}
	}
	return conv, nil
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
