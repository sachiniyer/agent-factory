package session

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// #7944: a shell tab whose $SHELL exited used to read as live on every surface
// — its tmux session vanished with it, so nothing observed the death and
// `exit` stayed null. The fix stamps the exit on positive evidence only: the
// STRICT absence probe (probeSessionStrict) reporting the session provably
// gone — tmux's exact "can't find session", a definitive no-server on the
// session's own socket (ECONNREFUSED, or an ENOENT the ownership sweep finds
// unclaimed), or an unrecognized exit 1 the server's own session listing
// corroborates. Every other outcome — timeout, EACCES, a fork failure, an
// unrecognized diagnostic with no corroboration, an unlinked socket whose
// owner may still be live — is unknown and never stamps, because the guard
// built on the stamp must not steer a user into closing a shell that might
// be live. A stamp is also REVERSIBLE: a session later proven to exist
// un-writes it. The probe pass is async off the snapshot path
// (KickShellExitProbe) so projection latency never depends on tmux; tests run
// its synchronous body, through the REAL classifier with stubbed tmux stderr
// — the (exists, known) pair is never faked, so the classifier itself is
// under test.

// shellTabFixture builds a started local instance whose agent tab and one
// shell tab share a mock-backed executor and a real-file PTY factory: sessions
// named in alive report existing, and every executor call lands in commands.
func shellTabFixture(t *testing.T, alive map[string]bool) (*Instance, *[]string) {
	t.Helper()
	var commands []string
	cmdExec := nameKeyedExecWithFinishedPanes(alive, nil)
	baseRun := cmdExec.RunFunc
	cmdExec.RunFunc = func(c *exec.Cmd) error {
		commands = append(commands, c.String())
		return baseRun(c)
	}
	return shellTabFixtureExec(t, cmdExec), &commands
}

// shellTabFixtureExec is shellTabFixture for a caller-supplied executor — the
// strict-probe tests hand in strictProbe.exec() so tmux's stderr reaches the
// real classifier.
func shellTabFixtureExec(t *testing.T, cmdExec cmd_test.MockCmdExec) *Instance {
	t.Helper()
	log.Initialize(false)
	t.Cleanup(log.Close)
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())

	pty := persistPtyFactory{t: t, cmdExec: cmdExec}
	repoPath := "/tmp/dead-shell-repo"
	gw, err := git.NewGitWorktreeFromStorage(
		repoPath, existingDir(t, filepath.Join(t.TempDir(), "wt")), "dead-shell",
		"dead-shell-branch", "", false, true)
	require.NoError(t, err)

	const agentName = "af_dead_shell"
	shellName := agentName + tmuxTabSeparator + "terminal"
	return &Instance{
		Title:       "dead-shell",
		Path:        repoPath,
		Program:     "bash",
		backend:     &LocalBackend{},
		started:     true,
		gitWorktree: gw,
		Tabs: []*Tab{
			newAgentTab(tmux.NewTmuxSessionFromSanitizedNameWithDeps(agentName, "bash", pty, cmdExec)),
			{ID: "shell-id", Name: "terminal", Kind: TabKindShell,
				tmux: tmux.NewTmuxSessionFromSanitizedNameWithDeps(shellName, defaultShell(), pty, cmdExec)},
		},
	}
}

// tmuxExitErr returns a genuine *exec.ExitError carrying the given exit code
// and Stderr — the shape probeSessionStrict's classifier reads
// (tmuxExitOneDiagnostic requires code 1; the stderr is its diagnostic).
func tmuxExitErr(code int, stderr string) *exec.ExitError {
	var e *exec.ExitError
	if err := exec.Command(shForSessionTests, "-c", fmt.Sprintf("exit %d", code)).Run(); err != nil {
		_ = errors.As(err, &e)
	}
	if e == nil {
		e = &exec.ExitError{}
	}
	e.Stderr = []byte(stderr)
	return e
}

