package apiclient

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// routeServer stands up a real Unix-socket HTTP server that answers a single
// POST /v1/<method> route through the shared apiproto.WriteEnvelope — the exact
// primitive daemon/httpserver.go uses — and returns a Client dialing it. Using
// the real envelope writer makes each round-trip a genuine parity proof rather
// than a mock agreeing with itself, exactly like snapshotServer does for reads.
func routeServer(t *testing.T, method string, handle func(body []byte) apiproto.Envelope) *Client {
	return routeServerWithAccountHandoff(t, method, true, handle)
}

func routeServerWithAccountHandoff(t *testing.T, method string, supported bool, handle func(body []byte) apiproto.Envelope) *Client {
	t.Helper()
	sockPath := testguard.SocketPath(t, "daemon-http.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = apiproto.WriteEnvelope(w, apiproto.Success(map[string]any{
			"ok":              true,
			"account_handoff": supported,
		}))
	})
	mux.HandleFunc("/v1/"+method, func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(body)
		w.Header().Set("Content-Type", "application/json")
		_ = apiproto.WriteEnvelope(w, handle(body))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		env := apiproto.Failure(`unknown route "` + r.URL.Path + `"`)
		env.Error.DaemonRejected = true
		w.WriteHeader(http.StatusNotFound)
		_ = apiproto.WriteEnvelope(w, env)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return NewWithSocket(sockPath)
}

