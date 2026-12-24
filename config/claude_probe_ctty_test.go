package config

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/creack/pty"
)

const claudeProbeHelperEnv = "AF_CLAUDE_PROBE_HELPER"

// TestClaudeProbeHelperProcess is the child half of
// TestClaudeProbeDoesNotStallOnControllingTerminal: it runs the real probe and
// reports how long it took. It does nothing unless the parent launched it.
func TestClaudeProbeHelperProcess(t *testing.T) {
	if os.Getenv(claudeProbeHelperEnv) != "1" {
		t.Skip("helper process for TestClaudeProbeDoesNotStallOnControllingTerminal")
	}
	start := time.Now()
	_, _ = probeClaudeCommand() // not-found is fine; only the elapsed time matters
	fmt.Printf("PROBE_ELAPSED_MS=%d\n", time.Since(start).Milliseconds())
}

// TestClaudeProbeDoesNotStallOnControllingTerminal pins #6396. `af` runs from a
// terminal, so the probe's `bash -i -c "type claude"` is a candidate for job
// control on af's controlling terminal. Left in a background process group it was
// stopped and only returned when the probe's 5s deadline killed it, delaying every
// launch by 5s before the TUI drew a frame. The helper runs under a real pty (a
// controlling terminal) and must finish well inside that deadline.
func TestClaudeProbeDoesNotStallOnControllingTerminal(t *testing.T) {
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("needs /bin/bash")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestClaudeProbeHelperProcess$", "-test.v")
	home := t.TempDir() // no rc file, and no claude on PATH below
	// The child is this package's test binary, so its TestMain runs
	// testguard.SandboxHome, which asks `go env` for every Go toolchain
	// setting the environment leaves unset. Run with this HOME, that go
	// command wrote telemetry under it from a process that outlived the
	// command, and TempDir's cleanup failed on the late write (master run
	// 51652060066). The parent's own SandboxHome has pinned all four, so pass
	// them on and the child starts no go at all. A `go` first on the child's
	// PATH records any start, so that stays true on a box with go in /usr/bin.
	fakeGoDir := t.TempDir()
	goStarted := filepath.Join(fakeGoDir, "started")
	if err := os.WriteFile(filepath.Join(fakeGoDir, "go"), []byte("#!/bin/sh\ntouch "+goStarted+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd.Env = []string{
		claudeProbeHelperEnv + "=1",
		"SHELL=/bin/bash",
		"HOME=" + home,
		"PATH=" + fakeGoDir + ":/usr/bin:/bin",
	}
	for _, name := range []string{"GOENV", "GOCACHE", "GOMODCACHE", "GOPATH"} {
		cmd.Env = append(cmd.Env, name+"="+os.Getenv(name))
	}
	ptmx, err := pty.Start(cmd) // child gets ptmx's slave as its controlling terminal
	if err != nil {
		t.Skipf("cannot allocate a pty here: %v", err)
	}
	defer ptmx.Close()
	out, _ := io.ReadAll(ptmx) // EIO at child exit is expected on Linux
	_ = cmd.Wait()

	if _, err := os.Stat(goStarted); err == nil {
		t.Fatal("the helper started go under the temp HOME: a Go toolchain setting was not passed on")
	}

	m := regexp.MustCompile(`PROBE_ELAPSED_MS=(\d+)`).FindSubmatch(out)
	if m == nil {
		t.Fatalf("helper did not report an elapsed time; output:\n%s", out)
	}
	ms, _ := strconv.Atoi(string(m[1]))
	t.Logf("probe under a controlling terminal: %dms", ms)
	if limit := 3000; ms >= limit {
		t.Fatalf("claude probe took %dms under a controlling terminal (limit %dms): bash -i is stopping on job control until the 5s deadline", ms, limit)
	}
}
