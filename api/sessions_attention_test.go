package api

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
)

func stubSetAttention(t *testing.T) *[]daemon.SetAttentionRequest {
	t.Helper()
	var reqs []daemon.SetAttentionRequest
	prev := setAttentionViaDaemon
	setAttentionViaDaemon = func(req daemon.SetAttentionRequest) (daemon.SetAttentionResponse, error) {
		reqs = append(reqs, req)
		return daemon.SetAttentionResponse{ID: "id-1", Title: req.Title}, nil
	}
	t.Cleanup(func() { setAttentionViaDaemon = prev })
	return &reqs
}

// The attention request goes to the targeted daemon, so a titled target is scoped
// like the other routed session verbs: by the cwd repo for a local daemon, and not
// at all for a remote one, whose repos the client's cwd says nothing about.
//
// --clear is keyed: the CLI resolves the row the way the other routed session
// reads do and names the request's set_at, so a stale dismiss cannot erase a
// newer request — the contract the web's chip × and the TUI `!` share.
func TestSessionsAttention_ScopesTheTitleLikeOtherRoutedVerbs(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	localTarget(t) // the local half resolves first; remoteTarget re-pins below
	repo := t.TempDir()
	require.NoError(t, exec.Command("git", "init", repo).Run())
	t.Chdir(repo)

	setAt := time.Unix(1_000, 0).UTC()
	stubSnapshot(t, func(daemon.SnapshotRequest) ([]session.InstanceData, error) {
		return []session.InstanceData{{Title: "peer", Attention: &session.Attention{SetAt: setAt}}}, nil
	})

	reqs := stubSetAttention(t)
	require.NoError(t, runWithFlags(t, newSessionsAttentionCmd(), map[string]string{"clear": "true"}, "peer"))
	require.Len(t, *reqs, 1)
	require.NotEmpty(t, (*reqs)[0].RepoID, "a local daemon is still scoped by the cwd repo")
	require.Equal(t, "peer", (*reqs)[0].Title)
	require.Equal(t, setAt.Format(time.RFC3339Nano), (*reqs)[0].SetAt,
		"a titled clear must name the request the row showed — the keyed clear the daemon now requires")

	remoteTarget(t)
	*reqs = nil
	require.NoError(t, runWithFlags(t, newSessionsAttentionCmd(), map[string]string{"clear": "true"}, "peer"))
	require.Len(t, *reqs, 1)
	require.Equal(t, "peer", (*reqs)[0].Title)
	require.Empty(t, (*reqs)[0].RepoID, "a remote daemon must not be scoped by the client's cwd repo")
	require.Equal(t, setAt.Format(time.RFC3339Nano), (*reqs)[0].SetAt,
		"a remote titled clear is keyed the same way")
}

// --self --clear in a sandbox, over the wire: the CLI holds only a sandbox
// credential, resolves itself from the Snapshot the daemon serves it, and sends
// the set_at its own row carries. Nothing is stubbed between the CLI and the
// HTTP plane — the caller row is read through the real credential-bound
// resolution, and the server answers with what the daemon's own-row projection
// emits (reason and set_at only; a sibling row carries no attention).
// daemon.TestSandboxReadsOnlyItsOwnAttentionAndClearsItKeyed pins that the real
// projection serves exactly that, and that the key clears the request.
func TestSessionsAttentionClear_SelfSendsKeyedSetAt(t *testing.T) {
	srv, url := newScopeServer(t)
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	oldURL, oldTok, oldRepo := apiclient.FlagDaemonURL, apiclient.FlagDaemonToken, repoFlag
	apiclient.FlagDaemonURL, apiclient.FlagDaemonToken = url, "sandbox-secret"
	t.Cleanup(func() { apiclient.FlagDaemonURL, apiclient.FlagDaemonToken, repoFlag = oldURL, oldTok, oldRepo })
	repoFlag = ""
	stubCurrentTmuxName(t, func() (string, error) {
		return "", errors.New("the credential-bound row is authoritative; tmux is never consulted")
	})
	setAt := time.Date(2026, 12, 17, 9, 30, 0, 123456789, time.UTC)
	srv.mu.Lock()
	srv.meAttention = &session.Attention{Reason: "pick A or B", SetAt: setAt}
	srv.mu.Unlock()

	require.NoError(t, runWithFlags(t, newSessionsAttentionCmd(), map[string]string{"self": "true", "clear": "true"}))
	srv.mu.Lock()
	defer srv.mu.Unlock()
	require.Empty(t, srv.refused, "the keyed clear must use only routes a sandbox credential is admitted to")
	require.Contains(t, srv.seen, "/v1/Snapshot", "the key comes from the credential-bound row the daemon served")
	var sent daemon.SetAttentionRequest
	require.NoError(t, json.Unmarshal(srv.bodies["/v1/SetAttention"], &sent), "body: %s", srv.bodies["/v1/SetAttention"])
	require.Equal(t, "me-id", sent.ID)
	require.True(t, sent.Clear)
	require.Equal(t, setAt.Format(time.RFC3339Nano), sent.SetAt,
		"--self --clear must name the request its own row showed — the keyed clear the web chip × and TUI `!` share")
	require.Empty(t, sent.Reason, "a dismiss never raises — it sends no reason")
}

