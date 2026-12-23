package daemon

import (
	"fmt"
	"testing"

	"github.com/sachiniyer/agent-factory/session"
)

// A host that did not answer the kept-workspace check is a wait for that host,
// not a failed attempt (#8737): it never spends the structural budget toward a
// durable give-up, so recovery is still there when the host comes back.
func TestKeptWorkspaceNoAnswerIsAWait(t *testing.T) {
	err := fmt.Errorf("restore: %w", fmt.Errorf("refusing to replace the sandbox: %w", session.ErrKeptWorkspaceUnanswered))
	if got := lostRestoreEnvironmentalClass(err); got != lostRestoreEnvErrno {
		t.Fatalf("class = %v, want the unbounded environmental wait", got)
	}
	var st lostRestoreState
	for range lostRestoreMaxAttempts * 3 {
		if _, _, absorbed := st.armEnvironmentalRetry(lostRestoreEnvironmentalClass(err)); !absorbed {
			t.Fatal("a host that does not answer exhausted a budget")
		}
	}
}
