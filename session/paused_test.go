package session

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
)

// The idle-pause contract (#5571 W11): quiesce the transport, run pause_cmd,
// record the durable marker; resume_cmd + transport rebind before any op that
// needs the remote. These tests mutate the package-level hook timeout vars
// and drive real script execs inside their own t.TempDir()s, so none run in
// parallel and every process they spawn is their own child.

// pauseFixture is a repo whose in-repo config declares remote_hooks with a
// pause/resume script pair logging to files — the "provider" the tests
// suspend and wake. A real git repo because pauseHooks resolves the session's
// repo config from disk, exactly like the daemon does.
type pauseFixture struct {
	dir    string
	repo   string
	launch string
	del    string
	pause  string
	resume string
}

// pauseLog records a script invocation's slug, one line per run.
func (fx *pauseFixture) log(name string) string { return filepath.Join(fx.dir, name) }

// ran reports whether the named script has been invoked.
func (fx *pauseFixture) ran(t *testing.T, name string) bool {
	t.Helper()
	_, err := os.Stat(fx.log(name))
	return err == nil
}

// runCount counts a script's invocations.
func (fx *pauseFixture) runCount(t *testing.T, name string) int {
	t.Helper()
	data, err := os.ReadFile(fx.log(name))
	if err != nil {
		return 0
	}
	return strings.Count(strings.TrimSpace(string(data)), "\n") + 1
}

func newPauseFixture(t *testing.T, pauseBody, resumeBody string) *pauseFixture {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	dir := t.TempDir()
	repo := initTempGitRepo(t)
	fx := &pauseFixture{
		dir:    dir,
		repo:   repo,
		launch: filepath.Join(dir, "launch.sh"),
		del:    filepath.Join(dir, "delete.sh"),
		pause:  filepath.Join(dir, "pause.sh"),
		resume: filepath.Join(dir, "resume.sh"),
	}
	writeHookScript(t, fx.launch, `echo '{"url":"http://127.0.0.1:1","token":"t"}'`)
	writeHookScript(t, fx.del, fmt.Sprintf(`echo "$name" >> '%s'`, fx.log("delete-ran.log")))
	writeHookScript(t, fx.pause, fmt.Sprintf(`echo "$name" >> '%s'
%s`, fx.log("pause-ran.log"), pauseBody))
	writeHookScript(t, fx.resume, fmt.Sprintf(`echo "$name" >> '%s'
%s`, fx.log("resume-ran.log"), resumeBody))

	cfgDir := filepath.Join(repo, config.InRepoConfigDirName)
	require.NoError(t, os.MkdirAll(cfgDir, 0o755))
	body := fmt.Sprintf(`backend = "hook"

[remote_hooks]
launch_cmd = %q
delete_cmd = %q
pause_cmd = %q
resume_cmd = %q
pause_after = "15m"
`, fx.launch, fx.del, fx.pause, fx.resume)
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(body), 0o644))
	return fx
}

// pauseWireServer is the fake remote agent-server the instance's
// remoteClient speaks to: alive answers up, cpu answers a fixed clock.
func pauseWireServer(t *testing.T) (*tabWireServer, *httptest.Server) {
	srv := newTabWireServer(t).
		route("/v1/agent/alive", map[string]any{"alive": true}).
		route("/v1/agent/cpu", map[string]any{"cpu_seconds": 1.0, "at_unix": time.Now().Unix(), "processes": 3}).
		route("/v1/health", map[string]any{"ok": true, "features": []string{TreeCPUFeature}})
	httpSrv := httptest.NewServer(srv.mux)
	t.Cleanup(httpSrv.Close)
	return srv, httpSrv
}

// launchStyleInstance is a launch_cmd-contract hook session: the provisioner
// recorded the endpoint at launch and owns no tunnel — rebind re-proves the
// endpoint. remoteClient rides the fixture's fake agent-server.
func (fx *pauseFixture) launchStyleInstance(t *testing.T, httpSrv *httptest.Server) *Instance {
	t.Helper()
	ep := &AgentServerEndpoint{URL: httpSrv.URL, Token: "test-token"}
	rc, err := newRemoteAgentClient(*ep, "pause-me")
	require.NoError(t, err)
	hp := &hookProvisioner{
		hooks: config.RemoteHooks{
			LaunchCmd: fx.launch, DeleteCmd: fx.del,
			PauseCmd: fx.pause, ResumeCmd: fx.resume,
		},
		spec:     ProvisionSpec{Title: "pause-me"},
		slug:     "pause-me",
		endpoint: ep,
	}
	return &Instance{
		Title:        "pause-me",
		Path:         fx.repo,
		backend:      &HookBackend{provisioner: hp},
		remoteClient: rc,
		liveness:     LiveReady,
		started:      true,
	}
}

