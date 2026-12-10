//go:build linux

package tmux

import (
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/systemdunit"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/log/logtest"
)

// requireRealSystemdScope gates the #8113/#8116-O5 end-to-end tests on the CI
// lane that opts into a real systemd user manager
// (AF_SYSTEMD_LIFECYCLE_TEST=1): the tools the scope machinery execs plus a
// manager that answers. Anything else is a host, not a CI lane, and skips.
func requireRealSystemdScope(t *testing.T) {
	t.Helper()
	if os.Getenv("AF_SYSTEMD_LIFECYCLE_TEST") != "1" {
		t.Skip("real systemd scope test requires AF_SYSTEMD_LIFECYCLE_TEST=1 and a systemd user manager")
	}
	for _, tool := range []string{"systemctl", "systemd-run", "busctl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is required when AF_SYSTEMD_LIFECYCLE_TEST=1: %v", tool, err)
		}
	}
	if out, err := exec.Command("systemctl", "--user", "show-environment").CombinedOutput(); err != nil {
		t.Fatalf("no reachable systemd user manager with AF_SYSTEMD_LIFECYCLE_TEST=1: %v: %s", err, out)
	}
}

// scopePropertyValue asks the manager for one property of a scope unit. ""
// covers both "the manager answered empty" and "the manager cannot know the
// property" — on systemd before 253 OOMPolicy does not exist, which is
// precisely the case where af must have launched the scope without it.
func scopePropertyValue(t *testing.T, unit, property string) string {
	t.Helper()
	out, err := exec.Command("systemctl", "--user", "show", unit, "-p", property, "--value").CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// requireScopeOOMPolicy asserts the O5 property on a scope af launched: where
// the manager knows OOMPolicy, the scope must carry continue — "stop" is the
// default an un-set scope reports, which means the property never made it.
// Where the manager is too old to know the property (before systemd 253), the
// correct shape is the absent answer, and the one named warning must have been
// logged for the refusal the launch avoided.
func requireScopeOOMPolicy(t *testing.T, warnings *logtest.Buffer, unit string) {
	t.Helper()
	switch got := scopePropertyValue(t, unit, "OOMPolicy"); got {
	case "continue":
	case "stop":
		t.Fatalf("scope %s reports OOMPolicy=stop — af omitted the property on a manager that knows it", unit)
	case "":
		if warnings == nil {
			return
		}
		if !strings.Contains(warnings.String(), oomPolicyWarningName) {
			t.Fatalf("a manager too old for OOMPolicy got no %q warning; log:\n%s", oomPolicyWarningName, warnings.String())
		}
	default:
		t.Fatalf("scope %s reports unexpected OOMPolicy %q", unit, got)
	}
}

// cgroupLeafReport extracts the final cgroup component from a pane's
// /proc/<pid>/cgroup report — the name of the scope unit it lives in.
func cgroupLeafReport(t *testing.T, report string) string {
	t.Helper()
	for _, line := range strings.Split(report, "\n") {
		if rest, ok := strings.CutPrefix(line, "0::"); ok {
			return path.Base(strings.TrimSpace(rest))
		}
	}
	t.Fatalf("pane cgroup report carried no unified hierarchy line:\n%s", report)
	return ""
}

// startCgroupReportingPane launches a session whose agent shim reports its
// own /proc cgroup — the pane root's cgroup, since the shim execs the agent —
// then spins so the pane stays inspectable.
func startCgroupReportingPane(t *testing.T, name string) (*TmuxSession, string) {
	t.Helper()
	dir := t.TempDir()
	binDir := t.TempDir()
	agentPath := filepath.Join(binDir, ProgramCodex)
	reportPath := filepath.Join(dir, "pane-cgroup")
	agent := "#!/bin/sh\n" +
		atomicReport(reportPath, "cat /proc/$$/cgroup") + "\n" +
		testguard.BoundedSpin(time.Second, 5*time.Minute) + "\n"
	if err := os.WriteFile(agentPath, []byte(agent), 0o700); err != nil {
		t.Fatalf("write agent fixture: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	session := NewTmuxSession(name, ProgramCodex)
	if err := session.Start(dir); err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
	t.Cleanup(func() { _, _ = session.CloseAndWaitForPaneExit() })
	return session, reportPath
}

// requirePaneOutsideScope asserts the pane's reported cgroup leaf is a scope
// of its own — af-pane-* or, where tmux 3.4+'s own attach won the race,
// tmux-spawn-* — and specifically never the scope its server runs in. The
// #{pane_pid} /proc read proves the scope unit really is the pane's, not a
// stray unit that happens to share a name.
func requirePaneOutsideScope(t *testing.T, session *TmuxSession, reportPath, serverScope string) {
	t.Helper()
	leaf := cgroupLeafReport(t, waitForReport(t, "pane cgroup", reportPath))
	if leaf == serverScope {
		t.Fatalf("pane still lives in its tmux server's scope %s — an OOM kill of the agent still stops the fleet", leaf)
	}
	own := strings.HasPrefix(leaf, systemdunit.PaneScopeUnitPrefix) && strings.HasSuffix(leaf, ".scope")
	spawned := strings.HasPrefix(leaf, "tmux-spawn-") && strings.HasSuffix(leaf, ".scope")
	if !own && !spawned {
		t.Fatalf("pane cgroup leaf %q is neither an af pane scope nor a tmux-spawn scope", leaf)
	}
	// A scope has no MainPID property for the manager to report — membership
	// is proven from the cgroup. The pane's own pid, read through #{pane_pid}
	// and /proc, must report the same scope the agent did.
	panePID := tmuxServerFormat(t, session, "#{pane_pid}")
	if leafNow := procCgroupLeaf(t, panePID); leafNow != leaf {
		t.Fatalf("pane %s now reports cgroup leaf %q, want the scope it reported at launch %q", panePID, leafNow, leaf)
	}
}

// procCgroupLeaf reads a live process's leaf cgroup off /proc.
func procCgroupLeaf(t *testing.T, pid string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("/proc", pid, "cgroup"))
	if err != nil {
		t.Fatalf("read pid %s cgroup: %v", pid, err)
	}
	return cgroupLeafReport(t, string(data))
}

func tmuxServerFormat(t *testing.T, session *TmuxSession, format string) string {
	t.Helper()
	out, err := exec.Command("tmux", "display-message", "-p", "-t", ExactTarget(session.SanitizedName()), format).Output()
	if err != nil {
		t.Fatalf("tmux format %s: %v", format, err)
	}
	return strings.TrimSpace(string(out))
}

// serverCgroupLeaf reads the cgroup the tmux server itself runs in, through
// #{pid} — the server's own pid — and /proc.
func serverCgroupLeaf(t *testing.T, session *TmuxSession) string {
	t.Helper()
	pid := tmuxServerFormat(t, session, "#{pid}")
	data, err := os.ReadFile(filepath.Join("/proc", pid, "cgroup"))
	if err != nil {
		t.Fatalf("read tmux server %s cgroup: %v", pid, err)
	}
	return cgroupLeafReport(t, string(data))
}

// TestRealSystemdPaneMovesOutOfTheServerScope is #8113's property on the real
// chain: with the daemon-owned dedicated server running inside its scope, a
// session's pane — the exec shim and the agent it becomes — must land in a
// scope of its own, never in the server's. On master the pane stays in the
// server scope, where one agent's OOM kill stops the server and every
// session on it.
func TestRealSystemdPaneMovesOutOfTheServerScope(t *testing.T) {
	requireRealSystemdScope(t)
	testguard.IsolateTmux(t)
	home := t.TempDir()
	warnings := captureWarnings(t)
	daemonServerTestEnv(t, home)

	if err := EnsureDaemonServer(); err != nil {
		t.Fatalf("dedicated server under real systemd: %v", err)
	}
	st, ok, err := ReadServerState(home)
	if err != nil || !ok || st.Unit == "" {
		t.Fatalf("no dedicated server unit recorded: %+v (ok=%v, err=%v)", st, ok, err)
	}
	if !strings.HasPrefix(st.Unit, systemdunit.TmuxServerScopePrefix+"server-") {
		t.Fatalf("dedicated unit %q is not named under the af tmux-server family", st.Unit)
	}
	serverScope := st.Unit + ".scope"
	requireScopeOOMPolicy(t, warnings, serverScope)

	session, reportPath := startCgroupReportingPane(t, "af_scope_pane_move")
	requirePaneOutsideScope(t, session, reportPath, serverScope)
}

// TestRealSystemdFallbackScopePerSessionWithOOMPolicy is O5 plus #8113 on the
// per-session fallback path: with the dedicated launch failing and tmux too
// old for the -N client, each session's bootstrap daemonizes its server inside
// a fallback scope named under the af tmux-server family, carrying
// OOMPolicy=continue where the manager accepts it — and a pane on that server
// still moves into a scope of its own.
func TestRealSystemdFallbackScopePerSessionWithOOMPolicy(t *testing.T) {
	requireRealSystemdScope(t)
	testguard.IsolateTmux(t)
	warnings := captureWarnings(t)
	home := t.TempDir()
	daemonServerTestEnv(t, home)

	// The tmux shim reports a version too old for the -N no-autostart client
	// and refuses the foreground server the dedicated wrapper runs, so the
	// bootstrap can only land on the per-session fallback scope. Every other
	// invocation delegates to the real tmux.
	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skipf("tmux not available: %v", err)
	}
	tmuxShimOnPath(t, "#!/bin/sh\n"+
		"for a in \"$@\"; do\n"+
		"    case \"$a\" in\n"+
		"        -V) echo 'tmux 3.2a'; exit 0 ;;\n"+
		"        -D) echo 'shim: foreground server refused' >&2; exit 42 ;;\n"+
		"    esac\n"+
		"done\n"+
		"exec \""+realTmux+"\" \"$@\"\n")

	session, reportPath := startCgroupReportingPane(t, "af_scope_fallback")
	serverLeaf := serverCgroupLeaf(t, session)
	if !strings.HasPrefix(serverLeaf, systemdunit.TmuxServerScopePrefix+"fallback-") || !strings.HasSuffix(serverLeaf, ".scope") {
		t.Fatalf("fallback tmux server cgroup %q is not an af fallback scope", serverLeaf)
	}
	requireScopeOOMPolicy(t, warnings, serverLeaf)
	requirePaneOutsideScope(t, session, reportPath, serverLeaf)
}
