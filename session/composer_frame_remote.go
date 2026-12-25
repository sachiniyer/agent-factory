package session

import (
	"errors"
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// ComposerFrameFeature is the /v1/health feature token of an agent-server that
// answers POST /v1/agent/composer-frame: the agent tab's grid and cursor read
// in one tmux command list, so the daemon's mail pump can judge a sandbox's
// input box exactly as it judges a local one (#8235). It mirrors the daemon's
// agentServerWireFeatures entry; session cannot import daemon.
const ComposerFrameFeature = "composer-frame"

// ErrComposerFrameUnsupported is the answer of a remote agent-server that
// cannot serve a composer frame for the tab: it predates the route, or the
// sandbox has not yet been told the agent tab's id. The caller falls back to
// the text-only read it has always used there.
var ErrComposerFrameUnsupported = errors.New("the agent-server cannot read a composer frame for this tab")

// composerFrameTimeout bounds one frame read. The mail pump visits sessions
// one after another, so a sandbox that stops answering must cost the pass a
// few seconds, not remoteAgentCallTimeout.
var composerFrameTimeout = 5 * time.Second

// composerFrameBackoff is how long a sandbox whose frame read failed answers
// "cannot tell" without another network call, so one unreachable sandbox costs
// at most one composerFrameTimeout per backoff, not one per pump pass.
var composerFrameBackoff = 30 * time.Second

// agentComposerFrameReq and agentComposerFrameResp are the composer-frame
// route's wire shapes; they mirror the daemon's agentComposerFrameRequest and
// agentComposerFrameResponse.
type agentComposerFrameReq struct {
	TabID string `json:"tab_id"`
}

type agentComposerFrameResp struct {
	Grid      string `json:"grid"`
	CursorCol int    `json:"cursor_col"`
	CursorRow int    `json:"cursor_row"`
}

var _ ComposerFramer = (*remoteAgentServer)(nil)

// ComposerFrameByID implements ComposerFramer over the composer-frame route.
// It never probes /v1/health and never wakes or resumes anything: it reads the
// cached advertisement and asks the agent-server that is already attached,
// so the read is not an operation on the session (no EnsureRemoteAwake, no
// contact stamped for the idle-pause window).
func (s *remoteAgentServer) ComposerFrameByID(tabID string) (tmux.ComposerFrame, error) {
	now := time.Now()
	s.mu.Lock()
	closed, synced, failUntil := s.closed, s.agentTabSynced == tabID, s.frameFailUntil
	s.mu.Unlock()
	if closed {
		return tmux.ComposerFrame{}, fmt.Errorf("remote session %q is being terminated", s.rc.title)
	}
	// The back-off comes first, so it holds an older sandbox's text-only
	// fallback read too: one back-off per sandbox for reads and sends.
	if now.Before(failUntil) {
		return tmux.ComposerFrame{}, fmt.Errorf("remote session %q: a composer read or nudge failed less than %s ago", s.rc.title, composerFrameBackoff)
	}
	if !s.hasFeatureCached(ComposerFrameFeature) {
		return tmux.ComposerFrame{}, ErrComposerFrameUnsupported
	}
	// Only the agent tab is ever read, and the sandbox addresses it by id only
	// once it has been told that id (ReconcileAgentTabID, every sweep). Asking
	// it here would be a network call of its own.
	if !synced {
		return tmux.ComposerFrame{}, ErrComposerFrameUnsupported
	}
	var resp agentComposerFrameResp
	if err := s.rc.callWithin("/v1/agent/composer-frame", agentComposerFrameReq{TabID: tabID}, &resp, composerFrameTimeout); err != nil {
		s.backOffComposer()
		return tmux.ComposerFrame{}, err
	}
	return tmux.ComposerFrame{Grid: resp.Grid, CursorCol: resp.CursorCol, CursorRow: resp.CursorRow}, nil
}

// backOffComposer starts the composer back-off: reads answer "cannot tell"
// without a network call for composerFrameBackoff.
func (s *remoteAgentServer) backOffComposer() {
	s.mu.Lock()
	s.frameFailUntil = time.Now().Add(composerFrameBackoff)
	s.mu.Unlock()
}

// BackOffComposerReads starts the composer back-off for this session's
// sandbox after the mail pump's nudge send failed or ran out of its budget,
// so the same 30 s covers a sandbox that answers reads but stalls sends. A
// no-op for a local session.
func (i *Instance) BackOffComposerReads() {
	i.mu.RLock()
	rs := i.remoteTabServerCachedLocked()
	i.mu.RUnlock()
	if rs != nil {
		rs.backOffComposer()
	}
}

// ComposerFrameAdvertised reports whether this session's sandbox is known to
// serve composer frames. It never touches the network: the advertisement is
// cached when the agent-server is provisioned, launched or snapshotted. False
// for a local session, whose frame is read in-process instead.
func (i *Instance) ComposerFrameAdvertised() bool {
	i.mu.RLock()
	rs := i.remoteTabServerCachedLocked()
	i.mu.RUnlock()
	return rs != nil && rs.hasFeatureCached(ComposerFrameFeature)
}
