//go:build linux

package tmux

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/log/logtest"
)

// #8111: one OOM kill inside the dedicated server's scope stopped the whole
// scope (systemd's default OOMPolicy=stop for a scope), and with it every
// session on the box. These tests pin the property that keeps the scope
// running, the launch that still succeeds where systemd refuses it, and the
// death record that names an OOM kill.

const oomPolicyWarningName = "tmux server OOMPolicy unsupported"

// systemdRefusesOOMPolicyShim is systemd-run as systemd 252 behaves: the
// client does not know OOMPolicy= for a scope, prints its refusal and exits
// before anything launches. Any other invocation is run the way a scope would
// run it. Each invocation's argv is appended to argsLog — baked into the text
// because the launch filters the environment.
func systemdRefusesOOMPolicyShim(argsLog string) string {
	return `#!/bin/sh
printf '%s\n' "$*" >>"` + argsLog + `"
for arg in "$@"; do
    case "$arg" in
        --property=OOMPolicy=*)
            printf '%s\n' "Unknown assignment: OOMPolicy=continue" >&2
            printf '%s\n' "Failed to create bus message: Invalid argument" >&2
            exit 1 ;;
    esac
done
while [ "$#" -gt 0 ]; do
    case "$1" in
        --user|--scope|--quiet|--collect|--unit=*|--property=*) shift ;;
        --) shift; break ;;
        *) exit 64 ;;
    esac
done
exec "$@"
`
}

func captureWarnings(t *testing.T) *logtest.Buffer {
	t.Helper()
	var warnings logtest.Buffer
	old := log.WarningLog.Writer()
	log.WarningLog.SetOutput(&warnings)
	t.Cleanup(func() { log.WarningLog.SetOutput(old) })
	return &warnings
}

func launchArgvs(t *testing.T, argsLog string) []string {
	t.Helper()
	data, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read systemd-run argv log: %v", err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func unitArg(t *testing.T, argv string) string {
	t.Helper()
	for _, field := range strings.Fields(argv) {
		if unit, ok := strings.CutPrefix(field, "--unit="); ok {
			return unit
		}
	}
	t.Fatalf("launch argv %q names no unit", argv)
	return ""
}

func TestDedicatedServerScopeContinuesPastAnOOMKill(t *testing.T) {
	resetScopeOOMPolicyVerdict()
	t.Cleanup(resetScopeOOMPolicyVerdict)

	cmd := dedicatedServerScopeCommand(filepath.Join(t.TempDir(), dedicatedServerLogName), "agent-factory-tmux-server-unit-under-test")
	sep := slices.Index(cmd.Args, "--")
	if sep < 0 {
		t.Fatalf("dedicated server command %q has no -- before the wrapper", cmd.Args)
	}
	// systemd-run reads properties only before --; after it they are the
	// wrapper's own argv and would set nothing.
	for _, want := range []string{"--property=KillMode=control-group", "--property=OOMPolicy=continue"} {
		if !slices.Contains(cmd.Args[:sep], want) {
			t.Fatalf("dedicated server command %q does not set %s on the scope", cmd.Args, want)
		}
	}
}

