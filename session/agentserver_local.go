package session

import (
	"context"
	"fmt"

	"github.com/sachiniyer/agent-factory/session/tmux"
	"sync"
)

// localAgentServer is the in-process AgentServer for the local runtime (#1592
// Phase 2 PR4): the agent runs as a tmux session on the daemon's own machine, so
// this "server" is a thin in-process facade that drives that tmux session
// directly. It is where the tmux-shaped operations the daemon used to call itself
// (HasUpdated/IsAlive/SendPromptCommand/Preview) now live — internal to
// the local runtime, reached only through the uniform AgentServer interface.
//
// It calls the Backend methods directly (via i.currentBackend()) rather than the Instance
// wrappers, so the wrappers that existed only for the daemon's path (Instance
// HasUpdated) could be deleted with the daemon routed here — the seam is
// the AgentServer interface, not a second set of pass-through methods.
//
// As of PR5 it is a CACHED per-instance singleton (Instance.AgentServer memoizes
// it): its data plane owns the stateful pieces — the PTY output ring buffer and
// the fan-out subscriber set (ptyBroker) — which a per-call throwaway would drop.
// The broker is itself lazy: it is built (and its clientless tmux capture
// started) on the first Subscribe/Input/Resize and torn down on Kill.
type localAgentServer struct {
	inst *Instance

	// acctSwap records how the last account swap ended (W7.6).
	acctSwap accountSwapRecorder

	mu sync.Mutex
	// afterTabResolve is a deterministic race-test seam. Production leaves it
	// nil; tests use it to pause between tab resolution and broker-map locking.
	afterTabResolve func()
	// brokers holds one lazy ptyBroker per tab, keyed by the tab's STABLE id
	// (#1738), not its ordinal index (#1592 Phase 2 PR6, tab-aware streaming): the
	// agent tab and each shell/process tab have their own clientless capture + ring
	// buffer so a pane bound to any tab streams over WS. Keying on the stable id
	// (resolved from the caller's index at ensureBroker time) means a broker follows
	// its tab across a reorder/close — after tab 1 of [agent,A,B] closes, B's broker
	// is still found under B's id even though B is now at index 1, so a new
	// subscriber for B never lands on A's stale (dead-tmux) broker the way an
	// index-keyed map would.
	brokers map[string]*ptyBroker
	// closed latches once Kill has run. A Subscribe/Input/Resize that races the
	// kill must NOT lazily resurrect a broker (which would start a fresh clientless
	// capture goroutine on a session that is already being torn down and never gets
	// closed — the #1632 leak). ensureBroker refuses once closed.
	closed bool
	// relaunch collapses overlapping Relaunch requests onto one attempt (W7.1).
	relaunch relaunchFlight
	// agentOpMu serializes the operations that replace the agent process — a
	// relaunch and an agent swap — so two of them never interleave (W7.1/W7.5).
	agentOpMu sync.Mutex
}

// AgentServer returns the cached agent-server for this instance's runtime (#1592
// Phase 2). The daemon speaks to a session ONLY through this interface, so its
// observation/delivery paths never assume the session is local tmux. Cached so
// the data-plane ring buffer and subscribers persist across calls.
//
// This is the per-runtime factory (#1592 Phase 4 PR2): a session whose runtime
// exposes a remote agent-server (i.remoteClient, set at NewInstance from
// InstanceOptions.RemoteAgentServer) gets a remoteAgentServer HTTP/WS client;
// every other session gets the local in-process impl over tmux — the default,
// unchanged. The client was validated at construction, so this stays infallible.
func (i *Instance) AgentServer() AgentServer {
	// i.mu is the SOLE owner of BOTH the runtime-selection fields
	// (remoteClient/runtimeTeardown) AND the derived i.agentSrv cache (#1729).
	// Guarding a cache and the fields it is derived from under ONE mutex is what
	// keeps them consistent: restore/recover (bindProvisionResult/
	// resetRemoteRuntime) clears the cache and swaps the fields in a SINGLE i.mu
	// section, so AgentServer() can never rebuild the cache from a pre-restore
	// snapshot of the fields. The earlier two-mutex split (agentSrvMu for the cache,
	// i.mu for the fields) caused both the original data race AND a stale-cache
	// TOCTOU — a rebuild from an OLD snapshot that pinned a torn-down endpoint.
	//
	// Fast path: a warm cache is returned under a read lock. Slow path:
	// double-checked under the write lock, building + storing the cache from the
	// fields read in the SAME critical section. The server values are trivial struct
	// literals — they don't re-enter i.mu at construction — so building under i.mu is
	// safe. Callers must not already hold i.mu (the returned server's methods
	// re-acquire it), the same invariant tabTmuxSession relies on.
	i.mu.RLock()
	if as := i.agentSrv; as != nil {
		i.mu.RUnlock()
		return as
	}
	i.mu.RUnlock()

	i.mu.Lock()
	defer i.mu.Unlock()
	return i.agentServerLocked()
}