// A sandbox reads no sibling's request, so a titled clear of a sibling has no key
// to send: it declines at the CLI and dispatches nothing the daemon would refuse.
func TestSessionsAttentionClear_SandboxCannotKeyASiblingsRequest(t *testing.T) {
	srv, url := newScopeServer(t)
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	oldURL, oldTok, oldRepo := apiclient.FlagDaemonURL, apiclient.FlagDaemonToken, repoFlag
	apiclient.FlagDaemonURL, apiclient.FlagDaemonToken = url, "sandbox-secret"
	t.Cleanup(func() { apiclient.FlagDaemonURL, apiclient.FlagDaemonToken, repoFlag = oldURL, oldTok, oldRepo })
	repoFlag = ""

	err := runWithFlags(t, newSessionsAttentionCmd(), map[string]string{"clear": "true"}, "peer")
	require.ErrorContains(t, err, "not asking for attention")
	srv.mu.Lock()
	defer srv.mu.Unlock()
	require.NotContains(t, srv.seen, "/v1/SetAttention")
}

// --self --clear on a session that is not asking declines at the CLI rather than
// dispatching a request the daemon now rejects as unkeyed (an empty set_at).
func TestSessionsAttentionClear_SelfDeclinesWhenNotAsking(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	t.Setenv("AF_DAEMON_TOKEN", "tok")
	stubCallerSession(t, func(context.Context) (session.InstanceData, bool, error) {
		return session.InstanceData{ID: "sess-1", Title: "mine"}, true, nil // no attention
	})
	stubCurrentTmuxName(t, func() (string, error) { return "", nil })

	reqs := stubSetAttention(t)
	err := runWithFlags(t, newSessionsAttentionCmd(), map[string]string{"self": "true", "clear": "true"})
	require.Error(t, err)
	require.ErrorContains(t, err, "not asking for attention")
	require.Empty(t, *reqs, "a quiet row must not dispatch a clear the daemon would reject as unkeyed")
}

// A titled --clear on a session that resolves but is not asking declines at the
// CLI for the same reason, rather than dispatching an unkeyed clear.
func TestSessionsAttentionClear_TitledDeclinesWhenNotAsking(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	localTarget(t)
	repo := t.TempDir()
	require.NoError(t, exec.Command("git", "init", repo).Run())
	t.Chdir(repo)

	stubSnapshot(t, func(daemon.SnapshotRequest) ([]session.InstanceData, error) {
		return []session.InstanceData{{Title: "peer"}}, nil // resolves, but no attention
	})

	reqs := stubSetAttention(t)
	err := runWithFlags(t, newSessionsAttentionCmd(), map[string]string{"clear": "true"}, "peer")
	require.Error(t, err)
	require.ErrorContains(t, err, "not asking for attention")
	require.Empty(t, *reqs, "a quiet row must not dispatch a clear the daemon would reject as unkeyed")
}

// A set (no --clear) never carries a key: SetAt is the clear-only field, and a
// raise has no prior request to name.
func TestSessionsAttentionSet_SendsNoKey(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	localTarget(t)
	repo := t.TempDir()
	require.NoError(t, exec.Command("git", "init", repo).Run())
	t.Chdir(repo)

	reqs := stubSetAttention(t)
	require.NoError(t, runWithFlags(t, newSessionsAttentionCmd(), map[string]string{"reason": "pick A or B"}, "peer"))
	require.Len(t, *reqs, 1)
	require.False(t, (*reqs)[0].Clear)
	require.Empty(t, (*reqs)[0].SetAt, "a raise never names a prior request — SetAt is the clear-only key")
}
