package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/move"
)

// MoveSnapshotFeature is the /v1/health token of an agent-server that serves the
// sandbox side of a move back to local (#8656): POST /v1/agent/move-snapshot,
// GET /v1/agent/move-bundle, and include_ignored on /v1/agent/workspace-facts.
// Its absence tells an older agent-server apart from one that failed.
const MoveSnapshotFeature = "move-snapshot"

// ErrMoveSnapshotUnsupported reports an agent-server that predates the move
// snapshot. Nothing was asked of it.
var ErrMoveSnapshotUnsupported = errors.New("the sandbox's agent-server cannot snapshot its workspace for a move; upgrade the sandbox's af and try again")

// MoveBundleMaxBytes caps a move bundle: 2 GiB is more history and uncommitted
// work than any session's source, so a larger bundle carries build output or
// binaries that are better pushed than streamed over ssh.
var MoveBundleMaxBytes int64 = 2 << 30

// moveBundleFetchTimeout bounds the transfer: at least the seed bundle's
// budget (sshProvisionStepTimeout), and enough for size bytes at 2 MB/s, the
// slowest link af allows.
func moveBundleFetchTimeout(size int64) time.Duration {
	return max(sshProvisionStepTimeout, time.Duration(size/(2<<20)+1)*time.Second)
}

// moveSnapshotKey names the snapshot ref in the sandbox's repository, which
// holds one session; the client expects exactly move.SnapshotRef(moveSnapshotKey).
const moveSnapshotKey = "sandbox"

// WorkspaceFactsRequest is /v1/agent/workspace-facts' request; a caller that
// sets nothing gets exactly the answer it always got.
type WorkspaceFactsRequest struct {
	IncludeIgnored bool `json:"include_ignored,omitempty"`
}

// MeasureWorkspaceFor is MeasureWorkspaceAt plus what req asks for. A list that
// could not be taken is named in Unverified ("ignored"), never reported empty.
func MeasureWorkspaceFor(checkout, clone string, req WorkspaceFactsRequest) WorkspaceFacts {
	facts := MeasureWorkspaceAt(checkout, clone)
	if req.IncludeIgnored {
		ignored, err := move.IgnoredPaths(context.Background(), checkout)
		if err != nil {
			facts.Unverified = append(facts.Unverified, "ignored")
		}
		facts.Ignored = ignored
	}
	return facts
}

// MoveSnapshotResponse is /v1/agent/move-snapshot's answer, with the ignored
// list taken again now that the agent has stopped.
type MoveSnapshotResponse struct {
	Branch     string `json:"branch"`
	Head       string `json:"head"`
	Tree       string `json:"tree"`
	Commit     string `json:"commit"`
	Dirty      bool   `json:"dirty"`
	Ref        string `json:"ref"`
	BundleID   string `json:"bundle_id"`
	BundleSize int64  `json:"bundle_size"`
	// BundleSHA256 is the bundle's digest: `git bundle verify` checks a
	// bundle's header and prerequisites, not its pack bytes, so a damaged
	// transfer is caught by this instead.
	BundleSHA256 string   `json:"bundle_sha256"`
	Ignored      []string `json:"ignored,omitempty"`
}

// MoveSnapshotServer is an agent-server's one move bundle: a new snapshot
// replaces it, and it goes with the sandbox. Zero value is usable.
type MoveSnapshotServer struct {
	mu   sync.Mutex
	id   string
	path string
}