// pausedFixtureInstance builds the smallest Instance whose storage projection
// carries a full worktree payload plus a Ready liveness. Pause is a
// hook-sandbox state, so callers stamp the stored row's BackendType "remote"
// (HookBackend.Type()) before reloading it: FromInstanceData then loads it
// through the inert sandbox branch. Reloaded as a local row it would instead
// go through Start(false) and re-spawn a tmux pane with no program, which
// tmux can retire before the attach check (#8331).
func pausedFixtureInstance(t *testing.T, title string) *Instance {
	t.Helper()
	repo := initTempGitRepo(t)
	gw, err := sessiongit.NewGitWorktreeFromStorage(repo, repo, title, "main", "", false, true)
	require.NoError(t, err)
	return &Instance{Title: title, Path: repo, gitWorktree: gw, liveness: LiveReady}
}

func TestPausedMarkerSurvivesStorageRoundTrip(t *testing.T) {
	inst := pausedFixtureInstance(t, "nap")
	inst.paused = &PausedData{Since: time.Now(), Reason: "idle for 15m"}
	inst.resuming = true // transition state must never be persisted
	stored := inst.ToInstanceData().ForStorage()
	require.NotNil(t, stored.Paused, "the pause marker is durable — a restart must keep the row paused")
	assert.False(t, stored.Resuming, "resuming is transition state — a reloaded row is simply paused")
	stored.BackendType = "remote" // HookBackend.Type(): the only backend that pauses
	restored, err := FromInstanceData(stored)
	require.NoError(t, err)
	assert.True(t, restored.IsPaused(), "a daemon restart keeps a paused session paused, not lost")
	assert.False(t, restored.IsResuming())
	snap := restored.PausedSnapshot()
	require.NotNil(t, snap)
	assert.Equal(t, "idle for 15m", snap.Reason)
}

func TestPausedRemoteRowReloadsPausedNotLost(t *testing.T) {
	// The sandbox-row load path forces every live remote record INERT+Lost for
	// the reattach sweep — but a PAUSED row must come back paused and
	// operational (#5571 W11): Lost is refused by the op guards BEFORE the
	// resume gate, so a paused row left Lost could never be woken, only
	// re-provisioned from origin — recovering a sandbox that still exists.
	pausedInst := pausedFixtureInstance(t, "nap")
	pausedInst.paused = &PausedData{Since: time.Now(), Reason: "idle for 15m"}
	pausedStored := pausedInst.ToInstanceData().ForStorage()
	pausedStored.BackendType = "remote" // HookBackend.Type()
	pausedRestored, err := FromInstanceData(pausedStored)
	require.NoError(t, err)
	assert.True(t, pausedRestored.IsPaused(), "a daemon restart keeps a paused session paused")
	assert.Equal(t, LiveReady, pausedRestored.GetLiveness(),
		"the recorded liveness stands — the resume gate must reach this row")

	// The marker is the discriminator: a live remote row still loads Lost for
	// the reattach sweep, unchanged.
	liveInst := pausedFixtureInstance(t, "awake")
	liveStored := liveInst.ToInstanceData().ForStorage()
	liveStored.BackendType = "remote"
	liveRestored, err := FromInstanceData(liveStored)
	require.NoError(t, err)
	assert.False(t, liveRestored.IsPaused())
	assert.Equal(t, LiveLost, liveRestored.GetLiveness(),
		"a live remote row still awaits reattach behind the Lost label")

	// A corrupt record — paused marker over a Lost liveness — is promoted to
	// the operational claim rather than stranded: resume_cmd is the honest
	// witness to whether the host still exists.
	corrupt := pausedStored
	corrupt.Liveness = LiveLost
	corruptRestored, err := FromInstanceData(corrupt)
	require.NoError(t, err)
	assert.True(t, corruptRestored.IsPaused())
	assert.Equal(t, LiveReady, corruptRestored.GetLiveness(),
		"paused over Lost promotes to the wakable claim")

	// Restart → full checkpoint → restart: the reloaded row is inert
	// (started=false), which is the exact shape the checkpoint's not-started
	// gate used to drop — the wholesale rewrite would erase the row and the
	// marker with it. The paused marker is durable retention, so the row
	// survives every checkpoint as paused.
	group := snapshotInstancesForCheckpoint([]*Instance{pausedRestored})
	require.Len(t, group.group, 1,
		"a full checkpoint retains the reloaded paused row")
	require.NotNil(t, group.group[0].Paused, "the marker survives the wholesale rewrite")
	reloaded, err := FromInstanceData(group.group[0])
	require.NoError(t, err)
	assert.True(t, reloaded.IsPaused(), "paused survives restart → checkpoint → restart")
	assert.Equal(t, LiveReady, reloaded.GetLiveness())
}

