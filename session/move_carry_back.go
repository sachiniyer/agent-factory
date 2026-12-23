package session

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // git's blob id, the manifest's own
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/afhome"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// Carrying a session's conversation back from its sandbox (#8656 PR 6). The
// sandbox's agent-server locates and archives it exactly as a move to a sandbox
// does (PlanMoveCarry, MoveCarry.stage); this side fetches the archive like the
// snapshot bundle and installs it only into paths it builds itself from the
// row's own agent and conversation id. The rule the move holds: the sandbox is
// released only once the transcript is installed here, or saved in a named
// directory on this machine.

// MoveConversationFeature is the /v1/health token of an agent-server that can
// hand its session's conversation back: POST /v1/agent/move-conversation and
// GET /v1/agent/move-conversation-archive.
const MoveConversationFeature = "move-conversation"

// MoveConversationRequest asks for the conversation ID — the row's own — and,
// with MetadataOnly, only its transcript's size and blob id (the recheck).
type MoveConversationRequest struct {
	ID           string `json:"id"`
	MetadataOnly bool   `json:"metadata_only,omitempty"`
}

// MoveConversationResponse describes the located conversation and its archive.
type MoveConversationResponse struct {
	Agent          string `json:"agent"`
	ID             string `json:"id"`
	TranscriptSize int64  `json:"transcript_size"`
	TranscriptBlob string `json:"transcript_blob"`
	ArchiveID      string `json:"archive_id,omitempty"`
	ArchiveSize    int64  `json:"archive_size,omitempty"`
	ArchiveSHA256  string `json:"archive_sha256,omitempty"`
}

// TakeMoveConversation is the agent-server's half: it locates i's conversation —
// which must be id — and, unless metadataOnly, archives it under dir for one
// fetch from s.
func (i *Instance) TakeMoveConversation(s *MoveSnapshotServer, id, dir string, metadataOnly bool) (MoveConversationResponse, error) {
	mc, reason := i.PlanMoveCarry()
	if mc == nil {
		return MoveConversationResponse{}, errors.New(reason)
	}
	if mc.conv.ID != id {
		return MoveConversationResponse{}, fmt.Errorf("the sandbox's agent is on conversation %s, not the session's recorded %s", mc.conv.ID, id)
	}
	size, blob, err := blobOf(filepath.Join(mc.c.srcRoot.dir(), mc.c.transcript))
	if err != nil {
		return MoveConversationResponse{}, err
	}
	resp := MoveConversationResponse{Agent: mc.c.agent, ID: id, TranscriptSize: size, TranscriptBlob: blob}
	if metadataOnly {
		return resp, nil
	}
	tarPath, err := mc.stage(dir, func(rel string) string { return rel })
	if err != nil {
		return MoveConversationResponse{}, err
	}
	if resp.ArchiveSize, resp.ArchiveSHA256, err = fileSHA256(tarPath); err != nil {
		return MoveConversationResponse{}, err
	}
	resp.ArchiveID, err = s.keep(tarPath)
	return resp, err
}

func blobOf(p string) (int64, string, error) {
	f, err := os.Open(p)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, "", err
	}
	h := sha1.New() //nolint:gosec // git's blob id
	fmt.Fprintf(h, "blob %d\x00", st.Size())
	if _, err := io.Copy(h, f); err != nil {
		return 0, "", err
	}
	return st.Size(), hex.EncodeToString(h.Sum(nil)), nil
}

func fileSHA256(p string) (int64, string, error) {
	f, err := os.Open(p)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return n, hex.EncodeToString(h.Sum(nil)), err
}

// MoveBackConversationRefusal is why i's conversation cannot come back with a
// move to local, or nil: af carries only claude and codex conversations, and
// anything else would be lost with the sandbox.
func MoveBackConversationRefusal(i *Instance) error {
	if agent := i.CurrentAgentName(); !carrySupportedAgent(agent) {
		return fmt.Errorf("af cannot carry %s's conversation back, and it lives only in the sandbox", agent)
	}
	return nil
}

