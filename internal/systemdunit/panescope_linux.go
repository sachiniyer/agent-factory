//go:build linux

package systemdunit

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"time"
)

const (
	// TmuxServerScopePrefix begins the unit name of every transient scope af
	// runs a tmux server in: the dedicated server's
	// "agent-factory-tmux-server-…" and the per-session fallback's
	// "agent-factory-tmux-fallback-…" (session/tmux names both). A pane process
	// still sitting under it shares its tmux server's cgroup — and therefore
	// its OOM fate — which is the defect #8113 asks the pane shim to leave.
	TmuxServerScopePrefix = "agent-factory-tmux-"
	// PaneScopeUnitPrefix begins the unit name of the transient scope a pane's
	// exec shim moves itself into before it execs the agent (#8113), so the
	// pane's whole process tree is a kill domain of its own. The remainder is
	// "<pid>-<nonce>": the pid alone is not unique because a respawned pane
	// replaces the root with a fresh pid, and the nonce keeps two panes'
	// names distinct even under a recycled pid.
	PaneScopeUnitPrefix = "af-pane-"
)

// paneScopePollInterval is how often MoveSelfIntoTransientScope re-reads
// /proc/self/cgroup while it waits for the attach it asked for. The attach
// normally lands in single-digit milliseconds; every extra tick of waiting is
// time the pane's fork could run on unscoped.
const paneScopePollInterval = 10 * time.Millisecond

// selfCgroup is the proc file this process's cgroup membership is read from.
// A var rather than a const only so a test can point it at a fixture —
// production never reassigns it.
var selfCgroup = "/proc/self/cgroup"

// SelfCgroupLeaf reports the final path component of this process's cgroup on
// the unified hierarchy — for a scoped process, the name of the unit it is in
// ("agent-factory-tmux-server-….scope", "tmux-spawn-….scope"). It answers ""
// when /proc/self/cgroup has no unified line or cannot be read, which is also
// the answer on a host whose panes live in no systemd unit at all.
func SelfCgroupLeaf() string {
	data, err := os.ReadFile(selfCgroup)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		rest, ok := strings.CutPrefix(line, "0::")
		if !ok {
			continue
		}
		return path.Base(strings.TrimSpace(rest))
	}
	return ""
}

// SelfInTmuxServerCgroup reports whether this process still sits in a cgroup
// af runs a tmux server under: a scope named under TmuxServerScopePrefix, or
// the daemon unit itself, which hosts any adopted server a pre-scope daemon
// started inside its own cgroup. That is the case the pane shim's self-move
// exists for (#8113): a pane root there shares its tmux server's cgroup and
// its OOM kill domain.
//
// A pane tmux has already moved answers false — its tmux-spawn-*.scope is its
// own — and so does a pane hosted by a server af did not scope: a foreign or
// interactive server's cgroup is not af's to rearrange, and on tmux >=3.4 the
// server has already relocated that pane itself.
func SelfInTmuxServerCgroup() bool {
	leaf := SelfCgroupLeaf()
	if strings.HasPrefix(leaf, TmuxServerScopePrefix) && strings.HasSuffix(leaf, ".scope") {
		return true
	}
	return leaf == DaemonUnitName
}

// busctlStartTransientScope is a seam for tests. Production asks the user
// manager, through a busctl --user child, for a transient scope holding only
// pid: StartTransientUnit with PIDs=[pid] and mode fail, so an existing unit
// name is refused rather than taken over.
var busctlStartTransientScope = func(ctx context.Context, unit, description string, pid int) error {
	cmd := exec.CommandContext(ctx, "busctl", "--user", "--quiet", "call",
		"org.freedesktop.systemd1", "/org/freedesktop/systemd1",
		"org.freedesktop.systemd1.Manager", "StartTransientUnit",
		"ssa(sv)a(sa(sv))",
		unit, "fail",
		"2", "PIDs", "au", "1", strconv.Itoa(pid),
		"Description", "s", description,
		"0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("busctl StartTransientUnit %s: %w: %s", unit, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// MoveSelfIntoTransientScope asks the user manager to attach THIS process to
// a fresh transient scope named unit, then waits — bounded — until the kernel
// reports the process has left the cgroup it was in at entry. unit must end
// in ".scope".
//
// The wait is what makes the move usable before an exec. StartTransientUnit
// answers as soon as the job is queued; the pid is attached later — the same
// reply-before-attach gap behind tmux 3.4's #8113 race. A reply is therefore
// not proof, and the caller's agent must not be forked on it.
//
// A nil return means the process is out of the cgroup it entered in — under
// unit, or under a racing mover's unit: tmux 3.4+ keeps its own pending
// attach for the same pid, and whichever lands last wins, with both endings
// satisfying the need. An error means no move could be proved within bound —
// the call failed, or the attach still had not landed — and the caller is
// expected to launch anyway: fail-open is itself a requirement, because a
// pane must never be refused over containment bookkeeping.
func MoveSelfIntoTransientScope(unit, description string, bound time.Duration) error {
	if !strings.HasSuffix(unit, ".scope") {
		return fmt.Errorf("scope unit %q does not end in .scope", unit)
	}
	entry := SelfCgroupLeaf()
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	if err := busctlStartTransientScope(ctx, unit, description, os.Getpid()); err != nil {
		return err
	}
	for {
		if leaf := SelfCgroupLeaf(); leaf != "" && leaf != entry {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out after %s waiting for systemd to attach pid %d to %s",
				bound, os.Getpid(), unit)
		case <-time.After(paneScopePollInterval):
		}
	}
}
