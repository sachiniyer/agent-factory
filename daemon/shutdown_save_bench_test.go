package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// benchArchivedRows is the size of the one project in #8861: about 4,650
// session records, nearly all archived, in a 10.3 MB instances.json.
const benchArchivedRows = 4650

// seedArchivedStore writes one project's instances.json with n archived rows
// shaped like real ones (worktree metadata, two tabs, a prompt; ~2 KB each),
// backed by a real git repository. Most archived worktrees are gone from disk
// and flagged missing; one in a hundred still exists.
func seedArchivedStore(b *testing.B, n int) {
	b.Helper()
	home := b.TempDir()
	b.Setenv("AGENT_FACTORY_HOME", home)
	repo := filepath.Join(b.TempDir(), "project")
	if out, err := exec.Command("git", "init", "-q", "-b", "master", repo).CombinedOutput(); err != nil {
		b.Fatalf("git init: %v: %s", err, out)
	}
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	prompt := strings.Repeat("Fix the flaky test and open a PR against master. ", 12)
	rows := make([]session.InstanceData, 0, n)
	for i := 0; i < n; i++ {
		title := fmt.Sprintf("session-%05d", i)
		wt := filepath.Join(home, "worktrees", title)
		missing := i%100 != 0
		if !missing {
			if err := os.MkdirAll(wt, 0o755); err != nil {
				b.Fatal(err)
			}
		}
		created := base.Add(time.Duration(i) * time.Hour)
		branchByUs := true
		rows = append(rows, session.InstanceData{
			ID:         session.NewInstanceID(),
			Title:      title,
			Path:       repo,
			Branch:     "siyer/" + title,
			Status:     session.Archived,
			Liveness:   session.LiveArchived,
			Program:    "claude --dangerously-skip-permissions",
			Height:     50,
			Width:      200,
			CreatedAt:  created,
			UpdatedAt:  created.Add(2 * time.Hour),
			ArchivedAt: created.Add(2 * time.Hour),
			Prompt:     prompt,
			TmuxName:   "af_" + title,
			Tabs: []session.TabData{
				{ID: session.NewInstanceID(), Name: "Agent", Kind: session.TabKindAgent, TmuxName: "af_" + title,
					Conversation: &session.AgentConversationData{Agent: "claude", ID: session.NewInstanceID(), CapturedAt: created}},
				{ID: session.NewInstanceID(), Name: "Terminal", Kind: session.TabKindShell, TmuxName: "af_" + title + "_t1"},
			},
			Worktree: session.GitWorktreeData{
				RepoPath:          repo,
				WorktreePath:      wt,
				SessionName:       title,
				BranchName:        "siyer/" + title,
				BaseCommitSHA:     "3229d36b0f2a6c1e9d8b7a6f5e4d3c2b1a098765",
				BranchCreatedByUs: &branchByUs,
				Missing:           missing,
			},
			BackendType: string(session.BackendLocal),
		})
	}
	raw, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		b.Fatal(err)
	}
	b.Logf("seeded %d rows, %d bytes", n, len(raw))
	repoID := config.RepoIDFromRoot(repo)
	if err := config.SaveRepoInstances(repoID, raw); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkShutdownSaveArchived measures #8861: the daemon's final save of a
// project with ~4,650 archived rows. Starts no daemon and no tmux.
func BenchmarkShutdownSaveArchived(b *testing.B) {
	seedArchivedStore(b, benchArchivedRows)
	instances, _, _, _, err := refreshDaemonInstances(nil)
	if err != nil {
		b.Fatal(err)
	}
	b.Logf("loaded %d instances", len(instances))
	storage, err := session.NewStorage(config.LoadState(), "")
	if err != nil {
		b.Fatal(err)
	}
	list := daemonInstances(instances)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := storage.SaveInstancesForShutdown(list, nil); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRestoreArchived measures #8861's companion: the start-up load of
// the same store (refreshDaemonInstances, the body of restoreInstances).
func BenchmarkRestoreArchived(b *testing.B) {
	seedArchivedStore(b, benchArchivedRows)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// A start begins with cold caches: nothing parsed, nothing cached.
		refreshRepoFileCache = config.NewRepoInstancesFileCache()
		refreshRowOutcomes = &repoRowsOutcomeCache{entries: make(map[string]repoRowsOutcome)}
		if _, _, _, _, err := refreshDaemonInstances(nil); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRestoreInstancesArchived is the whole warm-up restore step
// (Manager.restoreInstances) over the same store, on a bare manager.
func BenchmarkRestoreInstancesArchived(b *testing.B) {
	seedArchivedStore(b, benchArchivedRows)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		refreshRepoFileCache = config.NewRepoInstancesFileCache()
		refreshRowOutcomes = &repoRowsOutcomeCache{entries: make(map[string]repoRowsOutcome)}
		m := newBareManagerForSweep()
		if err := m.restoreInstances(); err != nil {
			b.Fatal(err)
		}
	}
}