// strictProbe is the mock tmux's answer set for the strict classifier:
// per-session has-session answers, the `ls` corroboration answer, and a count
// of probes run — so tests can also assert WHO was probed.
type strictProbe struct {
	mu     sync.Mutex
	ans    map[string]func(*exec.Cmd) error
	ls     func() ([]byte, error)
	probed map[string]int
}

func newStrictProbe() *strictProbe {
	return &strictProbe{ans: map[string]func(*exec.Cmd) error{}, probed: map[string]int{}}
}

func (p *strictProbe) set(name string, a func(*exec.Cmd) error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ans[name] = a
}

func (p *strictProbe) count(name string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.probed[name]
}

func (p *strictProbe) exec() cmd_test.MockCmdExec {
	return cmd_test.MockCmdExec{
		RunFunc: func(*exec.Cmd) error { return nil },
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			s := c.String()
			if strings.Contains(s, "has-session") {
				n := hasSessionTargetName(c.Args)
				p.mu.Lock()
				p.probed[n]++
				a := p.ans[n]
				p.mu.Unlock()
				if a != nil {
					return nil, a(c)
				}
				return nil, nil // unstubbed sessions exist
			}
			// listSessionField corroborates an unrecognized exit 1 with
			// `tmux ls -F #{session_name}` — answered per test row, failed by
			// default so an unanswered corroboration stays unknown.
			if strings.Contains(s, " ls ") {
				p.mu.Lock()
				ls := p.ls
				p.mu.Unlock()
				if ls != nil {
					return ls()
				}
				return nil, fmt.Errorf("ls: no answer")
			}
			return nil, nil
		},
	}
}

// Strict-probe answer constructors — stderr text reaches the REAL classifier.
func liveAnswer(*exec.Cmd) error { return nil }

func absentAnswer(name string) func(*exec.Cmd) error {
	return func(*exec.Cmd) error { return tmuxAbsentExitErr(name) }
}

func tmuxErrAnswer(code int, stderr string) func(*exec.Cmd) error {
	return func(*exec.Cmd) error { return tmuxExitErr(code, stderr) }
}

func plainErrAnswer(err error) func(*exec.Cmd) error {
	return func(*exec.Cmd) error { return err }
}

// wedgedAnswer never answers: the probe pays its full bounded wait, which is
// what a wedged server costs in production — the answer is the ctx trip.
// Outlasting tmuxCommandTimeout (10s) trips the probe's own deadline.
func wedgedAnswer(*exec.Cmd) error {
	time.Sleep(12 * time.Second)
	return fmt.Errorf("wedged")
}

