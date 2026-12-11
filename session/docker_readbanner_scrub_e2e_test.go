package session

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/remoteenv"
	"github.com/stretchr/testify/assert"
)

// Real-docker end-to-end for the readBanner scrub fix. Unlike the unit tests
// (which stub the dockerExec seam), these tests start a REAL busybox container,
// plant a startup-log file containing the injected secret inside it, write a
// pidfile, and then call the REAL readBanner — which issues REAL `docker exec`
// calls against the running container. No dockerExec stub is installed, so the
// production docker call path (the one whose successful-call output bypasses
// the failed-only scrubber) is exercised for real. The fix's diagOut wrap is
// the only thing standing between the in-container log and the error string.
//
// Skips cleanly when docker is unavailable or under -short (CI's non-amd64
// cells run with -short; the amd64 cell runs the full suite against a real
// docker daemon).

func dockerAvailable(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("timing-sensitive real-docker e2e; skipped under -short")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Version}}").CombinedOutput(); err != nil {
		t.Skipf("docker daemon not reachable; skipping the real-docker e2e: %s", strings.TrimSpace(string(out)))
	}
}

// startLogTestContainer runs a detached busybox container (sleep 3600) and
// returns its container ID. The caller is responsible for removing it.
func startLogTestContainer(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "run", "-d", "--rm", "busybox:latest", "sh", "-c", "sleep 3600")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("could not start a busybox container for the real-docker e2e (image pull or daemon issue): %s\n%s", err, stderr.String())
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() {
		_ = exec.CommandContext(context.Background(), "docker", "rm", "-f", id).Run()
	})
	return id
}

// writeContainerFile writes text into a path inside the container via `docker exec`.
func writeContainerFile(t *testing.T, containerID, path, content string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	script := "printf %s " + shellQuote(content) + " > " + shellQuote(path)
	out, err := exec.CommandContext(ctx, "docker", "exec", containerID, "/bin/sh", "-c", script).CombinedOutput()
	if err != nil {
		t.Fatalf("writing %s in container %s: %v\n%s", path, containerID, err, out)
	}
}

// TestReadBanner_E2E_DeadArmScrubsInjectedValue starts a real busybox container,
// plants a startup log containing the injected secret, writes a pidfile pointing
// at a non-existent PID (so the liveness probe reports dead), and calls readBanner
// with the REAL dockerExec (no stub). The dead-process arm must embed the log via
// diagOut, so the secret is replaced with [REDACTED] in the returned error.
func TestReadBanner_E2E_DeadArmScrubsInjectedValue(t *testing.T) {
	dockerAvailable(t)
	const planted = "banner-helper-SECRET-e2e-dead"
	containerID := startLogTestContainer(t)
	writeContainerFile(t, containerID, dockerLogPath,
		"af: agent-server: fatal: cannot exec '"+planted+"': No such file or directory\n")
	// A non-existent PID so kill -0 fails → remoteProcDead.
	writeContainerFile(t, containerID, dockerPidPath, "99999\n")

	p := &dockerProvisioner{
		containerID: containerID,
		spec: ProvisionSpec{InjectedEnv: []remoteenv.Var{{
			Entry: remoteenv.Entry{Name: "GIT_SSH", Source: remoteenv.SourceFile},
			Value: planted,
		}}},
	}
	// Shorten the poll so a slow machine does not sit on the 45s default.
	prevTimeout, prevInterval := dockerBannerPollTimeout, dockerBannerPollInterval
	dockerBannerPollTimeout = 5 * time.Second
	dockerBannerPollInterval = 100 * time.Millisecond
	t.Cleanup(func() {
		dockerBannerPollTimeout = prevTimeout
		dockerBannerPollInterval = prevInterval
	})

	_, err := p.readBanner()
	assert.Error(t, err, "readBanner must return an error when the server is dead")
	if err == nil {
		return
	}
	assert.Contains(t, err.Error(), "exited before reporting a startup banner",
		"the dead-process arm wording must be preserved")
	assert.NotContains(t, err.Error(), planted,
		"the injected value must not appear verbatim in the real-docker error")
	assert.Contains(t, err.Error(), remoteenv.ScrubMarker,
		"the injected value must be replaced with [REDACTED] in the real-docker error")
}