// agentServerLocked is AgentServer's cache constructor for callers that must
// bind another runtime-owned value to the exact same server generation.
// Caller holds i.mu for writing.
func (i *Instance) agentServerLocked() AgentServer {
	if i.agentSrv == nil {
		switch {
		case i.remoteClient != nil:
			// teardown reaps the sandbox this session runs in (docker rm -f) after
			// the remote Kill tears the in-sandbox workspace down — nil for the PR2
			// out-of-process case (no sandbox to reap), set for a docker session.
			i.agentSrv = &remoteAgentServer{rc: i.remoteClient, inst: i, teardown: i.runtimeTeardown}
		case backendIsRemoteWorkspace(i.backend):
			// A remote-workspace backend (docker/ssh/sandbox/hook) with NO live client:
			// remoteClient is nil because the runtime wiring was torn down — a
			// sandbox session loaded inert from disk, or one left Lost by a FAILED
			// lost-recovery (reprovisionRemote succeeded, Start failed, then
			// teardownAfterStartFailure cleared remoteClient while the session stays
			// started+Lost so the #1128 restore loop keeps retrying). A localAgentServer
			// must NEVER stand in here: a remote backend's data-plane methods
			// (HasUpdated/IsAlive/Preview/…) delegate straight back to i.AgentServer(),
			// so a localAgentServer wrapping one mutually recurses until the daemon
			// poll overflows its stack (#2005). Report the sandbox as gone instead —
			// the poll's remote-probe-failure path (#1794) and the restore loop's
			// Alive gate already handle that, and the instance keeps its started+Lost
			// state so auto-recovery is never stranded.
			//
			// An ssh/sandbox row that still holds a reattachable runtime identity
			// is not "not provisioned": its workspace may be on a host that was
			// down when the daemon started. A missing client is not evidence of
			// absence, so its Alive reports unbound instead (#5571 W1.6).
			i.agentSrv = &deadRemoteAgentServer{title: i.Title, teardown: i.runtimeTeardown, unbound: i.sandboxRuntimeUnboundLocked()}
		default:
			las := &localAgentServer{inst: i}
			// Rehydrate the recorder from the durable store the agent-server
			// process installed at startup (#7793): a restarted agent-server
			// inherits the terminal verdict + tombstone the prior process
			// reached, so the durable in-flight record's restart reconcile
			// gets THIS swap's own verdict back rather than the anonymous
			// "none" a fresh recorder answers. nil for the daemon's in-process
			// local sessions, which keep the recorder process-memory — the
			// agent-server's install wires the store whatever the dir's
			// writability (#7907): an unwritable dir is surfaced loudly at
			// startup, and the recorder still rehydrates what it can read and
			// checkpoints exactly as on master.
			if i.durableAccountSwapStore != nil {
				las.acctSwap.store = i.durableAccountSwapStore
				las.acctSwap.restore(i.durableAccountSwapRecord)
			}
			i.agentSrv = las
		}
	}
	return i.agentSrv
}

// backendIsRemoteWorkspace reports whether b drives an off-box workspace
// (docker/ssh/sandbox/hook) — the backends whose data-plane methods delegate back to
// i.AgentServer() (they embed remoteAgentBackend), and which therefore must never
// be wrapped in a localAgentServer (#2005). A nil backend is treated as local
// (the not-yet-initialised default, matching Instance.Capabilities).
func backendIsRemoteWorkspace(b Backend) bool {
	return b != nil && b.Capabilities().Workspace == WorkspaceRemote
}

