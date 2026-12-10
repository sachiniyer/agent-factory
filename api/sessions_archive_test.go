package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type committedArchiveWarningTestError struct{}

func (committedArchiveWarningTestError) Error() string {
	return "archive committed, but on-archive hook \"prune\" failed"
}
func (committedArchiveWarningTestError) MutationCommitted() bool { return true }

type committedRestoreReportTestError struct{}

func (committedRestoreReportTestError) Error() string {
	return `restore completed with an incomplete archive: skipped "private/locked\ncredential"`
}
func (committedRestoreReportTestError) MutationCommitted() bool { return true }

// TestSessionsArchive_SurfacesDaemonError: a daemon-side rejection (e.g. remote
// or in-place session) is surfaced as a JSON error, not a silent success.
func TestSessionsArchive_SurfacesDaemonError(t *testing.T) {
	setupRepoForCmd(t)

	prev := archiveSessionViaDaemon
	archiveSessionViaDaemon = func(daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, session.InstanceData, error) {
		return "", nil, session.InstanceData{}, errors.New("cannot archive remote session")
	}
	defer func() { archiveSessionViaDaemon = prev }()

	_, err := runCmdCaptureStdout(t, sessionsArchiveCmd, []string{"faraway"})
	if err == nil {
		t.Fatal("archive must surface a daemon rejection as an error, not a silent success")
	}
	if !strings.Contains(err.Error(), "cannot archive remote session") {
		t.Fatalf("error = %v, want the daemon's rejection message", err)
	}
}

func TestSessionsArchiveReportsCommittedHookWarningAsSuccess(t *testing.T) {
	setupRepoForCmd(t)

	prev := archiveSessionViaDaemon
	archiveSessionViaDaemon = func(daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, session.InstanceData, error) {
		return "/archive/worker", nil, session.InstanceData{
			Title: "worker", Status: session.Archived, Liveness: session.LiveArchived,
		}, committedArchiveWarningTestError{}
	}
	defer func() { archiveSessionViaDaemon = prev }()

	out, err := runCmdCaptureStdout(t, sessionsArchiveCmd, []string{"worker"})
	require.NoError(t, err, "a committed archive must not be presented as retryable")

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	assert.Equal(t, "worker", parsed["title"])
	assert.Equal(t, "/archive/worker", parsed["archived_path"])
	warnings, ok := parsed["warnings"].([]any)
	require.True(t, ok, "the committed outcome must be reported under warnings, not omitted")
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "on-archive hook")
}

// TestSessionsArchive_PrintsArchivedRecord: the fix's headline contract
// (#8260) — `af sessions archive` prints the archived session's JSON record,
// the same shape `af sessions get` prints, so status/liveness read "archived"
// and no follow-up get is needed. archived_path stays as the one member the
// record itself cannot carry.
func TestSessionsArchive_PrintsArchivedRecord(t *testing.T) {
	setupRepoForCmd(t)

	prev := archiveSessionViaDaemon
	archiveSessionViaDaemon = func(daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, session.InstanceData, error) {
		return "/archived/worker", nil, session.InstanceData{
			ID: "sess_1", Title: "worker",
			Status: session.Archived, Liveness: session.LiveArchived,
		}, nil
	}
	defer func() { archiveSessionViaDaemon = prev }()

	out, err := runCmdCaptureStdout(t, sessionsArchiveCmd, []string{"worker"})
	require.NoError(t, err)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	assert.Equal(t, "worker", parsed["title"])
	assert.Equal(t, "sess_1", parsed["id"])
	assert.Equal(t, "archived", parsed["status_name"])
	assert.Equal(t, "archived", parsed["liveness_name"])
	assert.Equal(t, "/archived/worker", parsed["archived_path"])
	assert.NotContains(t, parsed, "ok", "the record replaces the old {ok:true} summary")
}

