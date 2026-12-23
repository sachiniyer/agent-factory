package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/terminal"
)

// fakeHeadlessAgentServer is an in-memory session.AgentServer for the headless
// wiring test: it records the control calls, returns canned observations, and
// backs Subscribe/Input with a simple channel fan-out so the WS PTY path can be
// exercised end to end without tmux. It lets the headless HTTP/WS surface be
// proven fast and anywhere (no real session, no daemon spawn).
type fakeHeadlessAgentServer struct {
	mu           sync.Mutex
	provisioned  bool
	launched     bool
	killed       bool
	lastPrompt   string
	subs         map[*fakeSub]struct{}
	snapshotText string
	baseline     bool
	modelChange  *session.AgentModelChange
	stagedRead   session.StagedDraftRead
}

func newFakeHeadlessAgentServer() *fakeHeadlessAgentServer {
	return &fakeHeadlessAgentServer{subs: map[*fakeSub]struct{}{}, snapshotText: "❯ ready"}
}

var _ session.AgentServer = (*fakeHeadlessAgentServer)(nil)

func (f *fakeHeadlessAgentServer) Provision(bool) error { f.set(&f.provisioned); return nil }
func (f *fakeHeadlessAgentServer) Launch(bool) error    { f.set(&f.launched); return nil }
func (f *fakeHeadlessAgentServer) Expose() (session.StreamEndpoint, error) {
	return session.StreamEndpoint{Local: true}, nil
}
func (f *fakeHeadlessAgentServer) Snapshot() (session.Observation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return session.Observation{
		Updated: true, Baseline: f.baseline, HasPrompt: false, Content: f.snapshotText, ModelChange: f.modelChange,
	}, nil
}
func (f *fakeHeadlessAgentServer) Preview(int, bool) (session.PreviewSnapshot, error) {
	return session.PreviewSnapshot{
		Content:  "preview-body",
		Modes:    terminal.Modes{AlternateScreen: true, MouseButton: true, MouseSGR: true},
		HasModes: true,
	}, nil
}
func (f *fakeHeadlessAgentServer) PreviewByID(string, bool) (session.PreviewSnapshot, error) {
	return f.Preview(0, false)
}
func (f *fakeHeadlessAgentServer) Alive() (bool, error)     { return true, nil }
func (f *fakeHeadlessAgentServer) Archive() (string, error) { return "session/fake", nil }
func (f *fakeHeadlessAgentServer) SendPrompt(p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastPrompt = p
	return nil
}

func (f *fakeHeadlessAgentServer) SendPromptWithStatus(p string) (session.PromptDeliveryStatus, error) {
	if err := f.SendPrompt(p); err != nil {
		return session.PromptCouldNotConfirm, err
	}
	return session.PromptNotDelivered, nil
}

// BoundDraftStillStaged is the fake's StagedDraftChecker half (#7546): the
// read a test sets, with a fake phrase the wire must NOT carry — the response
// is {read} alone, the daemon phrases verdicts itself.
func (f *fakeHeadlessAgentServer) BoundDraftStillStaged() (session.StagedDraftRead, string) {
	return f.stagedRead, "a fake reason the wire must not carry"
}
func (f *fakeHeadlessAgentServer) Subscribe(_ int, _ session.Seq) (session.PTYSubscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := &fakeSub{ch: make(chan session.PTYEvent, 16)}
	f.subs[s] = struct{}{}
	return s, nil
}

func (f *fakeHeadlessAgentServer) Input(_ int, b []byte) error {
	// Echo the input to every subscriber as PTY output, so a WS client that types
	// sees its bytes come back over the stream (proving the round trip).
	f.mu.Lock()
	defer f.mu.Unlock()
	for s := range f.subs {
		select {
		case s.ch <- session.PTYEvent{Kind: session.PTYData, Data: append([]byte("echo:"), b...)}:
		default:
		}
	}
	return nil
}

func (f *fakeHeadlessAgentServer) Resize(_ int, _, _ uint16) error { return nil }

func (f *fakeHeadlessAgentServer) Kill(bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.killed = true
	for s := range f.subs {
		close(s.ch)
		delete(f.subs, s)
	}
	return nil
}

func (f *fakeHeadlessAgentServer) set(b *bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	*b = true
}

// fakeSub is a channel-backed PTYSubscription for the fake agent-server.
type fakeSub struct {
	ch chan session.PTYEvent
}

