package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session/git"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// `af sessions kill --forget-record` (#8265) eligibility verdict, exercised at
// the data level through ForgetKillVerdictData — the ghost-row half of the
// engine, sharing its arms with Instance.ForgetKillVerdict. The contract:
// ForgetKillEligible only for rows af cannot otherwise kill (needs-operator,
// identity-refused, lost/dead); ForgetKillKillable for rows a plain
// `af sessions kill` settles (so the flag never becomes a lazy kill);
// ForgetKillUnproven when neither can be proven.

func forgetTestRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(repo, 0755))
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	return repo
}

// A durable needs-operator mark makes the row eligible outright — the mark is
// the persisted proof that an earlier kill already refused in a way no retry
// settles.
func TestForgetKillVerdictData_NeedsOperatorMarkIsEligible(t *testing.T) {
	mark := &KillNeedsOperatorData{
		Kind:     KillNeedsOperatorIdentity,
		Path:     "/archived/row",
		Occupant: "refs/heads/agent/other",
		Refusal:  "refusing to remove /archived/row: git registers it with branch \"refs/heads/agent/other\"",
		At:       time.Now(),
	}
	data := &InstanceData{
		Title:             "marked",
		UserKilled:        true,
		KillNeedsOperator: mark,
	}

	verdict, detail, occupant := ForgetKillVerdictData(data)
	assert.Equal(t, ForgetKillEligible, verdict)
	assert.Equal(t, mark.Refusal, detail, "the stored refusal is the detail the operator sees")
	assert.Equal(t, mark.Occupant, occupant, "the recorded occupant carries through to the output")
}

// A live (running/ready) session is refused as killable — the flag exists so
// it never becomes a lazy kill.
func TestForgetKillVerdictData_LiveRowIsKillable(t *testing.T) {
	for _, lv := range []Liveness{LiveRunning, LiveReady} {
		data := &InstanceData{Title: "live", Liveness: lv}
		verdict, detail, _ := ForgetKillVerdictData(data)
		assert.Equal(t, ForgetKillKillable, verdict, "liveness %v", lv)
		assert.Contains(t, detail, "af sessions kill")
	}
}

// Lost and dead rows are the ones af cannot otherwise kill — eligible.
func TestForgetKillVerdictData_LostAndDeadRowsAreEligible(t *testing.T) {
	for _, lv := range []Liveness{LiveLost, LiveDead} {
		data := &InstanceData{Title: "gone", Liveness: lv}
		verdict, detail, _ := ForgetKillVerdictData(data)
		assert.Equal(t, ForgetKillEligible, verdict, "liveness %v", lv)
		assert.Contains(t, detail, "lost/dead")
	}
}

// An archived row whose recorded worktree is conclusively absent has a kill
// that settles normally — refused as killable, never a lazy kill for a
// restartable archive.
func TestForgetKillVerdictData_ArchivedWithAbsentTreeIsKillable(t *testing.T) {
	data := &InstanceData{
		Title:    "arch",
		Liveness: LiveArchived,
		Worktree: GitWorktreeData{
			RepoPath:     forgetTestRepo(t),
			WorktreePath: filepath.Join(t.TempDir(), "long-gone"),
			BranchName:   "af/arch",
		},
	}
	verdict, detail, _ := ForgetKillVerdictData(data)
	assert.Equal(t, ForgetKillKillable, verdict)
	assert.Contains(t, detail, "killed normally")
}

// An archived OFF-BOX row (docker/ssh/sandbox/hook) records no local worktree
// — its kill settles the record through the backend's own teardown, so the
// verdict refuses it as killable, not eligible (#8286 Codex).
func TestForgetKillVerdictData_OffBoxArchivedIsKillable(t *testing.T) {
	data := &InstanceData{
		Title:       "offbox",
		BackendType: "docker",
		Status:      Archived,
		Liveness:    LiveArchived,
	}
	verdict, detail, _ := ForgetKillVerdictData(data)
	assert.Equal(t, ForgetKillKillable, verdict)
	assert.Contains(t, detail, "af sessions kill")
}

