package daemon

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// The idle-pause evaluator (#5571 W11): the conjunctive idle verdict must hold
// CONTINUOUSLY for pause_after, measured against a real repo config, a real
// (httptest) agent-server, and a real pause_cmd script — never by mocking the
// legs themselves. nowFunc is the time seam the window math reads.

// idlePauseFixture is a hook repo: git checkout + .agent-factory/config.toml
// declaring remote_hooks with pause/resume scripts that log into dir.
type idlePauseFixture struct {
	dir    string
	repo   string
	repoID string
	pause  string
	resume string
}

func (fx *idlePauseFixture) log(name string) string { return filepath.Join(fx.dir, name) }

func (fx *idlePauseFixture) ran(t *testing.T, name string) bool {
	t.Helper()
	_, err := os.Stat(fx.log(name))
	return err == nil
}

func newIdlePauseFixture(t *testing.T, pauseAfter, pauseBody, resumeBody string) *idlePauseFixture {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", filepath.Join(testguard.CanonicalTempDir(t), "af-home"))
	require.NoError(t, config.SaveConfig(config.DefaultConfig()))
	repo := setupControlRepo(t)
	project, err := config.RegisterProject(repo)
	require.NoError(t, err)
	dir := t.TempDir()
	fx := &idlePauseFixture{
		dir:    dir,
		repo:   repo,
		repoID: project.ID,
		pause:  filepath.Join(dir, "pause.sh"),
		resume: filepath.Join(dir, "resume.sh"),
	}
	launch := filepath.Join(dir, "launch.sh")
	del := filepath.Join(dir, "delete.sh")
	writePauseScript(t, launch, `echo '{"url":"http://127.0.0.1:1","token":"t"}'`)
	writePauseScript(t, del, fmt.Sprintf(`echo "$name" >> '%s'`, fx.log("delete-ran.log")))
	writePauseScript(t, fx.pause, fmt.Sprintf(`echo "$name" >> '%s'
%s`, fx.log("pause-ran.log"), pauseBody))
	writePauseScript(t, fx.resume, fmt.Sprintf(`echo "$name" >> '%s'
%s`, fx.log("resume-ran.log"), resumeBody))

	cfgDir := filepath.Join(repo, config.InRepoConfigDirName)
	require.NoError(t, os.MkdirAll(cfgDir, 0o755))
	body := fmt.Sprintf(`backend = "hook"

[remote_hooks]
launch_cmd = %q
delete_cmd = %q
pause_cmd = %q
resume_cmd = %q
pause_after = %q
`, launch, del, fx.pause, fx.resume, pauseAfter)
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, config.TomlConfigFileName), []byte(body), 0o644))
	return fx
}

// writePauseScript emits an executable that accepts --name <slug> like every
// hook script, then runs body.
func writePauseScript(t *testing.T, path, body string) {
	t.Helper()
	const preamble = `#!/usr/bin/env bash
name=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --name) name="$2"; shift 2;;
    *) shift;;
  esac
done
`
	require.NoError(t, os.WriteFile(path, []byte(preamble+body), 0o755))
}

// cpuScriptServer is the session's agent-server: /v1/agent/cpu answers the
// scripted cumulative-clock readings in order (repeating the last), /v1/agent
// /alive answers up, and /v1/agent/preview answers the scripted pane content
// the awaiting-input leg reads (#8317). Reading the tree's clock from the
// SERVER's own at_unix means two samples never depend on clock agreement
// between af and the host.
type cpuScriptServer struct {
	readings []map[string]any
	calls    atomic.Int32
	srv      *httptest.Server
	alive    atomic.Int32
	pane     atomic.Value // string — the scripted agent-pane content
}

func newCPUScriptServer(t *testing.T, readings []map[string]any) *cpuScriptServer {
	c := &cpuScriptServer{readings: readings}
	c.pane.Store("")
	mux := http.NewServeMux()
	// nil readings means NO /v1/agent/cpu route at all — the unknown-CPU
	// contract's honest shape (an old agent-server lacks it), not a scripted
	// error. Registering the pattern unconditionally and re-registering in the
	// test panics on the duplicate pattern instead.
	if readings != nil {
		mux.HandleFunc("/v1/agent/cpu", func(w http.ResponseWriter, r *http.Request) {
			n := int(c.calls.Add(1)) - 1
			if n >= len(c.readings) {
				n = len(c.readings) - 1
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": c.readings[n], "error": nil})
		})
	}
	mux.HandleFunc("/v1/agent/preview", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		pane, _ := c.pane.Load().(string)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"content": pane}, "error": nil})
	})
	mux.HandleFunc("/v1/agent/alive", func(w http.ResponseWriter, r *http.Request) {
		c.alive.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"alive": true}, "error": nil})
	})
	mux.HandleFunc("/v1/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"ok": true, "features": []string{session.TreeCPUFeature}}, "error": nil})
	})
	c.srv = httptest.NewServer(mux)
	t.Cleanup(c.srv.Close)
	return c
}