// TestSessionsArchive_OldDaemonStillPrintsRecordViaReadBack: a daemon that
// predates the response's record field returns an empty Instance; the snapshot
// read-back must still produce the record so old-daemon output matches.
func TestSessionsArchive_OldDaemonStillPrintsRecordViaReadBack(t *testing.T) {
	setupRepoForCmd(t)

	prev := archiveSessionViaDaemon
	archiveSessionViaDaemon = func(daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, session.InstanceData, error) {
		return "/archived/worker", nil, session.InstanceData{}, nil
	}
	defer func() { archiveSessionViaDaemon = prev }()

	stubSnapshot(t, func(daemon.SnapshotRequest) ([]session.InstanceData, error) {
		return []session.InstanceData{{
			ID: "sess_1", Title: "worker",
			Status: session.Archived, Liveness: session.LiveArchived,
		}}, nil
	})

	out, err := runCmdCaptureStdout(t, sessionsArchiveCmd, []string{"worker"})
	require.NoError(t, err)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	assert.Equal(t, "worker", parsed["title"])
	assert.Equal(t, "archived", parsed["status_name"])
	assert.Equal(t, "archived", parsed["liveness_name"])
	assert.Equal(t, "/archived/worker", parsed["archived_path"])
}

func TestSessionsRestoreReportsIncompleteArchiveAsCommittedSuccess(t *testing.T) {
	setupRepoForCmd(t)

	prev := restoreSessionViaDaemon
	restoreSessionViaDaemon = func(daemon.RestoreSessionRequest) (string, error) {
		return "/worktrees/worker", committedRestoreReportTestError{}
	}
	defer func() { restoreSessionViaDaemon = prev }()

	out, err := runCmdCaptureStdout(t, sessionsRestoreCmd, []string{"worker"})
	require.NoError(t, err, "the restore already committed and must not be presented as retryable")

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	assert.Equal(t, true, parsed["ok"])
	assert.Equal(t, "/worktrees/worker", parsed["worktree_path"])
	assert.Contains(t, parsed["warning"], `"private/locked\ncredential"`)
}

// stubCurrentTmuxName swaps the tmux-name seam so `--self`/`whoami` tests can
// resolve a session without a real tmux server, restoring it on cleanup.
func stubCurrentTmuxName(t *testing.T, fn func() (string, error)) {
	t.Helper()
	prev := currentTmuxName
	currentTmuxName = fn
	t.Cleanup(func() { currentTmuxName = prev })
}

// TestSessionsArchiveSelf_ResolvesAndArchivesCurrentSession: `archive --self`
// resolves the caller's own session via whoami and archives that title, scoped
// by the resolved session's OWN repo.
func TestSessionsArchiveSelf_ResolvesAndArchivesCurrentSession(t *testing.T) {
	setupRepoForCmd(t)

	const sessionRoot = "/home/agent/src/myrepo"
	stubCurrentTmuxName(t, func() (string, error) { return "af_me_agent", nil })
	stubSnapshot(t, func(daemon.SnapshotRequest) ([]session.InstanceData, error) {
		return []session.InstanceData{{
			Title:    "me",
			TmuxName: "af_me_agent",
			Worktree: session.GitWorktreeData{RepoPath: sessionRoot},
		}}, nil
	})

	var gotReq daemon.ArchiveSessionRequest
	prev := archiveSessionViaDaemon
	archiveSessionViaDaemon = func(req daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, session.InstanceData, error) {
		gotReq = req
		return "/home/u/.agent-factory/archived/" + req.RepoID + "/me", nil,
			session.InstanceData{Title: "me", Status: session.Archived, Liveness: session.LiveArchived}, nil
	}
	defer func() { archiveSessionViaDaemon = prev }()

	sessionsArchiveSelf = true
	defer func() { sessionsArchiveSelf = false }()

	out, err := runCmdCaptureStdout(t, sessionsArchiveCmd, nil)
	if err != nil {
		t.Fatalf("archive --self returned error: %v", err)
	}
	if gotReq.Title != "me" {
		t.Fatalf("archive --self resolved Title = %q, want %q (whoami's title)", gotReq.Title, "me")
	}
	if want := config.RepoIDFromRoot(sessionRoot); gotReq.RepoID != want {
		t.Fatalf("archive --self RepoID = %q, want resolved-session repo %q", gotReq.RepoID, want)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("output is not JSON (%q): %v", string(out), err)
	}
	if parsed["title"] != "me" {
		t.Fatalf("JSON title wrong: %v", parsed)
	}
}

