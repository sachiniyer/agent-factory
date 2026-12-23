package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
)

// A confirmed outage owes report_to one mail when it is confirmed and one when
// it ends, and the mark survives a daemon restart so neither repeats (#8672).
func TestConfirmedOutageOwesOneNoticeEachWayAcrossARestart(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	inst, err := NewInstance(InstanceOptions{Title: "silent", Path: t.TempDir(), Program: "claude"})
	require.NoError(t, err)
	inst.SetStartedForTest(true)
	require.NoError(t, inst.Transition(ObserveLiveness(LiveLost)))

	inst.ConfirmUnreachable()
	require.Nil(t, inst.TakeOutageNotice(), "there is nothing to confirm without an outage")

	inst.SetUnreachable(errors.New("connection reset by peer"))
	inst.ConfirmUnreachable()
	down := inst.TakeOutageNotice()
	require.NotNil(t, down)
	assert.False(t, down.Ended)
	assert.Equal(t, "connection reset by peer", down.Error)
	assert.Equal(t, inst.UnreachableSnapshot().Since, down.Since)
	require.Nil(t, inst.TakeOutageNotice(), "a notice is taken once")

	inst.ConfirmUnreachable()
	require.Nil(t, inst.TakeOutageNotice(), "a later confirmation of the same outage owes nothing")

	// The daemon restarts: the flag is scrubbed, the mark is not.
	data := inst.ToInstanceData()
	require.False(t, data.UnreachableConfirmedAt.IsZero())
	stored := data.ForStorage()
	require.Nil(t, stored.Unreachable)
	require.Equal(t, data.UnreachableConfirmedAt, stored.UnreachableConfirmedAt)
	stored.Worktree = GitWorktreeData{RepoPath: stored.Path, WorktreePath: stored.Path, SessionName: stored.Title, ExternalWorktree: true}
	payload, err := json.Marshal(stored)
	require.NoError(t, err)
	var decoded InstanceData
	require.NoError(t, json.Unmarshal(payload, &decoded))
	reloaded, err := FromInstanceData(decoded)
	require.NoError(t, err)

	reloaded.SetUnreachable(errors.New("connection reset by peer"))
	reloaded.ConfirmUnreachable()
	require.Nil(t, reloaded.TakeOutageNotice(), "a restarted daemon does not mail the same outage again")

	gen := reloaded.agentObservationTarget().runtime.generation
	require.True(t, reloaded.ClearUnreachableAtObservation(gen))
	up := reloaded.TakeOutageNotice()
	require.NotNil(t, up, "the answer that ends a confirmed outage is owed")
	assert.True(t, up.Ended)
	assert.False(t, up.ConfirmedAt.Before(data.UnreachableConfirmedAt),
		"the mark was tied to the reloaded flag, which began after it")
	assert.True(t, reloaded.ToInstanceData().UnreachableConfirmedAt.IsZero())

	reloaded.ClearUnreachableAtObservation(gen)
	require.Nil(t, reloaded.TakeOutageNotice(), "an outage ends once")
}

func TestOutageThatEndsBeforeItsNoticeIsMailedOwesNothing(t *testing.T) {
	inst, err := NewInstance(InstanceOptions{Title: "blip", Path: t.TempDir(), Program: "claude"})
	require.NoError(t, err)
	inst.SetUnreachable(errors.New("down"))
	inst.ConfirmUnreachable()

	require.True(t, inst.ClearUnreachableAtObservation(inst.agentObservationTarget().runtime.generation))
	require.Nil(t, inst.TakeOutageNotice())
}

func TestOnlyAnAnsweredProbeEndsAConfirmedOutage(t *testing.T) {
	inst, err := NewInstance(InstanceOptions{Title: "attached", Path: t.TempDir(), Program: "claude"})
	require.NoError(t, err)
	inst.SetUnreachable(errors.New("down"))
	inst.ConfirmUnreachable()
	require.NotNil(t, inst.TakeOutageNotice())

	// A skipped tick (an attach, an op in flight) drops the flag, but it is no
	// answer: the outage is still the confirmed one.
	require.True(t, inst.ClearUnreachable())
	inst.SetUnreachable(errors.New("down"))
	inst.ConfirmUnreachable()
	require.Nil(t, inst.TakeOutageNotice())
	require.False(t, inst.ToInstanceData().UnreachableConfirmedAt.IsZero())
}