// RemoteRuntimeUnbound reports whether this is a remote-workspace row whose
// agent-server transport is not currently bound — the deadRemoteAgentServer
// shape, where AgentServer() returns a stateless refusal because remoteClient
// is nil (#2005). A reloaded ssh/sandbox row the startup reattach has not yet
// re-bound lands here (#5571 W1.5), as does a row left client-less by a failed
// lost recovery. In this state there is no agent-server to poll: the readiness
// wait would burn its full budget against a sentinel and then latch the terminal
// startup-unknown marker, so the daemon's handoff recovery refuses to retry a
// mission on an unbound row rather than wedging a runtime reattach was about to
// bind — the row keeps its fence and pending mission and stays eligible for the
// reattach/restore that owns it.
func (i *Instance) RemoteRuntimeUnbound() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.remoteClient == nil && backendIsRemoteWorkspace(i.backend)
}

var _ AgentServer = (*localAgentServer)(nil)

type baselineUpdateBackend interface {
	HasUpdatedWithBaseline(*Instance) (updated bool, hasPrompt bool, content string, baseline bool)
}

// captureAwareUpdateBackend additionally reports whether its probe actually
// captured the pane. Only the tmux implementation can distinguish "unchanged
// or empty" from "capture-pane failed"; every other backend's narrower
// contract already asserts the observation ran (#5221 review). It also marks
// a changed capture that is only a viewer resize's reflow (#7434).
type captureAwareUpdateBackend interface {
	HasUpdatedObserved(*Instance) (updated bool, hasPrompt bool, content string, baseline bool, captured bool, reflow bool)
}

// trustInObservationBackend marks a backend whose HasUpdatedObserved runs the
// trust/permission gate (CheckAndHandleTrustPrompt) on the capture it observes
// the pane with, so Snapshot must not run the gate, and capture, a second time.
type trustInObservationBackend interface {
	trustInObservation()
}

// captureLivenessBackend reports whether the capture HasUpdatedObserved just
// took proved the session live (Observation.AliveByCapture, #6976).
type captureLivenessBackend interface {
	CaptureProvedLive(*Instance) bool
}

func (s *localAgentServer) Provision(firstTimeSetup bool) error {
	return s.inst.currentBackend().Provision(s.inst, firstTimeSetup)
}

// Launch holds agentOpMu (#8851): it starts a tmux session under this
// session's name, so it must never run beside a relaunch's stop, whose
// leftover sweep relies on no same-name replacement appearing mid-call. Only
// the sandbox agent-server calls it; a host-local session launches through
// its backend.
func (s *localAgentServer) Launch(firstTimeSetup bool) error {
	return s.LaunchContext(context.Background(), firstTimeSetup)
}

// AgentContextLauncher is the optional capability of an AgentServer whose
// launch can be abandoned by its caller: see LaunchContext.
type AgentContextLauncher interface {
	LaunchContext(ctx context.Context, firstTimeSetup bool) error
}

// LaunchContext is Launch for a caller whose request can go away (#8853): once
// agentOpMu is held, a launch whose ctx is done starts nothing and returns.
// The wait for the lock can outlast the caller — a relaunch holds it for up
// to AgentRelaunchCallTimeout, the daemon's launch call gives up after 30s —
// and a launch nobody is waiting for would otherwise start an agent after a
// relaunch refused to, beside the leftovers that refusal protects.
func (s *localAgentServer) LaunchContext(ctx context.Context, firstTimeSetup bool) error {
	s.agentOpMu.Lock()
	defer s.agentOpMu.Unlock()
	if err := abandonedLaunch(ctx); err != nil {
		return err
	}
	return s.inst.currentBackend().Launch(s.inst, firstTimeSetup)
}

// abandonedLaunch is the error a launch returns, holding agentOpMu, when the
// request that asked for it is gone. Nobody reads it but the log: the caller
// that still wants an agent asks again.
func abandonedLaunch(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("launch: the request that asked for it is gone (%w), so the agent was not started", err)
	}
	return nil
}

func (s *localAgentServer) Expose() (StreamEndpoint, error) {
	// The local runtime's data plane is in-process — no network hop, no URL. The
	// WS PTY broker (PR5) binds to this handle to fan tmux bytes to subscribers.
	return StreamEndpoint{Local: true}, nil
}