// The evidence matrix — one row per outcome tmux's stderr can carry through
// the REAL probeSessionStrict. Only tmux's PROVEN absences stamp; every
// "could not look" is unknown and never stamps (#7944 N1).
func TestShellExitStampsOnlyOnProvenAbsence(t *testing.T) {
	const agentName = "af_dead_shell"
	shellName := agentName + tmuxTabSeparator + "terminal"
	sock := "/tmp/af-strict-probe.sock"
	lsErr := func() ([]byte, error) { return nil, fmt.Errorf("ls: no answer") }
	lsAbsent := func() ([]byte, error) { return []byte("other-session\n"), nil }
	eacces := tmuxErrAnswer(1, "error connecting to "+sock+" (Permission denied)")

	for _, row := range []struct {
		name      string
		answer    func(*exec.Cmd) error
		ls        func() ([]byte, error)
		pin       bool
		pids      []int
		wantStamp bool
	}{
		{"live session", liveAnswer, nil, false, nil, false},
		{"can't find session", absentAnswer(shellName), nil, false, nil, true},
		{"no server running (ECONNREFUSED)", tmuxErrAnswer(1, "no server running on "+sock), nil, false, nil, true},
		{"unlinked socket, no live owner (ENOENT)", tmuxErrAnswer(1, "error connecting to "+sock+" (No such file or directory)"), nil, true, nil, true},
		{"unlinked socket, owner still live (ENOENT)", tmuxErrAnswer(1, "error connecting to "+sock+" (No such file or directory)"), lsErr, true, []int{os.Getpid()}, false},
		{"unrecognized exit 1, listing corroborates", tmuxErrAnswer(1, "no current target"), lsAbsent, false, nil, true},
		{"unrecognized exit 1, listing unanswered", tmuxErrAnswer(1, "lost server"), lsErr, false, nil, false},
		{"EACCES on connect", eacces, lsErr, false, nil, false},
		{"fork EAGAIN (not an ExitError)", plainErrAnswer(fmt.Errorf("fork/exec /usr/bin/tmux: resource temporarily unavailable")), nil, false, nil, false},
		{"tmux binary missing", plainErrAnswer(&exec.Error{Name: "tmux", Err: exec.ErrNotFound}), nil, false, nil, false},
		{"protocol version mismatch", tmuxErrAnswer(1, "protocol version mismatch (client 8, server 7)"), lsErr, false, nil, false},
		{"exit code other than 1", tmuxErrAnswer(2, "can't find session: "+shellName), nil, false, nil, false},
		{"wedged (probe timeout)", wedgedAnswer, nil, false, nil, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			if row.pin {
				t.Cleanup(tmux.PinServerProbeForTest(row.pids...))
			}
			probe := newStrictProbe()
			probe.set(shellName, row.answer)
			probe.ls = row.ls
			inst := shellTabFixtureExec(t, probe.exec())

			inst.probeShellExits()
			inst.RecordTabExits()

			if row.wantStamp {
				require.NotNil(t, inst.TabsData()[1].Exit,
					"a server-PROVEN absence stamps the exit")
			} else {
				assert.Nil(t, inst.TabsData()[1].Exit,
					"anything short of a proven absence is unknown — never dead")
			}
		})
	}
}

// A stamp is reversible (N1): a shell later PROVEN to exist un-writes it —
// the stamp is only as good as the answer that wrote it, and a stale absence
// must not read a live shell dead forever. Both probe passes probe stamped
// rows, so the reversal happens on the next pass either way.
func TestShellExitUnstampsWhenSessionExistsAgain(t *testing.T) {
	const agentName = "af_dead_shell"
	shellName := agentName + tmuxTabSeparator + "terminal"
	probe := newStrictProbe()
	probe.set(shellName, absentAnswer(shellName))
	inst := shellTabFixtureExec(t, probe.exec())

	inst.probeShellExits()
	require.NotNil(t, inst.TabsData()[1].Exit, "setup: the proven absence stamped")

	probe.set(shellName, liveAnswer)
	inst.probeShellExits()
	assert.Nil(t, inst.TabsData()[1].Exit,
		"the async pass un-stamps a shell whose session exists again")

	probe.set(shellName, absentAnswer(shellName))
	inst.RecordTabExits()
	require.NotNil(t, inst.TabsData()[1].Exit, "the roster pass re-stamps on proven absence")
	probe.set(shellName, liveAnswer)
	inst.RecordTabExits()
	assert.Nil(t, inst.TabsData()[1].Exit,
		"the roster pass un-stamps too — stamped shell rows are never skipped")
}

// Only shell rows feed the shell probe (M5): a mutation that probes every
// kind would stamp the agent tab on the same "can't find session" answer.
func TestShellProbeNeverTouchesOtherKinds(t *testing.T) {
	const agentName = "af_dead_shell"
	shellName := agentName + tmuxTabSeparator + "terminal"
	probe := newStrictProbe()
	probe.set(shellName, absentAnswer(shellName))
	probe.set(agentName, absentAnswer(agentName)) // even "gone" must not stamp
	inst := shellTabFixtureExec(t, probe.exec())

	inst.probeShellExits()

	assert.Zero(t, probe.count(agentName), "the shell-exit pass must not probe the agent tab")
	assert.Nil(t, inst.TabsData()[0].Exit, "the agent tab can never carry a shell-exit stamp")
	require.NotNil(t, inst.TabsData()[1].Exit, "the shell tab still stamps")
}

