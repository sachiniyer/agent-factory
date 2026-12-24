package session

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// fakeLoginPATH answers the probe with path, the way a login shell would.
func fakeLoginPATH(path string) hostProgramRunner {
	return func(_ context.Context, _ string, argv []string, _ string) ([]byte, error) {
		nonce := argv[len(argv)-1]
		return []byte("profile noise\n" + nonce + "\n" + path + "\n"), nil
	}
}

func testFindProber(run hostProgramRunner, executable string) hostProgramProber {
	return hostProgramProber{
		shell:      "/bin/zsh",
		run:        run,
		canExecute: func(p string) bool { return p == executable },
		nonce:      func() string { return "fence-123" },
	}
}

// TestLoginShellFinder pins the #6404 confirmation: a name the shell's PATH has
// is found, one it lacks is answered absent, and a shell that hangs or answers
// with a relative entry first is no answer at all.
func TestLoginShellFinder(t *testing.T) {
	ctx := context.Background()

	found, answered := loginShellFinder(ctx, testFindProber(fakeLoginPATH("/usr/bin:/home/u/.local/bin"), "/home/u/.local/bin/claude"))("claude")
	assert.True(t, found)
	assert.True(t, answered)

	found, answered = loginShellFinder(ctx, testFindProber(fakeLoginPATH("/usr/bin:/bin"), ""))("claude")
	assert.False(t, found)
	assert.True(t, answered, "a PATH walked to its end without the name is proof of absence")

	found, answered = loginShellFinder(ctx, testFindProber(fakeLoginPATH("bin:/usr/bin"), ""))("claude")
	assert.False(t, found)
	assert.False(t, answered, "a relative entry is the pane's cwd: not decidable here")

	hang := func(ctx context.Context, _ string, _ []string, _ string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	start := time.Now()
	found, answered = loginShellFinder(ctx, testFindProber(hang, ""))("claude")
	assert.False(t, found)
	assert.False(t, answered, "a shell that hangs is no answer")
	assert.Less(t, time.Since(start), loginShellFindTimeout+2*time.Second)
}

// TestLoginShellFinderStartsOneShell pins the catalog's cost bound: however
// many names are looked up, the shell is started once.
func TestLoginShellFinderStartsOneShell(t *testing.T) {
	starts := 0
	run := func(ctx context.Context, execPath string, argv []string, stdin string) ([]byte, error) {
		starts++
		return fakeLoginPATH("/usr/bin:/home/u/.local/bin")(ctx, execPath, argv, stdin)
	}
	find := loginShellFinder(context.Background(), testFindProber(run, "/home/u/.local/bin/codex"))
	for _, name := range []string{"claude", "codex", "gemini", "aider", "amp", "opencode"} {
		found, answered := find(name)
		assert.Equal(t, name == "codex", found, name)
		assert.True(t, answered, name)
	}
	assert.Equal(t, 1, starts)
}