// The durable reconnect-owed flag survives a storage round-trip exactly: a
// row the daemon must re-arm the sweep for reloads with the flag set, and an
// ordinary idle pause reloads with it clear (so the startup reattach does not
// wake every persisted-paused row). ReconcilePaused must observe a change in
// the flag, or a loader-installed marker could silently keep a stale value.
func TestPausedReconnectOwedSurvivesStorageRoundTrip(t *testing.T) {
	inst := pausedFixtureInstance(t, "nap")
	inst.paused = &PausedData{Since: time.Now(), Reason: "idle for 15m", ReconnectOwed: true}
	stored := inst.ToInstanceData().ForStorage()
	require.NotNil(t, stored.Paused)
	assert.True(t, stored.Paused.ReconnectOwed, "the durable flag survives ForStorage")
	stored.BackendType = "remote"
	restored, err := FromInstanceData(stored)
	require.NoError(t, err)
	snap := restored.PausedSnapshot()
	require.NotNil(t, snap)
	assert.True(t, snap.ReconnectOwed, "the flag reloads so a restart re-arms the sweep")

	// ReconcilePaused detects a flag change (otherwise an in-memory marker
	// could keep a stale flag through a loader refresh).
	inst2 := pausedFixtureInstance(t, "nap2")
	inst2.paused = &PausedData{Since: time.Now(), Reason: "reconnecting to a host that was paused or stopped outside af", ReconnectOwed: true}
	persisted := &PausedData{Since: inst2.paused.Since, Reason: inst2.paused.Reason} // ReconnectOwed false
	assert.True(t, inst2.ReconcilePaused(persisted),
		"a flag flip is a real change the reconcile must observe")
	assert.False(t, inst2.paused.ReconnectOwed, "the loader-installed value wins")
	assert.False(t, inst2.ReconcilePaused(&PausedData{Since: inst2.paused.Since, Reason: inst2.paused.Reason}),
		"an identical marker (flag included) reports no change")
}

func TestSuspendForIdlePauseQuiescesThenRunsPauseCmd(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "exit 0")
	_, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)
	hooks := &config.RemoteHooks{PauseCmd: fx.pause}

	paused, err := inst.SuspendForIdlePause(hooks, 15*time.Minute, nil)
	require.NoError(t, err)
	require.True(t, paused)
	assert.True(t, fx.ran(t, "pause-ran.log"), "pause_cmd ran")
	assert.True(t, inst.IsPaused())
	inst.mu.RLock()
	rc := inst.remoteClient
	inst.mu.RUnlock()
	assert.Nil(t, rc, "the transport client was dropped by the quiesce")
	// The paused row's AgentServer is the dead-remote shape: its Kill runs the
	// recorded teardown — delete_cmd — rather than touching a transport.
	_, dead := inst.AgentServer().(*deadRemoteAgentServer)
	assert.True(t, dead, "a paused session's server is deadRemoteAgentServer so kill reaches delete_cmd")
}

func TestSuspendForIdlePauseClosesTunnelBeforePauseCmd(t *testing.T) {
	fx := newPauseFixture(t, "", "exit 0")
	_, httpSrv := pauseWireServer(t)

	// A provision_cmd-contract session: the inner sandboxProvisioner owns an
	// ssh tunnel, faked here by a real child in its own process group (the
	// group kill must never reach this test's own group).
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())
	child := newTunnelChild(cmd, nil)
	sp := &sandboxProvisioner{}
	sp.setTunnel(child)
	t.Cleanup(func() { killTunnel(child) })

	inst := fx.launchStyleInstance(t, httpSrv)
	inst.backend.(*HookBackend).sandbox = sp

	// pause_cmd asserts on the wire what it sees: the tunnel pid must already
	// be dead when the script runs — quiesce BEFORE pause_cmd is the contract.
	probe := fx.log("tunnel-probe.log")
	fx2 := newPauseFixture(t, fmt.Sprintf(
		`if kill -0 %d 2>/dev/null; then echo alive > '%s'; else echo dead > '%s'; fi`, cmd.Process.Pid, probe, probe),
		"exit 0")
	inst.Path = fx2.repo
	hooks := &config.RemoteHooks{PauseCmd: fx2.pause}

	paused, err := inst.SuspendForIdlePause(hooks, 15*time.Minute, nil)
	require.NoError(t, err)
	require.True(t, paused)
	out, err := os.ReadFile(probe)
	require.NoError(t, err)
	assert.Equal(t, "dead", strings.TrimSpace(string(out)),
		"the tunnel was closed before pause_cmd ran")
	assert.True(t, sp.paused, "the provisioner is latched paused until a resume lifts it")
}

