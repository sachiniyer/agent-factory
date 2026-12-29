package daemon

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// framingAgentServer is the fake workspace runtime with a composer frame.
type framingAgentServer struct {
	*fakeHeadlessAgentServer
	asked string
}

func (f *framingAgentServer) ComposerFrameByID(tabID string) (tmux.ComposerFrame, error) {
	f.asked = tabID
	return tmux.ComposerFrame{Grid: "❯ \n", CursorCol: 2, CursorRow: 0}, nil
}

// #8235: the agent-server advertises composer-frame and answers it with the
// workspace runtime's own frame, by tab id; a runtime without one refuses.
func TestHeadlessComposerFrame(t *testing.T) {
	require.True(t, slices.Contains(agentServerWireFeatures, session.ComposerFrameFeature))

	fake := &framingAgentServer{fakeHeadlessAgentServer: newFakeHeadlessAgentServer()}
	hs := &headlessServer{as: fake, title: "probe", events: newEventsHub()}
	var resp agentComposerFrameResponse
	require.NoError(t, hs.ComposerFrame(agentComposerFrameRequest{TabID: "agent-tab"}, &resp))
	assert.Equal(t, agentComposerFrameResponse{Grid: "❯ \n", CursorCol: 2, CursorRow: 0}, resp)
	assert.Equal(t, "agent-tab", fake.asked)
	assert.Error(t, hs.ComposerFrame(agentComposerFrameRequest{}, &resp), "tab_id is required")

	bare := &headlessServer{as: newFakeHeadlessAgentServer(), title: "probe", events: newEventsHub()}
	assert.Error(t, bare.ComposerFrame(agentComposerFrameRequest{TabID: "agent-tab"}, &resp))
}
