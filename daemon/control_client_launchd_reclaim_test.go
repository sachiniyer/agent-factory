package daemon

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// These tests pin #8667, the launchd side of #8664. Every client whose ping
// failed ran `launchctl kickstart -k`, and -k kills a running job, so on an
// upgrade each waiting client killed the daemon the previous one had started.
// The fake launchctl below follows launchctl(1): `kickstart` runs a job that
// is not running and leaves a running one alone; `kickstart -k` kills the
// running instance and starts a new one.

// launchdPrintRunning is a `launchctl print gui/<uid>/<label>` service block
// for a running LaunchAgent, laid out the way launchctl(1)'s print prints a
// service: its own properties first, nested blocks after. The man page says
// this output is not an API, so the parser reads only the `state` and `pid`
// lines and fails toward waiting on anything else.
const launchdPrintRunning = `gui/501/com.agent-factory.daemon = {
	active count = 1
	path = /Users/u/Library/LaunchAgents/com.agent-factory.daemon.plist
	type = LaunchAgent
	state = running

	program = /Users/u/.local/bin/af
	arguments = {
		/Users/u/.local/bin/af
		daemon
	}

	domain = gui/501 [100005]
	runs = 1
	pid = 4321
	immediate reason = speculative
	last exit code = (never exited)

	endpoints = {
		"com.example.endpoint" = {
			port = 0x1234
			active = 0
		}
	}
}
`

// launchdPrintStopped is the same job loaded but not running, as after a
// crash while KeepAlive's throttle holds the respawn.
const launchdPrintStopped = `gui/501/com.agent-factory.daemon = {
	active count = 0
	path = /Users/u/Library/LaunchAgents/com.agent-factory.daemon.plist
	type = LaunchAgent
	state = not running

	runs = 3
	last exit code = 1
}
`

func TestParseLaunchdActivation(t *testing.T) {
	started := time.Now().Add(-90 * time.Second)
	lookup := func(pid int) (proctree.Process, error) {
		if pid != 4321 {
			t.Fatalf("looked up pid %d, want the job's 4321", pid)
		}
		return proctree.Process{PID: pid, StartID: 77, StartedAt: started}, nil
	}

	act, err := parseLaunchdActivation(launchdPrintRunning, lookup)
	if err != nil {
		t.Fatalf("parse running job: %v", err)
	}
	if act.State != "active" || !act.StartedAt.Equal(started) || act.starting() {
		t.Fatalf("a job running for 90s must read as active and not starting, got %+v", act)
	}
	if act.identity() != "pid 4321 start 77@0" {
		t.Fatalf("identity = %q, want one naming the pid and its start", act.identity())
	}

	stopped, err := parseLaunchdActivation(launchdPrintStopped, lookup)
	if err != nil || stopped.State != "not running" || !stopped.starting() {
		t.Fatalf("a job launchd is not running must count as starting, got %+v, %v", stopped, err)
	}

	young, err := parseLaunchdActivation(launchdPrintRunning, func(pid int) (proctree.Process, error) {
		return proctree.Process{PID: pid, StartedAt: time.Now().Add(-time.Second)}, nil
	})
	if err != nil || !young.starting() {
		t.Fatalf("a job started a second ago must count as starting, got %+v, %v", young, err)
	}

	future, err := parseLaunchdActivation(launchdPrintRunning, func(pid int) (proctree.Process, error) {
		return proctree.Process{PID: pid, StartedAt: time.Now().Add(time.Hour)}, nil
	})
	if err != nil || !future.starting() {
		t.Fatalf("a start time ahead of the clock cannot be aged and must count as starting, got %+v, %v", future, err)
	}

	for name, tc := range map[string]struct {
		out    string
		lookup func(int) (proctree.Process, error)
	}{
		"empty output":          {"", lookup},
		"running but no pid":    {"\tstate = running\n", lookup},
		"garbled pid":           {"\tstate = running\n\tpid = soon\n", lookup},
		"process lookup fails":  {launchdPrintRunning, func(int) (proctree.Process, error) { return proctree.Process{}, errors.New("sysctl failed") }},
		"process has no start":  {launchdPrintRunning, func(pid int) (proctree.Process, error) { return proctree.Process{PID: pid}, nil }},
		"process already gone":  {launchdPrintRunning, func(int) (proctree.Process, error) { return proctree.Process{}, proctree.ErrProcessExited }},
		"only a nested running": {"\tstate = running\n\tendpoints = {\n\t\tstate = not running\n\t}\n", lookup},
	} {
		if act, err := parseLaunchdActivation(tc.out, tc.lookup); err == nil {
			t.Errorf("%s: parsed as %+v, want an error (which the reclaim reads as starting)", name, act)
		}
	}
}