func TestSuspendForIdlePauseFailureReconnects(t *testing.T) {
	fx := newPauseFixture(t, "exit 1", "exit 0")
	_, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)
	hooks := &config.RemoteHooks{PauseCmd: fx.pause, ResumeCmd: fx.resume}

	var persisted []InstanceData
	persist := func(i *Instance) error { persisted = append(persisted, i.ToInstanceData()); return nil }
	paused, err := inst.SuspendForIdlePause(hooks, 15*time.Minute, persist)
	require.Error(t, err)
	assert.False(t, paused)
	assert.Contains(t, err.Error(), "pause_cmd")
	assert.False(t, inst.IsPaused(), "a failed pause is a stayed-awake session, never a paused one")
	inst.mu.RLock()
	rc := inst.remoteClient
	inst.mu.RUnlock()
	assert.NotNil(t, rc, "the transport was rebuilt after the failed pause")
	assert.Equal(t, 1, fx.runCount(t, "resume-ran.log"),
		"resume_cmd runs after a failed pause — the provider may have suspended the host before its script failed")
	require.Len(t, persisted, 2, "the durable intent lands before pause_cmd and is cleared only after the host is reachable")
	assert.NotNil(t, persisted[0].Paused, "intent persisted before the destructive step")
	assert.False(t, persisted[0].Paused.ReconnectOwed, "a successful rebind clears the marker, so the durable flag is never stamped")
	assert.Nil(t, persisted[1].Paused, "marker-clear persisted after the transport was rebuilt")
}

// The half of the failed-pause contract the rebind-success branch does not
// cover: pause_cmd failed, resume_cmd confirmed the host awake, and the
// transport rebind failed too. The durable marker must stay (the host may have
// been suspended by the failed pause_cmd's child), and the failure must stamp
// ReconnectOwed so the daemon's reconnect sweep drives an idle session that
// would otherwise never generate the "next operation" the leave-the-marker
// branch assumed.
func TestSuspendForIdlePauseFailureWithFailedRebindStampsReconnectOwed(t *testing.T) {
	fx := newPauseFixture(t, "exit 1", "exit 0")
	_, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)
	hooks := &config.RemoteHooks{PauseCmd: fx.pause, ResumeCmd: fx.resume}

	var persisted []InstanceData
	persist := func(i *Instance) error { persisted = append(persisted, i.ToInstanceData()); return nil }
	// Close the endpoint so the post-resume rebind's alive probe fails: the
	// host is awake (resume_cmd succeeded) but the transport cannot rebuild.
	httpSrv.Close()

	paused, err := inst.SuspendForIdlePause(hooks, 15*time.Minute, persist)
	require.Error(t, err)
	assert.False(t, paused)
	assert.True(t, inst.IsPaused(), "the durable marker stays over the awake host")
	snap := inst.PausedSnapshot()
	require.NotNil(t, snap)
	assert.True(t, snap.ReconnectOwed, "a failed rebind over an awake host stamps the durable reconnect-owed flag")

	inst.mu.RLock()
	rc := inst.remoteClient
	inst.mu.RUnlock()
	assert.Nil(t, rc, "the transport could not be rebuilt")

	require.NotEmpty(t, persisted, "the marker was persisted")
	intent := persisted[0].Paused
	require.NotNil(t, intent, "intent persisted before the destructive step")
	assert.False(t, intent.ReconnectOwed, "the pre-failure marker carries the ordinary idle reason")
	last := persisted[len(persisted)-1].Paused
	require.NotNil(t, last, "the marker survived to disk after the failed rebind")
	assert.True(t, last.ReconnectOwed, "the reconnect-owed flag is durable")
	assert.Equal(t, 1, fx.runCount(t, "resume-ran.log"),
		"resume_cmd ran once to confirm the host before the failed rebind")
}

// A pause_cmd the timeout kills is dead only at the SCRIPT — a provider CLI
// it spawned survives in the group the runner made it lead, and left running
// it can still suspend the host after the recovery clears the marker. The
// failed-pause path kills that group before the compensating resume, the
// same freshness quiesceLaunchGroup relies on for launch_cmd.
func TestSuspendForIdlePauseQuiescesPauseDescendants(t *testing.T) {
	old := hookPauseTimeout
	hookPauseTimeout = 200 * time.Millisecond
	t.Cleanup(func() { hookPauseTimeout = old })

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	fx := newPauseFixture(t,
		fmt.Sprintf("sleep 60 & echo $! > %q\nsleep 60", pidFile),
		"exit 0")
	_, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)

	paused, err := inst.SuspendForIdlePause(&config.RemoteHooks{PauseCmd: fx.pause, ResumeCmd: fx.resume}, 15*time.Minute, nil)
	require.Error(t, err, "the wedged pause_cmd timed out")
	assert.False(t, paused)

	raw, rerr := os.ReadFile(pidFile)
	require.NoError(t, rerr, "the script spawned its detached child before the timeout")
	childPID, cerr := strconv.Atoi(strings.TrimSpace(string(raw)))
	require.NoError(t, cerr)
	require.Eventually(t, func() bool {
		return pidTerminated(childPID)
	}, 3*time.Second, 50*time.Millisecond,
		"the detached pause descendant survived — it could suspend the host after the marker cleared")
}

