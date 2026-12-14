package session

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// Wedged abandoned spawns (#5961 spawn-side mirror).
//
// AddShellTabWithID/AddProcessTabWithID spawn a tmux session outside the
// instance lock, then re-check under the lock whether the spawn is still wanted
// (stale = the instance was killed/archived mid-spawn; collide = a concurrent
// same-id create or a reconcile landed). When not, the just-spawned session is
// abandoned with a best-effort Close. Before this fix a Close that could not
// confirm the session dead only logged a warning and staged nothing: a live
// tmux session was orphaned under a derived name that nothing tracked or
// reserved, so every later create re-derived the same name and Start rejected it
// as already existing — the exact permanent wedge the close path's
// stageCleanupLocked had already solved. closeAbandonedSpawn now stages a
// TabCleanupData handle on an unconfirmed close, so the token stays reserved
// (a later create walks to "-2") and the daemon's startup sweep reaps the
// orphan, mirroring the close path.
//
// These tests cover the stale/collide/failedProcessTabError arms end to end,
// the control (a confirmed close stages nothing), the daemon-sweep reap, and
// the durability of the handle through ToInstanceData.

// wedgeRaceExec is the tmux mock for the abandoned-spawn wedge tests. It
// combines raceHookExec's onNewSession hook (to inject a concurrent Kill in the
// spawn→append window, driving the stale arm) with cleanupExec's unkillable
// map (so the orphaned session's kill-session FAILS and leaves the session
// alive — the shape close.go turns into ErrSessionStillAlive, the unstaged
// failure that wedges) and nameKeyedExecWithFinishedPanes's strict has-session
// semantics (an absent session answers with tmux's real absence diagnostic so
// the strict probe behaves). isAlive reports a session's live state and
// killCount the number of kill-session attempts, so a test asserts the orphan
// stayed up and a later sweep reaped it.
func wedgeRaceExec(alive map[string]bool, unkillable map[string]bool, onNewSession func()) (cmd_test.MockCmdExec, func(string) bool, func() int) {
	var mu sync.Mutex
	existing := map[string]bool{}
	for k, v := range alive {
		existing[k] = v
	}
	kills := 0
	fired := false
	nameOf := func(cmd *exec.Cmd) string {
		for i, a := range cmd.Args {
			switch {
			case (a == "-t" || a == "-s") && i+1 < len(cmd.Args):
				return strings.TrimSuffix(strings.TrimPrefix(cmd.Args[i+1], "="), ":")
			case strings.HasPrefix(a, "-t="):
				return strings.TrimPrefix(a, "-t=")
			case strings.HasPrefix(a, "-s="):
				return strings.TrimPrefix(a, "-s=")
			}
		}
		return ""
	}
	mockExec := cmd_test.MockCmdExec{
		RunFunc: func(cmd *exec.Cmd) error {
			s := cmd.String()
			name := nameOf(cmd)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.Contains(s, "has-session"):
				if existing[name] {
					return nil
				}
				return errors.New("can't find session")
			case strings.Contains(s, "new-session"):
				if existing[name] {
					return fmt.Errorf("duplicate session: %s", name)
				}
				existing[name] = true
				if !fired && onNewSession != nil {
					fired = true
					onNewSession()
				}
				return nil
			case strings.Contains(s, "kill-session"):
				kills++
				if unkillable[name] {
					// Answers with a failure and the session stays up: Close probes,
					// sees it, and reports ErrSessionStillAlive rather than a timeout.
					return errors.New("kill-session refused")
				}
				delete(existing, name)
			}
			return nil
		},
		OutputFunc: func(cmd *exec.Cmd) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			name := nameOf(cmd)
			// The strict existence probe (probeSessionStrict) routes has-session
			// through Output. A live session answers success; an absent one answers
			// with tmux's real absence diagnostic so the probe recognizes positive
			// absence (and a survived-kill reads as exists=true → ErrSessionStillAlive).
			if strings.Contains(cmd.String(), "has-session") {
				if existing[name] {
					return nil, nil
				}
				return nil, tmuxAbsentExitErr(name)
			}
			// list-panes returns an empty list (no panes): a truthful answer for a
			// freshly spawned session whose capture must not read as an unparseable
			// pane that would refuse the close before kill-session ever runs.
			if strings.Contains(cmd.String(), "list-panes") {
				return nil, nil
			}
			return []byte("content"), nil
		},
	}
	return mockExec,
		func(name string) bool {
			mu.Lock()
			defer mu.Unlock()
			return existing[name]
		},
		func() int {
			mu.Lock()
			defer mu.Unlock()
			return kills
		}
}

