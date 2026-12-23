package session

import (
	"archive/tar"
	"crypto/sha1" //nolint:gosec // git's blob id
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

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
	if id == "" {
		// No conversation recorded for the row: answer only a confirmed none.
		return MoveConversationResponse{Agent: i.CurrentAgentName()}, i.noConversationHere()
	}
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

// noConversationHere is nil only when the sandbox's store provably holds no
// conversation for this workspace. af sometimes fails to record a session's
// conversation id; a move back that started fresh would then delete the only
// copy with the sandbox. Any conversation found, or a store af cannot read
// through, is an error: "can't tell" counts as "there is one".
func (i *Instance) noConversationHere() error {
	home, err := config.GetConfigDir()
	if err != nil {
		return err
	}
	i.mu.RLock()
	agent, account, program := i.currentAgentNameLocked(), i.Account, i.Program
	i.mu.RUnlock()
	work := i.GetWorktreePath()
	root, reason := carrySourceHome(home, agent, account, program, work)
	if reason != "" {
		return fmt.Errorf("af cannot tell whether the sandbox holds a conversation for this session: %s", reason)
	}
	var found []string
	switch agent {
	case tmux.ProgramClaude:
		launch, err := tmux.CommandEnvironmentFromCommand(program, work)
		if err != nil || !launch.WorkingDirKnown() {
			return fmt.Errorf("af cannot tell whether the sandbox holds a conversation for this session: %s", carryNoClaudeDirReason)
		}
		projects, complete := claudeProjectSpellings(launch.WorkingDir)
		if !complete {
			return fmt.Errorf("af cannot tell whether the sandbox holds a conversation for this session: %s", carrySpellingsUnresolvedReason)
		}
		for _, project := range projects {
			entries, err := os.ReadDir(filepath.Join(root.dir(), project)) // "projects/<name>"
			if errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return fmt.Errorf("af cannot tell whether the sandbox holds a conversation for this session: %w", err)
			}
			for _, e := range entries {
				if id, ok := strings.CutSuffix(e.Name(), ".jsonl"); ok {
					found = append(found, id)
				}
			}
		}
	case tmux.ProgramCodex:
		files, err := codexRolloutFiles(root.dir())
		if err != nil {
			return fmt.Errorf("af cannot tell whether the sandbox holds a conversation for this session: %w", err)
		}
		paths := make([]string, 0, len(files))
		for p := range files {
			paths = append(paths, p)
		}
		matches, uncorrelated, _, _ := classifyCodexRolloutFiles(paths, work)
		if uncorrelated > 0 {
			return fmt.Errorf("af cannot tell whether the sandbox holds a conversation for this session: %d of its codex rollouts could not be matched to a workspace", uncorrelated)
		}
		for _, m := range matches {
			found = append(found, codexConversationIDFromPath(m))
		}
	default:
		return fmt.Errorf(moveCarryUnsupportedFormat, agent)
	}
	if len(found) == 0 {
		return nil
	}
	return fmt.Errorf("the sandbox holds %s's conversation %s for this workspace, but af did not record it as this session's, so it cannot carry it back and it would be lost with the sandbox; keep the session where it is, or copy the conversation out of the sandbox and remove it there, then move again", agent, MoveSafeList(found))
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
	if !slices.Contains(h.Features, MoveConversationFeature) {
		return resp, "", fmt.Errorf("the sandbox's agent-server cannot hand its conversation back; upgrade the sandbox's af and try again")
	}
	if err := c.callWithin("/v1/agent/move-conversation", MoveConversationRequest{ID: id, MetadataOnly: metadataOnly}, &resp, sshProvisionStepTimeout); err != nil {
		return resp, "", err
	}
	if id == "" {
		// The survey's only good answer is an empty one: no conversation here.
		if resp.ID != "" || resp.TranscriptBlob != "" || resp.TranscriptSize != 0 || resp.ArchiveID != "" {
			return resp, "", fmt.Errorf("the sandbox's conversation reply is malformed; refusing it")
		}
		return resp, "", nil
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
	if err := c.fetchMoveFile(moveConversationArchiveRoute, resp.ArchiveID, resp.ArchiveSize, resp.ArchiveSHA256, archive, func(string) error { return nil }); err != nil {
		_ = os.Remove(archive)
		return resp, "", err
	}
	return resp, archive, nil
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
// other name is refused, and so is a claude per-session file named like a
// transcript at the top of <id>/. transcript reports the conversation itself.
func carryBackPath(agent, id, project, name string) (dst string, transcript bool, err error) {
	if name == "" || path.IsAbs(name) || path.Clean(name) != name || strings.HasPrefix(name, "../") || name == ".." {
		return "", false, fmt.Errorf("the archive names %q", name)
	}
	switch agent {
	case tmux.ProgramClaude:
		parts := strings.SplitN(name, "/", 3)
		if len(parts) == 3 && parts[0] == "projects" {
			if parts[2] == id+".jsonl" {
				return path.Join("projects", project, id+".jsonl"), true, nil
			}
			if rest, ok := strings.CutPrefix(parts[2], id+"/"); ok && rest != "" && (strings.Contains(rest, "/") || !strings.HasSuffix(rest, ".jsonl")) {
				return path.Join("projects", project, id, rest), false, nil
			}
		}
	case tmux.ProgramCodex:
		if codexRolloutRE.MatchString(name) && strings.HasSuffix(name, "-"+id+".jsonl") {
			return name, true, nil
		}
	}
	return "", false, fmt.Errorf("the archive names %q, which is not this session's conversation", name)
}

// InstallMoveCarryBack installs the archive's conversation into store (the
// session's local provider store) for conv, filing claude's under worktree,
// with the account swap's copy: a local transcript is replaced only when it is
// shorter and a prefix of the incoming one — the round trip's older copy.
// Otherwise — a longer or different local copy, a codex rollout for the id at
// another path, or an install that fails — the files are saved instead, in a
// directory of their own below saveDir (0700, kept; each move back gets its
// own), and why says which. It returns the saved directory, or "" when
// installed; an error means neither.
func InstallMoveCarryBack(archive string, conv AgentConversationData, worktree string, store carryRoot, saveDir string) (saved, why string, err error) {
	project := ""
	if conv.Agent == tmux.ProgramClaude {
		real, err := filepath.EvalSymlinks(worktree)
		if err != nil {
			return "", "", err
		}
		project = claudeProjectName(real)
	}
	stage, err := os.MkdirTemp(filepath.Dir(archive), "af-carry-back-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(stage)
	transcript, err := extractCarryBack(archive, conv, project, stage)
	if err != nil {
		return "", "", err
	}
	if why = carryBackConflict(store, transcript, conv); why == "" {
		if why = installCarryBack(stage, store, transcript, conv); why == "" {
			return "", "", nil
		}
	}
	if err := afhome.MkdirAll(saveDir, 0o700); err != nil {
		return "", "", err
	}
	// A directory of its own: an earlier move back's save stays as it is.
	dst, err := os.MkdirTemp(saveDir, time.Now().UTC().Format("20060102T150405Z")+"-")
	if err != nil {
		return "", "", err
	}
	// os.Rename will not replace a directory: free the unique name, then take it.
	if err := os.Remove(dst); err != nil {
		return "", "", err
	}
	if err := os.Rename(stage, dst); err != nil {
		return "", "", fmt.Errorf("saving the conversation in %s: %w", dst, err)
	}
	return dst, why, os.Chmod(dst, 0o700)
}

// carryBackConflict is why a codex rollout cannot be installed at transcript:
// the local store holds this id's rollout elsewhere (another date), and a
// second one would leave codex resume to choose. "" when there is none.
func carryBackConflict(store carryRoot, transcript string, conv AgentConversationData) string {
	if conv.Agent != tmux.ProgramCodex {
		return ""
	}
	files, err := codexRolloutFiles(store.dir())
	if err != nil {
		return fmt.Sprintf("af could not list the local codex store (%v)", err)
	}
	want := filepath.Join(store.dir(), filepath.FromSlash(transcript))
	for f := range files {
		if strings.EqualFold(codexConversationIDFromPath(f), conv.ID) && f != want {
			return fmt.Sprintf("the local codex store already holds this conversation at %s, so af did not add a second copy", f)
		}
	}
	return ""
}

// installCarryBack copies the staged files into store with the account swap's
// copy — the per-session files first, the transcript last — and returns why
// the conversation was not installed, or "".
func installCarryBack(stage string, store carryRoot, transcript string, conv AgentConversationData) string {
	const partial = "; per-session files copied before the failure stay in the local store, beside the local copy"
	// The transcript is judged first, reading only, so a local copy that differs
	// or is longer leaves nothing behind — not even claude's per-session files.
	if why := judgeCarryBack(stage, store, transcript); why != "" {
		return why
	}
	src := ambientCarryRoot(stage)
	if aux := strings.TrimSuffix(transcript, ".jsonl"); conv.Agent == tmux.ProgramClaude {
		if _, err := os.Stat(filepath.Join(stage, aux)); err == nil {
			if err := carryConversationTree(src, store, aux); err != nil {
				return fmt.Sprintf("installing the conversation here failed (%v)%s", err, partial)
			}
		}
	}
	outcome, err := carryConversationFileOutcome(src, store, transcript, true)
	if err != nil {
		return fmt.Sprintf("installing the conversation here failed (%v)%s", err, partial)
	}
	discardCarryDisplacement(store, transcript, outcome)
	return ""
}

// judgeCarryBack is the account swap's verdict on the transcript, reading
// only: "" when the incoming copy may be installed (no local copy, a shorter
// prefix of it, or an equal one), otherwise why not.
func judgeCarryBack(stage string, store carryRoot, transcript string) string {
	src, err := os.Open(filepath.Join(stage, transcript))
	if err != nil {
		return fmt.Sprintf("installing the conversation here failed (%v)", err)
	}
	defer src.Close()
	srcInfo, err := src.Stat()
	if err != nil {
		return fmt.Sprintf("installing the conversation here failed (%v)", err)
	}
	dir, name, err := openCarryOutcomeDir(store, transcript)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	} else if err != nil {
		return fmt.Sprintf("af could not read the local copy of the conversation (%v)", err)
	}
	defer dir.Close()
	dst, dstInfo, err := openCarryFileAt(carryPace{}, dir, name)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	} else if err != nil {
		return fmt.Sprintf("af could not read the local copy of the conversation (%v)", err)
	}
	defer dst.Close()
	verdict, err := judgeCarryFile(carryPace{}, src, srcInfo, dst, dstInfo, carryNewTranscript)
	var ce *carryError
	switch {
	case errors.As(err, &ce) && ce.reason == carryTargetDivergesReason:
		return "the local copy of the conversation differs from the sandbox's, so af did not replace it"
	case err != nil:
		return fmt.Sprintf("af could not compare the local copy of the conversation with the sandbox's (%v)", err)
	case verdict == carryKeepVerified && dstInfo.Size() > srcInfo.Size():
		// A newer copy here must not be resumed in place of the sandbox's.
		return "the local copy of the conversation is longer than the sandbox's, so af did not replace it"
	}
	return ""
}

// extractCarryBack writes the archive's files into stage at the paths
// carryBackPath builds — regular files only, 0600, each name once, within the
// caps — and returns the transcript's path. The transcript is the one entry at
// the path this side expects, exactly once; the archive's manifest, as
// untrusted as its files, is not read.
func extractCarryBack(archive string, conv AgentConversationData, project, stage string) (string, error) {
	f, err := os.Open(archive)
	if err != nil {
		return "", err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	seen := map[string]bool{}
	transcript := ""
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
		if h.Size < 0 || h.Size > carryBackMaxFileBytes || len(seen) >= carryBackMaxEntries {
			return "", fmt.Errorf("the archive exceeds af's bounds at %q", h.Name)
		}
		if total += h.Size; total > MoveBundleMaxBytes {
			return "", fmt.Errorf("the archive exceeds af's bounds")
		}
		if h.Name == "manifest" {
			continue
		}
		name, ok := strings.CutPrefix(h.Name, "files/")
		if !ok || seen[name] || !filepath.IsLocal(name) {
			return "", fmt.Errorf("the archive holds %q out of place", h.Name)
		}
		seen[name] = true
		dst, isTranscript, err := carryBackPath(conv.Agent, conv.ID, project, name)
		if err != nil {
			return "", err
		}
		if isTranscript {
			if transcript != "" {
				return "", fmt.Errorf("the archive holds more than one transcript for this conversation")
			}
			transcript = dst
		}
		if err := writeStaged(filepath.Join(stage, filepath.FromSlash(dst)), tr, h.Size); err != nil {
			return "", err
		}
	}
	if transcript == "" {
		return "", fmt.Errorf("the archive holds no transcript for this session's conversation")
	}
	return transcript, nil
}

func writeStaged(p string, r io.Reader, size int64) error {
	if err := config.MkdirAllUnderAFHome(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, io.LimitReader(r, size))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// MoveBackStore is the local provider store i's conversation is installed in:
// its account's home when scoped, the ambient one otherwise.
func (i *Instance) MoveBackStore(workDir string) (carryRoot, error) {
	home, err := config.GetConfigDir()
	if err != nil {
		return carryRoot{}, err
	}
	i.mu.RLock()
	agent, account, program := i.currentAgentNameLocked(), i.Account, i.Program
	i.mu.RUnlock()
	root, reason := carrySourceHome(home, agent, account, program, workDir)
	if reason != "" {
		return carryRoot{}, errors.New(reason)
	}
	return root, nil
}
