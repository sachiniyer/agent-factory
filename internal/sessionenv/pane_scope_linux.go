//go:build linux

package sessionenv

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/sachiniyer/agent-factory/internal/systemdunit"
	"github.com/sachiniyer/agent-factory/log"
)

// paneScopeWarningName is the stable name of the one warning a failed
// self-move logs (#8113). Tests and operators can grep for it.
const paneScopeWarningName = "pane scope move failed"

// paneScopeMoveBound bounds the shim's wait for systemd to attach this
// process to its fresh scope. The attach normally lands in single-digit
// milliseconds; the bound only caps the pathological case (a wedged user
// manager), where the pane launches anyway.
//
// Vars rather than constants, and function-value seams, only so a test can
// exercise the shim without a real systemd manager — production never
// reassigns them.
var (
	paneScopeMoveBound         = 1200 * time.Millisecond
	selfInTmuxServerCgroup     = systemdunit.SelfInTmuxServerCgroup
	moveSelfIntoTransientScope = systemdunit.MoveSelfIntoTransientScope
)

// movePaneRootIntoOwnScope is the #8113 mechanism. This process IS the pane
// root — the pid tmux 3.4+ asks systemd to move into a tmux-spawn scope, and
// the pid that then execs the /bin/sh which may FORK the agent. Moving the
// root before that fork is what puts the agent in a cgroup of its own: a
// child forked while the root still sat in the server's scope would stay
// there, because a cgroup move never propagates to children that already
// exist.
//
// It runs on every shim path after the identity stamp: by the time the stamp
// round-trips, tmux 3.4+'s own StartTransientUnit for this pid is already
// queued on the manager, so whichever attach lands last wins — an ending in
// tmux-spawn-*.scope satisfies the property exactly like af-pane-*.scope.
//
// It fails open on purpose: a pane must never be refused over containment
// bookkeeping, so a refused or unprovable move logs one named warning and the
// agent launches anyway — the state before #8113, never worse.
func movePaneRootIntoOwnScope() {
	if os.Getenv("TMUX_PANE") == "" {
		// Not a pane root: nothing to scope on its own.
		return
	}
	if !selfInTmuxServerCgroup() {
		return
	}
	unit := fmt.Sprintf("%s%d-%s.scope",
		systemdunit.PaneScopeUnitPrefix, os.Getpid(),
		strconv.FormatInt(time.Now().UnixNano(), 36))
	if err := moveSelfIntoTransientScope(unit,
		"af pane agent "+strconv.Itoa(os.Getpid()), paneScopeMoveBound); err != nil {
		warnPaneScopeMoveFailed(unit, err)
	}
}

// warnPaneScopeMoveFailed emits the one named warning a failed self-move
// gets, to the pane's own stderr — the channel whose lifetime is this
// pane's — and, when the AF log path resolves, appended to agent-factory.log
// so the failure outlives the pane. Both writes are best-effort: the pane
// launches regardless.
func warnPaneScopeMoveFailed(unit string, err error) {
	detail := fmt.Sprintf("af: %s (%s): %v; this pane's process tree stays in its tmux server's cgroup, "+
		"where one OOM kill could still stop the server and every session on it (#8113)",
		paneScopeWarningName, unit, err)
	_, _ = fmt.Fprintln(os.Stderr, detail)
	logPath := log.LogFilePath()
	if logPath == "" {
		return
	}
	if writer, werr := log.NewRotatingFile(logPath, 0o600); werr == nil {
		_, _ = fmt.Fprintf(writer, "%s %s\n", time.Now().Format(time.RFC3339), detail)
		_ = writer.Close()
	}
}
