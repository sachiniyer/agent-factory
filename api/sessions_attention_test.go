package api

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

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

// --self --clear names the request the caller's own row showed, read from the
// resolved session's attention. The credential-bound row is authoritative for a
// sandbox caller (tmux is never consulted), so the key it carries is what the
// keyed clear dispatches.
func TestSessionsAttentionClear_SelfSendsKeyedSetAt(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	t.Setenv("AF_DAEMON_TOKEN", "tok")
	setAt := time.Unix(1_000, 0).UTC()
	stubCallerSession(t, func(context.Context) (session.InstanceData, bool, error) {
		return session.InstanceData{
			ID: "sess-1", Title: "mine",
			Attention: &session.Attention{SetAt: setAt},
		}, true, nil
	})
	stubCurrentTmuxName(t, func() (string, error) {
		return "", errors.New("the credential-bound row is authoritative; tmux is never consulted")
	})

	reqs := stubSetAttention(t)
	require.NoError(t, runWithFlags(t, newSessionsAttentionCmd(), map[string]string{"self": "true", "clear": "true"}))
	require.Len(t, *reqs, 1)
	require.Equal(t, "sess-1", (*reqs)[0].ID)
	require.True(t, (*reqs)[0].Clear)
	require.Equal(t, setAt.Format(time.RFC3339Nano), (*reqs)[0].SetAt,
		"--self --clear must name the request the row showed — the keyed clear the web chip × and TUI `!` share")
	require.Empty(t, (*reqs)[0].Reason, "a dismiss never raises — it sends no reason")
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
