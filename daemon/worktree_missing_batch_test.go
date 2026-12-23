package daemon

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/config"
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
	var owed []owedWorktreeWrite
	for _, target := range targets {
		_, changed := target.instance.RefreshWorktreeMissing()
		require.True(t, changed, "premise: the probe flags the row")
		instances = append(instances, target.instance)
		owed = append(owed, owedWorktreeWrite{instance: target.instance})
	}
	// row-1 is ceded to an operation that began after its probe.
	require.NoError(t, instances[1].Transition(session.BeginArchive()))

	landed := manager.persistWorktreesMissing(repoID, owed, true)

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

// drainEvents counts the events already waiting on a subscription.
func drainEvents(events <-chan agentproto.Event) int {
	n := 0
	for {
		select {
		case <-events:
			n++
		default:
			return n
		}
	}
}

// A write that fails for the whole file is the file's failure, not each row's:
// a full disk or a read-only remount must not log and announce every owed row
// on every one-second pass (#6976 review). The pass logs one line, announces
// each transition once, holds the repo's next attempt for the retry wait, and
// lands every flag once the file accepts writes again.
func TestRefreshWorktreesMissing_FileWriteFailureIsBackedOff(t *testing.T) {
	now := time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC)
	prevNow := nowFunc
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = prevNow })

	manager, logs, repoID, repoPath := newStatusTestManagerCapturingLogs(t)
	const n = 25
	targets := missingWorktreeFixture(t, manager, repoID, repoPath,
		missingWorktreeGroup{"arch", n, session.Archived})
	path, err := config.RepoInstancesPath(repoID)
	require.NoError(t, err)
	good, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o644))

	prev := testHookPersistInstanceData
	t.Cleanup(func() { testHookPersistInstanceData = prev })
	attempts := 0
	testHookPersistInstanceData = func(string, session.InstanceData) error { attempts++; return nil }
	_, events := manager.events.subscribe()

	manager.refreshWorktreesMissing(targets)
	assert.Equal(t, n, attempts, "the first pass tries the write")
	assert.Equal(t, n, drainEvents(events), "each transition is announced once")
	assert.Equal(t, 1, strings.Count(logs.warnings.String(), "failed to persist worktree-missing state"),
		"a whole-file failure logs one line for the repo")

	for pass := 0; pass < 3; pass++ {
		now = now.Add(time.Second)
		manager.refreshWorktreesMissing(targets)
	}
	assert.Equal(t, n, attempts, "no second attempt inside the retry wait")
	assert.Zero(t, drainEvents(events), "a retry of an announced flag announces nothing")
	assert.Equal(t, 1, strings.Count(logs.warnings.String(), "failed to persist worktree-missing state"))

	require.NoError(t, os.WriteFile(path, good, 0o644))
	now = now.Add(worktreeMissingWriteRetry)
	manager.refreshWorktreesMissing(targets)
	assert.Equal(t, 2*n, attempts, "the wait over, the write is tried again")
	assert.Zero(t, drainEvents(events))
	for _, target := range targets {
		rec := recordFor(t, repoID, target.instance.Title)
		require.NotNil(t, rec)
		assert.True(t, rec.Worktree.Missing, "%s: every flag lands once the file accepts writes", target.instance.Title)
	}
	manager.mu.Lock()
	assert.Empty(t, manager.worktreeMissingUndurable, "nothing is left owed")
	manager.mu.Unlock()
}