// wedgeRaceInstance is raceMockInstance wired to wedgeRaceExec: started local
// instance whose agent tab is mock-backed, a one-shot onNewSession hook into the
// spawn window, plus isAlive/killCount probes for orphan-stays-up and sweep-reap
// assertions.
func wedgeRaceInstance(t *testing.T, agentName string, unkillable map[string]bool, onNewSession func()) (*Instance, func(string) bool, func() int) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())

	exec, isAlive, killCount := wedgeRaceExec(map[string]bool{agentName: true}, unkillable, onNewSession)
	pty := persistPtyFactory{t: t, cmdExec: exec}

	repoPath := "/tmp/tab-wedge-" + agentName
	gw, err := git.NewGitWorktreeFromStorage(
		repoPath, existingDir(t, filepath.Join(t.TempDir(), "wt")), agentName,
		agentName+"-branch", "", false, true)
	require.NoError(t, err)

	agentTs := tmux.NewTmuxSessionFromSanitizedNameWithDeps(agentName, "claude", pty, exec)
	inst := &Instance{
		Title:       agentName,
		Path:        repoPath,
		Program:     "claude",
		backend:     &LocalBackend{},
		started:     true,
		gitWorktree: gw,
		Tabs:        []*Tab{newAgentTab(agentTs)},
	}
	return inst, isAlive, killCount
}

// TestAddShellTab_AbandonedSpawnCloseFailureStagesCleanupAndUnwedgesName is the
// headline regression. A kill race orphaned a shell tmux session whose Close
// failed (kill-session refused, session stayed alive). Before the fix the orphan
// was dropped on the floor: nothing staged, nothing reserved the name, and every
// later create re-derived that name and failed in Start's existence gate with
// ErrSessionNameTaken — a permanent wedge. After the fix closeAbandonedSpawn
// stages a TabCleanupData handle so the token stays reserved and the daemon's
// sweep reaps the orphan, exactly as the close path does (#5961).
func TestAddShellTab_AbandonedSpawnCloseFailureStagesCleanupAndUnwedgesName(t *testing.T) {
	log.Initialize(false)
	defer log.Close()

	const agentName = "af_wedge_shell"
	orphan := agentName + tmuxTabSeparator + shellTabName
	var inst *Instance
	var isAlive func(string) bool
	inst, isAlive, _ = wedgeRaceInstance(t, agentName,
		map[string]bool{orphan: true}, // the orphan's kill-session fails and leaves it alive
		func() { flipStarted(inst) },  // a concurrent Kill lands in the spawn→append window
	)

	// First AddShellTab fails (stale arm), its orphan Close fails, and the
	// orphan stays live.
	tab, err := inst.AddShellTab()
	require.Error(t, err, "a tab created during the kill race must be refused")
	assert.Contains(t, err.Error(), "session was killed during tab creation")
	assert.Nil(t, tab)
	assert.Equal(t, 1, inst.TabCount(), "the raced tab must not be appended")
	assert.True(t, isAlive(orphan), "fixture: the unkillable orphan session must still be live after the failed close")

	// The fix: the orphan's tmux name is tracked by a staged cleanup handle, so a
	// later create does not re-derive it. The handle carries no TabID — the spawn
	// never reached the roster, so dropTabCleanup's match-by-tmux-name is the
	// whole retirement key.
	assert.Equal(t, []TabCleanupData{{TmuxName: orphan}}, inst.PendingTabCleanup(),
		"a failed abandoned-spawn close dropped the orphan's only durable pointer; the name is now untracked and will wedge")
	// The handle is durable too: the daemon's checkpoint projection must keep it.
	require.Len(t, inst.ToInstanceData().PendingTabCleanup, 1)
	assert.Equal(t, orphan, inst.ToInstanceData().PendingTabCleanup[0].TmuxName)

	// The wedge is gone: with the token reserved, the next create walks to
	// "shell-2" instead of re-deriving the orphan's "shell".
	inst.SetStartedForTest(true)
	fresh, err := inst.AddShellTab()
	require.NoError(t, err, "a later create must NOT wedge on the orphan's reserved name")
	require.NotNil(t, fresh)
	assert.Equal(t, shellTabName, fresh.Name, "the display name is free again — only the tmux token stays reserved")
	assert.Equal(t, 2, inst.TabCount())
	freshTmux := fresh.tmux.SanitizedName()
	assert.NotEqual(t, orphan, freshTmux, "the fresh tab's tmux session must be a fresh name, not the orphan's")
	assert.True(t, isAlive(freshTmux), "the fresh tab's tmux session must be live")
	// The orphan is untouched by the later create — still live, still tracked.
	assert.True(t, isAlive(orphan), "the orphan must stay live until the sweep reaps it")
	assert.Len(t, inst.PendingTabCleanup(), 1, "the staged handle must survive a later create")
}

