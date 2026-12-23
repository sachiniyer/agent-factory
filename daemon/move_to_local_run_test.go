package daemon

import (
	"archive/tar"
	"context"
	"crypto/sha1" //nolint:gosec // git's blob id
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// moveBackWorld is a whole move back to local in one process: a hook row bound to
// a fake agent-server over a real sandbox checkout, the local repository it came
// from, and the two agents modelled — the sandbox's (stopped and relaunched
// through the agent-server) and the local one (started and stopped through the
// move's seams) — so every outcome can be held to "exactly one agent alive".
type moveBackWorld struct {
	t                     *testing.T
	m                     *Manager
	repoID, repo, sandbox string
	deleteLog             string
	srv                   *httptest.Server

	mu           sync.Mutex
	sandboxAlive bool
	localAlive   bool
	metaCalls    int

	failSnapshot bool
	// The conversation carried back (#8656 PR 6): its archive as the sandbox's
	// agent-server serves it, and the faults a case injects.
	convArchive    string
	convTranscript string
	convFail       bool
	convGrows      bool
	unrecorded     bool // the sandbox holds a conversation the row never recorded
	onStop         func()
	onMeta         func(n int)
	startErr       error
}

const moveBackConvID = "0b6f3c9e-6d2a-4c1e-9f7a-2b8d5e4a1c3f"
const moveBackArchiveID = "0123456789abcdef0123456789abcdef"

func newMoveBackWorld(t *testing.T, withConv bool) *moveBackWorld {
	t.Helper()
	manager, repoID, repo := newStatusTestManager(t)
	w := &moveBackWorld{t: t, m: manager, repoID: repoID, repo: repo, sandboxAlive: true}
	git := func(dir string, args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	git(repo, "commit", "-q", "--allow-empty", "-m", "base")
	git(repo, "branch", "moving")
	w.sandbox = filepath.Join(t.TempDir(), "sandbox")
	git(filepath.Dir(w.sandbox), "clone", "-q", "-b", "moving", repo, w.sandbox)
	// A real sandbox clones from a network origin; a path one is inside the
	// sandbox and refuses a move back by its presence (#8656).
	git(w.sandbox, "remote", "set-url", "origin", "https://git.example.invalid/repo.git")
	require.NoError(t, os.WriteFile(filepath.Join(w.sandbox, ".gitignore"), []byte("*.log\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(w.sandbox, "done.txt"), []byte("committed in the sandbox\n"), 0o644))
	git(w.sandbox, "add", "-A")
	git(w.sandbox, "commit", "-q", "-m", "work in the sandbox")
	require.NoError(t, os.WriteFile(filepath.Join(w.sandbox, "wip.txt"), []byte("uncommitted\n"), 0o644))

	cfgDir := filepath.Join(repo, config.InRepoConfigDirName)
	require.NoError(t, os.MkdirAll(cfgDir, 0o755))
	hooks, _ := json.Marshal(map[string]any{"remote_hooks": map[string]any{"provision_cmd": "/bin/true", "delete_cmd": "/bin/true"}})
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, config.ConfigFileName), hooks, 0o644))

	dir := t.TempDir()
	w.deleteLog = filepath.Join(dir, "delete.log")
	deleteCmd := filepath.Join(dir, "delete.sh")
	require.NoError(t, os.WriteFile(deleteCmd, []byte("#!/bin/sh\necho \"$*\" >> '"+w.deleteLog+"'\n"), 0o755))

	srv := httptest.NewServer(w.agentServer(t.TempDir()))
	w.srv = srv
	t.Cleanup(srv.Close)
	data := session.InstanceData{ID: "back-id", Title: "back", Path: repo, Branch: "moving", Program: "claude",
		Status: session.Ready, Liveness: session.LiveReady, BackendType: "remote",
		RuntimeCleanup: &session.RuntimeCleanupData{Hook: &session.HookRuntimeCleanupData{
			DeleteCmd: deleteCmd, Slug: "back", AgentResolved: true, AuthSelectorsResolved: true, HasKnownHostsDir: true,
			Endpoint: &session.HookEndpointData{URL: srv.URL, Token: "test-token"}}}}
	if withConv {
		conv := &session.AgentConversationData{Agent: "claude", ID: moveBackConvID}
		data.AgentConversation = conv
		data.Tabs = []session.TabData{{Name: "agent", Kind: session.TabKindAgent, Conversation: conv}}
		t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
		w.convTranscript = "turn 1\nturn 2 in the sandbox\n"
		w.convArchive = carryArchive(t, "projects/-sandbox-wt/"+moveBackConvID+".jsonl", w.convTranscript)
	}
	inst, err := session.FromInstanceData(data)
	require.NoError(t, err)
	require.NoError(t, inst.ReconnectWokenRuntime(nil))
	_ = inst.Transition(session.ObserveLiveness(session.LiveReady))
	seedDiskInstanceData(t, repoID, inst.ToInstanceData())
	manager.mu.Lock()
	manager.instances[daemonInstanceKey(repoID, "back")] = inst
	manager.mu.Unlock()

	prevStart, prevDeliver := startLocalMoveAgent, deliverMoveBrief
	startLocalMoveAgent = func(*session.Instance) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.localAlive = true // started, and on startErr not confirmed: the worst case
		return w.startErr
	}
	deliverMoveBrief = func(*Manager, *hookMoveSteps) error { return nil }
	restoreStop := session.SetMoveLocalAgentStopForTest(func(string, string) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.localAlive = false
		return nil
	})
	t.Cleanup(func() { startLocalMoveAgent, deliverMoveBrief = prevStart, prevDeliver; restoreStop() })
	return w
}

