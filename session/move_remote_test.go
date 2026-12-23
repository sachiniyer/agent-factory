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
	"strings"
	"testing"
	"time"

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

// hostileReply, when set, rewrites the snapshot reply the fake server sends.
var hostileReply func(*MoveSnapshotResponse)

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
		var req MoveSnapshotRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		resp, err := snaps.Take(context.Background(), worktree, "", "feat", dir, req.MetadataOnly)
		if err == nil && hostileReply != nil {
			hostileReply(&resp)
		}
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

	snap, facts, err := rc.moveSnapshot(local, "feat", dir)
	require.NoError(t, err)
	require.Equal(t, []string{".env", "node_modules/"}, facts.Ignored, "the facts come back with the snapshot, measured after the stop")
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

	admitted, err := rc.moveFacts()
	require.NoError(t, err)
	require.Equal(t, []string{".env", "node_modules/"}, admitted.Ignored)
	require.Equal(t, MeasureWorkspaceAt(src, ""), MeasureWorkspaceFor(src, "", WorkspaceFactsRequest{}),
		"a caller that does not ask for the ignored list gets exactly what it always got")
}

// An agent-server that predates the move snapshot is told apart from one that
// failed: the first is ErrMoveSnapshotUnsupported, before anything is asked of
// it; the second is an ordinary error.
func TestRemoteMoveSnapshotTellsAnOlderServerFromAFailure(t *testing.T) {
	src := sandboxWorkspaceRepo(t)
	old := fakeMoveAgentServer(t, src, nil, nil)
	_, _, err := old.moveSnapshot(t.TempDir(), "feat", t.TempDir())
	require.ErrorIs(t, err, ErrMoveSnapshotUnsupported)
	_, err = old.moveFacts()
	require.ErrorIs(t, err, ErrMoveSnapshotUnsupported)

	failing := fakeMoveAgentServer(t, t.TempDir(), []string{MoveSnapshotFeature}, nil) // not a repository
	_, _, err = failing.moveSnapshot(t.TempDir(), "feat", t.TempDir())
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
			_, _, err := rc.moveSnapshot(local, "feat", dir)
			require.Error(t, err)
			left, _ := os.ReadDir(dir)
			require.Empty(t, left, "an incomplete fetch leaves nothing behind")
		})
	}

	prev := MoveBundleMaxBytes
	MoveBundleMaxBytes = 10
	t.Cleanup(func() { MoveBundleMaxBytes = prev })
	rc := fakeMoveAgentServer(t, src, []string{MoveSnapshotFeature}, nil)
	_, _, err := rc.moveSnapshot(local, "feat", t.TempDir())
	require.ErrorContains(t, err, "over af's limit of 10")
	require.ErrorContains(t, err, "commit and push the large files")
}

// #8656 (review of ea6e92a6): nothing the sandbox replies reaches a local path or
// a git argument unchecked. A reply that does not describe the snapshot asked
// for is refused before anything is fetched or written.
func TestRemoteMoveSnapshotRefusesAHostileReply(t *testing.T) {
	src := sandboxWorkspaceRepo(t)
	local := t.TempDir()
	gitIn(t, local, "init", "-q")
	for name, mutate := range map[string]func(*MoveSnapshotResponse){
		"id escapes the directory": func(r *MoveSnapshotResponse) { r.BundleID = "../../escaped" },
		"another branch":           func(r *MoveSnapshotResponse) { r.Branch = "main" },
		"an option as branch":      func(r *MoveSnapshotResponse) { r.Branch = "--upload-pack=x" },
		"another ref":              func(r *MoveSnapshotResponse) { r.Ref = "refs/heads/main" },
		"short head":               func(r *MoveSnapshotResponse) { r.Head = r.Head[:7] },
		"tree not hex":             func(r *MoveSnapshotResponse) { r.Tree = "--output=/tmp/x" + r.Tree[15:] },
		"commit as option":         func(r *MoveSnapshotResponse) { r.Commit = "-" + r.Commit[1:] },
		"digest not sha256":        func(r *MoveSnapshotResponse) { r.BundleSHA256 = "abc" },
		"no size":                  func(r *MoveSnapshotResponse) { r.BundleSize = 0 },
		"negative size":            func(r *MoveSnapshotResponse) { r.BundleSize = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			hostileReply = mutate
			t.Cleanup(func() { hostileReply = nil })
			fetched := false
			rc := fakeMoveAgentServer(t, src, []string{MoveSnapshotFeature}, func(real http.HandlerFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) { fetched = true; real(w, r) }
			})
			parent := t.TempDir()
			dir := filepath.Join(parent, "moves")
			require.NoError(t, os.Mkdir(dir, 0o700))
			_, _, err := rc.moveSnapshot(local, "feat", dir)
			require.ErrorContains(t, err, "refusing it")
			require.False(t, fetched, "nothing is fetched for a reply that is refused")
			for _, d := range []string{dir, parent} {
				left, _ := os.ReadDir(d)
				names := []string{}
				for _, e := range left {
					names = append(names, e.Name())
				}
				if d == parent {
					require.Equal(t, []string{"moves"}, names, "nothing is written outside dir")
				} else {
					require.Empty(t, names, "nothing is written")
				}
			}
		})
	}
}