// hookInstance builds a hook-backend session whose transport is wired to srv.
// The provision factory stands in for launch_cmd: an inert HookBackend plus
// the endpoint and a counting teardown, exactly the shape a provision returns.
func (fx *idlePauseFixture) hookInstance(t *testing.T, srv *cpuScriptServer, title string) *session.Instance {
	t.Helper()
	restore := session.SetProvisionResultFactoryForTest(func(opts session.InstanceOptions, absPath string, kind session.BackendKind) (session.ProvisionResult, error) {
		return session.ProvisionResult{
			Backend:  &session.HookBackend{},
			Endpoint: &session.AgentServerEndpoint{URL: srv.srv.URL, Token: "test-token"},
			Teardown: func() error { return nil },
		}, nil
	})
	t.Cleanup(restore)
	inst, err := session.NewInstance(session.InstanceOptions{
		Title:   title,
		Path:    fx.repo,
		Program: "claude",
		Backend: session.BackendHook,
	})
	require.NoError(t, err)
	return inst
}

// seedStorage writes inst's row to the repo's instances.json so the suspend's
// targeted persistInstanceData lands on a real record.
func (fx *idlePauseFixture) seedStorage(t *testing.T, inst *session.Instance) {
	t.Helper()
	raw, err := json.Marshal([]session.InstanceData{inst.ToInstanceData().ForStorage()})
	require.NoError(t, err)
	require.NoError(t, config.SaveRepoInstances(fx.repoID, raw))
}

// evalOnce runs one evaluator pass over the instance (synchronously — the
// production pass is a goroutine off the status tick; the legs are identical).
func (fx *idlePauseFixture) evalOnce(m *Manager, inst *session.Instance) {
	m.evaluateIdlePause(fx.repoID, inst, inspectRepoConfigForDefault)
}

func cpuReading(seconds float64, at time.Time) map[string]any {
	return map[string]any{"cpu_seconds": seconds, "at_unix": at.Unix(), "processes": 4}
}

func TestIdlePauseEvaluatorNeverPausesAWorkingAgent(t *testing.T) {
	fx := newIdlePauseFixture(t, "50ms", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, []map[string]any{cpuReading(10, time.Now())})
	inst := fx.hookInstance(t, srv, "worker")
	inst.SetStatusForTest(session.Running) // agent mid-turn — the #1 never-pause
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{}}

	for n := 0; n < 4; n++ {
		fx.evalOnce(m, inst)
		time.Sleep(20 * time.Millisecond)
	}
	assert.False(t, inst.IsPaused())
	assert.False(t, fx.ran(t, "pause-ran.log"))
	_, have := idlePauseEvidenceMap.Load(inst)
	assert.False(t, have, "a working agent never opens an idle window")
}

func TestIdlePauseEvaluatorUnknownCPUNeverPauses(t *testing.T) {
	fx := newIdlePauseFixture(t, "50ms", "exit 0", "exit 0")
	// The agent-server does not serve /v1/agent/cpu — the probe errors, and an
	// unmeasurable tree is never a quiet one.
	srv := newCPUScriptServer(t, nil)
	inst := fx.hookInstance(t, srv, "mystery")
	inst.SetStatusForTest(session.Ready)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{}}

	for n := 0; n < 4; n++ {
		fx.evalOnce(m, inst)
		time.Sleep(20 * time.Millisecond)
	}
	assert.False(t, inst.IsPaused())
	assert.False(t, fx.ran(t, "pause-ran.log"))
	_, have := idlePauseEvidenceMap.Load(inst)
	assert.False(t, have, "an unmeasurable tree opens no window")
}

func TestIdlePauseEvaluatorBusyTreeBlocksThePause(t *testing.T) {
	fx := newIdlePauseFixture(t, "60ms", "exit 0", "exit 0")
	base := time.Now().Add(-time.Minute)
	// Two samples across the window: the clock advanced 60s of CPU in 2s of
	// wall — a tree running a build flat out. at_unix carries whole seconds,
	// so the samples must be at least a second apart for a nonzero span.
	srv := newCPUScriptServer(t, []map[string]any{
		cpuReading(100, base),
		cpuReading(160, base.Add(2*time.Second)),
	})
	inst := fx.hookInstance(t, srv, "builder")
	inst.SetStatusForTest(session.Ready)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{}}

	fx.evalOnce(m, inst) // opens the window on reading 1
	time.Sleep(80 * time.Millisecond)
	fx.evalOnce(m, inst) // window closes on reading 2 — the rate is enormous
	assert.False(t, inst.IsPaused())
	assert.False(t, fx.ran(t, "pause-ran.log"))
	_, have := idlePauseEvidenceMap.Load(inst)
	assert.False(t, have, "a busy tree resets the window, it does not pause")
}

// The claude awaiting-input frame: composer live, a finished-turn summary
// above it and no "esc to interrupt" below — what AwaitingInputContent
// accepts as positive between-turns evidence (#8317).
const claudeIdlePane = "✻ Baked for 10m 46s · done 10:54 PM\n" +
	"────────────────────────────────────────\n" +
	"❯ \n" +
	"────────────────────────────────────────\n" +
	"  ⏵⏵ bypass permissions on (shift+tab to cycle) · ← 2 agents\n"

func (fx *idlePauseFixture) agentTab(inst *session.Instance) {
	inst.Tabs = []*session.Tab{{ID: "tab-agent", Name: "agent", Kind: session.TabKindAgent}}
}

