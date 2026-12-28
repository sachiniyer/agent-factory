//go:build linux

package systemdunit

import (
	"os"
	"testing"

	"github.com/sachiniyer/agent-factory/internal/proctree"
)

// TestMain limits the hook-launcher scan to this test binary and its
// descendants (#8924).
//
// In production the scan covers every process of the user, and must: a
// process with no readable argv might be a launcher mid-execve. On a CI runner,
// though, other packages' tests run at the same moment, and any of their
// processes caught between fork and exec, or while exiting, reads that way too.
// The sweep then correctly reports or waits on that process. That breaks every
// test here that pins the answer about its own fixtures: a refusal that names
// another pid, a wait that never ends, or an unknown that hides an unreachable
// manager.
//
// Every fixture these tests start is a child of this process: the stub
// launchers, the argv-less sleeper, the exiting python helper, and the real
// systemd-run. So the scope removes only processes the tests know nothing
// about. Each assertion still fails when the behaviour it pins breaks.
func TestMain(m *testing.M) {
	proctree.ArgvScanScope = isThisTestOrADescendant
	os.Exit(m.Run())
}

// isThisTestOrADescendant follows p's parent chain up to this test binary. A
// parent that cannot be read ends the walk with false. That leaves out only an
// orphan, which none of the fixtures is.
func isThisTestOrADescendant(p proctree.Process) bool {
	self := os.Getpid()
	pid, parent := p.PID, p.PPID
	for depth := 0; depth < 64; depth++ {
		if pid == self {
			return true
		}
		if parent <= 1 {
			return false
		}
		next, err := proctree.Lookup(parent)
		if err != nil {
			return false
		}
		pid, parent = next.PID, next.PPID
	}
	return false
}
