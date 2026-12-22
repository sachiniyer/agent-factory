package pushcred

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeToken is a made-up value shaped like a fine-grained token. No test reads
// a real credential.
const fakeToken = "github_pat_FAKE0000000000000000000000000000"

func writeTokenFile(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

// assertRefused checks the refusal names the setting and the reason, and that
// neither its text nor its log detail carries the fake token.
func assertRefused(t *testing.T, err error, setting, reason string) {
	t.Helper()
	var tse *TokenSourceError
	if !errors.As(err, &tse) || !errors.Is(err, ErrTokenSource) {
		t.Fatalf("err = %v; want a *TokenSourceError wrapping ErrTokenSource", err)
	}
	if tse.Setting != setting || tse.Reason != reason {
		t.Fatalf("refusal = %q / %q; want %q / %q", tse.Setting, tse.Reason, setting, reason)
	}
	if !strings.Contains(err.Error(), setting) || !strings.Contains(err.Error(), reason) {
		t.Fatalf("error text %q must name the setting and the reason", err)
	}
	for _, s := range []string{err.Error(), tse.Detail} {
		if strings.Contains(s, fakeToken) || strings.Contains(s, "FAKE") {
			t.Fatalf("refusal leaks the source's bytes: %q", s)
		}
	}
}

func TestReadTokenFromFile(t *testing.T) {
	path := writeTokenFile(t, fakeToken+"\n", 0o600)
	got, err := ReadToken(context.Background(), TokenSource{Setting: "s.file", File: path})
	if err != nil || got != fakeToken {
		t.Fatalf("ReadToken = %q, %v; want the file's one line", got, err)
	}
	// Read at every call: a rotated file is the next answer, no cache.
	if err := os.WriteFile(path, []byte("github_pat_ROTATED\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := ReadToken(context.Background(), TokenSource{Setting: "s.file", File: path}); got != "github_pat_ROTATED" {
		t.Fatalf("after rotation ReadToken = %q; want the new token", got)
	}
}

func TestReadTokenFileFailsClosed(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(writeTokenFile(t, fakeToken, 0o600), link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		path, reason string
	}{
		"missing":          {filepath.Join(dir, "absent"), ReasonFileMissing},
		"group readable":   {writeTokenFile(t, fakeToken, 0o640), ReasonFileMode},
		"world readable":   {writeTokenFile(t, fakeToken, 0o604), ReasonFileMode},
		"symlink":          {link, ReasonFileNotRegular},
		"directory":        {dir, ReasonFileNotRegular},
		"fifo":             {fifo, ReasonFileNotRegular},
		"empty":            {writeTokenFile(t, "", 0o600), ReasonEmpty},
		"whitespace":       {writeTokenFile(t, " \n\n", 0o600), ReasonEmpty},
		"multi-line":       {writeTokenFile(t, fakeToken+"\n"+fakeToken+"\n", 0o600), ReasonMultiLine},
		"embedded space":   {writeTokenFile(t, "github_pat_FAKE x", 0o600), ReasonNotToken},
		"oversize":         {writeTokenFile(t, strings.Repeat("A", maxTokenBytes+10), 0o600), ReasonNotToken},
		"oversize at edge": {writeTokenFile(t, strings.Repeat("A", maxTokenBytes+1), 0o600), ReasonNotToken},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := ReadToken(context.Background(), TokenSource{Setting: "hook_credentials.push_token_file", File: tc.path})
			if got != "" {
				t.Fatalf("a refused source returned %q", got)
			}
			assertRefused(t, err, "hook_credentials.push_token_file", tc.reason)
		})
	}
}

func TestTokenFilePostureMatchesTheRead(t *testing.T) {
	if r, _ := TokenFilePosture(writeTokenFile(t, fakeToken, 0o600)); r != "" {
		t.Fatalf("0600 file posture = %q; want acceptable", r)
	}
	if r, d := TokenFilePosture(writeTokenFile(t, fakeToken, 0o644)); r != ReasonFileMode || !strings.Contains(d, "0644") {
		t.Fatalf("0644 file posture = %q (%q); want the mode refusal naming the mode", r, d)
	}
	if r, _ := TokenFilePosture(filepath.Join(t.TempDir(), "absent")); r != ReasonFileMissing {
		t.Fatalf("absent file posture = %q", r)
	}
}