func TestIdlePauseEvaluatorSuspendsAfterTheWindow(t *testing.T) {
	fx := newIdlePauseFixture(t, "60ms", "exit 0", "exit 0")
	base := time.Now().Add(-time.Minute)
	// The tree's clock barely moved across the window — a genuinely idle host.
	// at_unix carries whole seconds, so the samples must be at least a second
	// apart for a nonzero span.
	srv := newCPUScriptServer(t, []map[string]any{
		cpuReading(100, base),
		cpuReading(100.0005, base.Add(2*time.Second)),
	})
	srv.pane.Store(claudeIdlePane)
	inst := fx.hookInstance(t, srv, "sleeper")
	fx.agentTab(inst)
	inst.SetStatusForTest(session.Ready)
	fx.seedStorage(t, inst)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{}}

	fx.evalOnce(m, inst) // opens the window
	assert.False(t, inst.IsPaused())
	time.Sleep(80 * time.Millisecond)
	fx.evalOnce(m, inst) // window closes — suspend is admitted

	m.backgroundMutationWG.Wait() // the suspend is a background mutation
	assert.True(t, inst.IsPaused(), "the idle session was paused after the window")
	assert.True(t, fx.ran(t, "pause-ran.log"), "pause_cmd ran")
	assert.False(t, fx.ran(t, "resume-ran.log"))
	// The durable marker made it to the repo's instances.json.
	raw, err := config.LoadRepoInstances(fx.repoID)
	require.NoError(t, err)
	var rows []session.InstanceData
	require.NoError(t, json.Unmarshal(raw, &rows))
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].Paused, "the pause marker survives the checkpoint")
}

// #8317: a remote claude was reported idle 20s into a running tool call while
// its pane still showed the in-turn chrome. The LiveReady leg can be fooled —
// the suspend-time pane read must not be: a pane that cannot positively show
// the between-turns frame refuses the pause, matcher-covered agent or not.
func TestIdlePauseEvaluatorNeverPausesAMidTurnClaude(t *testing.T) {
	fx := newIdlePauseFixture(t, "60ms", "exit 0", "exit 0")
	base := time.Now().Add(-time.Minute)
	srv := newCPUScriptServer(t, []map[string]any{
		cpuReading(100, base),
		cpuReading(100.0005, base.Add(2*time.Second)),
	})
	// The pane as #8317 observed it: spinner row above the composer,
	// "esc to interrupt" in the footer — a turn in flight.
	srv.pane.Store("✻ Flibbertigibbeting… (23s · ↓ 625 tokens)\n" +
		"────────────────────────────────────────\n" +
		"❯ \n" +
		"────────────────────────────────────────\n" +
		"  ⏵⏵ bypass permissions on (shift+tab to cycle) · esc to interrupt · ← 2 agents\n")
	inst := fx.hookInstance(t, srv, "midturn")
	fx.agentTab(inst)
	inst.SetStatusForTest(session.Ready) // the misread: Ready while a tool runs
	fx.seedStorage(t, inst)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{}}

	fx.evalOnce(m, inst)
	time.Sleep(80 * time.Millisecond)
	fx.evalOnce(m, inst)

	m.backgroundMutationWG.Wait()
	assert.False(t, inst.IsPaused(), "a pane still showing in-turn chrome must refuse the pause")
	assert.False(t, fx.ran(t, "pause-ran.log"))
	_, have := idlePauseEvidenceMap.Load(inst)
	assert.False(t, have, "the awaiting-input leg resets the window")
}

// The CPU-quiet variant of the same gap: a tool call that burns nothing
// (sleep, a held network wait) leaves the rate under threshold — but the
// process it spawned is a member the window-open baseline never had.
func TestIdlePauseEvaluatorNeverPausesOnTreeGrowth(t *testing.T) {
	fx := newIdlePauseFixture(t, "60ms", "exit 0", "exit 0")
	base := time.Now().Add(-time.Minute)
	srv := newCPUScriptServer(t, []map[string]any{
		{"cpu_seconds": 100, "at_unix": base.Unix(), "processes": 2,
			"members": []map[string]any{
				{"pid": 10, "comm": "node", "cpu_seconds": 60},
				{"pid": 11, "comm": "sh", "cpu_seconds": 40},
			}},
		{"cpu_seconds": 100.0005, "at_unix": base.Add(2 * time.Second).Unix(), "processes": 3,
			"members": []map[string]any{
				{"pid": 10, "comm": "node", "cpu_seconds": 60},
				{"pid": 11, "comm": "sh", "cpu_seconds": 40},
				{"pid": 42, "comm": "sleep", "cpu_seconds": 0},
			}},
	})
	srv.pane.Store(claudeIdlePane)
	inst := fx.hookInstance(t, srv, "quiet-tool")
	fx.agentTab(inst)
	inst.SetStatusForTest(session.Ready)
	fx.seedStorage(t, inst)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{}}

	fx.evalOnce(m, inst) // opens the window on the 2-process baseline
	time.Sleep(80 * time.Millisecond)
	fx.evalOnce(m, inst) // sleep(pid 42) is a member the baseline never had

	m.backgroundMutationWG.Wait()
	assert.False(t, inst.IsPaused(), "a tree that gained a process inside the window is not quiescent")
	assert.False(t, fx.ran(t, "pause-ran.log"))
	_, have := idlePauseEvidenceMap.Load(inst)
	assert.False(t, have, "the tree-composition leg resets the window")
}

func TestIdlePauseEvaluatorResetsOnAFlicker(t *testing.T) {
	fx := newIdlePauseFixture(t, "80ms", "exit 0", "exit 0")
	base := time.Now().Add(-time.Minute)
	srv := newCPUScriptServer(t, []map[string]any{cpuReading(100, base)})
	inst := fx.hookInstance(t, srv, "flicker")
	inst.SetStatusForTest(session.Ready)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{}}

	fx.evalOnce(m, inst) // opens the window
	_, have := idlePauseEvidenceMap.Load(inst)
	require.True(t, have, "the window opened")

	// An op lands mid-window — the no-contact leg fails and the window dies.
	inst.NoteExternalContact()
	fx.evalOnce(m, inst)
	_, have = idlePauseEvidenceMap.Load(inst)
	assert.False(t, have, "a fresh op contact resets the window")
	time.Sleep(100 * time.Millisecond)
	fx.evalOnce(m, inst)
	assert.False(t, inst.IsPaused(), "the window restarted — the stale verdict did not fire")
}