// TestAddShellTab_AbandonedSpawnCloseSuccessStagesNothing is the control: when
// the orphan's Close confirms the session dead (kill-session succeeded), nothing
// is staged. This is the discipline shared with stageTabCleanup: record nothing
// when there is no process to leak, so no daemon start ever retries a teardown
// that already finished. The name is then free, and a later create re-derives
// the same token to spawn a fresh sibling.
func TestAddShellTab_AbandonedSpawnCloseSuccessStagesNothing(t *testing.T) {
	log.Initialize(false)
	defer log.Close()

	const agentName = "af_wedge_shell_ok"
	session := agentName + tmuxTabSeparator + shellTabName
	var inst *Instance
	var isAlive func(string) bool
	inst, isAlive, _ = wedgeRaceInstance(t, agentName,
		nil, // no unkillable sessions: the orphan's Close confirms death
		func() { flipStarted(inst) },
	)

	tab, err := inst.AddShellTab()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "session was killed during tab creation")
	assert.Nil(t, tab)
	assert.False(t, isAlive(session), "fixture: a confirmed close must actually kill the orphan session")

	// No handle: the close confirmed the session gone, so there is nothing to reap.
	assert.Empty(t, inst.PendingTabCleanup(),
		"a confirmed abandoned-spawn close staged a handle; the sweep would retry a teardown that already finished")
	assert.Empty(t, inst.ToInstanceData().PendingTabCleanup)

	// The name is free again: a later create re-derives the same token.
	inst.SetStartedForTest(true)
	fresh, err := inst.AddShellTab()
	require.NoError(t, err)
	require.NotNil(t, fresh)
	assert.Equal(t, shellTabName, fresh.Name)
	assert.Equal(t, session, fresh.tmux.SanitizedName(),
		"with nothing pending, the spawn re-derives the freed token")
	assert.True(t, isAlive(session), "the fresh tab's session is live")
}

// TestAddProcessTab_AbandonedSpawnCloseFailureStagesCleanupAndUnwedgesName is the
// process-tab counterpart. The stale arm lives in AddProcessTabWithID too and
// had the identical unstaged-close gap; the same fix keeps the orphaned process
// tab's tmux name reserved and reapable.
func TestAddProcessTab_AbandonedSpawnCloseFailureStagesCleanupAndUnwedgesName(t *testing.T) {
	log.Initialize(false)
	defer log.Close()

	const agentName = "af_wedge_proc"
	orphan := agentName + tmuxTabSeparator + "btop"
	var inst *Instance
	var isAlive func(string) bool
	inst, isAlive, _ = wedgeRaceInstance(t, agentName,
		map[string]bool{orphan: true},
		func() { flipStarted(inst) },
	)

	tab, err := inst.AddProcessTab("btop", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "session was killed during tab creation")
	assert.Nil(t, tab)
	assert.Equal(t, 1, inst.TabCount())
	assert.True(t, isAlive(orphan), "the unkillable orphan must still be live after the failed close")
	assert.Equal(t, []TabCleanupData{{TmuxName: orphan}}, inst.PendingTabCleanup(),
		"the process-tab spawn arm dropped the orphan's only durable pointer")

	// Name reserved → later create walks to "btop-2".
	inst.SetStartedForTest(true)
	fresh, err := inst.AddProcessTab("btop", "")
	require.NoError(t, err, "a later process-tab create must not wedge on the orphan's reserved name")
	require.NotNil(t, fresh)
	assert.Equal(t, "btop", fresh.Name)
	assert.NotEqual(t, orphan, fresh.tmux.SanitizedName())
	assert.True(t, isAlive(fresh.tmux.SanitizedName()))
	assert.True(t, isAlive(orphan))
	assert.Len(t, inst.PendingTabCleanup(), 1)
}

