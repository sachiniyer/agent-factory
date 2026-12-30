package daemon

// Throwaway, not for commit (#8861 create hold, step 3).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.b.String()
	l.b.Reset()
	return s
}

var holdRE = regexp.MustCompile(`held for (\S+) by daemon\.\(\*Manager\)\.(\S+) \(([^)]+)\)`)

// holdSummary turns the main lock's per-hold log lines into "fn@line: median".
func holdSummary(s string) string {
	byWhere := map[string][]time.Duration{}
	for _, m := range holdRE.FindAllStringSubmatch(s, -1) {
		d, err := time.ParseDuration(m[1])
		if err != nil {
			continue
		}
		byWhere[m[2]+"@"+m[3]] = append(byWhere[m[2]+"@"+m[3]], d)
	}
	var out []string
	for w, ds := range byWhere {
		sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
		if ds[len(ds)-1] < time.Millisecond {
			continue
		}
		out = append(out, fmt.Sprintf("%s n=%d med=%s max=%s", w, len(ds), ds[len(ds)/2], ds[len(ds)-1]))
	}
	sort.Strings(out)
	return strings.Join(out, "\n  ")
}

type createBench struct {
	m       *Manager
	repos   []*config.RepoContext
	rows    [][]session.InstanceData
	bigRaw  []byte
	logs    *lockedBuf
	stubDir string
}

func newCreateBench(b *testing.B, extra func(p int, repoPath string, rows []session.InstanceData) []session.InstanceData) *createBench {
	home := b.TempDir()
	b.Setenv("AGENT_FACTORY_HOME", home)
	b.Setenv("AF_HOME", home)
	cb := &createBench{}
	sizes := []int{4650, 375, 375, 375, 375}
	for p, n := range sizes {
		repoPath := benchGitRepo(b, filepath.Join(b.TempDir(), fmt.Sprintf("project-%d", p)))
		repo, err := config.RepoFromPath(repoPath)
		if err != nil {
			b.Fatalf("RepoFromPath: %v", err)
		}
		rows := benchArchivedRows(repoPath, p, n)
		// One row in ten is a sandbox (hook) session, as on an install that uses them.
		for i := range rows {
			if i%10 == 0 {
				rows[i].BackendType = "remote"
			}
		}
		if extra != nil {
			rows = extra(p, repoPath, rows)
		}
		cb.repos = append(cb.repos, repo)
		cb.rows = append(cb.rows, rows)
		writeBenchRows(b, repo.ID, rows)
	}
	path, _ := config.RepoInstancesPath(cb.repos[0].ID)
	raw, err := os.ReadFile(path)
	if err != nil {
		b.Fatal(err)
	}
	cb.bigRaw = raw
	b.Logf("big instances.json: %.2f MB", float64(len(raw))/1e6)
	m, err := NewManager(config.DefaultConfig())
	if err != nil {
		b.Fatalf("NewManager: %v", err)
	}
	cb.m = m
	b.Logf("restored %d rows", len(m.InstancesSnapshot()))
	cb.logs = &lockedBuf{}
	return cb
}

// restoreBig puts the big file back to its original bytes (outside timing).
func (cb *createBench) restoreBig(b *testing.B) {
	path, _ := config.RepoInstancesPath(cb.repos[0].ID)
	if err := config.AtomicWriteFile(path, cb.bigRaw, 0644); err != nil {
		b.Fatal(err)
	}
}

func createReq(repo *config.RepoContext, hook, base bool, i int) CreateSessionRequest {
	req := CreateSessionRequest{RepoPath: repo.WorkspacePath(), Program: "claude"}
	name := fmt.Sprintf("new-session-%d", i)
	if base {
		req.TitleBase = "new-session"
	} else {
		req.Title = name
	}
	if hook {
		req.ForceRemote = true
	}
	return req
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