// TestControlRoundTrips drives each control method the TUI now routes over HTTP
// through the real transport + envelope, asserting the request field the daemon
// saw and the value the client decoded back. It is the write-side twin of the
// PR2 read-side parity proof: the same structs go in and come out.
func TestControlRoundTrips(t *testing.T) {
	t.Run("CreateSession", func(t *testing.T) {
		var got daemon.CreateSessionRequest
		c := routeServer(t, "CreateSession", func(b []byte) apiproto.Envelope {
			_ = json.Unmarshal(b, &got)
			return apiproto.Success(daemon.CreateSessionResponse{
				Instance: session.InstanceData{Title: got.Title, Program: got.Program},
			})
		})
		inst, err := c.CreateSession(daemon.CreateSessionRequest{Title: "alpha", Program: "claude"})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		if got.Title != "alpha" || got.Program != "claude" {
			t.Fatalf("daemon saw %+v, want title=alpha program=claude", got)
		}
		if inst == nil || inst.Title != "alpha" {
			t.Fatalf("decoded instance = %+v, want Title=alpha", inst)
		}
	})

	t.Run("ArchiveSession returns path", func(t *testing.T) {
		c := routeServer(t, "ArchiveSession", func([]byte) apiproto.Envelope {
			return apiproto.Success(daemon.ArchiveSessionResponse{ArchivedPath: "/arch/alpha"})
		})
		path, _, _, err := c.ArchiveSession(daemon.ArchiveSessionRequest{Title: "alpha"})
		if err != nil || path != "/arch/alpha" {
			t.Fatalf("ArchiveSession = %q, %v; want /arch/alpha", path, err)
		}
	})

	t.Run("ArchiveSession returns workspace", func(t *testing.T) {
		want := &session.ArchivedWorkspaceData{Host: "box1", Dir: "/home/agent/.agent-factory/sessions/alpha/worktree"}
		c := routeServer(t, "ArchiveSession", func([]byte) apiproto.Envelope {
			return apiproto.Success(daemon.ArchiveSessionResponse{
				ArchivedPath:      "/arch/alpha",
				ArchivedWorkspace: want,
			})
		})
		path, ws, _, err := c.ArchiveSession(daemon.ArchiveSessionRequest{Title: "alpha"})
		if err != nil || path != "/arch/alpha" {
			t.Fatalf("ArchiveSession = %q, %v; want /arch/alpha", path, err)
		}
		if ws == nil || ws.Host != want.Host || ws.Dir != want.Dir {
			t.Fatalf("ArchiveSession workspace = %+v, want %+v", ws, want)
		}
	})

	t.Run("ArchiveSession returns the committed record", func(t *testing.T) {
		c := routeServer(t, "ArchiveSession", func([]byte) apiproto.Envelope {
			return apiproto.Success(daemon.ArchiveSessionResponse{
				ArchivedPath: "/arch/alpha",
				Instance:     session.InstanceData{ID: "sess_1", Title: "alpha", Status: session.Archived, Liveness: session.LiveArchived},
			})
		})
		_, _, inst, err := c.ArchiveSession(daemon.ArchiveSessionRequest{Title: "alpha"})
		if err != nil {
			t.Fatalf("ArchiveSession: %v", err)
		}
		if inst.Title != "alpha" || inst.Liveness != session.LiveArchived {
			t.Fatalf("ArchiveSession record = %+v, want the archived row (#8260)", inst)
		}
	})

	t.Run("ArchiveSession preserves committed hook warning with path", func(t *testing.T) {
		c := routeServer(t, "ArchiveSession", func([]byte) apiproto.Envelope {
			return apiproto.Success(daemon.ArchiveSessionResponse{
				OK: true, ArchivedPath: "/arch/alpha",
				// The outcome is embedded now, and keyed on the SAME apiproto code
				// the error envelope uses — so this literal states the contract the
				// client actually reads, not a parallel warning field (#3036).
				MutationOutcome: daemon.MutationOutcome{
					Code:    apiproto.ErrorCodeMutationCommitted,
					Warning: "archive committed, but on-archive hook failed",
				},
			})
		})
		path, _, _, err := c.ArchiveSession(daemon.ArchiveSessionRequest{Title: "alpha"})
		if path != "/arch/alpha" || !IsMutationCommitted(err) {
			t.Fatalf("ArchiveSession = %q, %T %v; want path plus committed warning", path, err, err)
		}
	})

	t.Run("RestoreSession preserves durable archive warning with path", func(t *testing.T) {
		c := routeServer(t, "RestoreSession", func([]byte) apiproto.Envelope {
			return apiproto.Success(daemon.RestoreSessionResponse{
				OK: true, WorktreePath: "/worktrees/alpha",
				MutationOutcome: daemon.MutationOutcome{
					Code:    apiproto.ErrorCodeMutationCommitted,
					Warning: `restore completed with an incomplete archive: skipped "locked\ncredential"`,
				},
			})
		})
		path, err := c.RestoreSession(daemon.RestoreSessionRequest{Title: "alpha"})
		if path != "/worktrees/alpha" || !IsMutationCommitted(err) {
			t.Fatalf("RestoreSession = %q, %T %v; want path plus committed report", path, err, err)
		}
	})

	t.Run("HandoffSession preserves committed response", func(t *testing.T) {
		c := routeServer(t, daemon.AccountAwareHandoffMethod, func([]byte) apiproto.Envelope {
			return apiproto.Success(daemon.HandoffSessionResponse{
				OK: true, From: "claude", To: "claude", FromAccount: "work", ToAccount: "personal", HeadSHA: "abc123",
				MutationOutcome: daemon.MutationOutcome{Code: apiproto.ErrorCodeMutationCommitted, Warning: "pending settlement"},
			})
		})
		resp, err := c.HandoffSession(daemon.HandoffSessionRequest{Account: "personal"})
		if resp.ToAccount != "personal" || !IsMutationCommitted(err) {
			t.Fatalf("HandoffSession = %+v, %v; want payload plus committed warning", resp, err)
		}
	})

	t.Run("HandoffSession refuses an account mismatch", func(t *testing.T) {
		c := routeServer(t, daemon.AccountAwareHandoffMethod, func([]byte) apiproto.Envelope {
			return apiproto.Success(daemon.HandoffSessionResponse{OK: true, From: "claude", To: "codex"})
		})
		resp, err := c.HandoffSession(daemon.HandoffSessionRequest{Account: "personal"})
		if resp.To != "codex" || !IsMutationCommitted(err) || !strings.Contains(err.Error(), "did not honor") ||
			!strings.Contains(err.Error(), "credential identity is unknown") || strings.Contains(err.Error(), "ambient identity") {
			t.Fatalf("HandoffSession = %+v, %T %v; want payload plus committed account mismatch", resp, err, err)
		}
	})

	t.Run("HandoffSession compares the canonical account", func(t *testing.T) {
		c := routeServer(t, daemon.AccountAwareHandoffMethod, func([]byte) apiproto.Envelope {
			return apiproto.Success(daemon.HandoffSessionResponse{OK: true, From: "claude", To: "claude", ToAccount: "personal"})
		})
		resp, err := c.HandoffSession(daemon.HandoffSessionRequest{Account: " personal "})
		if err != nil || resp.ToAccount != "personal" {
			t.Fatalf("HandoffSession = %+v, %v; want canonical account success", resp, err)
		}
	})

	t.Run("HandoffSession surfaces an off-box indeterminate swap's warning without an account mismatch", func(t *testing.T) {
		// The daemon's committed off-box indeterminate shape (#5945): the swap's
		// host response was lost, so the daemon asserts NEITHER account, leaves
		// the row fenced, and reports its own accurate warning. The client must
		// surface that warning alone — not append the "older daemon did not
		// honor the requested account" diagnosis, which is false here (the
		// daemon served HandoffSessionV2 and tried the account) and contradicts
		// the daemon's warning in the same message.
		c := routeServer(t, daemon.AccountAwareHandoffMethod, func([]byte) apiproto.Envelope {
			return apiproto.Success(daemon.HandoffSessionResponse{
				OK: true, From: "claude", To: "claude",
				MutationOutcome: daemon.MutationOutcome{
					Code:    apiproto.ErrorCodeMutationCommitted,
					Warning: "the host's account could not be established after the swap; the row stays fenced until a daemon restart reconciles the swap or `af sessions kill` removes it",
				},
			})
		})
		resp, err := c.HandoffSession(daemon.HandoffSessionRequest{Account: "personal"})
		if resp.To != "claude" || !IsMutationCommitted(err) ||
			!strings.Contains(err.Error(), "host's account could not be established") {
			t.Fatalf("HandoffSession = %+v, %v; want payload plus the daemon's committed warning alone", resp, err)
		}
		if strings.Contains(err.Error(), "did not honor") ||
			strings.Contains(err.Error(), "older daemon") ||
			strings.Contains(err.Error(), "credential identity is unknown") {
			t.Fatalf("HandoffSession must not append the older-daemon mismatch to a committed indeterminate warning: %v", err)
		}
	})

	t.Run("HandoffSession binds support to the target-only mutation", func(t *testing.T) {
		called := false
		// Model a daemon replacement between the old health probe and mutation:
		// health advertises account handoff, but the daemon serving mutations has
		// only the legacy endpoint whose target-only behavior is unsafe for a pin.
		c := routeServerWithAccountHandoff(t, "HandoffSession", true, func([]byte) apiproto.Envelope {
			called = true
			return apiproto.Success(daemon.HandoffSessionResponse{OK: true, From: "claude", To: "codex"})
		})
		_, err := c.HandoffSession(daemon.HandoffSessionRequest{To: "codex"})
		if err == nil || !strings.Contains(err.Error(), "account-aware handoff") {
			t.Fatalf("HandoffSession error = %v; want account-aware handoff refusal", err)
		}
		if called {
			t.Fatal("an unsupported daemon must never receive the mutation")
		}
	})

	t.Run("HandoffSession preserves an intermediary 404 as uncertain", func(t *testing.T) {
		c := remoteStatusServer(t, func(*http.Request) (int, []byte) {
			return http.StatusNotFound, []byte("proxy could not read the upstream response")
		})
		_, err := c.HandoffSession(daemon.HandoffSessionRequest{To: "codex"})
		if err == nil {
			t.Fatal("an intermediary 404 must remain an error")
		}
		if errors.Is(err, daemon.ErrAccountHandoffUnsupported) || IsRouteNotServed(err) {
			t.Fatalf("an unmarked 404 cannot prove that the daemon lacks the route: %T %v", err, err)
		}
		if !strings.Contains(err.Error(), "outcome could not be confirmed") {
			t.Fatalf("intermediary 404 error = %q, want explicit uncertainty", err)
		}
	})

	// Both names come back, and they DIFFER: the resolved tab name and the tmux
	// session it was spawned under are independent namespaces post-#1957, so a
	// client that dropped the second and re-derived it from the first would bind
	// the TUI's instant-display projection to a different tab's live session.
	t.Run("CreateTab returns stable id, resolved name, and tmux name", func(t *testing.T) {
		c := routeServer(t, "CreateTab", func([]byte) apiproto.Envelope {
			return apiproto.Success(daemon.CreateTabResponse{
				ID: "daemon-tab-id", Name: "shell", TmuxName: "af_x_alpha__shell-2",
			})
		})
		resp, err := c.CreateTab(daemon.CreateTabRequest{Title: "alpha", Shell: true})
		if err != nil || resp.Name != "shell" {
			t.Fatalf("CreateTab response = %+v, %v; want shell", resp, err)
		}
		if resp.ID != "daemon-tab-id" {
			t.Fatalf("CreateTab id = %q; want daemon-tab-id", resp.ID)
		}
		if resp.TmuxName != "af_x_alpha__shell-2" {
			t.Fatalf("CreateTab tmux name = %q; want af_x_alpha__shell-2", resp.TmuxName)
		}
	})

	t.Run("CreateTab accepts an older daemon response without id", func(t *testing.T) {
		c := routeServer(t, "CreateTab", func([]byte) apiproto.Envelope {
			return apiproto.Success(map[string]string{
				"name": "shell", "tmux_name": "af_x_alpha__shell",
			})
		})
		resp, err := c.CreateTab(daemon.CreateTabRequest{Title: "alpha", Shell: true})
		if err != nil {
			t.Fatalf("CreateTab from older daemon: %v", err)
		}
		if resp.ID != "" || resp.Name != "shell" || resp.TmuxName != "af_x_alpha__shell" {
			t.Fatalf("older CreateTab response = %+v; want explicit empty-id compatibility", resp)
		}
	})

	// No RenameTab/ReorderTab round-trip here: this file proves the Go HTTP
	// client's methods, and #1813's rename/reorder deliberately have none (see
	// control.go). Their transport parity is proven where it is actually used —
	// daemon/httproutes_test.go pins the routes, and the web client calls them
	// directly.

	t.Run("KillSession success", func(t *testing.T) {
		c := routeServer(t, "KillSession", func([]byte) apiproto.Envelope {
			return apiproto.Success(daemon.KillSessionResponse{OK: true})
		})
		if err := c.KillSession(context.Background(), daemon.KillSessionRequest{Title: "alpha"}); err != nil {
			t.Fatalf("KillSession: %v", err)
		}
	})

	// No longer an INTERNAL route: #1934 promoted it into the public catalog so the
	// web could reach it. The apiclient call is unchanged either way — both tables
	// are served on the same mux — so this still only pins that the TUI's `c` key
	// reaches /v1/ResumeFromLimit. The name is corrected because a subtest asserting
	// "internal" while the route is public is a false claim that still passes.
	t.Run("ResumeFromLimit posts to its route", func(t *testing.T) {
		c := routeServer(t, "ResumeFromLimit", func([]byte) apiproto.Envelope {
			return apiproto.Success(daemon.ResumeFromLimitResponse{OK: true})
		})
		if _, err := c.ResumeFromLimit(daemon.ResumeFromLimitRequest{Title: "alpha"}); err != nil {
			t.Fatalf("ResumeFromLimit: %v", err)
		}
	})
	t.Run("ResumeFromLimit rejects a daemon no-op", func(t *testing.T) {
		c := routeServer(t, "ResumeFromLimit", func([]byte) apiproto.Envelope {
			return apiproto.Success(daemon.ResumeFromLimitResponse{Reason: "another operation owns the retry"})
		})
		if _, err := c.ResumeFromLimit(daemon.ResumeFromLimitRequest{Title: "alpha"}); err == nil {
			t.Fatal("ResumeFromLimit must not report success when the daemon performed no retry")
		}
	})
	t.Run("ResumeFromLimit preserves a committed settlement warning", func(t *testing.T) {
		c := routeServer(t, "ResumeFromLimit", func([]byte) apiproto.Envelope {
			return apiproto.Success(daemon.ResumeFromLimitResponse{
				OK: true,
				MutationOutcome: daemon.MutationOutcome{
					Code: apiproto.ErrorCodeMutationCommitted, Warning: "mission delivered; settlement pending",
				},
			})
		})
		_, err := c.ResumeFromLimit(daemon.ResumeFromLimitRequest{Title: "alpha"})
		if !IsMutationCommitted(err) {
			t.Fatalf("ResumeFromLimit error = %T %v, want committed warning", err, err)
		}
		if !strings.Contains(err.Error(), "settlement pending") {
			t.Fatalf("ResumeFromLimit warning = %q", err)
		}
	})

	t.Run("PauseStatusPoll rides internal route", func(t *testing.T) {
		c := routeServer(t, "PauseStatusPoll", func([]byte) apiproto.Envelope {
			return apiproto.Success(daemon.PauseStatusPollResponse{OK: true})
		})
		if err := c.PauseStatusPoll(daemon.PauseStatusPollRequest{Title: "alpha"}); err != nil {
			t.Fatalf("PauseStatusPoll: %v", err)
		}
	})
}

