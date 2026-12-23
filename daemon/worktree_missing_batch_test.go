package daemon

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// A pass that flags many rows writes them in one storage write (#6976). Each
// write re-reads and re-serializes every stored row, so one write per flagged
// row made a 6,000-row backlog an hour of whole-file rewrites, with the tmux
// status pass waiting behind it. The per-row hook runs before the write, so in
// one write it sees none of this pass's flags on disk yet. A write per row
// would show the earlier rows already flagged.
func TestRefreshWorktreesMissing_OnePassIsOneWrite(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	const n = 25
	targets := missingWorktreeFixture(t, manager, repoID, repoPath,
		missingWorktreeGroup{"arch", n, session.Archived},
		missingWorktreeGroup{"live", 2, session.Ready})

	prev := testHookPersistInstanceData
	t.Cleanup(func() { testHookPersistInstanceData = prev })
	hooked := 0
	testHookPersistInstanceData = func(string, session.InstanceData) error {
		hooked++
		for _, target := range targets {
			rec := recordFor(t, repoID, target.instance.Title)
			require.NotNil(t, rec)
			require.False(t, rec.Worktree.Missing, "a flag landed before the pass's single write")
		}
		return nil
	}

	manager.refreshWorktreesMissing(targets)

	assert.Equal(t, n+2, hooked, "every flagged row is written")
	for _, target := range targets {
		rec := recordFor(t, repoID, target.instance.Title)
		require.NotNil(t, rec)
		assert.True(t, rec.Worktree.Missing, "%s: the batched write must make every flag durable", target.instance.Title)
	}
}

// A row refused inside the batch does not take the others down with it, and
// is queued for the next pass like any write that did not land.
func TestPersistWorktreesMissing_OneRefusalKeepsTheRest(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	targets := missingWorktreeFixture(t, manager, repoID, repoPath,
		missingWorktreeGroup{"row", 3, session.Ready})
	var instances []*session.Instance
	for _, target := range targets {
		_, changed := target.instance.RefreshWorktreeMissing()
		require.True(t, changed, "premise: the probe flags the row")
		instances = append(instances, target.instance)
	}
	// row-1 is ceded to an operation that began after its probe.
	require.NoError(t, instances[1].Transition(session.BeginArchive()))

	landed := manager.persistWorktreesMissing(repoID, instances)

	assert.Equal(t, []bool{true, false, true}, landed)
	for i, inst := range instances {
		rec := recordFor(t, repoID, inst.Title)
		require.NotNil(t, rec)
		assert.Equal(t, landed[i], rec.Worktree.Missing, inst.Title)
	}
	manager.mu.Lock()
	_, queued := manager.worktreeMissingUndurable[stableSessionKey(repoID, instances[1])]
	manager.mu.Unlock()
	assert.True(t, queued, "the ceded row is retried on a later pass")
}
