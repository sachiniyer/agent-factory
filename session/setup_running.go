package session

import (
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/git"
)

// An off-box session's post_worktree_commands run inside its sandbox, where the
// daemon has no worktree to watch (#5571 W2.6). After a launch the daemon asks
// the agent-server how the run is going and keeps asking while it runs. That
// gives the readiness wait a hooks-done channel, as a local worktree does, and
// gives the row the run's start, its last output and each failed entry's note.

// PostWorktreeHookGrace bounds how long a running post_worktree_commands run
// may hold the agent's readiness budget open. A run still going after it is
// reported in the daemon log with its last output.
const PostWorktreeHookGrace = 10 * time.Minute

// SetupRunningData projects an off-box session's running post_worktree_commands
// (#5571 W2.6). Output is the last lines of the running entry's log. It is
// projection-only: ForStorage drops it.
type SetupRunningData struct {
	Since  time.Time `json:"since"`
	Output []string  `json:"output,omitempty"`
}

// AgentSetupStatusPath is the agent-server route that reports the workspace's
// post_worktree_commands run.
const AgentSetupStatusPath = "/v1/agent/setup-status"

// AgentSetupStatusResp is that route's reply, which the daemon follows to hold
// the agent's readiness budget and to show the run on the row.
type AgentSetupStatusResp struct {
	Running bool `json:"running"`
	// ElapsedMS is the run's age on the host's clock, never a host timestamp:
	// the two clocks need not agree.
	ElapsedMS int64    `json:"elapsed_ms,omitempty"`
	Output    []string `json:"output,omitempty"`
	Failed    []string `json:"failed,omitempty"`
}

// remoteSetupNoteBudget bounds how much of setup_hook_failed the sandbox's
// failure notes may fill. Past it a note keeps its head — the entry, its
// status and its log on the host — and drops its quoted output.
const remoteSetupNoteBudget = 4096

var (
	remoteSetupPollInterval = 2 * time.Second
	// remoteSetupCheckTimeout bounds one status check, and
	// remoteSetupGiveUpAfter how long the checks may go unanswered in all.
	// Past it the daemon stops following the run and the readiness wait arms
	// its budget.
	remoteSetupCheckTimeout = 5 * time.Second
	remoteSetupGiveUpAfter  = 30 * time.Second
)

// remoteSetupState is the daemon's watch over an off-box run. Guarded by i.mu.
type remoteSetupState struct {
	running *SetupRunningData
	// done closes when the watched run ends or stops being followed.
	done chan struct{}
	// rc is the runtime the watch reads. A status from any other client —
	// a sandbox since replaced or cleared — writes nothing.
	rc         *remoteAgentClient
	hungLogged bool
	// publish says the projection moved since TakeSetupRunningChange; persist
	// says setup_hook_failed did, the only part of it storage keeps.
	publish, persist bool
	// observer, when set, hears every projection change as it happens: a
	// create still waiting on readiness is not yet a row the poll publishes.
	observer func(*SetupRunningData)
}

// watchSetup starts following the sandbox's post_worktree_commands after a
// launch. An agent-server that predates the route has nothing to report.
func (s *remoteAgentServer) watchSetup() {
	if s.inst == nil {
		return
	}
	var st AgentSetupStatusResp
	if err := s.rc.callWithin(AgentSetupStatusPath, struct{}{}, &st, remoteSetupCheckTimeout); err != nil {
		if !errors.Is(err, errAgentRouteMissing) {
			log.WarningLog.Printf("session %q: could not read its setup status: %v", s.inst.Title, err)
		}
		return
	}
	if done := s.inst.beginRemoteSetup(s.rc, st); done != nil {
		go s.inst.followRemoteSetup(s.rc, done)
	}
}