// pidTerminated reports the pid is gone OR already terminated: in Linux
// containers whose PID 1 never reaps adopted children, a killed descendant
// stays a zombie — signal-0 then still answers instead of ESRCH, even though
// the process is dead (state Z in /proc).
func pidTerminated(pid int) bool {
	if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return true
	}
	st, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	if i := bytes.LastIndexByte(st, ')'); i >= 0 && i+2 < len(st) {
		f := strings.Fields(string(st[i+2:]))
		if len(f) > 0 && f[0] == "Z" {
			return true
		}
	}
	return false
}

func TestSuspendForIdlePauseRefusesARecentContact(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "exit 0")
	_, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)
	inst.NoteExternalContact() // an op landed between the verdict and the gate

	paused, err := inst.SuspendForIdlePause(&config.RemoteHooks{PauseCmd: fx.pause}, 15*time.Minute, nil)
	require.NoError(t, err)
	assert.False(t, paused)
	assert.False(t, fx.ran(t, "pause-ran.log"), "no pause ran over a session an op just touched")
	inst.mu.RLock()
	rc := inst.remoteClient
	inst.mu.RUnlock()
	assert.NotNil(t, rc, "the transport was not quiesced for a refused pause")
}

func TestSuspendForIdlePauseRefusesLiveStreams(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "exit 0")
	_, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)

	// One open relay conn stands in for "a client is streaming a tab".
	c1, c2 := net.Pipe()
	defer c2.Close()
	srv := &remoteAgentServer{rc: inst.remoteClient}
	srv.relays = map[*trackedRelayConn]struct{}{{Conn: c1, owner: srv}: {}}
	inst.agentSrv = srv
	t.Cleanup(func() { c1.Close() })

	paused, err := inst.SuspendForIdlePause(&config.RemoteHooks{PauseCmd: fx.pause}, 15*time.Minute, nil)
	require.NoError(t, err)
	assert.False(t, paused, "an attached client blocks the pause")
	assert.False(t, fx.ran(t, "pause-ran.log"))
}

func TestEnsureRemoteAwakeResumesAPausedSessionOnce(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "exit 0")
	_, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)
	paused, err := inst.SuspendForIdlePause(&config.RemoteHooks{PauseCmd: fx.pause}, 15*time.Minute, nil)
	require.NoError(t, err)
	require.True(t, paused)

	require.NoError(t, inst.EnsureRemoteAwake(t.Context(), nil))
	assert.False(t, inst.IsPaused())
	assert.Equal(t, 1, fx.runCount(t, "resume-ran.log"), "resume_cmd ran exactly once")
	inst.mu.RLock()
	rc := inst.remoteClient
	inst.mu.RUnlock()
	assert.NotNil(t, rc, "the transport was rebound for the op to proceed")

	// A second op on the awake row is a no-op — resume_cmd must not re-run.
	require.NoError(t, inst.EnsureRemoteAwake(t.Context(), nil))
	assert.Equal(t, 1, fx.runCount(t, "resume-ran.log"))
}

func TestEnsureRemoteAwakeConcurrentResumesCoalesce(t *testing.T) {
	// resume_cmd takes a beat so the callers genuinely overlap mid-resume.
	fx := newPauseFixture(t, "exit 0", "sleep 0.3\nexit 0")
	_, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)
	paused, err := inst.SuspendForIdlePause(&config.RemoteHooks{PauseCmd: fx.pause}, 15*time.Minute, nil)
	require.NoError(t, err)
	require.True(t, paused)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for n := 0; n < 8; n++ {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- inst.EnsureRemoteAwake(t.Context(), nil) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, 1, fx.runCount(t, "resume-ran.log"),
		"concurrent resumes coalesce into one transition")
	assert.False(t, inst.IsPaused())
}

