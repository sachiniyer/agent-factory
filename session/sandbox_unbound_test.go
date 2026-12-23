package session

import (
	"errors"
	"testing"

	"github.com/sachiniyer/agent-factory/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #5571 W1.6: a missing client is never evidence that a sandbox is gone. A row
// an older or a restarted daemon reloads with a recorded runtime identity, but
// could not reattach (its host was down), must not answer "not provisioned":
// the daemon reads that sentinel as absence and replaces the sandbox, reaping
// a workspace that may hold unpushed work once the host is back.

func reloadedSandboxRow(t *testing.T, backendType string, cleanup *RuntimeCleanupData) *Instance {
	t.Helper()
	inst, err := FromInstanceData(InstanceData{
		ID: "id-unbound", Title: "unbound", Path: t.TempDir(), Program: "claude",
		Branch: "af/unbound", Status: Running, Liveness: LiveRunning, BackendType: backendType,
		RuntimeCleanup: cleanup,
	})
	require.NoError(t, err)
	require.Equal(t, LiveLost, inst.GetLiveness(), "the loader marks an unbound sandbox row Lost")
	return inst
}

func TestReloadedSandboxRowWithIdentityIsUnboundNotAbsent(t *testing.T) {
	rows := map[string]*RuntimeCleanupData{
		"sandbox": {Sandbox: &SandboxRuntimeCleanupData{
			SSHCommand: "ssh fake-target", SessionDir: "/remote/af-sessions/x", RemotePID: "4242",
			RemoteAddr: "127.0.0.1:1", AgentServerVersion: "1.0.0", TokenRef: "ref",
		}},
		"ssh": {SSH: &SSHRuntimeCleanupData{
			Config: config.SSHConfig{Host: "host.example.test"}, SessionDir: "/remote/af-sessions/x", RemotePID: "4242",
			RemoteAddr: "127.0.0.1:1", AgentServerVersion: "1.0.0", TokenRef: "ref",
		}},
	}
	for backendType, cleanup := range rows {
		t.Run(backendType, func(t *testing.T) {
			inst := reloadedSandboxRow(t, backendType, cleanup)
			require.True(t, inst.SandboxRuntimeUnbound())
			_, err := inst.AgentServer().Alive()
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrRemoteSandboxUnbound), "got %v", err)
			assert.False(t, errors.Is(err, ErrRemoteSandboxNotProvisioned),
				"a recorded runtime the daemon has not reattached is not absence evidence")
		})
	}
}

func TestReloadedSandboxRowWithoutIdentityKeepsTheAbsenceSentinel(t *testing.T) {
	// Written before the runtime identity existed (#5571 W1.1): no address or
	// token ref, so nothing could ever reattach it, and restore keeps today's path.
	inst := reloadedSandboxRow(t, "sandbox", &RuntimeCleanupData{Sandbox: &SandboxRuntimeCleanupData{
		SSHCommand: "ssh fake-target", SessionDir: "/remote/af-sessions/x", RemotePID: "4242",
	}})
	assert.False(t, inst.SandboxRuntimeUnbound())
	_, err := inst.AgentServer().Alive()
	assert.True(t, errors.Is(err, ErrRemoteSandboxNotProvisioned), "got %v", err)
}

func TestRowOwingAPreservedWorkspaceIsNotUnbound(t *testing.T) {
	// A failed adoption (rollbackAdoption) leaves a started, clientless row that
	// still owes its preserved workspace. Its restore retries the adoption through
	// the absence sentinel, which keeps that workspace; unbound would refuse it.
	inst := reloadedSandboxRow(t, "sandbox", &RuntimeCleanupData{Sandbox: &SandboxRuntimeCleanupData{
		SSHCommand: "ssh fake-target", SessionDir: "/remote/af-sessions/x", RemotePID: "4242",
		RemoteAddr: "127.0.0.1:1", AgentServerVersion: "1.0.0", TokenRef: "ref",
	}})
	inst.mu.Lock()
	inst.started = true
	inst.archivedWorkspace = &ArchivedWorkspaceData{Host: "fake-target", Dir: "/remote/af-sessions/x"}
	inst.mu.Unlock()
	assert.False(t, inst.SandboxRuntimeUnbound())
	_, err := inst.AgentServer().Alive()
	assert.True(t, errors.Is(err, ErrRemoteSandboxNotProvisioned), "got %v", err)
}

func TestReloadedHookRowIsNeverSandboxUnbound(t *testing.T) {
	// A provision_cmd hook row persists the same reattach identity, but hook rows
	// recover through their own wake and restart paths (oweHostReconnect, #8672's
	// in-place restore). Neither W1.6 path may claim one.
	inst, err := FromInstanceData(InstanceData{
		ID: "id-hook", Title: "hook", Path: t.TempDir(), Program: "claude",
		Branch: "af/hook", Status: Running, Liveness: LiveRunning, BackendType: "remote",
		RuntimeCleanup: &RuntimeCleanupData{Hook: &HookRuntimeCleanupData{
			DeleteCmd: "/bin/false", Slug: "hook", Host: "hook.example.test", Port: 22, User: "af",
			SessionDir: "/remote/af-sessions/hook", RemotePID: "4242",
			RemoteAddr: "127.0.0.1:1", AgentServerVersion: "1.0.0", TokenRef: "ref",
		}},
	})
	require.NoError(t, err)
	assert.False(t, inst.SandboxRuntimeUnbound())
	_, err = inst.AgentServer().Alive()
	assert.False(t, errors.Is(err, ErrRemoteSandboxUnbound), "got %v", err)
}