func envelope(w http.ResponseWriter, data any) {
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

// agentServer is the sandbox's agent-server: the move snapshot routes over the
// real MoveSnapshotServer, plus the stop, relaunch and liveness the move drives.
func (w *moveBackWorld) agentServer(bundleDir string) http.Handler {
	var snaps session.MoveSnapshotServer
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/health", func(rw http.ResponseWriter, _ *http.Request) {
		envelope(rw, map[string]any{"ok": true, "features": []string{session.MoveSnapshotFeature, session.MoveConversationFeature, session.RelaunchFeature}})
	})
	mux.HandleFunc("/v1/agent/alive", func(rw http.ResponseWriter, _ *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		envelope(rw, map[string]any{"alive": w.sandboxAlive})
	})
	mux.HandleFunc("/v1/agent/move-stop", func(rw http.ResponseWriter, _ *http.Request) {
		w.mu.Lock()
		w.sandboxAlive = false
		w.mu.Unlock()
		if w.onStop != nil {
			w.onStop()
		}
		envelope(rw, map[string]any{"ok": true})
	})
	// The archive's stop, as the real server does it: the agent stops and the
	// server exits. A move that used it could do nothing afterwards.
	mux.HandleFunc("/v1/agent/stop", func(rw http.ResponseWriter, _ *http.Request) {
		w.mu.Lock()
		w.sandboxAlive = false
		w.mu.Unlock()
		envelope(rw, map[string]any{"ok": true})
		go w.srv.Close()
	})
	mux.HandleFunc("/v1/agent/relaunch", func(rw http.ResponseWriter, _ *http.Request) {
		w.mu.Lock()
		w.sandboxAlive = true
		w.mu.Unlock()
		envelope(rw, map[string]any{"ok": true})
	})
	mux.HandleFunc("/v1/agent/workspace-facts", func(rw http.ResponseWriter, r *http.Request) {
		var req session.WorkspaceFactsRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		envelope(rw, session.MeasureWorkspaceFor(w.sandbox, "", req))
	})
	mux.HandleFunc("/v1/agent/move-snapshot", func(rw http.ResponseWriter, r *http.Request) {
		var req session.MoveSnapshotRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.MetadataOnly {
			w.mu.Lock()
			w.metaCalls++
			n := w.metaCalls
			w.mu.Unlock()
			if w.onMeta != nil {
				w.onMeta(n)
			}
		} else if w.failSnapshot {
			rw.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(rw).Encode(map[string]any{"error": map[string]any{"message": "the sandbox could not snapshot"}})
			return
		}
		resp, err := snaps.Take(context.Background(), w.sandbox, "", "moving", bundleDir, req.MetadataOnly)
		if err != nil {
			rw.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(rw).Encode(map[string]any{"error": map[string]any{"message": err.Error()}})
			return
		}
		envelope(rw, resp)
	})
	mux.HandleFunc("GET /v1/agent/move-bundle", snaps.ServeBundle)
	mux.HandleFunc("/v1/agent/move-conversation", func(rw http.ResponseWriter, r *http.Request) {
		var req session.MoveConversationRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.ID == "" {
			if w.unrecorded {
				rw.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(rw).Encode(map[string]any{"error": map[string]any{"message": "the sandbox holds claude's conversation abc for this workspace, but af did not record it"}})
				return
			}
			envelope(rw, session.MoveConversationResponse{Agent: "claude"})
			return
		}
		transcript := w.convTranscript
		w.mu.Lock()
		rechecked := w.metaCalls > 0
		w.mu.Unlock()
		if req.MetadataOnly && w.convGrows && rechecked {
			transcript += "turn 3, written after the carry\n"
		}
		resp := session.MoveConversationResponse{Agent: "claude", ID: req.ID, TranscriptSize: int64(len(transcript)), TranscriptBlob: blobID(transcript)}
		if !req.MetadataOnly {
			b, _ := os.ReadFile(w.convArchive)
			sum := sha256.Sum256(b)
			resp.ArchiveID, resp.ArchiveSize, resp.ArchiveSHA256 = moveBackArchiveID, int64(len(b)), hex.EncodeToString(sum[:])
		}
		envelope(rw, resp)
	})
	mux.HandleFunc("GET /v1/agent/move-conversation-archive", func(rw http.ResponseWriter, r *http.Request) {
		if w.convFail || r.URL.Query().Get("id") != moveBackArchiveID {
			http.Error(rw, "gone", http.StatusInternalServerError)
			return
		}
		http.ServeFile(rw, r, w.convArchive)
	})
	mux.HandleFunc("/", func(rw http.ResponseWriter, _ *http.Request) { envelope(rw, map[string]any{}) })
	return mux
}

