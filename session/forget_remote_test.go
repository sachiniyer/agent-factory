package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// `kill --forget-record` on an off-box row (#8339).

func TestForgetKillVerdict_OffBoxTombstoneIsTheOperatorsCall(t *testing.T) {
	hook := &Instance{Title: "gone", backend: &HookBackend{}, liveness: LiveReady}
	verdict, _, _ := hook.ForgetKillVerdict()
	assert.Equal(t, ForgetKillKillable, verdict, "a live row is still refused: the flag is never a lazy kill")

	hook.userKilled = true
	verdict, detail, _ := hook.ForgetKillVerdict()
	assert.Equal(t, ForgetKillEligible, verdict)
	assert.Equal(t, ForgetOffBoxDetail, detail)

	for backendType, want := range map[string]ForgetKillVerdict{
		"remote":  ForgetKillEligible,
		"ssh":     ForgetKillEligible,
		"sandbox": ForgetKillEligible,
		// Docker's engine is on this host, and a local row without a worktree
		// handle is the case the flag was built to refuse.
		"docker": ForgetKillUnproven,
		"local":  ForgetKillUnproven,
		"":       ForgetKillUnproven,
	} {
		got, _, _ := forgetOffBoxTombstoned(&InstanceData{BackendType: backendType})
		assert.Equal(t, want, got, "backend %q", backendType)
	}
}

func hookForgetRow(slug string) InstanceData {
	return InstanceData{
		Title: slug, BackendType: "remote", Path: "/daemon/local/checkout",
		RuntimeCleanup: &RuntimeCleanupData{Hook: &HookRuntimeCleanupData{
			Slug: slug, HasKnownHostsDir: true,
			Host: "10.0.0.7", Port: 2222, User: "dev", SessionDir: "/home/dev/.af/s1",
		}},
	}
}

func TestForgottenRemoteStateNamesWhatAfCannotCheck(t *testing.T) {
	state, ok := ForgottenRemoteState(hookForgetRow("gone"))
	require.True(t, ok)
	assert.Equal(t, ForgottenRemote{Host: "dev@10.0.0.7:2222", SessionDir: "/home/dev/.af/s1", SandboxLabel: "gone"}, state)

	p := ForgetRecordWorkspace(hookForgetRow("gone"))
	assert.Equal(t, "10.0.0.7", p.Host)
	assert.Equal(t, "/home/dev/.af/s1/workspace", p.Location)

	launch, ok := ForgottenRemoteState(InstanceData{BackendType: "remote", RuntimeCleanup: &RuntimeCleanupData{
		Hook: &HookRuntimeCleanupData{Slug: "web", Endpoint: &HookEndpointData{URL: "https://box.example:8443/x?key=s3cret", Token: "t0ken"}}}})
	require.True(t, ok)
	assert.Equal(t, "box.example:8443", launch.Host)
	assert.NotContains(t, launch.String(), "s3cret")
	assert.NotContains(t, launch.String(), "t0ken")

	for _, local := range []string{"local", "docker", ""} {
		_, ok := ForgottenRemoteState(InstanceData{BackendType: local})
		assert.False(t, ok, "backend %q runs here", local)
	}
}

func writePin(t *testing.T, slug string) string {
	t.Helper()
	dir, err := hookProvisionSessionDir(slug)
	require.NoError(t, err)
	_, err = hookProvisionKnownHosts(dir, "10.0.0.7", 2222, "ssh-ed25519 AAAAfixture")
	require.NoError(t, err)
	return dir
}

func TestForgottenHostPinRemovesOnlyTheProvenPin(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())

	t.Run("owned", func(t *testing.T) {
		dir := writePin(t, "owned")
		pin, err := ForgottenHostPinFor(hookForgetRow("owned"))
		require.NoError(t, err)
		require.NotNil(t, pin)
		require.NoError(t, pin.Remove())
		assert.NoDirExists(t, dir)
		assert.DirExists(t, filepath.Dir(dir))
	})
	t.Run("the record claims none", func(t *testing.T) {
		writePin(t, "unclaimed")
		row := hookForgetRow("unclaimed")
		row.RuntimeCleanup.Hook.HasKnownHostsDir = false
		pin, err := ForgottenHostPinFor(row)
		require.NoError(t, err)
		assert.Nil(t, pin)
	})
	t.Run("already gone", func(t *testing.T) {
		pin, err := ForgottenHostPinFor(hookForgetRow("absent"))
		require.NoError(t, err)
		assert.Nil(t, pin)
	})
	t.Run("rewritten by another session", func(t *testing.T) {
		dir := writePin(t, "reused")
		pin, err := ForgottenHostPinFor(hookForgetRow("reused"))
		require.NoError(t, err)
		later := time.Now().Add(time.Hour)
		require.NoError(t, os.Chtimes(filepath.Join(dir, HookHostsPinFileName), later, later))
		require.Error(t, pin.Remove())
		assert.FileExists(t, filepath.Join(dir, HookHostsPinFileName))
	})
	t.Run("not a pin", func(t *testing.T) {
		dir := writePin(t, "extra")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("mine"), 0o600))
		_, err := ForgottenHostPinFor(hookForgetRow("extra"))
		require.Error(t, err)
	})
	t.Run("slug that escapes the store", func(t *testing.T) {
		_, err := ForgottenHostPinFor(hookForgetRow("../accounts"))
		require.Error(t, err)
	})
}

func TestReleaseForgottenRuntimeRunsNothingRemote(t *testing.T) {
	fx := newPauseFixture(t, "exit 0", "exit 0")
	wire, srv := pauseWireServer(t)
	_ = wire
	inst := fx.launchStyleInstance(t, srv)
	inst.userKilled = true
	inst.runtimeTeardown = func() error { t.Error("forget must not tear anything down remotely"); return nil }
	sp := &sandboxProvisioner{sessionDir: "/remote/s"}
	inst.backend.(*HookBackend).sandbox = sp

	inst.ReleaseForgottenRuntime()
	inst.ReleaseForgottenRuntime() // a second holder of the instance is harmless

	assert.True(t, sp.stopped, "the supervisor must not keep dialing a host nothing tracks")
	assert.Nil(t, inst.runtimeTeardown)
	assert.False(t, fx.ran(t, "delete-ran.log"))
	assert.False(t, fx.ran(t, "resume-ran.log"))
}

func TestHookHostSlugsCoverARenamedRow(t *testing.T) {
	row := hookForgetRow("old-name")
	row.Title = "New Name"
	assert.ElementsMatch(t, []string{"new-name", "old-name"}, HookHostSlugs(row))
}