// TestSessionsArchiveSelf_RejectsTitleArg: `--self` and a positional <title>
// are mutually exclusive.
func TestSessionsArchiveSelf_RejectsTitleArg(t *testing.T) {
	setupRepoForCmd(t)

	sessionsArchiveSelf = true
	defer func() { sessionsArchiveSelf = false }()

	_, err := runCmdCaptureStdout(t, sessionsArchiveCmd, []string{"worker"})
	if err == nil {
		t.Fatal("archive --self <title> must error: the two are mutually exclusive")
	}
	if !strings.Contains(err.Error(), "cannot combine --self with a <title>") {
		t.Fatalf("error = %v, want the mutual-exclusion message", err)
	}
}

// TestSessionsArchiveSelf_ScopesByResolvedRepoNotCwd: an agent that has cd'd
// into a DIFFERENT repo must still archive ITS OWN session — scoped by the
// resolved session's repo, never the cwd/--repo repo. Otherwise --self would
// hit a same-titled namesake in the wrong repo or fail "not found" while
// leaving the caller's real session alive.
func TestSessionsArchiveSelf_ScopesByResolvedRepoNotCwd(t *testing.T) {
	cwdRepoID := setupRepoForCmd(t) // repoFlag points at the cwd repo (repo-a)

	// The caller's real session lives in a DIFFERENT repo than the cwd.
	const sessionRoot = "/home/agent/src/other-repo"
	sessionRepoID := config.RepoIDFromRoot(sessionRoot)
	if sessionRepoID == cwdRepoID {
		t.Fatal("test setup: resolved-session repo must differ from cwd repo")
	}

	stubCurrentTmuxName(t, func() (string, error) { return "af_me_agent", nil })
	stubSnapshot(t, func(daemon.SnapshotRequest) ([]session.InstanceData, error) {
		return []session.InstanceData{{
			Title:    "me",
			TmuxName: "af_me_agent",
			Worktree: session.GitWorktreeData{RepoPath: sessionRoot},
		}}, nil
	})

	var gotReq daemon.ArchiveSessionRequest
	prev := archiveSessionViaDaemon
	archiveSessionViaDaemon = func(req daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, session.InstanceData, error) {
		gotReq = req
		return "/archived/me", nil, session.InstanceData{Title: "me"}, nil
	}
	defer func() { archiveSessionViaDaemon = prev }()

	sessionsArchiveSelf = true
	defer func() { sessionsArchiveSelf = false }()

	if _, err := runCmdCaptureStdout(t, sessionsArchiveCmd, nil); err != nil {
		t.Fatalf("archive --self returned error: %v", err)
	}
	if gotReq.RepoID != sessionRepoID {
		t.Fatalf("archive --self RepoID = %q, want resolved-session repo %q (NOT cwd repo %q)", gotReq.RepoID, sessionRepoID, cwdRepoID)
	}
	if gotReq.Title != "me" {
		t.Fatalf("archive --self Title = %q, want %q", gotReq.Title, "me")
	}
}

func TestSessionsArchiveSelf_PreservesRecordedRepoIdentityInsideAncestor(t *testing.T) {
	useTempConfig(t)
	resetScopeFlags(t)
	ancestor := mkRepo(t, "ancestor")
	recordedOrigin := filepath.Join(ancestor, "deleted-nested-repo")
	require.NoError(t, os.Mkdir(recordedOrigin, 0o755),
		"the recorded root must still exist so Git can wrongly adopt its ancestor")

	stubCurrentTmuxName(t, func() (string, error) { return "af_me_agent", nil })
	stubSnapshot(t, func(daemon.SnapshotRequest) ([]session.InstanceData, error) {
		return []session.InstanceData{{
			Title: "me", TmuxName: "af_me_agent",
			Worktree: session.GitWorktreeData{RepoPath: recordedOrigin},
		}}, nil
	})

	var gotReq daemon.ArchiveSessionRequest
	prev := archiveSessionViaDaemon
	archiveSessionViaDaemon = func(req daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, session.InstanceData, error) {
		gotReq = req
		return "/archived/me", nil, session.InstanceData{Title: "me"}, nil
	}
	t.Cleanup(func() { archiveSessionViaDaemon = prev })
	sessionsArchiveSelf = true
	t.Cleanup(func() { sessionsArchiveSelf = false })

	_, err := runCmdCaptureStdout(t, sessionsArchiveCmd, nil)
	require.NoError(t, err)
	assert.Equal(t, config.RepoIDFromRoot(recordedOrigin), gotReq.RepoID,
		"a missing recorded origin must keep its own storage identity, not adopt a Git ancestor")
}

