//go:build linux

package tmux

import (
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/sachiniyer/agent-factory/log"
)

// dedicatedServerOOMPolicyProperty keeps one OOM kill from ending every
// session (#8111). systemd's default OOMPolicy for a scope is stop: when the
// kernel OOM-kills ANY process in the dedicated server's scope, systemd stops
// the whole unit, and KillMode=control-group then kills the tmux server and
// every pane it hosts. continue leaves the scope running, so only the process
// the kernel chose dies.
const dedicatedServerOOMPolicyProperty = "--property=OOMPolicy=continue"

// launcherOutputLimit bounds how much of one launch attempt's output the
// rejection check reads back. systemd-run's refusal is two short lines; the
// bound only matters if something unexpected floods the log.
const launcherOutputLimit = 64 << 10

// scopeOOMPolicy latches, for one daemon configuration, that the user
// manager refused OOMPolicy= on a scope. systemd gained the property for
// scope units in v253; an older systemd-run fails with "Unknown assignment:
// OOMPolicy=continue", and an older manager behind a newer client fails with
// "Cannot set property OOMPolicy, or unknown property." Either way nothing
// launched. The latch makes every later relaunch skip the doomed attempt and
// keeps the warning to one line per daemon.
var scopeOOMPolicy struct {
	sync.Mutex
	rejected bool
}

func resetScopeOOMPolicyVerdict() {
	scopeOOMPolicy.Lock()
	scopeOOMPolicy.rejected = false
	scopeOOMPolicy.Unlock()
}

func scopeOOMPolicyAccepted() bool {
	scopeOOMPolicy.Lock()
	defer scopeOOMPolicy.Unlock()
	return !scopeOOMPolicy.rejected
}

// noteScopeOOMPolicyRejected latches the refusal and logs the one warning a
// daemon gives for it. The server still launches, without the property, so
// this is a weaker dedicated server rather than the per-session fallback.
func noteScopeOOMPolicyRejected(detail string) {
	scopeOOMPolicy.Lock()
	already := scopeOOMPolicy.rejected
	scopeOOMPolicy.rejected = true
	scopeOOMPolicy.Unlock()
	if already {
		return
	}
	log.WarningLog.Printf("tmux server OOMPolicy unsupported: systemd refused OOMPolicy=continue on the dedicated tmux server's scope (%s), "+
		"so af launches the server without it. systemd before 253 cannot set the property on a scope, and there an OOM kill of any "+
		"process in the server's scope stops the scope and every af session with it (#8111)", detail)
}

// scopeOOMPolicyRejectedError is one launch attempt that systemd refused
// because of OOMPolicy= alone. ensureDedicatedServer answers it with a single
// retry without the property; it never reaches a caller.
type scopeOOMPolicyRejectedError struct {
	detail    string
	launchErr error
}

func (e *scopeOOMPolicyRejectedError) Error() string {
	return fmt.Sprintf("systemd refused OOMPolicy=continue on the dedicated tmux server's scope (%s): %v", e.detail, e.launchErr)
}

func (e *scopeOOMPolicyRejectedError) Unwrap() error { return e.launchErr }

// launcherRejectedOOMPolicy reports whether the output one launch attempt
// appended to the server log, from offset on, names the OOMPolicy property —
// which both of systemd's refusals do, and which nothing else on this path
// prints. The launcher writes straight into the log file rather than through
// a pipe (a pipe would hold Wait open for the server's lifetime), so the log
// is where its refusal can be read back. offset < 0 means the attempt could
// not record where its output starts, and then nothing is claimed.
func launcherRejectedOOMPolicy(logPath string, offset int64) (string, bool) {
	if offset < 0 {
		return "", false
	}
	f, err := os.Open(logPath)
	if err != nil {
		return "", false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", false
	}
	if info.Size() < offset {
		// Truncated since the attempt began: whatever is there is newer.
		offset = 0
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return "", false
	}
	out, err := io.ReadAll(io.LimitReader(f, launcherOutputLimit))
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, "OOMPolicy") {
			return strings.TrimSpace(line), true
		}
	}
	return "", false
}

// Seams for tests: where this process reads its own cgroup membership and
// where the cgroup v2 hierarchy is mounted.
var (
	selfCgroupPath = "/proc/self/cgroup"
	cgroupFSRoot   = "/sys/fs/cgroup"
)

// scopeOOMKills reads the oom_kill counter of the wrapper's own cgroup, which
// is the dedicated server's scope, from its cgroup v2 memory.events (#8111).
// systemd creates that cgroup fresh for each launch, because every launch has
// its own unit name (#6180), so the counter covers exactly this server's life.
//
// The read is trusted only when the wrapper's cgroup IS unit's scope. A
// wrapper running anywhere else (by hand, or under a test) sits in a cgroup
// whose counter covers unrelated processes and history, so it answers unknown
// rather than a borrowed count. A host without the memory controller on its
// cgroup v2 hierarchy has no memory.events, and answers unknown too.
func scopeOOMKills(unit string) (int, bool) {
	if unit == "" {
		return 0, false
	}
	data, err := os.ReadFile(selfCgroupPath)
	if err != nil {
		return 0, false
	}
	var cgroup string
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "0::"); ok {
			cgroup = strings.TrimSpace(rest)
			break
		}
	}
	if cgroup == "" || path.Base(cgroup) != unit+".scope" {
		return 0, false
	}
	events, err := os.ReadFile(filepath.Join(cgroupFSRoot, cgroup, "memory.events"))
	if err != nil {
		return 0, false
	}
	return memoryEventsOOMKills(string(events))
}

// memoryEventsOOMKills parses the oom_kill line of a memory.events file. The
// key must match exactly: oom (the cgroup hit its limit) and oom_group_kill
// (a whole group was killed) sit beside it and count different things.
func memoryEventsOOMKills(events string) (int, bool) {
	for _, line := range strings.Split(events, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || key != "oom_kill" {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || n < 0 {
			return 0, false
		}
		return n, true
	}
	return 0, false
}