// beginRemoteSetup records st and, when the run is still going, starts a new
// watch and returns its done channel. It records nothing unless rc is the
// row's bound runtime. A watch it replaces stops on its next look.
func (i *Instance) beginRemoteSetup(rc *remoteAgentClient, st AgentSetupStatusResp) chan struct{} {
	i.mu.Lock()
	if i.remoteClient != rc {
		i.mu.Unlock()
		return nil
	}
	st = redactSetupStatus(st)
	changed := i.noteRemoteSetupFailuresLocked(st.Failed)
	var done chan struct{}
	if st.Running {
		changed = true
		// Since is on the daemon's clock: now, less what the host measured.
		since := time.Now().Add(-time.Duration(max(st.ElapsedMS, 0)) * time.Millisecond)
		done = make(chan struct{})
		i.resetRemoteSetupLocked(&SetupRunningData{Since: since, Output: st.Output}, done, rc)
	} else if i.remoteSetup.done != nil {
		i.resetRemoteSetupLocked(nil, nil, nil) // a run already over retires the old watch
		changed = true
	}
	notify := i.setupNotifyLocked(changed)
	i.mu.Unlock()
	notify()
	return done
}

func (i *Instance) followRemoteSetup(rc *remoteAgentClient, done chan struct{}) {
	defer i.endRemoteSetup(done)
	for lastAnswer := time.Now(); time.Since(lastAnswer) < remoteSetupGiveUpAfter; {
		time.Sleep(remoteSetupPollInterval)
		var st AgentSetupStatusResp
		if err := rc.callWithin(AgentSetupStatusPath, struct{}{}, &st, remoteSetupCheckTimeout); err != nil {
			continue
		}
		lastAnswer = time.Now()
		if !i.applyRemoteSetup(done, st) {
			return
		}
	}
	log.WarningLog.Printf("session %q: stopped following its post_worktree_commands: its agent-server did not answer for %s", i.Title, remoteSetupGiveUpAfter)
}

// applyRemoteSetup records one status and reports whether to keep following.
func (i *Instance) applyRemoteSetup(done chan struct{}, st AgentSetupStatusResp) bool {
	i.mu.Lock()
	if i.remoteSetup.done != done || i.remoteClient != i.remoteSetup.rc {
		i.mu.Unlock()
		return false
	}
	st = redactSetupStatus(st)
	changed := i.noteRemoteSetupFailuresLocked(st.Failed)
	keep := st.Running
	if r := i.remoteSetup.running; keep && !slices.Equal(r.Output, st.Output) {
		r.Output = st.Output
		i.remoteSetup.publish, changed = true, true
	}
	if elapsed := time.Since(i.remoteSetup.running.Since); keep && elapsed >= PostWorktreeHookGrace && !i.remoteSetup.hungLogged {
		i.remoteSetup.hungLogged = true
		log.WarningLog.Printf("session %q: post_worktree_commands still running after %s; the agent's readiness budget no longer waits for them; last output: %s",
			i.Title, elapsed.Round(time.Second), strings.Join(st.Output, " | "))
	}
	notify := i.setupNotifyLocked(changed)
	i.mu.Unlock()
	notify()
	return keep
}

func (i *Instance) endRemoteSetup(done chan struct{}) {
	i.mu.Lock()
	changed := i.remoteSetup.done == done
	if changed {
		i.resetRemoteSetupLocked(nil, nil, nil)
	}
	notify := i.setupNotifyLocked(changed)
	i.mu.Unlock()
	notify()
	close(done)
}

// retireRemoteSetupLocked ends the watch when the row's runtime is cleared or
// replaced. Its goroutine sees the change on its next look and closes done.
// Caller holds i.mu.
func (i *Instance) retireRemoteSetupLocked() {
	if i.remoteSetup.done != nil || i.remoteSetup.running != nil {
		i.resetRemoteSetupLocked(nil, nil, nil)
	}
}

// resetRemoteSetupLocked starts the watch over, keeping what outlives a watch:
// an unwritten persist and the observer. Caller holds i.mu.
func (i *Instance) resetRemoteSetupLocked(running *SetupRunningData, done chan struct{}, rc *remoteAgentClient) {
	i.remoteSetup = remoteSetupState{
		running: running, done: done, rc: rc, publish: true,
		persist: i.remoteSetup.persist, observer: i.remoteSetup.observer,
	}
}

// setupNotifyLocked returns the call that tells the observer about a change
// this call made; it runs after i.mu is released. Caller holds i.mu.
func (i *Instance) setupNotifyLocked(changed bool) func() {
	observer := i.remoteSetup.observer
	if observer == nil || !changed {
		return func() {}
	}
	running := cloneSetupRunning(i.remoteSetup.running)
	return func() { observer(running) }
}

