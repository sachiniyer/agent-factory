//go:build !linux

package sessionenv

// movePaneRootIntoOwnScope is a Linux mechanism: the pane shim leaves the
// tmux server's cgroup by moving itself into a transient systemd scope
// (#8113). On hosts without systemd's cgroup bookkeeping there is no shared
// kill domain to leave, and launching is unchanged.
func movePaneRootIntoOwnScope() {}