func (w *moveBackWorld) tip() string {
	out, _ := exec.Command("git", "-C", w.repo, "rev-parse", "moving").Output()
	return strings.TrimSpace(string(out))
}

func (w *moveBackWorld) reaps() int {
	b, _ := os.ReadFile(w.deleteLog)
	return strings.Count(string(b), "\n")
}

func (w *moveBackWorld) agents() (sandbox, local bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sandboxAlive, w.localAlive
}

// #8656 (review of 5a, point 4): the move back run in-process through
// runBackendMove — the whole move, and a failure at each step after the stop.
// Every outcome leaves exactly one agent alive; nothing runs delete_cmd before
// the commit; a rollback puts the local branch back where it was and leaves no
// worktree behind.
func TestMoveBackInProcess(t *testing.T) {
	t.Run("the whole move", func(t *testing.T) {
		w := newMoveBackWorld(t, false)
		resp, err := w.m.runBackendMove(HandoffSessionRequest{Title: "back", RepoID: w.repoID}, "local", false)
		require.NoError(t, err)
		require.Equal(t, "hook", resp.FromBackend)
		require.Equal(t, "local", resp.ToBackend)
		got := current(w.m, w.repoID, "back")
		require.Equal(t, "local", got.ToInstanceData().BackendType)
		require.Nil(t, got.Move())
		sandbox, local := w.agents()
		require.False(t, sandbox, "the sandbox's agent is stopped")
		require.True(t, local, "and the local one runs")
		require.Equal(t, 1, w.reaps(), "the sandbox is released once the move committed")
		body, err := os.ReadFile(filepath.Join(resp.Workspace, "wip.txt"))
		require.NoError(t, err)
		require.Equal(t, "uncommitted\n", string(body), "the sandbox's uncommitted work arrived")
		require.FileExists(t, filepath.Join(resp.Workspace, "done.txt"))
	})

	for name, fail := range map[string]func(w *moveBackWorld){
		"the snapshot fails": func(w *moveBackWorld) { w.failSnapshot = true },
		"an ignored file appears after the stop": func(w *moveBackWorld) {
			w.onStop = func() { _ = os.WriteFile(filepath.Join(w.sandbox, "late.log"), []byte("x"), 0o644) }
		},
		"the local branch diverged": func(w *moveBackWorld) {
			out, err := exec.Command("sh", "-c", fmt.Sprintf("git -C %q -c user.name=t -c user.email=t@t commit -q --allow-empty -m local && git -C %q branch -f moving HEAD", w.repo, w.repo)).CombinedOutput()
			require.NoError(w.t, err, string(out))
		},
		"the recheck before the start sees a change": func(w *moveBackWorld) {
			w.onMeta = func(n int) {
				if n == 1 {
					_ = os.WriteFile(filepath.Join(w.sandbox, "late.txt"), []byte("x"), 0o644)
				}
			}
		},
		"the local agent fails to start": func(w *moveBackWorld) { w.startErr = fmt.Errorf("the pane never came up") },
		"the recheck after the start sees a change": func(w *moveBackWorld) {
			w.onMeta = func(n int) {
				if n == 2 {
					_ = os.WriteFile(filepath.Join(w.sandbox, "late.txt"), []byte("x"), 0o644)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newMoveBackWorld(t, false)
			fail(w)
			before := w.tip()
			_, wt, err := current(w.m, w.repoID, "back").LocalMoveWorktree("moving")
			require.NoError(t, err)

			_, err = w.m.runBackendMove(HandoffSessionRequest{Title: "back", RepoID: w.repoID}, "local", false)
			require.Error(t, err)

			got := current(w.m, w.repoID, "back")
			require.Equal(t, "remote", got.ToInstanceData().BackendType, "the session stays the sandbox's")
			require.Nil(t, got.Move())
			sandbox, local := w.agents()
			require.True(t, sandbox, "the sandbox's agent runs again")
			require.False(t, local, "and no local agent runs beside it")
			require.Zero(t, w.reaps(), "nothing runs delete_cmd before the commit")
			require.Equal(t, before, w.tip(), "the local branch is back where it was")
			require.NoDirExists(t, wt.WorktreePath, "no worktree is left behind")
		})
	}
}

func blobID(body string) string {
	h := sha1.New() //nolint:gosec // git's blob id
	fmt.Fprintf(h, "blob %d\x00%s", len(body), body)
	return hex.EncodeToString(h.Sum(nil))
}

// carryArchive is the carry's archive format with one transcript at name.
func carryArchive(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "carry.tar")
	f, err := os.Create(p)
	require.NoError(t, err)
	tw := tar.NewWriter(f)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "files/" + name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg}))
	_, _ = tw.Write([]byte(body))
	manifest := blobID(body) + " " + name + "\n"
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "manifest", Mode: 0o600, Size: int64(len(manifest)), Typeflag: tar.TypeReg}))
	_, _ = tw.Write([]byte(manifest))
	require.NoError(t, tw.Close())
	require.NoError(t, f.Close())
	return p
}

