package daemon

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// The idle-pause evaluator (#5571 W11). Once per status tick it asks, for every
// remote-hook session whose repo configures remote_hooks.pause_cmd, whether the
// session has been GENUINELY idle for the whole pause_after window — and when
// it has, it suspends the transport and runs the operator's pause_cmd.
//
// "Genuinely idle" is the contract's conjunctive test, and every leg of it must
// hold CONTINUOUSLY for the window:
//
//   - the agent is idle — af's own idle detection reads it awaiting input
//     (LiveReady), not working;
//   - no client is attached or streaming any of the session's tabs;
//   - no af operation has targeted the session (the lastExternalContact stamp
//     every gated op leaves);
//   - the remote process tree is quiet — CPU below a small threshold measured
//     across the whole window by the agent-server's /v1/agent/cpu clock, AND
//     the tree's process set has not grown since the window opened (a
//     CPU-quiet tool call burns nothing yet proves the agent mid-turn, #8317).
//     A reading that cannot be taken is "unknown", and unknown NEVER pauses;
//   - the agent pane positively shows its own between-turns frame at suspend
//     time — required of every agent, matcher-covered or not (#8317);
//   - nothing lifecycle-y is in flight — no op, task run, pending swap,
//     pending handoff mission, kill intent, or mid-pause/resume transition.
//
// Continuous-hold is expressed by PRESENCE in idlePauseEvidence: an entry
// exists only while every cheap leg was true when last observed, so any
// failing leg deletes it and the window restarts from the next tick. The CPU
// leg is sampled at window open and window close — two points on the tree's
// cumulative clock, so the rate covers exactly the window rather than an
// instantaneous blip.

// idlePauseCPUThreshold is the average CPU fraction of one core below which a
// remote process tree counts as quiet over the window. Picked conservative:
// af's own probes, tmux, and an idle agent burn well under this, while any
// real build, test, or agent turn is an order of magnitude over it. An agent
// sitting at an interactive prompt that burns CPU polling would sit under the
// threshold yet still fail the liveness leg — the legs are a conjunction, so
// each only has to be honest about what it measures.
var idlePauseCPUThreshold = 0.05

// idlePauseResetLogAfter is how long a window must have been open for its
// reset to be logged.
const idlePauseResetLogAfter = time.Minute

// idlePauseEvidence is one session's open measurement window: the daemon-side
// instant every cheap condition was first observed holding, and the remote CPU
// sample taken at that instant.
type idlePauseEvidence struct {
	observedAt time.Time
	cpuStart   session.TreeCPUReading
}

// idlePauseEvidenceMap holds the open windows, keyed by the instance they
// measure (the same identity keying remoteProbesActive uses). Entries are
// created only under all-conditions-hold and deleted on any failure, by kill,
// or by suspend — the sweep pass also reaps keys for sessions no longer
// tracked so a killed row cannot leak one.
var idlePauseEvidenceMap sync.Map

// idlePauseSweep is the one slot a pass holds, bounding the evaluator to one
// pass at a time: its CPU sampling blocks on the remote transport, so a wedged
// host must not stack a second pass behind the first. A skipped tick just
// evaluates one tick later — the windows are measured in minutes, never ticks.
// A channel rather than a flag so a test can join the pass in flight (taking
// the slot waits for its release) before it restores what the pass reads.
var idlePauseSweep = make(chan struct{}, 1)

// evaluateIdlePauses runs one evaluator pass over the sweep's targets, on a
// background goroutine — remote CPU calls must not hold the status tick. A
// pass already in flight absorbs this tick; RefreshStatuses is the only caller.
func (m *Manager) evaluateIdlePauses(targets []worktreeProbeTarget) {
	select {
	case idlePauseSweep <- struct{}{}:
	default:
		return
	}
	go func() {
		defer func() { <-idlePauseSweep }()
		live := make(map[*session.Instance]bool, len(targets))
		resolve := onePerProject(inspectRepoConfigForDefault)
		for _, t := range targets {
			inst := t.instance
			if inst == nil {
				continue
			}
			live[inst] = true
			m.evaluateIdlePause(t.repoID, inst, resolve)
		}
		// Reap evidence for rows that left the roster (killed, archived,
		// re-created): a stale key would otherwise live until process end and,
		// worse, could be claimed by a recycled pointer.
		idlePauseEvidenceMap.Range(func(k, _ any) bool {
			if inst, ok := k.(*session.Instance); ok && !live[inst] {
				idlePauseEvidenceMap.Delete(k)
			}
			return true
		})
	}()
}