func TestEnsureRemoteAwakeWaitersShareAFailedResume(t *testing.T) {
	// resume_cmd spins on a release file then fails: the owner runs the ONE
	// transition while the waiters are provably parked on it — they must all
	// take that attempt's error, not queue their own ten-minute retries
	// behind the same provider outage.
	goFile := filepath.Join(t.TempDir(), "resume-go")
	fx := newPauseFixture(t, "exit 0",
		fmt.Sprintf("while [ ! -f %q ]; do sleep 0.05; done; exit 1", goFile))
	_, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)
	paused, err := inst.SuspendForIdlePause(&config.RemoteHooks{PauseCmd: fx.pause}, 15*time.Minute, nil)
	require.NoError(t, err)
	require.True(t, paused)

	done := make(chan error, 1)
	go func() { done <- inst.EnsureRemoteAwake(t.Context(), nil) }()
	require.Eventually(t, func() bool { return fx.ran(t, "resume-ran.log") },
		2*time.Second, 10*time.Millisecond, "the resume owner entered resume_cmd")
	var wg sync.WaitGroup
	errs := make(chan error, 7)
	for n := 0; n < 7; n++ {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- inst.EnsureRemoteAwake(t.Context(), nil) }()
	}
	// A beat for the waiters to reach their park on the gate, then release
	// the script — a parked waiter joins the in-flight attempt, and only an
	// op arriving after release claims a new one.
	time.Sleep(150 * time.Millisecond)
	require.NoError(t, os.WriteFile(goFile, []byte("go"), 0o644))
	require.Error(t, <-done)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.Error(t, err)
	}
	assert.Equal(t, 1, fx.runCount(t, "resume-ran.log"),
		"waiters share the failed resume's error rather than each running it")
	assert.True(t, inst.IsPaused(), "a failed resume keeps the marker — a later op may still retry")
}

func TestEnsureRemoteAwakeKilledMidResumeTearsTheHostDown(t *testing.T) {
	// resume_cmd spins on a release file so the kill provably lands
	// mid-resume: the kill's own teardown may have fired before the resume
	// brought the host back up — the resume must run it again rather than
	// leave the sandbox running unowned.
	goFile := filepath.Join(t.TempDir(), "resume-go")
	fx := newPauseFixture(t, "exit 0",
		fmt.Sprintf("while [ ! -f %q ]; do sleep 0.05; done; exit 0", goFile))
	_, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)
	paused, err := inst.SuspendForIdlePause(&config.RemoteHooks{PauseCmd: fx.pause}, 15*time.Minute, nil)
	require.NoError(t, err)
	require.True(t, paused)

	var toreDown atomic.Int32
	inst.mu.Lock()
	inst.runtimeTeardown = func() error { toreDown.Add(1); return nil }
	inst.mu.Unlock()

	done := make(chan error, 1)
	go func() { done <- inst.EnsureRemoteAwake(t.Context(), nil) }()
	require.Eventually(t, func() bool { return fx.ran(t, "resume-ran.log") },
		2*time.Second, 10*time.Millisecond, "the resume owner entered resume_cmd")

	// The kill: tombstone plus whatever teardown it committed before the
	// resume answered. The resume must close what it brought back.
	inst.MarkUserKilled()
	require.NoError(t, os.WriteFile(goFile, []byte("go"), 0o644))

	err = <-done
	require.Error(t, err)
	assert.Contains(t, err.Error(), "killed")
	assert.Equal(t, int32(1), toreDown.Load(),
		"the resumed host's delete_cmd teardown ran again — no sandbox left running unowned")
}

func TestEnsureRemoteAwakeKilledResumeTearsDownEvenWhenRebindFails(t *testing.T) {
	// The rebind CANNOT succeed for the killed row — the sandbox reattach
	// refuses userKilled and the endpoint is dead — so the compensation
	// cannot ride only the success path: a provider wake that finished
	// after the kill's delete_cmd would leave the revived sandbox running
	// unowned. resume_cmd spins on a release file so the kill and the
	// endpoint's death provably land mid-resume.
	goFile := filepath.Join(t.TempDir(), "resume-go")
	fx := newPauseFixture(t, "exit 0",
		fmt.Sprintf("while [ ! -f %q ]; do sleep 0.05; done; exit 0", goFile))
	_, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)
	paused, err := inst.SuspendForIdlePause(&config.RemoteHooks{PauseCmd: fx.pause, ResumeCmd: fx.resume}, 15*time.Minute, nil)
	require.NoError(t, err)
	require.True(t, paused)

	var toreDown atomic.Int32
	inst.mu.Lock()
	inst.runtimeTeardown = func() error { toreDown.Add(1); return nil }
	inst.mu.Unlock()

	done := make(chan error, 1)
	go func() { done <- inst.EnsureRemoteAwake(t.Context(), nil) }()
	require.Eventually(t, func() bool { return fx.ran(t, "resume-ran.log") },
		2*time.Second, 10*time.Millisecond, "the resume owner entered resume_cmd")

	// The kill lands AND the endpoint dies before the wake finishes — the
	// rebind can only fail from here, yet the revived host must still be
	// torn down.
	inst.MarkUserKilled()
	httpSrv.Close()
	require.NoError(t, os.WriteFile(goFile, []byte("go"), 0o644))

	err = <-done
	require.Error(t, err)
	assert.Contains(t, err.Error(), "killed")
	assert.Equal(t, int32(1), toreDown.Load(),
		"the compensating teardown ran despite the failed rebind — no revived host left over a deleted row")
}

