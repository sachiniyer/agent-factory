package tmux

import (
	"syscall"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/proctree"
)

// killCarrierTree is a spawned carrier's cleanup: SIGKILL the carrier and
// every descendant it still has, then wait until all of them are gone.
//
// Killing the recorded carrier alone is not enough. The agent sleeper is
// `sh -c 'sleep 300 & wait'`, so a refused carrier's sh dies and its sleep
// reparents to init, still carrying the fixture's AF_HOME marker. A rerun
// inside five minutes then meets it as "captured live pid … cannot be proven
// to name this home".
//
// The tree is read from the recorded identity, never by name: only a pid that
// still has the recorded StartID is expanded, and every member is signalled
// through proctree.Signal, which re-checks its own pid and StartID first.
func killCarrierTree(t *testing.T, carrier proctree.Process) {
	t.Helper()
	snap, err := proctree.Snapshot()
	if err != nil {
		t.Errorf("cleanup: cannot snapshot processes to reap carrier pid %d: %v", carrier.PID, err)
		return
	}
	if cur, ok := snap[carrier.PID]; !ok || cur.StartID != carrier.StartID {
		return // already gone; the sweep under test reaped it and its tree
	}
	tree := proctree.TreeOf(snap, carrier.PID)
	for _, p := range tree {
		_ = proctree.Signal(p, syscall.SIGKILL)
	}
	if left := proctree.WaitForExits(tree, 5*time.Second); len(left) > 0 {
		t.Errorf("cleanup: carrier pid %d left %d process(es) alive after SIGKILL: %v", carrier.PID, len(left), left)
	}
}