// A busy session loses a fresh window tick after tick, which logs nothing; one
// that looked idle for a while and then did not pause says why (#8893).
func TestIdlePauseResetIsLoggedOnlyForAnOldWindow(t *testing.T) {
	fx := newIdlePauseFixture(t, "1h", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, []map[string]any{cpuReading(100, time.Now())})
	inst := fx.hookInstance(t, srv, "reset-log")
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{}}
	info := captureInfo(t)
	inst.SetStatusForTest(session.Running) // the leg that resets the window

	open := func(ago time.Duration) {
		idlePauseEvidenceMap.Store(inst, idlePauseEvidence{observedAt: nowFunc().Add(-ago)})
		fx.evalOnce(m, inst)
		_, have := idlePauseEvidenceMap.Load(inst)
		require.False(t, have, "the reset happens either way")
	}
	open(10 * time.Second)
	assert.NotContains(t, info.String(), "idle-pause window reset")
	open(2 * idlePauseResetLogAfter)
	assert.Contains(t, info.String(), "idle-pause window reset — agent not idle")
}

func TestIdlePauseEvaluatorSkipsPausedAndTransitioningRows(t *testing.T) {
	fx := newIdlePauseFixture(t, "50ms", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, nil)
	inst := fx.hookInstance(t, srv, "already")
	inst.SetStatusForTest(session.Ready)
	inst.ReconcilePaused(&session.PausedData{Since: time.Now(), Reason: "idle for 15m"})
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{}}

	fx.evalOnce(m, inst)
	assert.True(t, inst.IsPaused())
	assert.False(t, fx.ran(t, "pause-ran.log"), "a paused row is never re-paused")
	assert.Equal(t, int32(0), srv.calls.Load(), "a paused row is never probed for CPU")
}

func TestIdlePauseEvaluatorSkipsNonHookBackends(t *testing.T) {
	fx := newIdlePauseFixture(t, "50ms", "exit 0", "exit 0")
	inst := &session.Instance{Title: "local", Path: fx.repo}
	inst.SetStatusForTest(session.Ready)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{}}

	fx.evalOnce(m, inst)
	assert.False(t, inst.IsPaused())
	_, have := idlePauseEvidenceMap.Load(inst)
	assert.False(t, have, "the evaluator is scoped to hook-provisioned sessions")
}

func TestIdlePauseEvaluatorSkipsATaskRun(t *testing.T) {
	fx := newIdlePauseFixture(t, "50ms", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, nil)
	inst := fx.hookInstance(t, srv, "tasked")
	inst.SetStatusForTest(session.Ready)
	inst.ReconcileTaskRunState(true, false, false)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{}}

	for n := 0; n < 3; n++ {
		fx.evalOnce(m, inst)
	}
	assert.False(t, inst.IsPaused(), "a mid-task-run session is not lifecycle-idle")
	_, have := idlePauseEvidenceMap.Load(inst)
	assert.False(t, have)
}

// A kill committed while a background resume waits on resume_cmd owns the
// row: the wake must never republish the deleted row over session.updated
// (a thin client would upsert it back), never rewrite the row's record, and
// never report the resume as success — running delete_cmd still wins.
func TestEnsureRemoteAwakeKillMidResumeNeverRepublishes(t *testing.T) {
	goFile := filepath.Join(t.TempDir(), "resume-go")
	fx := newIdlePauseFixture(t, "60ms", "exit 0",
		fmt.Sprintf("while [ ! -f %q ]; do sleep 0.05; done; exit 0", goFile))
	srv := newCPUScriptServer(t, nil)
	inst := fx.hookInstance(t, srv, "ghost")
	inst.SetStatusForTest(session.Ready)
	inst.ReconcilePaused(&session.PausedData{Since: time.Now(), Reason: "idle for 15m"})
	fx.seedStorage(t, inst)
	key := daemonInstanceKey(fx.repoID, inst.Title)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{key: inst}, events: newEventsHub()}
	subID, evCh := m.events.subscribe()
	t.Cleanup(func() { m.events.unsubscribe(subID) })

	done := make(chan error, 1)
	go func() { done <- m.ensureRemoteAwake(fx.repoID, inst) }()
	require.Eventually(t, func() bool { return fx.ran(t, "resume-ran.log") },
		2*time.Second, 10*time.Millisecond, "the background resume entered resume_cmd")

	// The kill: tombstone, registry removal — what a real kill commits before
	// it announces session.killed.
	inst.MarkUserKilled()
	m.mu.Lock()
	delete(m.instances, key)
	m.mu.Unlock()
	require.NoError(t, os.WriteFile(goFile, []byte("go"), 0o644))

	require.Error(t, <-done, "a resume that outlived its row reports the kill, not a success")
	// Drain the hub: nothing for this row may have been published.
	resurrected := false
	drain := time.After(300 * time.Millisecond)
