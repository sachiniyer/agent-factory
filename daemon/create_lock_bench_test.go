package daemon

// Throwaway, not for commit (#8861 step 2).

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

	golog "log"

	"github.com/sachiniyer/agent-factory/config"
	aflog "github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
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

func newCreateBench(b *testing.B) *createBench {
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

// BenchmarkCreateLockParts measures every part of the two m.mu sections of a
// create. Run by name only, with a stub tmux first on PATH.
func BenchmarkCreateLockParts(b *testing.B) {
	if p, _ := exec.LookPath("tmux"); p == "" || !strings.Contains(p, "stub") {
		b.Fatalf("tmux on PATH is %q, want a stub", p)
	}
	cb := newCreateBench(b)
	m := cb.m
	big := cb.repos[0]
	small := cb.repos[1]
	prevBackend := backendKindForCreate
	b.Cleanup(func() { backendKindForCreate = prevBackend })

	// The whole reservation, with each m.mu hold read from the main lock's own
	// record (slow threshold 1 ns, log captured).
	whole := func(name string, repo *config.RepoContext, hook, base, changeFirst bool) {
		b.Run(name, func(b *testing.B) {
			if hook {
				backendKindForCreate = func(session.InstanceOptions, string) (session.BackendKind, error) {
					return session.BackendHook, nil
				}
			} else {
				backendKindForCreate = prevBackend
			}
			prevW := aflog.WarningLog
			aflog.WarningLog = golog.New(cb.logs, "", 0)
			m.mu.slowAfter = time.Nanosecond
			defer func() { aflog.WarningLog = prevW; m.mu.slowAfter = 0 }()
			cb.logs.take()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if changeFirst {
					b.StopTimer()
					cb.rows[0][0].UpdatedAt = time.Unix(int64(1_700_000_000+i), 0).UTC()
					writeBenchRows(b, big.ID, cb.rows[0])
					time.Sleep(20 * time.Millisecond)
					cb.logs.take()
					b.StartTimer()
				}
				_, title, release, _, err := m.reserveCreateWithWorktreeAdmission(createReq(repo, hook, base, i), true, reserveUnsampledDeleteSeq, nil)
				if err != nil {
					b.Fatalf("reserve: %v", err)
				}
				_ = title
				release()
			}
			b.StopTimer()
			b.Logf("holds:\n  %s", holdSummary(cb.logs.take()))
		})
	}
	whole("reserve_hook_title_big", big, true, false, false)
	whole("reserve_hook_base_big", big, true, true, false)
	whole("reserve_local_title_big", big, false, false, false)
	whole("reserve_local_base_big", big, false, true, false)
	whole("reserve_hook_title_small", small, true, false, false)
	whole("reserve_local_title_small", small, false, false, false)
	whole("reserve_hook_title_big_after_write", big, true, false, true)
	whole("reserve_local_title_big_after_write", big, false, false, true)
	backendKindForCreate = prevBackend

	// The pre-lock parts.
	b.Run("prelock_repoFromPathForCreate", func(b *testing.B) {
		for b.Loop() {
			if _, err := repoFromPathForCreate(big.WorkspacePath()); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("prelock_createBackendKind_local", func(b *testing.B) {
		for b.Loop() {
			if _, err := createBackendKind(createReq(big, false, false, 0), big.WorkspacePath()); err != nil {
				b.Fatal(err)
			}
		}
	})

	// Parts under the lock, unchanged disk.
	part := func(name string, f func(b *testing.B)) {
		b.Run(name, func(b *testing.B) {
			m.mu.Lock()
			defer m.mu.Unlock()
			b.ReportAllocs()
			f(b)
		})
	}
	part("part_refreshLocked_unchanged", func(b *testing.B) {
		for b.Loop() {
			if err := m.refreshLocked(); err != nil {
				b.Fatal(err)
			}
		}
	})
	part("part_loadRepoInstanceData_big", func(b *testing.B) {
		for b.Loop() {
			if _, err := loadRepoInstanceData(big.ID); err != nil {
				b.Fatal(err)
			}
		}
	})
	part("part_loadRepoInstanceData_small", func(b *testing.B) {
		for b.Loop() {
			if _, err := loadRepoInstanceData(small.ID); err != nil {
				b.Fatal(err)
			}
		}
	})
	disk, err := loadRepoInstanceData(big.ID)
	if err != nil {
		b.Fatal(err)
	}
	root := big.IdentityPath()
	ws := big.WorkspacePath()
	for _, ns := range []struct {
		name string
		ns   runtimeNameNamespace
	}{{"hook", runtimeNamespaceRemoteHook}, {"local", runtimeNamespaceLocalTmux}} {
		ns := ns
		part("part_nextAvailableTitleLocked_"+ns.name, func(b *testing.B) {
			for b.Loop() {
				if _, err := m.nextAvailableTitleLocked(big.ID, root, "new-session", "claude", ns.ns, disk, false); err != nil {
					b.Fatal(err)
				}
			}
		})
		part("part_refuseNonReusableTitleConflictLocked_"+ns.name, func(b *testing.B) {
			for b.Loop() {
				if err := m.refuseNonReusableTitleConflictLocked(big.ID, root, "new-session-x", ns.ns, disk); err != nil {
					b.Fatal(err)
				}
			}
		})
		part("part_refuseLiveHeldBranchLocked_"+ns.name, func(b *testing.B) {
			for b.Loop() {
				if err := m.refuseLiveHeldBranchLocked(root, ws, "new-session-x", ns.ns, false, disk); err != nil {
					b.Fatal(err)
				}
			}
		})
		part("part_refuseHeldBranchReuseLocked_"+ns.name, func(b *testing.B) {
			for b.Loop() {
				if err := m.refuseHeldBranchReuseLocked(big.ID, root, "new-session-x", ns.ns, false, disk); err != nil {
					b.Fatal(err)
				}
			}
		})
		part("part_refuseUnclaimableTitleReuseLocked_"+ns.name, func(b *testing.B) {
			for b.Loop() {
				if err := m.refuseUnclaimableTitleReuseLocked(big.ID, root, "new-session-x", "claude", ns.ns, disk, false, ws); err != nil {
					b.Fatal(err)
				}
			}
		})
		part("part_renameArchivedForReuseLocked_"+ns.name, func(b *testing.B) {
			for b.Loop() {
				d := disk
				if _, err := m.renameArchivedForReuseLocked(big.ID, root, "new-session-x", "claude", ns.ns, &d); err != nil {
					b.Fatal(err)
				}
			}
		})
		part("part_validateTitleAvailableLocked_"+ns.name, func(b *testing.B) {
			for b.Loop() {
				if err := m.validateTitleAvailableLocked(big.ID, root, "new-session-x", "claude", ns.ns, disk, false, ws); err != nil {
					b.Fatal(err)
				}
			}
		})
		part("part_findTitleRecordConflictLocked_"+ns.name, func(b *testing.B) {
			for b.Loop() {
				if err := m.findTitleRecordConflictLocked(big.ID, root, "new-session-x", ns.ns, disk); err != nil {
					b.Fatal(err)
				}
			}
		})
		part("part_validateTitleNamespacesLocked_"+ns.name, func(b *testing.B) {
			for b.Loop() {
				if err := m.validateTitleNamespacesLocked(big.ID, root, "new-session-x", "claude", ns.ns, disk, nil, false); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	// Sub-parts of validateTitleNamespacesLocked.
	part("sub_hook_ToInstanceData_all", func(b *testing.B) {
		for b.Loop() {
			n := 0
			for _, inst := range m.instances {
				if inst.ToInstanceData().IsRemoteHook() {
					n++
				}
			}
		}
	})
	part("sub_hookSlugOwnerInOtherRepos_from_big", func(b *testing.B) {
		for b.Loop() {
			if _, _, err := hookSlugOwnerInOtherRepos("new-session-x", big.ID); err != nil {
				b.Fatal(err)
			}
		}
	})
	part("sub_hookSlugOwnerInOtherRepos_from_small", func(b *testing.B) {
		for b.Loop() {
			if _, _, err := hookSlugOwnerInOtherRepos("new-session-x", small.ID); err != nil {
				b.Fatal(err)
			}
		}
	})
	part("sub_validateArchiveTitleLocked", func(b *testing.B) {
		for b.Loop() {
			if err := m.validateArchiveTitleLocked(big.ID, "new-session-x", disk, nil, false); err != nil {
				b.Fatal(err)
			}
		}
	})
	part("sub_tmux_ProbeSession_stub", func(b *testing.B) {
		for b.Loop() {
			tmux.NewTmuxSessionForRepo("new-session-x", root, "claude").ProbeSession()
		}
	})
	part("sub_worktreeHeldBranchesLocked", func(b *testing.B) {
		for b.Loop() {
			m.worktreeHeldBranchesLocked(root, false)
		}
	})
	part("sub_titleClaimsLocked_local", func(b *testing.B) {
		for b.Loop() {
			m.titleClaimsLocked(big.ID, root, true, disk)
		}
	})

	// Prototypes of the proposed reuse (bench only).
	if err := m.RefreshInstances(); err != nil {
		b.Fatal(err)
	}
	part("proto_loadRepoInstanceData_via_poll_cache_big", func(b *testing.B) {
		raws, sigs, _, err := loadInstancesForReaders()
		if err != nil {
			b.Fatal(err)
		}
		before := freshInstanceRowDecodes.Load()
		for b.Loop() {
			var rows []session.InstanceData
			if err := decodeInstanceRows(big.ID, raws[big.ID], sigs[big.ID], func(r session.InstanceData) { rows = append(rows, r) }); err != nil {
				b.Fatal(err)
			}
		}
		b.Logf("fresh decodes: %d", freshInstanceRowDecodes.Load()-before)
	})
	protoHook := func(b *testing.B, own string) {
		before := freshInstanceRowDecodes.Load()
		for b.Loop() {
			raws, sigs, _, err := loadInstancesForReaders()
			if err != nil {
				b.Fatal(err)
			}
			for rid, raw := range raws {
				if rid == own {
					continue
				}
				_ = decodeInstanceRows(rid, raw, sigs[rid], func(r session.InstanceData) {
					if r.IsRemoteHook() && session.Slugify(r.Title) == "new-session-x" {
						b.Fatal("unexpected owner")
					}
				})
			}
		}
		b.Logf("fresh decodes: %d", freshInstanceRowDecodes.Load()-before)
	}
	part("proto_hookSlugOwner_via_poll_cache_from_big", func(b *testing.B) { protoHook(b, big.ID) })
	part("proto_hookSlugOwner_via_poll_cache_from_small", func(b *testing.B) { protoHook(b, small.ID) })
	part("commit_persistInstanceData_big_row_path", func(b *testing.B) {
		row := cb.rows[0][1]
		for i := 0; b.Loop(); i++ {
			row.UpdatedAt = time.Unix(int64(1_800_000_000+i), 0).UTC()
			if err := persistInstanceData(big.ID, row); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		cb.restoreBig(b)
	})

	// The commit step.
	part("commit_appendInstanceData_big", func(b *testing.B) {
		row := cb.rows[0][1]
		row.Status = session.Running
		row.Liveness = session.LiveRunning
		for i := 0; b.Loop(); i++ {
			b.StopTimer()
			cb.restoreBig(b)
			row.Title = fmt.Sprintf("commit-%d", i)
			row.ID = fmt.Sprintf("commit-id-%d", i)
			b.StartTimer()
			if err := appendInstanceData(big.ID, row); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		cb.restoreBig(b)
	})
	part("commit_appendInstanceData_small", func(b *testing.B) {
		row := cb.rows[1][1]
		path, _ := config.RepoInstancesPath(small.ID)
		orig, _ := os.ReadFile(path)
		for i := 0; b.Loop(); i++ {
			b.StopTimer()
			_ = config.AtomicWriteFile(path, orig, 0644)
			row.Title = fmt.Sprintf("commit-%d", i)
			row.ID = fmt.Sprintf("commit-id-%d", i)
			b.StartTimer()
			if err := appendInstanceData(small.ID, row); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		_ = config.AtomicWriteFile(path, orig, 0644)
	})
	part("commit_noteTreeRowsLocked", func(b *testing.B) {
		for b.Loop() {
			m.noteTreeRowsLocked()
		}
	})
	part("commit_append_parts_LoadRepoInstances_big", func(b *testing.B) {
		for b.Loop() {
			if _, err := config.LoadRepoInstances(big.ID); err != nil {
				b.Fatal(err)
			}
		}
	})
	part("commit_append_parts_unmarshal_marshalIndent_big", func(b *testing.B) {
		raw, _ := config.LoadRepoInstances(big.ID)
		for b.Loop() {
			var rows []session.InstanceData
			if err := json.Unmarshal(raw, &rows); err != nil {
				b.Fatal(err)
			}
			if _, err := json.MarshalIndent(rows, "", "  "); err != nil {
				b.Fatal(err)
			}
		}
	})
	part("commit_append_parts_SaveRepoInstances_big", func(b *testing.B) {
		raw, _ := config.LoadRepoInstances(big.ID)
		var rows []session.InstanceData
		_ = json.Unmarshal(raw, &rows)
		out, _ := json.MarshalIndent(rows, "", "  ")
		for b.Loop() {
			if err := config.SaveRepoInstances(big.ID, out); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		cb.restoreBig(b)
	})
	// The refresh right after a create's own append (the next lock holder pays it).
	b.Run("refresh_after_own_append", func(b *testing.B) {
		row := cb.rows[0][1]
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			cb.restoreBig(b)
			time.Sleep(20 * time.Millisecond)
			_ = m.RefreshInstances()
			row.Title = fmt.Sprintf("commit-r-%d", i)
			row.ID = fmt.Sprintf("commit-r-id-%d", i)
			if err := appendInstanceData(big.ID, row); err != nil {
				b.Fatal(err)
			}
			time.Sleep(20 * time.Millisecond)
			b.StartTimer()
			if err := m.RefreshInstances(); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		cb.restoreBig(b)
		_ = m.RefreshInstances()
	})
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
