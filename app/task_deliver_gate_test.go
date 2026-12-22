package app

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/daemon"
)

// A daemon that does not affirm task_deliver_mail must never receive a mail
// task from the TUI: it would drop the mode and keep typing every run into
// the session (Codex P1 on #8660). Mirrors the host-pick gate.
func TestGateTaskDeliverMailRefusesADaemonWithoutTheCapability(t *testing.T) {
	stubDaemonHealth(t, daemon.PingResponse{TaskHost: true, Version: "1.0.400"}, nil)
	sent := false
	err := gateTaskDeliverMail(nil, true, func() error { sent = true; return nil })
	require.Error(t, err)
	assert.False(t, sent, "the mail mode must not reach a daemon that drops it")
	assert.Contains(t, err.Error(), "daemon (v1.0.400)")
	assert.Contains(t, err.Error(), "nothing was created or changed")
}

func TestGateTaskDeliverMailFailsClosedWhenUnverifiable(t *testing.T) {
	stubDaemonHealth(t, daemon.PingResponse{}, errors.New("connection refused"))
	sent := false
	require.Error(t, gateTaskDeliverMail(nil, true, func() error { sent = true; return nil }))
	assert.False(t, sent)
}

func TestGateTaskDeliverMailIsInertWithoutMail(t *testing.T) {
	calls := stubDaemonHealth(t, daemon.PingResponse{}, nil)
	sent := false
	require.NoError(t, gateTaskDeliverMail(nil, false, func() error { sent = true; return nil }))
	assert.True(t, sent)
	assert.Zero(t, *calls, "a prompt-mode write costs no health round trip")

	stubDaemonHealth(t, daemon.PingResponse{TaskDeliverMail: true}, nil)
	sent = false
	require.NoError(t, gateTaskDeliverMail(nil, true, func() error { sent = true; return nil }))
	assert.True(t, sent, "a capable daemon receives the mail mode")
}