// TestTaskMutationsCarryProjectExpectation is the client-side guard for #3230:
// the TUI's task mutations must put the caller's project compare-and-swap on
// the wire. A request whose expect decodes as the zero value silently disables
// the daemon-side admission check (task.ProjectExpectation's zero value means
// "no expectation") — exactly the request shape the TUI sent before this fix,
// which let a stale action delete or run a task another client had rebound.
func TestTaskMutationsCarryProjectExpectation(t *testing.T) {
	expect := task.ProjectExpectation{Enforce: true, ProjectPath: "/repo/one"}

	t.Run("UpdateTask", func(t *testing.T) {
		var got daemon.UpdateTaskRequest
		c := routeServer(t, "UpdateTask", func(b []byte) apiproto.Envelope {
			_ = json.Unmarshal(b, &got)
			return apiproto.Success(daemon.UpdateTaskResponse{OK: true})
		})
		enabled := false
		if _, err := c.UpdateTask("t-1", task.TaskUpdate{Enabled: &enabled}, expect, task.ActorTUI); err != nil {
			t.Fatalf("UpdateTask: %v", err)
		}
		if got.ID != "t-1" || got.Expect != expect {
			t.Fatalf("daemon saw id=%q expect=%+v; want id=t-1 expect=%+v", got.ID, got.Expect, expect)
		}
	})

	t.Run("RemoveTask", func(t *testing.T) {
		var got daemon.RemoveTaskRequest
		c := routeServer(t, "RemoveTask", func(b []byte) apiproto.Envelope {
			_ = json.Unmarshal(b, &got)
			return apiproto.Success(daemon.RemoveTaskResponse{OK: true})
		})
		if err := c.RemoveTask("t-1", expect); err != nil {
			t.Fatalf("RemoveTask: %v", err)
		}
		if got.ID != "t-1" || got.Expect != expect {
			t.Fatalf("daemon saw id=%q expect=%+v; want id=t-1 expect=%+v", got.ID, got.Expect, expect)
		}
	})

	t.Run("TriggerTask", func(t *testing.T) {
		var got daemon.TriggerTaskRequest
		c := routeServer(t, "TriggerTask", func(b []byte) apiproto.Envelope {
			_ = json.Unmarshal(b, &got)
			return apiproto.Success(daemon.TriggerTaskResponse{OK: true})
		})
		if err := c.TriggerTask("t-1", expect, task.ActorTUI); err != nil {
			t.Fatalf("TriggerTask: %v", err)
		}
		if got.ID != "t-1" || got.Expect != expect || got.Actor != string(task.ActorTUI) {
			t.Fatalf("daemon saw id=%q expect=%+v actor=%q; want id=t-1 expect=%+v actor=%q",
				got.ID, got.Expect, got.Actor, expect, task.ActorTUI)
		}
	})
}