func (s *fakeSub) NextEvent(ctx context.Context) (session.PTYEvent, error) {
	select {
	case <-ctx.Done():
		return session.PTYEvent{}, ctx.Err()
	case ev, ok := <-s.ch:
		if !ok {
			return session.PTYEvent{}, io.EOF
		}
		return ev, nil
	}
}
func (s *fakeSub) Seq() session.Seq { return 0 }
func (s *fakeSub) Close() error     { return nil }

// TestHeadlessAgentServer_HTTPTokenRoundTrip drives the headless agent-server's
// wiring in-process over a REAL loopback plain-HTTP+token listener: the control
// REST mirror of session.AgentServer and the WS PTY stream, both behind the
// bearer token, plus a missing-token rejection. It proves the routes are wired to
// the single AgentServer and gated exactly like the daemon surface — without a
// real session or a spawned daemon.
func TestHeadlessAgentServer_HTTPTokenRoundTrip(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))

	fake := newFakeHeadlessAgentServer()
	hs := &headlessServer{as: fake, title: "probe", events: newEventsHub()}

	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	// The agent-server uses the strict zero-value policy: token mandatory for
	// every peer, loopback NOT exempt — so "missing token → 401" holds even over
	// this loopback socket (#1696).
	closeTCP, info, err := startTCPListener(hs.newMux(), cfg.ListenAddr, cfg, tokenGatePolicy{}, withoutWebShell, nil, nil)
	require.NoError(t, err)
	defer func() { _ = closeTCP.close() }()
	require.NotEmpty(t, info.Token)

	client := &http.Client{Timeout: 5 * time.Second}
	baseURL := "http://" + info.Addr

	post := func(path, body string) (*http.Response, error) {
		req, rerr := http.NewRequest(http.MethodPost, baseURL+path, strings.NewReader(body))
		require.NoError(t, rerr)
		req.Header.Set("Authorization", "Bearer "+info.Token)
		req.Header.Set("Content-Type", "application/json")
		return client.Do(req)
	}
	// decodeData decodes the {data,error} envelope's data member into dst.
	decodeData := func(resp *http.Response, dst any) {
		var env struct {
			Data  json.RawMessage `json:"data"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&env))
		_ = resp.Body.Close()
		require.Nil(t, env.Error)
		if dst != nil {
			require.NoError(t, json.Unmarshal(env.Data, dst))
		}
	}

	// --- control REST: provision + launch (create the session) --------------
	resp, err := post("/v1/agent/provision", `{"first_time_setup":true}`)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	decodeData(resp, nil)
	resp, err = post("/v1/agent/launch", `{"first_time_setup":true}`)
	require.NoError(t, err)
	decodeData(resp, nil)
	require.True(t, fake.provisioned)
	require.True(t, fake.launched)

	// --- control REST: snapshot ---------------------------------------------
	fake.modelChange = session.NewAgentModelChange("gpt-5.6-sol max", "gpt-5.6-luna low")
	fake.baseline = true
	resp, err = post("/v1/agent/snapshot", ``)
	require.NoError(t, err)
	var snap agentSnapshotResponse
	decodeData(resp, &snap)
	require.Equal(t, "❯ ready", snap.Content)
	require.True(t, snap.Updated)
	require.True(t, snap.Baseline)
	require.Equal(t, fake.modelChange, snap.ModelChange)

	// --- control REST: preview carries terminal ownership with the grid ------
	resp, err = post("/v1/agent/preview", `{"tab":0,"full":false}`)
	require.NoError(t, err)
	var preview agentPreviewResponse
	decodeData(resp, &preview)
	require.Equal(t, "preview-body", preview.Content)
	require.True(t, preview.HasModes)
	require.True(t, preview.Modes.AlternateScreen)
	require.True(t, preview.Modes.MouseButton)
	require.True(t, preview.Modes.MouseSGR)

	// --- control REST: alive / send-prompt ----------------------------------
	resp, err = post("/v1/agent/alive", ``)
	require.NoError(t, err)
	var alive agentAliveResponse
	decodeData(resp, &alive)
	require.True(t, alive.Alive)

	resp, err = post("/v1/agent/send-prompt", `{"prompt":"hello world"}`)
	require.NoError(t, err)
	var sent agentSendPromptResponse
	decodeData(resp, &sent)
	require.Equal(t, "hello world", fake.lastPrompt)
	require.Equal(t, session.PromptNotDelivered, sent.Status)

	// --- control REST: archive returns the pushed branch (#1592 Phase 4 PR6) --
	resp, err = post("/v1/agent/archive", ``)
	require.NoError(t, err)
	var archived agentArchiveResponse
	decodeData(resp, &archived)
	require.Equal(t, "session/fake", archived.Branch)

	// --- REST: missing token → 401 ------------------------------------------
	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/agent/snapshot", nil)
	require.NoError(t, err)
	resp, err = client.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	_ = resp.Body.Close()

	// --- WS PTY stream: subscribe, type input, see it echoed back -----------
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx,
		"ws://"+info.Addr+"/v1/sessions/probe/stream?"+agentproto.AccessTokenQueryParam+"="+info.Token,
		&websocket.DialOptions{HTTPClient: client})
	require.NoError(t, err, "authorized WS handshake must upgrade")
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	// The very first frame on a fresh subscription is the OpHello start-seq (#1592
	// Phase 5 PR1): the in-band cursor seed a browser needs because it cannot read the
	// X-Af-Stream-Seq handshake header off the WS upgrade. Assert it here on the real
	// plain-HTTP/WS transport this test drives.
	first, err := agentproto.ReadMessage(ctx, conn)
	require.NoError(t, err)
	require.True(t, first.Binary)
	require.Equal(t, agentproto.OpHello, first.Frame.Op, "first stream frame must be the start-seq hello")

	// Then type input and assert it echoes back as PTY output, skipping any initial
	// repaint/resize frames exactly as a real stream consumer (app/live_stream
	// apiStream) does — it collects OpPTYOut and ignores everything else.
	require.NoError(t, agentproto.WriteFrame(ctx, conn, agentproto.InputFrame([]byte("typed\n"))))
	var echoed []byte
	for !strings.Contains(string(echoed), "echo:typed\n") {
		msg, rerr := agentproto.ReadMessage(ctx, conn)
		require.NoError(t, rerr) // ctx deadline bounds the loop if the echo never lands
		if msg.Binary && msg.Frame.Op == agentproto.OpPTYOut {
			echoed = append(echoed, msg.Frame.Data...)
		}
	}

	// --- WS PTY stream: no token → handshake rejected -----------------------
	badCtx, badCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer badCancel()
	badConn, _, err := websocket.Dial(badCtx, "ws://"+info.Addr+"/v1/sessions/probe/stream",
		&websocket.DialOptions{HTTPClient: client})
	if badConn != nil {
		_ = badConn.Close(websocket.StatusNormalClosure, "")
	}
	require.Error(t, err, "unauthenticated WS handshake must be rejected")
}

// TestHeadlessBoundDraftStillStagedGate pins the #7546 wire contract: the
// staged-draft recheck route answers {read} — the closed enum ALONE, never a
// reason string — for the same bearer token send-prompt already requires,
// and refuses without it. The raw body pins the shape, not a decoded struct
// that could silently drop a widened field.
func TestHeadlessBoundDraftStillStagedGate(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))

	fake := newFakeHeadlessAgentServer()
	fake.stagedRead = session.StagedDraftStaged
	hs := &headlessServer{as: fake, title: "probe", events: newEventsHub()}

	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	closeTCP, info, err := startTCPListener(hs.newMux(), cfg.ListenAddr, cfg, tokenGatePolicy{}, withoutWebShell, nil, nil)
	require.NoError(t, err)
	defer func() { _ = closeTCP.close() }()

	client := &http.Client{Timeout: 5 * time.Second}
	baseURL := "http://" + info.Addr

	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/agent/bound-draft-still-staged", strings.NewReader(`{}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+info.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, string(body), `"read"`)
	require.NotContains(t, string(body), "a fake reason the wire must not carry")
	var env struct {
		Data agentBoundDraftStillStagedResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &env))
	require.Equal(t, session.StagedDraftStaged, env.Data.Read)

	req, err = http.NewRequest(http.MethodPost, baseURL+"/v1/agent/bound-draft-still-staged", nil)
	require.NoError(t, err)
	resp, err = client.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode,
		"the staged-draft route must sit behind the same token gate as send-prompt")
}

