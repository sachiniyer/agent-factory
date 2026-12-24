package daemon

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/move"
)

// TestMoveRecoveryClaimsOnlyWhileItHoldsTheOpLock (#8728 review): the poll
// used to claim a row for recovery before its goroutine tried the op lock, and
// a kill that asked in that gap was told the daemon was settling the move
// although the goroutine then missed the lock and did nothing. The lock is now
// taken first, so a row another operation holds is not claimed at all.
func TestMoveRecoveryClaimsOnlyWhileItHoldsTheOpLock(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	f := newMoveFixture(t, repoPath, 0)
	f.register(t, manager, repoID, "mover", move.PhaseStarting)
	key := daemonInstanceKey(repoID, "mover")

	lock := manager.opLockFor(key)
	lock.Lock() // a restore or a kill holds the session
	manager.RecoverMoves()
	require.False(t, manager.moves.isRecovering(key), "a row recovery could not lock is not reported as settling")
	require.True(t, manager.moves.idle(), "and no recovery was started for it")
	lock.Unlock()
}
