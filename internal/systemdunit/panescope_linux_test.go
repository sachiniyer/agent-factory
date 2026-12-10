//go:build linux

package systemdunit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stubSelfCgroupFile points the cgroup seam at a fixture and restores it on
// cleanup, returning the fixture path so a stubbed busctl can "move" the
// process by rewriting it.
func stubSelfCgroupFile(t *testing.T, contents string) string {
	t.Helper()
	fixture := filepath.Join(t.TempDir(), "cgroup")
	if err := os.WriteFile(fixture, []byte(contents), 0o600); err != nil {
		t.Fatalf("write cgroup fixture: %v", err)
	}
	old := selfCgroup
	selfCgroup = fixture
	t.Cleanup(func() { selfCgroup = old })
	return fixture
}

func TestSelfCgroupLeafReadsTheUnifiedLine(t *testing.T) {
	stubSelfCgroupFile(t,
		"0::/user.slice/user-1000.slice/user@1000.service/app.slice/agent-factory-tmux-server-abc123.scope\n")
	if leaf := SelfCgroupLeaf(); leaf != "agent-factory-tmux-server-abc123.scope" {
		t.Fatalf("SelfCgroupLeaf = %q, want the scope's basename", leaf)
	}
	stubSelfCgroupFile(t, "0::/\n")
	if leaf := SelfCgroupLeaf(); leaf != "/" {
		t.Fatalf("root cgroup leaf = %q, want /", leaf)
	}
	stubSelfCgroupFile(t, "5:devices:/user.slice\n1:name=systemd:/user.slice/x.scope\n")
	if leaf := SelfCgroupLeaf(); leaf != "" {
		t.Fatalf("a v1-only cgroup file must not claim a unified leaf: %q", leaf)
	}
}

// SelfInTmuxServerCgroup is the shim's gate: a pane root moves only when it
// still sits in a cgroup af runs a tmux server under. Everything else —
// tmux's own per-pane scope, an interactive session's, a hook's — is left
// exactly where the server put it.
func TestSelfInTmuxServerCgroupNamesOnlyAfServerCgroups(t *testing.T) {
	for name, tc := range map[string]struct {
		leaf string
		want bool
	}{
		"dedicated server scope":   {"agent-factory-tmux-server-deadbeef-1.scope", true},
		"per-session fallback":     {"agent-factory-tmux-fallback-xyz.scope", true},
		"adopted legacy server":    {"agent-factory-daemon.service", true},
		"tmux's own pane scope":    {"tmux-spawn-3f8a4c11-1111-2222-3333-444455556666.scope", false},
		"af's own pane scope":      {"af-pane-4242-abc.scope", false},
		"an interactive session":   {"session-3.scope", false},
		"a hook scope":             {"af-hook-s1-g-0.scope", false},
		"a service that is not af": {"app-org.gnome.Terminal.scope", false},
		"the root cgroup":          {"/", false},
	} {
		t.Run(name, func(t *testing.T) {
			stubSelfCgroupFile(t, "0::/user.slice/user-1000.slice/"+tc.leaf+"\n")
			if got := SelfInTmuxServerCgroup(); got != tc.want {
				t.Fatalf("SelfInTmuxServerCgroup under %q = %v, want %v", tc.leaf, got, tc.want)
			}
		})
	}
}

// TestMoveSelfIntoTransientScopeAsksForPIDsSelf is the #8113 mechanism at its
// smallest: the call must carry the shim's own pid in PIDs, and the move
// succeeds once the kernel shows the process has left the cgroup it was in.
func TestMoveSelfIntoTransientScopeAsksForPIDsSelf(t *testing.T) {
	fixture := stubSelfCgroupFile(t,
		"0::/user.slice/user-1000.slice/user@1000.service/app.slice/agent-factory-tmux-server-deadbeef-1.scope\n")
	var gotUnit, gotDesc string
	var gotPID int
	old := busctlStartTransientScope
	busctlStartTransientScope = func(ctx context.Context, unit, description string, pid int) error {
		gotUnit, gotDesc, gotPID = unit, description, pid
		if err := os.WriteFile(fixture, []byte("0::/user.slice/app.slice/"+unit+"\n"), 0o600); err != nil {
			t.Fatalf("simulate attach: %v", err)
		}
		return nil
	}
	t.Cleanup(func() { busctlStartTransientScope = old })

	unit := "af-pane-4242-x1y2.scope"
	if err := MoveSelfIntoTransientScope(unit, "af pane agent 4242", 2*time.Second); err != nil {
		t.Fatalf("MoveSelfIntoTransientScope: %v", err)
	}
	if gotUnit != unit || gotPID != os.Getpid() {
		t.Fatalf("StartTransientUnit carried unit %q pid %d, want %s / own pid", gotUnit, gotPID, unit)
	}
	if !strings.Contains(gotDesc, "af pane agent") {
		t.Fatalf("scope description %q does not say what it holds", gotDesc)
	}
}