drainLoop:
	for {
		select {
		case ev := <-evCh:
			var peek map[string]any
			if json.Unmarshal(ev.Data, &peek) == nil {
				if title, _ := peek["title"].(string); title == "ghost" {
					resurrected = true
					break drainLoop
				}
			}
		case <-drain:
			break drainLoop
		}
	}
	assert.False(t, resurrected, "session.updated resurrected the killed row")
	// And the row's record was not rewritten underneath the delete.
	raw, err := config.LoadRepoInstances(fx.repoID)
	require.NoError(t, err)
	var rows []session.InstanceData
	require.NoError(t, json.Unmarshal(raw, &rows))
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].Paused, "the stored row kept its pause marker — no unpaused ghost was written")
}

func TestStatusSweepShortCircuitsAPausedRow(t *testing.T) {
	fx := newIdlePauseFixture(t, "50ms", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, nil)
	inst := fx.hookInstance(t, srv, "asleep")
	inst.SetStatusForTest(session.Ready)
	inst.ReconcilePaused(&session.PausedData{Since: time.Now(), Reason: "idle for 15m"})
	key := daemonInstanceKey(fx.repoID, inst.Title)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{key: inst}}

	m.refreshInstanceStatus(fx.repoID, inst)
	assert.True(t, inst.IsPaused(), "the sweep left the paused row paused")
	assert.NotEqual(t, session.LiveLost, inst.GetLiveness(), "paused is never read as an outage")
	assert.Equal(t, int32(0), srv.alive.Load(), "the sweep probed nothing on a paused row")
}

// A status probe ADMITTED before the pause boundary can settle AFTER the
// client was dropped: the paused row's deadRemoteAgentServer answers every
// call with the not-provisioned sentinel, which settleRemoteProbeFailure
// otherwise reads as conclusive absence — debounce, then a Lost verdict,
// then a destructive re-provision over a deliberately suspended host
// (#5571 W11). The settlement re-checks the pause boundary itself; the
// sweep's entry check alone has a race window across the suspend.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: the sentinel fed the debounce and, once
// durable, an Alive() answer of probeAbsent transitioned the paused row to
// LiveLost — which RestoreLostSessions then re-provisioned.
func TestSettleRemoteProbeFailureSkipsAPausedRow(t *testing.T) {
	fx := newIdlePauseFixture(t, "50ms", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, nil)
	inst := fx.hookInstance(t, srv, "settling")
	inst.SetStatusForTest(session.Ready)
	inst.SetStartedForTest(true)
	inst.ReconcilePaused(&session.PausedData{Since: time.Now(), Reason: "idle for 15m"})
	key := daemonInstanceKey(fx.repoID, inst.Title)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{key: inst},
		remoteLossStates: map[string]*remoteLossState{}}

	m.settleRemoteProbeFailure(fx.repoID, key, inst, nil,
		session.AgentObservationGeneration{}, inst.GetLiveness(),
		time.Time{}, "", 0, session.ErrRemoteSandboxNotProvisioned)

	assert.True(t, inst.IsPaused(), "the paused row stayed paused")
	assert.NotEqual(t, session.LiveLost, inst.GetLiveness(),
		"a deliberate suspend can never settle into a Lost verdict")
	assert.Empty(t, m.remoteLossStates,
		"the sentinel must not feed the failure debounce either")
}

// The restore side of the same boundary: a Lost verdict that somehow already
// sits on a paused row — settled by a probe admitted before the pause, say —
// is not a restore door. af suspended the host deliberately, so the mark is
// stale evidence the pause machinery owns; only an op's EnsureRemoteAwake
// moves the row from here (#5571 W11). restoreLostSession's own gate, not
// just the sweep's entry checks, owns that decision.
func TestRestoreLostSessionSkipsAPausedRow(t *testing.T) {
	fx := newIdlePauseFixture(t, "50ms", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, nil)
	inst := fx.hookInstance(t, srv, "paused-lost")
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Lost)
	inst.ReconcilePaused(&session.PausedData{Since: time.Now(), Reason: "idle for 15m"})
	key := daemonInstanceKey(fx.repoID, inst.Title)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{key: inst},
		lostRestoreStates: map[string]*lostRestoreState{}}

	m.restoreLostSession(key, fx.repoID, inst)
	assert.Empty(t, m.lostRestoreStates,
		"a paused row's Lost verdict never opens a restore episode")
	assert.True(t, inst.IsPaused(), "the row stayed paused — restore did not touch it")
	assert.Equal(t, session.LiveLost, inst.GetLiveness())
}

// A row inside resume_cmd's provider wait is invisible to the events plane
// unless the sweep publishes the transition state — refreshInstanceStatus's
// own skip is what hides it. The edge fires once per resume: the completion
// publish carries the resuming→awake flip, and a killed row is removed before
// it could ever be announced.
func TestRefreshInstanceStatusPublishesTheResumingEdgeOnce(t *testing.T) {
	fx := newIdlePauseFixture(t, "60ms", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, nil)
	inst := fx.hookInstance(t, srv, "riser")
	inst.SetStatusForTest(session.Ready)
	inst.ReconcilePaused(&session.PausedData{Since: time.Now(), Reason: "idle for 15m"})
	inst.ReconcileResuming(true)
	key := daemonInstanceKey(fx.repoID, inst.Title)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{key: inst}, events: newEventsHub()}
	subID, evCh := m.events.subscribe()
	t.Cleanup(func() { m.events.unsubscribe(subID) })

	m.refreshInstanceStatus(fx.repoID, inst)
	m.refreshInstanceStatus(fx.repoID, inst) // a second transitioning tick stays silent
	var got []map[string]any
	drain := time.After(500 * time.Millisecond)