// TestSnapshotWithAlarms_CarriesAlarms verifies the TUI read path decodes both
// the session list AND the delivery-failure alarms from one response — the alarm
// is a field on the snapshot (#1238), not a side channel dropped by plain
// Snapshot.
func TestSnapshotWithAlarms_CarriesAlarms(t *testing.T) {
	since := time.Date(2026, 7, 11, 9, 0, 0, 0, time.UTC)
	c := routeServer(t, "Snapshot", func([]byte) apiproto.Envelope {
		return apiproto.Success(daemon.SnapshotResponse{
			Instances:      []session.InstanceData{{Title: "alpha"}},
			DeliveryAlarms: []daemon.DeliveryAlarm{{TaskName: "watch", Pending: 3, Since: since}},
		})
	})
	resp, err := c.SnapshotWithAlarms(daemon.SnapshotRequest{RepoID: "r"})
	if err != nil {
		t.Fatalf("SnapshotWithAlarms: %v", err)
	}
	if len(resp.Instances) != 1 || resp.Instances[0].Title != "alpha" {
		t.Fatalf("instances = %+v, want one alpha", resp.Instances)
	}
	if len(resp.DeliveryAlarms) != 1 || resp.DeliveryAlarms[0].Pending != 3 {
		t.Fatalf("alarms = %+v, want one pending=3", resp.DeliveryAlarms)
	}
}