// Take snapshots worktree on branch into dir and keeps the bundle for one fetch.
func (s *MoveSnapshotServer) Take(ctx context.Context, worktree, branch, dir string) (resp MoveSnapshotResponse, err error) {
	snap, err := move.TakeSnapshot(ctx, worktree, branch, moveSnapshotKey, dir)
	if err != nil {
		return resp, err
	}
	defer func() {
		if err != nil {
			snap.Cleanup()
		}
	}()
	f, err := os.Open(snap.BundlePath)
	if err != nil {
		return resp, err
	}
	h := sha256.New()
	size, err := io.Copy(h, f)
	f.Close()
	if err != nil {
		return resp, err
	}
	ignored, err := move.IgnoredPaths(ctx, worktree)
	if err != nil {
		return resp, fmt.Errorf("listing the ignored files: %w", err)
	}
	var raw [16]byte
	if _, err = rand.Read(raw[:]); err != nil {
		return resp, err
	}
	id := hex.EncodeToString(raw[:])
	s.mu.Lock()
	if s.path != "" {
		_ = os.Remove(s.path)
	}
	s.id, s.path = id, snap.BundlePath
	s.mu.Unlock()
	return MoveSnapshotResponse{Branch: snap.Branch, Head: snap.Head, Tree: snap.Tree, Commit: snap.Commit, Dirty: snap.Dirty,
		Ref: snap.Ref, BundleID: id, BundleSize: size, BundleSHA256: hex.EncodeToString(h.Sum(nil)), Ignored: ignored}, nil
}

// ServeBundle streams the bundle named by ?id=, never holding it in memory.
func (s *MoveSnapshotServer) ServeBundle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	id, path := s.id, s.path
	s.mu.Unlock()
	f, err := os.Open(path)
	if id == "" || r.URL.Query().Get("id") != id || err != nil {
		http.Error(w, "no such move bundle; take a new snapshot", http.StatusNotFound)
		return
	}
	defer f.Close()
	http.ServeContent(w, r, "", time.Time{}, f)
}

// moveSnapshotSupported asks the agent-server's /v1/health for the feature.
func (c *remoteAgentClient) moveSnapshotSupported() error {
	h, err := c.health()
	if err != nil {
		return err
	}
	if !slices.Contains(h.Features, MoveSnapshotFeature) {
		return ErrMoveSnapshotUnsupported
	}
	return nil
}

// moveFacts is the workspace's facts with its ignored list.
func (c *remoteAgentClient) moveFacts() (WorkspaceFacts, error) {
	if err := c.moveSnapshotSupported(); err != nil {
		return WorkspaceFacts{}, err
	}
	var facts WorkspaceFacts
	err := c.call("/v1/agent/workspace-facts", WorkspaceFactsRequest{IncludeIgnored: true}, &facts)
	return facts, err
}

// moveSnapshot takes the sandbox's snapshot of branch and fetches its bundle
// into dir. Nothing the sandbox replied reaches a local path or a git argument
// unchecked: the local file is named here, and the reply must describe exactly
// the snapshot asked for (checkMoveSnapshotReply).
func (c *remoteAgentClient) moveSnapshot(repo, branch, dir string) (*move.Snapshot, []string, error) {
	if err := c.moveSnapshotSupported(); err != nil {
		return nil, nil, err
	}
	var resp MoveSnapshotResponse
	if err := c.callWithin("/v1/agent/move-snapshot", struct{}{}, &resp, sshProvisionStepTimeout); err != nil {
		return nil, nil, err
	}
	if err := checkMoveSnapshotReply(resp, branch); err != nil {
		return nil, nil, err
	}
	f, err := os.CreateTemp(dir, "af-move-*.bundle")
	if err != nil {
		return nil, nil, err
	}
	final := f.Name()
	f.Close()
	if err := c.fetchMoveBundle(repo, resp.BundleID, resp.BundleSize, resp.BundleSHA256, final); err != nil {
		_ = os.Remove(final)
		return nil, nil, err
	}
	return &move.Snapshot{Branch: resp.Branch, Head: resp.Head, Tree: resp.Tree, Commit: resp.Commit,
		Dirty: resp.Dirty, Ref: resp.Ref, BundlePath: final}, resp.Ignored, nil
}

