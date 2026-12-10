//go:build linux

package tmux

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/systemdunit"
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
// run it. Each invocation's argv is appended to argsLog, and a refusal first
// writes the time, in nanoseconds, to refusedMarker — both baked into the text
// because the launch filters the environment.
func systemdRefusesOOMPolicyShim(argsLog, refusedMarker string) string {
	return `#!/bin/sh
if [ "${1:-}" = "--help" ]; then
    printf '%s\n' '    --expand-environment=BOOL'
    exit 0
fi
printf '%s\n' "$*" >>"` + argsLog + `"
for arg in "$@"; do
    case "$arg" in
        --property=OOMPolicy=*)
            date +%s%N >"` + refusedMarker + `.tmp" && mv -f "` + refusedMarker + `.tmp" "` + refusedMarker + `"
            printf '%s\n' "Unknown assignment: OOMPolicy=continue" >&2
            printf '%s\n' "Failed to create bus message: Invalid argument" >&2
            exit 1 ;;
    esac
done
while [ "$#" -gt 0 ]; do
    case "$1" in
        --user|--scope|--quiet|--collect|--expand-environment=*|--unit=*|--property=*) shift ;;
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
	dir := t.TempDir()
	argsLog := filepath.Join(dir, "systemd-run-argv")
	shimDir := writeShim(t, "systemd-run", systemdRefusesOOMPolicyShim(argsLog, filepath.Join(dir, "refused")))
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
// is: a launcher that failed for any other reason gets today's single attempt
// and its loud fallback — no second launch, no warning, and nothing latched.
func TestDedicatedServerRetryNeedsAnOOMPolicyRefusal(t *testing.T) {
	testguard.IsolateTmux(t)
	warnings := captureWarnings(t)
	calls := filepath.Join(t.TempDir(), "calls")
	shimDir := writeShim(t, "systemd-run", "#!/bin/sh\nprintf '%s\\n' LAUNCH >>\""+calls+"\"\n"+
		"printf '%s\\n' 'Failed to connect to bus: No medium found' >&2\nexit 1\n")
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
		t.Fatalf("a launch failure that is not an OOMPolicy refusal logged %q", oomPolicyWarningName)
	}
	if !scopeOOMPolicyAccepted() {
		t.Fatal("a launch failure that is not an OOMPolicy refusal latched the property off")
	}
}

// socketUnknownAfterRefusalTmux puts a tmux on PATH that answers presence
// reads through the real tmux, except while the socket is unknown: from the
// moment the systemd-run shim refuses OOMPolicy (it writes that time to
// refusedMarker) until unknownFor has passed, or for good when unknownFor is
// negative. The first unknown read stalls past the probe bound, and the rest
// answer EAGAIN, which is what a server's full listen backlog says. Each
// unknown read appends a line to served.
//
// The window is time rather than a count of reads on purpose: the launch loop
// also reads at the top of each pass, and a count could be used up there
// before the read that follows the launcher's exit.
func socketUnknownAfterRefusalTmux(t *testing.T, callLog, refusedMarker, served string, unknownFor time.Duration) {
	t.Helper()
	stillUnknown := "[ $(( $(date +%s%N) - $(cat \"" + refusedMarker + "\") )) -lt " + strconv.FormatInt(unknownFor.Nanoseconds(), 10) + " ]"
	if unknownFor < 0 {
		stillUnknown = "true"
	}
	delegatingTmuxShim(t, callLog, "if [ \"$1\" = \"show-options\" ] && [ -f \""+refusedMarker+"\" ] && "+stillUnknown+"; then\n"+
		"  first=0\n  if [ ! -f \""+served+"\" ]; then first=1; fi\n"+
		"  printf 'unknown\\n' >>\""+served+"\"\n"+
		"  if [ \"$first\" -eq 1 ]; then exec sleep 15; fi\n"+
		"  printf '%s\\n' \"error connecting to /nonexistent (Resource temporarily unavailable)\" >&2\n  exit 1\nfi\n")
}

func unknownReadsServed(t *testing.T, served string) int {
	t.Helper()
	data, err := os.ReadFile(served)
	if err != nil {
		t.Fatalf("read the unknown socket reads served: %v", err)
	}
	return strings.Count(string(data), "unknown\n")
}

// TestDedicatedServerRetriesAfterATransientProbeStall is the #7557 rule
// applied to the retry. systemd refuses OOMPolicy, and for 800ms the socket
// reads do not answer — a stall, then EAGAINs — before they read definitively
// absent. One unknown read is no licence to launch,
// and no reason to give up either: the attempt keeps reading within its
// readiness window, and the relaunch without the property must still end on
// the dedicated server, as master's launch would have, never on the
// per-session fallback.
func TestDedicatedServerRetriesAfterATransientProbeStall(t *testing.T) {
	testguard.IsolateTmux(t)
	warnings := captureWarnings(t)
	dir := t.TempDir()
	refused := filepath.Join(dir, "refused")
	served := filepath.Join(dir, "unknown-reads")
	socketUnknownAfterRefusalTmux(t, filepath.Join(dir, "tmux-calls"), refused, served, 800*time.Millisecond)
	argsLog := filepath.Join(dir, "systemd-run-argv")
	shimDir := writeShim(t, "systemd-run", systemdRefusesOOMPolicyShim(argsLog, refused))
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	home := t.TempDir()
	daemonServerTestEnv(t, home)

	if err := EnsureDaemonServer(); err != nil {
		t.Fatalf("a transient probe stall after a refused OOMPolicy ended on the fallback: %v", err)
	}
	if n := unknownReadsServed(t, served); n < 2 {
		t.Fatalf("unknown socket reads = %d, want the stall and at least one more before the definitive read", n)
	}
	argvs := launchArgvs(t, argsLog)
	if len(argvs) != 2 || !strings.Contains(argvs[0], "OOMPolicy=continue") || strings.Contains(argvs[1], "OOMPolicy") {
		t.Fatalf("launch attempts = %q, want the refused one and one retry without the property", argvs)
	}
	st, ok, err := ReadServerState(home)
	if err != nil || !ok {
		t.Fatalf("server state not recorded (ok=%v err=%v)", ok, err)
	}
	if st.Mode != ServerModeDedicated || st.Unit != unitArg(t, argvs[1]) {
		t.Fatalf("server state = %+v, want dedicated in the retry's unit", st)
	}
	if n := strings.Count(warnings.String(), oomPolicyWarningName); n != 1 {
		t.Fatalf("warning %q logged %d times, want once", oomPolicyWarningName, n)
	}
}

// TestDedicatedServerLatchesARefusalWhileTheSocketIsUnknown: when the socket
// never answers definitively, the attempt must not launch over it (#7557) —
// one launch, and the fallback. But the refusal is a fact about systemd, not
// the socket, so it is still latched and warned: the next launch goes
// straight to the one that works.
func TestDedicatedServerLatchesARefusalWhileTheSocketIsUnknown(t *testing.T) {
	testguard.IsolateTmux(t)
	warnings := captureWarnings(t)
	dir := t.TempDir()
	refused := filepath.Join(dir, "refused")
	served := filepath.Join(dir, "unknown-reads")
	socketUnknownAfterRefusalTmux(t, filepath.Join(dir, "tmux-calls"), refused, served, -1)
	argsLog := filepath.Join(dir, "systemd-run-argv")
	shimDir := writeShim(t, "systemd-run", systemdRefusesOOMPolicyShim(argsLog, refused))
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	daemonServerTestEnv(t, t.TempDir())

	err := EnsureDaemonServer()
	if err == nil || !strings.Contains(err.Error(), "dedicated tmux server scope exited before readiness") ||
		!strings.Contains(err.Error(), "no definitive answer") {
		t.Fatalf("EnsureDaemonServer error = %v, want the refused launch to surface with the unknown socket", err)
	}
	if argvs := launchArgvs(t, argsLog); len(argvs) != 1 {
		t.Fatalf("launch attempts = %q, want exactly one: an unknown read never licenses a relaunch", argvs)
	}
	if n := unknownReadsServed(t, served); n < 2 {
		t.Fatalf("socket reads after the refusal = %d, want the attempt to keep reading through its window", n)
	}
	if n := strings.Count(warnings.String(), oomPolicyWarningName); n != 1 {
		t.Fatalf("warning %q logged %d times, want once even though the socket stayed unknown; log:\n%s",
			oomPolicyWarningName, n, warnings.String())
	}
	if scopeOOMPolicyAccepted() {
		t.Fatal("a refusal read back from the launcher was not latched because the socket read was unknown")
	}
}

// TestDedicatedServerLatchesARefusalWhenARacerAnswers: systemd refuses
// OOMPolicy, and by the time the launch reads the socket again a racer owns
// it. The answering server is adopted, as it would be after any failed
// launch, and nothing launches over it — but the refusal is still latched
// and warned, because it is a fact about systemd whatever the socket says.
func TestDedicatedServerLatchesARefusalWhenARacerAnswers(t *testing.T) {
	testguard.IsolateTmux(t)
	warnings := captureWarnings(t)
	dir := t.TempDir()
	refused := filepath.Join(dir, "refused")
	// Definitively absent until the launcher has refused, and present after.
	// The short delay is the cushion for the refusing launcher to be reaped
	// before the answer is classified, so it is adopted rather than credited
	// to the refused unit.
	tmuxShimOnPath(t, "#!/bin/sh\n"+
		"if [ \"$1\" = \"show-options\" ]; then\n"+
		"  if [ ! -f \""+refused+"\" ]; then\n"+
		"    printf '%s\\n' \"error connecting to /nonexistent (No such file or directory)\" >&2\n    exit 1\n  fi\n"+
		"  sleep 0.1\n  echo on\n  exit 0\nfi\nexit 0\n")
	argsLog := filepath.Join(dir, "systemd-run-argv")
	shimDir := writeShim(t, "systemd-run", systemdRefusesOOMPolicyShim(argsLog, refused))
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	home := t.TempDir()
	daemonServerTestEnv(t, home)

	if err := EnsureDaemonServer(); err != nil {
		t.Fatalf("a racer answering after a refused OOMPolicy was not adopted: %v", err)
	}
	if argvs := launchArgvs(t, argsLog); len(argvs) != 1 {
		t.Fatalf("launch attempts = %q, want exactly one: nothing launches over an answering socket", argvs)
	}
	st, ok, err := ReadServerState(home)
	if err != nil || !ok {
		t.Fatalf("server state not recorded (ok=%v err=%v)", ok, err)
	}
	if st.Mode != ServerModeAdopted || st.Unit != "" {
		t.Fatalf("server state = %+v, want the racer adopted with no owning unit", st)
	}
	if n := strings.Count(warnings.String(), oomPolicyWarningName); n != 1 {
		t.Fatalf("warning %q logged %d times, want once even though a racer answered; log:\n%s",
			oomPolicyWarningName, n, warnings.String())
	}
	if scopeOOMPolicyAccepted() {
		t.Fatal("a refusal read back from the launcher was not latched because a racer answered")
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

// TestDedicatedServerWrapperLeavesAnEarlierOOMKillUncaused pins the sampler's
// wiring in the wrapper. The scope counts an OOM kill well before tmux dies of
// SIGKILL — a stray pane process killed while the server lived on — so the
// death is not the OOM killer's: the record keeps the count and names no
// cause. Without the periodic sampler, the rise would first be seen at death
// and be misread as tmux's own OOM kill.
func TestDedicatedServerWrapperLeavesAnEarlierOOMKillUncaused(t *testing.T) {
	oldInterval, oldWindow := scopeOOMSampleInterval, oomAttributionWindow
	scopeOOMSampleInterval, oomAttributionWindow = 10*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { scopeOOMSampleInterval, oomAttributionWindow = oldInterval, oldWindow })
	const unit = "agent-factory-tmux-server-stray-oom-under-test"
	events := fakeScopeCgroup(t, unit, memoryEvents(0))
	dir := t.TempDir()
	logPath := filepath.Join(dir, dedicatedServerLogName)
	tmuxShimOnPath(t, "#!/bin/sh\n"+
		"if [ \"$1\" = \"show-options\" ]; then\n"+
		"  printf '%s\\n' \"error connecting to /nonexistent (No such file or directory)\" >&2\n  exit 1\nfi\n"+
		"if [ \"$1\" = \"-D\" ]; then printf 'oom_kill 1\\n' >\""+events+"\"; sleep 1.5; kill -KILL $$; fi\nexit 0\n")
	t.Setenv(dedicatedServerLogEnv, logPath)
	t.Setenv(dedicatedServerUnitEnv, unit)

	if err := runDedicatedServer(); err == nil {
		t.Fatal("a SIGKILLed tmux -D was reported as a clean exit")
	}
	death, ok, err := ReadServerDeath(dir)
	if err != nil || !ok {
		t.Fatalf("death marker not written (ok=%v err=%v)", ok, err)
	}
	if death.Cause != "" || death.OOMKills != 1 || death.Signal != "killed" {
		t.Fatalf("death marker = %+v, want the earlier OOM kill counted and no cause", death)
	}
	contents, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read tmux server log: %v", err)
	}
	if strings.Contains(string(contents), "OOM killer ended it") || !strings.Contains(string(contents), "1 OOM kill in its scope while it ran") {
		t.Fatalf("tmux server log misnames the earlier OOM kill:\n%s", contents)
	}
}

// stubScopeOOMPolicyProbe installs a verdict fixture over the fallback
// scope's support probe and resets the shared verdict, so a test pins the
// argv the fallback builds rather than whatever the host's manager would say.
// The returned counter reports how many times the probe ran.
func stubScopeOOMPolicyProbe(t *testing.T, detail string, refused, answered bool) *int {
	t.Helper()
	resetScopeOOMPolicyVerdict()
	probes := 0
	old := probeScopeOOMPolicyRefusal
	probeScopeOOMPolicyRefusal = func() (string, bool, bool) {
		probes++
		return detail, refused, answered
	}
	t.Cleanup(func() {
		probeScopeOOMPolicyRefusal = old
		resetScopeOOMPolicyVerdict()
	})
	return &probes
}

// assertFallbackScopeArgv checks the per-session fallback scope's argv: the
// shared preamble, a fresh unit named under the af tmux-server family
// (#8113's shim gate reads that prefix), KillMode=control-group, the
// OOMPolicy property exactly when the verdict allows it (#8116 O5), then "--"
// and the tmux client argv untouched.
func assertFallbackScopeArgv(t *testing.T, cmd *exec.Cmd, wantOOMPolicy bool, tail ...string) {
	t.Helper()
	args := cmd.Args
	if len(args) == 0 || args[0] != "systemd-run" {
		t.Fatalf("fallback scope command %q does not invoke systemd-run", args)
	}
	sep := slices.Index(args, "--")
	if sep < 0 {
		t.Fatalf("fallback scope command %q has no -- before the tmux argv", args)
	}
	preamble := systemdunit.ScopePreamble()
	if !slices.Equal(args[1:1+len(preamble)], preamble) {
		t.Fatalf("fallback scope command %q does not begin with the shared scope preamble %q", args[1:], preamble)
	}
	var unit string
	for _, field := range args[1+len(preamble) : sep] {
		if u, ok := strings.CutPrefix(field, "--unit="); ok {
			unit = u
		}
	}
	if !strings.HasPrefix(unit, systemdunit.TmuxServerScopePrefix+"fallback-") || len(unit) == len(systemdunit.TmuxServerScopePrefix+"fallback-") {
		t.Fatalf("fallback scope unit %q is not %sfallback-<unique>", unit, systemdunit.TmuxServerScopePrefix)
	}
	if !slices.Contains(args[1+len(preamble):sep], "--property=KillMode=control-group") {
		t.Fatalf("fallback scope command %q dropped KillMode=control-group", args)
	}
	if got := slices.Contains(args[1+len(preamble):sep], dedicatedServerOOMPolicyProperty); got != wantOOMPolicy {
		t.Fatalf("fallback scope command %q has OOMPolicy=continue: %v, want %v", args, got, wantOOMPolicy)
	}
	if !slices.Equal(args[sep+1:], append([]string{"tmux"}, tail...)) {
		t.Fatalf("fallback scope command %q does not run tmux %v", args, tail)
	}
}

// oldTmuxFallbackEnv puts the launch on the per-session fallback path: a
// daemon process whose tmux reports too old for the -N no-autostart client.
func oldTmuxFallbackEnv(t *testing.T, home string) {
	t.Helper()
	testguard.IsolateTmux(t)
	tmuxShimOnPath(t, "#!/bin/sh\nif [ \"$1\" = -V ]; then echo 'tmux 3.2a'; exit 0; fi\nexit 64\n")
	daemonServerTestEnv(t, home)
}

// TestFallbackScopeCarriesOOMPolicyWhereAccepted is O5's ask on the argv: the
// per-session fallback scope must carry OOMPolicy=continue, under a name the
// pane shim's self-move recognises as an af tmux server's cgroup, without
// touching the tmux argv that follows.
func TestFallbackScopeCarriesOOMPolicyWhereAccepted(t *testing.T) {
	oldTmuxFallbackEnv(t, t.TempDir())
	probes := stubScopeOOMPolicyProbe(t, "", false, true)

	cmd, scoped := newTmuxServerCommandAfterEnsure(nil, "new-session", "-d", "-s", "af_fb")
	if !scoped {
		t.Fatal("an old-tmux session client bypassed the per-session fallback scope")
	}
	assertFallbackScopeArgv(t, cmd, true, "new-session", "-d", "-s", "af_fb")
	if *probes != 1 {
		t.Fatalf("support probe ran %d times for one fallback launch, want exactly once", *probes)
	}
}

// TestFallbackScopeOmitsARefusedOOMPolicy is the O5 refusal handling: systemd
// before 253 cannot set the property, so the fallback launches without it —
// never refused, never absent — and the pair with the dedicated path logs the
// one named warning exactly once.
func TestFallbackScopeOmitsARefusedOOMPolicy(t *testing.T) {
	warnings := captureWarnings(t)
	oldTmuxFallbackEnv(t, t.TempDir())
	probes := stubScopeOOMPolicyProbe(t, "Unknown assignment: OOMPolicy=continue", true, true)

	cmd, scoped := newTmuxServerCommandAfterEnsure(nil, "new-session", "-d", "-s", "af_fb")
	if !scoped {
		t.Fatal("an old-tmux session client bypassed the per-session fallback scope")
	}
	assertFallbackScopeArgv(t, cmd, false, "new-session", "-d", "-s", "af_fb")
	if n := strings.Count(warnings.String(), oomPolicyWarningName); n != 1 {
		t.Fatalf("warning %q logged %d times, want once; log:\n%s", oomPolicyWarningName, n, warnings.String())
	}
	if !strings.Contains(warnings.String(), "Unknown assignment: OOMPolicy=continue") {
		t.Fatalf("warning does not quote systemd's refusal; log:\n%s", warnings.String())
	}

	// A second fallback in the same daemon generation goes straight to the
	// argv that works: no second probe, no second warning.
	cmd, scoped = newTmuxServerCommandAfterEnsure(nil, "new-session", "-d", "-s", "af_fb2")
	if !scoped {
		t.Fatal("second old-tmux session client bypassed the per-session fallback scope")
	}
	assertFallbackScopeArgv(t, cmd, false, "new-session", "-d", "-s", "af_fb2")
	if *probes != 1 {
		t.Fatalf("support probe ran %d times across two fallback launches, want once", *probes)
	}
	if n := strings.Count(warnings.String(), oomPolicyWarningName); n != 1 {
		t.Fatalf("warning %q logged %d times across two launches, want once", oomPolicyWarningName, n)
	}
}

// TestFallbackScopeSharesTheDedicatedRefusalLatch: a refusal the dedicated
// launch already proved is never re-probed — the fallback omits the property
// on the latched answer alone.
func TestFallbackScopeSharesTheDedicatedRefusalLatch(t *testing.T) {
	oldTmuxFallbackEnv(t, t.TempDir())
	probes := stubScopeOOMPolicyProbe(t, "", false, true)
	noteScopeOOMPolicyRejected("probe detail: systemd would refuse")

	cmd, scoped := newTmuxServerCommandAfterEnsure(nil, "new-session", "-d", "-s", "af_fb")
	if !scoped {
		t.Fatal("an old-tmux session client bypassed the per-session fallback scope")
	}
	assertFallbackScopeArgv(t, cmd, false, "new-session", "-d", "-s", "af_fb")
	if *probes != 0 {
		t.Fatalf("the fallback probed %d times despite a refusal already latched by the dedicated launch", *probes)
	}
}

// TestFallbackScopeOmitsOOMPolicyOnAnIndeterminateProbe is the failure mode an
// earlier version got wrong: a probe that answers nothing definitive — a bus
// stall past the bound, a fork failure under load — must not select "carry".
// On a pre-253 manager the property makes every session's systemd-run refuse
// outright, so the launch goes out without it — always the launchable side —
// and the verdict stays unlatched: the next launch asks again, and a
// definitive yes carries the property then.
func TestFallbackScopeOmitsOOMPolicyOnAnIndeterminateProbe(t *testing.T) {
	warnings := captureWarnings(t)
	oldTmuxFallbackEnv(t, t.TempDir())
	resetScopeOOMPolicyVerdict()
	probes := 0
	old := probeScopeOOMPolicyRefusal
	probeScopeOOMPolicyRefusal = func() (string, bool, bool) {
		probes++
		if probes == 1 {
			return "", false, false
		}
		return "", false, true
	}
	t.Cleanup(func() {
		probeScopeOOMPolicyRefusal = old
		resetScopeOOMPolicyVerdict()
	})

	cmd, scoped := newTmuxServerCommandAfterEnsure(nil, "new-session", "-d", "-s", "af_fb")
	if !scoped {
		t.Fatal("an old-tmux session client bypassed the per-session fallback scope")
	}
	assertFallbackScopeArgv(t, cmd, false, "new-session", "-d", "-s", "af_fb")
	if n := strings.Count(warnings.String(), oomPolicyWarningName); n != 0 {
		t.Fatalf("an indeterminate probe logged %q %d times; only a named refusal warns", oomPolicyWarningName, n)
	}

	// Nothing latched: the next launch pays for a new probe, and a definitive
	// answer carries the property.
	cmd, scoped = newTmuxServerCommandAfterEnsure(nil, "new-session", "-d", "-s", "af_fb2")
	if !scoped {
		t.Fatal("second old-tmux session client bypassed the per-session fallback scope")
	}
	assertFallbackScopeArgv(t, cmd, true, "new-session", "-d", "-s", "af_fb2")
	if probes != 2 {
		t.Fatalf("support probe ran %d times across two launches; an indeterminate answer must not latch", probes)
	}
}

// TestFallbackScopeProbeReadsOnlyOOMPolicyLines verifies the probe seam
// itself: a systemd-run whose failure names OOMPolicy is read as the refusal
// (the line is what the latch and the warning quote), while any other failure
// — and success — is not.
func TestFallbackScopeProbeReadsOnlyOOMPolicyLines(t *testing.T) {
	dir := t.TempDir()
	argsLog := filepath.Join(dir, "args")
	// systemd-run as systemd 252 behaves — its refusal names OOMPolicy, which
	// is exactly what the probe must read back.
	shimDir := writeShim(t, "systemd-run", "#!/bin/sh\n"+
		"if [ \"${1:-}\" = \"--help\" ]; then printf '%s\\n' '    --expand-environment=BOOL'; exit 0; fi\n"+
		"printf '%s\\n' \"$*\" >>\""+argsLog+"\"\n"+
		"printf '%s\\n' 'Unknown assignment: OOMPolicy=continue' >&2\n"+
		"printf '%s\\n' 'Failed to create bus message: Invalid argument' >&2\n"+
		"exit 1\n")
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	detail, isRefusal, answered := probeScopeOOMPolicyRefusal()
	if !isRefusal || !answered || detail != "Unknown assignment: OOMPolicy=continue" {
		t.Fatalf("probe = %q, refused=%v answered=%v; want the refusal line, definitive", detail, isRefusal, answered)
	}
	argvs := launchArgvs(t, argsLog)
	if len(argvs) != 1 || !strings.Contains(argvs[0], "OOMPolicy=continue") || !strings.Contains(argvs[0], "af-oomprobe-") || !strings.HasSuffix(argvs[0], "-- /bin/true") {
		t.Fatalf("probe launch argv = %q, want one trivial scope launch carrying the property", argvs)
	}

	// A failure that is not about the property is no answer at all.
	shimDir2 := writeShim(t, "systemd-run", "#!/bin/sh\nprintf '%s\\n' 'Failed to connect to bus: No medium found' >&2\nexit 1\n")
	t.Setenv("PATH", shimDir2+string(os.PathListSeparator)+os.Getenv("PATH"))
	if detail, isRefusal, answered := probeScopeOOMPolicyRefusal(); isRefusal || answered || detail != "" {
		t.Fatalf("a bus failure read as a definitive answer: %q refused=%v answered=%v", detail, isRefusal, answered)
	}

	// And a systemd-run that accepts the trivial scope answers yes.
	shimDir3 := writeShim(t, "systemd-run", "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", shimDir3+string(os.PathListSeparator)+os.Getenv("PATH"))
	if detail, isRefusal, answered := probeScopeOOMPolicyRefusal(); isRefusal || !answered || detail != "" {
		t.Fatalf("an accepted trivial scope read as %q refused=%v answered=%v", detail, isRefusal, answered)
	}
}
