package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The pending-kill state on a tombstoned row (#8381).

func failKill(inst *Instance, times int, err error) *KillPendingData {
	var pending *KillPendingData
	for range times {
		pending = inst.NoteKillFailure(err)
	}
	return pending
}

func TestKillPendingIsOnTheRowExactlyWhileItIsTombstoned(t *testing.T) {
	inst := &Instance{ID: "id-1", Title: "worker", backend: &HookBackend{}, liveness: LiveReady}
	raw, err := json.Marshal(inst.ToInstanceData())
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "kill_pending")
	assert.Nil(t, inst.NoteKillFailure(errors.New("down")), "only a recorded kill can fail to finish")

	at := time.Unix(1_800_000_000, 0).UTC()
	inst.StampKillPending(at)
	assert.Nil(t, inst.KillPendingSnapshot(), "a stamp is not the kill")
	inst.MarkUserKilled()
	inst.StampKillPending(at.Add(time.Hour))
	assert.Equal(t, &KillPendingData{Since: at, State: KillPendingRecorded}, inst.KillPendingSnapshot(),
		"a second kill does not restart the age")

	failKill(inst, 2, fmt.Errorf("%w: first\nsecond\x1b[31m %s", ErrWorkspaceStateUnknown, strings.Repeat("x", 2000)))
	stored := inst.ToInstanceData().ForStorage()
	raw, err = json.Marshal(stored)
	require.NoError(t, err)
	var row struct {
		KillPending map[string]any `json:"kill_pending"`
	}
	require.NoError(t, json.Unmarshal(raw, &row))
	assert.Equal(t, "retrying", row.KillPending["state"])
	assert.EqualValues(t, 2, row.KillPending["failures"])
	assert.Equal(t, "2027-01-15T08:00:00Z", row.KillPending["since"])
	cause := row.KillPending["last_cause"].(string)
	assert.LessOrEqual(t, len([]rune(cause)), 512)
	assert.NotContains(t, cause, "\n")
	assert.NotContains(t, cause, "\x1b")

	restored, err := FromInstanceData(InstanceData{ID: "id-1", Title: "worker", BackendType: "docker", UserKilled: true, KillPending: stored.KillPending})
	require.NoError(t, err)
	assert.Equal(t, inst.KillPendingSnapshot(), restored.KillPendingSnapshot(), "a restart keeps the age and the count")

	legacy, err := FromInstanceData(InstanceData{ID: "id-2", Title: "old", BackendType: "docker", UserKilled: true})
	require.NoError(t, err)
	raw, err = json.Marshal(legacy.ToInstanceData().KillPending)
	require.NoError(t, err)
	assert.JSONEq(t, `{"state":"recorded","failures":0}`, string(raw), "an unknown age is left out")
}

func TestKillPendingNamesTheWayOutOnlyWhenForgetRecordWouldTakeIt(t *testing.T) {
	unknown := fmt.Errorf("%w: timed out", ErrWorkspaceStateUnknown)
	killed := func(title string, backend Backend) *Instance {
		inst := &Instance{Title: title, backend: backend, repoIdentityPath: "/srv/my repo", liveness: LiveLost}
		inst.MarkUserKilled()
		return inst
	}

	t.Run("off-box", func(t *testing.T) {
		for name, backend := range map[string]Backend{
			"hook": &HookBackend{}, "ssh": &sshBackend{}, "sandbox": &sandboxBackend{},
		} {
			inst := killed("-gone", backend)
			early := failKill(inst, cleanupRetryEscalationThreshold-1, unknown)
			assert.Equal(t, KillPendingRetrying, early.State, name)
			assert.Empty(t, early.Remedy, "%s: the cause may still heal", name)

			late := failKill(inst, 1, unknown)
			assert.Equal(t, KillPendingFailing, late.State, name)
			assert.Equal(t, "once you have confirmed its sandbox is gone, run "+
				"`af sessions kill --repo '/srv/my repo' --forget-record -- -gone` to drop af's record", late.Remedy, name)
		}
	})

	t.Run("refused", func(t *testing.T) {
		pending := failKill(killed("boxed", &dockerBackend{}), cleanupRetryEscalationThreshold, unknown)
		assert.Equal(t, KillPendingFailing, pending.State)
		assert.Empty(t, pending.Remedy, "docker answers on this host, so --forget-record refuses the row")
	})

	t.Run("local", func(t *testing.T) {
		inst := killed("stolen", &LocalBackend{})
		pending := failKill(inst, cleanupRetryEscalationThreshold, unknown)
		assert.Empty(t, pending.Remedy, "a local row without proof is refused")

		inst.SetKillNeedsOperator(NewKillNeedsOperatorData(ErrCleanupHandleUnusable, "/srv/wt", time.Now()))
		pending = failKill(inst, 1, ErrCleanupHandleUnusable)
		assert.Equal(t, KillPendingStopped, pending.State)
		assert.Equal(t, KillForgetRemedy(inst.ToInstanceData()), pending.Remedy)
		assert.Contains(t, pending.Remedy, "inspect the path and resolve the refusal")
		assert.Contains(t, pending.Remedy, "--forget-record -- stolen")
		assert.NotContains(t, pending.Remedy, "sandbox")
	})
}

