package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
)

const testPAT = "ghp_" + "0123456789abcdefghijABCDEFGHIJ012345"

// A run reports itself running with the running entry's last output, and once
// it ends, not running with one note per failed entry (#5571 W2.6). This is
// what an off-box agent-server hands the daemon in place of a log on the host.
func TestHookRunStatusReportsRunningOutputAndFailures(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	release := filepath.Join(t.TempDir(), "release")
	repoPath := filepath.Join(t.TempDir(), "repo")
	writeLegacyRepoConfig(t, config.RepoIDFromRoot(repoPath), &config.RepoConfig{
		PostWorktreeCommands: []string{
			fmt.Sprintf("echo installing deps; while [ ! -e %q ]; do sleep 0.05; done", release),
			"echo token " + testPAT + "; echo linker said no; exit 3",
		},
	})
	g := &GitWorktree{repoPath: repoPath, worktreePath: t.TempDir(), hooksCtx: context.Background()}

	if st := g.HookRunStatus(); st.Running || !st.StartedAt.IsZero() {
		t.Fatalf("status before any run = %+v, want not running and no start", st)
	}
	before := time.Now()
	done := g.runHooks()

	deadline := time.Now().Add(10 * time.Second)
	var st HookRunStatus
	for {
		st = g.HookRunStatus()
		if len(st.Output) > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !st.Running || st.StartedAt.Before(before) {
		t.Fatalf("status while the first entry runs = %+v, want running since the run started", st)
	}
	if strings.Join(st.Output, "\n") != "installing deps" {
		t.Fatalf("running output = %q, want the running entry's last line", st.Output)
	}

	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("hook run did not finish")
	}
	// The status flips on its own goroutine after done closes.
	for deadline = time.Now().Add(5 * time.Second); g.HookRunStatus().Running && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	st = g.HookRunStatus()
	if st.Running || len(st.Output) != 0 {
		t.Fatalf("status after the run = %+v, want not running and no output", st)
	}
	if len(st.Failed) != 1 {
		t.Fatalf("failures = %q, want exactly the second entry", st.Failed)
	}
	note := st.Failed[0]
	for _, want := range []string{HookFailedNotePrefix, "exit status 3", "full output: ", "| linker said no", "[redacted-secret]"} {
		if !strings.Contains(note, want) {
			t.Fatalf("failure note %q lacks %q", note, want)
		}
	}
	if strings.Contains(note, testPAT) {
		t.Fatalf("failure note %q carries the credential the hook printed; it must be redacted before it leaves the sandbox", note)
	}
	if strings.Contains(note, "; ") || strings.Contains(note, "\n") {
		t.Fatalf("failure note %q must be one line without the row's note separator", note)
	}
}

// A run with nothing to do never reads as running.
func TestHookRunStatusNoCommandsNeverRunning(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	g := &GitWorktree{repoPath: filepath.Join(t.TempDir(), "repo"), worktreePath: t.TempDir(), hooksCtx: context.Background()}
	<-g.runHooks()
	if st := g.HookRunStatus(); st.Running {
		t.Fatalf("status of an empty run = %+v, want not running", st)
	}
}

// A rebuild joins the previous runner but not its status tracker, so that
// tracker's finish can land after the next run's begin. It must leave the
// next run reading as running (#8721).
func TestHookRunStatusLateFinishLeavesTheNextRunRunning(t *testing.T) {
	var s hookRunStatus
	first := s.begin()
	s.begin()
	s.entryStarted("/tmp/second-run.log")
	ended := make(chan struct{})
	close(ended)
	s.track(first, ended) // a closed channel finishes on this goroutine

	if !s.running || s.outputLog != "/tmp/second-run.log" {
		t.Fatalf("after the first run's late finish: running=%v outputLog=%q, want the second run still running with its log", s.running, s.outputLog)
	}
}