// #8656 PR 6: the conversation comes back with the move. Installed here before
// the sandbox is released; an archive that cannot be fetched, or a
// conversation that changed after it was carried, rolls the move back with
// the sandbox — and the only copy — kept, and one agent alive.
func TestMoveBackCarriesTheConversation(t *testing.T) {
	t.Run("installed", func(t *testing.T) {
		w := newMoveBackWorld(t, true)
		_, err := w.m.runBackendMove(HandoffSessionRequest{Title: "back", RepoID: w.repoID}, "local", false)
		require.NoError(t, err)
		got, _ := filepath.Glob(filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "*", moveBackConvID+".jsonl"))
		require.Len(t, got, 1, "the transcript is installed in the local store")
		body, err := os.ReadFile(got[0])
		require.NoError(t, err)
		require.Equal(t, w.convTranscript, string(body))
		require.Equal(t, 1, w.reaps(), "and only then is the sandbox released")
	})
	t.Run("a conversation af never recorded refuses before the stop", func(t *testing.T) {
		w := newMoveBackWorld(t, false)
		w.unrecorded = true
		before := w.tip()
		_, err := w.m.runBackendMove(HandoffSessionRequest{Title: "back", RepoID: w.repoID}, "local", false)
		require.ErrorContains(t, err, "did not record it")
		sandbox, local := w.agents()
		require.True(t, sandbox, "the sandbox's agent was never stopped")
		require.False(t, local)
		require.Zero(t, w.reaps())
		require.Equal(t, before, w.tip())
	})
	for name, fail := range map[string]func(*moveBackWorld){
		"the archive cannot be fetched":          func(w *moveBackWorld) { w.convFail = true },
		"the conversation grows after the carry": func(w *moveBackWorld) { w.convGrows = true },
	} {
		t.Run(name, func(t *testing.T) {
			w := newMoveBackWorld(t, true)
			fail(w)
			before := w.tip()
			_, err := w.m.runBackendMove(HandoffSessionRequest{Title: "back", RepoID: w.repoID}, "local", false)
			require.Error(t, err)
			require.Equal(t, "remote", current(w.m, w.repoID, "back").ToInstanceData().BackendType)
			sandbox, local := w.agents()
			require.True(t, sandbox)
			require.False(t, local)
			require.Zero(t, w.reaps(), "the sandbox, with the only copy, is kept")
			require.Equal(t, before, w.tip())
		})
	}
}

