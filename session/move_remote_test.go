package session

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// sandboxWorkspaceRepo is the sandbox's workspace: branch feat with committed,
// uncommitted, untracked and ignored work.
func sandboxWorkspaceRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "feat")
	writeFile(t, dir, ".gitignore", ".env\nnode_modules/\n")
	writeFile(t, dir, "a.txt", "one\n")
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	writeFile(t, dir, "a.txt", "two\n")
	writeFile(t, dir, "new.txt", "untracked\n")
	writeFile(t, dir, ".env", "SECRET=1\n")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "node_modules", "x"), 0o755))
	writeFile(t, dir, "node_modules/x/y.js", "y")
	return dir
}

func writeEnvelope(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

// fakeMoveAgentServer is an agent-server's move surface over the real
// MoveSnapshotServer. features is what /v1/health advertises; bundle, when set,
// wraps the real bundle route; a nil worktree route set drops the snapshot route.
func fakeMoveAgentServer(t *testing.T, worktree string, features []string, bundle func(real http.HandlerFunc) http.HandlerFunc) *remoteAgentClient {
	t.Helper()
	var snaps MoveSnapshotServer
	dir := t.TempDir()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeEnvelope(w, agentHealthResp{OK: true, Features: features})
	})
	mux.HandleFunc("/v1/agent/workspace-facts", func(w http.ResponseWriter, r *http.Request) {
		var req WorkspaceFactsRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeEnvelope(w, MeasureWorkspaceFor(worktree, "", req))
	})
	if worktree == "" {
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		rc, err := newRemoteAgentClient(AgentServerEndpoint{URL: srv.URL, Token: "tok"}, "mover")
		require.NoError(t, err)
		return rc
	}
	mux.HandleFunc("/v1/agent/move-snapshot", func(w http.ResponseWriter, r *http.Request) {
		resp, err := snaps.Take(context.Background(), worktree, "feat", dir)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": err.Error()}})
			return
		}
		writeEnvelope(w, resp)
	})
	serve := http.HandlerFunc(snaps.ServeBundle)
	if bundle != nil {
		serve = bundle(serve)
	}
	mux.HandleFunc("/v1/agent/move-bundle", serve)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	rc, err := newRemoteAgentClient(AgentServerEndpoint{URL: srv.URL, Token: "tok"}, "mover")
	require.NoError(t, err)
	return rc
}

// #8656 PR 4: the sandbox's work comes back as a bundle that verifies, streamed
// to a local file, with the ignored list taken at the snapshot — a whole
// ignored directory as one line. The snapshot is move's own type, and its tree
// checks out locally exactly as the sandbox had it.
func TestRemoteMoveSnapshotRoundTrip(t *testing.T) {
	src := sandboxWorkspaceRepo(t)
	rc := fakeMoveAgentServer(t, src, []string{MoveSnapshotFeature}, nil)
	local := t.TempDir()
	gitIn(t, local, "init", "-q", "-b", "main")
	dir := t.TempDir()

	snap, ignored, err := rc.moveSnapshot(local, dir)
	require.NoError(t, err)
	require.Equal(t, []string{".env", "node_modules/"}, ignored)
	require.FileExists(t, snap.BundlePath)
	matches, _ := filepath.Glob(filepath.Join(dir, "*.part"))
	require.Empty(t, matches, "no partial file is left behind")

	gitIn(t, local, "fetch", "-q", snap.BundlePath, "refs/heads/feat:refs/heads/feat", snap.Ref+":"+snap.Ref)
	gitIn(t, local, "checkout", "-q", "feat")
	cmd := exec.Command("sh", "-c", snap.OverlayCommand())
	cmd.Dir = local
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	verify := exec.Command("sh", "-c", snap.VerifyCommand())
	verify.Dir = local
	tree, err := verify.Output()
	require.NoError(t, err)
	require.NoError(t, snap.CheckTree(string(tree)))

	facts, err := rc.moveFacts()
	require.NoError(t, err)
	require.Equal(t, []string{".env", "node_modules/"}, facts.Ignored)
	require.Equal(t, MeasureWorkspaceAt(src, ""), MeasureWorkspaceFor(src, "", WorkspaceFactsRequest{}),
		"a caller that does not ask for the ignored list gets exactly what it always got")
}

// An agent-server that predates the move snapshot is told apart from one that
// failed: the first is ErrMoveSnapshotUnsupported, before anything is asked of
// it; the second is an ordinary error.
func TestRemoteMoveSnapshotTellsAnOlderServerFromAFailure(t *testing.T) {
	src := sandboxWorkspaceRepo(t)
	old := fakeMoveAgentServer(t, src, nil, nil)
	_, _, err := old.moveSnapshot(t.TempDir(), t.TempDir())
	require.ErrorIs(t, err, ErrMoveSnapshotUnsupported)
	_, err = old.moveFacts()
	require.ErrorIs(t, err, ErrMoveSnapshotUnsupported)

	// Advertises the feature but has no route: version skew, still unsupported.
	skewed := fakeMoveAgentServer(t, "", []string{MoveSnapshotFeature}, nil)
	_, _, err = skewed.moveSnapshot(t.TempDir(), t.TempDir())
	require.ErrorIs(t, err, ErrMoveSnapshotUnsupported)

	failing := fakeMoveAgentServer(t, t.TempDir(), []string{MoveSnapshotFeature}, nil) // not a repository
	_, _, err = failing.moveSnapshot(t.TempDir(), t.TempDir())
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrMoveSnapshotUnsupported, "a failure is not an older server")
}

// The fetch must be complete, not merely within the cap: a stream that ends
// early or carries damage is refused and leaves no file; a bundle over the cap
// is refused before it is fetched, naming the size, the limit and the remedy.
func TestRemoteMoveSnapshotRefusesAnIncompleteOrOversizedBundle(t *testing.T) {
	src := sandboxWorkspaceRepo(t)
	local := t.TempDir()
	gitIn(t, local, "init", "-q")
	// Both read the real bundle, then send it wrong: cut short under its full
	// Content-Length, or the right length with damaged bytes.
	for name, mangle := range map[string]func(body []byte) ([]byte, string){
		"short": func(b []byte) ([]byte, string) { return b[:len(b)/2], fmt.Sprint(len(b)) },
		"damaged": func(b []byte) ([]byte, string) {
			c := append([]byte(nil), b...)
			for i := len(c) / 2; i < len(c); i++ {
				c[i] ^= 0xff
			}
			return c, fmt.Sprint(len(c))
		},
	} {
		t.Run(name, func(t *testing.T) {
			rc := fakeMoveAgentServer(t, src, []string{MoveSnapshotFeature}, func(real http.HandlerFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					rec := httptest.NewRecorder()
					real(rec, r)
					body, length := mangle(rec.Body.Bytes())
					w.Header().Set("Content-Length", length)
					_, _ = w.Write(body)
				}
			})
			dir := t.TempDir()
			_, _, err := rc.moveSnapshot(local, dir)
			require.Error(t, err)
			left, _ := os.ReadDir(dir)
			require.Empty(t, left, "an incomplete fetch leaves nothing behind")
		})
	}

	prev := MoveBundleMaxBytes
	MoveBundleMaxBytes = 10
	t.Cleanup(func() { MoveBundleMaxBytes = prev })
	rc := fakeMoveAgentServer(t, src, []string{MoveSnapshotFeature}, nil)
	_, _, err := rc.moveSnapshot(local, t.TempDir())
	require.ErrorContains(t, err, "over af's limit of 10")
	require.ErrorContains(t, err, "commit and push the large files")
}