// The launch fence (N2): the #386 respawn REUSES the tab's tmux handle, so
// the handle fence alone cannot see a relaunch that began after the probe's
// capture — the launch counter is the incarnation generation. A probe whose
// captured generation is stale can neither stamp nor clear.
func TestShellStampAndClearFenceOnRelaunchGeneration(t *testing.T) {
	const agentName = "af_dead_shell"
	shellName := agentName + tmuxTabSeparator + "terminal"
	probe := newStrictProbe()
	probe.set(shellName, absentAnswer(shellName))
	inst := shellTabFixtureExec(t, probe.exec())

	inst.mu.RLock()
	tab := inst.Tabs[1]
	stale := exitProbe{id: tab.ID, kind: tab.Kind, tmux: tab.tmux, launch: tab.launches}
	inst.mu.RUnlock()

	// The relaunch lands between capture and stamp — same handle (#386), but
	// recordSiblingLaunch has already bumped the generation.
	recordSiblingLaunch(inst, tab.ID, tab.tmux)
	assert.False(t, probeShellTab(inst, stale),
		"a pre-relaunch probe must not stamp the live replacement")
	assert.Nil(t, inst.Tabs[1].Exit)

	// The clear side is fenced the same way: a stale "exists" answer cannot
	// un-write evidence captured before the relaunch either.
	inst.Tabs[1].Exit = &TabExit{At: time.Unix(1726000000, 0)}
	probe.set(shellName, liveAnswer)
	assert.False(t, probeShellTab(inst, stale),
		"a pre-relaunch probe must not clear either")
	assert.NotNil(t, inst.Tabs[1].Exit)
}

// recordExitsBudget bounds one RecordTabExits pass: a wedged tmux pays its
// probe's full bounded wait per tab, so the budget check between probes ends
// the pass after the first stall instead of multiplying the wait by tabs.
func TestRecordTabExitsBudgetStopsProbing(t *testing.T) {
	const agentName = "af_dead_shell"
	shellA := agentName + tmuxTabSeparator + "terminal"
	shellB := agentName + tmuxTabSeparator + "extra"
	inst, _ := shellTabFixture(t, map[string]bool{agentName: true, shellA: true, shellB: true})
	inst.Tabs = append(inst.Tabs, &Tab{ID: "shell-b", Name: "extra", Kind: TabKindShell,
		tmux: inst.Tabs[1].tmux})
	probed := 0
	prev := probeTabLiveness
	t.Cleanup(func() { probeTabLiveness = prev })
	probeTabLiveness = func(ts *tmux.TmuxSession) (bool, bool) {
		probed++
		time.Sleep(recordExitsBudget + 500*time.Millisecond)
		return false, true
	}

	inst.RecordTabExits()

	assert.Equal(t, 1, probed, "the pass ends after the first over-budget probe")
	assert.NotNil(t, inst.Tabs[1].Exit)
	assert.Nil(t, inst.Tabs[2].Exit, "the unprobed tab is never stamped")
}

// The async kick is once-in-flight: snapshot reads may call it every poll
// without ever waiting on tmux (R4) or stacking probes. The count is observed
// through the real exec, so removing the CAS fails this test (M3).
func TestKickShellExitProbeOnceInFlight(t *testing.T) {
	const agentName = "af_dead_shell"
	shellName := agentName + tmuxTabSeparator + "terminal"
	probe := newStrictProbe()
	probe.set(shellName, absentAnswer(shellName))
	inst := shellTabFixtureExec(t, probe.exec())

	inst.shellExitProbeRunning.Store(true) // simulate an in-flight pass
	inst.KickShellExitProbe(nil)           // must return without starting another
	assert.Never(t, func() bool { return probe.count(shellName) > 0 },
		500*time.Millisecond, 25*time.Millisecond,
		"an in-flight pass must suppress the kick — no second probe runs")

	inst.shellExitProbeRunning.Store(false)
	inst.KickShellExitProbe(nil)
	assert.Eventually(t, func() bool { return !inst.shellExitProbeRunning.Load() },
		5*time.Second, 5*time.Millisecond, "the kicked pass completes and clears the flag")
}