// TestAddProcessTab_ImmediateExitFailedCloseStagesCleanup covers the
// failedProcessTabError path. A command that exits immediately (exit 127) holds
// a dead pane under remain-on-exit; closeAbandonedSpawn closes it, and when
// that close cannot confirm the session dead (kill-session refused) the handle
// is staged so the orphan's name does not wedge a later create. This is the
// fourth abandoned-spawn site; the staging primitive is shared with the
// stale/collide arms, but the call site (read output before close, then stage)
// is its own shape, so this wires it end to end.
func TestAddProcessTab_ImmediateExitFailedCloseStagesCleanup(t *testing.T) {
	log.Initialize(false)
	defer log.Close()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	t.Cleanup(tmux.SetNewSessionEnvSupportForTest(true))

	const agentName = "af_wedge_procexit"
	m := newTmuxModel(t, scopeAgent)
	inst := scopedInstance(t, m, "")
	name := scopeAgent + "__deplyo"
	m.failOnStart[name] = finishedPane{status: "127", at: "1726000000", start: afPaneStart("./deplyo.sh")}
	m.output[name] = "sh: 1: ./deplyo.sh: not found"
	m.unkillable = map[string]bool{name: true} // the close's kill-session refuses; the session stays live

	tab, err := inst.AddProcessTab("./deplyo.sh", "deplyo")
	require.Error(t, err)
	assert.ErrorContains(t, err, "exited immediately with status 127")
	assert.ErrorContains(t, err, "./deplyo.sh: not found", "the command's last output (read before the close) still names the failure")
	assert.NotContains(t, err.Error(), "Pane is dead")
	assert.Nil(t, tab)
	assert.Equal(t, 1, inst.TabCount(), "no tab is added for a command that failed at once")

	// The close could not confirm the session dead, so the orphan is tracked.
	assert.True(t, m.alive[name], "the unkillable orphan session must still be live")
	assert.Equal(t, []TabCleanupData{{TmuxName: name}}, inst.PendingTabCleanup(),
		"failedProcessTabError's abandoned close dropped the orphan's only durable pointer")
	assert.Len(t, inst.ToInstanceData().PendingTabCleanup, 1)
}

// TestAddProcessTab_ImmediateExitConfirmedCloseStagesNothing is the control for
// the failedProcessTabError path: when the held pane's close confirms the
// session dead (kill-session succeeded), no handle is staged and the error
// carries no "could not be removed" clause. This is the existing behavior
// preserved by the refactor (output read before close; close's outcome folded
// into the message only on failure).
func TestAddProcessTab_ImmediateExitConfirmedCloseStagesNothing(t *testing.T) {
	log.Initialize(false)
	defer log.Close()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	t.Cleanup(tmux.SetNewSessionEnvSupportForTest(true))

	const agentName = "af_wedge_procexit_ok"
	m := newTmuxModel(t, scopeAgent)
	inst := scopedInstance(t, m, "")
	name := scopeAgent + "__deplyo"
	m.failOnStart[name] = finishedPane{status: "127", at: "1726000000", start: afPaneStart("./deplyo.sh")}
	m.output[name] = "sh: 1: ./deplyo.sh: not found"

	_, err := inst.AddProcessTab("./deplyo.sh", "deplyo")
	require.Error(t, err)
	assert.ErrorContains(t, err, "exited immediately with status 127")
	assert.ErrorContains(t, err, "./deplyo.sh: not found")
	assert.NotContains(t, err.Error(), "could not be removed",
		"a confirmed close must not claim the session could not be removed")
	assert.False(t, m.alive[name], "a confirmed close must kill the held pane's session")
	assert.Empty(t, inst.PendingTabCleanup(), "a confirmed close must stage nothing")
}