func TestHeadlessAgentServerRemovedTapEnterReturnsMigrationGuidance(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/agent/tap-enter", nil)
	(&headlessServer{as: newFakeHeadlessAgentServer(), events: newEventsHub()}).newMux().ServeHTTP(rec, req)

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	env := decodeEnvelope(t, rec)
	require.NotNil(t, env.Error)
	require.Contains(t, env.Error.Message, "auto_yes was removed")
	require.Contains(t, env.Error.Message, "program_overrides")
}

// TestAgentServerServesNoWebShell pins the frontend boundary in the code, not just
// in help text: the agent-server must NOT serve the browser SPA. It shares
// startTCPListener with the daemon, which used to wrap every listener in
// webShellHandler unconditionally — so opening an agent-server port in a browser
// rendered the real Agent Factory shell, walked the visitor through a login, and
// then dead-ended on `unknown route "/v1/Snapshot"` (the SPA speaks the daemon's
// REST surface, which this server does not implement). Serving a working-looking
// frontend that cannot work is exactly the confusion the help text now disclaims.
func TestAgentServerServesNoWebShell(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))

	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	hs := &headlessServer{}

	closeTCP, info, err := startTCPListener(hs.newMux(), cfg.ListenAddr, cfg, tokenGatePolicy{}, withoutWebShell, nil, nil)
	require.NoError(t, err)
	defer func() { _ = closeTCP.close() }()

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + info.Addr + "/")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	require.Equal(t, http.StatusNotFound, resp.StatusCode, "agent-server must not serve a page at /")
	require.NotContains(t, string(body), "<!doctype html>", "agent-server must not serve the SPA shell")
	require.NotContains(t, string(body), "af-web.js", "agent-server must not serve the SPA bundle")
	// The 404 must tell a human where the UI actually is, not just "unknown route".
	require.Contains(t, string(body), "serves no web UI")
	require.Contains(t, string(body), "http://localhost:8443")
}

