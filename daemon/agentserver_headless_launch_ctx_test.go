package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// ctxLaunchFake is a headless agent-server whose launch can see its caller:
// it records the context the route handed it.
type ctxLaunchFake struct {
	*fakeHeadlessAgentServer
	got context.Context
}

func (f *ctxLaunchFake) LaunchContext(ctx context.Context, _ bool) error {
	f.got = ctx
	return ctx.Err()
}

var _ session.AgentContextLauncher = (*ctxLaunchFake)(nil)

// #8853: the launch route hands the launch the request's own context, so a
// launch whose caller has gone (the daemon's call timed out, or its connection
// dropped) can start nothing once it gets agentOpMu. Pure route wiring: no
// daemon and no tmux.
func TestHeadlessLaunchRoutePassesTheRequestContext(t *testing.T) {
	fake := &ctxLaunchFake{fakeHeadlessAgentServer: newFakeHeadlessAgentServer()}
	hs := &headlessServer{as: fake, title: "probe", events: newEventsHub()}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the caller is already gone
	req := httptest.NewRequest(http.MethodPost, "/v1/agent/launch", strings.NewReader(`{}`)).WithContext(ctx)
	rec := httptest.NewRecorder()
	hs.newMux().ServeHTTP(rec, req)

	require.NotNil(t, fake.got, "the route must launch through LaunchContext")
	require.ErrorIs(t, fake.got.Err(), context.Canceled, "the launch must see the request's own context")
	require.NotEqual(t, http.StatusOK, rec.Code, "an abandoned launch must not report success")
	require.False(t, fake.launched, "the context-blind Launch must not run")
}