drained:
	for {
		select {
		case ev := <-evCh:
			var peek map[string]any
			require.NoError(t, json.Unmarshal(ev.Data, &peek))
			got = append(got, peek)
		case <-drain:
			break drained
		}
	}
	require.Len(t, got, 1, "the resuming edge publishes exactly once per transition")
	assert.Equal(t, "riser", got[0]["title"])
	assert.Equal(t, true, got[0]["resuming"])

	// The transition's completion drops the edge memory, so the next
	// pause/resume cycle announces afresh.
	inst.ReconcileResuming(false)
	m.clearResumingAnnounce(fx.repoID, inst)
	inst.ReconcileResuming(true)
	m.refreshInstanceStatus(fx.repoID, inst)
	select {
	case ev := <-evCh:
		var peek map[string]any
		require.NoError(t, json.Unmarshal(ev.Data, &peek))
		assert.Equal(t, true, peek["resuming"], "a second cycle re-announces resuming")
	case <-time.After(500 * time.Millisecond):
		t.Fatal("no resuming edge on the second pause/resume cycle")
	}
}

// A paused row's wake is a mutation — provider scripts, a transport rebuild,
// a row checkpoint — so a read-admitted resolve during upgrade probation must
// not run it: the candidate would mutate a sandbox and durable state its
// supervisor never approved.
func TestResolveStreamTargetGatesTheWakeOnMutationAdmission(t *testing.T) {
	fx := newIdlePauseFixture(t, "60ms", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, nil)
	inst := fx.hookInstance(t, srv, "parked")
	inst.SetStatusForTest(session.Ready)
	inst.ReconcilePaused(&session.PausedData{Since: time.Now(), Reason: "idle for 15m"})
	key := daemonInstanceKey(fx.repoID, inst.Title)
	lifecycle, err := newDaemonLifecycle("txn-test", "", "")
	require.NoError(t, err)
	lifecycle.markRestoreComplete()
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{key: inst}, lifecycle: lifecycle}

	_, _, err = m.agentServerForStreamTarget(authoritativeStreamTarget("parked", fx.repoID))
	require.True(t, IsDaemonUpgradeProbationErr(err),
		"a probationary daemon refuses the mutating wake")
	assert.Equal(t, int32(0), srv.alive.Load(), "nothing reached the suspended host")
	assert.True(t, inst.IsPaused(), "the row stays paused")
}

// A restart-restored paused row keeps only the durable marker — ForStorage
// scrubs the tab-capability advertisement the suspend projected, and
// startup reattach skips paused rows, so Capabilities() answers a blank
// slate. Refusing a dynamically-gated kind BEFORE the wake reads that
// blank slate as "no tab API" and the op could never reach the resume
// gate: the wake has to run first so the refreshed advertisement answers
// the refuse honestly.
func TestCreateTabWakesAPausedRowBeforeRefusingTheKind(t *testing.T) {
	fx := newIdlePauseFixture(t, "60ms", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, nil)
	// The row is built the way a daemon restart actually delivers it:
	// FromInstanceData reloads the persisted record — paused marker, inert
	// classification, and the RuntimeCleanup handle whose rebuild binds the
	// provisioner (endpoint included) a resume rebinds through. The
	// hookInstance factory would leave HookBackend.provisioner nil, which a
	// real restored row never is.
	inst, err := session.FromInstanceData(session.InstanceData{
		Title:       "restored",
		Path:        fx.repo,
		BackendType: "remote",
		Liveness:    session.LiveReady,
		Paused:      &session.PausedData{Since: time.Now(), Reason: "idle for 15m"},
		Worktree: session.GitWorktreeData{
			RepoPath:     fx.repo,
			WorktreePath: fx.repo,
			SessionName:  "restored",
			BranchName:   "main",
		},
		RuntimeCleanup: &session.RuntimeCleanupData{
			Hook: &session.HookRuntimeCleanupData{
				DeleteCmd: filepath.Join(fx.dir, "delete.sh"),
				Slug:      "restored",
				Agent:     "claude",
				Endpoint:  &session.HookEndpointData{URL: srv.srv.URL, Token: "test-token"},
			},
		},
	})
	require.NoError(t, err)
	fx.seedStorage(t, inst)
	key := daemonInstanceKey(fx.repoID, inst.Title)
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{key: inst}, events: newEventsHub()}

	_, err = m.CreateTab(CreateTabRequest{Title: "restored", RepoID: fx.repoID, Shell: true})
	require.True(t, fx.ran(t, "resume-ran.log"),
		"the paused row was woken before the capability verdict ran")
	assert.False(t, inst.IsPaused(), "the wake completed")
	// The fixture's /v1/health advertises no tab-api feature, so the
	// refreshed verdict is the honest refusal — the point is that it is
	// answered AFTER the host is reachable again, not before.
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot create a tab",
		"a post-wake refuse reports the refreshed advertisement")
}