// identityProbeAnswers is a provision_cmd host that answers ssh, and answers the
// agent-server identity probe with mark. It counts the restart's launch too.
func identityProbeAnswers(sp *sandboxProvisioner, mark string, probes, launches *atomic.Int32) {
	sp.runCommandFn = func(_ time.Duration, script string, _ io.Reader, _ bool) ([]byte, error) {
		switch {
		case strings.Contains(script, "matches_session"):
			probes.Add(1)
			return []byte(mark + "\n"), nil
		case strings.Contains(script, agentServerPIDName) && strings.Contains(script, "printf"):
			launches.Add(1)
			return nil, errors.New("this fixture launches nothing")
		}
		return nil, nil
	}
}

// The incident in #8672: the sandbox's agent-server died with the unit it ran
// in, ssh came back, and restore refused it. A host that cannot say whether the
// server is running still refuses, and nothing is touched.
func TestRestartDeadAgentServerRefusesAnUnclearAnswerAndTouchesNothing(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "exit 0")
	inst, sp := wokenProvisionInstance(t, fx)
	var probes, launches atomic.Int32
	identityProbeAnswers(sp, agentServerUnknown, &probes, &launches)
	inst.mu.RLock()
	before := inst.remoteClient
	inst.mu.RUnlock()

	_, err := inst.RestartDeadAgentServer(t.Context(), func(*Instance) error {
		t.Error("a refusal persists nothing")
		return nil
	}, OpNone)

	require.ErrorIs(t, err, errAgentServerNotRestartable)
	assert.Contains(t, err.Error(), "could not tell")
	assert.Equal(t, 1, fx.runCount(t, "resume-ran.log"), "resume_cmd runs first, as for any unexplained outage")
	assert.Equal(t, int32(1), probes.Load())
	assert.False(t, inst.IsPaused())
	assert.False(t, inst.IsResuming())
	assert.False(t, sp.paused, "the transport was not cut")
	inst.mu.RLock()
	defer inst.mu.RUnlock()
	assert.Same(t, before, inst.remoteClient)
	assert.False(t, fx.ran(t, "delete-ran.log"), "nothing is ever replaced")
}

// crashedHookHost is the crashed provision_cmd host of restart_agent_server_test
// behind a live hook row: its agent-server is dead until the restart runs, and
// the row's bound client gets no answer.
func crashedHookHost(t *testing.T, fx *pauseFixture) (*Instance, *crashedHost) {
	t.Helper()
	_, p, h := newCrashedHost(t, agentServerProvedDead)
	p.launchScript = "echo relaunched & echo $!"
	inst := fx.launchStyleInstance(t, sleepingServer(t, func() bool { return false }))
	inst.runtimeTeardown = func() error { return nil }
	inst.backend.(*HookBackend).sandbox = p
	inst.SetUnreachable(errors.New("connection reset by peer"))
	inst.mu.Lock()
	inst.taskRunActive = true
	inst.mu.Unlock()
	return inst, h
}

// The incident's shape when the agent's tmux session outlived its server: the
// restarted server reattaches it, so it is the agent that was prompted and its
// task run stands.
func TestRestartDeadAgentServerAdoptsASurvivingAgentAndKeepsItsRun(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "exit 0")
	inst, h := crashedHookHost(t, fx)
	h.agentKept = true

	outcome, err := inst.RestartDeadAgentServer(t.Context(), func(*Instance) error { return nil }, OpNone)

	require.NoError(t, err)
	assert.Equal(t, RecoveryAgentAdopted, outcome)
	assert.True(t, h.ran("echo relaunched"), "the proven-dead server is restarted")
	assert.True(t, inst.TaskRunActive(), "the surviving agent's run is not ended by the reconnect")
	assert.False(t, inst.TaskRunInterrupted())
	assert.False(t, inst.IsPaused())
	assert.Nil(t, inst.UnreachableSnapshot())
	assert.False(t, fx.ran(t, "delete-ran.log"), "nothing is ever replaced")
}