// onePerProject memoizes inspect for one evaluator pass: rows of one project
// share their config, and each resolution reads and parses every layer, so a
// pass resolves each project once instead of once per hook row (#6976). A new
// pass resolves afresh, so the policy is never older than one tick.
func onePerProject(inspect func(string) (*config.ResolvedConfig, error)) func(string) (*config.ResolvedConfig, error) {
	type resolution struct {
		rc  *config.ResolvedConfig
		err error
	}
	resolved := make(map[string]resolution)
	return func(path string) (*config.ResolvedConfig, error) {
		r, ok := resolved[path]
		if !ok {
			r.rc, r.err = inspect(path)
			resolved[path] = r
		}
		return r.rc, r.err
	}
}

// evaluateIdlePause is one session's leg of the pass. Every early return is a
// window reset: failing any leg deletes the evidence entry, which is exactly
// "the conditions must hold continuously" — a leg that flickers restarts the
// measurement rather than pausing on a stale verdict.
func (m *Manager) evaluateIdlePause(repoID string, inst *session.Instance, resolve func(string) (*config.ResolvedConfig, error)) {
	// reset deletes the open window, logging WHICH leg killed it when it had
	// been open for idlePauseResetLogAfter: that is a session that looked idle
	// and did not get to pause. A busy tree opens a window and loses it again
	// tick after tick, and those resets were 44% of a daemon log (#8893).
	reset := func(leg string) {
		if ev, had := idlePauseEvidenceMap.LoadAndDelete(inst); had &&
			nowFunc().Sub(ev.(idlePauseEvidence).observedAt) >= idlePauseResetLogAfter {
			log.InfoLog.Printf("session %q: idle-pause window reset — %s", inst.Title, leg)
		}
	}
	// A paused or transitioning row owns its state — the sweep never reaches
	// for it, and neither do we.
	if inst.PauseTransitioning() {
		reset("paused or transitioning")
		return
	}
	// Scoped to hook-provisioned sandboxes (#5571 W11): docker/ssh/sandbox
	// sessions keep their existing lifecycle.
	if !inst.IsHookRemote() {
		reset("not a remote-hook session")
		return
	}
	rc, err := resolve(inst.Path)
	if err != nil || rc == nil || rc.RemoteHooks == nil {
		reset("remote_hooks not resolvable")
		return
	}
	window, ok := rc.RemoteHooks.IdlePause()
	if !ok {
		reset("pause_after unset")
		return
	}
	// A pause without a working resume pair wedges the session permanently.
	// The repo-config validation refuses that at construction — but sessions
	// already running when the keys changed never re-validate, so the
	// freshly resolved pair gets the same refusal here before any suspension
	// may land.
	if err := rc.RemoteHooks.Validate(); err != nil {
		reset(fmt.Sprintf("remote_hooks invalid: %v", err))
		return
	}
	// The settled-agent leg. LiveReady is af's existing idle detection — the
	// sweep marks a pane that stops answering churn Ready; Running/Lost/Dead/
	// LimitReached/Archived rows are all disqualified by this one read.
	if inst.GetLiveness() != session.LiveReady {
		reset(fmt.Sprintf("agent not idle (liveness %s)", session.LivenessName(inst.GetLiveness())))
		return
	}
	// The not-mid-anything legs: no op on the axis, no task run, no pending
	// account swap, no pending handoff mission, no kill intent, not a
	// startup-unknown row.
	if inst.GetInFlightOp() != session.OpNone ||
		inst.TaskRunActive() ||
		inst.UserKilled() ||
		inst.StartupStateUnknown() {
		reset("lifecycle in flight")
		return
	}
	if _, _, pending := inst.PendingAccountSwap(); pending {
		reset("account swap pending")
		return
	}
	// A pending handoff mission is a durable obligation to deliver a takeover
	// brief — the same class of pending-delivery obligation as an account
	// swap. Without this leg a row that still owes a brief is judged idle and
	// suspended, and every path that could deliver it (retry/confirm) runs
	// against the paused row's clientless sentinel instead of waking the host.
	if inst.PendingHandoffMission() != "" {
		reset("handoff mission pending")
		return
	}
	// The no-clients leg: any live PTY subscriber or open relay on the remote
	// server disqualifies.
	if n := inst.RemoteStreamsActive(); n > 0 {
		reset(fmt.Sprintf("%d client stream(s) active", n))
		return
	}
	// The CPU leg. Take the sample BEFORE consulting the window so a fresh
	// window opens on evidence from this tick rather than a stale one — and a
	// sample that cannot be taken is "unknown", which never pauses.
	cpu, err := inst.RemoteTreeCPU()
	if err != nil {
		reset(fmt.Sprintf("tree CPU unreadable: %v", err))
		return
	}
	now := nowFunc()
	prev, have := idlePauseEvidenceMap.Load(inst)
	if !have {
		idlePauseEvidenceMap.Store(inst, idlePauseEvidence{observedAt: now, cpuStart: cpu})
		return
	}
	ev := prev.(idlePauseEvidence)
	// The tree-composition leg (#8317): a member that was not in the
	// window-open baseline is work the cumulative CPU clock can miss — a
	// CPU-quiet tool call (sleep, a held network wait, a hung lock) burns
	// nothing yet proves the workspace is not quiescent. Departures are
	// fine: the carry machinery already folds their cost into the counter.
	// The set diff applies only when the baseline captured the whole tree
	// (the wire caps the member list); the count check always applies.
	newMember := ""
	if len(ev.cpuStart.Members) == ev.cpuStart.Processes {
		newMember = newTreeMember(ev.cpuStart.Members, cpu.Members)
	}
	if cpu.Processes > ev.cpuStart.Processes || newMember != "" {
		if newMember == "" {
			newMember = fmt.Sprintf("tree grew %d -> %d processes", ev.cpuStart.Processes, cpu.Processes)
		}
		reset(fmt.Sprintf("workspace tree gained a process: %s", newMember))
		return
	}
	// The no-contact leg, evaluated against the measured span rather than the
	// wall: a contact stamped inside the window invalidates it and the window
	// reopens on the next tick — an idle session pauses ~pause_after after its
	// last op, not ~2×pause_after. A zero stamp reads as ancient: a freshly
	// loaded row starts its window from observation, not a synthetic contact.
	if inst.LastExternalContact().After(ev.observedAt) {
		reset("op contact inside the measured window")
		return
	}
	if now.Sub(ev.observedAt) < window {
		return // window still open — conditions keep holding
	}
	// The window closed with every leg still true: rate the tree's CPU clock
	// across it. A non-positive remote span is not evidence — reset rather
	// than divide.
	span := cpu.At.Sub(ev.cpuStart.At)
	if span <= 0 {
		reset("remote clock span was not positive")
		return
	}
	rate := (cpu.CPUSeconds - ev.cpuStart.CPUSeconds) / span.Seconds()
	if rate < 0 {
		// The counter went backwards — a remote clock adjustment or a tree
		// rebuild. Unknown, and unknown never pauses.
		reset("tree CPU clock went backwards")
		return
	}
	if rate > idlePauseCPUThreshold {
		reset(fmt.Sprintf("tree CPU rate %.3f/s over %s exceeds %.3f", rate, span.Round(time.Millisecond), idlePauseCPUThreshold))
		// The INFO line says the number; the member breakdown is what names
		// the process keeping it up — the difference between "rate too high"
		// and WHICH of af's own machinery was miscounted as pane work.
		var b strings.Builder
		for _, m := range cpu.Members {
			fmt.Fprintf(&b, " %s(pid %d)=%.3fs", m.Comm, m.PID, m.CPUSeconds)
		}
		log.DebugLog.Printf("session %q: idle-pause CPU breakdown:%s", inst.Title, b.String())
		return
	}
	// The awaiting-input leg — required of EVERY agent (#8317): the LiveReady
	// leg above is the cached verdict of the pane poll, and a capture race or
	// an indicator the classifier missed can hold it Ready through a whole
	// tool call (a remote claude was reported idle 20s into a running Bash
	// tool with its spinner on screen). A fresh capture that must positively
	// show the agent's own between-turns frame is evidence independent of
	// that verdict: for claude/amp/opencode it is the live frame with NO
	// in-turn chrome, for codex/devin/aider their ready frames, and anything
	// else — or any read error — answers false. Never pause on absence of
	// evidence.
	if !m.agentPaneAwaitingInput(inst) {
		reset("agent shows no provable awaiting-input frame")
		return
	}
	reset("")
	m.suspendIdleSession(repoID, inst, rc.RemoteHooks, window)
}

