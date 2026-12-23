package session

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// #8669: a send whose connection was refused at the dial, or whose tunnel
// socket was missing, wrote no byte of the prompt. That one is not delivered,
// not unproven. A send that reached a connection stays unproven whatever
// happened after.

func sendTo(t *testing.T, ep AgentServerEndpoint) (PromptDeliveryStatus, error) {
	t.Helper()
	as, err := NewRemoteAgentServer(ep, "w")
	require.NoError(t, err)
	return SendPromptWithStatus(as, "hello")
}

func TestSendRefusedAtTheDialIsNotDelivered(t *testing.T) {
	refusedUnix := func(t *testing.T) AgentServerEndpoint {
		sock := testguard.SocketPath(t, "refused.sock")
		l, err := net.Listen("unix", sock)
		require.NoError(t, err)
		l.(*net.UnixListener).SetUnlinkOnClose(false)
		require.NoError(t, l.Close()) // the file stays; nothing accepts on it
		return AgentServerEndpoint{URL: "http://af-tunnel.invalid", Token: "t", SocketPath: sock}
	}
	refusedTCP := func(t *testing.T) AgentServerEndpoint {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := l.Addr().String()
		require.NoError(t, l.Close())
		return AgentServerEndpoint{URL: "http://" + addr, Token: "t"}
	}
	for name, ep := range map[string]func(*testing.T) AgentServerEndpoint{
		"missing tunnel socket": func(t *testing.T) AgentServerEndpoint {
			return AgentServerEndpoint{URL: "http://af-tunnel.invalid", Token: "t", SocketPath: testguard.SocketPath(t, "gone.sock")}
		},
		"refused tunnel socket": refusedUnix,
		"refused tcp endpoint":  refusedTCP,
	} {
		t.Run(name, func(t *testing.T) {
			status, err := sendTo(t, ep(t))
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrEndpointRefused)
			assert.Equal(t, PromptNotDelivered, status, "no byte of the prompt left this machine")
		})
	}
}

func TestSendThatReachedAConnectionStaysUnproven(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close() // the request arrived; the answer is lost
		}
	}))
	t.Cleanup(srv.Close)
	status, err := sendTo(t, AgentServerEndpoint{URL: srv.URL, Token: "t"})
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrEndpointRefused)
	assert.Equal(t, PromptCouldNotConfirm, status, "a cut after the connection may have delivered the prompt")
}
