package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/stretchr/testify/require"
)

// withBackendHandoff sets the handoff flags for one test and restores them.
func withBackendHandoff(t *testing.T, to, account, backend string, call func(daemon.HandoffSessionRequest) (daemon.HandoffSessionResponse, error)) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	oldCall := handoffSessionViaDaemon
	oldTo, oldBrief, oldAccount, oldBackend, oldDiscard := sessionsHandoffTo, sessionsHandoffBrief, sessionsHandoffAccount, sessionsHandoffBackend, sessionsHandoffDiscard
	oldRepo, oldEnvelope := repoFlag, envelopeOutput
	t.Cleanup(func() {
		handoffSessionViaDaemon = oldCall
		sessionsHandoffTo, sessionsHandoffBrief, sessionsHandoffAccount, sessionsHandoffBackend, sessionsHandoffDiscard = oldTo, oldBrief, oldAccount, oldBackend, oldDiscard
		repoFlag, envelopeOutput = oldRepo, oldEnvelope
	})
	sessionsHandoffTo, sessionsHandoffBrief, sessionsHandoffAccount, sessionsHandoffBackend = to, "finish the tests", account, backend
	repoFlag, envelopeOutput = "", false
	handoffSessionViaDaemon = call
}

// #8656: --backend changes one thing, so --to and --account are refused, and
// an unknown backend too, before the daemon is asked anything.
func TestHandoffBackendRefusesBeforeTheDaemon(t *testing.T) {
	for _, tc := range []struct{ name, to, account, backend, want string }{
		{"with --to", "claude", "", "hook", "cannot be combined"},
		{"with --account", "", "work", "hook", "cannot be combined"},
		{"unknown", "", "", "docker", "must be hook or local"},
		{"--discard-ignored with hook", "", "", "hook", "applies only to --backend local"},
		{"--discard-ignored alone", "", "", "", "applies only to --backend local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withBackendHandoff(t, tc.to, tc.account, tc.backend, func(daemon.HandoffSessionRequest) (daemon.HandoffSessionResponse, error) {
				t.Fatal("the daemon was asked")
				return daemon.HandoffSessionResponse{}, nil
			})
			sessionsHandoffDiscard = strings.HasPrefix(tc.name, "--discard-ignored")
			var err error
			captureStderr(t, func() { err = sessionsHandoffCmd.RunE(sessionsHandoffCmd, []string{"worker"}) })
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// #8656 5b: --backend local sends the move back with --discard-ignored, and
// says where the session runs now and why its conversation did not resume.
func TestHandoffBackendLocal(t *testing.T) {
	withBackendHandoff(t, "", "", "local", func(req daemon.HandoffSessionRequest) (daemon.HandoffSessionResponse, error) {
		require.Equal(t, "local", req.Backend)
		require.True(t, req.DiscardIgnored)
		resp := daemon.HandoffSessionResponse{OK: true, From: "claude", To: "claude", FromBackend: "hook", ToBackend: "local",
			Workspace: "/wt/worker", IgnoredDeleted: []string{".env", "a, b.log"}}
		resp.Conversation.CarryFailure = "the local copy of the conversation is longer than the sandbox's, so af did not replace it: the sandbox's conversation is saved in /af/moved-conversations/x/1"
		return resp, nil
	})
	sessionsHandoffDiscard = true
	var out string
	stderr := captureStderr(t, func() {
		out = captureStdout(t, func() { require.NoError(t, sessionsHandoffCmd.RunE(sessionsHandoffCmd, []string{"worker"})) })
	})
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &payload))
	for k, v := range map[string]any{"from_backend": "hook", "to_backend": "local", "workspace": "/wt/worker", "left_behind": ""} {
		require.Equal(t, v, payload[k], k)
	}
	require.Equal(t, []any{".env", "a, b.log"}, payload["ignored_deleted"], "the complete list, as data")
	require.Contains(t, stderr, "ignored files deleted with the sandbox: .env, a, b.log")
	require.Contains(t, stderr, "moving \"worker\" back to local")
	require.Contains(t, stderr, `"worker" now runs locally at /wt/worker`)
	require.Contains(t, stderr, "saved in /af/moved-conversations/x/1")
}