// newTreeMember names the first current member that the window-open baseline
// does not contain — a PID that is new, or a PID now running a different comm
// (recycled). Baseline/current are the wire's member lists; "" means the
// current set is wholly inside the baseline.
func newTreeMember(baseline, current []session.TreeCPUMemberSample) string {
	if len(baseline) == 0 || len(current) == 0 {
		return ""
	}
	base := make(map[int]string, len(baseline))
	for _, m := range baseline {
		base[m.PID] = m.Comm
	}
	for _, m := range current {
		if c, ok := base[m.PID]; !ok || c != m.Comm {
			return fmt.Sprintf("%s(pid %d)", m.Comm, m.PID)
		}
	}
	return ""
}

// agentPaneAwaitingInput captures the session's agent pane once and answers
// whether it shows the resolved agent's input frame — the positive evidence
// EVERY agent must produce before a suspend (#5571 W11, widened to
// matcher-covered agents by #8317). A capture error, a missing agent tab,
// in-turn chrome on the live frame, or a program with no provable idle frame
// (gemini, custom programs) all answer false: pause is conservative-off for
// them, never pause on absence of evidence.
func (m *Manager) agentPaneAwaitingInput(inst *session.Instance) bool {
	agent := inst.ResolvedAgent()
	tabID := ""
	for _, t := range inst.GetTabs() {
		if t.Kind == session.TabKindAgent {
			tabID = t.ID
			break
		}
	}
	if tabID == "" {
		return false
	}
	snap, err := inst.AgentServer().PreviewByID(tabID, false)
	if err != nil {
		return false
	}
	return task.AwaitingInputContent(snap.Content, agent)
}