func TestSuspendForIdlePauseKillDuringRecoveryTearsDownTheRecoveredHost(t *testing.T) {
	// Codex on the failed-pause recovery arm: it runs resume_cmd + rebind
	// DIRECTLY, bypassing resumeRemote's kill-tombstone compensation — a kill
	// landing there may have already deleted the host while it was still
	// suspended, and the recovery's wake then revives a sandbox whose row is
	// gone. The arm must drop the reap latch and tear down again, the same
	// compensation a mid-resume kill gets.
	goFile := filepath.Join(t.TempDir(), "recovery-go")
	fx := newPauseFixture(t, "exit 1",
		fmt.Sprintf("while [ ! -f %q ]; do sleep 0.05; done; exit 0", goFile))
	_, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)
	// The REAL hook reap is the teardown here — the latch is the thing under
	// test: the first delete's answer must not be replayed for the second.
	// launchStarted makes the provisioner's reap actually run delete_cmd,
	// matching a live provisioned session.
	hp := inst.hookProvisioner()
	hp.launchStarted = true
	inst.mu.Lock()
	inst.runtimeTeardown = hp.reap
	inst.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		_, err := inst.SuspendForIdlePause(&config.RemoteHooks{PauseCmd: fx.pause, ResumeCmd: fx.resume}, 15*time.Minute, nil)
		done <- err
	}()
	require.Eventually(t, func() bool { return fx.ran(t, "resume-ran.log") },
		2*time.Second, 10*time.Millisecond, "the recovery arm entered resume_cmd")

	// The kill: its own teardown fired while the host was still suspended
	// (the recovery's resume_cmd is still spinning), and the row is
	// tombstoned. The first delete's answer is latched — without the unlatch
	// the compensating teardown would replay it and never reach the provider.
	require.NoError(t, hp.reap())
	require.Equal(t, 1, fx.runCount(t, "delete-ran.log"))
	inst.MarkUserKilled()
	require.NoError(t, os.WriteFile(goFile, []byte("go"), 0o644))

	err := <-done
	require.Error(t, err)
	assert.Contains(t, err.Error(), "killed")
	assert.Equal(t, 2, fx.runCount(t, "delete-ran.log"),
		"the compensating teardown re-ran delete_cmd — the revived host is never left running over a deleted row")
}

func TestSuspendForIdlePauseRefusesWhenTheMarkerCannotPersist(t *testing.T) {
	// A pause whose durable marker cannot be written is REFUSED, not run and
	// undone: the marker is the only thing keeping a suspended host
	// resumable across a daemon death, so the transport is never cut and
	// pause_cmd never runs when the write fails.
	fx := newPauseFixture(t, "exit 0", "exit 0")
	_, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)

	persist := func(*Instance) error { return errors.New("disk full") }
	paused, err := inst.SuspendForIdlePause(&config.RemoteHooks{PauseCmd: fx.pause, ResumeCmd: fx.resume}, 15*time.Minute, persist)
	require.Error(t, err)
	assert.False(t, paused)
	assert.False(t, inst.IsPaused(), "the refused suspend installs no marker")
	assert.Equal(t, 0, fx.runCount(t, "pause-ran.log"),
		"pause_cmd never ran — the refusal precedes every destructive step")
	assert.Equal(t, 0, fx.runCount(t, "resume-ran.log"), "nothing was suspended, so nothing needed undoing")
	inst.mu.RLock()
	rc := inst.remoteClient
	inst.mu.RUnlock()
	assert.NotNil(t, rc, "the transport was never cut")
}

func TestSuspendForIdlePausePersistsTheIntentBeforePauseCmd(t *testing.T) {
	// The lifecycle P1: a daemon death anywhere in quiesce or pause_cmd must
	// reload a PAUSED row — the marker is persisted while the transport is
	// still up, so the suspended host can never read as never-provisioned
	// and license an automatic reap. pause_cmd spins on a release file so
	// the checkpoint provably lands mid-script: without the reorder the
	// persist would fire only after the script exits and this capture would
	// time out.
	release := filepath.Join(t.TempDir(), "pause-release")
	fx := newPauseFixture(t,
		fmt.Sprintf("while [ ! -f %q ]; do sleep 0.05; done; exit 0", release), "exit 0")
	_, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)
	// The reloaded half needs the row's worktree to restore — attach a real
	// one before the suspend so the captured checkpoint carries it.
	gw, gerr := sessiongit.NewGitWorktreeFromStorage(fx.repo, fx.repo, "pause-me", "main", "", false, true)
	require.NoError(t, gerr)
	inst.gitWorktree = gw

	durable := make(chan InstanceData, 1)
	persist := func(i *Instance) error {
		durable <- i.ToInstanceData()
		return nil
	}
	done := make(chan struct{})
	var paused bool
	var err error
	go func() {
		defer close(done)
		paused, err = inst.SuspendForIdlePause(&config.RemoteHooks{PauseCmd: fx.pause, ResumeCmd: fx.resume}, 15*time.Minute, persist)
	}()

	var data InstanceData
	select {
	case data = <-durable:
		require.NotNil(t, data.Paused, "the durable intent must exist while pause_cmd is still running")
		assert.False(t, data.Paused.Since.IsZero())
	case <-time.After(5 * time.Second):
		t.Fatal("no checkpoint landed while pause_cmd was still running — the marker is not durable before the destructive step")
	}
	require.NoError(t, os.WriteFile(release, []byte("go"), 0o644))
	<-done
	require.NoError(t, err)
	require.True(t, paused)

	// The restart half of the contract: the captured row reloads paused —
	// resumable through the ordinary gate, never a probeAbsent reap.
	reloaded, rerr := FromInstanceData(data)
	require.NoError(t, rerr)
	require.True(t, reloaded.IsPaused(), "a mid-suspend crash reloads paused, never lost")
}

