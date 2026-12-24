package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cmd_test "github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/move"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// #8656 (independent review P2 1): a local row mid-move belongs to the move's
// recovery. Its load touches no tmux — a held move runs no agent after a
// restart, and a rollback is left to relaunch it exactly once, through the
// Lost restore once recovery lowers the fence. The same row without a move
// record restores its tmux on load, as every local row does.
func TestFromInstanceData_MovingLocalRowStartsNothing(t *testing.T) {
	log.Initialize(false)
	defer log.Close()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())

	repoRoot := initTempGitRepo(t)
	gitOut(t, repoRoot, "config", "user.email", "test@test.com")
	gitOut(t, repoRoot, "config", "user.name", "test")
	gitOut(t, repoRoot, "commit", "--allow-empty", "-m", "initial")
	const branch = "af/moving"
	gitOut(t, repoRoot, "branch", branch)
	const agentName = "af_moving"
	worktreePath := filepath.Join(t.TempDir(), "repo-moving")
	require.NoError(t, os.MkdirAll(worktreePath, 0o755))
	branchCreatedByUs := true

	for _, moving := range []bool{true, false} {
		var newSessions int
		var spawns, commands []string
		inner := deadPaneAwareExec(map[string]bool{agentName: true},
			recordingExec(map[string]bool{agentName: true}, &newSessions, &spawns))
		mock := cmd_test.MockCmdExec{
			RunFunc: func(cmd *exec.Cmd) error {
				commands = append(commands, cmd.String())
				return inner.Run(cmd)
			},
			OutputFunc: func(cmd *exec.Cmd) ([]byte, error) {
				commands = append(commands, cmd.String())
				return inner.Output(cmd)
			},
		}
		pty := persistPtyFactory{t: t, cmdExec: mock}
		prev := restoreTmuxSession
		restoreTmuxSession = func(name, program string) *tmux.TmuxSession {
			return tmux.NewTmuxSessionFromSanitizedNameWithDeps(name, program, pty, mock)
		}

		data := InstanceData{
			ID: "moving-id", Title: "moving", Path: repoRoot, Branch: branch, Program: tmux.ProgramCodex,
			Status: Running, BackendType: "local", TmuxName: agentName,
			Tabs: []TabData{{Name: "agent", Kind: TabKindAgent, TmuxName: agentName}},
			Worktree: GitWorktreeData{RepoPath: repoRoot, WorktreePath: worktreePath, SessionName: "moving",
				BranchName: branch, BranchCreatedByUs: &branchCreatedByUs},
		}
		if moving {
			data.Move = NewMoveRecord(data, "remote", time.Now())
			data.Move.Phase = move.PhaseProvisioning
		}
		restored, err := FromInstanceData(data)
		restoreTmuxSession = prev
		require.NoError(t, err)
		if !moving {
			assert.NotEmpty(t, commands, "premise: an ordinary local row does restore its tmux on load")
			continue
		}
		assert.Empty(t, commands, "a moving row must not touch tmux on load")
		assert.Zero(t, newSessions, "nor start an agent")
		assert.True(t, restored.Started(), "it stays materialized for the Lost restore to relaunch once recovery settles it")
		assert.Equal(t, OpMoving, restored.GetInFlightOp())
		assert.Error(t, restored.ValidateRuntimeAction(RuntimeActionRecoverLost), "the fence keeps the Lost restore off a held move")
	}
}