// #8656 5b review: a sandbox that confirmed it held no conversation is not a
// failure — carry_failure stays empty and the text says so.
func TestHandoffBackendLocalWithNoConversation(t *testing.T) {
	withBackendHandoff(t, "", "", "local", func(daemon.HandoffSessionRequest) (daemon.HandoffSessionResponse, error) {
		return daemon.HandoffSessionResponse{OK: true, FromBackend: "hook", ToBackend: "local", Workspace: "/wt/worker"}, nil
	})
	var out string
	stderr := captureStderr(t, func() {
		out = captureStdout(t, func() { require.NoError(t, sessionsHandoffCmd.RunE(sessionsHandoffCmd, []string{"worker"})) })
	})
	var payload struct {
		Conversation struct {
			CarryFailure string `json:"carry_failure"`
		} `json:"conversation"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &payload))
	require.Empty(t, payload.Conversation.CarryFailure)
	require.Contains(t, stderr, "the sandbox held no conversation for it")
	require.NotContains(t, stderr, "did not resume")
}

// --dry-run asks the daemon's check, moves nothing, and answers as data.
func TestHandoffBackendDryRun(t *testing.T) {
	withBackendHandoff(t, "", "", "local", func(daemon.HandoffSessionRequest) (daemon.HandoffSessionResponse, error) {
		t.Fatal("a dry run moved the session")
		return daemon.HandoffSessionResponse{}, nil
	})
	old := checkSessionMoveViaDaemon
	t.Cleanup(func() { checkSessionMoveViaDaemon, sessionsHandoffDryRun = old, false })
	checkSessionMoveViaDaemon = func(req daemon.HandoffSessionRequest) (daemon.CheckSessionMoveResponse, error) {
		require.Equal(t, "local", req.Backend)
		return daemon.CheckSessionMoveResponse{OK: true, Refusals: []string{}, Ignored: []string{".env"}}, nil
	}
	for _, discard := range []bool{false, true} {
		sessionsHandoffDryRun, sessionsHandoffDiscard = true, discard
		out := captureStdout(t, func() { require.NoError(t, sessionsHandoffCmd.RunE(sessionsHandoffCmd, []string{"worker"})) })
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &payload))
		require.Equal(t, discard, payload["movable"], "ignored files move only with --discard-ignored")
		require.Equal(t, []any{".env"}, payload["ignored"])
		require.Equal(t, []any{}, payload["refusals"])
	}
}

// --backend completes to the two backends a session can move to.
func TestHandoffBackendCompletion(t *testing.T) {
	fn, ok := sessionsHandoffCmd.GetFlagCompletionFunc("backend")
	require.True(t, ok)
	got, _ := fn(sessionsHandoffCmd, nil, "")
	require.Equal(t, []string{"hook", "local"}, got)
}

// #8656: a daemon that predates backend moves says how to get one that can.
func TestHandoffBackendOnAnOlderDaemonSaysToUpgradeAndRestart(t *testing.T) {
	withBackendHandoff(t, "", "", "hook", func(daemon.HandoffSessionRequest) (daemon.HandoffSessionResponse, error) {
		return daemon.HandoffSessionResponse{}, daemon.ErrBackendMoveUnsupported
	})
	var err error
	captureStderr(t, func() { err = sessionsHandoffCmd.RunE(sessionsHandoffCmd, []string{"worker"}) })
	require.ErrorContains(t, err, "upgrade af and restart the daemon")
	require.ErrorContains(t, err, "nothing was changed")
}

// #8656: the move's output names both backends, where the session now lives
// and the local worktree it left; the human line says the same on stderr, after
// a line saying the move started and what it waits for.
func TestHandoffBackendOutput(t *testing.T) {
	withBackendHandoff(t, "", "", "hook", func(req daemon.HandoffSessionRequest) (daemon.HandoffSessionResponse, error) {
		// RepoID comes from the directory the test runs in, so it is not compared.
		require.Equal(t, "worker", req.Title)
		require.Equal(t, "hook", req.Backend)
		require.Equal(t, "finish the tests", req.Brief)
		require.Empty(t, req.To)
		require.Empty(t, req.Account)
		return daemon.HandoffSessionResponse{OK: true, From: "claude", To: "claude", HeadSHA: "abc123",
			FromBackend: "local", ToBackend: "hook", Workspace: "/work/worker", LeftBehind: "/wt/.af-moved/worker-1"}, nil
	})
	var out string
	stderr := captureStderr(t, func() {
		out = captureStdout(t, func() { require.NoError(t, sessionsHandoffCmd.RunE(sessionsHandoffCmd, []string{"worker"})) })
	})
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &payload))
	for k, v := range map[string]any{"from_backend": "local", "to_backend": "hook", "workspace": "/work/worker", "left_behind": "/wt/.af-moved/worker-1", "head_sha": "abc123"} {
		require.Equal(t, v, payload[k], k)
	}
	require.Contains(t, stderr, "takes minutes")
	require.Contains(t, stderr, "waits for provision_cmd")
	require.Contains(t, stderr, `"worker" now runs in the hook sandbox at /work/worker · the old local worktree was left at /wt/.af-moved/worker-1`)
}

// #8656: a committed error without a workspace is a held move — no agent runs
// anywhere — so it is an error with no "ok": true; with a workspace the session
// moved and only the brief's delivery is unconfirmed, which is a warning.
func TestHandoffBackendCommittedErrors(t *testing.T) {
	t.Run("held", func(t *testing.T) {
		withBackendHandoff(t, "", "", "hook", func(daemon.HandoffSessionRequest) (daemon.HandoffSessionResponse, error) {
			return daemon.HandoffSessionResponse{}, committedHandoffError{}
		})
		var err error
		var out string
		captureStderr(t, func() {
			out = captureStdout(t, func() { err = sessionsHandoffCmd.RunE(sessionsHandoffCmd, []string{"worker"}) })
		})
		require.ErrorContains(t, err, "is held")
		require.ErrorContains(t, err, "af sessions kill")
		require.NotContains(t, out, `"ok"`)
	})
	t.Run("moved, brief unconfirmed", func(t *testing.T) {
		withBackendHandoff(t, "", "", "hook", func(daemon.HandoffSessionRequest) (daemon.HandoffSessionResponse, error) {
			return daemon.HandoffSessionResponse{OK: true, FromBackend: "local", ToBackend: "hook", Workspace: "/work/worker", LeftBehind: "/wt/aside"}, committedHandoffError{}
		})
		var out string
		captureStderr(t, func() {
			out = captureStdout(t, func() { require.NoError(t, sessionsHandoffCmd.RunE(sessionsHandoffCmd, []string{"worker"})) })
		})
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &payload))
		require.Equal(t, true, payload["ok"])
		require.Equal(t, "/work/worker", payload["workspace"])
		require.Contains(t, payload, "warning")
	})
}