// #8656: the bundle's transfer budget grows with its size — the seed bundle's
// five minutes at least, and 2 MB/s as the slowest link allowed — so a large
// bundle over a slow link is not cut off by a fixed timeout.
func TestMoveBundleFetchTimeoutScalesWithSize(t *testing.T) {
	require.Equal(t, sshProvisionStepTimeout, moveBundleFetchTimeout(1<<20))
	require.Equal(t, 1025*time.Second, moveBundleFetchTimeout(2<<30), "2 GiB at 2 MB/s")
}

// #8656 PR 5's recheck before anything is reaped: metadata_only describes the
// sandbox again — the same branch, head and tree while nothing changed, its
// facts measured again — writes no bundle, and keeps the first bundle
// fetchable. A metadata-only answer that carries a bundle is refused.
func TestRemoteMoveRecheckIsMetadataOnly(t *testing.T) {
	src := sandboxWorkspaceRepo(t)
	rc := fakeMoveAgentServer(t, src, []string{MoveSnapshotFeature}, nil)
	local := t.TempDir()
	gitIn(t, local, "init", "-q")

	first, err := rc.moveSnapshotCall("feat", false)
	require.NoError(t, err)
	again, err := rc.moveSnapshotCall("feat", true)
	require.NoError(t, err)
	require.Equal(t, first.Head, again.Head)
	require.Equal(t, first.Tree, again.Tree)
	require.Empty(t, again.BundleID, "no bundle is written for a recheck")
	require.Equal(t, []string{".env", "node_modules/"}, again.Facts.Ignored)
	require.NoError(t, rc.fetchMoveFile("/v1/agent/move-bundle", first.BundleID, first.BundleSize, first.BundleSHA256, filepath.Join(t.TempDir(), "b"), func(string) error { return nil }),
		"the first bundle is still there to fetch")

	writeFile(t, src, "late.txt", "written after the snapshot\n")
	changed, err := rc.moveSnapshotCall("feat", true)
	require.NoError(t, err)
	require.NotEqual(t, first.Tree, changed.Tree, "a write after the snapshot shows in the recheck")

	hostileReply = func(r *MoveSnapshotResponse) { r.BundleID = strings.Repeat("a", 32) }
	t.Cleanup(func() { hostileReply = nil })
	_, err = rc.moveSnapshotCall("feat", true)
	require.ErrorContains(t, err, "a bundle on a metadata-only answer")
}

// #8656: the move's stop is its own route, behind the move-snapshot token: an
// older agent-server — whose only stop is the archive's, which exits — is
// refused before anything is stopped.
func TestStopRemoteAgentForMove(t *testing.T) {
	for _, tc := range []struct {
		features []string
		wantErr  error
		stops    int
	}{{[]string{MoveSnapshotFeature}, nil, 1}, {nil, ErrMoveSnapshotUnsupported, 0}} {
		stops := 0
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/health", func(w http.ResponseWriter, _ *http.Request) {
			writeEnvelope(w, agentHealthResp{OK: true, Features: tc.features})
		})
		mux.HandleFunc("/v1/agent/move-stop", func(w http.ResponseWriter, _ *http.Request) { stops++; writeEnvelope(w, map[string]bool{"ok": true}) })
		srv := httptest.NewServer(mux)
		inst, err := NewInstance(InstanceOptions{Title: "t", Path: t.TempDir(), Program: "claude",
			RemoteAgentServer: &AgentServerEndpoint{URL: srv.URL, Token: "tok"}})
		require.NoError(t, err)
		err = inst.StopRemoteAgentForMove()
		srv.Close()
		if tc.wantErr != nil {
			require.ErrorIs(t, err, tc.wantErr)
		} else {
			require.NoError(t, err)
		}
		require.Equal(t, tc.stops, stops)
	}
}
