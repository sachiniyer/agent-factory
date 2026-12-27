package daemon

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// BenchmarkMainLockRefresh measures how long the poll's refresh holds m.mu on a
// home shaped like #8861's: about 6,100 archived rows, 4,650 of them in one
// project. RefreshInstances holds m.mu for its whole run, so its time per call
// is the time the lock is held. Run by name only; it adds nothing to a test run.
//
//	go test ./daemon/ -run '^$' -bench '^BenchmarkMainLockRefresh$'
func BenchmarkMainLockRefresh(b *testing.B) {
	home := b.TempDir()
	b.Setenv("AGENT_FACTORY_HOME", home)
	b.Setenv("AF_HOME", home)

	// One large project and four small ones, every row archived.
	sizes := []int{4650, 363, 363, 362, 362}
	repoIDs := make([]string, len(sizes))
	rowsByRepo := make([][]session.InstanceData, len(sizes))
	for p, n := range sizes {
		repoPath := benchGitRepo(b, filepath.Join(b.TempDir(), fmt.Sprintf("project-%d", p)))
		repo, err := config.RepoFromPath(repoPath)
		if err != nil {
			b.Fatalf("RepoFromPath: %v", err)
		}
		repoIDs[p] = repo.ID
		rowsByRepo[p] = benchArchivedRows(repoPath, p, n)
		writeBenchRows(b, repo.ID, rowsByRepo[p])
	}

	m, err := NewManager(config.DefaultConfig())
	if err != nil {
		b.Fatalf("NewManager: %v", err)
	}
	total := 0
	for _, n := range sizes {
		total += n
	}
	if got := len(m.InstancesSnapshot()); got != total {
		b.Fatalf("restored %d rows, want %d", got, total)
	}
	big, bigRows := repoIDs[0], rowsByRepo[0]

	// Nothing on disk changed since the last pass.
	b.Run("unchanged", func(b *testing.B) {
		benchRefresh(b, m, nil)
	})
	// Another process rewrote the big project's file (one row changed), so
	// its signature differs and the whole file is read and decoded again.
	b.Run("changed_by_another_writer", func(b *testing.B) {
		benchRefresh(b, m, func(i int) {
			bigRows[0].UpdatedAt = time.Unix(int64(1_700_000_000+i), 0).UTC()
			writeBenchRows(b, big, bigRows)
		})
	})
	// The daemon itself rewrote one row in place (#6976): the outcome cache
	// carries its rows across the write.
	b.Run("changed_by_own_row_write", func(b *testing.B) {
		benchRefresh(b, m, func(i int) {
			row := bigRows[1]
			row.UpdatedAt = time.Unix(int64(1_700_000_000+i), 0).UTC()
			if err := persistInstanceData(big, row); err != nil {
				b.Fatalf("persistInstanceData: %v", err)
			}
			// The poll runs a second later, past the cache's racy window.
			time.Sleep(20 * time.Millisecond)
		})
	})
	// The same write, read by a pass inside the 10 ms racy window.
	b.Run("changed_by_own_row_write_racy", func(b *testing.B) {
		benchRefresh(b, m, func(i int) {
			row := bigRows[2]
			row.UpdatedAt = time.Unix(int64(1_700_000_000+i), 0).UTC()
			if err := persistInstanceData(big, row); err != nil {
				b.Fatalf("persistInstanceData: %v", err)
			}
		})
	})

	// The parts of refreshLocked, each over the restored map, unchanged disk.
	b.Run("part_refreshDaemonInstances", func(b *testing.B) {
		m.mu.Lock()
		defer m.mu.Unlock()
		b.ReportAllocs()
		for b.Loop() {
			if _, _, _, _, err := refreshDaemonInstances(m.instances); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("part_persistLoadRuntimeReplacements", func(b *testing.B) {
		m.mu.Lock()
		defer m.mu.Unlock()
		b.ReportAllocs()
		for b.Loop() {
			persistLoadRuntimeReplacements(m.instances)
		}
	})
	b.Run("part_attachCredentialsToAll", func(b *testing.B) {
		m.mu.Lock()
		defer m.mu.Unlock()
		b.ReportAllocs()
		for b.Loop() {
			m.attachCredentialsToAll(m.instances)
		}
	})
	b.Run("part_armOwedTaskLifecyclesLocked", func(b *testing.B) {
		m.mu.Lock()
		defer m.mu.Unlock()
		b.ReportAllocs()
		for b.Loop() {
			m.armOwedTaskLifecyclesLocked()
		}
	})
	b.Run("part_InstancesSnapshot", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			m.InstancesSnapshot()
		}
	})
}

func benchRefresh(b *testing.B, m *Manager, before func(i int)) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if before != nil {
			b.StopTimer()
			before(i)
			b.StartTimer()
		}
		if err := m.RefreshInstances(); err != nil {
			b.Fatal(err)
		}
	}
}

// benchGitRepo makes a one-commit repository at dir.
func benchGitRepo(b *testing.B, dir string) string {
	b.Helper()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main", dir},
		{"-C", dir, "-c", "user.name=bench", "-c", "user.email=bench@example.invalid", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			b.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		b.Fatal(err)
	}
	return real
}

// benchArchivedRows makes n made-up archived rows of about 2 KB each: worktree
// metadata, a prompt, an agent tab with a conversation and a shell tab. Their
// worktrees do not exist, as for most archives.
func benchArchivedRows(repoPath string, project, n int) []session.InstanceData {
	rows := make([]session.InstanceData, n)
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for i := range rows {
		title := fmt.Sprintf("p%d-archived-%05d", project, i)
		at := base.Add(time.Duration(i) * time.Hour)
		rows[i] = session.InstanceData{
			ID:         fmt.Sprintf("bench-%d-%05d-%s", project, i, "0123456789abcdef"),
			Title:      title,
			Path:       repoPath,
			Branch:     "af/" + title,
			Status:     session.Archived,
			Liveness:   session.LiveArchived,
			Program:    "claude",
			CreatedAt:  at.Add(-time.Hour),
			UpdatedAt:  at,
			ArchivedAt: at,
			Prompt:     "Fix the flaky test in the scheduler package and open a pull request against master; keep the change small and explain the root cause in the description.",
			Worktree: session.GitWorktreeData{
				RepoPath:      repoPath,
				WorktreePath:  filepath.Join(repoPath, "..", "archives", title),
				SessionName:   title,
				BranchName:    "af/" + title,
				BaseCommitSHA: "0123456789abcdef0123456789abcdef01234567",
			},
			Tabs: []session.TabData{
				{ID: "tab-agent-" + title, Name: "agent", Kind: session.TabKindAgent, Command: "claude",
					Conversation: &session.AgentConversationData{Agent: "claude", CaptureKind: "hook", ID: "conv-" + title + "-0123456789abcdef0123456789"}},
				{ID: "tab-shell-" + title, Name: "shell", Kind: session.TabKindShell, Command: "/bin/bash"},
			},
		}
	}
	return rows
}

func writeBenchRows(b *testing.B, repoID string, rows []session.InstanceData) {
	b.Helper()
	raw, err := json.Marshal(rows)
	if err != nil {
		b.Fatal(err)
	}
	if err := config.SaveRepoInstances(repoID, raw); err != nil {
		b.Fatal(err)
	}
}
