package session

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	aflog "github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/log/logtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withDaemonVersion records a daemon build version for the duration of a test.
func withDaemonVersion(t *testing.T, v string) {
	t.Helper()
	prev := DaemonVersion()
	SetDaemonVersion(v)
	t.Cleanup(func() { SetDaemonVersion(prev) })
}

// newLiveHost is the crashedHost stand-in with its agent-server already
// answering: the skewed build an in-place upgrade replaces.
func newLiveHost(t *testing.T, probe string) (*Instance, *sandboxProvisioner, *crashedHost) {
	t.Helper()
	inst, p, h := newCrashedHost(t, probe)
	h.mu.Lock()
	h.live = true
	h.mu.Unlock()
	p.launchScript = "echo relaunched & echo $!"
	return inst, p, h
}

// stageableBinary gives the provisioner a daemon-local candidate and answers
// the host's sha256 verification with the candidate's real digest.
func stageableBinary(t *testing.T, p *sandboxProvisioner, h *crashedHost) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "af")
	require.NoError(t, os.WriteFile(bin, []byte("fake af build"), 0755))
	p.afBin = bin
	sha, err := sha256File(bin)
	require.NoError(t, err)
	h.binSHA = sha
}

func TestAgentServerVersionSkewed(t *testing.T) {
	withDaemonVersion(t, "9.9.9")
	assert.True(t, agentServerVersionSkewed(agentHealthResp{OK: true, Version: "1.0.0"}, nil),
		"a live older build is a skew")
	assert.True(t, agentServerVersionSkewed(agentHealthResp{OK: true}, nil),
		"a health answer with no version predates the field — a skew")
	assert.True(t, agentServerVersionSkewed(agentHealthResp{}, errAgentRouteMissing),
		"a 404'd health route means the build predates /v1/health — a skew")
	assert.False(t, agentServerVersionSkewed(agentHealthResp{OK: true, Version: "9.9.9"}, nil),
		"the daemon's own build is not a skew")
	assert.False(t, agentServerVersionSkewed(agentHealthResp{}, errors.New("timeout")),
		"a health call that fails for another reason names no skew to act on")
	SetDaemonVersion("")
	assert.False(t, agentServerVersionSkewed(agentHealthResp{Version: "1.0.0"}, nil),
		"an unversioned daemon names no build to converge to")
	assert.False(t, agentServerVersionSkewed(agentHealthResp{}, errAgentRouteMissing))
}

// The skewed server is replaced by the daemon's build through the crash
// restart: stage, record the debt, SIGKILL — never SIGTERM, which would take
// the adopted workspace with it — relaunch, re-adopt.
func TestReattachUpgradesASkewedAgentServerInPlace(t *testing.T) {
	withDaemonVersion(t, "9.9.9")
	inst, p, h := newLiveHost(t, agentServerProvedDead)
	h.healthVersion = "1.0.0"
	h.bannerVersion = "9.9.9"
	h.binVersion = "9.9.9"
	stageableBinary(t, p, h)
	var infos logtest.Buffer
	aflog.CaptureOutput(t, aflog.InfoLog, "INFO: ", &infos)

	var persisted []string
	inst.SetRuntimeIdentityPersist(func(*Instance) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.events = append(h.events, "persist")
		persisted = append(persisted, "x")
		return nil
	})

	require.NoError(t, inst.ReattachSandbox())

	// The replacement ran: staged binary, identity-checked SIGKILL, relaunch.
	require.NotEmpty(t, h.killScripts, "the old server is stopped")
	for _, s := range h.killScripts {
		assert.Contains(t, s, "kill -9")
		assert.NotContains(t, s, `kill "$pid"`,
			"a server holding its workspace must never see SIGTERM — that destroys the worktree")
		assert.Contains(t, s, "matches_session", "the kill is still identity-checked")
	}
	assert.True(t, h.ran("echo relaunched"), "the persisted launch replays against the staged build")
	assert.True(t, h.staged, "the daemon's build was staged before the stop")
	// A daemon start reattaches every sandbox row, so the verify line must
	// say which session it was for or N rows print N identical lines (#8872).
	assert.Contains(t, infos.String(), `remote binary: session "reattach me": verified`)

	// Ordering: the stage and the recorded debt precede the stop.
	killAt := eventIndex(h.events, "kill")
	require.GreaterOrEqual(t, killAt, 0)
	assert.Less(t, eventIndex(h.events, "stream"), killAt, "the binary lands before anything is stopped")
	assert.Less(t, eventIndex(h.events, "persist"), killAt, "the adoption debt is recorded before the stop")
	assert.Less(t, killAt, eventIndex(h.events, "relaunch"), "the old build is gone before the new one launches")

	// The surviving workspace is re-adopted through the restore path, and the
	// row records the NEW build's identity.
	require.Len(t, h.lifecycle, 2)
	assert.Contains(t, h.lifecycle[0], "provision")
	assert.Contains(t, h.lifecycle[1], "launch")
	for _, call := range h.lifecycle {
		assert.Contains(t, call, `"first_time_setup":false`)
	}
	assert.Equal(t, "4343", p.remotePID)
	assert.Equal(t, "9.9.9", p.agentServerVersion)
	cleanup := inst.backend.(*sandboxBackend).cleanup
	assert.Equal(t, "4343", cleanup.RemotePID)
	assert.False(t, cleanup.AdoptPending)
	assert.NotNil(t, inst.remoteClient)
	assert.NotEmpty(t, persisted)
}

