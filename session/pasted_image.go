package session

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/sachiniyer/agent-factory/config"
)

// Pasted images (#8902): the web client hands an image to the daemon, af saves
// it on the machine where the agent runs, and the client pastes the saved
// file's absolute path into the agent's input box. Claude Code and Codex turn
// a bracketed paste that is nothing but an image path into an attached image;
// for other agents the path is still useful text.
//
// The bytes are checked by content, never by the client's name or type, and
// af picks the file name. The file lands outside the worktree — so it can never
// be committed by accident — readable by the user only, and goes with the
// session. Image bytes never reach a log line or an error message.

// MaxPastedImageBytes is the largest image af accepts. Its base64 form fits
// under the daemon's 16 MiB JSON body cap with room for the envelope, so the
// upload needs no route-specific cap.
const MaxPastedImageBytes = 10 << 20

// PasteImageFeature is the /v1/health feature token of an agent-server that
// answers POST /v1/agent/paste-image. It mirrors the daemon's
// agentServerWireFeatures entry; session cannot import daemon.
const PasteImageFeature = "image-paste"

// pastedImageRootName is the AF-home directory local sessions' images live
// under (<AF home>/af-images/<id>), and the directory name inside a sandbox's
// session dir. It is a sibling of af-setup and shares its removal guards.
const pastedImageRootName = "af-images"

// pasteImageTimeout bounds the transfer of one image to a sandbox.
var pasteImageTimeout = 60 * time.Second

// ErrPasteImageUnsupported is the answer for a sandbox whose agent-server
// predates the paste-image route.
var ErrPasteImageUnsupported = errors.New("this sandbox runs an older af that cannot take an image; upgrade the sandbox's af and try again")

// ErrNotAnImage and ErrImageTooLarge are the refusals for a file af will not
// save. Their text is what the user reads.
var (
	ErrNotAnImage    = errors.New("not an image: af takes PNG, JPEG, GIF or WebP")
	ErrImageTooLarge = fmt.Errorf("the image is larger than %d MiB", MaxPastedImageBytes>>20)
)

// ImagePaster is the agent server that can save a pasted image where the agent
// runs and answer the saved file's absolute path. It types nothing: the client
// pastes the path through its own input path.
type ImagePaster interface {
	PasteImage(data []byte) (string, error)
}

// PastedImageExt checks data by content and answers the file extension af
// saves it under. Only PNG, JPEG, GIF and WebP pass, up to MaxPastedImageBytes.
func PastedImageExt(data []byte) (string, error) {
	if len(data) > MaxPastedImageBytes {
		return "", ErrImageTooLarge
	}
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return ".png", nil
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		return ".jpg", nil
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return ".gif", nil
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return ".webp", nil
	}
	return "", ErrNotAnImage
}

// SavePastedImage checks data and writes it into dir under a name af chooses,
// answering the file's absolute path. dir is created 0700 and the file 0600,
// created exclusively so an existing path is never overwritten or followed.
func SavePastedImage(dir string, data []byte) (string, error) {
	ext, err := PastedImageExt(data)
	if err != nil {
		return "", err
	}
	// Under the AF home for a local session, so the abandoned-daemon latch
	// applies; inside a sandbox session dir it is a plain MkdirAll.
	if err := config.MkdirAllUnderAFHome(dir, 0o700); err != nil {
		return "", fmt.Errorf("could not create the image folder: %w", err)
	}
	// MkdirAll leaves an existing dir's mode alone; tighten it either way.
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", fmt.Errorf("could not secure the image folder: %w", err)
	}
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("could not name the image: %w", err)
	}
	path := filepath.Join(dir, "image-"+hex.EncodeToString(nonce[:])+ext)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("could not save the image: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(path)
		return "", fmt.Errorf("could not save the image: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", fmt.Errorf("could not save the image: %w", err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return abs, nil
}

// SandboxPastedImageDir is where an agent-server saves a pasted image: the
// af-images folder in its session dir, which sits outside the worktree, is
// excluded from archive pushes, and is removed when the sandbox is reaped.
func SandboxPastedImageDir(sessionDir string) string {
	return filepath.Join(sessionDir, pastedImageRootName)
}

var _ ImagePaster = (*localAgentServer)(nil)

// PasteImage implements ImagePaster for a local session: the image goes to
// <AF home>/af-images/<session id>, removed with the session's setup payload.
func (s *localAgentServer) PasteImage(data []byte) (string, error) {
	dir, ok := localStagingSessionDir(pastedImageRootName, s.inst.ID)
	if !ok {
		return "", fmt.Errorf("session %q has no id af can store an image under", s.inst.Title)
	}
	return SavePastedImage(dir, data)
}

// agentPasteImageReq and agentPasteImageResp are the paste-image route's wire
// shapes; they mirror the daemon's agentPasteImageRequest and
// agentPasteImageResponse. []byte travels as base64.
type agentPasteImageReq struct {
	Data []byte `json:"data"`
}

type agentPasteImageResp struct {
	Path string `json:"path"`
}

var _ ImagePaster = (*remoteAgentServer)(nil)

// PasteImage implements ImagePaster for a sandbox: the bytes go to its
// agent-server, which checks them again and saves them in its session dir.
func (s *remoteAgentServer) PasteImage(data []byte) (string, error) {
	if _, err := PastedImageExt(data); err != nil {
		return "", err
	}
	switch s.featureVerdict(PasteImageFeature) {
	case featureAbsent:
		return "", ErrPasteImageUnsupported
	case featureUnknown:
		return "", errors.New("af could not read what this sandbox's af supports; try again")
	}
	var resp agentPasteImageResp
	if err := s.rc.callWithin("/v1/agent/paste-image", agentPasteImageReq{Data: data}, &resp, pasteImageTimeout); err != nil {
		if errors.Is(err, errAgentRouteMissing) {
			return "", ErrPasteImageUnsupported
		}
		return "", err
	}
	if resp.Path == "" {
		return "", errors.New("the sandbox saved the image but did not say where")
	}
	return resp.Path, nil
}
