package daemon

import (
	"errors"
	"os"
	"syscall"
	"time"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// What a stop does to the headless agent-server's workspace (#5571 W8.6). Split
// out of agentserver_headless.go for the file-length limit.

// shutdownWorkspace is what a SIGTERM does to the workspace. An ordinary server
// kills it. A server that adopted a preserved workspace (#5571 W8.6) never does:
// the work in it belongs to the archive, so every stop of that server — a failed
// adoption, an aborted restore, a rollback — stops the agent and tabs and leaves
// the tree where it is. An explicit Kill RPC (the user's kill) is a different
// path and still destroys it.
func (hs *headlessServer) shutdownWorkspace() error {
	if !hs.adopted {
		return hs.as.Kill(false)
	}
	stopper, ok := hs.as.(session.WorkspaceStopper)
	if !ok {
		// No safe stop is available, and Kill is the unsafe one: leave everything.
		return session.ErrPreserveUnsupported
	}
	return stopper.StopPreservingWorkspace()
}

// StopPreserving stops the agent and its tabs and leaves the workspace on disk
// (#5571 W8.5): archive without publishing. The process then exits, since nothing
// is left for it to serve; its shutdown path kills a workspace it no longer holds,
// which is a no-op.
func (hs *headlessServer) StopPreserving(_ struct{}, resp *agentOKResponse) error {
	stopper, ok := hs.as.(session.WorkspaceStopper)
	if !ok {
		return session.ErrPreserveUnsupported
	}
	if err := stopper.StopPreservingWorkspace(); err != nil {
		return err
	}
	resp.OK = true
	go func() {
		time.Sleep(500 * time.Millisecond)
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
	}()
	return nil
}

// agentRelaunchResponse carries the relaunch's own conversation verdict back
// to the driving daemon (#6868): what the respawn it performed did to the
// session's conversation. Conversation is nil only when the serving runtime
// cannot report — a driving daemon built before the field keeps exactly its
// no-report answer.
type agentRelaunchResponse struct {
	OK           bool                                `json:"ok"`
	Conversation *session.RelaunchConversationReport `json:"conversation,omitempty"`
}

// Relaunch stops the agent and starts it again in this workspace. Nothing is
// pushed, reaped or re-cloned: the branch, tree and uncommitted work stay as
// they are. When the runtime can report it, the answer carries the relaunch's
// own resume verdict — the only carried/not-carried answer the driving daemon
// can truthfully relay for a sandbox session (#6868).
func (hs *headlessServer) Relaunch(_ struct{}, resp *agentRelaunchResponse) error {
	rr, reports := hs.as.(session.AgentRelaunchReporter)
	r, relaunches := hs.as.(session.AgentRelauncher)
	if !reports && !relaunches {
		return session.ErrRelaunchUnsupported
	}
	// The relaunch's respawn can start a fresh Codex conversation just as a
	// launch can, and this server is the only process that can name it (#8581).
	codexSnap, codex := hs.beginCodexCapture()
	carried := false
	if reports {
		report, err := rr.RelaunchReporting()
		if err != nil {
			return err
		}
		resp.Conversation = report
		carried = report != nil && report.Conversation.HasID()
	} else if err := r.Relaunch(); err != nil {
		return err
	}
	resp.OK = true
	// Decided by the respawn's own plan, which named the recorded conversation
	// it resumed before anything started, never by what the row holds now. The
	// relaunch retired the stopped agent's capture once it had stopped it, so only
	// this capture, bound to the replacement, can record what it runs.
	if codex && !carried {
		hs.captureCodexConversation(codexSnap)
	}
	return nil
}

type agentSwapRequest struct {
	Target string `json:"target"`
}

// agentSwapResponse carries the command the host resolved and launched, which the
// driving daemon records as the new runtime's evidence.
type agentSwapResponse struct {
	OK      bool   `json:"ok"`
	Program string `json:"program"`
}

// SwapAgent replaces the agent with another in this workspace. The branch, tree
// and uncommitted work stay as they are; nothing is pushed, reaped or re-cloned.
func (hs *headlessServer) SwapAgent(req agentSwapRequest, resp *agentSwapResponse) error {
	sw, ok := hs.as.(session.AgentSwapper)
	if !ok {
		return session.ErrHandoffUnsupported
	}
	program, err := sw.SwapAgentTo(req.Target)
	if err != nil {
		return err
	}
	resp.OK = true
	resp.Program = program
	return nil
}

// launchAdopted starts the agent in the worktree this server adopted (#5571 W8.6),
// resuming the recorded conversation. Nothing is created and no hook runs. It is
// a package-level seam — like restoreSurvivingTabs below — so the Codex capture
// wiring around it in launchWorkspace can be exercised without the local runtime
// a real adopted launch respawns through.
var launchAdopted = func(hs *headlessServer, req agentLifecycleRequest, resp *agentOKResponse) error {
	if req.Conversation != nil && req.Conversation.HasID() {
		ok := hs.inst.ConversationResumableForLaunch(*req.Conversation)
		resp.ConversationResumable = &ok
	}
	if err := hs.inst.LaunchAdopted(req.Conversation); err != nil {
		return err
	}
	resp.OK = true
	if conv := hs.inst.AgentConversation(); conv.HasID() {
		resp.Conversation = &conv
	}
	return nil
}

// restoreSurvivingTabs is the rebind, a seam so the launch wrapper's wiring is
// testable without a tmux server.
var restoreSurvivingTabs = func(inst *session.Instance, rows []session.TabData) session.TabRestoreReport {
	return inst.RestoreSurvivingTabs(rows)
}

// Launch runs the launch and then, for a restart adoption, rebinds the surviving
// shell/process tabs (W1.4, #6162). It does so after EITHER launch path: a sandbox
// created normally restarts through its persisted launch script with no
// --adopt-worktree, so hs.adopted is false there and only this wrapper sees it.
func (hs *headlessServer) Launch(req agentLifecycleRequest, resp *agentOKResponse) error {
	if err := hs.launchWorkspace(req, resp); err != nil {
		return err
	}
	// The worktree create inside that launch recorded any setup-payload overlay
	// failure on the instance — relay it so the daemon's row can show it too.
	if hs.inst != nil {
		resp.SetupHookFailed = hs.inst.SetupHookFailed()
	}
	if req.RestartAdoption && len(req.Tabs) > 0 && hs.inst != nil {
		rep := restoreSurvivingTabs(hs.inst, req.Tabs)
		resp.TabsRestored, resp.TabsGone = rep.Restored, rep.Gone
	}
	// Tell the restarting daemon whether the agent it prompted is still the one
	// running, so a reattach keeps its evidence and only a respawn drops it (#8672).
	if req.RestartAdoption && hs.inst != nil {
		resp.AgentKept = !hs.inst.AgentRuntimeReplaced()
	}
	return nil
}

// RestoreTabs rebinds surviving tabs on a running server, outside a launch: the
// daemon's retry for tabs a restart adoption left unknown (#6235, #6236). It is
// idempotent — an id already held is reported by its true state.
func (hs *headlessServer) RestoreTabs(req agentLifecycleRequest, resp *agentOKResponse) error {
	if hs.inst == nil {
		return errors.New("agent-server has no workspace to restore tabs into")
	}
	rep := restoreSurvivingTabs(hs.inst, req.Tabs)
	resp.OK = true
	resp.TabsRestored, resp.TabsGone = rep.Restored, rep.Gone
	return nil
}

// agentOKResponse is the acknowledgement for the no-return interface methods.
type agentOKResponse struct {
	OK bool `json:"ok"`
	// Conversation is the conversation a launch came up on (#5571 W7.2); the
	// daemon records it as it does for a local session.
	Conversation *session.AgentConversationData `json:"conversation,omitempty"`
	// ConversationResumable is an adopted launch's verdict, before it starts the
	// agent, on whether this host's store holds the conversation it was sent:
	// a backend move counts its carry only on true (#8656).
	ConversationResumable *bool `json:"conversation_resumable,omitempty"`
	// TabsRestored / TabsGone answer a restart adoption's Tabs.
	TabsRestored []string `json:"tabs_restored,omitempty"`
	TabsGone     []string `json:"tabs_gone,omitempty"`
	// AgentKept answers a restart adoption: the agent's tmux session survived
	// and was reattached rather than respawned (#8672).
	AgentKept bool `json:"agent_kept,omitempty"`
	// SetupHookFailed carries the in-sandbox overlay failure the launch recorded
	// (#6667): the daemon-side hook failure travels the ProvisionResult; this is
	// the half only the remote worktree can see.
	SetupHookFailed string `json:"setup_hook_failed,omitempty"`
}

// agentSetupStatusResponse is the workspace's post_worktree_commands run, which
// the daemon follows to hold the agent's readiness budget and to show the run on
// the row (#5571 W2.6). Mirrors session.agentSetupStatusResp.
type agentSetupStatusResponse struct {
	Running bool `json:"running"`
	// ElapsedMS is the run's age on this host's clock, which need not agree
	// with the daemon's.
	ElapsedMS int64    `json:"elapsed_ms,omitempty"`
	Output    []string `json:"output,omitempty"`
	Failed    []string `json:"failed,omitempty"`
}

func (hs *headlessServer) SetupStatus(_ struct{}, resp *agentSetupStatusResponse) error {
	if hs.inst == nil {
		return nil
	}
	st := hs.inst.PostWorktreeHookStatus()
	resp.Running, resp.Output, resp.Failed = st.Running, st.Output, st.Failed
	if st.Running && !st.StartedAt.IsZero() {
		resp.ElapsedMS = time.Since(st.StartedAt).Milliseconds()
	}
	return nil
}

func (hs *headlessServer) Provision(req agentLifecycleRequest, resp *agentOKResponse) error {
	if hs.inst != nil && req.SiblingTabs > 0 {
		hs.inst.SetPersistedSiblingTabs(req.SiblingTabs)
	}
	if err := hs.as.Provision(req.FirstTimeSetup); err != nil {
		return err
	}
	resp.OK = true
	return nil
}

func (hs *headlessServer) launchWorkspace(req agentLifecycleRequest, resp *agentOKResponse) error {
	// A restore-launch that carries the recorded conversation must not respawn a
	// vanished agent onto a guessed one (#4797): see RefuseGuessedRespawn.
	if req.RestartAdoption && !req.FirstTimeSetup && req.Conversation != nil && hs.inst != nil {
		if err := hs.inst.RefuseGuessedRespawn(*req.Conversation); err != nil {
			return err
		}
	}
	// The adopted and ordinary launch paths share this arm: both can start a
	// fresh Codex conversation (an adopt whose recorded id this host's store
	// refuses, or a first-time setup the store would not resume), and both must
	// let the capture name the rollout that fresh conversation mints (#5947).
	codexSnap, codex := hs.beginCodexCapture()
	if hs.adopted && !req.FirstTimeSetup && hs.inst != nil {
		// A restore-adopt can refuse the recorded conversation — this host's
		// provider store does not hold it (for an account-scoped Codex sandbox the
		// archive deleted and the restore recreated CODEX_HOME empty), so the
		// respawn knowingly starts a fresh conversation. Mirror the ordinary launch
		// path: the snapshot above the spawn arms the capture, and when the launch
		// did not come up on the recorded id the capture names the new rollout so
		// the daemon and the row learn it. Without this the row keeps an abandoned
		// id and every later relaunch starts fresh again, silently losing the
		// session's context each time (#5947).
		if err := launchAdopted(hs, req, resp); err != nil {
			return err
		}
		if codex && resp.Conversation == nil {
			hs.captureCodexConversation(codexSnap)
		}
		return nil
	}
	if hs.inst != nil && req.FirstTimeSetup && req.Conversation != nil && req.Conversation.HasID() {
		// A resume flag for a transcript this host does not hold makes the agent
		// exit on launch, so a fresh workspace starts a new conversation instead.
		// A Claude id is pinned either way and judged at launch by the
		// recorded-Claude rule, which starts on an id this store lacks (#7217).
		if !hs.inst.PinRecordedConversationForLaunch(hs.program, hs.inst.GetWorktreePath(), *req.Conversation) {
			log.InfoLog.Printf("agent-server: conversation %s is not in this host's %s store; starting a new conversation",
				req.Conversation.ID, req.Conversation.Agent)
		}
	}
	if err := hs.as.Launch(req.FirstTimeSetup); err != nil {
		return err
	}
	resp.OK = true
	if hs.inst == nil {
		return nil
	}
	if conv := hs.inst.AgentConversation(); conv.HasID() {
		resp.Conversation = &conv
	} else if codex {
		hs.captureCodexConversation(codexSnap)
	}
	return nil
}
