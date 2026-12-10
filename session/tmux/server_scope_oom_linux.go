//go:build linux

package tmux

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/internal/systemdunit"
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
	fallbackOOMPolicyProbe.Lock()
	fallbackOOMPolicyProbe.done = false
	fallbackOOMPolicyProbe.accepted = false
	fallbackOOMPolicyProbe.Unlock()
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
// because of OOMPolicy= alone, returned only once the socket read
// definitively absent. ensureDedicatedServer answers it with a single retry
// without the property; it never reaches a caller.
type scopeOOMPolicyRejectedError struct {
	detail    string
	launchErr error
}

func (e *scopeOOMPolicyRejectedError) Error() string {
	return fmt.Sprintf("systemd refused OOMPolicy=continue on the dedicated tmux server's scope (%s): %v", e.detail, e.launchErr)
}

func (e *scopeOOMPolicyRejectedError) Unwrap() error { return e.launchErr }

// oomPolicyProbeTimeout bounds the one trivial scope the fallback path asks
// the manager for when no dedicated launch has answered the property
// question. The probe is a systemd-run of /bin/true; on a healthy manager it
// answers in tens of milliseconds, and this bound only caps a wedged one.
const oomPolicyProbeTimeout = 10 * time.Second

// fallbackOOMPolicyProbe caches the fallback path's verdict for the daemon
// generation: the property's support is a fact about this systemd, so asking
// once per generation is enough. resetScopeOOMPolicyVerdict clears it with
// the dedicated latch.
var fallbackOOMPolicyProbe struct {
	sync.Mutex
	done     bool
	accepted bool
}

// probeScopeOOMPolicyRefusal is a seam for tests. Production asks the manager
// for a trivial collected scope carrying the property and reports the refusal
// line when systemd's answer names OOMPolicy — the same two spellings
// launcherRejectedOOMPolicy reads back on the dedicated path. The fallback's
// own systemd-run writes its stderr into the pane's PTY, so on this path
// there is no launcher output to read a refusal back from; support has to be
// answered up front. answered is the verdict's definiteness: a clean run and
// a named refusal are both answers, while an unreachable manager or a
// transient error answers nothing — only a definitive outcome may latch.
var probeScopeOOMPolicyRefusal = func() (detail string, refused, answered bool) {
	ctx, cancel := context.WithTimeout(context.Background(), oomPolicyProbeTimeout)
	defer cancel()
	args := append(systemdunit.ScopePreamble(),
		"--unit=af-oomprobe-"+strconv.FormatInt(time.Now().UnixNano(), 36),
		dedicatedServerOOMPolicyProperty,
		"--", "/bin/true")
	out, err := exec.CommandContext(ctx, "systemd-run", args...).CombinedOutput()
	if err == nil {
		return "", false, true
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, "OOMPolicy") {
			return strings.TrimSpace(line), true, true
		}
	}
	return "", false, false
}

// fallbackScopeOOMPolicy reports whether the per-session fallback scope may
// carry OOMPolicy=continue (#8116 item O5). It takes the dedicated launch's
// latch first — a refusal already proved is never re-probed — and otherwise
// asks the probe above. Only a definitive outcome latches: a clean probe
// selects "carry", a named refusal latches the shared verdict and warns
// through noteScopeOOMPolicyRejected, and anything else — a bus stall past
// the probe bound, a fork failure under load — omits the property for that
// launch and is asked again at the next. Omission is always the launchable
// side: on a pre-253 manager a scope carrying the property is refused
// outright, so only a proved success may add it to a real session's argv.
func fallbackScopeOOMPolicy() bool {
	if !scopeOOMPolicyAccepted() {
		return false
	}
	fallbackOOMPolicyProbe.Lock()
	defer fallbackOOMPolicyProbe.Unlock()
	if !fallbackOOMPolicyProbe.done {
		detail, refused, answered := probeScopeOOMPolicyRefusal()
		switch {
		case refused:
			noteScopeOOMPolicyRejected(detail)
			fallbackOOMPolicyProbe.done = true
		case answered:
			fallbackOOMPolicyProbe.done = true
			fallbackOOMPolicyProbe.accepted = true
		}
	}
	return fallbackOOMPolicyProbe.accepted && scopeOOMPolicyAccepted()
}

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

// Variables rather than constants only so a test can shrink them; nothing
// else assigns them.
var (
	// scopeOOMSampleInterval is how often the wrapper samples its scope's
	// oom_kill counter while tmux runs: one small cgroupfs read per tick.
	scopeOOMSampleInterval = time.Second
	// oomAttributionWindow is how recently before tmux's death an OOM kill must
	// have landed in its scope for the death to be named an OOM kill. The
	// kernel counts the kill before it delivers SIGKILL, and a large victim
	// can take seconds to finish exiting, so a sample may see the count rise
	// a little before the wrapper sees tmux die.
	oomAttributionWindow = 10 * time.Second
)

// scopeOOMWatch samples the dedicated server scope's oom_kill counter while
// tmux runs (#8111). Under OOMPolicy=continue the counter only ever grows: a
// stray pane process OOM-killed hours earlier leaves it positive for the rest
// of the server's life, so the count at death cannot say whether tmux itself
// was the victim. The watch remembers when the counter last rose, and a
// SIGKILL death is attributed to the OOM killer only when a kill landed within
// oomAttributionWindow of it.
type scopeOOMWatch struct {
	unit string

	mu     sync.Mutex
	value  int
	known  bool
	roseAt time.Time

	stop chan struct{}
	done chan struct{}
}

// newScopeOOMWatch takes the baseline sample. Take it before tmux starts, so
// a kill during the server's life is a rise from it rather than part of it.
func newScopeOOMWatch(unit string, at time.Time) *scopeOOMWatch {
	w := &scopeOOMWatch{unit: unit}
	w.sample(at)
	return w
}

func (w *scopeOOMWatch) sample(at time.Time) {
	n, ok := scopeOOMKills(w.unit)
	if !ok {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.known && n > w.value {
		w.roseAt = at
	}
	w.value, w.known = n, true
}

// start samples every interval until halt. A baseline that could not be read
// starts nothing: a cgroup that is not the unit's scope, or a hierarchy
// without memory.events, will not become one while the wrapper runs.
func (w *scopeOOMWatch) start(every time.Duration) {
	w.mu.Lock()
	known := w.known
	w.mu.Unlock()
	if !known {
		return
	}
	w.stop, w.done = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(w.done)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-w.stop:
				return
			case at := <-ticker.C:
				w.sample(at)
			}
		}
	}()
}

// halt stops the sampler and waits for it. Safe to call more than once from
// the goroutine that started it.
func (w *scopeOOMWatch) halt() {
	if w == nil || w.stop == nil {
		return
	}
	close(w.stop)
	<-w.done
	w.stop = nil
}

// atDeath halts the sampler, takes a last sample at the moment of death, and
// reports the scope's lifetime OOM-kill count and whether a kill landed within
// oomAttributionWindow before it. A nil watch knows nothing.
func (w *scopeOOMWatch) atDeath(at time.Time) (kills int, known, recent bool) {
	if w == nil {
		return 0, false, false
	}
	w.halt()
	w.sample(at)
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.known {
		return 0, false, false
	}
	recent = !w.roseAt.IsZero() && at.Sub(w.roseAt) <= oomAttributionWindow
	return w.value, true, recent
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
