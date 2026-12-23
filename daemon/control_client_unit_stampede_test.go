package daemon

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// These tests pin #8664: on an upgrade, af clients whose readiness wait began
// while the old daemon was shutting down each restarted the unit the upgrade
// had just started, used up StartLimitBurst=5 in four seconds and took the
// daemon down for ~40s. The clients here are concurrent readiness waits
// against one fake service manager that models a unit's activation time and a
// daemon that takes a while to boot after each (re)start. Each client is its
// own goroutine with no in-process state shared through the reclaim path, the
// same as separate af processes: the only coordination they get is what the
// production code builds through the filesystem.

// fakeUnitClockOffset shifts the fake manager's monotonic clock forward so an
// activation "an hour ago" is a positive microsecond count on a host that
// booted less than an hour ago.
const fakeUnitClockOffset = 24 * time.Hour

// fakeLongActiveUnitShow is the `show` arm of a fake manager whose unit has
// been active since boot: a wedge the readiness reclaim must still restart
// (#4475), as opposed to a unit that is still starting (#8664).
const fakeLongActiveUnitShow = "  show) printf 'ActiveState=active\\nActiveEnterTimestampMonotonic=1\\n'; exit 0;;\n"

// fakeUnitClockNow is the monotonic reading the fake manager stamps
// activations with, in systemd's unit (microseconds since boot).
func fakeUnitClockNow() time.Duration {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		panic(fmt.Sprintf("read CLOCK_MONOTONIC: %v", err))
	}
	return time.Duration(ts.Nano()) + fakeUnitClockOffset
}

// fakeSystemdUnit is a service manager with one active unit. `restart`
// re-stamps the unit's activation time from a clock file the test keeps
// current, synchronously — as systemctl restart returns once a Type=simple
// unit is active again — and records the call. A daemon comes up bootDelay
// after each (re)start, and each restart kills the one that was booting or
// serving.
type fakeSystemdUnit struct {
	t         *testing.T
	stateDir  string
	bootDelay time.Duration

	mu        sync.Mutex
	closeSrv  func() error
	bootTimer *time.Timer
	seen      int
	stop      chan struct{}
	done      chan struct{}
}

func installFakeSystemdUnit(t *testing.T, bootDelay time.Duration, activatedAgo time.Duration) *fakeSystemdUnit {
	t.Helper()
	_, _ = installEnsureTestUnitAndManager(t, false)
	u := newFakeUnit(t, bootDelay, activatedAgo)
	st := shellQuote(u.stateDir)
	script := "#!/bin/sh\n" +
		"case \"$2\" in\n" +
		"  start) exit 0;;\n" +
		"  is-active) exit 0;;\n" +
		"  show) printf 'ActiveState=active\\nActiveEnterTimestampMonotonic=%s\\n' \"$(cat " + st + "/activated)\"; exit 0;;\n" +
		"  restart) printf 'restart\\n' >> " + st + "/restarts; cp " + st + "/clock " + st + "/activated.$$ && mv " + st + "/activated.$$ " + st + "/activated; exit 0;;\n" +
		"  reset-failed) exit 0;;\n" +
		"esac\n" +
		"exit 64\n"
	u.installManager("systemctl", script)
	return u
}

// newFakeUnit is the manager-independent half of a fake unit: its state files
// and the loop that boots a daemon after each start. The caller installs the
// manager binary that reads and writes those files.
func newFakeUnit(t *testing.T, bootDelay time.Duration, activatedAgo time.Duration) *fakeSystemdUnit {
	t.Helper()
	u := &fakeSystemdUnit{
		t:         t,
		stateDir:  t.TempDir(),
		bootDelay: bootDelay,
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
	}
	u.writeClock()
	u.writeState("activated", strconv.FormatInt((fakeUnitClockNow()-activatedAgo).Microseconds(), 10))
	u.writeState("restarts", "")
	go u.run()
	t.Cleanup(u.close)
	return u
}