// A server that does not say the agent survived (it respawned it, or predates
// the answer) is the conservative relaunch: the old run ends interrupted.
func TestRestartDeadAgentServerRelaunchesAnAgentThatDidNotSurvive(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "exit 0")
	inst, h := crashedHookHost(t, fx)

	outcome, err := inst.RestartDeadAgentServer(t.Context(), func(*Instance) error { return nil }, OpNone)

	require.NoError(t, err)
	assert.Equal(t, RecoveryAgentRelaunched, outcome)
	assert.True(t, h.ran("echo relaunched"))
	assert.False(t, inst.TaskRunActive())
	assert.True(t, inst.TaskRunInterrupted())
}

// An agent-server the host proves still running sits behind a broken tunnel
// of af's own: restore re-dials and binds it, and starts nothing beside it.
func TestRestartDeadAgentServerRedialsAServerTheHostProvesRunning(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "exit 0")
	inst, sp := wokenProvisionInstance(t, fx)
	var probes, launches atomic.Int32
	identityProbeAnswers(sp, agentServerAliveMark, &probes, &launches)
	inst.SetUnreachable(errors.New("connection reset by peer"))
	inst.mu.RLock()
	before := inst.remoteClient
	inst.mu.RUnlock()

	inst.mu.Lock()
	inst.taskRunActive = true
	inst.mu.Unlock()

	outcome, err := inst.RestartDeadAgentServer(t.Context(), func(*Instance) error { return nil }, OpNone)

	require.NoError(t, err)
	assert.Equal(t, RecoveryRedialed, outcome)
	assert.True(t, inst.TaskRunActive(), "a re-dial keeps the agent that was prompted, and its run")
	assert.Positive(t, probes.Load())
	assert.Zero(t, launches.Load(), "a running server is never restarted")
	assert.False(t, inst.IsPaused())
	assert.Nil(t, inst.UnreachableSnapshot())
	inst.mu.RLock()
	defer inst.mu.RUnlock()
	assert.NotSame(t, before, inst.remoteClient, "the tunnel was re-dialed")
}

// The re-dial reaches the running server and it still does not answer. That is
// said, nothing is started beside it, and the row is left the way a failed
// woken-host rebuild leaves it: paused with ReconnectOwed, durably, so the
// reconnect sweep retries it, after a daemon restart too.
func TestRestartDeadAgentServerSaysARunningServerStillDoesNotAnswerAndStaysOwed(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "exit 0")
	inst, sp := wokenProvisionInstance(t, fx)
	var probes, launches atomic.Int32
	identityProbeAnswers(sp, agentServerAliveMark, &probes, &launches)
	sp.launchScript = "launch-agent-server"
	silent := sleepingServer(t, func() bool { return false })
	sp.startTunnelFn = func(string) (*AgentServerEndpoint, error) { return &AgentServerEndpoint{URL: silent.URL}, nil }
	var persisted []InstanceData
	persist := func(i *Instance) error { persisted = append(persisted, i.ToInstanceData()); return nil }

	_, err := inst.RestartDeadAgentServer(t.Context(), persist, OpNone)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "the agent-server did not answer")
	assert.Contains(t, err.Error(), "still running")
	assert.Contains(t, err.Error(), "the reconnect sweep retries")
	assert.NotContains(t, err.Error(), "resume_cmd succeeded", "restore reaches this with or without a resume_cmd")
	assert.Zero(t, launches.Load(), "nothing is started beside a running server")
	assert.True(t, inst.IsPaused())
	require.NotNil(t, inst.PausedSnapshot())
	assert.True(t, inst.PausedSnapshot().ReconnectOwed)

	require.NotEmpty(t, persisted)
	payload, err := json.Marshal(persisted[len(persisted)-1].ForStorage())
	require.NoError(t, err)
	var reloaded InstanceData
	require.NoError(t, json.Unmarshal(payload, &reloaded))
	require.NotNil(t, reloaded.Paused, "a restarted daemon reloads the row paused, never as an outage to replace")
	assert.True(t, reloaded.Paused.ReconnectOwed, "and owePausedReconnect re-arms the sweep from this flag")
	assert.False(t, fx.ran(t, "delete-ran.log"))
}