func TestEnsureRemoteAwakeResumeTimeoutIsActionable(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "resume-child.pid")
	fx := newPauseFixture(t, "exit 0", fmt.Sprintf("sleep 60 & echo $! > %q\nsleep 60", pidFile))
	_, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)
	paused, err := inst.SuspendForIdlePause(&config.RemoteHooks{PauseCmd: fx.pause}, 15*time.Minute, nil)
	require.NoError(t, err)
	require.True(t, paused)

	old := hookResumeTimeout
	hookResumeTimeout = 150 * time.Millisecond
	t.Cleanup(func() { hookResumeTimeout = old })

	err = inst.EnsureRemoteAwake(t.Context(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resume_cmd", "the error names what failed")
	assert.Contains(t, err.Error(), "stays paused", "the error says what state the session is in")
	assert.Contains(t, err.Error(), "retry", "the error says what to do")
	assert.True(t, inst.IsPaused(), "a failed resume keeps the marker so the next op retries")

	// The timed-out script's detached provider child must not survive the
	// released transition — it could overlap the next retry's resume_cmd or
	// finish a wake after a kill deleted the row.
	raw, rerr := os.ReadFile(pidFile)
	require.NoError(t, rerr, "the script spawned its detached child before the timeout")
	childPID, cerr := strconv.Atoi(strings.TrimSpace(string(raw)))
	require.NoError(t, cerr)
	require.Eventually(t, func() bool {
		return pidTerminated(childPID)
	}, 3*time.Second, 50*time.Millisecond,
		"the detached resume descendant survived the failed transition")
}

func TestKillOnAPausedSessionRunsOnlyDeleteCmd(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "exit 0")
	_, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)
	paused, err := inst.SuspendForIdlePause(&config.RemoteHooks{PauseCmd: fx.pause}, 15*time.Minute, nil)
	require.NoError(t, err)
	require.True(t, paused)

	// The paused row's teardown is the hook's delete_cmd path — the same
	// closure a live row's kill would run — never a resume first.
	var toreDown int
	inst.mu.Lock()
	inst.runtimeTeardown = func() error {
		toreDown++
		// the real teardown is hp.reap → delete_cmd; emulate its log line.
		return nil
	}
	inst.mu.Unlock()
	require.NoError(t, inst.AgentServer().Kill(false))
	assert.Equal(t, 1, toreDown)
	assert.False(t, fx.ran(t, "resume-ran.log"), "kill never wakes a paused session")
}

func TestEnsureRemoteAwakeStampsContactOnTheAwakePath(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "exit 0")
	_, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)
	assert.True(t, inst.LastExternalContact().IsZero())
	require.NoError(t, inst.EnsureRemoteAwake(t.Context(), nil))
	assert.WithinDuration(t, time.Now(), inst.LastExternalContact(), 30*time.Second,
		"every gated op stamps the contact that keeps the session out of the idle window")
}

func TestRemoteTreeCPUSamplesTheAgentServer(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "exit 0")
	srv, httpSrv := pauseWireServer(t)
	inst := fx.launchStyleInstance(t, httpSrv)

	reading, err := inst.RemoteTreeCPU()
	require.NoError(t, err)
	assert.Equal(t, 1.0, reading.CPUSeconds)
	assert.Equal(t, 3, reading.Processes)
	assert.Equal(t, http.MethodPost, srv.methods["/v1/agent/cpu"],
		"the CPU probe rides the POST control envelope")

	// A row with no remote client cannot measure — and unknown never pauses.
	inst.mu.Lock()
	inst.remoteClient = nil
	inst.mu.Unlock()
	_, err = inst.RemoteTreeCPU()
	assert.Error(t, err)
}