// #8656 PR 7 point 2: a dialog sends the ignored files the user confirmed
// discarding. The same list moves; a list that changed since is refused, before
// anything is stopped, with the whole new list.
func TestMoveBackDiscardsOnlyTheConfirmedIgnoredFiles(t *testing.T) {
	t.Run("the list changed since it was confirmed", func(t *testing.T) {
		w := newMoveBackWorld(t, false)
		require.NoError(t, os.WriteFile(filepath.Join(w.sandbox, "a.log"), []byte("x"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(w.sandbox, "b.log"), []byte("x"), 0o644))
		_, err := w.m.MoveSessionBackend(HandoffSessionRequest{Title: "back", RepoID: w.repoID, Backend: "local",
			DiscardIgnoredPaths: []string{"a.log"}})
		require.ErrorContains(t, err, "changed since they were confirmed (new: b.log)")
		require.ErrorContains(t, err, "they are now: a.log, b.log")
		sandbox, local := w.agents()
		require.True(t, sandbox, "nothing was stopped")
		require.False(t, local)
		require.Zero(t, w.reaps())
	})
	t.Run("the same list moves", func(t *testing.T) {
		w := newMoveBackWorld(t, false)
		require.NoError(t, os.WriteFile(filepath.Join(w.sandbox, "a.log"), []byte("x"), 0o644))
		resp, err := w.m.MoveSessionBackend(HandoffSessionRequest{Title: "back", RepoID: w.repoID, Backend: "local",
			DiscardIgnoredPaths: []string{"a.log"}})
		require.NoError(t, err)
		require.Equal(t, []string{"a.log"}, resp.IgnoredDeleted)
		require.Empty(t, resp.LeftBehind, "left_behind is the hook direction's path only")
		require.Equal(t, 1, w.reaps())
	})
}

// #8656 5b: the check answers what the move would refuse, and a move back's
// ignored files as data, and moves nothing.
func TestCheckSessionMove(t *testing.T) {
	w := newMoveBackWorld(t, false)
	require.NoError(t, os.WriteFile(filepath.Join(w.sandbox, "a.log"), []byte("x"), 0o644))
	got, err := w.m.CheckSessionMove(HandoffSessionRequest{Title: "back", RepoID: w.repoID, Backend: "local"})
	require.NoError(t, err)
	require.Empty(t, got.Refusals)
	require.Equal(t, []string{"a.log"}, got.Ignored)
	sandbox, local := w.agents()
	require.True(t, sandbox, "nothing was stopped")
	require.False(t, local)
	require.Zero(t, w.reaps())

	got, err = w.m.CheckSessionMove(HandoffSessionRequest{Title: "back", RepoID: w.repoID, Backend: "hook"})
	require.NoError(t, err)
	require.Contains(t, strings.Join(got.Refusals, "\n"), "already runs on a hook sandbox")
	require.Empty(t, got.Ignored, "ignored files are a move back's")
}
