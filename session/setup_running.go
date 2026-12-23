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

const agentSetupStatusPath = "/v1/agent/setup-status"

// agentSetupStatusResp mirrors daemon/agentserver_headless_workspace.go's
// agentSetupStatusResponse.
type agentSetupStatusResp struct {
	Running bool      `json:"running"`
	Since   time.Time `json:"since,omitzero"`
	Output  []string  `json:"output,omitempty"`
	Failed  []string  `json:"failed,omitempty"`
}

var (
	remoteSetupPollInterval = 2 * time.Second
	// remoteSetupPollFailures is how many status checks in a row may go
	// unanswered before the daemon stops following the run. The readiness wait
	// then arms its budget, which is what it did before it could follow one.
	remoteSetupPollFailures = 15
)

// remoteSetupState is the daemon's watch over an off-box run. Guarded by i.mu.
type remoteSetupState struct {
	running *SetupRunningData
	// done closes when the watched run ends or stops being followed.
	done       chan struct{}
	hungLogged bool
	// changed says the projection moved since TakeSetupRunningChange.
	changed bool
}

// watchSetup starts following the sandbox's post_worktree_commands after a
// launch. An agent-server that predates the route has nothing to report.
func (s *remoteAgentServer) watchSetup() {
	if s.inst == nil {
		return
	}
	var st agentSetupStatusResp
	if err := s.rc.call(agentSetupStatusPath, struct{}{}, &st); err != nil {
		if !errors.Is(err, errAgentRouteMissing) {
			log.WarningLog.Printf("session %q: could not read its setup status: %v", s.inst.Title, err)
		}
		return
	}
	if done := s.inst.beginRemoteSetup(st); done != nil {
		go s.inst.followRemoteSetup(s.rc, done)
	}
}

// beginRemoteSetup records st and, when the run is still going, starts a new
// watch and returns its done channel. A watch it replaces stops on its next look.
func (i *Instance) beginRemoteSetup(st agentSetupStatusResp) chan struct{} {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.noteRemoteSetupFailuresLocked(st.Failed)
	if !st.Running {
		return nil
	}
	since := st.Since
	if since.IsZero() {
		since = time.Now()
	}
	done := make(chan struct{})
	i.remoteSetup = remoteSetupState{
		running: &SetupRunningData{Since: since, Output: st.Output},
		done:    done,
		changed: true,
	}
	return done
}

func (i *Instance) followRemoteSetup(rc *remoteAgentClient, done chan struct{}) {
	defer i.endRemoteSetup(done)
	for failures := 0; failures < remoteSetupPollFailures; {
		time.Sleep(remoteSetupPollInterval)
		var st agentSetupStatusResp
		if err := rc.call(agentSetupStatusPath, struct{}{}, &st); err != nil {
			failures++
			continue
		}
		failures = 0
		if !i.applyRemoteSetup(done, st) {
			return
		}
	}
	log.WarningLog.Printf("session %q: stopped following its post_worktree_commands: %d status checks in a row went unanswered", i.Title, remoteSetupPollFailures)
}

// applyRemoteSetup records one status and reports whether to keep following.
func (i *Instance) applyRemoteSetup(done chan struct{}, st agentSetupStatusResp) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.remoteSetup.done != done {
		return false
	}
	i.noteRemoteSetupFailuresLocked(st.Failed)
	if !st.Running {
		return false
	}
	r := i.remoteSetup.running
	if !slices.Equal(r.Output, st.Output) {
		r.Output = st.Output
		i.remoteSetup.changed = true
	}
	if elapsed := time.Since(r.Since); elapsed >= PostWorktreeHookGrace && !i.remoteSetup.hungLogged {
		i.remoteSetup.hungLogged = true
		log.WarningLog.Printf("session %q: post_worktree_commands still running after %s; the agent's readiness budget no longer waits for them; last output: %s",
			i.Title, elapsed.Round(time.Second), strings.Join(st.Output, " | "))
	}
	return true
}

func (i *Instance) endRemoteSetup(done chan struct{}) {
	i.mu.Lock()
	if i.remoteSetup.done == done {
		i.remoteSetup = remoteSetupState{changed: true}
	}
	i.mu.Unlock()
	close(done)
}

// noteRemoteSetupFailuresLocked puts each failed entry's note on the row and in
// the daemon log, once: every note names its own output log, so a repeat is
// the same failure. Caller holds i.mu.
func (i *Instance) noteRemoteSetupFailuresLocked(notes []string) {
	for _, note := range notes {
		if strings.TrimSpace(note) == "" || strings.Contains(i.setupHookFailed, note) {
			continue
		}
		log.ErrorLog.Printf("session %q: %s", i.Title, note)
		if i.setupHookFailed == "" {
			i.setupHookFailed = note
		} else {
			i.setupHookFailed += "; " + note
		}
		i.remoteSetup.changed = true
		i.touchLocked()
	}
}

// remoteSetupDone is the readiness wait's hooks-done channel for an off-box
// row: nil unless a run is being followed.
func (i *Instance) remoteSetupDone() <-chan struct{} {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.remoteSetup.done == nil {
		return nil
	}
	return i.remoteSetup.done
}

// TakeSetupRunningChange reports whether the setup projection moved since the
// last call, so the daemon's poll publishes and persists the row.
func (i *Instance) TakeSetupRunningChange() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	changed := i.remoteSetup.changed
	i.remoteSetup.changed = false
	return changed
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