// TestSessionsArchiveSelf_OutsideSessionErrors: `--self` run outside an af
// session surfaces an actionable error instead of archiving nothing.
func TestSessionsArchiveSelf_OutsideSessionErrors(t *testing.T) {
	setupRepoForCmd(t)

	stubCurrentTmuxName(t, func() (string, error) {
		return "", errors.New("not running inside a tmux session")
	})

	sessionsArchiveSelf = true
	defer func() { sessionsArchiveSelf = false }()

	_, err := runCmdCaptureStdout(t, sessionsArchiveCmd, nil)
	if err == nil {
		t.Fatal("archive --self outside a session must error, not silently succeed")
	}
	if !strings.Contains(err.Error(), "--self must be run from inside an af session") {
		t.Fatalf("error = %v, want the actionable outside-a-session message", err)
	}
}

// TestSessionsArchiveSelf_SendsStableIDForWorktreelessRow: a worktree-less row
// (remote backend) carries no Worktree.RepoPath, so sessionRepoID falls back to
// resolving the recorded workspace Path — and that path is MUTABLE. Under #3358
// the row is pinned under the bare repository's id, which no InstanceData field
// spells, so the fallback is not even a lossy version of the right answer: let
// another repository take over the path and the derived scope names THAT repo,
// where a same-titled session would be archived instead of the caller's own.
//
// The row's stable id is the identity that cannot drift, and the daemon already
// resolves by id first (resolveActionSession), reporting the repo id from the
// row's own storage key. `--self` has that id in hand and must send it.
func TestSessionsArchiveSelf_SendsStableIDForWorktreelessRow(t *testing.T) {
	useTempConfig(t)
	resetScopeFlags(t)

	// The recorded workspace path is now occupied by an UNRELATED repository —
	// exactly the reuse that makes path-derived identity send the wrong scope.
	foreign := mkRepo(t, "foreign-occupant")

	stubCurrentTmuxName(t, func() (string, error) { return "af_me_agent", nil })
	stubSnapshot(t, func(daemon.SnapshotRequest) ([]session.InstanceData, error) {
		return []session.InstanceData{{
			ID:       "sess_stable_id",
			Title:    "me",
			TmuxName: "af_me_agent",
			Path:     foreign,
			// Worktree is deliberately zero: a remote row projects no worktree.
		}}, nil
	})

	var gotReq daemon.ArchiveSessionRequest
	prev := archiveSessionViaDaemon
	archiveSessionViaDaemon = func(req daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, session.InstanceData, error) {
		gotReq = req
		return "/archived/me", nil, session.InstanceData{ID: "sess_stable_id", Title: "me"}, nil
	}
	t.Cleanup(func() { archiveSessionViaDaemon = prev })
	sessionsArchiveSelf = true
	t.Cleanup(func() { sessionsArchiveSelf = false })

	_, err := runCmdCaptureStdout(t, sessionsArchiveCmd, nil)
	require.NoError(t, err)
	assert.Equal(t, "sess_stable_id", gotReq.ID,
		"--self must send the resolved row's stable id so the daemon resolves by identity, not by a mutable recorded path")
	// The derived repo scope is the FOREIGN occupant's — proof the path fallback
	// alone would have aimed the archive at the wrong project.
	assert.Equal(t, config.RepoIDForPath(foreign), gotReq.RepoID,
		"test premise: the recorded path resolves to the unrelated occupying repository")
}

