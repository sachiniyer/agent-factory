package session

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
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
// answering the file's absolute path. It is the sandbox-side writer, where dir
// lies in the sandbox's own session dir (or a temp dir this process made):
// dir is created 0700 when missing, and the file 0600, exclusively, so an
// existing path is never overwritten. It never re-modes an existing folder,
// and refuses a dir that is a link.
func SavePastedImage(dir string, data []byte) (string, error) {
	ext, err := PastedImageExt(data)
	if err != nil {
		return "", err
	}
	if err := config.MkdirAllUnderAFHome(dir, 0o700); err != nil {
		return "", fmt.Errorf("could not create the image folder: %w", err)
	}
	// The folder itself must be real, as for a local session: a link into the
	// worktree would put images among committable files, and one outside the
	// session dir would outlive the session's removal. (Its parents may be
	// links — a symlinked home is fine.)
	if info, err := os.Lstat(dir); err != nil {
		return "", fmt.Errorf("could not open the image folder: %w", err)
	} else if !info.IsDir() {
		return "", linkedImageFolder(dir)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return "", fmt.Errorf("could not open the image folder: %w", err)
	}
	defer root.Close()
	name, err := writeImage(root, ".", ext, data)
	if err != nil {
		return "", err
	}
	return filepath.Join(abs, name), nil
}

// writeImage creates sub/image-<16 hex><ext> inside root — every path
// operation confined to the root's handle — writes data, and answers the name
// relative to sub. A failed write removes the partial file.
func writeImage(root *os.Root, sub, ext string, data []byte) (string, error) {
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("could not name the image: %w", err)
	}
	name := "image-" + hex.EncodeToString(nonce[:]) + ext
	rel := filepath.Join(sub, name)
	f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("could not save the image: %w", err)
	}
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = root.Remove(rel)
		return "", fmt.Errorf("could not save the image: %w", werr)
	}
	return name, nil
}

// saveLocalPastedImage writes a local session's image into
// <AF home>/af-images/<id> through the VERIFIED staging root — the same
// openVerifiedStagingRoot every removal path uses. Saving and reclaim must
// agree, as for af-setup: a linked root is refused (the kill and the sweep will
// not delete through it, so images written there would stay forever), and the
// id folder is created and checked through the root's handle, so a linked id
// folder is refused too rather than written through or re-moded.
func saveLocalPastedImage(title, id string, data []byte) (string, error) {
	ext, err := PastedImageExt(data)
	if err != nil {
		return "", err
	}
	dir, ok := localStagingSessionDir(pastedImageRootName, id)
	if !ok {
		return "", fmt.Errorf("session %q has no id af can store an image under", title)
	}
	home := filepath.Dir(filepath.Dir(dir))
	if info, lerr := os.Lstat(filepath.Join(home, pastedImageRootName)); lerr != nil {
		if err := config.MkdirAllUnderAFHome(filepath.Join(home, pastedImageRootName), 0o700); err != nil {
			return "", fmt.Errorf("could not create the image folder: %w", err)
		}
	} else if !info.IsDir() {
		return "", linkedImageFolder(filepath.Join(home, pastedImageRootName))
	}
	root, rootPath, err := openVerifiedStagingRoot(home, pastedImageRootName)
	switch {
	case errors.Is(err, errNotRealDir):
		return "", linkedImageFolder(rootPath)
	case err != nil:
		return "", fmt.Errorf("could not open the image folder: %w", err)
	case root == nil:
		return "", fmt.Errorf("the image folder %s vanished; try again", rootPath)
	}
	defer root.Close()
	if err := root.Mkdir(id, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("could not create the image folder: %w", err)
	}
	if info, err := root.Lstat(id); err != nil {
		return "", fmt.Errorf("could not open the image folder: %w", err)
	} else if !info.IsDir() {
		return "", linkedImageFolder(dir)
	}
	name, err := writeImage(root, id, ext, data)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

func linkedImageFolder(path string) error {
	return fmt.Errorf("the image folder %s is not a real directory, and af cannot clean up through a link; remove the link or point it at a directory af owns", path)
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
	return saveLocalPastedImage(s.inst.Title, s.inst.ID, data)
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