// moveConversation asks the sandbox for the conversation id (metadata only, or
// its archive fetched into dir), checking the reply against what was asked.
func (c *remoteAgentClient) moveConversation(id, dir string, metadataOnly bool) (MoveConversationResponse, string, error) {
	var resp MoveConversationResponse
	h, err := c.health()
	if err != nil {
		return resp, "", err
	}
	if !slicesContains(h.Features, MoveConversationFeature) {
		return resp, "", fmt.Errorf("the sandbox's agent-server cannot hand its conversation back; upgrade the sandbox's af and try again")
	}
	if err := c.callWithin("/v1/agent/move-conversation", MoveConversationRequest{ID: id, MetadataOnly: metadataOnly}, &resp, sshProvisionStepTimeout); err != nil {
		return resp, "", err
	}
	switch {
	case resp.ID != id || !carrySupportedAgent(resp.Agent):
		return resp, "", fmt.Errorf("the sandbox answered for another conversation; refusing it")
	case !isObjectID(resp.TranscriptBlob, 40) || resp.TranscriptSize < 0:
		return resp, "", fmt.Errorf("the sandbox's conversation reply is malformed; refusing it")
	case metadataOnly:
		return resp, "", nil
	case !isObjectID(resp.ArchiveID, 32) || !isObjectID(resp.ArchiveSHA256, 64) || resp.ArchiveSize <= 0:
		return resp, "", fmt.Errorf("the sandbox's conversation reply is malformed; refusing it")
	case resp.ArchiveSize > MoveBundleMaxBytes:
		return resp, "", fmt.Errorf("the sandbox's conversation is %d bytes, over af's limit of %d", resp.ArchiveSize, MoveBundleMaxBytes)
	}
	f, err := os.CreateTemp(dir, "af-move-carry-*.tar")
	if err != nil {
		return resp, "", err
	}
	archive := f.Name()
	f.Close()
	if err := c.fetchMoveFile("/v1/agent/move-conversation-archive", resp.ArchiveID, resp.ArchiveSize, resp.ArchiveSHA256, archive, func(string) error { return nil }); err != nil {
		_ = os.Remove(archive)
		return resp, "", err
	}
	return resp, archive, nil
}

func slicesContains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// RemoteMoveConversation measures (metadata only) or fetches into dir the
// sandbox session's conversation id.
func (i *Instance) RemoteMoveConversation(id, dir string, metadataOnly bool) (MoveConversationResponse, string, error) {
	rc, err := i.moveRemoteClient()
	if err != nil {
		return MoveConversationResponse{}, "", err
	}
	return rc.moveConversation(id, dir, metadataOnly)
}

// Bounds on an archive a sandbox sends: one transcript and its per-session
// files are far below these.
const (
	carryBackMaxEntries   = 2000
	carryBackMaxFileBytes = 1 << 30
)

var codexRolloutRE = regexp.MustCompile(`^sessions/[0-9]{4}/[0-9]{2}/[0-9]{2}/rollout-[^/]+$`)

// carryBackPath maps a name the sandbox put in its archive to the path it is
// installed at here, built from the row's own agent and id: for claude the
// transcript <id>.jsonl and files below <id>/ in the one project directory this
// worktree names; for codex one rollout file whose name ends in the id. Any
// other name is refused.
func carryBackPath(agent, id, project, name string) (string, error) {
	if name == "" || path.IsAbs(name) || path.Clean(name) != name || strings.HasPrefix(name, "../") || name == ".." {
		return "", fmt.Errorf("the archive names %q", name)
	}
	switch agent {
	case tmux.ProgramClaude:
		parts := strings.SplitN(name, "/", 3)
		if len(parts) == 3 && parts[0] == "projects" {
			if parts[2] == id+".jsonl" {
				return path.Join("projects", project, id+".jsonl"), nil
			}
			if rest, ok := strings.CutPrefix(parts[2], id+"/"); ok && rest != "" {
				return path.Join("projects", project, id, rest), nil
			}
		}
	case tmux.ProgramCodex:
		if codexRolloutRE.MatchString(name) && strings.HasSuffix(name, "-"+id+".jsonl") {
			return name, nil
		}
	}
	return "", fmt.Errorf("the archive names %q, which is not this session's conversation", name)
}

// InstallMoveCarryBack installs the archive's conversation into store (the
// session's local provider store) for conv, filing claude's under worktree. A
// transcript already here is replaced only when it is an exact byte prefix of
// the incoming one — the round trip's older copy; any other case, and any
// install that fails, saves the files in saveDir (0700, kept) instead. It
// returns the saved directory, or "" when installed; an error means neither.
func InstallMoveCarryBack(archive string, conv AgentConversationData, worktree string, store carryRoot, saveDir string) (string, error) {
	project := ""
	if conv.Agent == tmux.ProgramClaude {
		real, err := filepath.EvalSymlinks(worktree)
		if err != nil {
			return "", err
		}
		project = claudeProjectName(real)
	}
	stage, err := os.MkdirTemp(filepath.Dir(archive), "af-carry-back-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	transcript, err := extractCarryBack(archive, conv, project, stage)
	if err != nil {
		return "", err
	}
	if prefix, perr := isPrefixOf(filepath.Join(store.dir(), transcript), filepath.Join(stage, transcript)); perr == nil && prefix {
		if ierr := installCarryBack(stage, store, transcript, conv); ierr == nil {
			return "", nil
		}
	}
	if err := afhome.MkdirAll(filepath.Dir(saveDir), 0o700); err != nil {
		return "", err
	}
	if err := os.Rename(stage, saveDir); err != nil {
		return "", fmt.Errorf("saving the conversation in %s: %w", saveDir, err)
	}
	return saveDir, os.Chmod(saveDir, 0o700)
}

// installCarryBack copies the staged files into store with the account swap's
// copy — the per-session files first, the transcript last.
func installCarryBack(stage string, store carryRoot, transcript string, conv AgentConversationData) error {
	src := ambientCarryRoot(stage)
	if aux := strings.TrimSuffix(transcript, ".jsonl"); conv.Agent == tmux.ProgramClaude {
		if _, err := os.Stat(filepath.Join(stage, aux)); err == nil {
			if err := carryConversationTree(src, store, aux); err != nil {
				return err
			}
		}
	}
	_, err := carryConversationFileOutcome(src, store, transcript, true)
	return err
}

// isPrefixOf reports whether the file at local is absent or an exact byte
// prefix of the one at incoming.
func isPrefixOf(local, incoming string) (bool, error) {
	a, err := os.Open(local)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	defer a.Close()
	b, err := os.Open(incoming)
	if err != nil {
		return false, err
	}
	defer b.Close()
	bufA, bufB := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		n, rerr := io.ReadFull(a, bufA)
		if n > 0 {
			if m, _ := io.ReadFull(b, bufB[:n]); m != n || !bytes.Equal(bufA[:n], bufB[:n]) {
				return false, nil
			}
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			return true, nil
		} else if rerr != nil {
			return false, rerr
		}
	}
}

