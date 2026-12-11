package apiclient

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/daemon"
)

// `kill --forget-record` (#8265) rides its own route because the route's
// existence IS the capability check (#8286 Codex): a daemon that predates it
// must get NOTHING — an ignored flag on KillSession would have run the real
// kill, the exact opposite of "nothing on disk".

// A daemon that predates the verb answers its catch-all 404; the client must
// refuse with the upgrade remedy and must NEVER have hit the destructive
// KillSession route on the way.
func TestKillSessionForget_PreFlagDaemonRefusesWithoutSending(t *testing.T) {
	var killHits atomic.Int32
	c := statusServer(t, func(r *http.Request) (int, []byte) {
		if r.URL.Path == "/v1/KillSession" {
			killHits.Add(1)
		}
		// The pre-flag daemon's catch-all: a marked 404 envelope, the shape
		// daemon/httpserver.go writes for a route it does not serve.
		env := apiproto.Failure(`unknown route "` + r.URL.Path + `"`)
		env.Error.DaemonRejected = true
		return http.StatusNotFound, mustEnvelope(t, env)
	})

	info, err := c.KillSessionForget(context.Background(), daemon.ForgetSessionRecordRequest{Title: "stuck"})
	if err == nil {
		t.Fatal("a pre-flag daemon must refuse --forget-record, not silently succeed")
	}
	if info != nil {
		t.Errorf("a refused forget returns no report, got %+v", info)
	}
	if !strings.Contains(err.Error(), "upgrade the daemon") {
		t.Errorf("the refusal must name the upgrade remedy, got: %v", err)
	}
	if got := killHits.Load(); got != 0 {
		t.Errorf("the destructive KillSession route was hit %d time(s) — a pre-flag daemon must never see it", got)
	}
}

// A serving daemon answers with the left-in-place report — and the request
// itself names no field a stale daemon could misread as "kill".
func TestKillSessionForget_ServingDaemonReturnsReport(t *testing.T) {
	var got daemon.ForgetSessionRecordRequest
	c := routeServer(t, "ForgetSessionRecord", func(b []byte) apiproto.Envelope {
		_ = json.Unmarshal(b, &got)
		return apiproto.Success(daemon.ForgetSessionRecordResponse{
			OK: true,
			ForgetRecord: &daemon.ForgetRecordInfo{
				WorkspacePath: "/archived/stuck",
				Occupant:      "refs/heads/other",
				Note:          "left in place — inspect and remove by hand",
			},
		})
	})

	info, err := c.KillSessionForget(context.Background(), daemon.ForgetSessionRecordRequest{ID: "stable-1", Title: "stuck", RepoID: "r1"})
	if err != nil {
		t.Fatalf("KillSessionForget: %v", err)
	}
	if got.ID != "stable-1" || got.Title != "stuck" || got.RepoID != "r1" {
		t.Errorf("the daemon saw %+v, want the id/title/repo the caller named", got)
	}
	if info == nil || info.WorkspacePath != "/archived/stuck" || info.Occupant != "refs/heads/other" {
		t.Fatalf("the left-in-place report must round-trip, got %+v", info)
	}
}
