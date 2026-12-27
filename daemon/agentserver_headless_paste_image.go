package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"syscall"

	"github.com/sachiniyer/agent-factory/internal/runtimetoken"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// The sandbox side of a pasted image (#8902): the driving daemon forwards the
// bytes it already checked, and this agent-server checks them again before it
// saves them — outside the worktree — and answers the path. Advertised as
// session.PasteImageFeature on /v1/health. Internal like the rest of
// /v1/agent/*: daemon-to-agent-server only, behind the same token gate.
//
// Where: the af-images folder of this agent-server's session dir, which is
// excluded from archive pushes and removed when the sandbox is reaped. A
// Docker session's "session dir" is the binary's own /usr/local/bin, which a
// non-root runtime user (an account-bound session runs as the account's UID)
// cannot write; on that permission refusal (or a read-only file system), and
// only then, the image goes to a private 0700 temp dir this process creates
// instead, which leaves with the container.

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

// pasteImageTemp is the fallback folder, made once per process with a random
// name (os.MkdirTemp, mode 0700), so no other user can have pre-created it.
var pasteImageTemp struct {
	sync.Mutex
	dir string
}

// PasteImage saves the image and answers its path. It types nothing into the
// agent: the browser pastes the path through its own input path.
func (hs *headlessServer) PasteImage(req agentPasteImageRequest, resp *agentPasteImageResponse) error {
	if _, err := session.PastedImageExt(req.Data); err != nil {
		return err
	}
	if dir, err := pasteImageSessionDir(); err == nil {
		path, saveErr := session.SavePastedImage(session.SandboxPastedImageDir(dir), req.Data)
		if saveErr == nil {
			resp.Path = path
			return nil
		}
		// Only "this user may not write there" moves the image: any other
		// failure is a real fault, answered as it is rather than hidden.
		if !sessionDirNotWritable(saveErr) {
			return saveErr
		}
		log.WarningLog.Printf("paste image: the session dir %s is not writable here (%v); using a private temp dir", dir, saveErr)
	}
	tmp, err := pasteImageTempDir()
	if err != nil {
		return fmt.Errorf("paste image: no folder this sandbox can write: %w", err)
	}
	path, err := session.SavePastedImage(tmp, req.Data)
	if err != nil {
		return err
	}
	resp.Path = path
	return nil
}

// sessionDirNotWritable is the one failure the temp fallback is for: the
// runtime user lacks permission, or the session dir is on a read-only file
// system.
func sessionDirNotWritable(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS)
}

func pasteImageTempDir() (string, error) {
	pasteImageTemp.Lock()
	defer pasteImageTemp.Unlock()
	if pasteImageTemp.dir != "" {
		if info, err := os.Lstat(pasteImageTemp.dir); err == nil && info.IsDir() {
			return pasteImageTemp.dir, nil
		}
	}
	dir, err := os.MkdirTemp("", "af-images-")
	if err != nil {
		return "", err
	}
	pasteImageTemp.dir = dir
	return dir, nil
}