// TestControlError_SurfacesEnvelopeMessage verifies a daemon failure envelope
// surfaces as a plain error carrying the daemon's message verbatim — and is NOT
// a TransportError, so the TUI's warm-up retry never spins on a real failure.
func TestControlError_SurfacesEnvelopeMessage(t *testing.T) {
	c := routeServer(t, "KillSession", func([]byte) apiproto.Envelope {
		return apiproto.Failure("session \"ghost\" not found")
	})
	err := c.KillSession(context.Background(), daemon.KillSessionRequest{Title: "ghost"})
	if err == nil || err.Error() != "session \"ghost\" not found" {
		t.Fatalf("want verbatim daemon message, got %v", err)
	}
	if IsTransportError(err) {
		t.Fatal("an envelope/application error must not be classified as a TransportError")
	}
}

// TestTransportError_OnUnreachableSocket verifies that a call to a socket with
// nothing listening yields a TransportError — the signal the TUI retries while a
// just-spawned daemon's HTTP socket finishes binding.
func TestTransportError_OnUnreachableSocket(t *testing.T) {
	c := NewWithSocket(testguard.SocketPath(t, "does-not-exist.sock"))
	err := c.KillSession(context.Background(), daemon.KillSessionRequest{Title: "x"})
	if err == nil {
		t.Fatal("want an error dialing a dead socket")
	}
	if !IsTransportError(err) {
		t.Fatalf("want TransportError for an unreachable socket, got %T: %v", err, err)
	}
}
