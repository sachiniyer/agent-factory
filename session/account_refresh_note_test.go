package session

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The broker's verdict is projection-only (#8340): it rides every client
// projection, an already-open client mirrors it in place, and storage never
// holds it — a verdict persisted and read back after a restart would claim a
// failure the account may long have recovered from.
func TestAccountRefresh_ProjectedButNeverStored(t *testing.T) {
	const verdict = "refresh failed: the token endpoint did not answer"
	inst := &Instance{Title: "s"}
	assert.Equal(t, "", inst.AccountRefresh())
	assert.True(t, inst.ReconcileAccountRefresh(verdict))
	assert.False(t, inst.ReconcileAccountRefresh(verdict), "no change reported for the same verdict")

	data := inst.ToInstanceData()
	assert.Equal(t, verdict, data.AccountRefresh)
	assert.Equal(t, verdict, data.ForClients().AccountRefresh)
	assert.Empty(t, data.ForStorage().AccountRefresh)
	stored, err := json.Marshal(data.ForStorage())
	require.NoError(t, err)
	assert.NotContains(t, string(stored), "account_refresh")

	client, err := json.Marshal(data.ForClients())
	require.NoError(t, err)
	assert.Contains(t, string(client), `"account_refresh":"refresh failed: the token endpoint did not answer"`)

	assert.True(t, inst.ReconcileAccountRefresh(""))
	client, err = json.Marshal(inst.ToInstanceData().ForClients())
	require.NoError(t, err)
	assert.NotContains(t, string(client), "account_refresh", "omitted when there is nothing to say")
}