// installManager puts script first on PATH as the manager binary name.
func (u *fakeSystemdUnit) installManager(name, script string) {
	u.t.Helper()
	managerDir := u.t.TempDir()
	if err := os.WriteFile(filepath.Join(managerDir, name), []byte(script), 0o700); err != nil {
		u.t.Fatalf("write fake %s: %v", name, err)
	}
	u.t.Setenv("PATH", managerDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func (u *fakeSystemdUnit) writeState(name, value string) {
	u.t.Helper()
	tmp := filepath.Join(u.stateDir, name+".write")
	if err := os.WriteFile(tmp, []byte(value), 0o600); err != nil {
		u.t.Errorf("write fake unit %s: %v", name, err)
		return
	}
	if err := os.Rename(tmp, filepath.Join(u.stateDir, name)); err != nil {
		u.t.Errorf("publish fake unit %s: %v", name, err)
	}
}

func (u *fakeSystemdUnit) writeClock() {
	u.writeState("clock", strconv.FormatInt(fakeUnitClockNow().Microseconds(), 10))
}

// run keeps the clock file current and turns each restart the manager
// recorded into a daemon kill plus a delayed boot.
func (u *fakeSystemdUnit) run() {
	defer close(u.done)
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-u.stop:
			return
		case <-ticker.C:
		}
		u.writeClock()
		if n := u.restarts(); n > u.seen {
			u.seen = n
			u.reboot()
		}
	}
}

// restarts counts the restarts the fake manager was asked for by a client.
func (u *fakeSystemdUnit) restarts() int {
	data, err := os.ReadFile(filepath.Join(u.stateDir, "restarts"))
	if err != nil {
		return 0
	}
	return bytes.Count(data, []byte("restart\n"))
}

// upgradeRestart is the restart `af upgrade` issues: a fresh activation the
// clients did not ask for, which they must not count against it.
func (u *fakeSystemdUnit) upgradeRestart() {
	u.writeState("activated", strconv.FormatInt(fakeUnitClockNow().Microseconds(), 10))
	u.reboot()
}

// reboot kills whatever daemon the unit was running and boots a new one
// bootDelay later.
func (u *fakeSystemdUnit) reboot() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.bootTimer != nil {
		u.bootTimer.Stop()
	}
	if u.closeSrv != nil {
		_ = u.closeSrv()
		u.closeSrv = nil
	}
	u.bootTimer = time.AfterFunc(u.bootDelay, func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.closeSrv != nil {
			return
		}
		closeSrv, err := startControlServer(nil, nil, nil, nil)
		if err != nil {
			u.t.Errorf("fake unit boot: %v", err)
			return
		}
		u.closeSrv = closeSrv
	})
}

func (u *fakeSystemdUnit) close() {
	close(u.stop)
	<-u.done
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.bootTimer != nil {
		u.bootTimer.Stop()
	}
	if u.closeSrv != nil {
		_ = u.closeSrv()
	}
}

// waitConcurrently runs n readiness waits at once, each with the admission
// deadline a client brings, and returns their errors.
func waitConcurrently(n int, deadline time.Time) []error {
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = waitForUnitDaemonReady(deadline)
		}(i)
	}
	wg.Wait()
	return errs
}

// TestUnitReadinessWaitDoesNotRestartAStartingUnit is the #8664 upgrade
// timeline. Four clients begin waiting while the old daemon is shutting down;
// the upgrade restarts the unit inside their wait; the new daemon takes longer
// to answer than the clients have left. The unit became active a moment ago,
// so it is starting, not wedged: no client may restart it.
func TestUnitReadinessWaitDoesNotRestartAStartingUnit(t *testing.T) {
	u := installFakeSystemdUnit(t, 2500*time.Millisecond, time.Hour)

	deadline := time.Now().Add(time.Second)
	upgrade := time.AfterFunc(700*time.Millisecond, u.upgradeRestart)
	defer upgrade.Stop()

	errs := waitConcurrently(4, deadline)
	if n := u.restarts(); n != 0 {
		t.Fatalf("clients restarted a unit the upgrade had just started %d times (want 0) — the #8664 stampede", n)
	}
	for i, err := range errs {
		if err != nil {
			t.Errorf("client %d: a starting unit's daemon answered inside the bounded wait, got: %v", i, err)
		}
	}
}

// TestUnitReadinessWaitReclaimsAWedgedUnitOnce is the wedge #4475 reclaims,
// reached by several clients at once: the unit has been active for an hour
// and its daemon never answers. One restart repairs it; every further client
// restart only kills the daemon that restart is booting.
func TestUnitReadinessWaitReclaimsAWedgedUnitOnce(t *testing.T) {
	u := installFakeSystemdUnit(t, 300*time.Millisecond, time.Hour)

	errs := waitConcurrently(4, time.Now().Add(500*time.Millisecond))
	if n := u.restarts(); n != 1 {
		t.Fatalf("concurrent clients restarted one wedged unit %d times (want exactly 1)", n)
	}
	for i, err := range errs {
		if err != nil {
			t.Errorf("client %d: the reclaimed daemon answered, got: %v", i, err)
		}
	}
}

