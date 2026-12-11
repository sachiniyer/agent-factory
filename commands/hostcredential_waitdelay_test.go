package commands

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/pushcred"
)

// #1967/#2043 class: exec.CommandContext kills only the DIRECT child, not its
// descendants. hostCredentialFill is the host-side fallback of `af internal
// git-credential`: it runs `git credential fill` via cmd.Output(), which
// captures git's stdout through a pipe. A host credential helper that
// backgrounded a child (gh auth git-credential on a stalled network, a
// user-authored `!`-helper, an OS-level keychain-unlock prompt the env cannot
// suppress) leaves a descendant holding that pipe, so without cmd.WaitDelay
// cmd.Output() blocks on pipe EOF past the 30s pushCredentialTimeout — until
// every pipe-holder exits, forever if one never does, taking the pane's
// git push/fetch with it. This test drives the REAL hostCredentialFill through a
// fake `git` on PATH that prints a credential to stdout and backgrounds a
// straggler inheriting that pipe, and asserts the call returns within
// hostCredStragglerGuard.
//
// Observed failing before the hostCredentialWaitDelay fix: without it
// cmd.Output() returns only when the straggler dies (hostCredStragglerSleep),
// tripping the guard. The fix must also treat the resulting exec.ErrWaitDelay as
// success (git exited 0 and stdout was captured), which the ok/username/password
// assertions verify; getting that backwards would silently drop a working host
// credential and force the next fallback.
const (
	// hostCredStragglerSleep must exceed hostCredStragglerGuard so a missing
	// WaitDelay is a guard failure, not a slow pass; cleanup kills it early.
	hostCredStragglerSleep = 30
	// hostCredStragglerGuard sits between the 2s hostCredentialWaitDelay and the
	// straggler sleep, with ample slack over 2s so a loaded box never flakes the
	// fixed path.
	hostCredStragglerGuard = 8 * time.Second
)

func TestHostCredentialFill_WaitDelayBoundsStraggler(t *testing.T) {
	installHostCredentialStragglerFakeGit(t)

	var (
		username, password string
		ok                 bool
	)
	if !returnsWithinDraft(hostCredStragglerGuard, func() {
		username, password, ok = hostCredentialFill("", pushcred.CredentialRequest{
			Protocol: "https", Host: "github.com", Path: "owner/repo.git",
		})
	}) {
		t.Fatalf("hostCredentialFill did not return within %s — cmd.Output() is blocked on a backgrounded credential-helper descendant holding the stdout pipe past the deadline; hostCredentialWaitDelay is missing (#1967/#2043)", hostCredStragglerGuard)
	}
	if !ok || username != "host-user" || password != "host-own-token" {
		t.Fatalf("hostCredentialFill = (username=%q, password=%q, ok=%v), want (%q, %q, true) — a bare exec.ErrWaitDelay must be treated as success (git exited 0; stdout was captured)", username, password, ok, "host-user", "host-own-token")
	}
}

// installHostCredentialStragglerFakeGit writes an executable `git` onto PATH that
// prints a credential to stdout (the pipe cmd.Output() captures), backgrounds a
// sleep inheriting that pipe (the surviving pipe-holding descendant of
// #1967/#2043), records its pid, and exits 0. HOME/git config are isolated so
// nothing about the host leaks in. The straggler is killed on cleanup so nothing
// is orphaned and a call left blocked by a regression is unblocked immediately.
func installHostCredentialStragglerFakeGit(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "straggler.pid")
	script := "#!/bin/sh\n" +
		"printf 'username=host-user\\npassword=host-own-token\\n\\n'\n" +
		"sleep " + strconv.Itoa(hostCredStragglerSleep) + " &\n" +
		"echo $! > '" + pidFile + "'\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake git: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Cleanup(func() {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
}
