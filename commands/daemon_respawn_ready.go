package commands

import (
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/log"
)

// respawnReadyTimeout bounds how long the upgrade respawn waits for the daemon
// it restarted through the unit to answer. The daemon binds its control socket
// and answers Ping before it restores sessions (daemon.RunDaemon), so this
// covers only the startup ahead of that bind; the bound is generous for a slow
// host without letting `af upgrade` hang.
var respawnReadyTimeout = 30 * time.Second

// waitForRespawnedDaemonFn is indirected so respawn tests never ping the
// host's control socket.
var waitForRespawnedDaemonFn = daemon.WaitForDaemonReady

// awaitRespawnedUnitDaemon waits for the daemon a unit restart just started.
// It only pings: an ensure here would be one more client restarting a daemon
// that is still starting, which is the #8664 stampede.
func awaitRespawnedUnitDaemon() error {
	if err := waitForRespawnedDaemonFn(respawnReadyTimeout); err != nil {
		log.WarningLog.Printf("restarted the daemon autostart unit, but the new daemon has not answered after %s: %v", respawnReadyTimeout, err)
		return err
	}
	return nil
}

// respawnNotReadyNote is what `af upgrade` and `af daemon restart` print in
// place of "restarted" when the unit took the restart but the new daemon has
// not answered. The exit status stays zero: the restart was issued and the
// daemon may only be slow, and scripts read a non-zero status from `af daemon
// restart` as "the restart itself failed".
func respawnNotReadyNote(err error) string {
	return fmt.Sprintf("The daemon autostart unit was restarted, but the new daemon has not answered after %s (%v).\n"+
		"Run `af daemon status` to check; if it still is not answering, run `af daemon adopt` to restart it through the service manager.\n",
		respawnReadyTimeout, err)
}