// installCountingManager installs a fake manager whose unit is active, whose
// daemon never answers, whose `show` arm is showArm, and whose restarts are
// counted but change nothing. It returns the restart counter.
func installCountingManager(t *testing.T, showArm string) func() int {
	t.Helper()
	_, _ = installEnsureTestUnitAndManager(t, false)
	dir := t.TempDir()
	log := filepath.Join(dir, "restarts")
	script := "#!/bin/sh\n" +
		"case \"$2\" in\n" +
		"  start) exit 0;;\n" +
		"  is-active) exit 0;;\n" +
		showArm +
		"  restart) printf 'restart\\n' >> " + shellQuote(log) + "; exit 0;;\n" +
		"  reset-failed) exit 0;;\n" +
		"esac\n" +
		"exit 64\n"
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(script), 0o700); err != nil {
		t.Fatalf("write fake systemctl: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	shrinkUnitReadinessBudgets(t)
	return func() int {
		data, _ := os.ReadFile(log)
		return bytes.Count(data, []byte("restart\n"))
	}
}

func shrinkUnitReadinessBudgets(t *testing.T) {
	t.Helper()
	prevReady, prevStarting := daemonReadyTimeout, unitStartingWaitBudget
	t.Cleanup(func() { daemonReadyTimeout, unitStartingWaitBudget = prevReady, prevStarting })
	daemonReadyTimeout = 300 * time.Millisecond
	unitStartingWaitBudget = 300 * time.Millisecond
}

// TestUnitReadinessWaitDoesNotRestartWhenActivationUnreadable: a unit whose
// activation time cannot be read might be starting, so the reclaim fails
// toward waiting — it reports the silent daemon and restarts nothing.
func TestUnitReadinessWaitDoesNotRestartWhenActivationUnreadable(t *testing.T) {
	for name, showArm := range map[string]string{
		"show fails":   "  show) exit 1;;\n",
		"no timestamp": "  show) printf 'ActiveState=active\\nActiveEnterTimestampMonotonic=0\\n'; exit 0;;\n",
		"garbled":      "  show) printf 'ActiveState=active\\nActiveEnterTimestampMonotonic=soon\\n'; exit 0;;\n",
	} {
		t.Run(name, func(t *testing.T) {
			restarts := installCountingManager(t, showArm)
			err := waitForUnitDaemonReady(time.Now().Add(200 * time.Millisecond))
			if err == nil {
				t.Fatal("a daemon that never answered was reported ready")
			}
			if n := restarts(); n != 0 {
				t.Fatalf("restarted a unit whose activation time could not be read %d times (want 0)", n)
			}
		})
	}
}

// TestUnitReadinessWaitReclaimsEachStartAtMostOnce: a restart that did not
// produce a new start of the unit (it timed out, or the manager dropped it)
// must not be followed by another one from the next client. The reclaim
// record says which start was already reclaimed.
func TestUnitReadinessWaitReclaimsEachStartAtMostOnce(t *testing.T) {
	restarts := installCountingManager(t, fakeLongActiveUnitShow)
	for i := 0; i < 3; i++ {
		if err := waitForUnitDaemonReady(time.Now().Add(200 * time.Millisecond)); err == nil {
			t.Fatalf("client %d: a daemon that never answered was reported ready", i)
		}
	}
	if n := restarts(); n != 1 {
		t.Fatalf("three clients restarted one start of the unit %d times (want 1)", n)
	}
}

func TestParseUnitActivation(t *testing.T) {
	got, err := parseUnitActivation([]byte("ActiveState=active\nInvocationID=abc\nActiveEnterTimestampMonotonic=1500000\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := unitActivation{State: "active", InvocationID: "abc", Entered: 1500 * time.Millisecond}
	if got != want {
		t.Fatalf("parse = %+v, want %+v", got, want)
	}
	if _, err := parseUnitActivation([]byte("")); err == nil {
		t.Fatal("empty show output parsed as a unit")
	}
}
