package app

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// Enter on a managed-but-inert row refuses in the words its selected row
// already showed (#8449 TP-10), as a designed fence rather than a liveness
// discovery: the projection, not a probe, said the row cannot be opened.
func TestInteractiveGuard_InertRowsRefuseWithTheRowsReason(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*session.InstanceData)
		want   string
	}{
		{"startup unknown", func(d *session.InstanceData) { d.StartupStateUnknown = true },
			"session 'inert' cannot be opened · startup could not be confirmed"},
		{"account swap", func(d *session.InstanceData) {
			d.PendingAccountSwap = &session.AccountSwapData{From: "work", To: "home"}
		}, "session 'inert' cannot be opened · account swap in progress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := session.InstanceData{
				ID: "inert-id", Title: "inert", Branch: "af-inert",
				Status: session.Running, Liveness: session.LiveRunning,
				Program: "claude", BackendType: "ssh",
			}
			tc.mutate(&data)
			inst, err := session.FromInstanceData(data)
			require.NoError(t, err)
			guardErr := interactiveGuard(inst)
			require.Error(t, guardErr)
			assert.Equal(t, tc.want, guardErr.Error())
			assert.False(t, errors.Is(guardErr, errSessionLivenessUnexpected))
		})
	}
}