// suspendIdleSession launches the suspend on the background-mutation budget —
// the same admission the remote probes take, so shutdown's terminal checkpoint
// cannot be overwritten by a suspend that outlives its sweep. SuspendForIdlePause
// is seconds-to-minutes of work (quiesce, pause_cmd, checkpoint) and re-checks
// eligibility inside the pause gate, so it must not run inline on this pass.
func (m *Manager) suspendIdleSession(repoID string, inst *session.Instance, hooks *config.RemoteHooks, window time.Duration) {
	// Suspending is a mutation — provider pause_cmd, a transport quiesce, a
	// row checkpoint — so a probationary upgrade candidate must not run it:
	// its supervisor has not approved this daemon touching sandbox or durable
	// state, and the next pass re-evaluates anyway once probation lifts.
	if m.lifecycle != nil && m.lifecycle.mutationAdmissionError() != nil {
		return
	}
	if _, ok := m.beginBackgroundMutation(); !ok {
		return
	}
	go func() {
		defer m.backgroundMutationWG.Done()
		paused, err := inst.SuspendForIdlePause(hooks, window, m.idlePauseCheckpoint(repoID))
		switch {
		case err != nil:
			// SuspendForIdlePause already left the session reconnected and
			// running; the warning is its own audit trail.
			m.warn().Printf("idle pause of %q failed: %v", inst.Title, err)
			// When the failed-pause recovery's rebind failed it left the durable
			// marker over an awake host with ReconnectOwed stamped. Arm the
			// sweep so an idle session (which never generates an op to wake it)
			// is not stranded indefinitely with no probe and no reconnect
			// attempt. owePausedReconnect is a no-op for every other failure
			// shape (a refused/interrupted suspend sets no marker).
			m.owePausedReconnect(repoID, inst)
		case paused:
			// The quiesce dropped the session's remote server; the cached
			// web-tab/editor relay transports' idle conns point at it. Drop
			// them so a post-resume dial is fresh rather than reusing a dead
			// relay conn.
			m.evictRelayTransport(daemonInstanceKey(repoID, inst.Title))
			m.publishSessionTransition(repoID, inst)
		}
	}()
}