func (s *localAgentServer) Snapshot() (Observation, error) {
	// Dismiss a pending trust/permission prompt first, then read the pane — the
	// exact order the daemon poll ran (CheckAndHandleTrustPrompt then HasUpdated).
	// CheckAndHandleTrustPrompt's bool return is intentionally discarded: the poll
	// never consumed it.
	// One backend snapshot for both calls, so the pair can never straddle a
	// restore's rebind and dismiss a prompt on one backend while reading the pane
	// of another (#2096).
	b := s.inst.currentBackend()
	// The local backend runs the gate inside HasUpdatedObserved, on the
	// observation's own capture: one capture per pane per tick (#6976).
	if _, inObservation := b.(trustInObservationBackend); !inObservation {
		b.CheckAndHandleTrustPrompt(s.inst)
	}
	var updated, hasPrompt, baseline bool
	var content string
	// Capture success defaults to true: a backend without the distinction
	// reports the narrower contract, which already asserts its observation
	// ran. Only the tmux path can prove a probe returned nothing.
	captured := true
	var reflow, aliveByCapture bool
	switch aware := b.(type) {
	case captureAwareUpdateBackend:
		updated, hasPrompt, content, baseline, captured, reflow = aware.HasUpdatedObserved(s.inst)
		if proof, ok := b.(captureLivenessBackend); ok && captured {
			aliveByCapture = proof.CaptureProvedLive(s.inst)
		}
	case baselineUpdateBackend:
		updated, hasPrompt, content, baseline = aware.HasUpdatedWithBaseline(s.inst)
	default:
		updated, hasPrompt, content = b.HasUpdated(s.inst)
	}
	// The gate ran above, so its hold notice is this snapshot's (#7635).
	var dialogHold *DialogHold
	if holder, ok := b.(dialogHoldBackend); ok {
		dialogHold = holder.DialogHold(s.inst)
	}
	return Observation{
		Updated:        updated,
		Baseline:       baseline,
		HasPrompt:      hasPrompt,
		Content:        content,
		ModelChange:    b.AgentModelChange(s.inst),
		Captured:       captured,
		AliveByCapture: aliveByCapture,
		Reflow:         reflow,
		DialogHold:     dialogHold,
	}, nil
}

func (s *localAgentServer) Preview(tab int, full bool) (PreviewSnapshot, error) {
	// The agent tab (0) keeps the backend preview path. Shell/process tabs (>0)
	// capture their own tmux session, mirroring TabPane's former
	// updateAgent/updateShell split now that the daemon is the sole capturer.
	if tab != 0 {
		return s.inst.PreviewTabSnapshot(tab, full)
	}
	b := s.inst.currentBackend()
	// A tmux-backed agent tab measures the lines above its visible capture (#3169)
	// in the same command as the content, so a remote client can tell a complete
	// capture from a partial one (#5571 W4.2). Fall through to the backend path
	// on any miss; the count is an enhancement, never a requirement.
	if !full {
		s.inst.mu.RLock()
		ts := s.inst.tmuxLocked()
		started := s.inst.started
		s.inst.mu.RUnlock()
		if ts != nil && started {
			if content, above, known, cerr := captureVisibleWithCount(ts, false); cerr == nil {
				snap := previewSnapshotWithModes(content, ts)
				snap.LinesAbove, snap.LinesAboveKnown = above, known
				return snap, nil
			}
		}
	}
	var (
		content string
		err     error
	)
	if full {
		content, err = b.PreviewFullHistory(s.inst)
	} else {
		content, err = b.Preview(s.inst)
	}
	if err != nil {
		return PreviewSnapshot{}, err
	}
	s.inst.mu.RLock()
	ts := s.inst.tmuxLocked()
	s.inst.mu.RUnlock()
	return previewSnapshotWithModes(content, ts), nil
}

// PreviewGrid captures tab `tab`'s pane through the same code the local
// clientless channel repaints from, so a remote subscriber gets the exact grid,
// cursor, modes and size a local one does (#5571 W4.2). A tab with no tmux pane
// has no grid to give.
func (s *localAgentServer) PreviewGrid(tab int) (PaneSnapshot, error) {
	s.inst.mu.RLock()
	var ts *tmux.TmuxSession
	if tab == 0 {
		ts = s.inst.tmuxLocked()
	} else {
		ts = s.inst.tabTmuxAtLocked(tab)
	}
	s.inst.mu.RUnlock()
	if ts == nil {
		return PaneSnapshot{}, fmt.Errorf("session %q tab %d: no tmux pane to capture a grid from", s.inst.Title, tab)
	}
	return tmuxPaneSnapshot(ts)
}