// TestSessionsArchive_ThreadsArchivedWorkspaceFromResponse: the daemon computes
// and returns ArchivedWorkspace in the ArchiveSessionResponse; the CLI must
// thread it straight to its JSON output instead of discarding it and
// re-deriving it through a snapshot read-back (#5804). This is the mainline fix:
// the response field is the authoritative source.
func TestSessionsArchive_ThreadsArchivedWorkspaceFromResponse(t *testing.T) {
	setupRepoForCmd(t)

	want := &session.ArchivedWorkspaceData{Host: "box1", Dir: "/home/agent/.agent-factory/sessions/worker/worktree", Pushed: false}
	prev := archiveSessionViaDaemon
	archiveSessionViaDaemon = func(daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, session.InstanceData, error) {
		return "/archived/worker", want,
			session.InstanceData{Title: "worker", Status: session.Archived, Liveness: session.LiveArchived}, nil
	}
	defer func() { archiveSessionViaDaemon = prev }()

	out, err := runCmdCaptureStdout(t, sessionsArchiveCmd, []string{"worker"})
	require.NoError(t, err)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	assert.Equal(t, "worker", parsed["title"])
	assert.Equal(t, "/archived/worker", parsed["archived_path"])
	ws, ok := parsed["archived_workspace"]
	require.True(t, ok, "archived_workspace key must appear when the daemon response carries it")
	wsMap, ok := ws.(map[string]any)
	require.True(t, ok, "archived_workspace must be a JSON object")
	assert.Equal(t, "box1", wsMap["host"])
	assert.Equal(t, "/home/agent/.agent-factory/sessions/worker/worktree", wsMap["dir"])
	assert.Equal(t, false, wsMap["pushed"])
}

// TestSessionsArchiveSelf_SurfacesArchivedWorkspaceFromResponseNotReadBack:
// the bug's mainline repro: an off-box --self archive runs inside the sandbox,
// so the snapshot read-back reaches the daemon's sandbox projection
// (sandboxSafeInstanceData), which strips ArchivedWorkspace from every row. The
// response field the daemon already returned is the only source that can carry
// the value, and the CLI must thread it through instead of discarding it.
func TestSessionsArchiveSelf_SurfacesArchivedWorkspaceFromResponseNotReadBack(t *testing.T) {
	setupRepoForCmd(t)

	const sessionRoot = "/home/agent/src/myrepo"
	stubCurrentTmuxName(t, func() (string, error) { return "af_me_agent", nil })
	// The snapshot simulates the sandbox projection: the row is found but its
	// ArchivedWorkspace is nil — exactly what sandboxSafeInstanceData serves a
	// sandbox caller. The read-back cannot recover the field from this shape.
	stubSnapshot(t, func(daemon.SnapshotRequest) ([]session.InstanceData, error) {
		return []session.InstanceData{{
			ID:       "sess_1",
			Title:    "me",
			TmuxName: "af_me_agent",
			Worktree: session.GitWorktreeData{RepoPath: sessionRoot},
		}}, nil
	})

	want := &session.ArchivedWorkspaceData{Host: "box1", Dir: "/home/agent/.agent-factory/sessions/me/worktree", Pushed: false}
	prev := archiveSessionViaDaemon
	archiveSessionViaDaemon = func(daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, session.InstanceData, error) {
		return "/archived/me", want, session.InstanceData{Title: "me", Status: session.Archived, Liveness: session.LiveArchived}, nil
	}
	defer func() { archiveSessionViaDaemon = prev }()

	sessionsArchiveSelf = true
	defer func() { sessionsArchiveSelf = false }()

	out, err := runCmdCaptureStdout(t, sessionsArchiveCmd, nil)
	require.NoError(t, err)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	assert.Equal(t, "me", parsed["title"])
	assert.Equal(t, "/archived/me", parsed["archived_path"])
	ws, ok := parsed["archived_workspace"]
	require.True(t, ok, "archived_workspace must appear from the response field even when the snapshot read-back is scrubbed")
	wsMap, ok := ws.(map[string]any)
	require.True(t, ok, "archived_workspace must be a JSON object")
	assert.Equal(t, "box1", wsMap["host"])
	assert.Equal(t, "/home/agent/.agent-factory/sessions/me/worktree", wsMap["dir"])
	assert.Equal(t, false, wsMap["pushed"])
}