// A nil move means "left the entry cgroup", not "landed in ours": tmux 3.4+
// queues its own attach for the same pid, and if that one is what lands, the
// pane still ends in a scope of its own.
func TestMoveSelfIntoTransientScopeAcceptsARacingMove(t *testing.T) {
	fixture := stubSelfCgroupFile(t,
		"0::/user.slice/app.slice/agent-factory-tmux-server-deadbeef-1.scope\n")
	old := busctlStartTransientScope
	busctlStartTransientScope = func(ctx context.Context, unit, description string, pid int) error {
		return os.WriteFile(fixture, []byte("0::/user.slice/app.slice/tmux-spawn-3f8a4c11.scope\n"), 0o600)
	}
	t.Cleanup(func() { busctlStartTransientScope = old })

	if err := MoveSelfIntoTransientScope("af-pane-4242-x1y2.scope", "", 2*time.Second); err != nil {
		t.Fatalf("a move that ended under tmux's own racing scope errored: %v", err)
	}
}

// A failed call fails open at the shim: the caller launches anyway, so the
// error has to say what happened rather than pretend success.
func TestMoveSelfIntoTransientScopeReportsAFailedCall(t *testing.T) {
	stubSelfCgroupFile(t, "0::/user.slice/app.slice/agent-factory-tmux-server-x.scope\n")
	old := busctlStartTransientScope
	busctlStartTransientScope = func(ctx context.Context, unit, description string, pid int) error {
		return errors.New("Call failed: Could not activate remote peer")
	}
	t.Cleanup(func() { busctlStartTransientScope = old })

	err := MoveSelfIntoTransientScope("af-pane-4242-x.scope", "", time.Second)
	if err == nil || !strings.Contains(err.Error(), "Could not activate remote peer") {
		t.Fatalf("a refused StartTransientUnit must surface as an error, got %v", err)
	}
}

// StartTransientUnit replies before the attach lands; if it never lands the
// shim cannot wait forever — the pane still has to launch.
func TestMoveSelfIntoTransientScopeBoundsTheWaitForAttach(t *testing.T) {
	stubSelfCgroupFile(t, "0::/user.slice/app.slice/agent-factory-tmux-server-x.scope\n")
	called := false
	old := busctlStartTransientScope
	busctlStartTransientScope = func(ctx context.Context, unit, description string, pid int) error {
		called = true
		return nil
	}
	t.Cleanup(func() { busctlStartTransientScope = old })

	start := time.Now()
	err := MoveSelfIntoTransientScope("af-pane-4242-x.scope", "", 60*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("an attach that never lands must error, got %v", err)
	}
	if !called {
		t.Fatal("the wait timed out without ever asking for the scope")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("a 60ms bound took %s — the wait is unbounded", elapsed)
	}
}

func TestMoveSelfIntoTransientScopeRejectsANonScopeName(t *testing.T) {
	called := false
	old := busctlStartTransientScope
	busctlStartTransientScope = func(ctx context.Context, unit, description string, pid int) error {
		called = true
		return nil
	}
	t.Cleanup(func() { busctlStartTransientScope = old })

	err := MoveSelfIntoTransientScope("af-pane-4242.service", "", time.Second)
	if err == nil || !strings.Contains(err.Error(), ".scope") {
		t.Fatalf("a non-.scope unit name must be refused before any call, got %v", err)
	}
	if called {
		t.Fatal("a malformed unit name still reached the manager")
	}
}

// The busctl argv is the contract with systemd: StartTransientUnit's
// 'ssa(sv)a(sa(sv))' spelling with PIDs as an au array of one pid, mode fail,
// and an empty aux list.
func TestBusctlStartTransientScopeArgv(t *testing.T) {
	var argv string
	dir := t.TempDir()
	logPath := filepath.Join(dir, "busctl.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >>" + logPath + "\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "busctl"), []byte(script), 0o700); err != nil {
		t.Fatalf("write busctl shim: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Exercise the PRODUCTION busctl invocation over the PATH shim: the argv
	// it logs is the contract this package makes with the manager.
	if err := busctlStartTransientScope(context.Background(), "af-pane-9-x.scope", "af pane agent 9", 4242); err != nil {
		t.Fatalf("busctl call failed: %v", err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read busctl argv: %v", err)
	}
	argv = strings.TrimSpace(string(raw))
	for _, want := range []string{
		"--user",
		"org.freedesktop.systemd1.Manager StartTransientUnit ssa(sv)a(sa(sv))",
		"af-pane-9-x.scope fail",
		"PIDs au 1 4242",
	} {
		if !strings.Contains(argv, want) {
			t.Fatalf("busctl argv %q does not contain %q", argv, want)
		}
	}
}