// PreviewGridByID is PreviewGrid bound to one stable tab identity: the pane is
// selected under the roster lock, so no ordinal crosses it (#2200).
func (s *localAgentServer) PreviewGridByID(tabID string) (PaneSnapshot, error) {
	s.inst.mu.RLock()
	idx, ok := s.inst.tabIndexByIDLocked(tabID)
	var ts *tmux.TmuxSession
	if ok {
		if idx == 0 {
			ts = s.inst.tmuxLocked()
		} else {
			ts = s.inst.Tabs[idx].tmux
		}
	}
	s.inst.mu.RUnlock()
	if !ok {
		return PaneSnapshot{}, fmt.Errorf("session %q tab id %q: %w", s.inst.Title, tabID, ErrTabGone)
	}
	if ts == nil {
		return PaneSnapshot{}, fmt.Errorf("session %q tab id %q: no tmux pane to capture a grid from", s.inst.Title, tabID)
	}
	return tmuxPaneSnapshot(ts)
}

// ComposerFramer is the agent server that can read a tab's grid and cursor in
// one tmux command list (#8685 item 2). Only the local runtime can: the
// remote preview reports no cursor, so the mail pump reads a remote composer
// by its text alone.
type ComposerFramer interface {
	ComposerFrameByID(tabID string) (tmux.ComposerFrame, error)
}

// ComposerFrameByID implements ComposerFramer, selecting the pane under the
// roster lock the way PreviewGridByID does.
func (s *localAgentServer) ComposerFrameByID(tabID string) (tmux.ComposerFrame, error) {
	s.inst.mu.RLock()
	idx, ok := s.inst.tabIndexByIDLocked(tabID)
	var ts *tmux.TmuxSession
	if ok {
		if idx == 0 {
			ts = s.inst.tmuxLocked()
		} else {
			ts = s.inst.Tabs[idx].tmux
		}
	}
	s.inst.mu.RUnlock()
	if !ok {
		return tmux.ComposerFrame{}, fmt.Errorf("session %q tab id %q: %w", s.inst.Title, tabID, ErrTabGone)
	}
	if ts == nil {
		return tmux.ComposerFrame{}, fmt.Errorf("session %q tab id %q: no tmux pane to read a composer from", s.inst.Title, tabID)
	}
	return ts.CaptureComposerFrame()
}

// PreviewByID binds directly to the tmux/backend target selected under the
// instance lock. No ordinal crosses that lock boundary (#2200).
func (s *localAgentServer) PreviewByID(tabID string, full bool) (PreviewSnapshot, error) {
	return s.inst.PreviewTabSnapshotByID(tabID, full)
}

// PreviewRowsByID implements RowsPreviewer.
func (s *localAgentServer) PreviewRowsByID(tabID string, full bool) (PreviewSnapshot, error) {
	return s.inst.PreviewTabRowsSnapshotByID(tabID, full)
}

// ctxPreviewBackend is the optional backend capability for a pane capture bound to
// a context (the local tmux runtime). When the backend supports it, PreviewContext
// threads ctx down to the capture so a cancelled readiness wait kills the in-flight
// capture subprocess.
type ctxPreviewBackend interface {
	PreviewContext(ctx context.Context, i *Instance) (string, error)
}

// PreviewContext is Preview for tab 0 (the agent tab) bound to ctx: cancelling ctx
// tears down the in-flight capture when the backend supports it (local tmux). Other
// tabs / full-history / non-ctx-aware backends fall back to the ctx-free capture —
// the caller's wait still returns promptly; only the subprocess-kill is skipped.
func (s *localAgentServer) PreviewContext(ctx context.Context, tab int, full bool) (string, error) {
	if tab == 0 && !full {
		if cb, ok := s.inst.currentBackend().(ctxPreviewBackend); ok {
			return cb.PreviewContext(ctx, s.inst)
		}
	}
	snapshot, err := s.Preview(tab, full)
	return snapshot.Content, err
}

// Alive probes the local backend in-process, so the answer is always definitive
// and the error is always nil — there is no transport between here and the tmux
// server that could leave liveness UNKNOWN. The error exists for the remote
// runtime; see the AgentServer interface.
func (s *localAgentServer) Alive() (bool, error) {
	// Forward the backend's error rather than hardcoding nil (#1917 round 8): nil
	// here meant "the probe answered", which was never checked and often false.
	// probeLiveness maps a non-nil error to probeUnknown, so this is the hop that
	// lets an unanswerable tmux stop being counted as alive.
	return s.inst.currentBackend().IsAlive(s.inst)
}