// A health route the build predates (a bare 404) is the same skew fact.
func TestReattachUpgradesAServerThatPredatesTheHealthRoute(t *testing.T) {
	withDaemonVersion(t, "9.9.9")
	inst, p, h := newLiveHost(t, agentServerProvedDead)
	h.health404 = true
	h.bannerVersion = "9.9.9"
	h.binVersion = "9.9.9"
	stageableBinary(t, p, h)

	require.NoError(t, inst.ReattachSandbox())
	require.NotEmpty(t, h.killScripts)
	assert.Equal(t, "9.9.9", p.agentServerVersion)
}

// When the versions match there is nothing to upgrade: no stage, no kill, no
// relaunch — the reattach binds what answered.
func TestReattachBindsAMatchingBuildWithoutTouchingIt(t *testing.T) {
	withDaemonVersion(t, "9.9.9")
	inst, p, h := newLiveHost(t, agentServerProvedDead)
	h.healthVersion = "9.9.9"
	stageableBinary(t, p, h)

	require.NoError(t, inst.ReattachSandbox())
	assert.Empty(t, h.killScripts)
	assert.False(t, h.ran("echo relaunched"), "no relaunch ran")
	assert.Empty(t, h.lifecycle, "no adoption was needed")
	assert.NotNil(t, inst.remoteClient)
}

// A build af cannot stage — platform probe, stream and verify all exhausted —
// binds the still-running older server rather than stopping it.
func TestReattachBindsTheOldBuildWhenTheUpgradeCannotStage(t *testing.T) {
	withDaemonVersion(t, "9.9.9")
	inst, p, h := newLiveHost(t, agentServerProvedDead)
	h.healthVersion = "1.0.0"
	// The only candidate is the operator override, and the host reports the
	// staged build as the wrong version — the verify gate refuses it. The sha
	// must be VALID so the gate that fires is the version check, not the
	// earlier digest check.
	override := filepath.Join(t.TempDir(), "af-old")
	require.NoError(t, os.WriteFile(override, []byte("operator build"), 0755))
	p.sandboxBinary = override
	h.binVersion = "2.0.0" // not the daemon's
	sha, err := sha256File(override)
	require.NoError(t, err)
	h.binSHA = sha

	require.NoError(t, inst.ReattachSandbox())
	assert.Empty(t, h.killScripts, "the live server is never stopped on a pre-stop failure")
	assert.False(t, h.ran("echo relaunched"))
	assert.Equal(t, "4242", p.remotePID, "the old server's identity is what binds")
	assert.NotNil(t, inst.remoteClient)
	assert.False(t, p.adoptPending)
	// The stage repointed the session's af link at the rejected build before
	// refusing it; the last link must have put the old server's build back so
	// its pane's `af` and a later crash restart still exec a working binary.
	require.NotEmpty(t, h.linkTargets)
	assert.Equal(t, shellQuote(h.afLinkTarget), h.linkTargets[len(h.linkTargets)-1],
		"the failed stage restores the af link the running server launched from")
}

// When the af link's current target cannot even be read, the stage must not
// run at all — a restore that cannot tell "not a symlink" from "couldn't say"
// would rm -f the real link on a transient transport error. The old server
// binds instead.
func TestReattachBindsTheOldBuildWhenTheLinkCannotBeRead(t *testing.T) {
	withDaemonVersion(t, "9.9.9")
	inst, p, h := newLiveHost(t, agentServerProvedDead)
	h.healthVersion = "1.0.0"
	h.readlinkErr = true
	stageableBinary(t, p, h)

	require.NoError(t, inst.ReattachSandbox())
	assert.False(t, h.staged, "no stage runs without a provable restore path")
	assert.False(t, h.ran("rm -f "+shellQuote("/remote/af-sessions/x/af")),
		"the real link must never be removed on a read failure")
	assert.Empty(t, h.killScripts)
	assert.NotNil(t, inst.remoteClient)
	assert.Equal(t, "4242", p.remotePID)
}