func TestReadTokenFromCommand(t *testing.T) {
	src := TokenSource{Setting: "s.cmd", Command: "printf '%s\\n' " + fakeToken + "; echo noise >&2"}
	got, err := ReadToken(context.Background(), src)
	if err != nil || got != fakeToken {
		t.Fatalf("ReadToken = %q, %v; want stdout's one line", got, err)
	}
	// Runs from "/", whatever the daemon's working directory.
	got, err = ReadToken(context.Background(), TokenSource{Setting: "s.cmd", Command: "printf tok_%s \"$(pwd)\" | tr / _"})
	if err != nil || got != "tok__" {
		t.Fatalf("ReadToken from pwd = %q, %v; want the command run from /", got, err)
	}
}

func TestReadTokenCommandFailsClosed(t *testing.T) {
	const setting = "hook_credentials.push_token_command"
	cases := map[string]struct {
		command, reason string
	}{
		"non-zero exit with a token on stdout": {"echo " + fakeToken + "; echo " + fakeToken + " >&2; exit 3", ReasonExited},
		"empty":                                {"true", ReasonEmpty},
		"multi-line":                           {"echo " + fakeToken + "; echo " + fakeToken, ReasonMultiLine},
		"oversize":                             {"head -c 100000 /dev/zero | tr '\\0' A", ReasonNotToken},
		"not a token":                          {"printf 'FAKE\\001x'", ReasonNotToken},
		"missing program":                      {"/nonexistent/af-token-helper", ReasonExited},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := ReadToken(context.Background(), TokenSource{Setting: setting, Command: tc.command})
			if got != "" {
				t.Fatalf("a refused source returned %q", got)
			}
			assertRefused(t, err, setting, tc.reason)
		})
	}
}

// A command that never ends is killed at the timeout — with the children it
// started, so nothing it spawned keeps the read open.
func TestReadTokenCommandTimesOut(t *testing.T) {
	old := TokenSourceTimeout
	TokenSourceTimeout = 300 * time.Millisecond
	t.Cleanup(func() { TokenSourceTimeout = old })
	start := time.Now()
	_, err := ReadToken(context.Background(), TokenSource{Setting: "s.cmd", Command: "sleep 30 & sleep 30; echo " + fakeToken})
	assertRefused(t, err, "s.cmd", ReasonTimedOut)
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("the timed-out command held the read for %s", el)
	}
}

// A command that floods stdout is not buffered: at most maxTokenBytes+1 bytes
// are kept, and the value is refused.
func TestReadTokenCommandBoundsStdout(t *testing.T) {
	_, err := ReadToken(context.Background(), TokenSource{Setting: "s.cmd", Command: "head -c 50000000 /dev/zero"})
	assertRefused(t, err, "s.cmd", ReasonNotToken)
}

func TestReadTokenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ReadToken(ctx, TokenSource{Setting: "s.cmd", Command: "echo " + fakeToken})
	assertRefused(t, err, "s.cmd", ReasonCancelled)
	_, err = ReadToken(context.Background(), TokenSource{Setting: "s"})
	assertRefused(t, err, "s", ReasonUnset)
}

// A command that prints its token, exits 0 and leaves a background child on
// its stdout is answered — and that child does not outlive the read (security
// review on #8662).
func TestReadTokenCommandKillsAChildLeftOnStdout(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	got, err := ReadToken(context.Background(), TokenSource{Setting: "s.cmd",
		Command: "echo " + fakeToken + "; sleep 60 & echo $! > " + pidFile})
	if err != nil || got != fakeToken {
		t.Fatalf("ReadToken = %q, %v; want the token the command printed before exiting 0", got, err)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid := 0
	if _, err := fmt.Sscan(strings.TrimSpace(string(raw)), &pid); err != nil || pid <= 0 {
		t.Fatalf("bad child pid %q", raw)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		// The child is our grandchild, reaped by init once killed; signal 0
		// reports whether it still exists.
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("the background child %d still runs after the read", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
