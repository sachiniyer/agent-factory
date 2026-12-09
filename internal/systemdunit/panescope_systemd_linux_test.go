//go:build linux

package systemdunit

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// procCgroupLeaf reads a live process's leaf cgroup off /proc — the only honest
// proof of an attach, because StartTransientUnit answers before the manager has
// moved the pid.
func procCgroupLeaf(t *testing.T, pid int) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cgroup"))
	if err != nil {
		t.Fatalf("read pid %d cgroup: %v", pid, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "0::"); ok {
			return path.Base(strings.TrimSpace(rest))
		}
	}
	t.Fatalf("pid %d has no unified cgroup line:\n%s", pid, data)
	return ""
}

// TestRealSystemdTransientScopeAttachesTheNamedPid is the real-manager half of
// the #8113 move: StartTransientUnit with PIDs=[pid] must actually relocate a
// live child into a fresh scope carrying the caller's name. The pane shim calls
// this on itself; the test calls it on a sleeper child because moving the test
// binary would relocate every later test in this process.
func TestRealSystemdTransientScopeAttachesTheNamedPid(t *testing.T) {
	requireRealUserManager(t)
	if _, err := exec.LookPath("busctl"); err != nil {
		t.Fatalf("busctl is required when AF_SYSTEMD_LIFECYCLE_TEST=1: %v", err)
	}

	unit := fmt.Sprintf("%sselftest-%d.scope", PaneScopeUnitPrefix, os.Getpid())
	t.Cleanup(func() { stopUnit(unit) })
	pidFile := filepath.Join(t.TempDir(), "sleeper.pid")
	pid, _ := startSleeper(t, exec.Command("sh", "-c",
		fmt.Sprintf("printf '%%s' \"$$\" > %q; sleep 120", pidFile)), pidFile)

	if err := busctlStartTransientScope(context.Background(), unit, "af pane scope selftest", pid); err != nil {
		t.Fatalf("StartTransientUnit for pid %d: %v", pid, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if leaf := procCgroupLeaf(t, pid); leaf == unit {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d still in %q 10s after a successful call; never attached to %s", pid, procCgroupLeaf(t, pid), unit)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The scope is a real loaded unit, and the kernel's own roster — the
	// scope's cgroup.procs — names the pid a member. A scope has no MainPID
	// property for the manager to report; membership is proven from the
	// cgroup, never from a unit property.
	if state := unitActiveState(t, unit); state != "active" {
		t.Fatalf("scope %s ActiveState = %q, want active", unit, state)
	}
	if members := scopeCgroupProcs(t, unit); !slices.Contains(members, pid) {
		t.Fatalf("scope %s cgroup.procs = %v, want pid %d inside", unit, members, pid)
	}
}

// scopeCgroupProcs returns the pids the kernel lists as members of a unit's
// cgroup — /sys/fs/cgroup/<ControlGroup>/cgroup.procs.
func scopeCgroupProcs(t *testing.T, unit string) []int {
	t.Helper()
	cg, err := exec.Command("systemctl", "--user", "show", unit, "-p", "ControlGroup", "--value").Output()
	if err != nil || strings.TrimSpace(string(cg)) == "" {
		t.Fatalf("read %s ControlGroup: %v %s", unit, err, cg)
	}
	data, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", strings.TrimSpace(string(cg)), "cgroup.procs"))
	if err != nil {
		t.Fatalf("read %s cgroup.procs under %s: %v", unit, cg, err)
	}
	var pids []int
	for _, field := range strings.Fields(string(data)) {
		pid, convErr := strconv.Atoi(field)
		if convErr != nil {
			t.Fatalf("cgroup.procs of %s carried a non-pid %q", unit, field)
		}
		pids = append(pids, pid)
	}
	return pids
}