// shutdownRecorder is an AgentServer that records which way the workspace was
// stopped.
type shutdownRecorder struct {
	session.AgentServer
	killed, preserved int
}

func (r *shutdownRecorder) Kill(bool) error { r.killed++; return nil }

func (r *shutdownRecorder) StopPreservingWorkspace() error { r.preserved++; return nil }

// #5947 review (B): a server that adopted a preserved workspace must never take
// the workspace down with it, whatever stops it.
func TestShutdownOfAnAdoptingServerPreservesTheWorkspace(t *testing.T) {
	adopted := &shutdownRecorder{}
	hs := &headlessServer{adopted: true, as: adopted}
	if err := hs.shutdownWorkspace(); err != nil {
		t.Fatal(err)
	}
	if adopted.killed != 0 || adopted.preserved != 1 {
		t.Fatalf("adopting server stop: killed=%d preserved=%d, want 0 and 1", adopted.killed, adopted.preserved)
	}

	// #8737: an ordinary server keeps its workspace on a signal too — a reboot,
	// docker stop or an OOM stop of its unit must not delete uncommitted work.
	ordinary := &shutdownRecorder{}
	hs = &headlessServer{as: ordinary}
	if err := hs.shutdownWorkspace(); err != nil {
		t.Fatal(err)
	}
	if ordinary.killed != 0 || ordinary.preserved != 1 {
		t.Fatalf("ordinary server stop: killed=%d preserved=%d, want 0 and 1", ordinary.killed, ordinary.preserved)
	}

	// Only the explicit Kill RPC deletes.
	var resp agentOKResponse
	if err := hs.Kill(struct{}{}, &resp); err != nil || ordinary.killed != 1 {
		t.Fatalf("Kill RPC: err=%v killed=%d, want nil and 1", err, ordinary.killed)
	}
}

// A server whose runtime has no safe stop leaves the workspace alone on a
// signal, adopted or not (#8737).
func TestShutdownWithoutASafeStopKillsNothing(t *testing.T) {
	killOnly := &killOnlyServer{}
	hs := &headlessServer{as: killOnly}
	if err := hs.shutdownWorkspace(); err == nil {
		t.Fatal("expected a refusal: no workspace-preserving stop is available")
	}
	if killOnly.killed != 0 {
		t.Fatalf("a signal fell back to Kill (%d calls)", killOnly.killed)
	}
}

// An adopting server whose runtime has no safe stop leaves the workspace alone
// rather than falling back to the destructive one.
func TestShutdownOfAnAdoptingServerWithoutASafeStopKillsNothing(t *testing.T) {
	killOnly := &killOnlyServer{}
	hs := &headlessServer{adopted: true, as: killOnly}
	if err := hs.shutdownWorkspace(); err == nil {
		t.Fatal("expected a refusal: no workspace-preserving stop is available")
	}
	if killOnly.killed != 0 {
		t.Fatalf("an adopting server fell back to Kill (%d calls)", killOnly.killed)
	}
}

type killOnlyServer struct {
	session.AgentServer
	killed int
}

func (r *killOnlyServer) Kill(bool) error { r.killed++; return nil }