// The materialized twin: a docker archived row loads with NO daemon-side
// worktree handle — the verdict must classify, never dereference the nil
// worktree (#8286 Codex repro).
func TestForgetKillVerdict_OffBoxArchivedMaterializedIsKillable(t *testing.T) {
	inst, err := FromInstanceData(InstanceData{
		Title:       "offbox",
		BackendType: "docker",
		Status:      Archived,
		Liveness:    LiveArchived,
	})
	require.NoError(t, err)
	verdict, detail, _ := inst.ForgetKillVerdict()
	assert.Equal(t, ForgetKillKillable, verdict)
	assert.Contains(t, detail, "af sessions kill")
}

// A tombstoned row with no af-owned local worktree in its record settles its
// kill without a cleanup — killable, not a forget target.
func TestForgetKillVerdictData_TombstoneWithoutWorktreeIsKillable(t *testing.T) {
	data := &InstanceData{Title: "reaped", UserKilled: true}
	verdict, _, _ := ForgetKillVerdictData(data)
	assert.Equal(t, ForgetKillKillable, verdict)
}

// An unresolved relocation recovery owns the row's repair — not the identity
// refusal this flag serves — so the verdict cannot be proven.
func TestForgetKillVerdictData_RelocationRecoveryIsUnproven(t *testing.T) {
	data := &InstanceData{
		Title:      "recovering",
		UserKilled: true,
		Worktree: GitWorktreeData{
			RepoPath:           "/repo",
			WorktreePath:       "/repo-wt",
			RelocationRecovery: &GitWorktreeRelocationRecoveryData{State: git.RelocationRecoveryStalled},
		},
	}
	verdict, detail, _ := ForgetKillVerdictData(data)
	assert.Equal(t, ForgetKillUnproven, verdict)
	assert.Contains(t, detail, "relocation recovery")
}

// A tombstoned row whose recorded path now holds a DIFFERENT repo's worktree
// is the identity refusal --forget-record exists for — eligible, with the
// occupant named.
func TestForgetKillVerdictData_TombstonedForeignOccupantIsEligible(t *testing.T) {
	repo := forgetTestRepo(t)
	foreign := forgetTestRepo(t)
	foreignWt := filepath.Join(t.TempDir(), "foreign-wt")
	out, err := exec.Command("git", "-C", foreign, "worktree", "add", "-b", "other/branch", foreignWt).CombinedOutput()
	require.NoError(t, err, string(out))

	data := &InstanceData{
		Title:      "stolen-path",
		UserKilled: true,
		Worktree: GitWorktreeData{
			RepoPath:     repo,
			WorktreePath: foreignWt,
			BranchName:   "af/stolen-path",
		},
	}
	verdict, detail, occupant := ForgetKillVerdictData(data)
	assert.Equal(t, ForgetKillEligible, verdict)
	assert.NotEmpty(t, detail)
	assert.Equal(t, "other/branch", occupant, "an identity verdict names the occupant")
}

// A tombstoned row whose recorded path is empty on disk has a kill that
// settles through the ordinary cleanup — killable, not a forget target.
func TestForgetKillVerdictData_TombstonedAbsentPathIsKillable(t *testing.T) {
	data := &InstanceData{
		Title:      "gone-tree",
		UserKilled: true,
		Worktree: GitWorktreeData{
			RepoPath:     forgetTestRepo(t),
			WorktreePath: filepath.Join(t.TempDir(), "missing"),
			BranchName:   "af/gone-tree",
		},
	}
	verdict, _, _ := ForgetKillVerdictData(data)
	assert.Equal(t, ForgetKillKillable, verdict)
}

// ForgetRecordWorkspace reports the worktree path first — the workspace the
// verdict weighed — falling back through the record's other path fields.
func TestForgetRecordWorkspace_PrefersWorktreePath(t *testing.T) {
	data := InstanceData{
		Path: "/recorded/path",
		Worktree: GitWorktreeData{
			RepoPath:     "/repo",
			WorktreePath: "/the/worktree",
		},
	}
	assert.Equal(t, "/the/worktree", ForgetRecordWorkspace(data))

	data.Worktree.WorktreePath = ""
	assert.Equal(t, "/recorded/path", ForgetRecordWorkspace(data))

	data.Path = ""
	assert.Equal(t, "/repo", ForgetRecordWorkspace(data))

	data.Worktree.RepoPath = ""
	assert.Empty(t, ForgetRecordWorkspace(data))
}
