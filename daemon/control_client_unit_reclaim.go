package daemon

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/log"
)

// The reclaim below restarts a unit whose daemon does not answer. Before
// #8664 every af client that ran out of readiness budget issued that restart
// on its own, including against a unit that had become active a moment ago:
// on an upgrade, clients whose wait began while the old daemon was shutting
// down each restarted the daemon the upgrade had just started, every restart
// made the next client's ping fail too, and StartLimitBurst=5 was gone in
// four seconds. Two rules now bound it:
//
//   - A unit that became active less than unitStartingGrace ago is starting,
//     not wedged. Clients wait for it within unitStartingWaitBudget and never
//     restart it. The age comes from systemd's own activation stamp, and a
//     stamp that cannot be read counts as starting.
//   - A reclaim runs under a per-home file lock, and the lock holder records
//     which start of the unit it reclaimed. A client that reaches the lock
//     afterwards sees either a fresh start (so it waits) or the recorded one
//     (so it does not restart it again). That makes at most one reclaim per
//     start of the unit across every af process on the home.
//
// launchd has the same shape (#8667). The ensure path's plain `kickstart`
// leaves a running job alone, and the reclaim's `kickstart -k` is the restart.
// launchd reports no activation stamp, so a start is the job's pid from
// `launchctl print` plus that process's start time from the kernel.

// unitStartingGrace is how long after activation a unit counts as starting.
// It matches the unit's StartLimitInterval, so reclaims alone can issue at
// most one restart per start-limit window and can never spend the burst.
// A var so tests can shrink it; production never assigns it.
var unitStartingGrace = 60 * time.Second

// unitStartingWaitBudget is how much longer a client waits for a starting
// unit's daemon, past its ordinary readiness budget, before it reports that
// the daemon has not answered yet. A var so tests can shrink it.
var unitStartingWaitBudget = 10 * time.Second

// unitReclaimLockWait bounds the wait for another client's reclaim. The holder
// spends at most a re-ping, one show and one restart under the lock.
var unitReclaimLockWait = 2*ensureUnitStartTimeout + time.Second

// unitMonotonicNow reads the clock systemd stamps ActiveEnterTimestampMonotonic
// with. A var so tests can pin it to the fake manager's clock.
var unitMonotonicNow = func() (time.Duration, error) {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return 0, err
	}
	return time.Duration(ts.Nano()), nil
}

const (
	unitReclaimLockFileName   = "daemon-unit-reclaim.lock"
	unitReclaimRecordFileName = "daemon-unit-reclaim"
)

// unitActivation is one start of the unit as systemd reports it.
type unitActivation struct {
	State        string
	InvocationID string
	// Entered is ActiveEnterTimestampMonotonic: when the unit last entered the
	// active state, on CLOCK_MONOTONIC. Zero means systemd has no stamp.
	Entered time.Duration
	// StartedAt is the wall-clock start of launchd's job process, which
	// launchd itself does not report. Zero on linux.
	StartedAt time.Time
}

// identity names this start of the unit. InvocationID is unique per start
// where systemd reports it (v232+); the stamp tells starts apart without it.
func (a unitActivation) identity() string {
	return a.InvocationID + "@" + strconv.FormatInt(a.Entered.Microseconds(), 10)
}

// age is how long the unit has been active. ok is false when that cannot be
// told, which callers treat as starting.
func (a unitActivation) age() (time.Duration, bool) {
	if !a.StartedAt.IsZero() {
		// A clock stepped back makes the age negative: cannot tell.
		age := time.Since(a.StartedAt)
		return age, age >= 0
	}
	if a.Entered <= 0 {
		return 0, false
	}
	now, err := unitMonotonicNow()
	if err != nil || now < a.Entered {
		return 0, false
	}
	return now - a.Entered, true
}

// starting reports whether the unit must be waited for rather than reclaimed:
// it is not active (a restart is already in flight), it became active within
// the grace, or its activation cannot be read.
func (a unitActivation) starting() bool {
	if a.State != "active" {
		return true
	}
	age, ok := a.age()
	return !ok || age < unitStartingGrace
}

