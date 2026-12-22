package commands

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/daemon"
)

// TestRespawnAfterUpgradeWaitsForTheUnitDaemon (#8664): a unit restart that
// was accepted is not a daemon that answers. The respawn waits for the new
// daemon, only by pinging, and reports a daemon that has not answered.
func TestRespawnAfterUpgradeWaitsForTheUnitDaemon(t *testing.T) {
	restartCalls, ensureCalls := stubRespawnCollaborators(t, true, nil)
	notReady := errors.New("daemon did not become ready: connection refused")
	var waited time.Duration
	waitForRespawnedDaemonFn = func(timeout time.Duration) error {
		waited = timeout
		return notReady
	}

	got, err := respawnDaemonAfterUpgrade(testUpgradeDaemonPath, daemon.ShutdownTarget{})
	if err != nil {
		t.Fatalf("respawnDaemonAfterUpgrade: %v", err)
	}
	if !errors.Is(got.NotReadyErr, notReady) {
		t.Fatalf("NotReadyErr = %v, want the readiness failure", got.NotReadyErr)
	}
	if waited != respawnReadyTimeout {
		t.Fatalf("waited %s for the new daemon, want the bounded %s", waited, respawnReadyTimeout)
	}
	if *restartCalls != 1 || *ensureCalls != 0 {
		t.Fatalf("restarts = %d, ad-hoc ensures = %d; want 1 and 0 — a slow unit daemon must not be restarted again or replaced", *restartCalls, *ensureCalls)
	}
}

// TestUpgrade_UnitDaemonNotAnsweringIsReported (#8664): `af upgrade` must not
// claim it restarted the daemon until the new one answers, and must name the
// next command. The exit status stays zero: the upgrade itself landed.
func TestUpgrade_UnitDaemonNotAnsweringIsReported(t *testing.T) {
	_, url := upgradeHarness(t)
	stubShutdown(t, daemon.ShutdownViaRPC, nil)
	stubDaemonHealth(t, daemon.HealthStatus{})
	stubRespawnCollaborators(t, true, nil)
	waitForRespawnedDaemonFn = func(time.Duration) error { return errors.New("connection refused") }

	var out, errOut bytes.Buffer
	if err := runUpgrade(&out, &errOut, url, false); err != nil {
		t.Fatalf("runUpgrade: %v", err)
	}
	if strings.Contains(out.String(), "Restarted the running daemon") {
		t.Fatalf("stdout claims the daemon restarted before it answered.\nstdout=%q", out.String())
	}
	for _, want := range []string{"has not answered after", "af daemon status", "af daemon adopt"} {
		if !strings.Contains(errOut.String(), want) {
			t.Fatalf("stderr missing %q.\nstderr=%q", want, errOut.String())
		}
	}
}

// TestRunDaemonRestart_UnitDaemonNotAnsweringIsReported is the same rule for
// `af daemon restart`, with its zero exit status kept for the scripts that
// read a non-zero one as a failed restart.
func TestRunDaemonRestart_UnitDaemonNotAnsweringIsReported(t *testing.T) {
	out, errOut := daemonRestartPresentHarness(t, daemon.ShutdownViaRPC, respawnResult{NotReadyErr: errors.New("connection refused")})

	if err := runDaemonRestart(out, errOut); err != nil {
		t.Fatalf("runDaemonRestart: %v", err)
	}
	if strings.Contains(out.String(), "daemon restarted") {
		t.Fatalf("stdout claims the daemon restarted before it answered.\nstdout=%q", out.String())
	}
	if !strings.Contains(errOut.String(), "has not answered after") || !strings.Contains(errOut.String(), "af daemon status") {
		t.Fatalf("stderr must say the daemon has not answered and name the next command.\nstderr=%q", errOut.String())
	}
}