// A stop signal that never left — 75 (identity unprovable) or 77 (the kill
// call failed) — means the old server is still alive: the reattach binds it
// like every other pre-stop skip instead of leaving the row Lost. 78 is the
// different animal — the signal left and the process survived — and stays a
// hard failure for the crash path to own.
func TestReattachBindsTheOldBuildWhenTheStopIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    int
		wantErr string
	}{
		{"identity unprovable", 75, ""},
		{"kill call failed", 77, ""},
		{"survived the signal", 78, "upgrade failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withDaemonVersion(t, "9.9.9")
			inst, p, h := newLiveHost(t, agentServerProvedDead)
			h.healthVersion = "1.0.0"
			h.killExitCode = tc.code
			stageableBinary(t, p, h)

			err := inst.ReattachSandbox()
			if tc.wantErr == "" {
				require.NoError(t, err)
				assert.False(t, h.ran("echo relaunched"), "the old server was never stopped — no relaunch")
				assert.NotNil(t, inst.remoteClient, "the still-alive old build binds")
				assert.Equal(t, "4242", p.remotePID)
				// Nothing was spawned or stopped, so the debt recorded
				// before the stop attempt is rolled back — a stale
				// adopt_pending would make the next reattach run
				// restart-adoption against the unchanged server and
				// interrupt a task run for a runtime never replaced.
				assert.False(t, p.adoptPending)
				assert.False(t, inst.backend.(*sandboxBackend).cleanup.AdoptPending,
					"the durable record carries the restoration too")
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			}
			require.NotEmpty(t, h.killScripts, "the stop was attempted")
		})
	}
}

// The first force-kill landing (the row's own server stopped) and only the
// host-recorded script then refusing is a PARTIAL stop: the old server is
// dead, so degrading to "bind the old build" would bind a corpse. The
// reattach must fail and let the next probe's crash path recover.
func TestReattachFailsWhenTheRecordedStopIsRefusedAfterTheMainKill(t *testing.T) {
	withDaemonVersion(t, "9.9.9")
	inst, p, h := newLiveHost(t, agentServerProvedDead)
	h.healthVersion = "1.0.0"
	h.recordedKillExitCode = 75 // the first kill lands; only the record refuses
	stageableBinary(t, p, h)

	err := inst.ReattachSandbox()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "upgrade failed")
	assert.False(t, h.ran("echo relaunched"), "no relaunch runs before the dead-server proof clears")
	assert.Nil(t, inst.remoteClient, "a dead old server must not be bound")
	require.Len(t, h.killScripts, 2, "both scripts ran: the main stop and the refused record check")
}

// A row that never recorded its launch cannot be safely replaced — it binds
// the build it runs, skewed or not.
func TestReattachBindsTheOldBuildWhenTheRowPredatesRestartableLaunches(t *testing.T) {
	withDaemonVersion(t, "9.9.9")
	inst, p, h := newLiveHost(t, agentServerProvedDead)
	h.healthVersion = "1.0.0"
	p.launchScript = ""
	stageableBinary(t, p, h)

	require.NoError(t, inst.ReattachSandbox())
	assert.Empty(t, h.killScripts)
	assert.False(t, h.staged)
	assert.NotNil(t, inst.remoteClient)
}

// A daemon with no recorded version names no build to converge to — nothing is
// stopped over a skew that cannot be computed.
func TestReattachNeverStopsTheServerWhenTheDaemonVersionIsUnknown(t *testing.T) {
	SetDaemonVersion("")
	inst, p, h := newLiveHost(t, agentServerProvedDead)
	h.healthVersion = "1.0.0"
	stageableBinary(t, p, h)

	require.NoError(t, inst.ReattachSandbox())
	assert.Empty(t, h.killScripts)
	assert.NotNil(t, inst.remoteClient)
}

// The upgrade's stop is SIGKILL only, sharing the reap's identity gates: a
// script that must not carry `kill "$pid"` (SIGTERM) anywhere.
func TestUpgradeKillScriptsAreSIGKILLOnly(t *testing.T) {
	for _, script := range []string{
		remotePIDIdentityForceKillScript("4242", "/s/af", "ref"),
		remoteRecordedPIDForceKillScript("/s/agent-server.pid", "4242", "/s/af", "ref"),
	} {
		assert.Contains(t, script, "kill -9")
		assert.NotContains(t, script, `kill "$pid"`, "the upgrade stop must be a crash, never a shutdown")
		assert.Contains(t, script, "matches_session", "the identity proof is shared with the reap")
		assert.Contains(t, script, "AF_TOKEN_REF", "the token-ref environ check is shared too")
	}
}

// eventIndex returns the position of the first matching event, or -1.
func eventIndex(events []string, want string) int {
	for i, e := range events {
		if e == want {
			return i
		}
	}
	return -1
}
