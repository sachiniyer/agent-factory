package daemon

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
)

// TestRestoreSession_RecoverFailsAfterRebuild_FailsNamingTheRebuild is #3236
// as #8073 R1 refines it. A manual Lost/Dead restore whose Recover rebuilt the
// missing worktree (and possibly recreated its branch) before failing has
// already mutated, and persisted, durable workspace state. The failure must
// say so: a bare error would read as failed-nothing-committed about a mutation
// that landed. But the session is NOT restored, so the commit annotates a
// FAILURE. A committed marker is what both transports turn into ok:true and
// the CLI into exit 0, so the error carries none, and it reports no restored
// path. The rebuilt path, the retry and the cause are in its text.
func TestRestoreSession_RecoverFailsAfterRebuild_FailsNamingTheRebuild(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	backend := &recoverFakeBackend{FakeBackend: session.NewFakeBackend()}
	backend.failWith = &session.RecoverRebuiltWorkspaceError{
		Err: errors.New("recover: failed to re-spawn session \"manual\": tmux spawn failed after rebuild"),
	}
	inst := registerStarted(t, manager, repoID, repoPath, "manual", backend, true, session.Lost)
	// registerStarted seeds no worktree; the failure must name the REBUILT
	// path, so the fixture must have one.
	gw, gwErr := sessiongit.NewGitWorktreeFromStorage(
		repoPath, filepath.Join(filepath.Dir(repoPath), "wt-manual"), "manual", "af/manual", "", false, true)
	if gwErr != nil {
		t.Fatalf("NewGitWorktreeFromStorage: %v", gwErr)
	}
	inst.SetGitWorktreeForTest(gw)

	worktreePath, _, err := manager.RestoreSession(RestoreSessionRequest{Title: "manual", RepoID: repoID})
	if err == nil {
		t.Fatal("RestoreSession must surface the failed recovery")
	}
	if isMutationCommitted(err) {
		t.Fatalf("RestoreSession error = %T %v, want a failure: the session is still Lost, and a committed marker reports ok:true", err, err)
	}
	if worktreePath != "" {
		t.Fatalf("RestoreSession worktree path = %q, want empty: nothing was restored", worktreePath)
	}
	if want := inst.GetWorktreePath(); want == "" || !strings.Contains(err.Error(), want) {
		t.Fatalf("the failure must name the rebuilt worktree %q that landed: %v", want, err)
	}
	if !strings.Contains(err.Error(), "was rebuilt") {
		t.Fatalf("the failure must say the worktree was rebuilt: %v", err)
	}
	if !strings.Contains(err.Error(), "retry the restore") {
		t.Fatalf("the error must tell the caller the restore itself still needs a retry: %v", err)
	}
	if !strings.Contains(err.Error(), "tmux spawn failed after rebuild") {
		t.Fatalf("the underlying recover failure must be preserved: %v", err)
	}
	if got := inst.GetLiveness(); got != session.LiveLost {
		t.Fatalf("liveness = %v, want LiveLost: the recovery did not land", got)
	}
}

// TestRestoreSession_RecoverFailsBeforeMutation_StaysPlainFailure pins the
// other half of #3236's contract: a recovery that failed BEFORE mutating any
// durable workspace state (no rebuild happened) remains an ordinary retryable
// failure with no committed marker and no path.
func TestRestoreSession_RecoverFailsBeforeMutation_StaysPlainFailure(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	backend := &recoverFakeBackend{FakeBackend: session.NewFakeBackend()}
	backend.failWith = errors.New("recover: session \"manual\" has no tmux binding")
	registerStarted(t, manager, repoID, repoPath, "manual", backend, true, session.Lost)

	worktreePath, _, err := manager.RestoreSession(RestoreSessionRequest{Title: "manual", RepoID: repoID})
	if err == nil {
		t.Fatal("RestoreSession must surface the failed recovery")
	}
	if isMutationCommitted(err) {
		t.Fatalf("a pre-mutation recovery failure must stay an untouched, freely retryable failure, got committed: %v", err)
	}
	if worktreePath != "" {
		t.Fatalf("worktree path = %q, want empty on a plain failure", worktreePath)
	}
}