// The durable ReconnectOwed flag is what a daemon restart reads to re-arm the
// reconnect sweep for a paused row left by a failed recovery: the startup
// reattach refuses paused rows (ErrReattachIneligible), so without the flag and
// owePausedReconnect nothing would ever retry an idle session stranded over an
// awake host. Here the flagged row is loaded the way a restart loads it, and the
// startup reattach sweep must re-arm it — running resume_cmd and clearing the
// marker once the transport rebinds.
func TestRestartReArmsTheSweepForAPersistedReconnectOwedPausedRow(t *testing.T) {
	fx := newIdlePauseFixture(t, "15m", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, nil) // /v1/agent/alive answers 200, so the rebind succeeds
	inst, err := session.FromInstanceData(session.InstanceData{
		Title: "stranded", Path: fx.repo, Program: "claude",
		BackendType: "remote", Liveness: session.LiveReady,
		Paused: &session.PausedData{
			Since: time.Now(), Reason: "reconnecting to a host that was paused or stopped outside af",
			ReconnectOwed: true,
		},
		RuntimeCleanup: &session.RuntimeCleanupData{Hook: &session.HookRuntimeCleanupData{
			DeleteCmd: filepath.Join(fx.dir, "delete.sh"), Slug: "stranded", Agent: "claude",
			Endpoint: &session.HookEndpointData{URL: srv.srv.URL, Token: "test-token"},
		}},
	})
	require.NoError(t, err)
	fx.seedStorage(t, inst)
	m, _ := newManagerCapturingLogs(t, config.DefaultConfig())
	m.mu.Lock()
	m.instances[daemonInstanceKey(fx.repoID, "stranded")] = inst
	m.mu.Unlock()

	m.reattachRestoredRuntimes()
	m.reattachRuns.wg.Wait()
	m.backgroundMutationWG.Wait()

	assert.True(t, fx.ran(t, "resume-ran.log"),
		"the reconnect sweep was re-armed from the durable flag and ran resume_cmd")
	assert.False(t, inst.IsPaused(), "a successful resume cleared the marker")
}

// The negative of the above: an ordinary idle pause (ReconnectOwed false) must
// stay parked across a restart. Waking every persisted-paused row at boot would
// defeat the idle-pause feature — so the startup reattach's owePausedReconnect
// must be a no-op for a row that was deliberately suspended, leaving no probe,
// no resume_cmd, and no marker change.
func TestRestartLeavesAnOrdinaryIdlePauseParked(t *testing.T) {
	fx := newIdlePauseFixture(t, "15m", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, nil)
	inst, err := session.FromInstanceData(session.InstanceData{
		Title: "parked", Path: fx.repo, Program: "claude",
		BackendType: "remote", Liveness: session.LiveReady,
		Paused: &session.PausedData{Since: time.Now(), Reason: "idle for 15m"},
		RuntimeCleanup: &session.RuntimeCleanupData{Hook: &session.HookRuntimeCleanupData{
			DeleteCmd: filepath.Join(fx.dir, "delete.sh"), Slug: "parked", Agent: "claude",
			Endpoint: &session.HookEndpointData{URL: srv.srv.URL, Token: "test-token"},
		}},
	})
	require.NoError(t, err)
	fx.seedStorage(t, inst)
	m, _ := newManagerCapturingLogs(t, config.DefaultConfig())
	m.mu.Lock()
	m.instances[daemonInstanceKey(fx.repoID, "parked")] = inst
	m.mu.Unlock()

	m.reattachRestoredRuntimes()
	m.reattachRuns.wg.Wait()
	m.backgroundMutationWG.Wait()

	assert.False(t, fx.ran(t, "resume-ran.log"),
		"an ordinary idle pause is never woken at boot")
	assert.True(t, inst.IsPaused(), "the deliberate suspend stays in place")
	m.mu.Lock()
	assert.Empty(t, m.hostWakes, "no reconnect obligation was armed for a deliberate pause")
	m.mu.Unlock()
}

// A killed tombstone can carry the durable ReconnectOwed marker: MarkUserKilled
// does not clear it, and FromInstanceData restores it. The startup reattach
// refuses the row (ErrReattachIneligible, paused), which routes it to
// owePausedReconnect — but arming the sweep there would run resume_cmd on a host
// the user explicitly killed, racing the tombstone's own teardown retry. The
// row's kill must exclude it from recovery admission, leaving no probe, no
// resume_cmd, and no armed obligation across the restart.
func TestRestartDoesNotArmTheSweepForAKilledTombstoneCarryingReconnectOwed(t *testing.T) {
	fx := newIdlePauseFixture(t, "15m", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, nil) // /v1/agent/alive answers 200 — a resume WOULD succeed if it ran
	inst, err := session.FromInstanceData(session.InstanceData{
		Title: "killed", Path: fx.repo, Program: "claude",
		BackendType: "remote", Liveness: session.LiveReady, UserKilled: true,
		Paused: &session.PausedData{
			Since: time.Now(), Reason: "reconnecting to a host that was paused or stopped outside af",
			ReconnectOwed: true,
		},
		RuntimeCleanup: &session.RuntimeCleanupData{Hook: &session.HookRuntimeCleanupData{
			DeleteCmd: filepath.Join(fx.dir, "delete.sh"), Slug: "killed", Agent: "claude",
			Endpoint: &session.HookEndpointData{URL: srv.srv.URL, Token: "test-token"},
		}},
	})
	require.NoError(t, err)
	require.True(t, inst.UserKilled(), "the loaded tombstone carries the kill")
	fx.seedStorage(t, inst)
	m, _ := newManagerCapturingLogs(t, config.DefaultConfig())
	m.mu.Lock()
	m.instances[daemonInstanceKey(fx.repoID, "killed")] = inst
	m.mu.Unlock()

	m.reattachRestoredRuntimes()
	m.reattachRuns.wg.Wait()
	m.backgroundMutationWG.Wait()

	assert.False(t, fx.ran(t, "resume-ran.log"),
		"a killed tombstone is never revived by the reconnect sweep")
	assert.True(t, inst.IsPaused(), "the durable marker stays on the killed tombstone")
	assert.True(t, inst.UserKilled(), "the kill survives the reattach sweep")
	m.mu.Lock()
	assert.Empty(t, m.hostWakes, "no reconnect obligation was armed for a killed row")
	m.mu.Unlock()
}