// installFakeLaunchdJob is fakeSystemdUnit behind a fake launchctl on a
// darwin-configured home. The job's process start time is read from the
// unit's activation stamp, on the fake clock.
func installFakeLaunchdJob(t *testing.T, bootDelay, startedAgo time.Duration) *fakeSystemdUnit {
	t.Helper()
	installLaunchdTestHome(t)
	u := newFakeUnit(t, bootDelay, startedAgo)
	st := shellQuote(u.stateDir)
	u.installManager("launchctl", "#!/bin/sh\n"+
		"case \"$1\" in\n"+
		"  kickstart) if [ \"$2\" = -k ]; then printf 'restart\\n' >> "+st+"/restarts; cp "+st+"/clock "+st+"/activated.$$ && mv "+st+"/activated.$$ "+st+"/activated; fi; exit 0;;\n"+
		"  print) printf '%s = {\\n\\tstate = running\\n\\tpid = 4321\\n}\\n' \"$2\"; exit 0;;\n"+
		"esac\n"+
		"exit 64\n")
	setLaunchdProcessLookup(t, func(pid int) (proctree.Process, error) {
		data, err := os.ReadFile(filepath.Join(u.stateDir, "activated"))
		if err != nil {
			return proctree.Process{}, err
		}
		us, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
		if err != nil {
			return proctree.Process{}, err
		}
		age := fakeUnitClockNow() - time.Duration(us)*time.Microsecond
		return proctree.Process{PID: pid, StartID: uint64(us), StartedAt: time.Now().Add(-age)}, nil
	})
	return u
}

func installLaunchdTestHome(t *testing.T) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	withAutostartTestEnv(t, "darwin")
}

func setLaunchdProcessLookup(t *testing.T, lookup func(int) (proctree.Process, error)) {
	t.Helper()
	prev := launchdProcessLookup
	t.Cleanup(func() { launchdProcessLookup = prev })
	launchdProcessLookup = lookup
}

// ensureConcurrently runs n unit-path ensures at once, as n af clients would.
func ensureConcurrently(t *testing.T, n int, deadline time.Time) []error {
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = ensureDaemonThroughUnitUntil(func() error {
				t.Error("a home launchd supervises must never get an ad-hoc daemon")
				return nil
			}, deadline)
		}(i)
	}
	wg.Wait()
	return errs
}

// TestLaunchdEnsureDoesNotKillAStartingJob is the #8667 upgrade timeline:
// four clients start their ensure while the old daemon is shutting down, the
// upgrade's own `kickstart -k` lands inside their wait, and the new daemon
// takes longer to answer than they have left. No client may kill it.
func TestLaunchdEnsureDoesNotKillAStartingJob(t *testing.T) {
	u := installFakeLaunchdJob(t, 2500*time.Millisecond, time.Hour)
	upgrade := time.AfterFunc(700*time.Millisecond, u.upgradeRestart)
	defer upgrade.Stop()

	errs := ensureConcurrently(t, 4, time.Now().Add(time.Second))
	if n := u.restarts(); n != 0 {
		t.Fatalf("clients ran kickstart -k on a job the upgrade had just started %d times (want 0) — the #8667 stampede", n)
	}
	for i, err := range errs {
		if err != nil {
			t.Errorf("client %d: a starting job's daemon answered inside the bounded wait, got: %v", i, err)
		}
	}
}

// TestLaunchdEnsureReclaimsAWedgedJobOnce: the job has been running for an
// hour and its daemon never answers. One `kickstart -k` repairs it; more only
// kill the daemon that one is booting.
func TestLaunchdEnsureReclaimsAWedgedJobOnce(t *testing.T) {
	u := installFakeLaunchdJob(t, 300*time.Millisecond, time.Hour)

	errs := ensureConcurrently(t, 4, time.Now().Add(500*time.Millisecond))
	if n := u.restarts(); n != 1 {
		t.Fatalf("concurrent clients ran kickstart -k on one wedged job %d times (want exactly 1)", n)
	}
	for i, err := range errs {
		if err != nil {
			t.Errorf("client %d: the reclaimed daemon answered, got: %v", i, err)
		}
	}
}