// The kick's onChanged callback is the publish edge (N3): it fires only when
// a pass actually changed a row, so a web client sees the stamp within one
// event and steady-state passes publish nothing.
func TestKickShellExitProbeCallbackFiresOnEdge(t *testing.T) {
	const agentName = "af_dead_shell"
	shellName := agentName + tmuxTabSeparator + "terminal"
	probe := newStrictProbe()
	probe.set(shellName, absentAnswer(shellName))
	inst := shellTabFixtureExec(t, probe.exec())

	fired := make(chan struct{}, 1)
	inst.KickShellExitProbe(func() { fired <- struct{}{} })
	select {
	case <-fired:
	case <-time.After(5 * time.Second):
		t.Fatal("a pass that stamped must run onChanged")
	}

	// A second pass with the same answer changes nothing — no callback.
	inst.KickShellExitProbe(func() { fired <- struct{}{} })
	select {
	case <-fired:
		t.Fatal("a no-change pass must not run onChanged")
	case <-time.After(300 * time.Millisecond):
	}
}

// A shell whose exit was stamped before its session was lost still respawns
// on restore exactly as on master (#386/#991): the replacement launches, and
// the OLD incarnation's stamp is cleared — kept, it would read the live shell
// dead forever and the guard would refuse a healthy PTY.
func TestSetupTabsRespawnsAShellWhoseSessionIsGone(t *testing.T) {
	const agentName = "af_dead_shell"
	shellName := agentName + tmuxTabSeparator + "terminal"
	inst, commands := shellTabFixture(t, map[string]bool{agentName: true})
	inst.Tabs[1].Exit = &TabExit{At: time.Unix(1726000000, 0)}

	require.NoError(t, (&LocalBackend{}).setupTabs(inst))
	assert.Nil(t, inst.Tabs[1].Exit, "a respawned shell drops the exit that described its dead predecessor")

	spawns := 0
	for _, c := range *commands {
		if strings.Contains(c, "new-session") && strings.Contains(c, shellName) {
			spawns++
		}
	}
	assert.Equal(t, 1, spawns, "a shell whose session is definitively gone is replaced, as on master")
}

// A shell whose RestoreWithResult FAILS — the respawn command itself errors —
// lands in the #991 fresh-sibling bind, which must clear a stamped exit that
// described the old incarnation. Dropping that clear (M8) leaves the live
// replacement reading dead on every surface.
func TestDeadShellBindClearsStampedExit(t *testing.T) {
	const agentName = "af_dead_shell"
	shellName := agentName + tmuxTabSeparator + "terminal"
	cmdExec := nameKeyedExecWithFinishedPanes(map[string]bool{agentName: true}, nil)
	base := cmdExec.RunFunc
	newSessionCalls := 0
	cmdExec.RunFunc = func(c *exec.Cmd) error {
		s := c.String()
		if strings.Contains(s, "new-session") && strings.Contains(s, shellName) {
			newSessionCalls++
			if newSessionCalls == 1 {
				return fmt.Errorf("respawn refused")
			}
		}
		return base(c)
	}
	inst := shellTabFixtureExec(t, cmdExec)
	inst.Tabs[1].Exit = &TabExit{At: time.Unix(1726000000, 0)}

	require.NoError(t, (&LocalBackend{}).setupTabs(inst))
	assert.Equal(t, 2, newSessionCalls,
		"Restore's in-place respawn was refused once; the #991 sibling spawned instead")
	assert.Nil(t, inst.Tabs[1].Exit,
		"the fresh-sibling bind clears the exit that described the dead incarnation")
}