// publishSessionTransition publishes the whole-row update a pause/resume
// edge carries — unless the row is already gone or killed. The registry
// check and the publish share m.mu with every kill's row removal: either
// this event precedes the removal (and so the session.killed announcement)
// or the check sees the row gone. A session.updated for a deleted row
// upserts it back on the events plane; the same ordering
// refreshInstanceStatusPublishingOutage keeps (#5571 W11).
func (m *Manager) publishSessionTransition(repoID string, inst *session.Instance) {
	data := inst.ToInstanceData()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.instances[daemonInstanceKey(repoID, inst.Title)] != inst || inst.UserKilled() {
		return
	}
	m.publishEvent(agentproto.EventSessionUpdated, data)
}

// announceResumingEdge publishes the resuming edge the sweep is otherwise
// responsible for silencing (#5571 W11): refreshInstanceStatus skips
// transitioning rows entirely, so a row inside resume_cmd's minutes-long
// provider wait is invisible — a connected client shows [paused] through the
// whole cold resume. The sweep calls this on every transitioning tick; it
// emits ONCE per resume, on the edge, because the transition's own completion
// publish carries the [resuming]→awake flip. The registry re-check inside
// publishSessionTransition shares m.mu with every kill's row removal, so the
// edge can never land over a tombstone — and a row killed mid-resume is
// removed before the next sweep tick would even ask.
func (m *Manager) announceResumingEdge(repoID string, inst *session.Instance) {
	if !inst.IsResuming() {
		return
	}
	key := daemonInstanceKey(repoID, inst.Title)
	m.mu.Lock()
	if m.instances[key] != inst || m.resumingAnnounced[key] {
		m.mu.Unlock()
		return
	}
	if m.resumingAnnounced == nil {
		m.resumingAnnounced = map[string]bool{}
	}
	m.resumingAnnounced[key] = true
	m.mu.Unlock()
	m.publishSessionTransition(repoID, inst)
}

// clearResumingAnnounce drops the edge memory so the next pause/resume cycle
// announces afresh; called where the transition completes.
func (m *Manager) clearResumingAnnounce(repoID string, inst *session.Instance) {
	m.mu.Lock()
	delete(m.resumingAnnounced, daemonInstanceKey(repoID, inst.Title))
	m.mu.Unlock()
}