func (s *localAgentServer) SendPrompt(prompt string) error {
	_, err := s.SendPromptWithStatus(prompt)
	return err
}

// BoundDraftStillStaged forwards the staged-draft recheck (#7545) to the
// backend when it can read bound composer evidence — the local tmux backend
// can; anything else reports StagedDraftNoEvidence so the daemon's watch
// never arms on an answer it cannot make.
func (s *localAgentServer) BoundDraftStillStaged() (StagedDraftRead, string) {
	if checker, ok := s.inst.currentBackend().(stagedDraftBackend); ok {
		return checker.BoundDraftStillStaged(s.inst)
	}
	return StagedDraftNoEvidence, "the backend cannot read bound composer evidence"
}

func (s *localAgentServer) SendPromptWithStatus(prompt string) (PromptDeliveryStatus, error) {
	// Adoption, counted before the write (#3865). SendPrompt above routes through
	// here, so this is the one bump for both.
	if err := s.inst.refuseInputWhileRebuildTeardownPending(); err != nil {
		return PromptNotDelivered, err
	}
	// A launch dialog or first-run screen still owning the pane swallows the
	// whole paste, and the trailing Enter can confirm whatever is preselected —
	// including "No, exit" on the bypass-permissions screen (#8296). This is
	// the same gate the create path and the daemon's poll run; it answers only
	// what af proved safe and holds everything else. For a remote synced-account
	// session this is the ONLY gate: the daemon's own CheckAndHandleTrustPrompt
	// is a no-op off-box, so the refusal must live in-sandbox.
	if s.inst.CheckAndHandleTrustPrompt() {
		return PromptNotDelivered, s.inst.heldDialogRefusal()
	}
	if err := s.inst.NoteAdoptionDelivery(); err != nil {
		return PromptNotDelivered, err
	}
	// The reliable command path (tmux send-keys), which is what automated/scheduled
	// deliveries need — it lands whether or not a PTY is currently attached.
	backend := s.inst.currentBackend()
	if reporter, ok := backend.(promptDeliveryStatusBackend); ok {
		return reporter.SendPromptCommandWithStatus(s.inst, prompt)
	}
	if err := backend.SendPromptCommand(s.inst, prompt); err != nil {
		return PromptCouldNotConfirm, err
	}
	return PromptCouldNotConfirm, nil
}

// --- data plane: WS PTY broker + clientless tmux fan-out (#1592 PR5) ---

// ensureBroker lazily builds the ptyBroker for tab `tab`, bound to that tab's
// clientless tmux channel. It errors when the tab has no local PTY (not started,
// a remote runtime with no tmux session, or an out-of-range tab) rather than
// panicking.
func (s *localAgentServer) ensureBroker(tab int) (*ptyBroker, error) {
	// Resolve the caller's ordinal to the tab's STABLE id (#1738) and the tmux it
	// currently backs in ONE instance-lock acquisition. Keep i.mu held while
	// taking s.mu so CloseTab cannot remove the tab and finish broker cleanup
	// between resolution and insertion (#2327). The lock order is always i.mu →
	// s.mu; neither closeTabStream nor another server path acquires them in the
	// reverse order. Keeping this a single lookup also prevents pairing b's ID
	// with c's tmux if a close shifts the roster between two resolutions (#2200).
	s.inst.mu.RLock()
	id, ts, ok := s.inst.tabTmuxTargetAtLocked(tab)
	if s.afterTabResolve != nil {
		s.afterTabResolve()
	}
	s.mu.Lock()
	defer func() {
		s.mu.Unlock()
		s.inst.mu.RUnlock()
	}()
	if s.closed {
		return nil, fmt.Errorf("session %q is being terminated", s.inst.Title)
	}
	if !ok || ts == nil {
		return nil, fmt.Errorf("session %q tab %d has no local PTY to stream", s.inst.Title, tab)
	}
	if br := s.brokers[id]; br != nil {
		return br, nil
	}
	if s.brokers == nil {
		s.brokers = make(map[string]*ptyBroker)
	}
	br := newPTYBroker(newTmuxClientlessChannel(ts))
	s.brokers[id] = br
	return br, nil
}