// readUnitActivation asks the service manager for the unit's state and when
// its current start began.
func readUnitActivation(deadline time.Time) (unitActivation, error) {
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	if autostartGOOS == "darwin" {
		out, err := exec.CommandContext(ctx, "launchctl", "print", launchdServiceTarget()).Output()
		if err != nil {
			return unitActivation{}, fmt.Errorf("launchctl print %s: %w", launchdServiceTarget(), err)
		}
		return parseLaunchdActivation(string(out), launchdProcessLookup)
	}
	out, err := exec.CommandContext(ctx, "systemctl", "--user", "show",
		"-p", "ActiveState", "-p", "ActiveEnterTimestampMonotonic", "-p", "InvocationID",
		autostartUnitName).Output()
	if err != nil {
		return unitActivation{}, fmt.Errorf("systemctl --user show %s: %w", autostartUnitName, err)
	}
	return parseUnitActivation(out)
}

func parseUnitActivation(out []byte) (unitActivation, error) {
	var a unitActivation
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		key, value, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok {
			continue
		}
		switch key {
		case "ActiveState":
			a.State = value
		case "InvocationID":
			a.InvocationID = value
		case "ActiveEnterTimestampMonotonic":
			us, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return unitActivation{}, fmt.Errorf("unreadable ActiveEnterTimestampMonotonic %q: %w", value, err)
			}
			a.Entered = time.Duration(us) * time.Microsecond
		}
	}
	if a.State == "" {
		return unitActivation{}, errors.New("systemctl show reported no ActiveState")
	}
	return a, nil
}

// launchdProcessLookup reads the job process's start time. A var so tests can
// fake the process behind a fixture pid.
var launchdProcessLookup = proctree.Lookup

// parseLaunchdActivation reads a `launchctl print` service block. A job with
// a pid is running, and that process's start time is when this start began.
// A job with no pid is reported by its state (not running, spawn scheduled,
// …), which counts as starting: the ensure path's kickstart has just asked
// launchd to run it. Anything else is an error, which callers also treat as
// starting.
func parseLaunchdActivation(out string, lookup func(int) (proctree.Process, error)) (unitActivation, error) {
	pid, ok := launchdJobPID(out)
	if !ok {
		// The service's own state is the first one printed; nested blocks
		// come after it.
		for _, line := range strings.Split(out, "\n") {
			if state, found := strings.CutPrefix(strings.TrimSpace(line), "state = "); found {
				if state = strings.TrimSpace(state); state != "running" && state != "" {
					return unitActivation{State: state}, nil
				}
				break
			}
		}
		return unitActivation{}, errors.New("launchctl print reported neither a pid nor a stopped state")
	}
	proc, err := lookup(pid)
	if err != nil {
		return unitActivation{}, fmt.Errorf("read the start time of launchd job pid %d: %w", pid, err)
	}
	if proc.StartedAt.IsZero() {
		return unitActivation{}, fmt.Errorf("launchd job pid %d has no start time", pid)
	}
	return unitActivation{
		State:        "active",
		InvocationID: fmt.Sprintf("pid %d start %d", pid, proc.StartID),
		StartedAt:    proc.StartedAt,
	}, nil
}

// reclaimOrAwaitUnit is the readiness wait's last step once the unit is active
// but its daemon does not answer: wait for a starting unit, reclaim a wedged
// one, at most once per start of the unit across every client of this home.
func reclaimOrAwaitUnit() error {
	act, err := readUnitActivation(time.Now().Add(ensureUnitStartTimeout))
	switch {
	case err != nil && autostartGOOS != "darwin":
		return awaitStartingUnit(fmt.Sprintf("its activation time could not be read (%v)", err))
	case err == nil && act.starting():
		return awaitStartingUnit(describeStartingUnit(act))
	}

	release, lockErr := lockUnitReclaim(time.Now().Add(unitReclaimLockWait))
	if lockErr != nil {
		return awaitStartingUnit(fmt.Sprintf("another client may be reclaiming it (%v)", lockErr))
	}
	restarted, reason := reclaimUnitLocked()
	release()
	if !restarted {
		return awaitStartingUnit(reason)
	}
	return waitForDaemonReady(time.Now().Add(daemonReadyTimeout))
}