// ObserveSetupRunning installs fn to hear each change to the row's running
// setup until the returned stop is called. The daemon uses it while a create
// waits on readiness, when the row exists only as a pending projection.
func (i *Instance) ObserveSetupRunning(fn func(*SetupRunningData)) (stop func()) {
	i.mu.Lock()
	i.remoteSetup.observer = fn
	i.mu.Unlock()
	return func() {
		i.mu.Lock()
		i.remoteSetup.observer = nil
		i.mu.Unlock()
	}
}

// redactSetupStatus runs hook output and failure notes through the credential
// redactor before they reach the row or the daemon log. The agent-server
// redacts them before they leave the sandbox as well, but the daemon does not
// rely on what a remote process sends: this pass is its own redaction, not a
// shim for an older agent-server, so it stays.
func redactSetupStatus(st AgentSetupStatusResp) AgentSetupStatusResp {
	st.Output = log.RedactLines(st.Output)
	st.Failed = log.RedactLines(st.Failed)
	return st
}

// noteRemoteSetupFailuresLocked puts each failed entry's note on the row and in
// the daemon log, once: every note's head names its own output log, so a
// repeat is the same failure. The daemon log gets the whole note; the row
// keeps every note's head and quotes output only within
// remoteSetupNoteBudget. Caller holds i.mu.
func (i *Instance) noteRemoteSetupFailuresLocked(notes []string) (changed bool) {
	for _, note := range notes {
		head, _, _ := strings.Cut(note, git.HookFailedOutputMarker)
		if strings.TrimSpace(head) == "" || strings.Contains(i.setupHookFailed, head) {
			continue
		}
		log.ErrorLog.Printf("session %q: %s", i.Title, note)
		if len(i.setupHookFailed)+len(note) > remoteSetupNoteBudget {
			note = head
		}
		if i.setupHookFailed == "" {
			i.setupHookFailed = note
		} else {
			i.setupHookFailed += "; " + note
		}
		i.remoteSetup.publish, i.remoteSetup.persist = true, true
		i.touchLocked()
		changed = true
	}
	return changed
}

// remoteSetupDone is the readiness wait's hooks-done channel for an off-box
// row: nil unless a run is being followed.
func (i *Instance) remoteSetupDone() <-chan struct{} {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.remoteSetup.done
}

// TakeSetupRunningChange reports what moved since the last call: publish when
// the projection did, persist only when a failure note did — setup_running
// itself is never stored, so an output line alone writes nothing to disk.
func (i *Instance) TakeSetupRunningChange() (publish, persist bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	publish, persist = i.remoteSetup.publish, i.remoteSetup.persist
	i.remoteSetup.publish, i.remoteSetup.persist = false, false
	return publish, persist
}

// SetupRunningSnapshot is the row's running setup, or nil.
func (i *Instance) SetupRunningSnapshot() *SetupRunningData {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return cloneSetupRunning(i.remoteSetup.running)
}

// ReconcileSetupRunning mirrors the daemon's projection onto a client's row.
func (i *Instance) ReconcileSetupRunning(v *SetupRunningData) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	cur := i.remoteSetup.running
	if (cur == nil) == (v == nil) && (cur == nil || (cur.Since.Equal(v.Since) && slices.Equal(cur.Output, v.Output))) {
		return false
	}
	i.remoteSetup.running = cloneSetupRunning(v)
	return true
}

// PostWorktreeHookStatus is the worktree's hook run status — what an
// agent-server reports for its sandbox. Zero without a worktree.
func (i *Instance) PostWorktreeHookStatus() git.HookRunStatus {
	i.mu.RLock()
	gw := i.gitWorktree
	i.mu.RUnlock()
	if gw == nil {
		return git.HookRunStatus{}
	}
	return gw.HookRunStatus()
}

func cloneSetupRunning(r *SetupRunningData) *SetupRunningData {
	if r == nil {
		return nil
	}
	return &SetupRunningData{Since: r.Since, Output: slices.Clone(r.Output)}
}

// BeginSetupRunningForTest starts a watch as a running sandbox's first status
// would, with no agent-server behind it, and returns the call that ends it.
func (i *Instance) BeginSetupRunningForTest(output []string) (end func()) {
	i.mu.RLock()
	rc := i.remoteClient
	i.mu.RUnlock()
	done := i.beginRemoteSetup(rc, AgentSetupStatusResp{Running: true, Output: output})
	return func() { i.endRemoteSetup(done) }
}