// resetBrokerCaptures stops every tab broker's stale clientless capture after a
// session recovery re-spawns tmux (#1682). The brokers, their ring buffers, and
// their current subscribers are all preserved — only the capture bound to the dead
// pane is torn down, so the next Subscribe rebuilds a FRESH pipe-pane against the
// restored pane. Without it a broker that was capturing when its tmux died keeps
// capturing=true over a parked readLoop, and post-recovery subscribers attach but
// never receive output. The brokers are snapshotted under s.mu and reset OUTSIDE
// the lock so a blocking capture teardown (which joins the readLoop) can't stall a
// concurrent Subscribe/Input/Resize. A no-op once Kill has latched closed.
func (s *localAgentServer) resetBrokerCaptures() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	brokers := make([]*ptyBroker, 0, len(s.brokers))
	for _, br := range s.brokers {
		brokers = append(brokers, br)
	}
	s.mu.Unlock()
	for _, br := range brokers {
		br.resetCapture()
	}
}

// ensureBrokerByID is ensureBroker addressed by a tab's STABLE id (#1738) — the
// id-native binding path (TabAddressableServer). It resolves the id to the tmux it
// currently backs ATOMICALLY (tabTmuxByIDLocked, one lock), so unlike the ordinal path
// there is no window in which a concurrent close/reorder can shift a different tab
// under the caller's address (#1779). The broker map is already id-keyed, so this
// is the direct route: no ordinal is involved at any point. A stale/unknown id is
// ErrTabGone — a refusal, never a fall back to a positional tab.
func (s *localAgentServer) ensureBrokerByID(tabID string) (*ptyBroker, error) {
	// Couple resolution to broker insertion under i.mu → s.mu. CloseTab removes
	// the tab under i.mu before taking s.mu for stream teardown, so it either wins
	// before this lookup (ErrTabGone) or waits and then removes the broker we
	// insert. It can never clean up first and leave a later stale insertion.
	s.inst.mu.RLock()
	ts, exists := s.inst.tabTmuxByIDLocked(tabID)
	if s.afterTabResolve != nil {
		s.afterTabResolve()
	}
	s.mu.Lock()
	defer func() {
		s.mu.Unlock()
		s.inst.mu.RUnlock()
	}()
	if s.closed {
		return nil, fmt.Errorf("session %q is being terminated", s.inst.Title)
	}
	// GONE and NOT-YET-STREAMABLE are different answers. Only an id that names no
	// tab is ErrTabGone (the client should stop addressing it); a real tab with no
	// local PTY — not started, or a remote runtime — keeps the ordinal path's
	// message, so a client isn't told a tab that may still come up is gone.
	if !exists {
		return nil, fmt.Errorf("session %q tab id %q: %w", s.inst.Title, tabID, ErrTabGone)
	}
	if ts == nil {
		return nil, fmt.Errorf("session %q tab id %q has no local PTY to stream", s.inst.Title, tabID)
	}
	if br := s.brokers[tabID]; br != nil {
		return br, nil
	}
	if s.brokers == nil {
		s.brokers = make(map[string]*ptyBroker)
	}
	br := newPTYBroker(newTmuxClientlessChannel(ts))
	s.brokers[tabID] = br
	return br, nil
}

// tabStreamCloser is the optional agent-server capability of ending ONE tab's
// PTY stream — the data-plane half of closing a tab. It is deliberately narrow
// and unexported: CloseTab is a session-package operation, and a runtime that
// has no in-process broker to close (the remote agent-server, whose brokers live
// on the far side of the wire) simply does not implement it.
type tabStreamCloser interface {
	closeTabStream(tabID string)
}

var _ tabStreamCloser = (*localAgentServer)(nil)

// closeTabStream tears down the data plane of the ONE tab named by tabID (#2136):
// its subscribers' NextEvent returns ErrTabClosed and its clientless capture
// stops, so a PTY-only client learns the tab is gone at once instead of blocking
// on a stream that will never produce another byte. Every OTHER tab's broker is
// untouched — the map is keyed by the tab's STABLE id (#1738), so this can only
// ever reach the tab that was actually closed, even after a reorder.
//
// The broker is also dropped from the map: the id is never reused, so keeping a
// closed broker under it would only retain the ring buffer. Safe to call for a
// tab that has no broker (nobody ever streamed it), was already closed, or on an
// agent-server already torn down by Kill — each is a no-op.
func (s *localAgentServer) closeTabStream(tabID string) {
	if tabID == "" {
		return
	}
	s.mu.Lock()
	br := s.brokers[tabID]
	delete(s.brokers, tabID)
	s.mu.Unlock()
	if br != nil {
		br.closeTab()
	}
}

