package daemon

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// What a session the manager does not hold counts as (#8972 review): a row on
// disk that could not be loaded is live; with no row left (killed) it is gone;
// before the first load has finished, or while a project's rows cannot be read,
// af cannot tell, and such a port is taken only when the pool is full.
func TestTabPort_UntrackedRank(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9103")
	f.m.mu.Lock()
	f.m.treeUnloaded = session.TreeIndex{"deferred": {Title: "deferred", Archived: true}}
	f.m.mu.Unlock()

	r := f.m.untrackedRank()
	assert.Equal(t, rankLive, r("deferred"), "a row deferred or failed to load")
	assert.Equal(t, rankClosed, r("killed"), "no row left")

	f.m.mu.Lock()
	f.m.skippedRepos = []SkippedRepo{{RepoID: "unreadable"}}
	f.m.mu.Unlock()
	r = f.m.untrackedRank()
	assert.Equal(t, rankLive, r("deferred"))
	assert.Equal(t, rankUnknown, r("killed"), "a project's rows cannot be read")

	f.m.mu.Lock()
	f.m.skippedRepos = nil
	f.m.ready = make(chan struct{}) // the first load has not finished
	f.m.mu.Unlock()
	r = f.m.untrackedRank()
	assert.Equal(t, rankLive, r("deferred"))
	assert.Equal(t, rankUnknown, r("killed"), "before the first load")
}

// The early take-back, end to end: a web tab of a session whose row is deferred
// keeps its port while another web tab opens; a killed session's web tab gives
// its port up; before the first load nothing untracked is taken early, and with
// the pool full an unknown owner's port is taken as before.
func TestTabPort_EarlyTakeBackSparesUnloadedSessions(t *testing.T) {
	f := newWebTabPortFixture(t, "9100-9105")
	portOf := func(owner string) (int, bool) {
		f.m.editorPorts.mu.Lock()
		defer f.m.editorPorts.mu.Unlock()
		p, ok := f.m.editorPorts.alloc[owner]
		return p, ok
	}
	deferred := webTabPortOwner("deferred", "t1")
	dport, err := f.m.tabPortFor(f.cs, deferred)
	require.NoError(t, err)
	f.m.mu.Lock()
	f.m.treeUnloaded = session.TreeIndex{"deferred": {Title: "deferred", Archived: true}}
	f.m.mu.Unlock()

	next, err := f.m.tabPortFor(f.cs, webTabPortOwner(f.sid, "1111111111111111"))
	require.NoError(t, err)
	assert.NotEqual(t, dport, next)
	got, ok := portOf(deferred)
	assert.True(t, ok && got == dport, "a deferred session's live tab keeps its port")

	// next's tab does not exist, so it is closed; a killed session's port too.
	killed := webTabPortOwner("killed", "t1")
	kport, err := f.m.tabPortFor(f.cs, killed)
	require.NoError(t, err)
	assert.Equal(t, next, kport, "the closed tab's port is reused")
	again, err := f.m.tabPortFor(f.cs, webTabPortOwner(f.sid, "2222222222222222"))
	require.NoError(t, err)
	assert.Equal(t, kport, again, "a killed session's port is taken back early")
	_, ok = portOf(killed)
	assert.False(t, ok)

	// Startup: until the first load finishes, an untracked owner is not taken early.
	f.m.mu.Lock()
	f.m.ready = make(chan struct{})
	f.m.mu.Unlock()
	early := webTabPortOwner("unknown", "t1")
	uport, err := f.m.tabPortFor(f.cs, early)
	require.NoError(t, err)
	fresh, err := f.m.tabPortFor(f.cs, webTabPortOwner("unknown", "t2"))
	require.NoError(t, err)
	assert.NotEqual(t, uport, fresh, "an unknown owner's port is not taken early")
	got, ok = portOf(early)
	assert.True(t, ok && got == uport)

	// Fill the last port with a third unknown owner: A, B, deferred and
	// unknown/t1-t3 now hold all six. The full branch takes an unknown owner's
	// port, the lowest of equally idle ones, never the deferred session's.
	_, err = f.m.tabPortFor(f.cs, webTabPortOwner("unknown", "t3"))
	require.NoError(t, err)
	full, err := f.m.tabPortFor(f.cs, webTabPortOwner(f.sid, "3333333333333333"))
	require.NoError(t, err)
	assert.Equal(t, uport, full)
	got, ok = portOf(deferred)
	assert.True(t, ok && got == dport)
}