// extractCarryBack writes the archive's files into stage at the paths
// carryBackPath builds — regular files only, 0600, each name once, within the
// caps — and proves each against the manifest's blob id. It returns the
// transcript's path.
func extractCarryBack(archive string, conv AgentConversationData, project, stage string) (string, error) {
	f, err := os.Open(archive)
	if err != nil {
		return "", err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	got := map[string]string{} // archive name → blob
	where := map[string]string{}
	var manifest []byte
	var total int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("reading the conversation archive: %w", err)
		}
		if h.Typeflag != tar.TypeReg {
			return "", fmt.Errorf("the archive holds %q, which is not a regular file", h.Name)
		}
		if h.Size < 0 || h.Size > carryBackMaxFileBytes || len(got) >= carryBackMaxEntries {
			return "", fmt.Errorf("the archive exceeds af's bounds at %q", h.Name)
		}
		if total += h.Size; total > MoveBundleMaxBytes {
			return "", fmt.Errorf("the archive exceeds af's bounds")
		}
		if h.Name == "manifest" && manifest == nil {
			if manifest, err = io.ReadAll(io.LimitReader(tr, 1<<20)); err != nil {
				return "", err
			}
			continue
		}
		name, ok := strings.CutPrefix(h.Name, "files/")
		if !ok || got[name] != "" || manifest != nil {
			return "", fmt.Errorf("the archive holds %q out of place", h.Name)
		}
		dst, err := carryBackPath(conv.Agent, conv.ID, project, name)
		if err != nil {
			return "", err
		}
		if got[name], err = writeStaged(filepath.Join(stage, filepath.FromSlash(dst)), tr, h.Size); err != nil {
			return "", err
		}
		where[name] = dst
	}
	lines := strings.Split(strings.TrimSuffix(string(manifest), "\n"), "\n")
	if len(manifest) == 0 || len(lines) != len(got) {
		return "", fmt.Errorf("the archive's manifest does not match its files")
	}
	transcript := ""
	for _, l := range lines {
		blob, name, ok := strings.Cut(l, " ")
		if !ok || got[name] != blob {
			return "", fmt.Errorf("a carried file differs from the manifest; nothing was installed")
		}
		transcript = where[name] // the manifest lists the transcript last
	}
	if !strings.HasSuffix(transcript, conv.ID+".jsonl") {
		return "", fmt.Errorf("the archive's transcript is not this session's conversation")
	}
	return transcript, nil
}

func writeStaged(p string, r io.Reader, size int64) (string, error) {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	out, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	h := sha1.New() //nolint:gosec // git's blob id
	fmt.Fprintf(h, "blob %d\x00", size)
	_, err = io.Copy(io.MultiWriter(out, h), io.LimitReader(r, size))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return hex.EncodeToString(h.Sum(nil)), err
}

// MoveBackStore is the local provider store i's conversation is installed in:
// its account's home when scoped, the ambient one otherwise.
func (i *Instance) MoveBackStore() (carryRoot, error) {
	home, err := config.GetConfigDir()
	if err != nil {
		return carryRoot{}, err
	}
	i.mu.RLock()
	agent, account, program := i.currentAgentNameLocked(), i.Account, i.Program
	i.mu.RUnlock()
	root, reason := carrySourceHome(home, agent, account, program, i.GetWorktreePath())
	if reason != "" {
		return carryRoot{}, errors.New(reason)
	}
	return root, nil
}

var _ = context.Background
