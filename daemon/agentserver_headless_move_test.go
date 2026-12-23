package daemon

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// #8656 PR 4: the move snapshot's routes sit behind the agent-server's bearer
// check like every other route — a snapshot carries the workspace's uncommitted
// work — and /v1/health advertises them, which is how a driving daemon tells an
// older agent-server from one that failed.
func TestHeadlessMoveSnapshotRoutesRequireTheToken(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	hs := &headlessServer{as: newFakeHeadlessAgentServer(), title: "probe", events: newEventsHub()}
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	closeTCP, info, err := startTCPListener(hs.newMux(), cfg.ListenAddr, cfg, tokenGatePolicy{}, withoutWebShell, nil, nil)
	require.NoError(t, err)
	defer func() { _ = closeTCP.close() }()
	client := &http.Client{Timeout: 5 * time.Second}
	base := "http://" + info.Addr

	for _, r := range []struct{ method, path string }{
		{http.MethodPost, "/v1/agent/move-snapshot"},
		{http.MethodGet, "/v1/agent/move-bundle?id=x"},
		{http.MethodPost, "/v1/agent/workspace-facts"},
	} {
		req, err := http.NewRequest(r.method, base+r.path, strings.NewReader(`{"include_ignored":true}`))
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "%s %s must refuse without the token", r.method, r.path)
	}
	require.Contains(t, agentServerWireFeatures, session.MoveSnapshotFeature)
}