// An ssh_command is the operator's own, and a row reaches clients it never does.
func TestKillPendingCauseLeavesOutTheSSHCommand(t *testing.T) {
	const sshCmd = `ssh -J jump.internal "dev box"`
	inst := &Instance{Title: "s", backend: &sandboxBackend{provisioner: &sandboxProvisioner{sshCmd: sshCmd}}}
	inst.MarkUserKilled()
	pending := inst.NoteKillFailure(fmt.Errorf("%w: %q timed out after 30s", ErrWorkspaceStateUnknown, sshCmd))
	assert.NotContains(t, pending.LastCause, "jump.internal")
	assert.Contains(t, pending.LastCause, "ssh timed out after 30s")
}

func TestKillPendingSummary(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	since := now.Add(-12 * time.Hour)
	for want, pending := range map[string]*KillPendingData{
		"":                     nil,
		"kill pending":         {State: KillPendingRecorded},
		"kill pending for 12h": {Since: since, State: KillPendingRecorded},
		"kill retrying · 1 failed attempt in 12h":         {Since: since, State: KillPendingRetrying, Failures: 1},
		"kill keeps failing · 118 failed attempts in 12h": {Since: since, State: KillPendingFailing, Failures: 118},
		"kill stopped · 2 failed attempts":                {State: KillPendingStopped, Failures: 2},
		"kill retrying · 2 failed attempts":               {State: "someday", Failures: 2},
	} {
		assert.Equal(t, want, pending.Summary(now))
	}
}

// The daemon reaps again for as long as the host does not answer, through the
// same provisioner.
func TestSandboxReapLogsEachFailureOnce(t *testing.T) {
	var logged bytes.Buffer
	previous := log.ErrorLog.Writer()
	log.ErrorLog.SetOutput(&logged)
	t.Cleanup(func() { log.ErrorLog.SetOutput(previous) })

	p := &sandboxProvisioner{sshCmd: stubSSH(t, "exit 255"), sessionDir: "/remote/dir", remotePID: "123"}
	for range 3 {
		require.Error(t, p.reap())
	}
	assert.Equal(t, 1, strings.Count(logged.String(), "sandbox runtime:"), logged.String())

	p.sshCmd = stubSSH(t, "echo 'host key changed' >&2; exit 255")
	for range 3 {
		require.Error(t, p.reap())
	}
	assert.Equal(t, 2, strings.Count(logged.String(), "sandbox runtime:"), logged.String())
}

// A tombstoned row on a real foreign checkout: the local verdict proves the kill
// refuses on identity without any recorded mark.
func TestKillPendingLocalForeignOccupantIsForgettable(t *testing.T) {
	repo, foreign := forgetTestRepo(t), forgetTestRepo(t)
	worktree := filepath.Join(t.TempDir(), "foreign-wt")
	out, err := exec.Command("git", "-C", foreign, "worktree", "add", "-b", "other/branch", worktree).CombinedOutput()
	require.NoError(t, err, string(out))
	data := InstanceData{Title: "stolen", UserKilled: true, Worktree: GitWorktreeData{
		RepoPath: repo, WorktreePath: worktree, BranchName: "af/stolen",
	}}
	inst, err := FromInstanceData(data)
	require.NoError(t, err)
	pending := failKill(inst, cleanupRetryEscalationThreshold, fmt.Errorf("%w: refused", ErrWorkspaceStateUnknown))
	require.Nil(t, inst.KillNeedsOperator())
	assert.Equal(t, KillPendingFailing, pending.State)
	assert.Contains(t, pending.Remedy, "--forget-record -- stolen")
}