// TestDedicatedServerRetriesWithoutARefusedOOMPolicy walks the launch on a
// systemd that refuses the property: the server must still come up as the
// dedicated server, not fail and not fall back to per-session scopes, with
// one named warning. The refusal is then remembered, so a relaunch after the
// server dies goes straight to the launch that works.
func TestDedicatedServerRetriesWithoutARefusedOOMPolicy(t *testing.T) {
	testguard.IsolateTmux(t)
	warnings := captureWarnings(t)
	argsLog := filepath.Join(t.TempDir(), "systemd-run-argv")
	shimDir := writeShim(t, "systemd-run", systemdRefusesOOMPolicyShim(argsLog))
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	home := t.TempDir()
	daemonServerTestEnv(t, home)

	if err := EnsureDaemonServer(); err != nil {
		t.Fatalf("a refused OOMPolicy failed the launch instead of retrying without it: %v", err)
	}
	argvs := launchArgvs(t, argsLog)
	if len(argvs) != 2 {
		t.Fatalf("launch attempts = %q, want the refused one and one retry", argvs)
	}
	if !strings.Contains(argvs[0], "--property=OOMPolicy=continue") {
		t.Fatalf("first launch %q did not ask for OOMPolicy=continue", argvs[0])
	}
	if strings.Contains(argvs[1], "OOMPolicy") {
		t.Fatalf("retry %q still carried the refused property", argvs[1])
	}
	if !strings.Contains(argvs[1], "--property=KillMode=control-group") {
		t.Fatalf("retry %q dropped more than the refused property", argvs[1])
	}
	first, second := unitArg(t, argvs[0]), unitArg(t, argvs[1])
	if first == second {
		t.Fatalf("retry reused unit %q; every launch needs its own (#6180)", first)
	}
	st, ok, err := ReadServerState(home)
	if err != nil || !ok {
		t.Fatalf("server state not recorded (ok=%v err=%v)", ok, err)
	}
	if st.Mode != ServerModeDedicated || st.Unit != second {
		t.Fatalf("server state = %+v, want dedicated in the retry's unit %q", st, second)
	}
	if n := strings.Count(warnings.String(), oomPolicyWarningName); n != 1 {
		t.Fatalf("warning %q logged %d times, want once; log:\n%s", oomPolicyWarningName, n, warnings.String())
	}
	if !strings.Contains(warnings.String(), "Unknown assignment: OOMPolicy=continue") {
		t.Fatalf("warning does not quote systemd's refusal; log:\n%s", warnings.String())
	}

	// The server dies; the relaunch must not pay for the refusal again.
	if out, err := exec.Command("tmux", "kill-server").CombinedOutput(); err != nil {
		t.Fatalf("stop the private test server: %v: %s", err, out)
	}
	deadline := time.Now().Add(5 * time.Second)
	for probeDedicatedServer() != dedicatedServerAbsent {
		if time.Now().After(deadline) {
			t.Fatal("private test server still answers after kill-server")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := EnsureDaemonServer(); err != nil {
		t.Fatalf("relaunch after the server died: %v", err)
	}
	argvs = launchArgvs(t, argsLog)
	if len(argvs) != 3 || strings.Contains(argvs[2], "OOMPolicy") {
		t.Fatalf("launch attempts = %q, want one relaunch without the refused property", argvs)
	}
	if n := strings.Count(warnings.String(), oomPolicyWarningName); n != 1 {
		t.Fatalf("warning %q logged %d times across two launches, want once", oomPolicyWarningName, n)
	}
}

// TestDedicatedServerRetryNeedsAnOOMPolicyRefusal pins how narrow the retry
// is. A launcher that failed for any other reason, or that named the
// property while the socket's state is unknown, gets today's single attempt
// and its loud fallback: no second launch, no warning, and nothing latched.
func TestDedicatedServerRetryNeedsAnOOMPolicyRefusal(t *testing.T) {
	stalledAfterGate := func(t *testing.T, dir string) {
		// The gate's read sees a definitive ENOENT; every read after it stalls
		// past the probe bound, so the post-exit verdict is unknown.
		countPath := filepath.Join(dir, "probe-count")
		tmuxShimOnPath(t, "#!/bin/sh\n"+
			"if [ \"$1\" = \"show-options\" ]; then\n"+
			"  if [ ! -f \""+countPath+"\" ]; then\n"+
			"    touch \""+countPath+"\"\n"+
			"    printf '%s\\n' \"error connecting to /nonexistent (No such file or directory)\" >&2\n    exit 1\n"+
			"  fi\n  exec sleep 15\nfi\nexit 0\n")
	}
	for name, tc := range map[string]struct {
		refusal string
		tmux    func(t *testing.T, dir string)
	}{
		"another refusal": {refusal: "Failed to connect to bus: No medium found"},
		"socket unknown":  {refusal: "Unknown assignment: OOMPolicy=continue", tmux: stalledAfterGate},
	} {
		t.Run(name, func(t *testing.T) {
			testguard.IsolateTmux(t)
			warnings := captureWarnings(t)
			dir := t.TempDir()
			if tc.tmux != nil {
				tc.tmux(t, dir)
			}
			calls := filepath.Join(dir, "calls")
			shimDir := writeShim(t, "systemd-run", "#!/bin/sh\nprintf '%s\\n' LAUNCH >>\""+calls+"\"\n"+
				"printf '%s\\n' '"+tc.refusal+"' >&2\nexit 1\n")
			t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			daemonServerTestEnv(t, t.TempDir())

			err := EnsureDaemonServer()
			if err == nil || !strings.Contains(err.Error(), "dedicated tmux server scope exited before readiness") {
				t.Fatalf("EnsureDaemonServer error = %v, want the refusing launch to surface", err)
			}
			if n := launchesIn(t, calls); n != 1 {
				t.Fatalf("launch attempts = %d, want exactly one", n)
			}
			if strings.Contains(warnings.String(), oomPolicyWarningName) {
				t.Fatalf("a launch failure that is not a definitive OOMPolicy refusal logged %q", oomPolicyWarningName)
			}
			if !scopeOOMPolicyAccepted() {
				t.Fatal("a launch failure that is not a definitive OOMPolicy refusal latched the property off")
			}
		})
	}
}

// TestLauncherRejectedOOMPolicyReadsOnlyThisAttempt pins the offset: an
// earlier attempt's refusal already in the log must not be read as this
// attempt's.
func TestLauncherRejectedOOMPolicyReadsOnlyThisAttempt(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), dedicatedServerLogName)
	earlier := "Unknown assignment: OOMPolicy=continue\n"
	if err := os.WriteFile(logPath, []byte(earlier+"Failed to connect to bus: No medium found\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if detail, ok := launcherRejectedOOMPolicy(logPath, int64(len(earlier))); ok {
		t.Fatalf("an earlier attempt's refusal was read as this one's: %q", detail)
	}
	if detail, ok := launcherRejectedOOMPolicy(logPath, 0); !ok || detail != strings.TrimSpace(earlier) {
		t.Fatalf("refusal from offset 0 = %q, %v; want %q", detail, ok, strings.TrimSpace(earlier))
	}
	if _, ok := launcherRejectedOOMPolicy(logPath, -1); ok {
		t.Fatal("an attempt that could not record its offset claimed a refusal")
	}
	// A log truncated since the attempt began holds only newer output.
	if _, ok := launcherRejectedOOMPolicy(logPath, 1<<20); !ok {
		t.Fatal("a truncated log was not read from its start")
	}
}

// fakeScopeCgroup points the cgroup seams at a fake hierarchy in which this
// process sits in unit's scope with the given memory.events, and returns that
// file's path so a test can move the counter.
func fakeScopeCgroup(t *testing.T, unit, events string) string {
	t.Helper()
	root := t.TempDir()
	cgroup := "/user.slice/user-1000.slice/user@1000.service/app.slice/" + unit + ".scope"
	if err := os.MkdirAll(filepath.Join(root, cgroup), 0o700); err != nil {
		t.Fatal(err)
	}
	eventsPath := filepath.Join(root, cgroup, "memory.events")
	if err := os.WriteFile(eventsPath, []byte(events), 0o600); err != nil {
		t.Fatal(err)
	}
	self := filepath.Join(t.TempDir(), "cgroup")
	if err := os.WriteFile(self, []byte("0::"+cgroup+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldSelf, oldRoot := selfCgroupPath, cgroupFSRoot
	selfCgroupPath, cgroupFSRoot = self, root
	t.Cleanup(func() { selfCgroupPath, cgroupFSRoot = oldSelf, oldRoot })
	return eventsPath
}

func memoryEvents(oomKills int) string {
	return fmt.Sprintf("low 0\nhigh 0\nmax 0\noom 7\noom_kill %d\noom_group_kill 3\nsock_throttled 0\n", oomKills)
}

// TestServerDeathNamesAnOOMKill pins the classification. An OOM kill is the
// cause only when tmux died of SIGKILL within the attribution window of its
// scope's count rising. An older kill — a stray pane process OOM-killed while
// the server lived on under OOMPolicy=continue — is context, never a cause
// (Codex on #8112). A count from a cgroup that is not the unit's scope is not
// read at all, and a caller without a watch records no OOM evidence.
func TestServerDeathNamesAnOOMKill(t *testing.T) {
	run := func(script string) error { return exec.Command("sh", "-c", script).Run() }
	for name, tc := range map[string]struct {
		scopeUnit     string
		before, after int
		// roseAgo, when set, is how long before the death a periodic sample
		// saw the count rise; zero leaves the rise for the death's own sample.
		roseAgo      time.Duration
		noWatch      bool
		script       string
		wantKills    int
		wantCause    string
		wantDescribe string
	}{
		"sigkill as the count rises": {
			scopeUnit: "unit-oom", after: 1, script: "kill -KILL $$",
			wantKills: 1, wantCause: ServerDeathCauseOOMKill,
			wantDescribe: " — the kernel OOM killer ended it (1 OOM kill in its scope)",
		},
		"sigkill while a large victim finishes exiting": {
			scopeUnit: "unit-oom", after: 1, roseAgo: 3 * time.Second, script: "kill -KILL $$",
			wantKills: 1, wantCause: ServerDeathCauseOOMKill,
			wantDescribe: " — the kernel OOM killer ended it (1 OOM kill in its scope)",
		},
		"sigkill an hour after a stray's OOM kill": {
			scopeUnit: "unit-oom", after: 1, roseAgo: time.Hour, script: "kill -KILL $$",
			wantKills: 1, wantDescribe: " — 1 OOM kill in its scope while it ran",
		},
		"another exit as the count rises": {
			scopeUnit: "unit-oom", after: 2, script: "exit 3",
			wantKills: 2, wantDescribe: " — 2 OOM kills in its scope while it ran",
		},
		"sigkill without an OOM kill": {
			scopeUnit: "unit-oom", script: "kill -KILL $$",
		},
		"a cgroup that is not the unit's scope": {
			scopeUnit: "some-other-unit", after: 4, script: "kill -KILL $$",
		},
		"no watch": {
			scopeUnit: "unit-oom", after: 1, noWatch: true, script: "kill -KILL $$",
		},
	} {
		t.Run(name, func(t *testing.T) {
			events := fakeScopeCgroup(t, tc.scopeUnit, memoryEvents(tc.before))
			watch := newScopeOOMWatch("unit-oom", time.Now().Add(-2*time.Hour))
			if err := os.WriteFile(events, []byte(memoryEvents(tc.after)), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.roseAgo > 0 {
				watch.sample(time.Now().Add(-tc.roseAgo))
			}
			home := t.TempDir()
			started := time.Now().Add(-2 * time.Hour)
			if tc.noWatch {
				recordServerDeath(home, "unit-oom", started, run(tc.script))
			} else {
				recordServerDeath(home, "unit-oom", started, run(tc.script), watch)
			}
			d, ok, err := ReadServerDeath(home)
			if err != nil || !ok {
				t.Fatalf("death marker not written (ok=%v err=%v)", ok, err)
			}
			if d.OOMKills != tc.wantKills || d.Cause != tc.wantCause {
				t.Fatalf("death = %+v, want oom_kills %d cause %q", d, tc.wantKills, tc.wantCause)
			}
			how := fmt.Sprintf("exit code %d", d.ExitCode)
			if d.Signal != "" {
				how = "signal " + d.Signal
			}
			// Without OOM evidence the line is exactly what it was before #8111.
			plain := fmt.Sprintf("the dedicated tmux server ended at %s with %s after %s",
				d.At.Format(time.RFC3339), how, (time.Duration(d.UptimeSeconds) * time.Second).String())
			if got := d.Describe(); got != plain+tc.wantDescribe {
				t.Fatalf("Describe() = %q, want %q", got, plain+tc.wantDescribe)
			}
		})
	}
}

// TestScopeOOMWatchSamplesWhileTmuxRuns pins the sampler: it sees a rise on
// its own between baseline and death, halts idempotently, and starts nothing
// when the baseline could not be read.
func TestScopeOOMWatchSamplesWhileTmuxRuns(t *testing.T) {
	events := fakeScopeCgroup(t, "unit-oom", memoryEvents(0))
	watch := newScopeOOMWatch("unit-oom", time.Now())
	watch.start(10 * time.Millisecond)
	defer watch.halt()
	if err := os.WriteFile(events, []byte(memoryEvents(1)), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		watch.mu.Lock()
		rose := !watch.roseAt.IsZero()
		watch.mu.Unlock()
		if rose {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the sampler never saw the oom_kill count rise")
		}
		time.Sleep(10 * time.Millisecond)
	}
	watch.halt()
	watch.halt()

	fakeScopeCgroup(t, "some-other-unit", memoryEvents(0))
	blind := newScopeOOMWatch("unit-oom", time.Now())
	blind.start(10 * time.Millisecond)
	if blind.stop != nil {
		blind.halt()
		t.Fatal("a watch whose baseline could not be read started a sampler")
	}
}

func TestMemoryEventsOOMKillsMatchesTheExactKey(t *testing.T) {
	if n, ok := memoryEventsOOMKills("oom 5\noom_group_kill 2\n"); ok {
		t.Fatalf("oom and oom_group_kill were read as oom_kill = %d", n)
	}
	if n, ok := memoryEventsOOMKills(memoryEvents(6)); !ok || n != 6 {
		t.Fatalf("oom_kill = %d, %v; want 6", n, ok)
	}
	if _, ok := memoryEventsOOMKills("oom_kill many\n"); ok {
		t.Fatal("an unparseable count was read as a count")
	}
}

// TestDedicatedServerWrapperNamesAnOOMKilledServer drives the wrapper end to
// end: tmux -D dies of SIGKILL just as the wrapper's own scope counts an OOM
// kill, so the existing death marker (#5429) and the server log both say the
// kernel OOM killer ended it.
func TestDedicatedServerWrapperNamesAnOOMKilledServer(t *testing.T) {
	const unit = "agent-factory-tmux-server-oom-under-test"
	// The kernel counts the kill in the scope, then delivers SIGKILL: the
	// fake tmux -D does both, after the wrapper's baseline read 0.
	events := fakeScopeCgroup(t, unit, memoryEvents(0))
	dir := t.TempDir()
	logPath := filepath.Join(dir, dedicatedServerLogName)
	tmuxShimOnPath(t, "#!/bin/sh\n"+
		"if [ \"$1\" = \"show-options\" ]; then\n"+
		"  printf '%s\\n' \"error connecting to /nonexistent (No such file or directory)\" >&2\n  exit 1\nfi\n"+
		"if [ \"$1\" = \"-D\" ]; then printf 'oom_kill 1\\n' >\""+events+"\"; kill -KILL $$; fi\nexit 0\n")
	t.Setenv(dedicatedServerLogEnv, logPath)
	t.Setenv(dedicatedServerUnitEnv, unit)

	if err := runDedicatedServer(); err == nil {
		t.Fatal("an OOM-killed tmux -D was reported as a clean exit")
	}
	death, ok, err := ReadServerDeath(dir)
	if err != nil || !ok {
		t.Fatalf("death marker not written (ok=%v err=%v)", ok, err)
	}
	if death.Cause != ServerDeathCauseOOMKill || death.OOMKills != 1 || death.Signal != "killed" || death.Unit != unit {
		t.Fatalf("death marker = %+v, want an OOM kill of unit %s", death, unit)
	}
	contents, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read tmux server log: %v", err)
	}
	if !strings.Contains(string(contents), "the kernel OOM killer ended it") {
		t.Fatalf("tmux server log does not name the OOM kill:\n%s", contents)
	}
}
