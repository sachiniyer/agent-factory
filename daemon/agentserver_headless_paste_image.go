package daemon

import (
	"fmt"

	"github.com/sachiniyer/agent-factory/internal/runtimetoken"
	"github.com/sachiniyer/agent-factory/session"
)

// The sandbox side of a pasted image (#8902): the driving daemon forwards the
// bytes it already checked, and this agent-server checks them again before it
// saves them in its own session dir — outside the worktree, excluded from
// archive pushes, and removed when the sandbox is reaped. Advertised as
// session.PasteImageFeature on /v1/health. Internal like the rest of
// /v1/agent/*: daemon-to-agent-server only, behind the same token gate.

// agentPasteImageRequest carries the image; []byte travels as base64.
type agentPasteImageRequest struct {
	Data []byte `json:"data"`
}

// agentPasteImageResponse names the saved file's absolute path on this host.
type agentPasteImageResponse struct {
	Path string `json:"path"`
}

// pasteImageSessionDir resolves the session dir; a var so tests can point it
// at a temp dir instead of the test binary's own.
var pasteImageSessionDir = runtimetoken.SessionDir

// PasteImage saves the image and answers its path. It types nothing into the
// agent: the browser pastes the path through its own input path.
func (hs *headlessServer) PasteImage(req agentPasteImageRequest, resp *agentPasteImageResponse) error {
	dir, err := pasteImageSessionDir()
	if err != nil {
		return fmt.Errorf("paste image: cannot find this sandbox's session dir: %w", err)
	}
	path, err := session.SavePastedImage(session.SandboxPastedImageDir(dir), req.Data)
	if err != nil {
		return err
	}
	resp.Path = path
	return nil
}