func (s *localAgentServer) SubscribeTab(tabID string, since Seq) (PTYSubscription, error) {
	br, err := s.ensureBrokerByID(tabID)
	if err != nil {
		return nil, err
	}
	return br.subscribe(since)
}

func (s *localAgentServer) InputTab(tabID string, b []byte) error {
	// The browser terminal's path (daemon/ws_pty.go idTabBinding.input), which
	// takes no manager lock — so this bump, and the fence it consults, are the
	// whole of its serialization against a teardown (#3865).
	if err := s.inst.refuseInputWhileRebuildTeardownPending(); err != nil {
		return err
	}
	if err := s.inst.NoteAdoptionDelivery(); err != nil {
		return err
	}
	br, err := s.ensureBrokerByID(tabID)
	if err != nil {
		return err
	}
	return br.input(b)
}

func (s *localAgentServer) ResizeTab(tabID string, rows, cols uint16) error {
	br, err := s.ensureBrokerByID(tabID)
	if err != nil {
		return err
	}
	return br.resize(rows, cols)
}

func (s *localAgentServer) Subscribe(tab int, since Seq) (PTYSubscription, error) {
	br, err := s.ensureBroker(tab)
	if err != nil {
		return nil, err
	}
	return br.subscribe(since)
}

func (s *localAgentServer) Input(tab int, b []byte) error {
	// The legacy ordinal PTY path, same reason as InputTab (#3865).
	if err := s.inst.refuseInputWhileRebuildTeardownPending(); err != nil {
		return err
	}
	if err := s.inst.NoteAdoptionDelivery(); err != nil {
		return err
	}
	br, err := s.ensureBroker(tab)
	if err != nil {
		return err
	}
	return br.input(b)
}

func (s *localAgentServer) Resize(tab int, rows, cols uint16) error {
	br, err := s.ensureBroker(tab)
	if err != nil {
		return err
	}
	return br.resize(rows, cols)
}

// Archive commits any uncommitted work and pushes this session's branch to
// origin (#1592 Phase 4 PR6). Running INSIDE a sandbox as the in-process
// agent-server, this is where an off-box session's push actually happens — it
// owns the git worktree, so it can snapshot the working tree and push the branch
// GitHub will hold as the durable workspace. Returns the pushed branch name.
func (s *localAgentServer) Archive() (string, error) {
	return s.inst.pushBranchForArchive()
}

// trustLiveGeneration is threaded straight to Backend.Kill (#3413).
// StopPreservingWorkspace stops the agent and every tab and leaves the workspace
// in place (#5571 W8.5): the same data-plane teardown as Kill, then a tab
// teardown that keeps the worktree.
func (s *localAgentServer) StopPreservingWorkspace() error {
	s.mu.Lock()
	s.closed = true
	brokers := s.brokers
	s.brokers = nil
	s.mu.Unlock()
	for _, br := range brokers {
		br.close()
	}
	return s.inst.teardownTabs(teardownKill{keepWorkspace: true})
}

func (s *localAgentServer) Kill(trustLiveGeneration bool) error {
	// Tear every tab's data plane down first so the clientless captures stop and
	// each subscriber's NextEvent returns io.EOF, then kill the underlying session.
	// Latch closed under the same lock that snapshots the brokers so a Subscribe
	// racing this teardown can't resurrect a broker after we've drained the map
	// (#1632): ensureBroker refuses once closed, so no post-kill capture goroutine
	// is ever started.
	s.mu.Lock()
	s.closed = true
	brokers := s.brokers
	s.brokers = nil
	s.mu.Unlock()
	for _, br := range brokers {
		br.close()
	}
	// Kill never retires the durable swap record (#7897): retirement happens
	// only at the explicit Kill RPC, whose handler calls
	// Instance.RetireDurableAccountSwapRecord itself after this kill succeeds
	// (row-removal kills AND archive teardown both call it — archive keeping
	// its row is safe because archive refuses a session with an in-flight
	// swap). A signal never lands here (#8737): shutdownWorkspace takes
	// StopPreservingWorkspace instead.
	return s.inst.currentBackend().Kill(s.inst, trustLiveGeneration)
}
