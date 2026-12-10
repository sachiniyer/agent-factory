package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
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

func clearRecordedRepoID(t *testing.T, projectID string) {
	t.Helper()
	rewriteProjectRecord(t, projectID, func(record map[string]any) {
		delete(record, "repo_id")
		record["schema_version"] = 1
	})
}