// The daemon's roster is authoritative end to end (R1): ReconcileTabsFromData
// mirrors the stamped exit onto the local row AND mirrors a cleared one back
// off — a running TUI cannot keep the old incarnation's death against a live
// replacement.
func TestReconcileMirrorsShellExitBothDirections(t *testing.T) {
	inst, _ := shellTabFixture(t, map[string]bool{"af_dead_shell": true, "af_dead_shell__terminal": true})

	_, err := inst.ReconcileTabsFromData([]TabData{
		{ID: "agent-id", Kind: TabKindAgent},
		{ID: "shell-id", Name: "terminal", Kind: TabKindShell,
			Exit: &TabExitData{At: time.Unix(1726000000, 0)}},
	})
	require.NoError(t, err)
	require.NotNil(t, inst.Tabs[1].Exit, "the daemon's stamped exit lands on the local row")

	_, err = inst.ReconcileTabsFromData([]TabData{
		{ID: "agent-id", Kind: TabKindAgent},
		{ID: "shell-id", Name: "terminal", Kind: TabKindShell},
	})
	require.NoError(t, err)
	assert.Nil(t, inst.Tabs[1].Exit, "the daemon's cleared exit clears the local row too")
}

// An off-box (ssh/docker/sandbox) shell row has no local tmux to probe — the
// agent-server's roster is its only evidence, and it is authoritative both
// directions (R6): a stamped remote death lands on the row, and a cleared one
// (the sandbox respawned the shell) clears it. The gen fence still applies: a
// replacement incarnation's roster row must not inherit its predecessor's end.
func TestOffBoxRosterMirrorsShellExitBothDirections(t *testing.T) {
	log.Initialize(false)
	t.Cleanup(log.Close)
	inst := &Instance{started: true, Tabs: []*Tab{
		{ID: "shell-id", Name: "terminal", Kind: TabKindShell, gen: "g1"},
	}}

	changed, _ := inst.applyOffBoxRoster(map[string]TabData{
		"shell-id": {ID: "shell-id", Gen: "g1", Exit: &TabExitData{At: time.Unix(1726000000, 0)}},
	})
	assert.True(t, changed)
	require.NotNil(t, inst.Tabs[0].Exit, "the agent-server's stamped exit lands on the off-box shell row")

	changed, _ = inst.applyOffBoxRoster(map[string]TabData{
		"shell-id": {ID: "shell-id", Gen: "g1"},
	})
	assert.True(t, changed)
	assert.Nil(t, inst.Tabs[0].Exit, "the agent-server's cleared exit clears the row too")

	// The generation fence: a stamped death for gen g0 must not land on the
	// replacement shell running as g1.
	inst.Tabs[0].Exit = nil
	changed, _ = inst.applyOffBoxRoster(map[string]TabData{
		"shell-id": {ID: "shell-id", Gen: "g0", Exit: &TabExitData{At: time.Unix(1726000000, 0)}},
	})
	assert.False(t, changed)
	assert.Nil(t, inst.Tabs[0].Exit, "a stale-generation exit never reaches the replacement shell")
}

// TabDead is the interactive-entry read (#7944): true on the stamped exit and
// nothing else — no probes, so it cannot block the Bubble Tea loop, and no
// unproven absence, so it cannot steer a `w` at a maybe-live shell.
func TestTabDead(t *testing.T) {
	const agentName = "af_dead_shell"
	shellName := agentName + tmuxTabSeparator + "terminal"

	t.Run("stamped exit", func(t *testing.T) {
		inst, _ := shellTabFixture(t, map[string]bool{agentName: true, shellName: true})
		inst.Tabs[1].Exit = &TabExit{At: time.Now()}
		assert.True(t, inst.TabDead(1))
	})
	t.Run("unstamped is never dead", func(t *testing.T) {
		inst, _ := shellTabFixture(t, map[string]bool{agentName: true, shellName: true})
		assert.False(t, inst.TabDead(1))
	})
	t.Run("agent and out-of-range", func(t *testing.T) {
		inst, _ := shellTabFixture(t, map[string]bool{agentName: true, shellName: true})
		assert.False(t, inst.TabDead(0))
		assert.False(t, inst.TabDead(-1))
		assert.False(t, inst.TabDead(9))
	})
}