// reclaimUnitLocked runs under the reclaim lock. It re-checks everything a
// client that held the lock before it may have changed, and restarts only the
// start of the unit nobody has reclaimed yet.
func reclaimUnitLocked() (restarted bool, reason string) {
	if waitForDaemonReady(time.Now().Add(daemonDialTimeout)) == nil {
		return false, "it answered while this client waited to reclaim it"
	}
	record, recordErr := unitReclaimRecordPath()
	if recordErr != nil {
		return false, fmt.Sprintf("the reclaim record could not be located (%v)", recordErr)
	}
	act, err := readUnitActivation(time.Now().Add(ensureUnitStartTimeout))
	if err != nil {
		if autostartGOOS != "darwin" {
			return false, fmt.Sprintf("its activation time could not be read (%v)", err)
		}
		act = unreadableLaunchdStart(record, time.Now())
		if act.starting() {
			return false, fmt.Sprintf("its pid and start time could not be read (%v); it is restarted only once that has lasted %s", err, unitStartingGrace)
		}
	}
	if act.starting() {
		return false, describeStartingUnit(act)
	}
	// An upgrade in flight owns the daemon's lifecycle: its own restart is the
	// start this client would otherwise be killing. Non-waking, so the check
	// cannot hold the lock for the gate's takeover wait.
	if homeDir, ok := configHomeDir(); ok {
		switch decision, _ := checkUpgradeGateUntil(homeDir, true, time.Now().Add(ensureUnitStartTimeout)); decision {
		case upgradeGateInProgress, upgradeGateRestoringPrevious:
			return false, "an upgrade is restarting the daemon"
		}
	}
	if prev, err := os.ReadFile(record); err == nil && strings.TrimSpace(string(prev)) == act.identity() {
		return false, "another client already restarted this start of the unit"
	}
	// Record before restarting: a restart that times out has still been
	// queued with the manager, and must not be followed by another.
	if err := os.WriteFile(record, []byte(act.identity()+"\n"), 0o600); err != nil {
		return false, fmt.Sprintf("the reclaim could not be recorded (%v)", err)
	}
	unit, restart := autostartUnitName, []string{"systemctl", "--user", "restart", autostartUnitName}
	if autostartGOOS == "darwin" {
		unit, restart = launchdServiceTarget(), []string{"launchctl", "kickstart", "-k", launchdServiceTarget()}
	}
	log.WarningLog.Printf("daemon unit %s has been active for a while without its daemon answering; restarting it through the service manager", unit)
	if err := runEnsureManagerCommand(time.Now().Add(ensureUnitStartTimeout), restart[0], restart[1:]...); err != nil {
		log.WarningLog.Printf("reclaiming daemon unit %s: %v", unit, err)
	}
	return true, ""
}

// unreadableLaunchdStart stands in for a start launchd would not describe.
// The record notes when the reads began failing and when they last failed;
// once they have failed for unitStartingGrace, the stand-in counts as wedged
// and is reclaimed once like any other start. A gap longer than the grace
// ends the episode, so an old one cannot make a new one look long. Darwin
// only: on linux an unreadable stamp keeps meaning wait.
func unreadableLaunchdStart(record string, now time.Time) unitActivation {
	var first, last int64
	if data, err := os.ReadFile(record); err == nil {
		_, _ = fmt.Sscanf(string(data), "unreadable %d %d", &first, &last)
	}
	if first == 0 || now.Sub(time.UnixMilli(last)) > unitStartingGrace {
		first = now.UnixMilli()
	}
	if err := os.WriteFile(record, []byte(fmt.Sprintf("unreadable %d %d\n", first, now.UnixMilli())), 0o600); err != nil {
		// Unrecorded, the episode cannot be timed: keep waiting.
		first = now.UnixMilli()
	}
	return unitActivation{
		State:        "active",
		InvocationID: fmt.Sprintf("unreadable since %d", first),
		StartedAt:    time.UnixMilli(first),
	}
}

func describeStartingUnit(act unitActivation) string {
	if act.State != "active" {
		return fmt.Sprintf("it is %s", act.State)
	}
	if age, ok := act.age(); ok {
		return fmt.Sprintf("it became active %s ago and is still starting", age.Round(100*time.Millisecond))
	}
	return "its activation time could not be read"
}

// awaitStartingUnit gives a unit that must not be restarted its bounded wait.
func awaitStartingUnit(reason string) error {
	if err := waitForDaemonReady(time.Now().Add(unitStartingWaitBudget)); err != nil {
		return fmt.Errorf("%w (the unit was not restarted: %s)", err, reason)
	}
	return nil
}

func unitReclaimRecordPath() (string, error) {
	dir, err := config.GetConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, unitReclaimRecordFileName), nil
}

// lockUnitReclaim takes the per-home reclaim lock, polling until deadline.
// flock locks belong to the open file description, so the lock excludes
// other af processes and other callers in this one alike.
func lockUnitReclaim(deadline time.Time) (func(), error) {
	dir, err := config.GetConfigDir()
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, unitReclaimLockFileName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || !time.Now().Before(deadline) {
			_ = f.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				return nil, errors.New("the reclaim lock is held by another client")
			}
			return nil, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}
