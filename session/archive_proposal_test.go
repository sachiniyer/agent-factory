package session

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #8654: before an archive that removes the sandbox, the daemon asks the
// agent-server for the working copy's uncheckpointed files and refuses while
// there are any. An agent-server that predates the route is not refused.
func TestRefuseDroppingProposalEdits(t *testing.T) {
	inst, _, _ := preservedSessionWithAccount(t, nil)
	var files atomic.Pointer[[]string]
	mux := http.NewServeMux()
	mux.HandleFunc(AgentProposalUncheckpointedPath, func(w http.ResponseWriter, r *http.Request) {
		f := files.Load()
		if f == nil {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": ProposalUncheckpointedResp{Path: "/sd/proposal/p", Files: *f}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	rc, err := newRemoteAgentClient(AgentServerEndpoint{URL: srv.URL, Token: "t"}, inst.Title)
	require.NoError(t, err)
	inst.remoteClient, inst.agentSrv = rc, nil

	assert.NoError(t, inst.RefuseDroppingProposalEdits(true), "an older agent-server: archive goes on as before")

	files.Store(&[]string{})
	assert.NoError(t, inst.RefuseDroppingProposalEdits(true), "nothing uncheckpointed")

	files.Store(&[]string{"notes.md", "plan.md"})
	err = inst.RefuseDroppingProposalEdits(true)
	require.Error(t, err)
	for _, want := range []string{"notes.md, plan.md in /sd/proposal/p", "af proposal checkpoint", "without --push", "--force"} {
		assert.Contains(t, err.Error(), want)
	}
	err = inst.RefuseDroppingProposalEdits(false)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "--push", "an archive that always pushes has no keep-the-directory way out to name")
}