// TestSessionsArchive_FallsBackToReadBackForOlderDaemon: an older daemon that
// predates the ArchivedWorkspace response field returns nil for it; the CLI
// must then fall back to the best-effort snapshot read-back so the key still
// appears for a daemon that populates the row but not the response.
func TestSessionsArchive_FallsBackToReadBackForOlderDaemon(t *testing.T) {
	setupRepoForCmd(t)

	// Older daemon: response carries neither the record nor ArchivedWorkspace.
	prev := archiveSessionViaDaemon
	archiveSessionViaDaemon = func(daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, session.InstanceData, error) {
		return "/archived/worker", nil, session.InstanceData{}, nil
	}
	defer func() { archiveSessionViaDaemon = prev }()

	// The read-back finds the row with ArchivedWorkspace populated (what an
	// unsandboxed snapshot or a daemon that populates the row serves).
	stubSnapshot(t, func(daemon.SnapshotRequest) ([]session.InstanceData, error) {
		return []session.InstanceData{{
			Title:             "worker",
			Status:            session.Archived,
			Liveness:          session.LiveArchived,
			ArchivedWorkspace: &session.ArchivedWorkspaceData{Host: "box1", Dir: "/home/agent/.agent-factory/sessions/worker/worktree"},
		}}, nil
	})

	out, err := runCmdCaptureStdout(t, sessionsArchiveCmd, []string{"worker"})
	require.NoError(t, err)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	assert.Equal(t, "worker", parsed["title"],
		"the record must come from the read-back fallback when the response omits it")
	ws, ok := parsed["archived_workspace"]
	require.True(t, ok, "archived_workspace must appear via the read-back fallback when the response omits it")
	wsMap, ok := ws.(map[string]any)
	require.True(t, ok, "archived_workspace must be a JSON object")
	assert.Equal(t, "box1", wsMap["host"])
	assert.Equal(t, "/home/agent/.agent-factory/sessions/worker/worktree", wsMap["dir"])
}

// TestSessionsArchive_OmitsArchivedWorkspaceWhenNeitherSourceHasIt: when both
// the response field and the read-back are nil (a local archive, or a sandbox
// caller against an older daemon), the key must be absent — no regression to a
// spurious nil/empty value.
func TestSessionsArchive_OmitsArchivedWorkspaceWhenNeitherSourceHasIt(t *testing.T) {
	setupRepoForCmd(t)

	prev := archiveSessionViaDaemon
	archiveSessionViaDaemon = func(daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, session.InstanceData, error) {
		return "/archived/worker", nil,
			session.InstanceData{Title: "worker", Status: session.Archived, Liveness: session.LiveArchived}, nil
	}
	defer func() { archiveSessionViaDaemon = prev }()

	stubSnapshot(t, func(daemon.SnapshotRequest) ([]session.InstanceData, error) {
		return []session.InstanceData{{Title: "worker"}}, nil
	})

	out, err := runCmdCaptureStdout(t, sessionsArchiveCmd, []string{"worker"})
	require.NoError(t, err)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	assert.Equal(t, "worker", parsed["title"])
	_, ok := parsed["archived_workspace"]
	assert.False(t, ok, "archived_workspace must be absent when neither the response nor the read-back carries it")
}

// TestSessionsArchive_PushArchiveThreadsPushedWorkspace: a --push archive
// carries {pushed:true, branch:...} in the response field; the CLI must thread
// it through so the output names the pushed branch.
func TestSessionsArchive_PushArchiveThreadsPushedWorkspace(t *testing.T) {
	setupRepoForCmd(t)

	want := &session.ArchivedWorkspaceData{Pushed: true, Branch: "af/worker"}
	prev := archiveSessionViaDaemon
	archiveSessionViaDaemon = func(daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, session.InstanceData, error) {
		return "/archived/worker", want,
			session.InstanceData{Title: "worker", Status: session.Archived, Liveness: session.LiveArchived}, nil
	}
	defer func() { archiveSessionViaDaemon = prev }()

	sessionsArchivePush = true
	defer func() { sessionsArchivePush = false }()

	out, err := runCmdCaptureStdout(t, sessionsArchiveCmd, []string{"worker"})
	require.NoError(t, err)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	ws, ok := parsed["archived_workspace"]
	require.True(t, ok, "archived_workspace must appear for a --push archive")
	wsMap, ok := ws.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, wsMap["pushed"])
	assert.Equal(t, "af/worker", wsMap["branch"])
}

