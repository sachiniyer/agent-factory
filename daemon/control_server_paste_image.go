package daemon

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/sachiniyer/agent-factory/session"
)

// PasteImage (#8902) saves an image the web client was handed — a paste, a drop
// or a picked photo — on the machine where the session's agent runs, and
// answers the saved file's absolute path. The client then pastes that path
// through its ordinary input path; this route types nothing.
//
// It is an operator-only catalog route, not opted into the sandbox scope: the
// same authorization as the PTY stream the browser types through. The image
// rides base64 in the JSON body, so the control listener's JSON-only CSRF guard
// and its 16 MiB body cap apply unchanged (session.MaxPastedImageBytes is sized
// to fit). The bytes are never logged and never named in an error.

// PasteImageRequest names the session by stable id and carries the image.
type PasteImageRequest struct {
	ID string `json:"id"`
	// Data is the image file's bytes; JSON carries them as base64.
	Data []byte `json:"data"`
}

// PasteImageResponse is the saved file's absolute path on the agent's machine.
type PasteImageResponse struct {
	Path string `json:"path"`
}

// pasteImageRefusal is a refusal the client caused (not an image, too large),
// answered as 400/413 rather than a 500.
type pasteImageRefusal struct {
	err    error
	status int
}

func (r pasteImageRefusal) Error() string   { return r.err.Error() }
func (r pasteImageRefusal) Unwrap() error   { return r.err }
func (r pasteImageRefusal) HTTPStatus() int { return r.status }

func (s *controlServer) PasteImage(req PasteImageRequest, resp *PasteImageResponse) error {
	if err := s.requireStateMutationAdmission(); err != nil {
		return err
	}
	if req.ID == "" {
		return pasteImageRefusal{errors.New("id is required"), http.StatusBadRequest}
	}
	if _, err := session.PastedImageExt(req.Data); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, session.ErrImageTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		return pasteImageRefusal{err, status}
	}
	instance, _, title, _, _, err := s.manager.resolveActionSession(req.ID, "", "")
	if err != nil {
		return err
	}
	paster, ok := instance.AgentServer().(session.ImagePaster)
	if !ok {
		return fmt.Errorf("session %q cannot take an image right now", title)
	}
	path, err := paster.PasteImage(req.Data)
	if err != nil {
		return err
	}
	resp.Path = path
	return nil
}