// ensureRemoteAwake is the daemon's resume gate (#5571 W11): every operation
// that needs a session's remote calls it after resolving and refusing cheaply,
// and proceeds only on nil. On an awake row it returns immediately; on a
// paused row it runs resume_cmd, rebuilds the transport, clears the durable
// marker through the targeted writer, and publishes the edge so clients flip
// the paused glyph the moment it clears — not on the next snapshot poll.
//
// context.Background(): the gate's ctx bounds only the WAIT on an in-flight
// transition, and these RPC/RPC-adjacent entry points carry no request ctx —
// abandoning the wait on a client disconnect must never abandon the resume
// itself, which is the expensive part and is bounded by its own timeout.
//
// Kill and the status sweep deliberately never call this: delete_cmd closes a
// paused host without waking it, and a probe must never be what wakes a row af
// paused. What both do for a host af did NOT pause is in external_pause.go.
func (m *Manager) ensureRemoteAwake(repoID string, inst *session.Instance) error {
	was := inst.PauseTransitioning()
	err := inst.EnsureRemoteAwake(context.Background(), m.pauseMarkerPersist(repoID))
	if !(was || inst.PauseTransitioning() || inst.IsPaused()) {
		return err
	}
	// A resume whose rebind adopted a restarted agent-server ended the session's
	// in-flight task run (#8413); the owning task is owed that news like any
	// reattach. Only on success, and here, with the pause gate released: the
	// stamp's persist takes the repo start lock, which must never be waited for
	// under the gate.
	if err == nil {
		m.settleInterruptedRun(repoID, inst)
	}
	// The transition completed — drop the sweep's edge memory before the
	// completion publish so a later cycle announces again.
	m.clearResumingAnnounce(repoID, inst)
	m.publishSessionTransition(repoID, inst)
	return err
}

// pauseMarkerPersist is the checkpoint writer every pause-marker change made by
// a resume goes through.
func (m *Manager) pauseMarkerPersist(repoID string) func(*session.Instance) error {
	return func(i *session.Instance) error {
		// Same whole-row ordering as the pause write: the marker-clear must
		// not be overwritten by an older poll snapshot landing after it.
		rowLock := m.rowWriteLockForRepo(repoID)
		rowLock.Lock()
		defer rowLock.Unlock()
		// A kill that landed mid-resume already deleted this row — writing
		// the marker-clear payload back resurrects it on disk while nothing
		// owns the sandbox the resume brought up.
		if i.UserKilled() {
			return nil
		}
		return persistInstanceData(repoID, i.ToInstanceData())
	}
}

// kickRemoteAwake is ensureRemoteAwake owned by the daemon instead of the
// caller (#5571 W11): the WS attach paths cannot block their ~10s handshake
// budget on a minutes-long cold resume, so they refuse fast and the wake runs
// here on the background-mutation budget. The resume singleflight coalesces
// repeated kicks, and a wait on an in-flight transition parks on the same
// gate the refused caller would have blocked on — bounded by the transition's
// own timeout, not the client's.
func (m *Manager) kickRemoteAwake(repoID string, inst *session.Instance) {
	if _, ok := m.beginBackgroundMutation(); !ok {
		return
	}
	go func() {
		defer m.backgroundMutationWG.Done()
		_ = m.ensureRemoteAwake(repoID, inst)
	}()
}

// idlePauseCheckpoint is the whole-row write an idle suspend makes: the pause
// marker, and the failed-pause recovery's writes. It holds the repo row-write
// lock so an older poll snapshot already in flight cannot land after it and
// erase the marker (#6210's ordering).
//
// A backend move shares no lock with the suspend (#8911), so it can swap the
// session's instance while a pause_cmd runs. An instance another one has
// replaced under its key is refused here — read under m.mu, released before the row
// lock, the documented order — so the row the session moved away from is not
// written, and a pause marker is not set on it. A swap landing between this
// read and the write is not covered; the move persists its own row right
// after its swap.
func (m *Manager) idlePauseCheckpoint(repoID string) func(*session.Instance) error {
	return func(i *session.Instance) error {
		m.mu.Lock()
		cur := m.instances[daemonInstanceKey(repoID, i.Title)]
		m.mu.Unlock()
		if cur != nil && cur != i {
			return fmt.Errorf("session %q moved or was replaced during the idle pause; its tracked row is left as it is", i.Title)
		}
		rowLock := m.rowWriteLockForRepo(repoID)
		rowLock.Lock()
		defer rowLock.Unlock()
		return persistInstanceData(repoID, i.ToInstanceData())
	}
}