func TestHeadlessWorkspaceFactsMissingWorkspace(t *testing.T) {
	hs := &headlessServer{inst: &session.Instance{Path: filepath.Join(t.TempDir(), "gone")}}
	var facts session.WorkspaceFacts
	if err := hs.WorkspaceFacts(session.WorkspaceFactsRequest{}, &facts); err != nil {
		t.Fatal(err)
	}
	if facts.Exists {
		t.Fatalf("a deleted workspace must report Exists=false, got %+v", facts)
	}
}

// The kill warning must describe the agent's linked worktree, not the clone root
// it hangs off (#5796 review).
func TestHeadlessWorkspaceFactsMeasuresLinkedWorktree(t *testing.T) {
	root := t.TempDir() // the clone root: deliberately not a git repo
	wt := t.TempDir()
	if out, err := exec.Command("git", "-C", wt, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(wt, "scratch"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	inst, err := session.FromInstanceData(session.InstanceData{
		Title: "linked", Path: root, Status: session.Archived, BackendType: "local",
		Worktree: session.GitWorktreeData{RepoPath: root, WorktreePath: wt},
	})
	if err != nil {
		t.Fatal(err)
	}
	hs := &headlessServer{inst: inst}
	var facts session.WorkspaceFacts
	if err := hs.WorkspaceFacts(session.WorkspaceFactsRequest{}, &facts); err != nil {
		t.Fatal(err)
	}
	// A fresh repo has no upstream, so the unpushed count is honestly unverified;
	// that is the one fact this fixture cannot measure and it must say so.
	if !facts.Exists || facts.DirtyFiles != 1 {
		t.Fatalf("expected the linked worktree's one untracked file; got %+v", facts)
	}
	for _, u := range facts.Unverified {
		if u != "unpushed_commits" {
			t.Fatalf("only the unpushed count may be unverified without an upstream; got %+v", facts)
		}
	}
}

// The Kill RPC retires the durable swap record the agent-server installed in
// this session dir (#7897): af sessions kill and create-cleanup remove the
// session's row through this handler, and archive teardown calls it on a row
// it keeps — safe because archive refuses a session with an in-flight swap
// (daemon/archive.go). Signal-driven kills of the same backend — a host
// reboot's SIGTERM through shutdownWorkspace, a restart's pre-launch
// stopUnadoptedServer — never reach this handler, so the record survives for
// the reattach's restart; a record that still outlives its row (af reset, an
// unanswered kill) sits in a per-generation mktemp dir nothing reuses. Fails
// on 95a8028e9, whose handler retired nothing: the record outlived the row
// for a session re-created on the same (repo, title) key to inherit.
func TestHeadlessKillRPCRetiresTheSwapRecord(t *testing.T) {
	dir := t.TempDir()
	key := session.RebuildTeardownKey("/repo", "title")
	inst := &session.Instance{Title: "title"}
	require.NoError(t, inst.InstallDurableAccountSwapRecord(dir, key))
	// The on-disk name is the cross-process contract between this daemon's
	// session dir and the agent-server's recorder (accountSwapRecordPrefix).
	path := filepath.Join(dir, "account-swap-record-"+key)
	require.NoError(t, os.WriteFile(path, []byte(`{"outcome":"committed","id":"swap-1"}`), 0o600))

	fake := newFakeHeadlessAgentServer()
	hs := &headlessServer{as: fake, inst: inst}
	var resp agentOKResponse
	require.NoError(t, hs.Kill(struct{}{}, &resp))
	require.True(t, resp.OK)
	require.True(t, fake.killed)
	require.NoFileExists(t, path, "the Kill RPC retired the record with the row")

	// A failed backend kill is no row removal: the record stays.
	dir2 := t.TempDir()
	inst2 := &session.Instance{Title: "title"}
	require.NoError(t, inst2.InstallDurableAccountSwapRecord(dir2, key))
	path2 := filepath.Join(dir2, "account-swap-record-"+key)
	require.NoError(t, os.WriteFile(path2, []byte(`{"outcome":"committed","id":"swap-1"}`), 0o600))
	hs2 := &headlessServer{as: &failingKillServer{}, inst: inst2}
	require.Error(t, hs2.Kill(struct{}{}, &resp))
	require.FileExists(t, path2, "a refused teardown keeps the record — the row survives")
}

type failingKillServer struct {
	session.AgentServer
}

func (f *failingKillServer) Kill(bool) error { return fmt.Errorf("teardown refused") }
