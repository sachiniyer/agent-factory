package session

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/remoteenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The #8236 invariant: an injected value must never appear on any error, log,
// or bug-report surface. readBanner's failure arms fetch the in-container
// agent-server's startup log via a SUCCESSFUL `docker exec ... cat <log>` and
// embed it in the returned error; p.docker scrubs only FAILED calls, so the
// success-side embed must go through diagOut (which scrubs) rather than
// strings.TrimSpace(string(logOut)), which is raw. The sandbox twin of this
// exact code is pinned by TestReadBannerScrubsInjectedValuesFromTheStartupLog;
// these tests extend that contract to the docker backend's two arms.

// scrubLogLine is the startup-log text the stubbed `cat` returns: a line the
// agent-server's stderr could realistically emit that echoes an injected
// value verbatim (e.g. a clone helper the operator pointed GIT_SSH at).
func scrubLogLine(planted string) string {
	return "af: agent-server: fatal: cannot exec '" + planted + "': No such file or directory\n"
}

// TestDockerReadBannerDeadArmScrubsInjectedValuesFromTheStartupLog covers the
// dead-process arm: a poll that finds the server gone triggers a successful
// `docker exec cat <log>` whose output is embedded in the returned error.
// The embedded log MUST be scrubbed of the session's injected values — a
// successful cat bypasses p.docker's failed-call scrubber, so the embed site
// itself must scrub via diagOut.
func TestDockerReadBannerDeadArmScrubsInjectedValuesFromTheStartupLog(t *testing.T) {
	const planted = "banner-helper-SECRET-99"
	p := &dockerProvisioner{
		containerID: "cid123",
		spec: ProvisionSpec{InjectedEnv: []remoteenv.Var{{
			Entry: remoteenv.Entry{Name: "GIT_SSH", Source: remoteenv.SourceFile},
			Value: planted,
		}}},
	}
	t.Cleanup(SetDockerExecForTest(func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "kill -0"):
			// The banner poll finds the process dead — no banner body.
			return []byte(remoteProcDead + "\n"), nil
		case strings.Contains(joined, "cat "+dockerLogPath):
			// The diagnostic `cat` SUCCEEDS (err == nil): p.docker returns
			// the raw log bytes without scrubbing, so the embed must do it.
			return []byte(scrubLogLine(planted)), nil
		default:
			return nil, fmt.Errorf("unexpected docker call: %v", args)
		}
	}))

	_, err := p.readBanner()
	require.Error(t, err, "a dead process must surface the startup-log error")
	assert.Contains(t, err.Error(), "exited before reporting a startup banner")
	assert.NotContains(t, err.Error(), planted,
		"a successful startup-log read must not echo an injected value into the error")
	assert.Contains(t, err.Error(), remoteenv.ScrubMarker,
		"the injected value must be replaced with the scrub marker, not dropped silently")
}

// TestDockerReadBannerTimeoutArmScrubsInjectedValuesFromTheStartupLog covers
// the timeout arm: a server that never prints its banner outlives the poll
// deadline, which triggers the same successful `docker exec cat <log>` embed.
func TestDockerReadBannerTimeoutArmScrubsInjectedValuesFromTheStartupLog(t *testing.T) {
	const planted = "banner-helper-SECRET-99"
	// Shorten the banner poll so the deadline trips immediately rather than
	// holding the test for 45s. These are package vars for exactly this reason
	// (the dockerReapTimeout precedent): production never reassigns them.
	prevTimeout, prevInterval := dockerBannerPollTimeout, dockerBannerPollInterval
	dockerBannerPollTimeout = 50 * time.Millisecond
	dockerBannerPollInterval = 10 * time.Millisecond
	t.Cleanup(func() {
		dockerBannerPollTimeout = prevTimeout
		dockerBannerPollInterval = prevInterval
	})
	p := &dockerProvisioner{
		containerID: "cid123",
		spec: ProvisionSpec{InjectedEnv: []remoteenv.Var{{
			Entry: remoteenv.Entry{Name: "GIT_SSH", Source: remoteenv.SourceFile},
			Value: planted,
		}}},
	}
	t.Cleanup(SetDockerExecForTest(func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "kill -0"):
			// The server is alive but never prints a banner: the poll keeps
			// looping until the deadline trips the timeout arm.
			return []byte(remoteProcAlive + "\n"), nil
		case strings.Contains(joined, "cat "+dockerLogPath):
			return []byte(scrubLogLine(planted)), nil
		default:
			return nil, fmt.Errorf("unexpected docker call: %v", args)
		}
	}))

	_, err := p.readBanner()
	require.Error(t, err, "a timed-out banner must surface the startup-log error")
	assert.Contains(t, err.Error(), "did not report a startup banner")
	assert.NotContains(t, err.Error(), planted,
		"a successful startup-log read must not echo an injected value into the error")
	assert.Contains(t, err.Error(), remoteenv.ScrubMarker,
		"the injected value must be replaced with the scrub marker, not dropped silently")
}
