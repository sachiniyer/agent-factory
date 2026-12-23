package daemon

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The setup-status route is served, and a server with no workspace reports no
// run (#5571 W2.6).
func TestHeadlessSetupStatusRoute(t *testing.T) {
	hs := &headlessServer{as: newFakeHeadlessAgentServer(), title: "probe", events: newEventsHub()}
	rec := headlessPost(t, hs, "/v1/agent/setup-status", ``)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var env struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
	assert.Equal(t, map[string]any{"running": false}, env.Data)
}

// The wire names the daemon decodes (session.agentSetupStatusResp).
func TestHeadlessSetupStatusWireNames(t *testing.T) {
	raw, err := json.Marshal(agentSetupStatusResponse{Running: true, Since: time.Unix(1, 0).UTC(), Output: []string{"a"}, Failed: []string{"b"}})
	require.NoError(t, err)
	assert.JSONEq(t, `{"running":true,"since":"1970-01-01T00:00:01Z","output":["a"],"failed":["b"]}`, string(raw))
}
