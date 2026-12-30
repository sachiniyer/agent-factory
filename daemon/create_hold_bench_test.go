package daemon

// Throwaway, not for commit (#8861 create hold, step 3).

import (
	"fmt"
	golog "log"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	aflog "github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

var reuseSiblings = []int{0, 3, 10}

const reuseTargets = 40

func reuseTitle(k, i int) string { return fmt.Sprintf("reuse-%d-%03d", k, i) }

func siblingTitle(base string, n int) string {
	if n == 1 {
		return base + " (archived)"
	}
	return fmt.Sprintf("%s (archived %d)", base, n)
}

// addReuseRows plants, in the big project, archived rows a create can reuse
// by name: for each k, reuseTargets titles each with k "(archived N)" siblings.
func addReuseRows(p int, repoPath string, rows []session.InstanceData) []session.InstanceData {
	if p != 0 {
		return rows
	}
	proto := rows[1]
	n := 0
	add := func(title string) {
		r := proto
		r.ID = fmt.Sprintf("reuse-id-%06d-0123456789abcdef", n)
		n++
		r.Title = title
		r.Branch = "af/" + title
		r.Worktree.SessionName = title
		r.Worktree.BranchName = "af/" + title
		r.Worktree.WorktreePath = repoPath + "/../archives/" + strings.ReplaceAll(title, " ", "_")
		r.Tabs = nil
		rows = append(rows, r)
	}
	add("oldtask")
	for n := 2; n <= 1169; n++ {
		add(fmt.Sprintf("oldtask-%d", n))
	}
	for _, k := range reuseSiblings {
		for i := 0; i < reuseTargets; i++ {
			add(reuseTitle(k, i))
			for s := 1; s <= k; s++ {
				add(siblingTitle(reuseTitle(k, i), s))
			}
		}
	}
	return rows
}

// BenchmarkCreateHold measures m.mu's hold in reserveCreateWithWorktreeAdmission
// for the ordinary and the rare cases. Run by name only, stub tmux on PATH.
func BenchmarkCreateHold(b *testing.B) {
	if p, _ := exec.LookPath("tmux"); p == "" || !strings.Contains(p, "stub") {
		b.Fatalf("tmux on PATH is %q, want a stub", p)
	}
	cb := newCreateBench(b, addReuseRows)
	m := cb.m
	big := cb.repos[0]
	prevBackend := backendKindForCreate
	prevHeld := branchesHeldByWorktrees
	prevPersist := reuseArchivedRenamePersist
	b.Cleanup(func() {
		backendKindForCreate = prevBackend
		branchesHeldByWorktrees = prevHeld
		reuseArchivedRenamePersist = prevPersist
	})
	var gitN, gitNs, persistNs atomic.Int64
	branchesHeldByWorktrees = func(repo string) (map[string][]string, error) {
		t := time.Now()
		defer func() { gitN.Add(1); gitNs.Add(int64(time.Since(t))) }()
		return prevHeld(repo)
	}
	reuseArchivedRenamePersist = func(repoID, old string, d session.InstanceData) error {
		t := time.Now()
		defer func() { persistNs.Add(int64(time.Since(t))) }()
		return prevPersist(repoID, old, d)
	}
	used := map[int]int{}

	whole := func(name string, hook bool, title func(i int) string, changeFirst bool, base ...string) {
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
			gitN.Store(0)
			gitNs.Store(0)
			persistNs.Store(0)
			decodes0 := freshInstanceRowDecodes.Load()
			var ms0 runtime.MemStats
			runtime.ReadMemStats(&ms0)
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
				req := CreateSessionRequest{RepoPath: big.WorkspacePath(), Program: "claude", ForceRemote: hook}
				if len(base) > 0 {
					req.TitleBase = base[0]
					req.TaskID = "task-bench"
					req.MaxConcurrentRuns = 1
				} else {
					req.Title = title(i)
				}
				_, _, release, renamed, err := m.reserveCreateWithWorktreeAdmission(req, true, reserveUnsampledDeleteSeq, nil)
				if err != nil {
					b.Fatalf("reserve %q: %v", req.Title, err)
				}
				_ = renamed
				release()
			}
			b.StopTimer()
			var ms1 runtime.MemStats
			runtime.ReadMemStats(&ms1)
			b.Logf("GCs/op=%.1f GC pause ms/op=%.2f", float64(ms1.NumGC-ms0.NumGC)/float64(b.N), float64(ms1.PauseTotalNs-ms0.PauseTotalNs)/1e6/float64(b.N))
			b.Logf("git worktree-list calls/op=%.1f ms/op=%.2f; rename persist ms/op=%.1f; fresh decodes=%d",
				float64(gitN.Load())/float64(b.N), float64(gitNs.Load())/1e6/float64(b.N),
				float64(persistNs.Load())/1e6/float64(b.N), freshInstanceRowDecodes.Load()-decodes0)
			b.Logf("holds:\n  %s", holdSummary(cb.logs.take()))
		})
	}
	fresh := 0
	whole("local_fresh_title", false, func(int) string { fresh++; return fmt.Sprintf("fresh-%d", fresh) }, false)
	whole("hook_fresh_title", true, func(int) string { fresh++; return fmt.Sprintf("fresh-%d", fresh) }, false)
	whole("task_base_no_siblings", false, nil, false, "nightly-task")
	whole("task_base_1168_siblings", false, nil, false, "oldtask")
	whole("task_base_no_siblings_after_write", false, nil, true, "nightly-task")
	whole("local_fresh_title_after_write", false, func(int) string { fresh++; return fmt.Sprintf("fresh-%d", fresh) }, true)
	for _, k := range reuseSiblings {
		k := k
		whole(fmt.Sprintf("local_reuse_archived_siblings_%d", k), false, func(int) string {
			i := used[k]
			used[k]++
			if i >= reuseTargets {
				b.Fatalf("out of reuse targets; run with -benchtime<=%dx", reuseTargets/2)
			}
			return reuseTitle(k, i)
		}, false)
	}
	b.Run("refresh_after_reuse", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			k := 10
			t := reuseTitle(k, used[k])
			used[k]++
			req := CreateSessionRequest{RepoPath: big.WorkspacePath(), Program: "claude", Title: t}
			_, _, release, _, err := m.reserveCreateWithWorktreeAdmission(req, true, reserveUnsampledDeleteSeq, nil)
			if err != nil {
				b.Fatal(err)
			}
			release()
			time.Sleep(20 * time.Millisecond)
			d0 := freshInstanceRowDecodes.Load()
			h0 := refreshRowOutcomes.hitsTotal()
			b.StartTimer()
			if err := m.RefreshInstances(); err != nil {
				b.Fatal(err)
			}
			b.StopTimer()
			b.Logf("outcome hits=%d fresh decodes=%d", refreshRowOutcomes.hitsTotal()-h0, freshInstanceRowDecodes.Load()-d0)
		}
	})
	backendKindForCreate = prevBackend

	// Read-only parts for a reuse title, under the lock.
	if err := m.RefreshInstances(); err != nil {
		b.Fatal(err)
	}
	root := big.IdentityPath()
	ws := big.WorkspacePath()
	for _, k := range reuseSiblings {
		k := k
		t := reuseTitle(k, reuseTargets-1)
		part := func(name string, f func(disk []session.InstanceData)) {
			b.Run(fmt.Sprintf("part_k%d_%s", k, name), func(b *testing.B) {
				m.mu.Lock()
				defer m.mu.Unlock()
				disk, err := repoRowsViaPoll(big.ID)
				if err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					f(disk)
				}
			})
		}
		part("refreshLocked", func([]session.InstanceData) { _ = m.refreshLocked() })
		part("repoRowsViaPoll", func([]session.InstanceData) { _, _ = repoRowsViaPoll(big.ID) })
		part("findArchivedOnlyCollision", func(d []session.InstanceData) {
			if a, _, err := m.findArchivedOnlyCollisionLocked(big.ID, root, t, runtimeNamespaceLocalTmux, d); err != nil || a == nil {
				b.Fatalf("collision: %v %v", a, err)
			}
		})
		part("refuseNonReusable", func(d []session.InstanceData) {
			_ = m.refuseNonReusableTitleConflictLocked(big.ID, root, t, runtimeNamespaceLocalTmux, d)
		})
		part("refuseLiveHeldBranch", func(d []session.InstanceData) {
			_ = m.refuseLiveHeldBranchLocked(root, ws, t, runtimeNamespaceLocalTmux, false, d)
		})
		part("refuseHeldBranchReuse", func(d []session.InstanceData) {
			_ = m.refuseHeldBranchReuseLocked(big.ID, root, t, runtimeNamespaceLocalTmux, false, d)
		})
		part("refuseUnclaimable", func(d []session.InstanceData) {
			_ = m.refuseUnclaimableTitleReuseLocked(big.ID, root, t, "claude", runtimeNamespaceLocalTmux, d, false, ws)
		})
		part("uniqueArchivedTitle", func(d []session.InstanceData) {
			if _, err := m.uniqueArchivedTitleLocked(big.ID, root, t, "claude", runtimeNamespaceLocalTmux, d); err != nil {
				b.Fatal(err)
			}
		})
		part("validateTitleAvailable_one_rung", func(d []session.InstanceData) {
			_ = m.validateTitleAvailableLocked(big.ID, root, siblingTitle(t, k+1), "claude", runtimeNamespaceLocalTmux, d, false)
		})
		part("validateTitleAvailable_new_title", func(d []session.InstanceData) {
			_ = m.validateTitleAvailableLocked(big.ID, root, "brand-new", "claude", runtimeNamespaceLocalTmux, d, false, ws)
		})
	}
	_ = config.DefaultConfig
}
