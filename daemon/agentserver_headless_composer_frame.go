package daemon

import (
	"fmt"

	"github.com/sachiniyer/agent-factory/session"
)

// The composer-frame route (#8235): the agent tab's grid and cursor, read in
// one tmux command list inside the sandbox, so the daemon's mail pump judges
// a sandbox's input box exactly as it judges a local one. Only the read
// happens here; the judging stays in the daemon, so a theme fix never needs a
// new sandbox. Advertised as session.ComposerFrameFeature on /v1/health.

// agentComposerFrameRequest names the tab by its stable id.
type agentComposerFrameRequest struct {
	TabID string `json:"tab_id"`
}

// agentComposerFrameResponse is tmux.ComposerFrame over the wire.
type agentComposerFrameResponse struct {
	Grid      string `json:"grid"`
	CursorCol int    `json:"cursor_col"`
	CursorRow int    `json:"cursor_row"`
}

// ComposerFrame reads the tab's composer frame through the workspace's local
// agent server. It is a read: it starts, resumes and types nothing.
func (hs *headlessServer) ComposerFrame(req agentComposerFrameRequest, resp *agentComposerFrameResponse) error {
	framer, ok := hs.as.(session.ComposerFramer)
	if !ok {
		return fmt.Errorf("composer frame: this workspace's runtime cannot read one")
	}
	if req.TabID == "" {
		return fmt.Errorf("composer frame: tab_id is required")
	}
	frame, err := framer.ComposerFrameByID(req.TabID)
	if err != nil {
		return err
	}
	resp.Grid, resp.CursorCol, resp.CursorRow = frame.Grid, frame.CursorCol, frame.CursorRow
	return nil
}