// TestSessionsArchive_SaysWithheldWhenSandboxBoundaryStripsLocation: the bug's
// sandbox scenario (#5804). An off-box archive issued with a sandbox credential
// travels over HTTP, and the daemon's ArchiveSession response passes through the
// real sandbox response boundary (daemon.ScrubbedSandboxResponses), which omits
// ArchivedWorkspaceData.host and .dir (classified withheld in
// daemon/sandbox_classify.go). A non-push preserve arrives as a non-nil workspace
// holding only pushed:false — a hollow object that looks complete but names no
// location. The CLI must say the location is withheld instead of echoing it.
//
// This drives the real CLI over a real HTTP server wrapped with the real
// boundary — no stubbed archiveSessionViaDaemon — so the withheld shape is
// genuinely produced by the scrub, not hand-built by the test.
func TestSessionsArchive_SaysWithheldWhenSandboxBoundaryStripsLocation(t *testing.T) {
	setupRepoForCmd(t)

	const hostLayout = "box1"
	const dirLayout = "/home/agent/.agent-factory/sessions/worker/worktree"
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/ArchiveSession", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = apiproto.WriteEnvelope(w, apiproto.Success(daemon.ArchiveSessionResponse{
			ArchivedPath:      "/home/agent/.agent-factory/archived/worker",
			ArchivedWorkspace: &session.ArchivedWorkspaceData{Host: hostLayout, Dir: dirLayout, Pushed: false},
		}))
	})
	srv := httptest.NewServer(daemon.ScrubbedSandboxResponses(mux))
	t.Cleanup(srv.Close)

	oldURL, oldTok := apiclient.FlagDaemonURL, apiclient.FlagDaemonToken
	apiclient.FlagDaemonURL, apiclient.FlagDaemonToken = srv.URL, "sandbox-secret"
	t.Cleanup(func() { apiclient.FlagDaemonURL, apiclient.FlagDaemonToken = oldURL, oldTok })

	out, err := runCmdCaptureStdout(t, sessionsArchiveCmd, []string{"worker"})
	require.NoError(t, err)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	assert.Equal(t, true, parsed["ok"])
	ws, ok := parsed["archived_workspace"]
	require.True(t, ok, "archived_workspace must appear")
	wsMap, ok := ws.(map[string]any)
	require.True(t, ok, "archived_workspace must be a JSON object")
	assert.Equal(t, false, wsMap["pushed"])
	assert.Equal(t, true, wsMap["withheld"], "the CLI must say the location was withheld, not emit a hollow workspace")
	assert.Contains(t, wsMap["note"], "withheld", "the note explains why no location is shown")
	// The boundary withheld the daemon host's layout; the CLI output must not
	// leak it back through the archived_workspace it built.
	assert.NotContains(t, out, hostLayout)
	assert.NotContains(t, out, dirLayout)
}

// TestSessionsArchive_PushArchiveNamesBranchThroughSandboxBoundary: a pushed
// branch is the sandbox's own repo data, so the boundary lets branch through
// (callerText) while still withholding host and dir. The CLI must name the
// pushed branch — the push case is not a "withheld location". Drives the real
// CLI over the real boundary.
func TestSessionsArchive_PushArchiveNamesBranchThroughSandboxBoundary(t *testing.T) {
	setupRepoForCmd(t)

	const hostLayout = "box1"
	const dirLayout = "/home/agent/.agent-factory/sessions/worker/worktree"
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/ArchiveSession", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = apiproto.WriteEnvelope(w, apiproto.Success(daemon.ArchiveSessionResponse{
			ArchivedWorkspace: &session.ArchivedWorkspaceData{
				Host: hostLayout, Dir: dirLayout, Pushed: true, Branch: "af/worker",
			},
		}))
	})
	srv := httptest.NewServer(daemon.ScrubbedSandboxResponses(mux))
	t.Cleanup(srv.Close)

	oldURL, oldTok := apiclient.FlagDaemonURL, apiclient.FlagDaemonToken
	apiclient.FlagDaemonURL, apiclient.FlagDaemonToken = srv.URL, "sandbox-secret"
	t.Cleanup(func() { apiclient.FlagDaemonURL, apiclient.FlagDaemonToken = oldURL, oldTok })

	sessionsArchivePush = true
	t.Cleanup(func() { sessionsArchivePush = false })

	out, err := runCmdCaptureStdout(t, sessionsArchiveCmd, []string{"worker"})
	require.NoError(t, err)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	ws, ok := parsed["archived_workspace"]
	require.True(t, ok, "archived_workspace must appear for a --push archive")
	wsMap, ok := ws.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, wsMap["pushed"])
	assert.Equal(t, "af/worker", wsMap["branch"], "a pushed branch is the sandbox's own repo data and may be shown")
	// host and dir were withheld by the boundary; a push does not bring them back.
	assert.NotContains(t, out, hostLayout)
	assert.NotContains(t, out, dirLayout)
}
