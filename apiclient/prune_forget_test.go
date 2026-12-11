package apiclient

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/daemon"
)

// Tests for #8286's mixed-version rule on the HTTP transport — the same
// fail-closed gate the gob client applies
// (daemon/control_client_prune_forget_test.go covers that twin). A prune
// carrying forget_record goes to /v1/PruneSessionsForgetRecord so the ROUTE
// is the capability check: a daemon that predates it answers its marked
// catch-all 404, which is definitive proof it would have decoded the request
// without forget_only — an apply bound only by forget_only would arrive with
// only EMPTY and read as an UNRESTRICTED plan-and-apply. The client surfaces
// the upgrade remedy instead of believing the forgets ran. An intermediary's
// unmarked 404 is NOT proof and stays UnconfirmedHTTPResponseError.

// pruneForgetServer mounts a handler on each of the two prune routes and
// records which one (if either) was reached.
func pruneForgetServer(t *testing.T, forget, plain http.HandlerFunc) (*httptest.Server, *string) {
	t.Helper()
	var reached string
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/PruneSessions", func(w http.ResponseWriter, r *http.Request) {
		reached = "PruneSessions"
		plain(w, r)
	})
	mux.HandleFunc("/v1/PruneSessionsForgetRecord", func(w http.ResponseWriter, r *http.Request) {
		reached = "PruneSessionsForgetRecord"
		forget(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &reached
}

func writePruneOK(t *testing.T, w http.ResponseWriter, r *http.Request, got *daemon.PruneSessionsRequest) {
	t.Helper()
	require.NoError(t, json.NewDecoder(r.Body).Decode(got))
	w.Header().Set("Content-Type", "application/json")
	_ = apiproto.WriteEnvelope(w, apiproto.Success(daemon.PruneSessionsResponse{
		OK:         true,
		Candidates: []daemon.PruneCandidate{},
	}))
}

func TestPruneSessionsForgetRecordRoutesToTheForgetRoute(t *testing.T) {
	var got daemon.PruneSessionsRequest
	srv, reached := pruneForgetServer(t, func(w http.ResponseWriter, r *http.Request) {
		writePruneOK(t, w, r, &got)
	}, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("the plain route must not see a forget-carrying request")
	})
	c, err := NewRemote(srv.URL, "tok")
	require.NoError(t, err)

	_, err = c.PruneSessions(daemon.PruneSessionsRequest{
		RepoID: "r1", OlderThan: "720h", Apply: true, ForgetRecord: true,
		ForgetOnly: []string{"stale-1"},
	})
	require.NoError(t, err)
	assert.Equal(t, "PruneSessionsForgetRecord", *reached)
	assert.Equal(t, []string{"stale-1"}, got.ForgetOnly,
		"the confirmed record-removal ids ride the wire as forget_only")
}

func TestPruneSessionsForgetRecordRefusesOnMarkedRouteNotServed(t *testing.T) {
	// A pre-flag daemon's catch-all answers 404 with the daemon_rejected
	// marker — definitive proof the route, and so the capability, is absent.
	srv, reached := pruneForgetServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = apiproto.WriteEnvelope(w, apiproto.Envelope{Error: &apiproto.EnvelopeError{
			Message:        `unknown route "/v1/PruneSessionsForgetRecord"`,
			DaemonRejected: true,
		}})
	}, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("the plain route must never see a forget-carrying request")
	})
	c, err := NewRemote(srv.URL, "tok")
	require.NoError(t, err)

	_, err = c.PruneSessions(daemon.PruneSessionsRequest{
		RepoID: "r1", OlderThan: "720h", Apply: true, ForgetRecord: true,
		ForgetOnly: []string{"stale-1"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "upgrade the daemon",
		"a marked route-absent answer must refuse with the upgrade remedy, got %v", err)
	assert.Equal(t, "PruneSessionsForgetRecord", *reached)
}

func TestPruneSessionsForgetRecordUnmarked404StaysUnconfirmed(t *testing.T) {
	// A proxy's plain 404 cannot prove the route is absent — the intermediary
	// may have answered without forwarding — so it must NOT collapse into the
	// upgrade refusal; outcome unknown is the honest report.
	srv, _ := pruneForgetServer(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "<html>nginx 404</html>", http.StatusNotFound)
	}, nil)
	c, err := NewRemote(srv.URL, "tok")
	require.NoError(t, err)

	_, err = c.PruneSessions(daemon.PruneSessionsRequest{
		RepoID: "r1", OlderThan: "720h", Apply: true, ForgetRecord: true,
	})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "upgrade the daemon",
		"an unmarked intermediary 404 is not proof of route absence, got %v", err)
	var unconfirmed *UnconfirmedHTTPResponseError
	assert.True(t, errors.As(err, &unconfirmed), "outcome unknown, got %v", err)
}

func TestPruneSessionsUnflaggedUsesThePlainRoute(t *testing.T) {
	var got daemon.PruneSessionsRequest
	srv, reached := pruneForgetServer(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("the forget route must not see a flag-free request")
	}, func(w http.ResponseWriter, r *http.Request) {
		writePruneOK(t, w, r, &got)
	})
	c, err := NewRemote(srv.URL, "tok")
	require.NoError(t, err)

	_, err = c.PruneSessions(daemon.PruneSessionsRequest{RepoID: "r1", OlderThan: "720h"})
	require.NoError(t, err)
	assert.Equal(t, "PruneSessions", *reached,
		"a flag-free prune keeps every daemon vintage")
}
