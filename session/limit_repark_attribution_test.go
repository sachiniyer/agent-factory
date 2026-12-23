package session

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// A failed post-commit respawn re-parks the outgoing identity's wall. Its live
// attribution keeps that identity ("" is the ambient default login), while the
// wall shadow is stamped with the already-committed account, so the limit
// scheduler must read the live attribution to tell whose wall it is (#8778
// review).
func TestReparkAfterCommittedSwapKeepsTheOutgoingAttribution(t *testing.T) {
	for _, from := range []string{"", "old"} {
		inst := &Instance{Program: tmux.ProgramClaude, Account: from}
		inst.SetLimitReached(time.Time{})
		inst.mu.Lock()
		inst.Account = "work" // the committed identity checkpoint
		inst.inFlightOp = OpRespawning
		inst.mu.Unlock()
		require.NoError(t, inst.ReparkLimitUnderResumeFence(time.Time{}))

		agent, account, limited := inst.LimitIdentity()
		require.True(t, limited)
		require.Equal(t, tmux.ProgramClaude, agent)
		require.Equal(t, from, account, "the re-parked wall stays the outgoing identity's")
		require.Equal(t, "work", inst.lastLimitWall.account, "the shadow names the committed account, so it cannot decide")
	}
}