// TestReadBanner_E2E_TimeoutArmScrubsInjectedValue plants the log and a pidfile
// pointing at an ALIVE process (PID 1 = the container's sleep), so the liveness
// probe reports alive and readBanner loops to the timeout. The timeout arm must
// embed the log via diagOut.
func TestReadBanner_E2E_TimeoutArmScrubsInjectedValue(t *testing.T) {
	dockerAvailable(t)
	const planted = "banner-helper-SECRET-e2e-timeout"
	containerID := startLogTestContainer(t)
	writeContainerFile(t, containerID, dockerLogPath,
		"af: agent-server: fatal: cannot exec '"+planted+"': No such file or directory\n")
	// PID 1 is the container's `sleep 3600` — kill -0 succeeds → alive, so the
	// poll keeps looping until the deadline trips the timeout arm.
	writeContainerFile(t, containerID, dockerPidPath, "1\n")

	p := &dockerProvisioner{
		containerID: containerID,
		spec: ProvisionSpec{InjectedEnv: []remoteenv.Var{{
			Entry: remoteenv.Entry{Name: "GIT_SSH", Source: remoteenv.SourceFile},
			Value: planted,
		}}},
	}
	prevTimeout, prevInterval := dockerBannerPollTimeout, dockerBannerPollInterval
	dockerBannerPollTimeout = 2 * time.Second
	dockerBannerPollInterval = 100 * time.Millisecond
	t.Cleanup(func() {
		dockerBannerPollTimeout = prevTimeout
		dockerBannerPollInterval = prevInterval
	})

	_, err := p.readBanner()
	assert.Error(t, err, "readBanner must return an error on banner timeout")
	if err == nil {
		return
	}
	assert.Contains(t, err.Error(), "did not report a startup banner",
		"the timeout arm wording must be preserved")
	assert.NotContains(t, err.Error(), planted,
		"the injected value must not appear verbatim in the real-docker error")
	assert.Contains(t, err.Error(), remoteenv.ScrubMarker,
		"the injected value must be replaced with [REDACTED] in the real-docker error")
}

// TestReadBanner_E2E_NonInjectedLogSurvives is the control: when the startup log
// does NOT contain an injected value, its text must reach the error unchanged.
// This proves the scrub is targeted, not blanket redaction.
func TestReadBanner_E2E_NonInjectedLogSurvives(t *testing.T) {
	dockerAvailable(t)
	const plainDiag = "af: agent-server: tmux not found on this image"
	containerID := startLogTestContainer(t)
	writeContainerFile(t, containerID, dockerLogPath, plainDiag+"\n")
	writeContainerFile(t, containerID, dockerPidPath, "99999\n")

	p := &dockerProvisioner{
		containerID: containerID,
		// No InjectedEnv: the scrubber is a no-op, so the log passes through
		// diagOut's TrimSpace verbatim.
		spec: ProvisionSpec{},
	}
	prevTimeout, prevInterval := dockerBannerPollTimeout, dockerBannerPollInterval
	dockerBannerPollTimeout = 5 * time.Second
	dockerBannerPollInterval = 100 * time.Millisecond
	t.Cleanup(func() {
		dockerBannerPollTimeout = prevTimeout
		dockerBannerPollInterval = prevInterval
	})

	_, err := p.readBanner()
	assert.Error(t, err)
	if err == nil {
		return
	}
	assert.Contains(t, err.Error(), "exited before reporting a startup banner")
	assert.Contains(t, err.Error(), plainDiag,
		"non-injected log content must reach the error unchanged — the scrub is targeted, not blanket")
	assert.NotContains(t, err.Error(), remoteenv.ScrubMarker,
		"no injected values → no scrub marker in the output")
}