// TestLaunchdEnsureDoesNotKillWhenFactsUnreadable: a job whose pid or start
// time cannot be read might be starting, so the client waits and reports the
// silent daemon instead of killing it. A job that stays wedged is still
// reclaimed through `af daemon adopt`, which the refusal names.
func TestLaunchdEnsureDoesNotKillWhenFactsUnreadable(t *testing.T) {
	for name, tc := range map[string]struct {
		printArm string
		lookup   func(int) (proctree.Process, error)
	}{
		"print fails":         {"  print) exit 113;;\n", nil},
		"running without pid": {"  print) printf '\\tstate = running\\n'; exit 0;;\n", nil},
		"not running":         {"  print) printf '\\tstate = not running\\n'; exit 0;;\n", nil},
		"start time unreadable": {"  print) printf '\\tstate = running\\n\\tpid = 4321\\n'; exit 0;;\n",
			func(int) (proctree.Process, error) { return proctree.Process{}, errors.New("sysctl failed") }},
	} {
		t.Run(name, func(t *testing.T) {
			installLaunchdTestHome(t)
			shrinkUnitReadinessBudgets(t)
			dir := t.TempDir()
			kills := filepath.Join(dir, "kills")
			script := "#!/bin/sh\n" +
				"case \"$1\" in\n" +
				"  kickstart) [ \"$2\" = -k ] && printf 'kill\\n' >> " + shellQuote(kills) + "; exit 0;;\n" +
				tc.printArm +
				"esac\n" +
				"exit 64\n"
			if err := os.WriteFile(filepath.Join(dir, "launchctl"), []byte(script), 0o700); err != nil {
				t.Fatalf("write fake launchctl: %v", err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			if tc.lookup != nil {
				setLaunchdProcessLookup(t, tc.lookup)
			}

			err := ensureDaemonThroughUnitUntil(func() error {
				t.Error("a home launchd supervises must never get an ad-hoc daemon")
				return nil
			}, time.Now().Add(200*time.Millisecond))
			if err == nil {
				t.Fatal("a daemon that never answered was reported ready")
			}
			if !strings.Contains(err.Error(), "af daemon adopt") {
				t.Errorf("the refusal must name adopt as the way to reclaim a wedged job, got: %v", err)
			}
			if data, _ := os.ReadFile(kills); bytes.Count(data, []byte("kill\n")) != 0 {
				t.Fatalf("ran kickstart -k on a job whose start could not be read (%d times, want 0)", bytes.Count(data, []byte("kill\n")))
			}
		})
	}
}

// TestLaunchdEnsureReclaimsAJobUnreadableForTheGrace is the bound on waiting:
// a job whose start launchd will not describe is still reclaimed, once, after
// its reads have failed for the grace, and the next failure starts a new
// episode rather than a second kill. A stale episode, whose last failure is
// older than the grace, does not count.
func TestLaunchdEnsureReclaimsAJobUnreadableForTheGrace(t *testing.T) {
	for name, tc := range map[string]struct {
		firstAgo, lastAgo time.Duration
		wantKills         int
	}{
		"unreadable for two minutes": {2 * time.Minute, 10 * time.Second, 1},
		"stale episode":              {2 * time.Hour, 2 * time.Hour, 0},
		"unreadable for a moment":    {5 * time.Second, time.Second, 0},
	} {
		t.Run(name, func(t *testing.T) {
			installLaunchdTestHome(t)
			shrinkUnitReadinessBudgets(t)
			dir := t.TempDir()
			kills := filepath.Join(dir, "kills")
			script := "#!/bin/sh\n" +
				"case \"$1\" in\n" +
				"  kickstart) [ \"$2\" = -k ] && printf 'kill\\n' >> " + shellQuote(kills) + "; exit 0;;\n" +
				"  print) exit 113;;\n" +
				"esac\n" +
				"exit 64\n"
			if err := os.WriteFile(filepath.Join(dir, "launchctl"), []byte(script), 0o700); err != nil {
				t.Fatalf("write fake launchctl: %v", err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			record, err := unitReclaimRecordPath()
			if err != nil {
				t.Fatalf("record path: %v", err)
			}
			now := time.Now()
			seed := "unreadable " + strconv.FormatInt(now.Add(-tc.firstAgo).UnixMilli(), 10) + " " + strconv.FormatInt(now.Add(-tc.lastAgo).UnixMilli(), 10) + "\n"
			if err := os.WriteFile(record, []byte(seed), 0o600); err != nil {
				t.Fatalf("seed record: %v", err)
			}

			for i := 0; i < 2; i++ {
				if err := ensureDaemonThroughUnitUntil(func() error {
					t.Error("a home launchd supervises must never get an ad-hoc daemon")
					return nil
				}, time.Now().Add(200*time.Millisecond)); err == nil {
					t.Fatalf("client %d: a daemon that never answered was reported ready", i)
				}
			}
			data, _ := os.ReadFile(kills)
			if n := bytes.Count(data, []byte("kill\n")); n != tc.wantKills {
				t.Fatalf("two clients ran kickstart -k %d times, want %d", n, tc.wantKills)
			}
		})
	}
}
