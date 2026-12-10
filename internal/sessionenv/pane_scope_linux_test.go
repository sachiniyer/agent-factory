//go:build linux

package sessionenv

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// stubPaneScopeSeams installs test doubles over the cgroup read and the move
// itself, and restores them on cleanup.
func stubPaneScopeSeams(t *testing.T, inServerCgroup bool) {
	t.Helper()
	oldIn, oldMove, oldBound := selfInTmuxServerCgroup, moveSelfIntoTransientScope, paneScopeMoveBound
	selfInTmuxServerCgroup = func() bool { return inServerCgroup }
	paneScopeMoveBound = 5 * time.Second
	t.Cleanup(func() {
		selfInTmuxServerCgroup, moveSelfIntoTransientScope, paneScopeMoveBound = oldIn, oldMove, oldBound
	})
}

// The shim asks for one transient scope holding its own pid, named under
// PaneScopeUnitPrefix, only when it is a pane root still inside an af tmux
// server's cgroup (#8113).
func TestPaneRootMovesItselfIntoAFreshScope(t *testing.T) {
	t.Setenv("TMUX_PANE", "%7")
	stubPaneScopeSeams(t, true)
	var unit, description string
	var bound time.Duration
	moveSelfIntoTransientScope = func(u, desc string, b time.Duration) error {
		unit, description, bound = u, desc, b
		return nil
	}

	movePaneRootIntoOwnScope()

	if !strings.HasPrefix(unit, "af-pane-"+strconv.Itoa(os.Getpid())+"-") || !strings.HasSuffix(unit, ".scope") {
		t.Fatalf("pane scope unit %q is not af-pane-<pid>-<nonce>.scope", unit)
	}
	if bound != 5*time.Second {
		t.Fatalf("move bound = %s, want the test's stubbed bound", bound)
	}
	if !strings.Contains(description, strconv.Itoa(os.Getpid())) {
		t.Fatalf("scope description %q does not name the pane root pid", description)
	}
}

// A pane tmux has already moved, or one on a server af did not scope, is left
// exactly where it is.
func TestPaneRootSkipsTheMoveOutsideAnAfServerCgroup(t *testing.T) {
	t.Setenv("TMUX_PANE", "%7")
	stubPaneScopeSeams(t, false)
	moveSelfIntoTransientScope = func(u, desc string, b time.Duration) error {
		t.Fatalf("move called outside an af server cgroup: unit %q", u)
		return nil
	}
	movePaneRootIntoOwnScope()
}

// The shim's move is for pane roots only: a marker invocation outside a pane
// has no business relocating its process.
func TestPaneRootSkipsTheMoveWithoutAPane(t *testing.T) {
	stubPaneScopeSeams(t, true)
	moveSelfIntoTransientScope = func(u, desc string, b time.Duration) error {
		t.Fatalf("move called with TMUX_PANE unset: unit %q", u)
		return nil
	}
	movePaneRootIntoOwnScope()
}

// A failed move must not refuse the pane — and the one named warning it gets
// reaches both the pane's stderr and the AF log.
func TestPaneScopeMoveFailureWarnsAndFailsOpen(t *testing.T) {
	t.Setenv("TMUX_PANE", "%7")
	stubPaneScopeSeams(t, true)
	moveSelfIntoTransientScope = func(u, desc string, b time.Duration) error {
		return errors.New("Call failed: Connection refused")
	}

	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	// Capture the pane-visible half on stderr.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	oldStderr := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = oldStderr }()

	movePaneRootIntoOwnScope()

	os.Stderr = oldStderr
	_ = w.Close()
	stderrOut, _ := io.ReadAll(r)
	_ = r.Close()
	if !strings.Contains(string(stderrOut), paneScopeWarningName) || !strings.Contains(string(stderrOut), "Connection refused") {
		t.Fatalf("stderr warning = %q, want %q plus the cause", stderrOut, paneScopeWarningName)
	}
	data, err := os.ReadFile(filepath.Join(home, "agent-factory.log"))
	if err != nil {
		t.Fatalf("the named warning never reached agent-factory.log: %v", err)
	}
	if !strings.Contains(string(data), paneScopeWarningName) {
		t.Fatalf("agent-factory.log does not name %q:\n%s", paneScopeWarningName, data)
	}
}
