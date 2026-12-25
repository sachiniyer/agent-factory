package app

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/daemon"
)

// A daemon that does not affirm the capability for an explicit deliver mode
// must never receive it from the TUI: one would drop mail and keep typing
// every run into the session (Codex P1 on #8660); one would store prompt as
// no choice, which a later daemon mails (#8235). Mirrors the host-pick gate.
func TestGateTaskDeliverRefusesADaemonWithoutTheCapability(t *testing.T) {
	for _, tc := range []struct {
		mode string
		resp daemon.PingResponse
		want string
	}{
		// A daemon from before delivery modes affirms neither.
		{"mail", daemon.PingResponse{TaskHost: true, Version: "1.0.387"}, "keep typing its prompt"},
		// #8660's daemon affirms mail but erases an explicit prompt.
		{"prompt", daemon.PingResponse{TaskDeliverMail: true, Version: "1.0.388"}, "switch to af mail"},
	} {
		stubDaemonHealth(t, tc.resp, nil)
		sent := false
		err := gateTaskDeliver(nil, &tc.mode, func() error { sent = true; return nil })
		require.Error(t, err, tc.mode)
		assert.False(t, sent, "%s must not reach a daemon that would lose it", tc.mode)
		assert.Contains(t, err.Error(), "daemon (v"+tc.resp.Version+")")
		assert.Contains(t, err.Error(), tc.want)
		assert.Contains(t, err.Error(), "nothing was created or changed")
	}
}

func TestGateTaskDeliverFailsClosedWhenUnverifiable(t *testing.T) {
	for _, mode := range []string{"mail", "prompt"} {
		stubDaemonHealth(t, daemon.PingResponse{}, errors.New("connection refused"))
		sent := false
		require.Error(t, gateTaskDeliver(nil, &mode, func() error { sent = true; return nil }))
		assert.False(t, sent, mode)
	}
}

func TestGateTaskDeliverIsInertWithoutAChoice(t *testing.T) {
	calls := stubDaemonHealth(t, daemon.PingResponse{}, nil)
	sent := false
	require.NoError(t, gateTaskDeliver(nil, nil, func() error { sent = true; return nil }))
	assert.True(t, sent)
	assert.Zero(t, *calls, "a write that makes no choice costs no health round trip")

	stubDaemonHealth(t, daemon.PingResponse{TaskDeliverMail: true, TaskDeliverPrompt: true}, nil)
	for _, mode := range []string{"mail", "prompt"} {
		sent = false
		require.NoError(t, gateTaskDeliver(nil, &mode, func() error { sent = true; return nil }))
		assert.True(t, sent, "a capable daemon receives %s", mode)
	}
}
