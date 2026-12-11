package session

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/credbroker"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
)

// The credential broker's account set (#8340) is every rotating account carried
// by a live off-box synced scope: ssh on a listed host and opted-in hook
// sandboxes alike, paused or not. Anything else — no scope, a reaped
// provisioner, a non-rotating agent, a provisioner busy under reapMu — is not
// reported, and a busy one is asked again on the next tick.
func TestBrokeredAccount_ReportsRotatingAccountsOfOffBoxScopes(t *testing.T) {
	scoped := func(acct sessionenv.Account) *sandboxProvisioner {
		p := &sandboxProvisioner{}
		p.account = &sandboxWorkspace{shell: p, spec: ProvisionSpec{Account: acct}}
		return p
	}
	claude := sessionenv.Account{Agent: "claude", Name: "work", Dir: "/af/accounts/claude/work"}

	ssh := &Instance{Title: "ssh"}
	ssh.SetBackend(&sshBackend{provisioner: scoped(claude)})
	got, ok := ssh.BrokeredAccount()
	require.True(t, ok)
	require.Equal(t, credbroker.Account{Agent: "claude", Name: "work", Dir: "/af/accounts/claude/work"}, got)

	codex := sessionenv.Account{Agent: "codex", Name: "ci", Dir: "/af/accounts/codex/ci"}
	hookP := scoped(codex)
	hookP.paused = true
	hook := &Instance{Title: "hook"}
	hook.SetBackend(&HookBackend{sandbox: hookP})
	got, ok = hook.BrokeredAccount()
	require.True(t, ok, "a paused scope still holds a copy of the login")
	require.Equal(t, "codex", got.Agent)

	for name, p := range map[string]*sandboxProvisioner{
		"no account":   {},
		"devin":        scoped(sessionenv.Account{Agent: "devin", Name: "d", Dir: "/af/accounts/devin/d"}),
		"gemini":       scoped(sessionenv.Account{Agent: "gemini", Name: "g", Dir: "/af/accounts/gemini/g"}),
		"no directory": scoped(sessionenv.Account{Agent: "claude", Name: "x"}),
	} {
		inst := &Instance{Title: name}
		inst.SetBackend(&sshBackend{provisioner: p})
		_, ok := inst.BrokeredAccount()
		require.False(t, ok, name)
	}

	reapedP := scoped(claude)
	reapedP.reaped = true
	reaped := &Instance{Title: "reaped"}
	reaped.SetBackend(&sshBackend{provisioner: reapedP})
	_, ok = reaped.BrokeredAccount()
	require.False(t, ok, "a reaped provisioner's scope is gone")

	busyP := scoped(claude)
	busy := &Instance{Title: "busy"}
	busy.SetBackend(&sshBackend{provisioner: busyP})
	busyP.reapMu.Lock()
	_, ok = busy.BrokeredAccount()
	busyP.reapMu.Unlock()
	require.False(t, ok, "the read never waits behind a reconcile, swap or teardown")
	_, ok = busy.BrokeredAccount()
	require.True(t, ok)

	local := &Instance{Title: "local"}
	_, ok = local.BrokeredAccount()
	require.False(t, ok, "a local session has no off-box scope")
}