// TestRetryPendingTabCleanup_ReapsAbandonedSpawnHandle proves the back half of
// the fix: a handle staged by an abandoned spawn is visible to the daemon's
// existing sweep and is reaped on the next confirmed kill — no new machinery.
// The sweep retries the SAME persisted tmux name via restoreTmuxSession, so this
// patches that var to point at the wedge mock and toggles unkillable on then off
// to observe the retry-then-retire lifecycle.
func TestRetryPendingTabCleanup_ReapsAbandonedSpawnHandle(t *testing.T) {
	log.Initialize(false)
	defer log.Close()

	const agentName = "af_wedge_sweep"
	orphan := agentName + tmuxTabSeparator + shellTabName
	// Stage the orphan live-and-unkillable, exactly as the stale arm leaves it.
	var isAlive func(string) bool
	var killCount func() int
	var inst *Instance
	var mockExec cmd_test.MockCmdExec
	inst, isAlive, killCount = wedgeRaceInstance(t, agentName,
		map[string]bool{orphan: true},
		func() { flipStarted(inst) },
	)
	// Drive the stale arm to stage the handle.
	tab, err := inst.AddShellTab()
	require.Error(t, err)
	assert.True(t, isAlive(orphan))
	require.Equal(t, []TabCleanupData{{TmuxName: orphan}}, inst.PendingTabCleanup())
	_ = tab

	// The sweep rebuilds a TmuxSession from the handle's name through the
	// restoreTmuxSession seam (killTabCleanupSession). Point it at a fresh wedge
	// mock holding the orphan live-and-unkillable, so the sweep's Close goes
	// against the same failure shape the stale arm left behind.
	mockExec, isAlive, killCount = wedgeRaceExec(map[string]bool{agentName: true, orphan: true},
		map[string]bool{orphan: true}, nil)
	pty := persistPtyFactory{t: t, cmdExec: mockExec}
	prev := restoreTmuxSession
	restoreTmuxSession = func(name, program string) *tmux.TmuxSession {
		return tmux.NewTmuxSessionFromSanitizedNameWithDeps(name, program, pty, mockExec)
	}
	defer func() { restoreTmuxSession = prev }()

	// First sweep: the orphan is still unkillable, so the retry fails and the
	// handle stays — the daemon reports the teardown unconfirmed.
	before := killCount()
	retired, remaining := inst.RetryPendingTabCleanup()
	assert.Greater(t, killCount(), before, "the sweep must re-issue kill-session against the orphan")
	assert.Equal(t, 0, retired, "an unconfirmed kill must not retire the handle")
	assert.Equal(t, 1, remaining)
	assert.True(t, isAlive(orphan), "an unconfirmed kill must leave the session live")
	assert.Equal(t, []TabCleanupData{{TmuxName: orphan}}, inst.PendingTabCleanup(),
		"the handle must survive an unconfirmed sweep for the next start")

	// Second sweep: the server now honors kill-session, so the same handle is
	// reaped and retired. This is the leak the staging exists to prevent.
	mockExec, isAlive, _ = wedgeRaceExec(map[string]bool{agentName: true, orphan: true}, nil, nil)
	pty = persistPtyFactory{t: t, cmdExec: mockExec}
	restoreTmuxSession = func(name, program string) *tmux.TmuxSession {
		return tmux.NewTmuxSessionFromSanitizedNameWithDeps(name, program, pty, mockExec)
	}
	retired, remaining = inst.RetryPendingTabCleanup()
	assert.Equal(t, 1, retired, "a confirmed kill must retire the handle it reaped")
	assert.Equal(t, 0, remaining)
	assert.False(t, isAlive(orphan), "the sweep must reap the orphan on a confirmed kill")
	assert.Empty(t, inst.PendingTabCleanup(), "a confirmed sweep must retire the handle")
}