// The failed-pause_cmd flavor previously armed NO automatic reconnect driver:
// SuspendForIdlePause is called from the idle evaluator, not the host-wake
// machinery, and session/ cannot touch the daemon's private hostWakes map. So a
// row whose recovery rebind failed stayed paused indefinitely over an awake,
// billing host. The fix arms the daemon sweep (owePausedReconnect) from
// suspendIdleSession when the durable marker is left with ReconnectOwed, and
// the sweep drives the retry. This proves the in-memory arming for the
// failed-pause flavor (the restart half is covered above).
func TestFailedIdlePauseArmsTheReconnectSweep(t *testing.T) {
	fx := newIdlePauseFixture(t, "15m", "exit 1", "exit 0") // pause_cmd fails; resume_cmd succeeds (host awake)
	srv := newCPUScriptServer(t, []map[string]any{cpuReading(0, time.Now())})
	inst := fx.hookInstance(t, srv, "stranded")
	inst.SetStatusForTest(session.Ready)
	inst.SetStartedForTest(true)
	fx.seedStorage(t, inst)
	m, _ := newManagerCapturingLogs(t, config.DefaultConfig())
	m.mu.Lock()
	m.instances[daemonInstanceKey(fx.repoID, "stranded")] = inst
	m.mu.Unlock()

	// The clock the sweep's spacing reads.
	clock := &atomic.Int64{}
	clock.Store(time.Now().UnixNano())
	prevNow := nowFunc
	nowFunc = func() time.Time { return time.Unix(0, clock.Load()) }
	t.Cleanup(func() { joinIdlePauseSweep(); nowFunc = prevNow })
	resumeRuns := func() int {
		data, err := os.ReadFile(fx.log("resume-ran.log"))
		if err != nil {
			return 0
		}
		return strings.Count(string(data), "\n")
	}

	rc, err := inspectRepoConfigForDefault(fx.repo)
	require.NoError(t, err)
	hooks := rc.RemoteHooks
	window, ok := hooks.IdlePause()
	require.True(t, ok)

	// The rebind fails by construction: hookInstance's factory returns a
	// HookBackend with no provisioner, so rebindHookTransport reports "no hook
	// provisioner is bound" and the durable marker stays over the host
	// resume_cmd just proved awake.
	m.suspendIdleSession(fx.repoID, inst, hooks, window)
	m.backgroundMutationWG.Wait()

	require.True(t, inst.IsPaused(), "the failed-pause recovery left the durable marker")
	snap := inst.PausedSnapshot()
	require.NotNil(t, snap)
	assert.True(t, snap.ReconnectOwed, "the marker records a failed recovery")
	require.Equal(t, 2, resumeRuns(),
		"resume_cmd ran once in the suspend's recovery and once in the reconnect sweep's first retry")

	m.mu.Lock()
	st := m.hostWakes[stableSessionKey(fx.repoID, inst)]
	m.mu.Unlock()
	require.NotNil(t, st)
	assert.True(t, st.reconnectOwed, "the sweep is armed for the next retry")

	// Advance past the backoff: the sweep retries the row again, proving the
	// obligation survives the first attempt and keeps driving the row.
	clock.Add(int64(hostWakeBackoffBase + time.Second))
	m.sweepHostWakes()
	m.backgroundMutationWG.Wait()
	assert.Equal(t, 3, resumeRuns(), "the sweep retried the row once it was due")
}

// TestIdlePausePassResolvesEachProjectOnce pins #6976: the evaluator ran a full
// project-config resolution — three git processes plus every config layer read
// and parsed — for every hook row on every tick. One pass now resolves each
// project once, and the next pass resolves afresh.
func TestIdlePausePassResolvesEachProjectOnce(t *testing.T) {
	fx := newIdlePauseFixture(t, "1h", "exit 0", "exit 0")
	srv := newCPUScriptServer(t, []map[string]any{cpuReading(10, time.Now())})
	m := &Manager{cfg: &config.Config{}, instances: map[string]*session.Instance{}}
	rows := []*session.Instance{
		fx.hookInstance(t, srv, "hook-a"), fx.hookInstance(t, srv, "hook-b"), fx.hookInstance(t, srv, "hook-c"),
	}
	resolutions := 0
	counting := func(path string) (*config.ResolvedConfig, error) {
		resolutions++
		return inspectRepoConfigForDefault(path)
	}
	for pass := 1; pass <= 2; pass++ {
		resolve := onePerProject(counting)
		for _, inst := range rows {
			m.evaluateIdlePause(fx.repoID, inst, resolve)
		}
		require.Equal(t, pass, resolutions, "pass %d: one project's hook rows must share one resolution per pass", pass)
	}
}

// joinIdlePauseSweep waits for an idle-pause pass a test's status tick started
// to finish, and orders it before the caller: RefreshStatuses runs the pass on
// its own goroutine, which reads nowFunc, so a test restores its clock only
// after this. Taking the pass's slot waits for its release; giving it back
// leaves the evaluator as it was.
func joinIdlePauseSweep() {
	idlePauseSweep <- struct{}{}
	<-idlePauseSweep
}