// An agent-server that answers once resume_cmd has run needs nothing rebuilt.
func TestRestartDeadAgentServerThatAnswersRebuildsNothing(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "exit 0")
	_, sp := reattachFixture(t, "")
	inst := fx.launchStyleInstance(t, sleepingServer(t, func() bool { return fx.ran(t, "resume-ran.log") }))
	inst.backend.(*HookBackend).sandbox = sp
	inst.SetUnreachable(errors.New("connection reset by peer"))

	outcome, err := inst.RestartDeadAgentServer(t.Context(), func(*Instance) error {
		t.Error("nothing was rebuilt, so nothing is persisted")
		return nil
	}, OpNone)

	require.NoError(t, err)
	assert.Equal(t, RecoveryAnswered, outcome)
	assert.Nil(t, inst.UnreachableSnapshot())
	assert.False(t, inst.IsPaused())
}

func TestRestartDeadAgentServerNeedsATransportOfAfsOwn(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "exit 0")
	inst := fx.launchStyleInstance(t, sleepingServer(t, func() bool { return false }))

	_, err := inst.RestartDeadAgentServer(t.Context(), nil, OpNone)

	require.ErrorIs(t, err, errAgentServerNotRestartable)
	assert.Equal(t, 1, fx.runCount(t, "resume-ran.log"), "resume_cmd may still bring it back; only then is a transport needed")
}

// The reporter's setup in #8672: a provision hook with no resume_cmd. A restore
// whose first rebind fails leaves the row paused with ReconnectOwed; the retry
// the sweep makes (EnsureRemoteAwake) reconnects alone once the host answers,
// rather than refusing for a command the host does not need.
func TestOwedReconnectWithoutResumeCmdRetriesTheRebindAlone(t *testing.T) {
	shrinkHostWakeWait(t)
	fx := newPauseFixture(t, "exit 0", "exit 0")
	body := fmt.Sprintf("backend = \"hook\"\n\n[remote_hooks]\nlaunch_cmd = %q\ndelete_cmd = %q\n", fx.launch, fx.del)
	require.NoError(t, os.WriteFile(filepath.Join(fx.repo, config.InRepoConfigDirName, "config.toml"), []byte(body), 0o644))
	inst, sp := wokenProvisionInstance(t, fx)
	var probes, launches atomic.Int32
	identityProbeAnswers(sp, agentServerAliveMark, &probes, &launches)
	dial := sp.startTunnelFn
	var hostBack atomic.Bool
	sp.startTunnelFn = func(addr string) (*AgentServerEndpoint, error) {
		if !hostBack.Load() {
			return nil, errors.New("the tunnel could not be re-established")
		}
		return dial(addr)
	}

	_, err := inst.RestartDeadAgentServer(t.Context(), func(*Instance) error { return nil }, OpNone)
	require.Error(t, err)
	require.True(t, inst.IsPaused())
	require.True(t, inst.PausedSnapshot().ReconnectOwed)

	hostBack.Store(true)
	require.NoError(t, inst.EnsureRemoteAwake(t.Context(), func(*Instance) error { return nil }))

	assert.False(t, inst.IsPaused())
	assert.False(t, fx.ran(t, "resume-ran.log"), "there is no resume_cmd to run")
	assert.Zero(t, launches.Load())
	inst.mu.RLock()
	defer inst.mu.RUnlock()
	assert.NotNil(t, inst.remoteClient)
}

// A deliberate idle pause is a suspended host: without resume_cmd it is still
// refused, never dialed.
func TestIdlePauseWithoutResumeCmdIsStillRefused(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "exit 0")
	body := fmt.Sprintf("backend = \"hook\"\n\n[remote_hooks]\nlaunch_cmd = %q\ndelete_cmd = %q\n", fx.launch, fx.del)
	require.NoError(t, os.WriteFile(filepath.Join(fx.repo, config.InRepoConfigDirName, "config.toml"), []byte(body), 0o644))
	inst, _ := wokenProvisionInstance(t, fx)
	inst.mu.Lock()
	inst.paused = &PausedData{Since: time.Now(), Reason: "idle for 15m"}
	inst.mu.Unlock()

	err := inst.EnsureRemoteAwake(t.Context(), nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "resume_cmd is no longer configured")
	assert.True(t, inst.IsPaused())
}
