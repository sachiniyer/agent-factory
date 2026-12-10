package daemon

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

func registerTestProject(t *testing.T, repoPath string) config.Project {
	t.Helper()
	p, err := config.RegisterProject(repoPath)
	if err != nil {
		t.Fatalf("RegisterProject(%s): %v", repoPath, err)
	}
	return p
}

func repoID(t *testing.T, repoPath string) string {
	t.Helper()
	repo, err := config.RepoFromPath(repoPath)
	if err != nil {
		t.Fatalf("RepoFromPath(%s): %v", repoPath, err)
	}
	return repo.ID
}

func onlyIdentityFor(t *testing.T, projectID string) string {
	t.Helper()
	projects, _, _, _, err := config.ListProjectsDetailed()
	if err != nil {
		t.Fatalf("ListProjectsDetailed: %v", err)
	}
	for _, p := range projects {
		if p.ID == projectID {
			return p.RepoID
		}
	}
	t.Fatalf("project %s is missing from the registry", projectID)
	return ""
}

func rewriteProjectRecord(t *testing.T, projectID string, mutate func(record map[string]any)) {
	t.Helper()
	dir, err := config.ProjectRegistryDir()
	if err != nil {
		t.Fatalf("ProjectRegistryDir: %v", err)
	}
	path := filepath.Join(dir, projectID, "project.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read record: %v", err)
	}
	var record map[string]any
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatalf("parse record: %v", err)
	}
	mutate(record)
	out, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		t.Fatalf("marshal record: %v", err)
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatalf("write record: %v", err)
	}
}

func setRecordedRepoID(t *testing.T, projectID, repoID string) {
	t.Helper()
	rewriteProjectRecord(t, projectID, func(record map[string]any) {
		record["repo_id"] = repoID
	})
}

func clearRecordedRepoID(t *testing.T, projectID string) {
	t.Helper()
	rewriteProjectRecord(t, projectID, func(record map[string]any) {
		delete(record, "repo_id")
		record["schema_version"] = 1
	})
}

// rewriteRecordRootForDeferral hand-edits a registered project's record to
// point at a root that is not the repository's identity root. The public API
// deliberately never writes one for a non-bare repo, so this is the only way to
// build the deferred shape.
func rewriteRecordRootForDeferral(t *testing.T, projectID, newRoot string) {
	t.Helper()
	rewriteProjectRecord(t, projectID, func(record map[string]any) {
		record["root"] = newRoot
		record["checkout_root"] = newRoot
	})
}

// worktreeRecordedProject registers a repo whose main worktree is recorded as
// the project's root while its identity root is the (shared) git dir — the
// linked-worktree shape the deferred-identity paths reason about.
func worktreeRecordedProject(t *testing.T) (worktree string, project config.Project, realID string) {
	t.Helper()
	parent := testguard.CanonicalTempDir(t)
	repoPath := filepath.Join(parent, "repo")
	if err := exec.Command("git", "init", repoPath).Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	for _, args := range [][]string{
		{"-C", repoPath, "config", "user.email", "t@t"},
		{"-C", repoPath, "config", "user.name", "t"},
		{"-C", repoPath, "commit", "--allow-empty", "-m", "init"},
	} {
		if err := exec.Command("git", args...).Run(); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	worktree = filepath.Join(parent, "wt")
	if err := exec.Command("git", "-C", repoPath, "worktree", "add", worktree).Run(); err != nil {
		t.Fatalf("git worktree add: %v", err)
	}
	project = registerTestProject(t, repoPath)
	rewriteRecordRootForDeferral(t, project.ID, worktree)
	return worktree, project, repoID(t, worktree)
}