// checkMoveSnapshotReply refuses a reply that does not describe the snapshot
// asked for: the row's own branch, the ref TakeSnapshot writes, full hex object
// ids, bundle id and digest, and a size within the cap.
func checkMoveSnapshotReply(r MoveSnapshotResponse, branch string) error {
	bad := func(what string) error {
		return fmt.Errorf("the sandbox's snapshot reply has %s; refusing it", what)
	}
	switch {
	case r.Branch != branch:
		return bad(fmt.Sprintf("branch %q, not the session's %q", r.Branch, branch))
	case r.Ref != move.SnapshotRef(moveSnapshotKey):
		return bad(fmt.Sprintf("ref %q", r.Ref))
	case !isObjectID(r.Head, 40, 64) || !isObjectID(r.Tree, 40, 64) || !isObjectID(r.Commit, 40, 64):
		return bad("an object id that is not a full hex id")
	case !isObjectID(r.BundleID, 32):
		return bad("a bundle id that is not the server's own")
	case !isObjectID(r.BundleSHA256, 64):
		return bad("a digest that is not a SHA-256")
	case r.BundleSize <= 0:
		return bad(fmt.Sprintf("bundle size %d", r.BundleSize))
	case r.BundleSize > MoveBundleMaxBytes:
		return fmt.Errorf("the sandbox's move bundle is %d bytes, over af's limit of %d; commit and push the large files (or copy them by hand) and move again", r.BundleSize, MoveBundleMaxBytes)
	}
	return nil
}

// isObjectID reports whether s is lowercase hex of one of the lengths: a full
// SHA-1 or SHA-256 object id (40, 64), a digest (64), a bundle id (32).
func isObjectID(s string, lengths ...int) bool {
	if !slices.Contains(lengths, len(s)) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// fetchMoveBundle streams the bundle to a temporary name and renames it to dst
// only once it is complete: exactly size bytes, the digest the sandbox
// reported, and a bundle git verifies.
func (c *remoteAgentClient) fetchMoveBundle(repo, id string, size int64, digest, dst string) error {
	ctx, cancel := context.WithTimeout(context.Background(), moveBundleFetchTimeout(size))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.httpBase+"/v1/agent/move-bundle?id="+url.QueryEscape(id), nil)
	if err != nil {
		return err
	}
	req.Header.Set(agentproto.AuthHeader, agentproto.BearerScheme+c.token)
	req.Header.Set(agentproto.ClientVersionHeader, remoteAgentClientVersion())
	httpResp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetching the move bundle: %w", c.scrubEndpointURL(err))
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(httpResp.Body, 512))
		return fmt.Errorf("fetching the move bundle: %s: %s", httpResp.Status, strings.TrimSpace(string(msg)))
	}
	part := dst + ".part"
	out, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(httpResp.Body, size+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && n != size {
		err = fmt.Errorf("the stream carried %d bytes, not the %d the sandbox reported", n, size)
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != digest {
		err = fmt.Errorf("the bundle arrived damaged: its digest is not the one the sandbox reported")
	}
	if err == nil {
		if _, verr := move.Git(repo, "bundle", "verify", "-q", part); verr != nil {
			err = fmt.Errorf("the bundle does not verify: %w", verr)
		}
	}
	if err != nil {
		_ = os.Remove(part)
		return fmt.Errorf("fetching the move bundle: %w", err)
	}
	return os.Rename(part, dst)
}

// RemoteMoveFacts measures this sandbox session's workspace with its ignored
// list, for a move back to local's admission. ErrMoveSnapshotUnsupported means
// the agent-server predates the move snapshot.
func (i *Instance) RemoteMoveFacts() (WorkspaceFacts, error) {
	rc, err := i.moveRemoteClient()
	if err != nil {
		return WorkspaceFacts{}, err
	}
	return rc.moveFacts()
}

// RemoteMoveSnapshot snapshots this sandbox session's workspace — its agent
// stopped — and fetches the bundle into dir, verified against repo. It returns
// the snapshot (the type move.Run consumes) and the ignored list taken now.
func (i *Instance) RemoteMoveSnapshot(dir string) (*move.Snapshot, []string, error) {
	rc, err := i.moveRemoteClient()
	if err != nil {
		return nil, nil, err
	}
	return rc.moveSnapshot(i.Path, i.GetBranch(), dir)
}

func (i *Instance) moveRemoteClient() (*remoteAgentClient, error) {
	srv, ok := i.AgentServer().(*remoteAgentServer)
	if !ok || srv.rc == nil {
		return nil, fmt.Errorf("session %q has no reachable agent-server to snapshot", i.Title)
	}
	return srv.rc, nil
}
